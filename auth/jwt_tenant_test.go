package auth

import "testing"

// SEC-27: ExtractUserContext must not invent a tenant from the user id.
func TestExtractUserContextDoesNotFabricateTenant(t *testing.T) {
	v := &JWTValidator{}
	user, tenant := v.ExtractUserContext(&Claims{Sub: "bc4ad069-7a2e-4c1f-9d3b-000000000001"})
	if user != "bc4ad069-7a2e-4c1f-9d3b-000000000001" {
		t.Fatalf("user = %q", user)
	}
	if tenant != "" {
		t.Fatalf("tenant = %q, want empty (it comes from the verified space)", tenant)
	}
}
