package httpapi_test

import (
	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/internal/project"
	"net/http"
	"strings"
	"testing"
)

func TestPaidDispatchHTTPFailClosedAndNoSideEffects(t *testing.T) {
	t.Parallel()
	router, _ := setupProjectHTTPServer(t, true)
	session := registerAndLogin(t, router, uuid.NewString()+"@example.test", "Password123!")
	headers := map[string]string{"X-CSRF-Token": session.csrf}
	cookies := []*http.Cookie{session.cookie}
	r := doJSON(t, router, http.MethodPost, "/api/v1/projects", map[string]any{"pack_slug": "ad-short", "title": "paid disabled"}, headers, cookies)
	if r.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.Code, r.Body.String())
	}
	var detail project.ProjectDetail
	mustDecode(t, r.Body.Bytes(), &detail)
	url := "/api/v1/projects/" + detail.Project.ID.String() + "/shots/" + detail.Shots[0].ID.String() + "/takes"
	r = doJSON(t, router, http.MethodPost, url, map[string]any{"provider": " RunningHub "}, headers, cookies)
	if r.Code != http.StatusNotImplemented || !strings.Contains(r.Body.String(), "paid_provider_billing_not_enabled") {
		t.Fatalf("expected fail closed: %d %s", r.Code, r.Body.String())
	}
	r = doJSON(t, router, http.MethodGet, "/api/v1/projects/"+detail.Project.ID.String(), nil, nil, cookies)
	mustDecode(t, r.Body.Bytes(), &detail)
	if len(detail.RecentJobs) != 0 || len(detail.Shots[0].Takes) != 0 {
		t.Fatal("rejected paid dispatch created rows")
	}
}
