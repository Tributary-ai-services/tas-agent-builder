package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/tas-agent-builder/models"
	"github.com/tas-agent-builder/services"
)

// stubAgents answers only GetInternalAgent; any other method would panic on the
// nil embedded interface, which is the point — the code under test must not call it.
type stubAgents struct{ services.AgentService }

func (stubAgents) GetInternalAgent(context.Context, uuid.UUID) (*models.Agent, error) {
	return &models.Agent{SystemPrompt: "sys"}, nil
}

const internalID = "00000000-0000-0000-0000-000000000001"

// do posts body to ExecuteInternalAgent wired the way main.go wires it: authMiddleware
// has set user_id, and a verified space is present only if tenant != "".
func do(t *testing.T, body, verifiedTenant string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("user_id", "user-1")
		if verifiedTenant != "" {
			c.Set("tenant_id", verifiedTenant)
		}
	})
	r.POST("/internal/:id/execute", (&AgentHandlers{agentService: stubAgents{}}).ExecuteInternalAgent)
	req := httptest.NewRequest(http.MethodPost, "/internal/"+internalID+"/execute", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }() // past the checks under test the stub has no router; fine
		r.ServeHTTP(w, req)
	}()
	return w
}

// AB-5 regression: the /agents/internal group sits outside the space check, so no
// space_id is ever set. The handler used agentScope and so answered 400 "Space
// context required" to every call.
func TestExecuteInternalAgentDoesNotRequireSpaceContext(t *testing.T) {
	w := do(t, `{"input":"hi"}`, "")
	if strings.Contains(w.Body.String(), "Space context required") {
		t.Fatalf("internal execute rejected for a missing space: %d %s", w.Code, w.Body.String())
	}
}

// SEC-57: a tenant_id in the body must not select whose documents are retrieved.
func TestExecuteInternalAgentIgnoresBodyTenant(t *testing.T) {
	body := `{"input":"hi","tenant_id":"tenant_victim","notebook_ids":["11111111-1111-1111-1111-111111111111"]}`
	w := do(t, body, "")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Space context required for document retrieval") {
		t.Fatalf("body tenant accepted for retrieval: %d %s", w.Code, w.Body.String())
	}
}

// With no notebook_ids there is nothing to retrieve, so no space is needed.
func TestExecuteInternalAgentWithoutNotebooksNeedsNoTenant(t *testing.T) {
	w := do(t, `{"input":"hi","tenant_id":"tenant_victim"}`, "")
	if w.Code == http.StatusBadRequest && strings.Contains(w.Body.String(), "document retrieval") {
		t.Fatalf("unexpected retrieval rejection: %s", w.Body.String())
	}
}
