package pack

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegistry_EmbeddedDefaultsAndHotOverride(t *testing.T) {
	t.Parallel()

	// Embedded fallback works with empty or missing directory (standalone binary guarantee).
	reg, err := Load("")
	if err != nil {
		t.Fatalf("Load embedded packs failed: %v", err)
	}
	all := reg.List("")
	if len(all) < 4 {
		t.Fatalf("expected >=4 starter packs, got %d", len(all))
	}
	for _, slug := range []string{"meme-short", "explainer-short", "ad-short", "drama-short"} {
		p, err := reg.Get(slug)
		if err != nil {
			t.Fatalf("expected starter pack %q: %v", slug, err)
		}
		if len(p.DefaultShots) < 3 {
			t.Fatalf("pack %q expected >=3 starter shots, got %d", slug, len(p.DefaultShots))
		}
		if p.ComposeCapability == "" {
			t.Fatalf("pack %q missing compose_capability", slug)
		}
	}

	// Filesystem hot-override adds a custom pack without touching Go code.
	tmp := t.TempDir()
	customDir := filepath.Join(tmp, "custom-vlog")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"slug": "custom-vlog",
		"version": "2.0.0",
		"name": "自訂 Vlog 短包",
		"category": "youtube",
		"default_aspect": "16:9",
		"supported_aspects": ["16:9"],
		"doc_tabs": [{"kind": "script", "label": "腳本", "description": "自訂腳本"}],
		"default_docs": {"script": "Hello custom pack"},
		"default_shots": [{"shot_key": "S01", "title": "開場", "duration_ms": 2500, "prompt": "開場畫面"}]
	}`
	if err := os.WriteFile(filepath.Join(customDir, "pack.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	overridden, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load with custom dir failed: %v", err)
	}
	custom, err := overridden.Get("custom-vlog")
	if err != nil {
		t.Fatalf("expected custom-vlog pack: %v", err)
	}
	if custom.Source != "filesystem" || custom.DefaultShots[0].Capability != "studio.card" {
		t.Fatalf("unexpected custom pack: %+v", custom)
	}
}
