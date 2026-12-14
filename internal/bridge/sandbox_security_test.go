package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSandbox_RejectsUNCDeviceAndDriveRelativePaths(t *testing.T) {
	t.Parallel()
	sb, err := NewSandbox([]string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	paths := []string{`\\host\share\clip.mp4`, `\\?\C:\clip.mp4`, `\\.\NUL`, "//host/share/clip.mp4", "C:clip.mp4", "C:"}
	if runtime.GOOS == "windows" {
		paths = append(paths, `clip.mp4:$DATA`, `C:\clip.mp4:stream`)
	}
	for _, path := range paths {
		if _, err := sb.ResolveRead(path); !errors.Is(err, ErrOutsideSandbox) {
			t.Errorf("read %q: expected sandbox rejection, got %v", path, err)
		}
		if _, err := sb.ResolveWrite(path); !errors.Is(err, ErrOutsideSandbox) {
			t.Errorf("write %q: expected sandbox rejection, got %v", path, err)
		}
		if _, err := NewSandbox([]string{path}); !errors.Is(err, ErrOutsideSandbox) {
			t.Errorf("allow-dir %q: expected sandbox rejection, got %v", path, err)
		}
	}
}

func linkOutsideDirectory(t *testing.T, path, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", path, target).CombinedOutput(); err == nil {
			t.Cleanup(func() { _ = os.Remove(path) })
			return
		} else {
			t.Logf("junction unavailable: %v %s", err, out)
		}
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("directory links unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}

func TestSandbox_RootReadRejectsParentSwapAfterValidation(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	allowed, outside := filepath.Join(base, "allowed"), filepath.Join(base, "outside")
	parent := filepath.Join(allowed, "assets")
	for _, path := range []string{parent, outside} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "clip.png"), testPNGBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sb, err := NewSandbox([]string{allowed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	canonical, err := sb.ResolveRead(filepath.Join(parent, "clip.png"))
	if err != nil {
		t.Fatal(err)
	}
	root, relative, err := sb.rootPath(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(parent, filepath.Join(allowed, "original_assets")); err != nil {
		t.Fatal(err)
	}
	linkOutsideDirectory(t, parent, outside)
	if f, err := root.Open(relative); err == nil {
		_ = f.Close()
		t.Fatal("root read followed a replacement directory outside the sandbox")
	}
	if _, _, err := sb.openRead(filepath.Join(parent, "clip.png")); err == nil {
		t.Fatal("sandbox read accepted replacement directory")
	}
}

func TestDownloadOutput_ParentSwapDuringHTTPDoesNotWriteOutside(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	allowed, outside := filepath.Join(base, "allowed"), filepath.Join(base, "outside")
	parent := filepath.Join(allowed, "exports")
	for _, path := range []string{parent, outside} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "final.mp4"), []byte("outside sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	sb, err := NewSandbox([]string{allowed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	started, release := make(chan struct{}), make(chan struct{})
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			_, _ = w.Write(testMP4Bytes)
		case <-r.Context().Done():
		}
	}))
	defer media.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(OrderDetail{Order: Order{ID: "test-order", Status: OrderStatusCompleted}, OutputURL: media.URL})
	}))
	defer api.Close()
	client, err := NewClient(ClientConfig{APIURL: api.URL, Token: "test-only"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := client.DownloadOutput(ctx, sb, "test-order", "output", filepath.Join(parent, "final.mp4"))
		finished <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("download did not reach HTTP barrier")
	}
	if err := os.Rename(parent, filepath.Join(allowed, "original_exports")); err != nil {
		close(release)
		t.Fatal(err)
	}
	linkOutsideDirectory(t, parent, outside)
	close(release)
	if err := <-finished; err == nil {
		t.Fatal("download succeeded after its destination was replaced by an outside link")
	}
	data, err := os.ReadFile(filepath.Join(outside, "final.mp4"))
	if err != nil || string(data) != "outside sentinel" {
		t.Fatalf("outside file was modified: %q, %v", data, err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 {
		t.Fatalf("outside temporary files leaked: %v, %v", entries, err)
	}
}

func TestClient_TransferRejectsNonHTTPRedirect(t *testing.T) {
	t.Parallel()
	client, err := NewClient(ClientConfig{APIURL: "http://localhost", Token: "test-only"})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodGet, "file:///outside/secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.transferClient.CheckRedirect(request, nil); err == nil {
		t.Fatal("non-HTTP transfer redirect accepted")
	}
}

func TestSandbox_CloseReleasesAndDisablesRootIO(t *testing.T) {
	t.Parallel()
	allowed := t.TempDir()
	if err := os.WriteFile(filepath.Join(allowed, "clip.png"), testPNGBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sb, err := NewSandbox([]string{allowed})
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := sb.openRead("clip.png")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil || !strings.HasPrefix(string(data), "\x89PNG") {
		t.Fatalf("unexpected root read: %x %v", data, err)
	}
	if err := sb.Close(); err != nil {
		t.Fatal(err)
	}
	if f, _, err := sb.openRead("clip.png"); err == nil {
		_ = f.Close()
		t.Fatal("read succeeded through a closed root")
	}
}
