package api

import (
	"net/http"
	"testing"
)

func TestAuthMethodsEndpoint(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})
	env.useAuth(t)

	// Public route: no credentials needed.
	rec := env.request(t, http.MethodGet, "/api/auth/methods", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("methods status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := decodeMap(t, rec)
	if body["password"] != true || body["anonymous"] != true {
		t.Fatalf("methods = %+v, want password+anonymous true", body)
	}
	oauth, ok := body["oauth"].([]any)
	if !ok || len(oauth) != 0 {
		t.Fatalf("oauth = %+v, want empty list (none configured)", body["oauth"])
	}
}
