package httpapi_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/internal/auth"
)

func TestSessionRecoveryLogoutAndBearerCSRFIsolation(t *testing.T) {
	t.Parallel()
	router, _, _ := setupTestServer(t)
	s := registerAndLogin(t, router, uuid.NewString()+"@example.test", "Password123!")
	cookies := []*http.Cookie{s.cookie}
	headers := map[string]string{auth.CSRFHeaderName: s.csrf}
	r := doJSON(t, router, http.MethodGet, "/api/v1/auth/me", nil, nil, cookies)
	var me struct {
		CSRFToken string `json:"csrf_token"`
		Principal struct {
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"principal"`
	}
	mustDecode(t, r.Body.Bytes(), &me)
	if r.Code != http.StatusOK || me.CSRFToken != s.csrf || r.Header().Get("Cache-Control") != "no-store" || !me.Principal.ExpiresAt.After(time.Now()) {
		t.Fatalf("cannot safely recover CSRF: %d %s", r.Code, r.Body.String())
	}
	// The response is sufficient to perform the first write after a fresh page load.
	r = doJSON(t, router, http.MethodPost, "/api/v1/auth/bridge-tokens", map[string]any{"label": "after refresh"}, map[string]string{auth.CSRFHeaderName: me.CSRFToken}, cookies)
	if r.Code != http.StatusCreated {
		t.Fatal(r.Body.String())
	}
	var token auth.IssuedBridgeToken
	mustDecode(t, r.Body.Bytes(), &token)
	r = doJSON(t, router, http.MethodGet, "/api/v1/auth/me", nil, map[string]string{"Authorization": "Bearer " + token.BearerToken}, nil)
	var bearer map[string]any
	mustDecode(t, r.Body.Bytes(), &bearer)
	if _, exists := bearer["csrf_token"]; r.Code != http.StatusOK || exists || strings.Contains(r.Body.String(), s.csrf) {
		t.Fatal("bearer obtained web CSRF")
	}
	r = doJSON(t, router, http.MethodPost, "/api/v1/auth/logout", nil, nil, cookies)
	if r.Code != http.StatusForbidden {
		t.Fatal("logout bypassed CSRF")
	}
	r = doJSON(t, router, http.MethodPost, "/api/v1/auth/logout", nil, headers, cookies)
	if r.Code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", r.Code, r.Body.String())
	}
	cleared := false
	for _, cookie := range r.Result().Cookies() {
		if cookie.Name == auth.SessionCookieName && cookie.Value == "" && cookie.MaxAge < 0 && cookie.HttpOnly && cookie.SameSite == http.SameSiteLaxMode {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("logout did not expire the HttpOnly session cookie")
	}
	r = doJSON(t, router, http.MethodGet, "/api/v1/auth/me", nil, nil, cookies)
	if r.Code != http.StatusUnauthorized {
		t.Fatal("revoked session restored after logout")
	}
	r = doJSON(t, router, http.MethodGet, "/api/v1/auth/me", nil, map[string]string{"Authorization": "Bearer " + token.BearerToken}, nil)
	if r.Code != http.StatusOK {
		t.Fatal("logout unexpectedly revoked another token")
	}
}
