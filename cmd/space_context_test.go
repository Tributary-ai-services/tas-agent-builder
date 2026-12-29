package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/tas-agent-builder/services"
)

type fakeVerifier struct {
	m   *services.SpaceMembership
	err error
}

func (f fakeVerifier) VerifyMembership(context.Context, string, string, string, string) (*services.SpaceMembership, error) {
	return f.m, f.err
}

// run sends one request through spaceContextMiddleware and returns the status
// and the tenant_id the handler saw (nil if it was never set).
func run(t *testing.T, v services.SpaceVerifier, presetTenant string) (int, interface{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("user_id", "bc4ad069-7a2e-4c1f-9d3b-000000000001")
		if presetTenant != "" {
			c.Set("tenant_id", presetTenant)
		}
	})
	r.Use(spaceContextMiddleware(v))
	var seen interface{}
	r.GET("/x", func(c *gin.Context) {
		seen, _ = c.Get("tenant_id")
		c.Status(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Space-ID", "space_1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, seen
}

// SEC-27: the tenant handlers see is the one aether-be returned for the verified
// space — never one derived from the user id.
func TestSpaceContextSetsVerifiedTenant(t *testing.T) {
	want := "tenant_bc4ad0697a2e4c1f9d3b000000000001"
	code, got := run(t, fakeVerifier{m: &services.SpaceMembership{SpaceID: "space_1", TenantID: want}}, "tenant_bc4ad069-7")
	if code != http.StatusOK || got != want {
		t.Fatalf("status=%d tenant_id=%v, want 200 and %q", code, got, want)
	}
}

// A membership with no tenant cannot be attributed to anyone: fail closed.
func TestSpaceContextFailsClosedWithoutTenant(t *testing.T) {
	code, got := run(t, fakeVerifier{m: &services.SpaceMembership{SpaceID: "space_1"}}, "")
	if code != http.StatusServiceUnavailable || got != nil {
		t.Fatalf("status=%d tenant_id=%v, want 503 and no tenant", code, got)
	}
}

func TestSpaceContextDeniedSetsNoTenant(t *testing.T) {
	code, got := run(t, fakeVerifier{err: services.ErrSpaceAccessDenied}, "")
	if code != http.StatusForbidden || got != nil {
		t.Fatalf("status=%d tenant_id=%v, want 403 and no tenant", code, got)
	}
}

// SEC-57: the optional variant must be a no-op without a space (internal agents have
// none) and run the identical check when one is named.
func runOptional(t *testing.T, v services.SpaceVerifier, header string) (int, interface{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("user_id", "u1") })
	r.Use(optionalSpaceContextMiddleware(v))
	var seen interface{}
	r.GET("/x", func(c *gin.Context) { seen, _ = c.Get("tenant_id"); c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if header != "" {
		req.Header.Set("X-Space-ID", header)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, seen
}

func TestOptionalSpaceContextWithoutHeaderIsNoOp(t *testing.T) {
	code, got := runOptional(t, fakeVerifier{err: services.ErrSpaceAccessDenied}, "")
	if code != http.StatusOK || got != nil {
		t.Fatalf("status=%d tenant_id=%v, want 200 and no tenant", code, got)
	}
}

func TestOptionalSpaceContextWithHeaderVerifiesAndSetsTenant(t *testing.T) {
	code, got := runOptional(t, fakeVerifier{m: &services.SpaceMembership{SpaceID: "s", TenantID: "tenant_real"}}, "s")
	if code != http.StatusOK || got != "tenant_real" {
		t.Fatalf("status=%d tenant_id=%v", code, got)
	}
	code, got = runOptional(t, fakeVerifier{err: services.ErrSpaceAccessDenied}, "foreign")
	if code != http.StatusForbidden || got != nil {
		t.Fatalf("status=%d tenant_id=%v, want 403 and no tenant", code, got)
	}
}
