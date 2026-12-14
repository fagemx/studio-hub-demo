package httpapi_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/studio-hub/studio-hub/internal/project"
)

func TestTimelineValidationAndActiveShotDeletionHTTP(t *testing.T) {
	t.Parallel()
	router, _ := setupProjectHTTPServer(t)
	session := registerAndLogin(t, router, uuid.NewString()+"@example.test", "Password123!")
	headers := map[string]string{"X-CSRF-Token": session.csrf}
	cookies := []*http.Cookie{session.cookie}
	r := doJSON(t, router, http.MethodPost, "/api/v1/projects", map[string]any{"pack_slug": "ad-short", "title": "timeline validation"}, headers, cookies)
	if r.Code != http.StatusCreated {
		t.Fatal(r.Body.String())
	}
	var detail project.ProjectDetail
	mustDecode(t, r.Body.Bytes(), &detail)
	base := "/api/v1/projects/" + detail.Project.ID.String()
	shot := base + "/shots/" + detail.Shots[0].ID.String()
	r = doJSON(t, router, http.MethodPatch, shot, map[string]any{"params": map[string]any{"volume": -1}}, headers, cookies)
	if r.Code != http.StatusBadRequest {
		t.Fatal(r.Body.String())
	}
	r = doJSON(t, router, http.MethodPatch, base+"/shots/"+detail.Shots[1].ID.String(), map[string]any{"params": map[string]any{"start_ms": 0}}, headers, cookies)
	if r.Code != http.StatusOK {
		t.Fatal(r.Body.String())
	}
	r = doJSON(t, router, http.MethodPost, base+"/compose", nil, headers, cookies)
	if r.Code != http.StatusBadRequest {
		t.Fatalf("invalid timeline returned %d: %s", r.Code, r.Body.String())
	}
	r = doJSON(t, router, http.MethodGet, base, nil, nil, cookies)
	mustDecode(t, r.Body.Bytes(), &detail)
	if len(detail.RecentJobs) != 0 {
		t.Fatal("invalid timeline created jobs")
	}
	r = doJSON(t, router, http.MethodPost, shot+"/takes", map[string]any{"provider": "builtin_studio", "capability": "test." + uuid.NewString()}, headers, cookies)
	if r.Code != http.StatusAccepted {
		t.Fatal(r.Body.String())
	}
	r = doJSON(t, router, http.MethodDelete, shot, nil, headers, cookies)
	if r.Code != http.StatusConflict {
		t.Fatalf("active shot deletion returned %d: %s", r.Code, r.Body.String())
	}
}

func TestDuplicateShotKeyReturnsSafeConflict(t *testing.T) {
	t.Parallel()
	router, _ := setupProjectHTTPServer(t)
	s := registerAndLogin(t, router, uuid.NewString()+"@example.test", "Password123!")
	headers := map[string]string{"X-CSRF-Token": s.csrf}
	cookies := []*http.Cookie{s.cookie}
	r := doJSON(t, router, http.MethodPost, "/api/v1/projects", map[string]any{"pack_slug": "ad-short", "title": "conflict"}, headers, cookies)
	var detail project.ProjectDetail
	mustDecode(t, r.Body.Bytes(), &detail)
	url := "/api/v1/projects/" + detail.Project.ID.String() + "/shots"
	for _, expected := range []int{http.StatusCreated, http.StatusConflict} {
		r = doJSON(t, router, http.MethodPost, url, map[string]any{"shot_key": "duplicate_shot", "title": "duplicate"}, headers, cookies)
		if r.Code != expected {
			t.Fatalf("expected %d got %d %s", expected, r.Code, r.Body.String())
		}
	}
	var failure map[string]any
	mustDecode(t, r.Body.Bytes(), &failure)
	if failure["error"] != "conflict" || failure["request_id"] == "" {
		t.Fatalf("unstable conflict response: %s", r.Body.String())
	}
}
