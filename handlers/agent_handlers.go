package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Tributary-ai-services/aether-shared/go-events/payloads"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tas-agent-builder/events"
	"github.com/tas-agent-builder/models"
	"github.com/tas-agent-builder/services"
	"github.com/tas-agent-builder/services/memory"
)

type AgentHandlers struct {
	agentService           services.AgentService
	routerService          services.RouterService
	executionService       services.ExecutionService
	documentContextService services.DocumentContextService
	cacheService           services.CacheService
	memoryService          *memory.MemoryServiceImpl
	mcpContextService      services.MCPContextService
	skillService           services.SkillService
	mcpEnabled             bool
	mcpMaxToolIterations   int
	aetherBeMCPURL         string
	eventsPublisher        *events.Publisher
}

// SetEventsPublisher wires the CloudEvents publisher used to emit agent
// activity events. Pass nil to disable publishing — methods on Publisher
// no-op on nil so call sites stay clean.
func (h *AgentHandlers) SetEventsPublisher(p *events.Publisher) {
	h.eventsPublisher = p
}

// toolRoutingInfo holds routing information for a tool invocation
type toolRoutingInfo struct {
	ServerURL    string // Direct MCP server URL
	ServerID     string // Server ID for aether-be proxy (e.g. "mcp-neo4j")
	ConnectionID string // Saved connection ID for multi-connection support
}

func NewAgentHandlers(
	agentService services.AgentService,
	routerService services.RouterService,
	executionService services.ExecutionService,
	documentContextService services.DocumentContextService,
	cacheService services.CacheService,
	memoryService *memory.MemoryServiceImpl,
	mcpContextService services.MCPContextService,
	skillService services.SkillService,
	mcpEnabled bool,
	mcpMaxToolIterations int,
	aetherBeMCPURL string,
) *AgentHandlers {
	return &AgentHandlers{
		agentService:           agentService,
		routerService:          routerService,
		executionService:       executionService,
		documentContextService: documentContextService,
		cacheService:           cacheService,
		memoryService:          memoryService,
		mcpContextService:      mcpContextService,
		skillService:           skillService,
		mcpEnabled:             mcpEnabled,
		mcpMaxToolIterations:   mcpMaxToolIterations,
		aetherBeMCPURL:         aetherBeMCPURL,
	}
}

// agentScope builds the authorization scope for a request: the authenticated
// caller plus the space the space-context middleware verified them into.
//
// It returns false when either is missing, having already written the
// response. Handlers on space-scoped routes must call it and bail out on
// false — a scope with an empty SpaceID would match no agent anyway, but
// failing loudly beats returning a confusing empty list.
func agentScope(c *gin.Context) (services.AgentScope, bool) {
	userID, exists := c.Get("user_id")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User ID not found in context"})
		return services.AgentScope{}, false
	}
	userStr, ok := userID.(string)
	if !ok || userStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID"})
		return services.AgentScope{}, false
	}

	spaceID, exists := c.Get("space_id")
	if !exists {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Space context required"})
		return services.AgentScope{}, false
	}
	spaceStr, ok := spaceID.(string)
	if !ok || spaceStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid space context"})
		return services.AgentScope{}, false
	}

	orgID, _ := c.Get("space_organization_id")
	orgStr, _ := orgID.(string)

	return services.AgentScope{
		UserID:           userStr,
		SpaceID:          spaceStr,
		OrganizationID:   orgStr,
		CanPublishPublic: hasRealmRole(c, publicAgentRole()),
	}, true
}

// publicAgentRole is the realm role allowed to set visibility "public".
// "admin" is the role aether-be's own admin routes require.
func publicAgentRole() string {
	if r := os.Getenv("PUBLIC_AGENT_ROLE"); r != "" {
		return r
	}
	return "admin"
}

func hasRealmRole(c *gin.Context, role string) bool {
	v, ok := c.Get("realm_roles")
	if !ok {
		return false
	}
	roles, _ := v.([]string)
	for _, r := range roles {
		if r == role {
			return true
		}
	}
	return false
}

// respondVisibilityError writes the response for the three visibility
// refusals (AB-13) and reports whether err was one of them. The codes are a
// contract with aether-be and the aether UI.
func respondVisibilityError(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, services.ErrPublicRequiresAdmin):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "code": "visibility_public_requires_admin"})
	case errors.Is(err, services.ErrOrganizationRequiresOrgSpace):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "visibility_organization_requires_org_space"})
	case errors.Is(err, services.ErrInvalidVisibility):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error(), "code": "visibility_invalid"})
	default:
		return false
	}
	return true
}

// respondAgentError maps a service error to a status code.
//
// Out-of-scope and non-existent agents both come back as 404: which of the two
// it was is exactly the information a caller should not be able to harvest.
func respondAgentError(c *gin.Context, err error, action string) {
	if errors.Is(err, services.ErrAgentNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Agent not found"})
		return
	}
	if respondVisibilityError(c, err) {
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": action, "details": err.Error()})
}

func (h *AgentHandlers) CreateAgent(c *gin.Context) {
	var req models.CreateAgentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	// Validate LLM configuration with router
	if err := h.validateLLMConfig(c.Request.Context(), req.LLMConfig); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid LLM configuration", "details": err.Error()})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}
	ownerStr := scope.UserID

	tenantID, exists := c.Get("tenant_id")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Tenant ID not found in context"})
		return
	}

	tenantStr, ok := tenantID.(string)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid tenant ID"})
		return
	}

	agent, err := h.agentService.CreateAgent(c.Request.Context(), req, scope, tenantStr)
	if err != nil {
		if errors.Is(err, services.ErrAgentNotFound) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Cannot create an agent outside your space"})
			return
		}
		if respondVisibilityError(c, err) {
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create agent", "details": err.Error()})
		return
	}

	// Emit activity event
	h.eventsPublisher.PublishCreated(c.Request.Context(), tenantStr, ownerStr, "", payloads.AgentCreated{
		AgentID:   agent.ID.String(),
		AgentName: agent.Name,
	})

	// Include configuration recommendations in response
	recommendations := h.generateConfigRecommendations(req.LLMConfig)
	response := gin.H{
		"agent":           agent,
		"recommendations": recommendations,
	}

	c.JSON(http.StatusCreated, response)
}

// Enhanced reliability handler functions

// validateLLMConfig validates the LLM configuration with the router
func (h *AgentHandlers) validateLLMConfig(ctx context.Context, config models.AgentLLMConfig) error {
	// Validate basic configuration
	if err := h.routerService.ValidateConfig(ctx, config); err != nil {
		return fmt.Errorf("router validation failed: %w", err)
	}

	// Validate retry configuration if present
	if config.RetryConfig != nil {
		if err := h.validateRetryConfig(*config.RetryConfig); err != nil {
			return fmt.Errorf("invalid retry config: %w", err)
		}
	}

	// Validate fallback configuration if present
	if config.FallbackConfig != nil {
		if err := h.validateFallbackConfig(ctx, *config.FallbackConfig); err != nil {
			return fmt.Errorf("invalid fallback config: %w", err)
		}
	}

	return nil
}

// validateRetryConfig validates retry configuration parameters
func (h *AgentHandlers) validateRetryConfig(config models.RetryConfig) error {
	if config.MaxAttempts < 1 || config.MaxAttempts > 5 {
		return fmt.Errorf("max_attempts must be between 1 and 5")
	}

	if config.BackoffType != "" && config.BackoffType != "exponential" && config.BackoffType != "linear" {
		return fmt.Errorf("backoff_type must be 'exponential' or 'linear'")
	}

	// Validate delay formats
	if config.BaseDelay != "" {
		if _, err := time.ParseDuration(config.BaseDelay); err != nil {
			return fmt.Errorf("invalid base_delay format: %w", err)
		}
	}

	if config.MaxDelay != "" {
		if _, err := time.ParseDuration(config.MaxDelay); err != nil {
			return fmt.Errorf("invalid max_delay format: %w", err)
		}
	}

	return nil
}

// validateFallbackConfig validates fallback configuration parameters
func (h *AgentHandlers) validateFallbackConfig(ctx context.Context, config models.FallbackConfig) error {
	if config.MaxCostIncrease != nil && (*config.MaxCostIncrease < 0 || *config.MaxCostIncrease > 2.0) {
		return fmt.Errorf("max_cost_increase must be between 0 and 2.0 (0-200%%)")
	}

	// Validate preferred chain providers are available
	if len(config.PreferredChain) > 0 {
		providers, err := h.routerService.GetAvailableProviders(ctx)
		if err != nil {
			return fmt.Errorf("failed to validate providers: %w", err)
		}

		providerMap := make(map[string]bool)
		for _, provider := range providers {
			providerMap[provider.Name] = true
		}

		for _, providerName := range config.PreferredChain {
			if !providerMap[providerName] {
				return fmt.Errorf("provider '%s' in preferred_chain is not available", providerName)
			}
		}
	}

	return nil
}

// generateConfigRecommendations provides intelligent configuration recommendations
func (h *AgentHandlers) generateConfigRecommendations(config models.AgentLLMConfig) map[string]interface{} {
	recommendations := make(map[string]interface{})

	// Recommend reliability configuration based on optimize_for setting
	switch config.OptimizeFor {
	case "performance":
		retryConfig, fallbackConfig := models.PerformanceOptimizedConfig()
		recommendations["retry_config"] = retryConfig
		recommendations["fallback_config"] = fallbackConfig
		recommendations["reason"] = "Performance-optimized configuration with minimal retry delays"

	case "cost":
		retryConfig, fallbackConfig := models.CostOptimizedConfig()
		recommendations["retry_config"] = retryConfig
		recommendations["fallback_config"] = fallbackConfig
		recommendations["reason"] = "Cost-optimized configuration with conservative retry and fallback"

	default:
		retryConfig, fallbackConfig := models.HighReliabilityConfig()
		recommendations["retry_config"] = retryConfig
		recommendations["fallback_config"] = fallbackConfig
		recommendations["reason"] = "High-reliability configuration for maximum uptime"
	}

	// Add provider-specific recommendations
	providerRecommendations := make(map[string]string)
	switch config.Provider {
	case "openai":
		providerRecommendations["model_upgrade"] = "Consider upgrading to gpt-4o for better performance"
		providerRecommendations["features"] = "OpenAI supports function calling and vision capabilities"
	case "anthropic":
		providerRecommendations["model_latest"] = "Claude 3.5 Sonnet offers the best balance of speed and capability"
		providerRecommendations["context"] = "Claude models support very large context windows (200k tokens)"
	}
	recommendations["provider_tips"] = providerRecommendations

	return recommendations
}

// GetAgentReliabilityMetrics returns reliability metrics for an agent
func (h *AgentHandlers) GetAgentReliabilityMetrics(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	// Verify agent access
	_, err = h.agentService.GetAgent(c.Request.Context(), agentID, scope)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Agent not found"})
		return
	}

	// Return placeholder metrics for now
	metrics := gin.H{
		"agent_id":              agentID,
		"reliability_score":     0.95,
		"total_executions":      100,
		"successful_executions": 95,
		"failed_executions":     5,
		"avg_retry_attempts":    0.2,
		"fallback_usage_rate":   0.05,
		"avg_response_time_ms":  250,
		"last_30_days": gin.H{
			"executions":   75,
			"success_rate": 0.96,
			"avg_cost_usd": 0.002,
		},
	}

	c.JSON(http.StatusOK, metrics)
}

// ValidateAgentConfig validates an agent configuration without creating it
func (h *AgentHandlers) ValidateAgentConfig(c *gin.Context) {
	var req models.CreateAgentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	// Validate LLM configuration
	if err := h.validateLLMConfig(c.Request.Context(), req.LLMConfig); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"valid":   false,
			"error":   err.Error(),
			"details": "Configuration validation failed",
		})
		return
	}

	// Get configuration recommendations
	recommendations := h.generateConfigRecommendations(req.LLMConfig)

	// Get provider availability
	providers, err := h.routerService.GetAvailableProviders(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check provider availability"})
		return
	}

	response := gin.H{
		"valid":           true,
		"message":         "Configuration is valid",
		"recommendations": recommendations,
		"providers":       providers,
	}

	c.JSON(http.StatusOK, response)
}

// GetUserStats returns statistics for the current user
func (h *AgentHandlers) GetUserStats(c *gin.Context) {
	userID, _ := c.Get("user_id")

	// For now, return basic stats structure
	stats := gin.H{
		"total_agents":         0,
		"total_executions":     0,
		"total_cost_usd":       0.0,
		"avg_response_time_ms": 0,
		"executions_today":     0,
		"executions_week":      0,
		"executions_month":     0,
		"cost_today":           0.0,
		"cost_week":            0.0,
		"cost_month":           0.0,
		"active_sessions":      0,
		"user_id":              userID,
	}

	c.JSON(http.StatusOK, stats)
}

// GetAgentConfigTemplates returns pre-configured agent templates
func (h *AgentHandlers) GetAgentConfigTemplates(c *gin.Context) {
	templates := map[string]interface{}{
		"high_reliability": map[string]interface{}{
			"name":        "High Reliability Agent",
			"description": "Optimized for maximum uptime with aggressive retry and fallback",
			"llm_config": map[string]interface{}{
				"provider":     "openai",
				"model":        "gpt-3.5-turbo",
				"optimize_for": "reliability",
			},
		},
		"cost_optimized": map[string]interface{}{
			"name":        "Cost Optimized Agent",
			"description": "Balanced performance with cost efficiency",
			"llm_config": map[string]interface{}{
				"provider":     "openai",
				"model":        "gpt-3.5-turbo",
				"optimize_for": "cost",
				"max_cost":     0.01,
			},
		},
		"performance": map[string]interface{}{
			"name":        "Performance Agent",
			"description": "Optimized for speed and low latency",
			"llm_config": map[string]interface{}{
				"provider":     "openai",
				"model":        "gpt-3.5-turbo",
				"optimize_for": "performance",
				"temperature":  0.3,
			},
		},
	}

	// Add reliability configurations
	retryHigh, fallbackHigh := models.HighReliabilityConfig()
	retryCost, fallbackCost := models.CostOptimizedConfig()
	retryPerf, fallbackPerf := models.PerformanceOptimizedConfig()

	templates["high_reliability"].(map[string]interface{})["llm_config"].(map[string]interface{})["retry_config"] = retryHigh
	templates["high_reliability"].(map[string]interface{})["llm_config"].(map[string]interface{})["fallback_config"] = fallbackHigh

	templates["cost_optimized"].(map[string]interface{})["llm_config"].(map[string]interface{})["retry_config"] = retryCost
	templates["cost_optimized"].(map[string]interface{})["llm_config"].(map[string]interface{})["fallback_config"] = fallbackCost

	templates["performance"].(map[string]interface{})["llm_config"].(map[string]interface{})["retry_config"] = retryPerf
	templates["performance"].(map[string]interface{})["llm_config"].(map[string]interface{})["fallback_config"] = fallbackPerf

	c.JSON(http.StatusOK, gin.H{
		"templates": templates,
	})
}

func (h *AgentHandlers) GetAgent(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	agent, err := h.agentService.GetAgent(c.Request.Context(), agentID, scope)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, agent)
}

// GetInternalAgents returns all internal (system) agents
// These are available to all users regardless of ownership
func (h *AgentHandlers) GetInternalAgents(c *gin.Context) {
	agents, err := h.agentService.GetInternalAgents(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch internal agents", "details": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"agents": agents,
		"count":  len(agents),
	})
}

// GetInternalAgent returns a specific internal agent by ID
func (h *AgentHandlers) GetInternalAgent(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	agent, err := h.agentService.GetInternalAgent(c.Request.Context(), agentID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, agent)
}

// ExecuteInternalAgent executes an internal agent without requiring space context
func (h *AgentHandlers) ExecuteInternalAgent(c *gin.Context) {
	startTime := time.Now()

	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	// Internal agents belong to no space, so this route has none to scope by:
	// it needs only the caller's identity. (AB-5 put agentScope here, which
	// demands a verified space this route never had — every call returned 400.)
	userID, exists := c.Get("user_id")
	userStr, _ := userID.(string)
	if !exists || userStr == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "User ID not found in context"})
		return
	}

	// Parse execution request - support both simple map and structured request
	var rawReq map[string]interface{}
	if err := c.ShouldBindJSON(&rawReq); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	// Get the internal agent (no ownership check needed)
	agent, err := h.agentService.GetInternalAgent(c.Request.Context(), agentID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Internal agent not found"})
		return
	}

	// Extract input from request
	input, ok := rawReq["input"].(string)
	if !ok || input == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Input is required"})
		return
	}

	// Build ExecutionContextRequest for document context retrieval
	contextReq := models.ExecutionContextRequest{
		Input: input,
	}

	// Extract auth token from Authorization header for downstream API calls
	authHeader := c.GetHeader("Authorization")
	if strings.HasPrefix(authHeader, "Bearer ") {
		contextReq.AuthToken = strings.TrimPrefix(authHeader, "Bearer ")
		log.Printf("[DEBUG] Extracted auth token from header (length: %d chars)", len(contextReq.AuthToken))
	} else {
		log.Printf("[DEBUG] No Bearer token in Authorization header: %q", authHeader)
	}

	// Parse notebook_ids from request if provided
	if notebookIDsRaw, exists := rawReq["notebook_ids"]; exists {
		if notebookIDsSlice, ok := notebookIDsRaw.([]interface{}); ok {
			for _, nbID := range notebookIDsSlice {
				if nbIDStr, ok := nbID.(string); ok {
					if nbUUID, err := uuid.Parse(nbIDStr); err == nil {
						contextReq.NotebookIDs = append(contextReq.NotebookIDs, nbUUID)
					}
				}
			}
		}
	}

	// Parse selected_documents from request if provided
	if selectedDocsRaw, exists := rawReq["selected_documents"]; exists {
		log.Printf("[DEBUG] selected_documents raw value: %v (type: %T)", selectedDocsRaw, selectedDocsRaw)
		if selectedDocsSlice, ok := selectedDocsRaw.([]interface{}); ok {
			log.Printf("[DEBUG] selected_documents slice length: %d", len(selectedDocsSlice))
			for i, docID := range selectedDocsSlice {
				if docIDStr, ok := docID.(string); ok {
					if docUUID, err := uuid.Parse(docIDStr); err == nil {
						contextReq.SelectedDocuments = append(contextReq.SelectedDocuments, docUUID)
						log.Printf("[DEBUG] Parsed selected_document[%d]: %s -> %s", i, docIDStr, docUUID.String())
					} else {
						log.Printf("[DEBUG] Failed to parse selected_document[%d] as UUID: %s, error: %v", i, docIDStr, err)
					}
				} else {
					log.Printf("[DEBUG] selected_document[%d] is not a string: %v (type: %T)", i, docID, docID)
				}
			}
		} else {
			log.Printf("[DEBUG] selected_documents is not a slice: %v (type: %T)", selectedDocsRaw, selectedDocsRaw)
		}
	} else {
		log.Printf("[DEBUG] No selected_documents in request")
	}

	// The tenant for document retrieval comes ONLY from a verified space
	// (optionalSpaceContextMiddleware sets it from aether-be's membership
	// answer). The request body's tenant_id is ignored: retrieval runs with the
	// service's own credentials, so a caller-chosen tenant chose whose documents
	// were read (SEC-57).
	if tenantID, ok := c.Get("tenant_id"); ok {
		contextReq.TenantID, _ = tenantID.(string)
	}
	if len(contextReq.NotebookIDs) > 0 && contextReq.TenantID == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "Space context required for document retrieval",
			"details": "send the space you are acting in as the X-Space-ID header",
		})
		return
	}

	// Build system prompt with document context if notebook IDs are provided
	var systemPrompt string
	var contextMetadata map[string]interface{}

	if len(contextReq.NotebookIDs) > 0 && contextReq.TenantID != "" {
		// Use document context retrieval
		systemPrompt, contextMetadata = h.buildSystemPromptWithContext(c.Request.Context(), agent, contextReq)
		log.Printf("Built system prompt with context: %d notebooks, metadata: %v", len(contextReq.NotebookIDs), contextMetadata)
	} else {
		// Fall back to agent's static system prompt
		systemPrompt = agent.SystemPrompt
		contextMetadata = map[string]interface{}{
			"knowledge_enabled": false,
			"reason":            "no notebook_ids or tenant_id provided",
		}
	}

	// Build messages for router service
	// System message with document context is marked as pre-scanned since document
	// content was already security-scanned at ingestion time (AudiModal/DeepLake).
	systemMsg := services.Message{
		Role:    "system",
		Content: systemPrompt,
	}
	if contextMetadata != nil {
		if enabled, ok := contextMetadata["knowledge_enabled"].(bool); ok && enabled {
			systemMsg.Metadata = map[string]interface{}{
				"trust":       "pre_scanned",
				"scan_source": "deeplake",
			}
		}
	}
	messages := []services.Message{systemMsg}

	// Add conversation history if provided
	if history, exists := rawReq["history"]; exists {
		if historySlice, ok := history.([]interface{}); ok {
			for _, msg := range historySlice {
				if msgMap, ok := msg.(map[string]interface{}); ok {
					role, _ := msgMap["role"].(string)
					content, _ := msgMap["content"].(string)
					if role != "" && content != "" {
						messages = append(messages, services.Message{Role: role, Content: content})
					}
				}
			}
		}
	}

	// Add the current user message
	messages = append(messages, services.Message{
		Role:    "user",
		Content: input,
	})

	// Convert user ID to UUID for router call
	userUUID, err := uuid.Parse(userStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID format"})
		return
	}

	// Log the messages being sent to the router (internal agent)
	log.Printf("[DEBUG] === INTERNAL AGENT - MESSAGES BEING SENT TO ROUTER ===")
	log.Printf("[DEBUG] Total messages: %d", len(messages))
	for i, msg := range messages {
		contentPreview := msg.Content
		if len(contentPreview) > 500 {
			contentPreview = contentPreview[:500] + fmt.Sprintf("... [truncated, total %d chars]", len(msg.Content))
		}
		log.Printf("[DEBUG] Message[%d] role=%s, length=%d chars, preview: %s", i, msg.Role, len(msg.Content), contentPreview)
	}
	log.Printf("[DEBUG] === END INTERNAL AGENT MESSAGES DEBUG ===")

	// Extract requested skill IDs from the context map (passed by aether-be when user selects skills)
	var requestedSkillIDs []string
	if ctxRaw, exists := rawReq["context"]; exists {
		if ctxMap, ok := ctxRaw.(map[string]interface{}); ok {
			if skillIDsRaw, exists := ctxMap["skill_ids"]; exists {
				if skillIDsSlice, ok := skillIDsRaw.([]interface{}); ok {
					for _, id := range skillIDsSlice {
						if idStr, ok := id.(string); ok {
							requestedSkillIDs = append(requestedSkillIDs, idStr)
						}
					}
				}
			}
		}
	}

	// Check if agent uses MCP strategy, has skills, and MCP is enabled
	// Also activate MCP if the caller explicitly requested skills
	useMCPTools := h.mcpEnabled && h.mcpContextService != nil &&
		(h.getContextStrategy(agent) == models.ContextStrategyMCP || h.agentHasSkills(agent) || len(requestedSkillIDs) > 0)

	var response *services.RouterResponse

	if useMCPTools {
		if len(requestedSkillIDs) > 0 {
			log.Printf("[MCP-TOOLS] Internal agent %s: caller requested %d skills: %v", agentID, len(requestedSkillIDs), requestedSkillIDs)
			// Resolve tools from the explicitly requested skills
			tools, toolRouting, resolveErr := h.resolveToolsForSkillIDs(c.Request.Context(), requestedSkillIDs)
			if resolveErr != nil || len(tools) == 0 {
				log.Printf("[MCP-TOOLS] Failed to resolve requested skills (err=%v, tools=%d), falling back to agent skills", resolveErr, len(tools))
				response, err = h.executeWithToolLoop(c.Request.Context(), agent, messages, userUUID)
			} else {
				response, err = h.executeWithToolLoopUsingTools(c.Request.Context(), agent, messages, userUUID, tools, toolRouting)
			}
		} else {
			log.Printf("[MCP-TOOLS] Internal agent %s uses MCP/skills, executing with tool loop", agentID)
			response, err = h.executeWithToolLoop(c.Request.Context(), agent, messages, userUUID)
		}
	} else {
		response, err = h.routerService.SendRequest(c.Request.Context(), agent.LLMConfig, messages, userUUID)
	}

	// Calculate total duration
	totalDuration := int(time.Since(startTime).Milliseconds())

	if err != nil {
		log.Printf("[ERROR] Internal agent %s execution failed (useMCP=%v, duration=%dms): %v", agentID, useMCPTools, totalDuration, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Execution failed", "details": err.Error()})
		return
	}

	// Build execution response
	executionID := uuid.New()

	executionResponse := gin.H{
		"execution_id": executionID.String(),
		"output":       response.Content,
		"tokens_used":  response.TokenUsage,
		"cost_usd":     response.CostUSD,
		"metadata": gin.H{
			"model":            response.Model,
			"provider":         response.Provider,
			"routing_strategy": response.RoutingStrategy,
			"response_time_ms": response.ResponseTimeMs,
			"total_time_ms":    totalDuration,
			"mcp_tools_used":   useMCPTools,
		},
		"context_metadata": contextMetadata,
	}

	// Add session/conversation ID if provided
	if sid, ok := rawReq["session_id"].(string); ok && sid != "" {
		executionResponse["conversation_id"] = sid
	} else {
		// Generate a new conversation ID
		executionResponse["conversation_id"] = uuid.New().String()
	}

	c.JSON(http.StatusOK, executionResponse)
}

func (h *AgentHandlers) UpdateAgent(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	var req models.UpdateAgentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	agent, err := h.agentService.UpdateAgent(c.Request.Context(), agentID, req, scope)
	if err != nil {
		respondAgentError(c, err, "Failed to update agent")
		return
	}

	c.JSON(http.StatusOK, agent)
}

func (h *AgentHandlers) DeleteAgent(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	err = h.agentService.DeleteAgent(c.Request.Context(), agentID, scope)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete agent", "details": err.Error()})
		return
	}

	c.JSON(http.StatusNoContent, nil)
}

func (h *AgentHandlers) ListAgents(c *gin.Context) {
	var filter models.AgentListFilter

	// owner_id and tenant_id narrow the caller's own visible set; they are
	// opaque strings, not UUIDs. space_id is accepted and ignored: the space
	// is whichever one the caller was verified into, and reading it from the
	// query string is the bug this replaced.
	if ownerIDStr := c.Query("owner_id"); ownerIDStr != "" {
		filter.OwnerID = &ownerIDStr
	}

	if tenantIDStr := c.Query("tenant_id"); tenantIDStr != "" {
		filter.TenantID = &tenantIDStr
	}

	if statusStr := c.Query("status"); statusStr != "" {
		status := models.AgentStatus(statusStr)
		filter.Status = &status
	}

	if spaceTypeStr := c.Query("space_type"); spaceTypeStr != "" {
		spaceType := models.SpaceType(spaceTypeStr)
		filter.SpaceType = &spaceType
	}

	if isPublicStr := c.Query("is_public"); isPublicStr != "" {
		isPublic := isPublicStr == "true"
		filter.IsPublic = &isPublic
	}
	if v := c.Query("visibility"); v != "" {
		vis := models.AgentVisibility(v)
		if !vis.Valid() {
			c.JSON(http.StatusBadRequest, gin.H{"error": services.ErrInvalidVisibility.Error(), "code": "visibility_invalid"})
			return
		}
		filter.Visibility = &vis
	}

	if isTemplateStr := c.Query("is_template"); isTemplateStr != "" {
		isTemplate := isTemplateStr == "true"
		filter.IsTemplate = &isTemplate
	}

	if tagsStr := c.Query("tags"); tagsStr != "" {
		var tags []string
		if err := json.Unmarshal([]byte(tagsStr), &tags); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid tags format"})
			return
		}
		filter.Tags = tags
	}

	filter.Search = c.Query("search")

	if pageStr := c.Query("page"); pageStr != "" {
		page, err := strconv.Atoi(pageStr)
		if err != nil || page < 1 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid page parameter"})
			return
		}
		filter.Page = page
	} else {
		filter.Page = 1
	}

	if sizeStr := c.Query("size"); sizeStr != "" {
		size, err := strconv.Atoi(sizeStr)
		if err != nil || size < 1 || size > 100 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid size parameter (must be 1-100)"})
			return
		}
		filter.Size = size
	} else {
		filter.Size = 20
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	response, err := h.agentService.ListAgents(c.Request.Context(), filter, scope)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list agents", "details": err.Error()})
		return
	}

	// DEBUG: Log agent types before returning
	for i, agent := range response.Agents {
		log.Printf("DEBUG: Agent[%d] id=%s name=%s type=%s status=%s", i, agent.ID.String(), agent.Name, agent.Type, agent.Status)
	}

	// DEBUG: Also log the raw JSON that will be sent
	jsonBytes, _ := json.Marshal(response)
	truncLen := len(jsonBytes)
	if truncLen > 1000 {
		truncLen = 1000
	}
	log.Printf("DEBUG: Raw response JSON (first %d chars): %s", truncLen, string(jsonBytes)[:truncLen])

	c.JSON(http.StatusOK, response)
}

func (h *AgentHandlers) PublishAgent(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	err = h.agentService.PublishAgent(c.Request.Context(), agentID, scope)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to publish agent", "details": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Agent published successfully"})
}

func (h *AgentHandlers) UnpublishAgent(c *gin.Context) {
	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	err = h.agentService.UnpublishAgent(c.Request.Context(), agentID, scope)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to unpublish agent", "details": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Agent unpublished successfully"})
}

func (h *AgentHandlers) DuplicateAgent(c *gin.Context) {
	idParam := c.Param("id")
	sourceID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid source agent ID"})
		return
	}

	var req struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}

	tenantID, exists := c.Get("tenant_id")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Tenant ID not found in context"})
		return
	}

	tenantStr, ok := tenantID.(string)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid tenant ID"})
		return
	}

	agent, err := h.agentService.DuplicateAgent(c.Request.Context(), sourceID, req.Name, scope, tenantStr)
	if err != nil {
		respondAgentError(c, err, "Failed to duplicate agent")
		return
	}

	// Include configuration recommendations for duplicated agent
	recommendations := h.generateConfigRecommendations(agent.LLMConfig)
	response := gin.H{
		"agent":           agent,
		"recommendations": recommendations,
	}

	c.JSON(http.StatusCreated, response)
}

func (h *AgentHandlers) ExecuteAgent(c *gin.Context) {
	startTime := time.Now()

	idParam := c.Param("id")
	agentID, err := uuid.Parse(idParam)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid agent ID"})
		return
	}

	scope, ok := agentScope(c)
	if !ok {
		return
	}
	userStr := scope.UserID

	// Parse execution request
	var req models.ExecutionContextRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body", "details": err.Error()})
		return
	}

	// Verify agent access
	agent, err := h.agentService.GetAgent(c.Request.Context(), agentID, scope)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Agent not found"})
		return
	}

	// Validate input
	if req.Input == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Input is required"})
		return
	}

	// Build system prompt with document context
	systemPrompt, contextMetadata := h.buildSystemPromptWithContext(c.Request.Context(), agent, req)

	// Get tenant ID for memory operations
	tenantID, _ := c.Get("tenant_id")
	tenantStr, _ := tenantID.(string)

	// Build messages for router service
	// System message with document context is marked as pre-scanned since document
	// content was already security-scanned at ingestion time.
	systemMsg := services.Message{
		Role:    "system",
		Content: systemPrompt,
	}
	if contextMetadata != nil {
		if enabled, ok := contextMetadata["knowledge_enabled"].(bool); ok && enabled {
			systemMsg.Metadata = map[string]interface{}{
				"trust":       "pre_scanned",
				"scan_source": "deeplake",
			}
		}
	}
	messages := []services.Message{systemMsg}

	// Load memory context if memory is enabled and session ID is provided
	var memoryContextAdded bool
	if agent.EnableMemory && h.memoryService != nil && req.SessionID != nil && *req.SessionID != "" {
		memoryReq := models.GetMemoryRequest{
			SessionID: *req.SessionID,
			AgentID:   agentID,
			TenantID:  tenantStr,
			UserID:    userStr,
			Query:     req.Input,
		}

		// Get formatted memory for context injection
		memoryCtx, err := h.memoryService.GetFormattedMemory(c.Request.Context(), memoryReq, 4000) // 4000 token budget for memory
		if err != nil {
			// Log but don't fail - memory is supplementary
			fmt.Printf("Warning: Failed to get memory context: %v\n", err)
		} else if memoryCtx != nil {
			// Add long-term memory context first (relevant accumulated knowledge)
			if memoryCtx.FormattedLongTerm != "" {
				messages = append(messages, services.Message{
					Role:    "system",
					Content: memoryCtx.FormattedLongTerm,
				})
			}
			// Add short-term memory (recent conversation) as messages
			if memoryCtx.FormattedShortTerm != "" {
				messages = append(messages, services.Message{
					Role:    "system",
					Content: "Recent conversation context:\n" + memoryCtx.FormattedShortTerm,
				})
			}
			memoryContextAdded = true
			contextMetadata["memory_enabled"] = true
			contextMetadata["memory_tokens"] = memoryCtx.TotalTokens
		}
	}

	// Add conversation history if provided (fallback if no memory)
	if !memoryContextAdded {
		for _, msg := range req.History {
			messages = append(messages, services.Message{
				Role:    msg.Role,
				Content: msg.Content,
			})
		}
	}

	// Add current user input
	messages = append(messages, services.Message{
		Role:    "user",
		Content: req.Input,
	})

	// Convert user ID to UUID for router call and execution record
	userUUID, err := uuid.Parse(userStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid user ID format"})
		return
	}

	// Create execution record (status: running)
	inputJSON, _ := json.Marshal(req)
	executionReq := models.StartExecutionRequest{
		AgentID:   agentID,
		SessionID: req.SessionID,
		InputData: map[string]any{
			"input":            req.Input,
			"messages":         messages,
			"context_metadata": contextMetadata,
		},
	}

	execution, err := h.executionService.StartExecution(c.Request.Context(), executionReq, userUUID)
	if err != nil {
		// Log but don't fail - execution tracking is non-critical
		fmt.Printf("Failed to create execution record: %v\n", err)
	}

	// Log the messages being sent to the router
	log.Printf("[DEBUG] === MESSAGES BEING SENT TO ROUTER ===")
	log.Printf("[DEBUG] Total messages: %d", len(messages))
	for i, msg := range messages {
		contentPreview := msg.Content
		if len(contentPreview) > 500 {
			contentPreview = contentPreview[:500] + fmt.Sprintf("... [truncated, total %d chars]", len(msg.Content))
		}
		log.Printf("[DEBUG] Message[%d] role=%s, length=%d chars, preview: %s", i, msg.Role, len(msg.Content), contentPreview)
	}
	log.Printf("[DEBUG] === END MESSAGES DEBUG ===")

	// Check if agent uses MCP strategy, has skills, and MCP is enabled
	useMCPTools := h.mcpEnabled && h.mcpContextService != nil &&
		(h.getContextStrategy(agent) == models.ContextStrategyMCP || h.agentHasSkills(agent))

	var response *services.RouterResponse

	if useMCPTools {
		// Execute with MCP tool loop
		log.Printf("[MCP-TOOLS] Agent %s uses MCP/skills, executing with tool loop", agentID)
		response, err = h.executeWithToolLoop(c.Request.Context(), agent, messages, userUUID)
	} else {
		// Standard execution without tools
		response, err = h.routerService.SendRequest(c.Request.Context(), agent.LLMConfig, messages, userUUID)
	}

	// Calculate total duration
	totalDuration := int(time.Since(startTime).Milliseconds())

	if err != nil {
		// Update execution with failure
		if execution != nil {
			errorMsg := err.Error()
			h.executionService.CompleteExecution(c.Request.Context(), execution.ID, models.ExecutionStatusFailed, nil, &errorMsg, totalDuration)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Execution failed", "details": err.Error()})
		return
	}

	// Update execution with success
	outputData := map[string]any{
		"content":          response.Content,
		"tokens_used":      response.TokenUsage,
		"cost_usd":         response.CostUSD,
		"model":            response.Model,
		"provider":         response.Provider,
		"routing_strategy": response.RoutingStrategy,
		"response_time_ms": response.ResponseTimeMs,
		"context_metadata": contextMetadata,
	}
	if useMCPTools {
		outputData["mcp_tools_used"] = true
	}

	if execution != nil {
		outputJSON, _ := json.Marshal(outputData)
		_ = inputJSON // suppress unused warning
		_ = outputJSON
		h.executionService.CompleteExecution(c.Request.Context(), execution.ID, models.ExecutionStatusCompleted, outputData, nil, totalDuration)
	}

	// Store interaction in memory if enabled
	if agent.EnableMemory && h.memoryService != nil && req.SessionID != nil && *req.SessionID != "" {
		// Store user input
		userMemoryReq := models.AddMemoryRequest{
			SessionID: *req.SessionID,
			AgentID:   agentID,
			TenantID:  tenantStr,
			UserID:    userStr,
			Role:      "user",
			Content:   req.Input,
		}
		if err := h.memoryService.AddMemory(c.Request.Context(), userMemoryReq); err != nil {
			fmt.Printf("Warning: Failed to store user input in memory: %v\n", err)
		}

		// Store assistant response
		assistantMemoryReq := models.AddMemoryRequest{
			SessionID: *req.SessionID,
			AgentID:   agentID,
			TenantID:  tenantStr,
			UserID:    userStr,
			Role:      "assistant",
			Content:   response.Content,
			Metadata: map[string]interface{}{
				"model":    response.Model,
				"provider": response.Provider,
				"tokens":   response.TokenUsage,
				"cost_usd": response.CostUSD,
			},
		}
		if err := h.memoryService.AddMemory(c.Request.Context(), assistantMemoryReq); err != nil {
			fmt.Printf("Warning: Failed to store assistant response in memory: %v\n", err)
		}
	}

	// Build execution response
	executionID := uuid.New()
	if execution != nil {
		executionID = execution.ID
	}

	executionResponse := gin.H{
		"execution_id": executionID.String(),
		"output":       response.Content,
		"tokens_used":  response.TokenUsage,
		"cost_usd":     response.CostUSD,
		"metadata": gin.H{
			"model":            response.Model,
			"provider":         response.Provider,
			"routing_strategy": response.RoutingStrategy,
			"response_time_ms": response.ResponseTimeMs,
			"context_metadata": contextMetadata,
			"mcp_tools_used":   useMCPTools,
		},
	}

	// Emit activity event: agent.executed
	h.eventsPublisher.PublishExecuted(c.Request.Context(), tenantStr, userStr, executionID.String(), payloads.AgentExecuted{
		AgentID:    agent.ID.String(),
		AgentName:  agent.Name,
		DurationMS: time.Since(startTime).Milliseconds(),
		TokensUsed: response.TokenUsage,
	})

	c.JSON(http.StatusOK, executionResponse)
}

// buildSystemPrompt creates a system prompt based on agent configuration (without document context)
func (h *AgentHandlers) buildSystemPrompt(agent *models.Agent) string {
	basePrompt := "You are a helpful AI assistant."

	// Add agent-specific configuration
	if agent.Name != "" {
		basePrompt = fmt.Sprintf("You are %s, an AI assistant.", agent.Name)
	}

	if agent.Description != "" {
		basePrompt += fmt.Sprintf(" %s", agent.Description)
	}

	// Add default behavior guidance
	basePrompt += " Provide helpful, accurate, and well-structured responses."

	return basePrompt
}

// buildSystemPromptWithContext creates a system prompt with document context injection
func (h *AgentHandlers) buildSystemPromptWithContext(ctx context.Context, agent *models.Agent, req models.ExecutionContextRequest) (string, map[string]interface{}) {
	metadata := make(map[string]interface{})

	// Start with base prompt
	basePrompt := h.buildSystemPrompt(agent)

	// Use custom system prompt if defined
	if agent.SystemPrompt != "" {
		basePrompt = agent.SystemPrompt
	}

	// Check if knowledge retrieval is enabled and not disabled for this execution
	if !agent.EnableKnowledge || req.DisableKnowledge {
		metadata["knowledge_enabled"] = false
		return basePrompt, metadata
	}

	// Get notebook IDs - prefer request notebook IDs over agent's static IDs
	var notebookIDs []uuid.UUID
	if len(req.NotebookIDs) > 0 {
		// Use notebook IDs from request (e.g., when executing producer on a specific notebook)
		notebookIDs = req.NotebookIDs
		metadata["notebook_source"] = "request"
	} else {
		// Fall back to agent's configured notebook IDs
		notebookIDs = h.parseNotebookIDs(agent)
		metadata["notebook_source"] = "agent"
	}

	if len(notebookIDs) == 0 {
		metadata["knowledge_enabled"] = true
		metadata["no_notebooks"] = true
		return basePrompt, metadata
	}

	// Determine context strategy
	strategy := h.getContextStrategy(agent)
	metadata["strategy"] = string(strategy)

	var contextResult *models.DocumentContextResult
	var err error

	switch strategy {
	case models.ContextStrategyVector:
		contextResult, err = h.retrieveVectorContext(ctx, agent, req, notebookIDs)
	case models.ContextStrategyFull:
		contextResult, err = h.retrieveFullContext(ctx, agent, req, notebookIDs)
	case models.ContextStrategyHybrid:
		contextResult, err = h.retrieveHybridContext(ctx, agent, req, notebookIDs)
	case models.ContextStrategyNone:
		metadata["knowledge_enabled"] = false
		return basePrompt, metadata
	default:
		// Default to vector search for Q&A and conversational agents
		contextResult, err = h.retrieveVectorContext(ctx, agent, req, notebookIDs)
	}

	if err != nil {
		log.Printf("Error retrieving document context: %v", err)
		metadata["context_error"] = err.Error()
		return basePrompt, metadata
	}

	if contextResult == nil || len(contextResult.Chunks) == 0 {
		metadata["context_empty"] = true
		return basePrompt, metadata
	}

	// Format context for injection
	maxTokens := h.getMaxContextTokens(agent)
	contextInjection, err := h.documentContextService.FormatContextForInjection(contextResult, maxTokens)
	if err != nil {
		log.Printf("Error formatting context for injection: %v", err)
		metadata["format_error"] = err.Error()
		return basePrompt, metadata
	}

	// Inject context into prompt
	enhancedPrompt := basePrompt + "\n\n" + contextInjection.FormattedContext

	// Log what's being sent to the LLM for debugging
	log.Printf("[DEBUG] === SYSTEM PROMPT BEING SENT TO LLM ===")
	log.Printf("[DEBUG] Base prompt length: %d chars", len(basePrompt))
	log.Printf("[DEBUG] Context injection length: %d chars", len(contextInjection.FormattedContext))
	log.Printf("[DEBUG] Total enhanced prompt length: %d chars", len(enhancedPrompt))

	// Show preview of base prompt
	basePreview := basePrompt
	if len(basePreview) > 500 {
		basePreview = basePreview[:500] + "..."
	}
	log.Printf("[DEBUG] Base prompt preview:\n%s", basePreview)

	// Show preview of context (first 2000 chars)
	contextPreview := contextInjection.FormattedContext
	if len(contextPreview) > 2000 {
		contextPreview = contextPreview[:2000] + "\n... [TRUNCATED - showing first 2000 of " + fmt.Sprintf("%d", len(contextInjection.FormattedContext)) + " chars]"
	}
	log.Printf("[DEBUG] Context injection preview:\n%s", contextPreview)
	log.Printf("[DEBUG] === END SYSTEM PROMPT DEBUG ===")

	// Add metadata about context
	metadata["knowledge_enabled"] = true
	metadata["chunk_count"] = contextInjection.ChunkCount
	metadata["document_count"] = contextInjection.DocumentCount
	metadata["total_tokens"] = contextInjection.TotalTokens
	metadata["truncated"] = contextInjection.Truncated
	metadata["retrieval_time_ms"] = contextResult.RetrievalTimeMs

	return enhancedPrompt, metadata
}

// parseNotebookIDs extracts notebook UUIDs from the agent's NotebookIDs JSON field
func (h *AgentHandlers) parseNotebookIDs(agent *models.Agent) []uuid.UUID {
	if agent.NotebookIDs == nil {
		return nil
	}

	var notebookIDs []uuid.UUID
	if err := json.Unmarshal(agent.NotebookIDs, &notebookIDs); err != nil {
		log.Printf("Error parsing notebook IDs: %v", err)
		return nil
	}

	return notebookIDs
}

// getContextStrategy determines the context strategy based on agent configuration
func (h *AgentHandlers) getContextStrategy(agent *models.Agent) models.ContextStrategy {
	// Check document context config first
	if agent.DocumentContext != nil && agent.DocumentContext.Strategy != "" {
		return agent.DocumentContext.Strategy
	}

	// Default strategy based on agent type
	switch agent.Type {
	case models.AgentTypeQA:
		return models.ContextStrategyVector
	case models.AgentTypeConversational:
		return models.ContextStrategyVector
	case models.AgentTypeProducer:
		return models.ContextStrategyFull
	default:
		return models.ContextStrategyVector
	}
}

// getMaxContextTokens returns the maximum tokens for context injection
func (h *AgentHandlers) getMaxContextTokens(agent *models.Agent) int {
	if agent.DocumentContext != nil && agent.DocumentContext.MaxContextTokens > 0 {
		return agent.DocumentContext.MaxContextTokens
	}
	return 8000 // Default
}

// retrieveVectorContext retrieves context using vector search
func (h *AgentHandlers) retrieveVectorContext(ctx context.Context, agent *models.Agent, req models.ExecutionContextRequest, notebookIDs []uuid.UUID) (*models.DocumentContextResult, error) {
	topK := 10
	minScore := 0.7

	if agent.DocumentContext != nil {
		if agent.DocumentContext.TopK > 0 {
			topK = agent.DocumentContext.TopK
		}
		if agent.DocumentContext.MinScore > 0 {
			minScore = agent.DocumentContext.MinScore
		}
	}

	// Use tenant ID from request (for internal agents) or fall back to agent's tenant ID
	tenantID := req.TenantID
	if tenantID == "" {
		tenantID = agent.TenantID
	}

	searchReq := models.VectorSearchRequest{
		QueryText:   req.Input,
		NotebookIDs: notebookIDs,
		TenantID:    tenantID,
		SpaceID:     agent.SpaceID,
		AuthToken:   req.AuthToken, // Pass auth token for downstream API calls
		Options: models.SearchOptions{
			TopK:          topK,
			MinScore:      minScore,
			IncludeChunks: true,
		},
	}

	// Use selected documents if provided
	if len(req.SelectedDocuments) > 0 {
		searchReq.DocumentIDs = req.SelectedDocuments
	}

	return h.documentContextService.RetrieveVectorContext(ctx, searchReq)
}

// retrieveFullContext retrieves full document content
func (h *AgentHandlers) retrieveFullContext(ctx context.Context, agent *models.Agent, req models.ExecutionContextRequest, notebookIDs []uuid.UUID) (*models.DocumentContextResult, error) {
	// Use tenant ID from request (for internal agents) or fall back to agent's tenant ID
	tenantID := req.TenantID
	if tenantID == "" {
		tenantID = agent.TenantID
	}

	log.Printf("[DEBUG] retrieveFullContext: tenant_id=%s, notebook_ids=%d, selected_documents=%d, auth_token_length=%d",
		tenantID, len(notebookIDs), len(req.SelectedDocuments), len(req.AuthToken))

	chunkReq := models.ChunkRetrievalRequest{
		TenantID:    tenantID,
		NotebookIDs: notebookIDs,
		AuthToken:   req.AuthToken, // Pass auth token for AudiModal API
	}

	// Use selected documents if provided
	if len(req.SelectedDocuments) > 0 {
		chunkReq.FileIDs = req.SelectedDocuments
		log.Printf("[DEBUG] retrieveFullContext: using %d selected documents as FileIDs", len(req.SelectedDocuments))
		for i, docID := range req.SelectedDocuments {
			log.Printf("[DEBUG] retrieveFullContext: FileID[%d]=%s", i, docID.String())
		}
	} else {
		log.Printf("[DEBUG] retrieveFullContext: no selected documents provided")
	}

	return h.documentContextService.RetrieveFullDocuments(ctx, chunkReq)
}

// retrieveHybridContext retrieves context using hybrid approach
func (h *AgentHandlers) retrieveHybridContext(ctx context.Context, agent *models.Agent, req models.ExecutionContextRequest, notebookIDs []uuid.UUID) (*models.DocumentContextResult, error) {
	vectorWeight := 0.5
	fullDocWeight := 0.5

	if agent.DocumentContext != nil {
		if agent.DocumentContext.VectorWeight > 0 {
			vectorWeight = agent.DocumentContext.VectorWeight
		}
		if agent.DocumentContext.FullDocWeight > 0 {
			fullDocWeight = agent.DocumentContext.FullDocWeight
		}
	}

	// Use tenant ID from request (for internal agents) or fall back to agent's tenant ID
	tenantID := req.TenantID
	if tenantID == "" {
		tenantID = agent.TenantID
	}

	chunkReq := models.ChunkRetrievalRequest{
		TenantID:    tenantID,
		NotebookIDs: notebookIDs,
		AuthToken:   req.AuthToken, // Pass auth token for AudiModal API
	}

	// Use selected documents if provided
	if len(req.SelectedDocuments) > 0 {
		chunkReq.FileIDs = req.SelectedDocuments
	}

	return h.documentContextService.RetrieveHybridContext(ctx, req.Input, chunkReq, vectorWeight, fullDocWeight)
}

// agentHasSkills checks if an agent has any skills assigned
func (h *AgentHandlers) agentHasSkills(agent *models.Agent) bool {
	if agent.Skills == nil {
		return false
	}
	var skills []string
	if err := json.Unmarshal(agent.Skills, &skills); err != nil {
		return false
	}
	return len(skills) > 0
}

// resolveToolsForAgent resolves tools from an agent's skills and returns tool definitions
// along with a map of tool name → routing info for invocation routing
func (h *AgentHandlers) resolveToolsForAgent(ctx context.Context, agent *models.Agent) ([]services.ToolDefinition, map[string]toolRoutingInfo, error) {
	if h.skillService == nil {
		// No skill service — fall back to default MCP tools
		tools, err := h.mcpContextService.ListToolsForLLM(ctx)
		return tools, nil, err
	}

	skills, err := h.skillService.ResolveForAgent(ctx, agent)
	if err != nil {
		log.Printf("[SKILLS] Failed to resolve skills for agent %s: %v", agent.ID, err)
		// Fall back to default MCP tools
		tools, err := h.mcpContextService.ListToolsForLLM(ctx)
		return tools, nil, err
	}

	if len(skills) == 0 {
		// No skills — fall back to default MCP tools if using MCP strategy
		if h.getContextStrategy(agent) == models.ContextStrategyMCP {
			tools, err := h.mcpContextService.ListToolsForLLM(ctx)
			return tools, nil, err
		}
		return nil, nil, nil
	}

	var allTools []services.ToolDefinition
	toolRouting := make(map[string]toolRoutingInfo) // tool name → routing info
	seen := make(map[string]bool)

	for _, skill := range skills {
		if skill.Type != models.SkillTypeMCP || skill.MCPServerURL == "" {
			continue
		}

		log.Printf("[SKILLS] Discovering tools from skill %q (server: %s, serverID: %s, connectionID: %s)",
			skill.Name, skill.MCPServerURL, skill.MCPServerID, skill.MCPConnectionID)

		// Get allowed tool names for this skill
		var allowedTools []string
		if skill.MCPToolNames != nil {
			json.Unmarshal(skill.MCPToolNames, &allowedTools)
		}
		allowedSet := make(map[string]bool)
		for _, t := range allowedTools {
			allowedSet[t] = true
		}

		// Discover tools from this skill's MCP server
		tools, err := h.discoverToolsFromServer(ctx, skill.MCPServerURL)
		if err != nil {
			log.Printf("[SKILLS] Failed to discover tools from %s: %v", skill.MCPServerURL, err)
			continue
		}

		for _, tool := range tools {
			// Filter to allowed tools if specified
			if len(allowedSet) > 0 && !allowedSet[tool.Function.Name] {
				continue
			}
			if !seen[tool.Function.Name] {
				seen[tool.Function.Name] = true
				allTools = append(allTools, tool)
				toolRouting[tool.Function.Name] = toolRoutingInfo{
					ServerURL:    skill.MCPServerURL,
					ServerID:     skill.MCPServerID,
					ConnectionID: skill.MCPConnectionID,
				}
			}
		}
	}

	log.Printf("[SKILLS] Resolved %d tools from %d skills", len(allTools), len(skills))
	return allTools, toolRouting, nil
}

// resolveToolsForSkillIDs resolves MCP tools from a list of skill IDs/names
// This is used when the caller explicitly requests specific skills (e.g., notebook chat with selected skills)
func (h *AgentHandlers) resolveToolsForSkillIDs(ctx context.Context, skillIDs []string) ([]services.ToolDefinition, map[string]toolRoutingInfo, error) {
	if h.skillService == nil {
		return nil, nil, fmt.Errorf("skill service not available")
	}

	skills, err := h.skillService.ResolveByIDs(ctx, skillIDs)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve skills by IDs: %w", err)
	}

	if len(skills) == 0 {
		log.Printf("[SKILLS] No skills resolved from IDs: %v", skillIDs)
		return nil, nil, nil
	}

	var allTools []services.ToolDefinition
	toolRouting := make(map[string]toolRoutingInfo)
	seen := make(map[string]bool)

	for _, skill := range skills {
		if skill.Type != models.SkillTypeMCP || skill.MCPServerURL == "" {
			continue
		}

		log.Printf("[SKILLS] Discovering tools from requested skill %q (server: %s)", skill.Name, skill.MCPServerURL)

		var allowedTools []string
		if skill.MCPToolNames != nil {
			json.Unmarshal(skill.MCPToolNames, &allowedTools)
		}
		allowedSet := make(map[string]bool)
		for _, t := range allowedTools {
			allowedSet[t] = true
		}

		tools, err := h.discoverToolsFromServer(ctx, skill.MCPServerURL)
		if err != nil {
			log.Printf("[SKILLS] Failed to discover tools from %s: %v", skill.MCPServerURL, err)
			continue
		}

		for _, tool := range tools {
			if len(allowedSet) > 0 && !allowedSet[tool.Function.Name] {
				continue
			}
			if !seen[tool.Function.Name] {
				seen[tool.Function.Name] = true
				allTools = append(allTools, tool)
				toolRouting[tool.Function.Name] = toolRoutingInfo{
					ServerURL:    skill.MCPServerURL,
					ServerID:     skill.MCPServerID,
					ConnectionID: skill.MCPConnectionID,
				}
			}
		}
	}

	log.Printf("[SKILLS] Resolved %d tools from %d requested skill IDs", len(allTools), len(skillIDs))
	return allTools, toolRouting, nil
}

// discoverToolsFromServer discovers tools from an MCP server URL
func (h *AgentHandlers) discoverToolsFromServer(ctx context.Context, serverURL string) ([]services.ToolDefinition, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", serverURL+"/mcp/tools/list", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to list tools: %w", err)
	}
	defer resp.Body.Close()

	var mcpResp struct {
		Tools []struct {
			Name        string      `json:"name"`
			Description string      `json:"description"`
			InputSchema interface{} `json:"inputSchema"`
		} `json:"tools"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&mcpResp); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	tools := make([]services.ToolDefinition, 0, len(mcpResp.Tools))
	for _, t := range mcpResp.Tools {
		params := t.InputSchema
		if params == nil {
			params = map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			}
		}
		tools = append(tools, services.ToolDefinition{
			Type: "function",
			Function: services.ToolFunctionDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  params,
			},
		})
	}

	return tools, nil
}

// invokeToolOnServer invokes a tool on a specific MCP server
func (h *AgentHandlers) invokeToolOnServer(ctx context.Context, serverURL string, toolName string, args map[string]interface{}) (string, error) {
	mcpRequest := map[string]interface{}{
		"name":      toolName,
		"arguments": args,
	}

	reqBody, err := json.Marshal(mcpRequest)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", serverURL+"/mcp/tools/call", strings.NewReader(string(reqBody)))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close()

	var mcpResp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&mcpResp); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}

	var resultText string
	for _, c := range mcpResp.Content {
		if c.Type == "text" {
			resultText = c.Text
			break
		}
	}

	if mcpResp.IsError {
		return "", fmt.Errorf("tool error: %s", resultText)
	}

	return resultText, nil
}

// invokeToolViaProxy invokes a tool through aether-be's MCP proxy, which handles
// connection credential resolution for multi-connection support.
func (h *AgentHandlers) invokeToolViaProxy(ctx context.Context, serverID string, toolName string, args map[string]interface{}, connectionID string) (string, error) {
	proxyReq := map[string]interface{}{
		"server_id": serverID,
		"tool":      toolName,
		"params":    args,
	}
	if connectionID != "" {
		proxyReq["connection_id"] = connectionID
	}

	reqBody, err := json.Marshal(proxyReq)
	if err != nil {
		return "", fmt.Errorf("failed to marshal proxy request: %w", err)
	}

	url := h.aetherBeMCPURL + "/invoke"
	req, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(string(reqBody)))
	if err != nil {
		return "", fmt.Errorf("failed to create proxy request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("proxy request failed: %w", err)
	}
	defer resp.Body.Close()

	var mcpResp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&mcpResp); err != nil {
		return "", fmt.Errorf("failed to parse proxy response: %w", err)
	}

	var resultText string
	for _, c := range mcpResp.Content {
		if c.Type == "text" {
			resultText = c.Text
			break
		}
	}

	if mcpResp.IsError {
		return "", fmt.Errorf("tool error: %s", resultText)
	}

	return resultText, nil
}

// executeWithToolLoop discovers MCP tools (via skills or default), sends them to the LLM,
// and loops on tool_calls until the LLM returns a text response or max iterations are reached.
func (h *AgentHandlers) executeWithToolLoop(ctx context.Context, agent *models.Agent, messages []services.Message, userID uuid.UUID) (*services.RouterResponse, error) {
	// Resolve tools via skills system
	tools, toolRouting, err := h.resolveToolsForAgent(ctx, agent)
	if err != nil {
		log.Printf("[MCP-TOOLS] Failed to resolve tools, falling back to standard execution: %v", err)
		return h.routerService.SendRequest(ctx, agent.LLMConfig, messages, userID)
	}

	log.Printf("[MCP-TOOLS] Discovered %d tools for LLM", len(tools))
	for _, t := range tools {
		log.Printf("[MCP-TOOLS]   - %s: %s", t.Function.Name, t.Function.Description)
	}

	if len(tools) == 0 {
		log.Printf("[MCP-TOOLS] No tools available, falling back to standard execution")
		return h.routerService.SendRequest(ctx, agent.LLMConfig, messages, userID)
	}

	return h.executeWithToolLoopUsingTools(ctx, agent, messages, userID, tools, toolRouting)
}

// executeWithToolLoopUsingTools runs the tool-calling loop with pre-resolved tools.
func (h *AgentHandlers) executeWithToolLoopUsingTools(ctx context.Context, agent *models.Agent, messages []services.Message, userID uuid.UUID, tools []services.ToolDefinition, toolRouting map[string]toolRoutingInfo) (*services.RouterResponse, error) {
	// Inject tool-usage instruction into the system message so the LLM knows
	// it has tools available and should use them when the task calls for it.
	toolNames := make([]string, len(tools))
	for i, t := range tools {
		toolNames[i] = t.Function.Name
	}
	// Check if generate_visual tool is available
	hasGenerateVisual := false
	for _, name := range toolNames {
		if name == "generate_visual" {
			hasGenerateVisual = true
			break
		}
	}

	toolHint := fmt.Sprintf(
		"\n\n=== AVAILABLE TOOLS ===\nYou have access to the following tools: %s. "+
			"You MUST use the available tools as part of completing your task. "+
			"After calling a tool, include the tool's result (such as download URLs or file paths) in your final response so the user can access it.",
		strings.Join(toolNames, ", "))

	if hasGenerateVisual {
		toolHint += "\n\nIMPORTANT: You MUST call the 'generate_visual' tool to create a visual diagram or infographic " +
			"that accompanies your text output. Pass a concise summary of the key points as the 'content' parameter. " +
			"Include the resulting download URL in your final response as an image tag or link."
	}

	for i := range messages {
		if messages[i].Role == "system" {
			messages[i].Content += toolHint
			log.Printf("[MCP-TOOLS] Injected tool hint into system message (%d tool names)", len(toolNames))
			break
		}
	}

	maxIterations := h.mcpMaxToolIterations
	if maxIterations <= 0 {
		maxIterations = 10
	}

	var lastResponse *services.RouterResponse

	for iteration := 0; iteration < maxIterations; iteration++ {
		// First iteration: force tool use so the model doesn't skip tool calls
		// Subsequent iterations: let the model decide (it may return text after tool results)
		toolChoice := "auto"
		if iteration == 0 {
			toolChoice = "required"
		}
		log.Printf("[MCP-TOOLS] Iteration %d/%d, tool_choice=%s, sending %d messages with %d tools", iteration+1, maxIterations, toolChoice, len(messages), len(tools))

		// Send request with tools
		response, err := h.routerService.SendRequestWithTools(ctx, agent.LLMConfig, messages, tools, toolChoice, userID)
		if err != nil {
			return nil, fmt.Errorf("[MCP-TOOLS] iteration %d failed: %w", iteration+1, err)
		}

		lastResponse = response

		// If no tool calls, the LLM is done — return the response
		if len(response.ToolCalls) == 0 {
			log.Printf("[MCP-TOOLS] LLM returned text response after %d iterations (finish_reason=%s)", iteration+1, response.FinishReason)
			return response, nil
		}

		log.Printf("[MCP-TOOLS] LLM requested %d tool calls", len(response.ToolCalls))

		// Append the assistant message with tool_calls to conversation
		assistantMsg := services.Message{
			Role:      "assistant",
			Content:   response.Content,
			ToolCalls: response.ToolCalls,
		}
		messages = append(messages, assistantMsg)

		// Execute each tool call and add results as tool messages
		for _, tc := range response.ToolCalls {
			log.Printf("[MCP-TOOLS] Executing tool: %s (id=%s)", tc.Function.Name, tc.ID)

			// Parse arguments from JSON string
			var args map[string]interface{}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				log.Printf("[MCP-TOOLS] Failed to parse tool arguments: %v", err)
				args = make(map[string]interface{})
			}

			var resultContent string

			// Route tool invocation to the correct MCP server
			if routing, ok := toolRouting[tc.Function.Name]; ok && routing.ServerURL != "" {
				var result string
				var invokeErr error

				if routing.ConnectionID != "" && routing.ServerID != "" && h.aetherBeMCPURL != "" {
					// Use aether-be proxy for connection-aware invocation
					log.Printf("[MCP-TOOLS] Invoking %s via aether-be proxy (serverID=%s, connectionID=%s)",
						tc.Function.Name, routing.ServerID, routing.ConnectionID)
					result, invokeErr = h.invokeToolViaProxy(ctx, routing.ServerID, tc.Function.Name, args, routing.ConnectionID)
				} else {
					// Direct invocation on the MCP server
					result, invokeErr = h.invokeToolOnServer(ctx, routing.ServerURL, tc.Function.Name, args)
				}

				if invokeErr != nil {
					resultContent = fmt.Sprintf("Error invoking tool: %v", invokeErr)
					log.Printf("[MCP-TOOLS] Tool %s error: %v", tc.Function.Name, invokeErr)
				} else {
					resultContent = result
					log.Printf("[MCP-TOOLS] Tool %s succeeded, result length: %d", tc.Function.Name, len(resultContent))
				}
			} else {
				// Fall back to default MCP context service
				toolResp, err := h.mcpContextService.InvokeTool(ctx, models.MCPToolRequest{
					ToolName:   tc.Function.Name,
					Parameters: args,
				})

				if err != nil {
					resultContent = fmt.Sprintf("Error invoking tool: %v", err)
					log.Printf("[MCP-TOOLS] Tool %s error: %v", tc.Function.Name, err)
				} else if !toolResp.Success {
					resultContent = fmt.Sprintf("Tool error: %s", toolResp.Error)
					log.Printf("[MCP-TOOLS] Tool %s failed: %s", tc.Function.Name, toolResp.Error)
				} else {
					resultBytes, err := json.Marshal(toolResp.Result)
					if err != nil {
						resultContent = fmt.Sprintf("%v", toolResp.Result)
					} else {
						resultContent = string(resultBytes)
					}
					log.Printf("[MCP-TOOLS] Tool %s succeeded in %dms, result length: %d", tc.Function.Name, toolResp.ExecutionMs, len(resultContent))
				}
			}

			// Add tool result message — mark as pre-scanned since MCP tool
			// output comes from internal TAS services already scanned at ingestion.
			toolMsg := services.Message{
				Role:       "tool",
				Content:    resultContent,
				ToolCallID: tc.ID,
				Metadata: map[string]interface{}{
					"trust":       "pre_scanned",
					"scan_source": "mcp",
				},
			}
			messages = append(messages, toolMsg)
		}
	}

	// Max iterations reached — return the last response
	log.Printf("[MCP-TOOLS] Max iterations (%d) reached, returning last response", maxIterations)
	if lastResponse != nil {
		return lastResponse, nil
	}
	return nil, fmt.Errorf("[MCP-TOOLS] no response after %d iterations", maxIterations)
}
