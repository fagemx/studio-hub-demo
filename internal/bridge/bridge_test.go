package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	testPNGBytes = []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	}
	testMP4Bytes = []byte{
		0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm',
		0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'm', 'p', '4', '1',
		0x00, 0x00, 0x00, 0x08, 'm', 'd', 'a', 't',
	}
	testWAVBytes = []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00")
)

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestSandbox_TraversalAndOutsideBlocked(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	allowed := filepath.Join(base, "allow")
	siblingPrefix := filepath.Join(base, "allow-evil")
	outside := filepath.Join(base, "outside")
	nested := filepath.Join(allowed, "sub", "deep")

	for _, d := range []string{nested, siblingPrefix, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	validFile := filepath.Join(nested, "serum.png")
	outsideFile := filepath.Join(outside, "secret.env")
	siblingFile := filepath.Join(siblingPrefix, "trap.png")
	for p, data := range map[string][]byte{
		validFile:   testPNGBytes,
		outsideFile: []byte("SECRET=1"),
		siblingFile: testPNGBytes,
	} {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	if _, err := NewSandbox(nil); !errors.Is(err, ErrEmptySandbox) {
		t.Fatalf("expected ErrEmptySandbox for empty roots, got %v", err)
	}
	if _, err := NewSandbox([]string{validFile}); err == nil {
		t.Fatalf("expected error when passing a regular file as allow-dir")
	}

	sb, err := NewSandbox([]string{allowed})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}

	// Valid relative and absolute reads inside sandbox.
	t.Cleanup(func() { _ = sb.Close() })
	gotRel, err := sb.ResolveRead(filepath.Join("sub", "deep", "serum.png"))
	if err != nil {
		t.Fatalf("ResolveRead valid relative failed: %v", err)
	}
	gotAbs, err := sb.ResolveRead(validFile)
	if err != nil {
		t.Fatalf("ResolveRead valid absolute failed: %v", err)
	}
	if gotRel != gotAbs {
		t.Fatalf("expected identical canonical path, got rel=%q abs=%q", gotRel, gotAbs)
	}

	// Valid write into not-yet-created nested directory inside sandbox.
	writeTarget, err := sb.ResolveWrite(filepath.Join("exports", "2026", "final.mp4"))
	if err != nil {
		t.Fatalf("ResolveWrite valid nested failed: %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(writeTarget), "/exports/2026/final.mp4") {
		t.Fatalf("unexpected writeTarget: %q", writeTarget)
	}

	// All traversal, outside, and prefix-collision paths must fail with ErrOutsideSandbox.
	blockedReads := []string{
		"../outside/secret.env",
		"sub/../../outside/secret.env",
		"../allow-evil/trap.png",
		filepath.Join(allowed, "..", "outside", "secret.env"),
		outsideFile,
		siblingFile,
		filepath.Join(outside, "does-not-exist.png"),
		"bad\x00path.png",
	}
	for _, p := range blockedReads {
		if got, err := sb.ResolveRead(p); !errors.Is(err, ErrOutsideSandbox) {
			t.Errorf("ResolveRead(%q): expected ErrOutsideSandbox, got path=%q err=%v", p, got, err)
		}
	}

	blockedWrites := []string{
		"../evil.mp4",
		"sub/../../evil.mp4",
		filepath.Join(allowed, "..", "outside", "evil.mp4"),
		filepath.Join(outside, "newdir", "evil.mp4"),
		filepath.Join(siblingPrefix, "evil.mp4"),
	}
	for _, p := range blockedWrites {
		if got, err := sb.ResolveWrite(p); !errors.Is(err, ErrOutsideSandbox) {
			t.Errorf("ResolveWrite(%q): expected ErrOutsideSandbox, got path=%q err=%v", p, got, err)
		}
	}

	if runtime.GOOS == "windows" {
		if _, err := sb.ResolveRead("serum.png:secret"); !errors.Is(err, ErrOutsideSandbox) {
			t.Errorf("expected ErrOutsideSandbox for Windows ADS path, got %v", err)
		}
	}
}

func TestSandbox_SymlinkAndJunctionEscapeBlocked(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	allowed := filepath.Join(base, "allow")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	outsideSecret := filepath.Join(outside, "secret.png")
	if err := os.WriteFile(outsideSecret, testPNGBytes, 0o600); err != nil {
		t.Fatalf("write outsideSecret: %v", err)
	}
	insideFile := filepath.Join(allowed, "ok.png")
	if err := os.WriteFile(insideFile, testPNGBytes, 0o600); err != nil {
		t.Fatalf("write insideFile: %v", err)
	}

	sb, err := NewSandbox([]string{allowed})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}

	// Create directory link inside sandbox pointing to outside directory.
	t.Cleanup(func() { _ = sb.Close() })
	// Try os.Symlink first; on unprivileged Windows fall back to NTFS directory junction (mklink /J).
	escapeDir := filepath.Join(allowed, "escape_dir")
	linkCreated := false
	if err := os.Symlink(outside, escapeDir); err == nil {
		linkCreated = true
	} else if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/c", "mklink", "/J", escapeDir, outside)
		if out, jerr := cmd.CombinedOutput(); jerr == nil {
			linkCreated = true
		} else {
			t.Logf("mklink /J unavailable (%v): %s", jerr, string(out))
		}
	}

	if !linkCreated {
		t.Skip("OS environment does not permit creating symlinks or directory junctions")
	}

	// Reading a file through the escape directory link must return ErrOutsideSandbox.
	if got, err := sb.ResolveRead(filepath.Join(escapeDir, "secret.png")); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("ResolveRead through escape dir link: expected ErrOutsideSandbox, got path=%q err=%v", got, err)
	}
	if got, err := sb.ResolveRead(filepath.Join("escape_dir", "secret.png")); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("ResolveRead relative through escape dir link: expected ErrOutsideSandbox, got path=%q err=%v", got, err)
	}

	// Writing a new file through the escape directory link must return ErrOutsideSandbox.
	if got, err := sb.ResolveWrite(filepath.Join(escapeDir, "nested", "pwn.mp4")); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("ResolveWrite through escape dir link: expected ErrOutsideSandbox, got path=%q err=%v", got, err)
	}

	// Listing files must NEVER surface files from the outside directory link.
	listed, err := sb.ListFiles("", 100)
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	for _, f := range listed {
		if strings.Contains(strings.ToLower(f.Name), "secret") {
			t.Fatalf("ListFiles leaked outside file via link: %+v", f)
		}
	}

	// Also test direct file symlink if supported by OS privileges.
	escapeFile := filepath.Join(allowed, "escape_file.png")
	if err := os.Symlink(outsideSecret, escapeFile); err == nil {
		if got, err := sb.ResolveRead(escapeFile); !errors.Is(err, ErrOutsideSandbox) {
			t.Fatalf("ResolveRead direct escape file symlink: expected ErrOutsideSandbox, got %q %v", got, err)
		}
		if got, err := sb.ResolveWrite(escapeFile); !errors.Is(err, ErrOutsideSandbox) {
			t.Fatalf("ResolveWrite direct escape file symlink: expected ErrOutsideSandbox, got %q %v", got, err)
		}
		// Internal symlink pointing inside sandbox should still be allowed.
		internalLink := filepath.Join(allowed, "alias_ok.png")
		if err := os.Symlink(insideFile, internalLink); err == nil {
			if _, err := sb.ResolveRead(internalLink); err != nil {
				t.Fatalf("ResolveRead internal symlink should succeed: %v", err)
			}
		}
	}
}

func TestSandbox_ListFiles(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mustWrite := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	mustWrite("products/serum.png", testPNGBytes)
	mustWrite("clips/demo.mp4", testMP4Bytes)
	mustWrite("audio/narration.wav", testWAVBytes)
	mustWrite("refs/style_board.jpg", testPNGBytes)
	mustWrite(".env", []byte("SECRET=nope"))
	mustWrite("notes.txt", []byte("plain text"))
	mustWrite(".git/logo.png", testPNGBytes)

	sb, err := NewSandbox([]string{root})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}

	t.Cleanup(func() { _ = sb.Close() })
	files, err := sb.ListFiles("", 100)
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	if len(files) != 4 {
		t.Fatalf("expected 4 media files, got %d: %+v", len(files), files)
	}

	kinds := make(map[string]string, len(files))
	for _, f := range files {
		kinds[f.RelativePath] = f.Kind
	}
	expected := map[string]string{
		"products/serum.png":   "product",
		"clips/demo.mp4":       "video",
		"audio/narration.wav":  "audio",
		"refs/style_board.jpg": "reference",
	}
	for rel, wantKind := range expected {
		if gotKind := kinds[rel]; gotKind != wantKind {
			t.Errorf("file %s: expected kind %q, got %q", rel, wantKind, gotKind)
		}
	}

	// Test maxFiles cap.
	capped, err := sb.ListFiles("", 2)
	if err != nil {
		t.Fatalf("ListFiles capped: %v", err)
	}
	if len(capped) != 2 {
		t.Fatalf("expected 2 files with maxFiles=2, got %d", len(capped))
	}

	// Test outside dir listing blocked.
	if _, err := sb.ListFiles("..", 10); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("expected ErrOutsideSandbox for ListFiles('..'), got %v", err)
	}
}

func TestClient_SyncLocalAsset_DedupAndMultipartUpload(t *testing.T) {
	t.Parallel()

	sandboxDir := t.TempDir()
	outsideDir := t.TempDir()
	localPNG := filepath.Join(sandboxDir, "serum.png")
	outsidePNG := filepath.Join(outsideDir, "outside.png")
	if err := os.WriteFile(localPNG, testPNGBytes, 0o600); err != nil {
		t.Fatalf("write localPNG: %v", err)
	}
	if err := os.WriteFile(outsidePNG, testPNGBytes, 0o600); err != nil {
		t.Fatalf("write outsidePNG: %v", err)
	}

	sb, err := NewSandbox([]string{sandboxDir})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}

	const bridgeToken = "bridge-secret-token-123"
	t.Cleanup(func() { _ = sb.Close() })
	expectedSHA := sha256HexBytes(testPNGBytes)
	assetID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

	var (
		uploadCalls atomic.Int32
		commitCalls atomic.Int32
		initCalls   atomic.Int32
		uploadedRaw []byte
	)

	// Separate presigned storage server verifying multipart upload_post and NO Bearer token leak.
	storageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploadCalls.Add(1)
		if r.Method != http.MethodPost {
			t.Errorf("storage expected POST, got %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if gotAuth := r.Header.Get("Authorization"); gotAuth != "" {
			t.Errorf("SECURITY: Bearer token leaked to storage server: %q", gotAuth)
		}
		if r.ContentLength <= 0 {
			t.Errorf("expected explicit positive Content-Length for S3/MinIO POST policy, got %d", r.ContentLength)
		}
		mr, err := r.MultipartReader()
		if err != nil {
			t.Errorf("MultipartReader: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var order []string
		fields := map[string]string{}
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Errorf("NextPart: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(part)
			order = append(order, part.FormName())
			if part.FormName() == "file" {
				uploadedRaw = data
			} else {
				fields[part.FormName()] = string(data)
			}
		}
		if len(order) == 0 || order[len(order)-1] != "file" {
			t.Errorf("expected 'file' to be the final multipart field, got order=%v", order)
		}
		if fields["key"] != "workspaces/ws1/blobs/"+expectedSHA || fields["policy"] != "signed-policy-xyz" {
			t.Errorf("missing expected upload_post form_fields: %+v", fields)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer storageSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bridgeToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/assets/init":
			n := initCalls.Add(1)
			var req struct {
				Kind      string `json:"kind"`
				Name      string `json:"name"`
				SHA256    string `json:"sha256"`
				SizeBytes int64  `json:"size_bytes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode init req: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.SHA256 != expectedSHA || req.SizeBytes != int64(len(testPNGBytes)) {
				t.Errorf("unexpected sha/size: %+v", req)
			}
			if n == 1 {
				_ = json.NewEncoder(w).Encode(InitUploadResponse{
					Asset: SubjectAsset{
						ID:        assetID,
						Kind:      req.Kind,
						Name:      req.Name,
						SHA256:    req.SHA256,
						SizeBytes: req.SizeBytes,
						Status:    "PENDING",
					},
					Deduplicated: false,
					UploadPost: &PresignedPost{
						URL: storageSrv.URL + "/upload",
						FormFields: map[string]string{
							"key":    "workspaces/ws1/blobs/" + expectedSHA,
							"policy": "signed-policy-xyz",
						},
						MaxBytes: int64(len(testPNGBytes)),
					},
				})
				return
			}
			// Second call: deduplicated!
			_ = json.NewEncoder(w).Encode(InitUploadResponse{
				Asset: SubjectAsset{
					ID:        assetID,
					Kind:      req.Kind,
					Name:      req.Name,
					SHA256:    req.SHA256,
					MIMEType:  "image/png",
					SizeBytes: req.SizeBytes,
					Status:    "READY",
				},
				Deduplicated: true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/assets/"+assetID+"/commit":
			commitCalls.Add(1)
			_ = json.NewEncoder(w).Encode(SubjectAsset{
				ID:        assetID,
				Kind:      "product",
				Name:      "serum.png",
				SHA256:    expectedSHA,
				MIMEType:  "image/png",
				SizeBytes: int64(len(testPNGBytes)),
				Status:    "READY",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	cli, err := NewClient(ClientConfig{
		APIURL:       apiSrv.URL,
		PublicWebURL: "http://127.0.0.1:15173",
		Token:        bridgeToken,
		HTTPClient:   apiSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	// Outside sandbox must fail BEFORE any HTTP call.
	if _, err := cli.SyncLocalAsset(ctx, sb, outsidePNG, "product", ""); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("expected ErrOutsideSandbox for outside file, got %v", err)
	}
	if initCalls.Load() != 0 {
		t.Fatalf("expected 0 API calls when sandbox rejected file, got %d", initCalls.Load())
	}

	// First sync: uploads via upload_post and calls commit.
	res1, err := cli.SyncLocalAsset(ctx, sb, "serum.png", "", "")
	if err != nil {
		t.Fatalf("first SyncLocalAsset failed: %v", err)
	}
	if res1.Deduplicated || !res1.Uploaded || res1.Asset.Status != "READY" {
		t.Fatalf("unexpected first sync result: %+v", res1)
	}
	if !bytes.Equal(uploadedRaw, testPNGBytes) {
		t.Fatalf("uploaded bytes mismatch: got %d bytes", len(uploadedRaw))
	}
	if uploadCalls.Load() != 1 || commitCalls.Load() != 1 {
		t.Fatalf("expected upload=1 commit=1, got upload=%d commit=%d", uploadCalls.Load(), commitCalls.Load())
	}

	// Second sync: SHA-256 deduplicated -> skips upload and skips commit!
	res2, err := cli.SyncLocalAsset(ctx, sb, localPNG, "product", "serum-copy.png")
	if err != nil {
		t.Fatalf("second SyncLocalAsset failed: %v", err)
	}
	if !res2.Deduplicated || res2.Uploaded || res2.Asset.ID != assetID {
		t.Fatalf("unexpected dedup result: %+v", res2)
	}
	if uploadCalls.Load() != 1 || commitCalls.Load() != 1 {
		t.Fatalf("dedup must skip upload and commit; got upload=%d commit=%d", uploadCalls.Load(), commitCalls.Load())
	}
}

func TestClient_OrderFlow_And_DownloadOutput(t *testing.T) {
	t.Parallel()

	sandboxDir := t.TempDir()
	outsideDir := t.TempDir()
	sb, err := NewSandbox([]string{sandboxDir})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}

	const (
		bridgeToken = "bridge-token-order-flow"
		webURL      = "http://127.0.0.1:15173"
		orderID     = "22222222-2222-4222-8222-222222222222"
	)
	t.Cleanup(func() { _ = sb.Close() })

	var (
		downloadHits atomic.Int32
		orderStatus  = OrderStatusPreviewReady
	)

	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloadHits.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("SECURITY: Bearer token leaked on media download")
		}
		switch r.URL.Path {
		case "/preview.mp4":
			_, _ = w.Write(testMP4Bytes)
		case "/final.mp4":
			_, _ = w.Write(append(append([]byte{}, testMP4Bytes...), []byte("FINAL")...))
		case "/huge.mp4":
			_, _ = w.Write(bytes.Repeat([]byte("A"), 256))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mediaSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+bridgeToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/catalog/templates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"templates": []Template{{
					ID:               "11111111-1111-4111-8111-111111111001",
					Slug:             "meme-office-counter-twist",
					LineSlug:         "meme-puppet-v1",
					Title:            "職場反轉三拍迷因短片",
					Category:         r.URL.Query().Get("category"),
					Aspect:           "9:16",
					EstimatedCredits: 9,
					Active:           true,
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orders":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(OrderDetail{
				Order: Order{ID: orderID, LineSlug: "meme-puppet-v1", Status: OrderStatusDraft, Aspect: "9:16"},
				CurrentRevision: OrderRevision{
					ID:           "33333333-3333-4333-8333-333333333333",
					OrderID:      orderID,
					RevNo:        1,
					QuoteCredits: 9,
					QuoteHash:    "hash123",
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orders/"+orderID+"/preview":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(JobStep{
				ID:      "44444444-4444-4444-8444-444444444444",
				OrderID: orderID,
				Mode:    "PREVIEW",
				Status:  "QUEUED",
				NoSpend: true,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orders/"+orderID:
			_ = json.NewEncoder(w).Encode(OrderDetail{
				Order: Order{ID: orderID, LineSlug: "meme-puppet-v1", Status: orderStatus, Aspect: "9:16"},
				CurrentRevision: OrderRevision{
					ID:           "33333333-3333-4333-8333-333333333333",
					OrderID:      orderID,
					RevNo:        1,
					QuoteCredits: 9,
					QuoteHash:    "hash123",
				},
				PreviewURL: mediaSrv.URL + "/preview.mp4",
				OutputURL:  mediaSrv.URL + "/final.mp4",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orders/huge-order":
			_ = json.NewEncoder(w).Encode(OrderDetail{
				Order:     Order{ID: "huge-order", Status: OrderStatusCompleted},
				OutputURL: mediaSrv.URL + "/huge.mp4",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	cli, err := NewClient(ClientConfig{
		APIURL:           apiSrv.URL,
		PublicWebURL:     webURL,
		Token:            bridgeToken,
		HTTPClient:       apiSrv.Client(),
		MaxDownloadBytes: 128, // Small cap to test bounded LimitReader cleanly without large allocations.
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()

	tmpls, err := cli.ListTemplates(ctx, "meme")
	if err != nil || len(tmpls) != 1 || tmpls[0].Category != "meme" {
		t.Fatalf("ListTemplates failed: err=%v tmpls=%+v", err, tmpls)
	}

	created, err := cli.CreateOrder(ctx, CreateOrderRequest{TemplateSlug: "meme-office-counter-twist"})
	if err != nil || created.Order.ID != orderID || created.WorkbenchApproveURL != "" {
		t.Fatalf("CreateOrder unexpected: err=%v detail=%+v", err, created)
	}

	job, err := cli.RequestPreview(ctx, orderID)
	if err != nil || job.Status != "QUEUED" || !job.NoSpend {
		t.Fatalf("RequestPreview unexpected: err=%v job=%+v", err, job)
	}

	detail, err := cli.GetOrder(ctx, orderID)
	if err != nil {
		t.Fatalf("GetOrder failed: %v", err)
	}
	wantApproveURL := webURL + "/orders/" + orderID
	if detail.WorkbenchApproveURL != wantApproveURL {
		t.Fatalf("expected WorkbenchApproveURL=%q, got %q", wantApproveURL, detail.WorkbenchApproveURL)
	}
	if detail.HumanApprovalNotice == "" {
		t.Fatalf("expected HumanApprovalNotice on PREVIEW_READY order")
	}

	// Download outside sandbox must be refused BEFORE downloading.
	if _, err := cli.DownloadOutput(ctx, sb, orderID, "output", "../escape.mp4"); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("expected ErrOutsideSandbox for relative escape download, got %v", err)
	}
	if _, err := cli.DownloadOutput(ctx, sb, orderID, "output", filepath.Join(outsideDir, "escape.mp4")); !errors.Is(err, ErrOutsideSandbox) {
		t.Fatalf("expected ErrOutsideSandbox for absolute outside download, got %v", err)
	}
	if downloadHits.Load() != 0 {
		t.Fatalf("expected 0 media download attempts after sandbox rejections, got %d", downloadHits.Load())
	}

	// Valid download inside sandbox (nested relative path).
	dl, err := cli.DownloadOutput(ctx, sb, orderID, "output", filepath.Join("renders", "out.mp4"))
	if err != nil {
		t.Fatalf("DownloadOutput failed: %v", err)
	}
	wantBytes := append(append([]byte{}, testMP4Bytes...), []byte("FINAL")...)
	gotBytes, err := os.ReadFile(dl.LocalPath)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("downloaded content mismatch")
	}
	if dl.SHA256 != sha256HexBytes(wantBytes) || dl.SizeBytes != int64(len(wantBytes)) {
		t.Fatalf("unexpected DownloadResult metadata: %+v", dl)
	}

	// Ensure no leftover .tmp files remain after atomic rename.
	entries, err := os.ReadDir(filepath.Dir(dl.LocalPath))
	if err != nil {
		t.Fatalf("readdir renders: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("found leftover temp file %q", e.Name())
		}
	}

	// Oversized stream (> 128 byte test limit) must fail with ErrDownloadTooLarge and leave no file.
	hugeDest := filepath.Join("renders", "huge.mp4")
	if _, err := cli.DownloadOutput(ctx, sb, "huge-order", "output", hugeDest); !errors.Is(err, ErrDownloadTooLarge) {
		t.Fatalf("expected ErrDownloadTooLarge, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(sandboxDir, hugeDest)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized destination file should not exist, stat err=%v", err)
	}
}

func TestMCPServer_SevenTools_NoSpendApprove_EndToEnd(t *testing.T) {
	t.Parallel()

	sandboxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sandboxDir, "hero.png"), testPNGBytes, 0o600); err != nil {
		t.Fatalf("write hero.png: %v", err)
	}
	sb, err := NewSandbox([]string{sandboxDir})
	if err != nil {
		t.Fatalf("NewSandbox: %v", err)
	}

	const (
		bridgeToken = "mcp-test-token"
		webURL      = "http://127.0.0.1:15173"
		orderID     = "55555555-5555-4555-8555-555555555555"
	)
	t.Cleanup(func() { _ = sb.Close() })

	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testMP4Bytes)
	}))
	defer mediaSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/catalog/templates":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"templates": []Template{{ID: "t1", Slug: "meme-office-counter-twist", LineSlug: "meme-puppet-v1", Title: "Demo", Category: "meme", Aspect: "9:16", EstimatedCredits: 9, Active: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/assets/init":
			_ = json.NewEncoder(w).Encode(InitUploadResponse{
				Asset:        SubjectAsset{ID: "a1", Kind: "product", Name: "hero.png", SHA256: sha256HexBytes(testPNGBytes), MIMEType: "image/png", SizeBytes: int64(len(testPNGBytes)), Status: "READY"},
				Deduplicated: true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orders":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(OrderDetail{
				Order:           Order{ID: orderID, LineSlug: "meme-puppet-v1", Status: OrderStatusDraft, Aspect: "9:16"},
				CurrentRevision: OrderRevision{ID: "r1", OrderID: orderID, RevNo: 1, QuoteCredits: 9, QuoteHash: "qh1"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orders/"+orderID+"/preview":
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(JobStep{ID: "j1", OrderID: orderID, Mode: "PREVIEW", Status: "QUEUED", NoSpend: true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orders/"+orderID:
			_ = json.NewEncoder(w).Encode(OrderDetail{
				Order:           Order{ID: orderID, LineSlug: "meme-puppet-v1", Status: OrderStatusPreviewReady, Aspect: "9:16"},
				CurrentRevision: OrderRevision{ID: "r1", OrderID: orderID, RevNo: 1, QuoteCredits: 9, QuoteHash: "qh1"},
				PreviewURL:      mediaSrv.URL + "/preview.mp4",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	cli, err := NewClient(ClientConfig{
		APIURL:       apiSrv.URL,
		PublicWebURL: webURL,
		Token:        bridgeToken,
		HTTPClient:   apiSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	srv, err := NewMCPServer(cli, sb, "test-v1")
	if err != nil {
		t.Fatalf("NewMCPServer: %v", err)
	}

	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatalf("server.Connect: %v", err)
	}

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	expectedTools := map[string]bool{
		"studio_list_templates":    true,
		"studio_list_local_files":  true,
		"studio_sync_local_asset":  true,
		"studio_create_order":      true,
		"studio_request_preview":   true,
		"studio_get_order":         true,
		"studio_download_output":   true,
		"studio_list_packs":        true,
		"studio_project_manage":    true,
		"studio_project_write_doc": true,
		"studio_library_manage":    true,
		"studio_shot_manage":       true,
		"studio_project_compose":   true,
	}
	if len(listRes.Tools) != len(expectedTools) {
		t.Fatalf("expected exactly %d tools, got %d", len(expectedTools), len(listRes.Tools))
	}
	seen := make(map[string]bool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		lower := strings.ToLower(tool.Name)
		if strings.Contains(lower, "approve") || strings.Contains(lower, "spend") || strings.Contains(lower, "reserve") {
			t.Fatalf("SECURITY VIOLATION: forbidden spend tool registered: %q", tool.Name)
		}
		if !expectedTools[tool.Name] {
			t.Fatalf("unexpected tool registered: %q", tool.Name)
		}
		seen[tool.Name] = true
	}
	for name := range expectedTools {
		if !seen[name] {
			t.Fatalf("missing required MCP tool %q", name)
		}
	}

	// Exercise all 7 tools over MCP wire protocol.
	callOK := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("CallTool(%s) protocol error: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("CallTool(%s) returned tool error: %+v", name, res.Content)
		}
		return res
	}

	callOK("studio_list_templates", map[string]any{"category": "meme"})
	callOK("studio_list_local_files", map[string]any{"max_files": 20})
	callOK("studio_sync_local_asset", map[string]any{"local_path": "hero.png"})
	callOK("studio_create_order", map[string]any{"template_slug": "meme-office-counter-twist"})
	callOK("studio_request_preview", map[string]any{"order_id": orderID})

	getOrderRes := callOK("studio_get_order", map[string]any{"order_id": orderID})
	rawOrderText := getOrderRes.Content[0].(*mcp.TextContent).Text
	wantURL := webURL + "/orders/" + orderID
	if !strings.Contains(rawOrderText, wantURL) || !strings.Contains(strings.ToLower(rawOrderText), "human") {
		t.Fatalf("studio_get_order must surface workbench_approve_url and human-click notice; got: %s", rawOrderText)
	}

	callOK("studio_download_output", map[string]any{
		"order_id":  orderID,
		"which":     "preview",
		"dest_path": "preview_local.mp4",
	})
	if _, err := os.Stat(filepath.Join(sandboxDir, "preview_local.mp4")); err != nil {
		t.Fatalf("expected downloaded preview file inside sandbox: %v", err)
	}

	// Traversal through MCP tool must return IsError=true.
	badRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "studio_sync_local_asset",
		Arguments: map[string]any{"local_path": "../outside.png"},
	})
	if err != nil {
		t.Fatalf("unexpected protocol error on sandbox denial: %v", err)
	}
	if !badRes.IsError {
		t.Fatalf("expected IsError=true when calling studio_sync_local_asset outside sandbox")
	}
}

func TestInstallCodexMCPConfig_MergeAndOneTimeBackup(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	allowDir := filepath.Join(tmp, "assets")
	if err := os.MkdirAll(allowDir, 0o755); err != nil {
		t.Fatalf("mkdir allowDir: %v", err)
	}

	// 1. Fresh file creation (no .bak written).
	freshCfg := filepath.Join(tmp, "nested", "fresh-mcp.json")
	resFresh, err := InstallCodexMCPConfig(freshCfg, `C:\example\bin\studio-bridge.exe`, "http://127.0.0.1:18080", "http://127.0.0.1:15173", "tok-fresh", []string{allowDir})
	if err != nil {
		t.Fatalf("InstallCodexMCPConfig fresh: %v", err)
	}
	if resFresh.BackupCreated {
		t.Fatalf("fresh install should not create a backup")
	}
	if _, err := os.Stat(freshCfg + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected .bak on fresh install: %v", err)
	}

	// 2. Existing config with other top-level keys and existing MCP servers.
	cfgPath := filepath.Join(tmp, "mcp.json")
	originalJSON := "{\n  \"theme\": \"dark\",\n  \"mcpServers\": {\n    \"existing-tool\": {\n      \"command\": \"node\",\n      \"args\": [\"server.js\"]\n    }\n  }\n}\n"
	if err := os.WriteFile(cfgPath, []byte(originalJSON), 0o600); err != nil {
		t.Fatalf("write existing config: %v", err)
	}

	res1, err := InstallCodexMCPConfig(cfgPath, `C:\example\bin\studio-bridge.exe`, "http://127.0.0.1:18080", "http://127.0.0.1:15173", "tok-1", []string{allowDir})
	if err != nil {
		t.Fatalf("InstallCodexMCPConfig merge #1: %v", err)
	}
	if !res1.BackupCreated || res1.BackupPath != cfgPath+".bak" {
		t.Fatalf("expected one-time backup created, got %+v", res1)
	}
	bakBytes, err := os.ReadFile(res1.BackupPath)
	if err != nil || string(bakBytes) != originalJSON {
		t.Fatalf("backup mismatch: err=%v got=%q", err, string(bakBytes))
	}

	rawMerged, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read merged config: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawMerged, &parsed); err != nil {
		t.Fatalf("unmarshal merged config: %v", err)
	}
	if parsed["theme"] != "dark" {
		t.Fatalf("top-level key 'theme' was clobbered: %+v", parsed)
	}
	servers := parsed["mcpServers"].(map[string]any)
	if _, ok := servers["existing-tool"]; !ok {
		t.Fatalf("existing MCP server 'existing-tool' was clobbered: %+v", servers)
	}
	hubEntry := servers["studio-hub"].(map[string]any)
	envMap := hubEntry["env"].(map[string]any)
	if envMap["STUDIO_BRIDGE_TOKEN"] != "tok-1" {
		t.Fatalf("expected STUDIO_BRIDGE_TOKEN='tok-1', got %+v", envMap)
	}

	// 3. Second update must preserve existing-tool AND NOT overwrite the original one-time .bak.
	res2, err := InstallCodexMCPConfig(cfgPath, `C:\example\bin\studio-bridge.exe`, "http://127.0.0.1:18080", "http://127.0.0.1:15173", "tok-2", []string{allowDir})
	if err != nil {
		t.Fatalf("InstallCodexMCPConfig merge #2: %v", err)
	}
	if res2.BackupCreated {
		t.Fatalf("second update must not recreate/overwrite one-time .bak")
	}
	bakBytes2, err := os.ReadFile(cfgPath + ".bak")
	if err != nil || string(bakBytes2) != originalJSON {
		t.Fatalf("original one-time backup was overwritten!")
	}

	rawMerged2, _ := os.ReadFile(cfgPath)
	var parsed2 map[string]any
	_ = json.Unmarshal(rawMerged2, &parsed2)
	servers2 := parsed2["mcpServers"].(map[string]any)
	if _, ok := servers2["existing-tool"]; !ok {
		t.Fatalf("existing-tool lost on second update")
	}
	if servers2["studio-hub"].(map[string]any)["env"].(map[string]any)["STUDIO_BRIDGE_TOKEN"] != "tok-2" {
		t.Fatalf("expected updated token 'tok-2'")
	}

	// 4. Invalid JSON existing config must fail safely without overwriting.
	corruptCfg := filepath.Join(tmp, "corrupt.json")
	if err := os.WriteFile(corruptCfg, []byte("{not valid json"), 0o600); err != nil {
		t.Fatalf("write corruptCfg: %v", err)
	}
	if _, err := InstallCodexMCPConfig(corruptCfg, "studio-bridge", "http://127.0.0.1:18080", "", "tok", []string{allowDir}); err == nil {
		t.Fatalf("expected error on corrupt existing JSON")
	}
}
