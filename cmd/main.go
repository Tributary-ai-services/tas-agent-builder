package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"strings"

	"github.com/tas-agent-builder/auth"
	"github.com/tas-agent-builder/config"
	"github.com/tas-agent-builder/events"
	"github.com/tas-agent-builder/handlers"
	"github.com/tas-agent-builder/models"
	"github.com/tas-agent-builder/services"
	"github.com/tas-agent-builder/services/impl"
	"github.com/tas-agent-builder/services/memory"
)

// kafkaBrokersFromEnv reads KAFKA_BROKERS as a comma-separated list. Empty
// if unset — events.New returns nil and the publisher no-ops at every call.
func kafkaBrokersFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("KAFKA_BROKERS"))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func main() {
	// Load configuration
	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatal("Failed to load configuration:", err)
	}

	// Initialize database connection
	db, err := initDB(cfg.GetDatabaseDSN())
	if err != nil {
		log.Fatal("Failed to connect to database:", err)
	}

	// Auto-migrate database schema
	if err := db.AutoMigrate(
		&models.Agent{},
		&models.AgentExecution{},
		&models.AgentUsageStats{},
		&models.Skill{},
	); err != nil {
		log.Fatal("Failed to migrate database:", err)
	}

	// Initialize services
	agentService := impl.NewAgentService(db)
	routerService := impl.NewRouterService(&cfg.Router)
	executionService := impl.NewExecutionService(db, routerService)

	// Initialize cache service
	cacheService, err := impl.NewCacheService(&cfg.Redis)
	if err != nil {
		log.Printf("Warning: Cache service initialization failed, continuing without caching: %v", err)
		cacheService, _ = impl.NewCacheService(nil) // Disabled cache fallback
	}

	// Initialize document context service
	documentContextService := impl.NewDocumentContextService(
		&cfg.DeepLake,
		&cfg.AudiModal,
		&cfg.Aether,
		cacheService,
	)

	// Initialize Redis client for memory service
	var redisClient *redis.Client
	var memoryService *memory.MemoryServiceImpl
	if cfg.Redis.Host != "" {
		redisClient = redis.NewClient(&redis.Options{
			Addr:     fmt.Sprintf("%s:%d", cfg.Redis.Host, cfg.Redis.Port),
			Password: cfg.Redis.Password,
			DB:       cfg.Redis.DB,
		})
		// Test Redis connection
		_, err := redisClient.Ping(context.Background()).Result()
		if err != nil {
			log.Printf("Warning: Redis connection failed, memory service will be disabled: %v", err)
			redisClient = nil
		} else {
			log.Println("Redis connection established for memory service")
		}
	}

	// Initialize memory service if Redis is available
	if redisClient != nil {
		memoryService = memory.NewMemoryService(
			redisClient,
			&cfg.DeepLake,
			&cfg.Router,
			nil, // Use default memory config
		)
		log.Println("Memory service initialized with 3-tier memory system")
	} else {
		log.Println("Memory service disabled (no Redis connection)")
	}

	// Initialize MCP context service if enabled
	var mcpContextService services.MCPContextService
	if cfg.MCP.Enabled {
		mcpConfig := &models.MCPConfig{
			ServerURL:          cfg.MCP.ServerURL,
			TimeoutMs:          cfg.MCP.Timeout * 1000,
			MaxAutonomousSteps: cfg.MCP.MaxToolIterations,
		}
		mcpContextService = impl.NewMCPContextService(cfg.MCP.ServerURL, mcpConfig)
		log.Printf("MCP context service initialized: server=%s, timeout=%ds, max_iterations=%d",
			cfg.MCP.ServerURL, cfg.MCP.Timeout, cfg.MCP.MaxToolIterations)
	} else {
		log.Println("MCP context service disabled")
	}

	// Initialize skill service and seed defaults
	skillService := impl.NewSkillService(db)
	if err := skillService.SeedDefaults(context.Background()); err != nil {
		log.Printf("Warning: Failed to seed default skills: %v", err)
	}

	// Initialize CloudEvents publisher (no-op if KAFKA_BROKERS unset)
	var eventsPublisher *events.Publisher
	if brokers := kafkaBrokersFromEnv(); len(brokers) > 0 {
		eventsPublisher = events.New(events.Config{Brokers: brokers})
		log.Printf("CloudEvents publisher enabled — emitting tas.activity.agents to %v", brokers)
	} else {
		log.Println("KAFKA_BROKERS unset — agent activity event publishing disabled")
	}

	// Initialize handlers
	agentHandlers := handlers.NewAgentHandlers(agentService, routerService, executionService, documentContextService, cacheService, memoryService, mcpContextService, skillService, cfg.MCP.Enabled, cfg.MCP.MaxToolIterations, cfg.MCP.AetherBeMCPURL)
	agentHandlers.SetEventsPublisher(eventsPublisher)
	skillHandlers := handlers.NewSkillHandlers(skillService)
	routerProxy := handlers.NewRouterProxyHandler(cfg.Router.BaseURL)

	// Space membership authority (aether-be). Agents are keyed by space but
	// membership lives there, so isolation is enforced by asking (AB-5).
	spaceVerifier := impl.NewSpaceVerifier(&cfg.Aether)
	log.Printf("Space membership verification against %s", cfg.Aether.BaseURL)

	// Setup router
	router := setupRouter(agentHandlers, skillHandlers, routerProxy, spaceVerifier, cfg)

	// Start server
	srv := &http.Server{
		Addr:    cfg.GetServerAddress(),
		Handler: router,
	}

	// Graceful shutdown
	go func() {
		log.Printf("Agent Builder server starting on %s", cfg.GetServerAddress())
		log.Printf("Router URL: %s", cfg.Router.BaseURL)
		log.Printf("Environment: %s", os.Getenv("ENVIRONMENT"))

		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("Failed to start server:", err)
		}
	}()

	// Wait for interrupt signal to gracefully shutdown the server
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("Shutting down server...")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatal("Server forced to shutdown:", err)
	}

	log.Println("Server exited")
}

func initDB(databaseURL string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	// Configure connection pool
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}

	sqlDB.SetMaxIdleConns(10)
	sqlDB.SetMaxOpenConns(100)
	sqlDB.SetConnMaxLifetime(time.Hour)

	return db, nil
}

func setupRouter(agentHandlers *handlers.AgentHandlers, skillHandlers *handlers.SkillHandlers, routerProxy *handlers.RouterProxyHandler, spaceVerifier services.SpaceVerifier, cfg *config.Config) *gin.Engine {
	// Set gin mode based on environment
	if os.Getenv("ENVIRONMENT") == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	router := gin.New()

	// Middleware
	router.Use(gin.Logger())
	router.Use(gin.Recovery())

	// CORS middleware
	corsConfig := cors.DefaultConfig()
	corsConfig.AllowOrigins = []string{"http://localhost:3001", "http://localhost:5173"}
	corsConfig.AllowMethods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}
	corsConfig.AllowHeaders = []string{"Origin", "Content-Type", "Authorization"}
	corsConfig.AllowCredentials = true
	router.Use(cors.New(corsConfig))

	// Health check endpoint
	router.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status":    "healthy",
			"timestamp": time.Now(),
			"service":   "agent-builder",
		})
	})

	// API v1 routes
	v1 := router.Group("/api/v1")

	// Add authentication middleware for API routes
	// Support multiple Keycloak realms and deployment scenarios
	jwtValidator := auth.NewJWTValidator(cfg.Auth.JWTSecret, []string{
		// Aether realm (production)
		"https://keycloak.tas.scharber.com/realms/aether",
		"http://tas-keycloak-shared:8080/realms/aether",
		"http://localhost:8081/realms/aether",
		// Master realm (legacy/fallback)
		"http://localhost:8081/realms/master",
		"http://tas-keycloak-shared:8080/realms/master",
	})
	v1.Use(authMiddleware(jwtValidator))

	// Internal agent routes (system tools) - must come BEFORE /:id routes
	// These are available to all authenticated users
	internalAgents := v1.Group("/agents/internal")
	{
		internalAgents.GET("", agentHandlers.GetInternalAgents)
		internalAgents.GET("/:id", agentHandlers.GetInternalAgent)
		// Optional space: a verified X-Space-ID is the only source of the tenant
		// used for document retrieval (SEC-57); without one, no retrieval.
		internalAgents.POST("/:id/execute", optionalSpaceContextMiddleware(spaceVerifier), agentHandlers.ExecuteInternalAgent)
	}

	// Agent routes. Everything here acts on a space-owned agent, so the
	// caller's membership of the space they name is verified first and the
	// verified space is what the queries filter on — not anything the request
	// body or query string claims (AB-5).
	//
	// The /agents/internal group above is deliberately outside this: system
	// agents belong to no space, are read-only, and are reachable by every
	// authenticated user by design.
	agents := v1.Group("/agents")
	agents.Use(spaceContextMiddleware(spaceVerifier))
	{
		agents.POST("", agentHandlers.CreateAgent)
		agents.GET("", agentHandlers.ListAgents)
		agents.GET("/:id", agentHandlers.GetAgent)
		agents.PUT("/:id", agentHandlers.UpdateAgent)
		agents.DELETE("/:id", agentHandlers.DeleteAgent)

		agents.POST("/:id/publish", agentHandlers.PublishAgent)
		agents.POST("/:id/unpublish", agentHandlers.UnpublishAgent)
		agents.POST("/:id/duplicate", agentHandlers.DuplicateAgent)
		agents.POST("/:id/execute", agentHandlers.ExecuteAgent)
	}

	// Skill routes
	skills := v1.Group("/skills")
	{
		skills.POST("", skillHandlers.CreateSkill)
		skills.GET("", skillHandlers.ListSkills)
		skills.GET("/:id", skillHandlers.GetSkill)
		skills.PUT("/:id", skillHandlers.UpdateSkill)
		skills.DELETE("/:id", skillHandlers.DeleteSkill)
	}

	// Additional routes that exist in handlers.
	// The reliability metrics route reads an agent, so it carries the same
	// space check as the agent routes.
	v1.GET("/agent-reliability-metrics", spaceContextMiddleware(spaceVerifier), agentHandlers.GetAgentReliabilityMetrics)
	v1.POST("/validate-agent-config", agentHandlers.ValidateAgentConfig)
	v1.GET("/agent-config-templates", agentHandlers.GetAgentConfigTemplates)
	v1.GET("/stats/user", agentHandlers.GetUserStats)

	// Router proxy endpoints
	routerGroup := v1.Group("/router")
	{
		routerGroup.GET("/providers", routerProxy.GetProviders)
		routerGroup.GET("/providers/:provider/models", routerProxy.GetProviderModels)
	}

	return router
}

// authMiddleware validates JWT tokens using RSA signature verification
func authMiddleware(validator *auth.JWTValidator) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Skip auth for health check
		if c.Request.URL.Path == "/health" {
			c.Next()
			return
		}

		// Check for Authorization header
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, gin.H{
				"error": "Authorization header required",
			})
			c.Abort()
			return
		}

		// Validate token
		claims, err := validator.ValidateToken(authHeader)
		if err != nil {
			log.Printf("Token validation failed: %v", err)
			c.JSON(http.StatusUnauthorized, gin.H{
				"error": "Invalid or expired token",
			})
			c.Abort()
			return
		}

		// Extract user context from claims
		userID, _ := validator.ExtractUserContext(claims)

		// Set user context in Gin context
		c.Set("user_id", userID)
		// The raw token, so the space check can ask aether-be about THIS
		// caller rather than about a privileged service account.
		c.Set("access_token", bearerToken(authHeader))
		// tenant_id is NOT set here: it is whatever aether-be says the verified
		// space belongs to, set by spaceContextMiddleware (SEC-27).
		c.Set("user_email", claims.Email)
		c.Set("user_name", claims.Name)
		c.Set("username", claims.PreferredUsername)
		c.Set("realm_roles", claims.RealmAccess.Roles)

		log.Printf("Authenticated user: %s (%s)", claims.PreferredUsername, userID)

		c.Next()
	}
}

// bearerToken strips the scheme from an Authorization header value.
func bearerToken(authHeader string) string {
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return strings.TrimSpace(authHeader)
	}
	return strings.TrimSpace(parts[1])
}

// spaceContextMiddleware enforces that the caller is acting inside a space
// they belong to, and publishes that space to the handlers (AB-5).
//
// Agents carry a space_id, but nothing here could ever check it: this service
// holds no membership data, so before this middleware existed every query
// scoped by ownership alone and space_id was decoration. The caller names a
// space in X-Space-ID; aether-be — which owns membership — is asked whether
// this caller is in it, using the caller's own token. The header is therefore
// never trusted, only used to say which space to ask about.
//
// Three refusals, deliberately distinct:
//   - no header at all → 400, a caller that forgot to send it (a bug in the
//     caller, not an attack)
//   - not a member → 403
//   - aether-be unreachable → 503, failing closed. An isolation check that
//     could not run has not passed.
func spaceContextMiddleware(verifier services.SpaceVerifier) gin.HandlerFunc {
	return spaceMiddleware(verifier, true)
}

// optionalSpaceContextMiddleware is for routes that work without a space but
// can use a verified one: with no X-Space-ID it does nothing, with one it runs
// the identical check (403 / 503 included). The internal-agent execute route
// uses it so document retrieval can take its tenant from a verified space
// instead of from the request body (SEC-57).
func optionalSpaceContextMiddleware(verifier services.SpaceVerifier) gin.HandlerFunc {
	return spaceMiddleware(verifier, false)
}

func spaceMiddleware(verifier services.SpaceVerifier, required bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		spaceID := strings.TrimSpace(c.GetHeader("X-Space-ID"))
		if spaceID == "" {
			// Accept the query parameter too: it is how the frontend already
			// addresses spaces elsewhere, and rejecting it would only push
			// callers toward the header without improving the check, since
			// neither is trusted.
			spaceID = strings.TrimSpace(c.Query("space_id"))
		}
		if spaceID == "" && !required {
			c.Next()
			return
		}
		if spaceID == "" {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "Space context required",
				"details": "send the space you are acting in as the X-Space-ID header",
			})
			c.Abort()
			return
		}

		spaceType := strings.TrimSpace(c.GetHeader("X-Space-Type"))
		if spaceType == "" {
			spaceType = strings.TrimSpace(c.Query("space_type"))
		}

		userID, _ := c.Get("user_id")
		userStr, _ := userID.(string)
		token, _ := c.Get("access_token")
		tokenStr, _ := token.(string)

		membership, err := verifier.VerifyMembership(c.Request.Context(), userStr, tokenStr, spaceID, spaceType)
		if err != nil {
			switch {
			case errors.Is(err, services.ErrSpaceAccessDenied):
				log.Printf("[SPACE] denied user=%s space=%s path=%s", userStr, spaceID, c.Request.URL.Path)
				c.JSON(http.StatusForbidden, gin.H{"error": "Access to space denied"})
			default:
				log.Printf("[SPACE] check unavailable user=%s space=%s: %v", userStr, spaceID, err)
				c.JSON(http.StatusServiceUnavailable, gin.H{
					"error": "Space membership could not be verified",
				})
			}
			c.Abort()
			return
		}

		// A membership with no tenant cannot be attributed to anyone; fail closed
		// rather than let handlers fall back to a made-up one (SEC-27).
		if membership.TenantID == "" {
			log.Printf("[SPACE] membership for space=%s carried no tenant_id", spaceID)
			c.JSON(http.StatusServiceUnavailable, gin.H{
				"error": "Space tenant could not be resolved",
			})
			c.Abort()
			return
		}

		c.Set("tenant_id", membership.TenantID)
		c.Set("space_id", membership.SpaceID)
		c.Set("space_type", membership.SpaceType)
		c.Set("space_tenant_id", membership.TenantID)
		c.Set("space_organization_id", membership.OrganizationID)
		c.Next()
	}
}
