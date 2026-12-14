package pack

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/studio-hub/studio-hub/packs"
)

var (
	ErrPackNotFound = errors.New("workflow pack not found")
	ErrInvalidPack  = errors.New("invalid workflow pack manifest")
)

type DocTabSpec struct {
	Kind        string `json:"kind"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

type ShotTemplateSpec struct {
	ShotKey    string         `json:"shot_key"`
	Title      string         `json:"title"`
	Track      string         `json:"track"`
	DurationMs int            `json:"duration_ms"`
	Capability string         `json:"capability"`
	Provider   string         `json:"provider"`
	Prompt     string         `json:"prompt"`
	Narration  string         `json:"narration"`
	Params     map[string]any `json:"params,omitempty"`
}

type PackSpec struct {
	Slug              string             `json:"slug"`
	Version           string             `json:"version"`
	Name              string             `json:"name"`
	Category          string             `json:"category"`
	Tagline           string             `json:"tagline"`
	DefaultAspect     string             `json:"default_aspect"`
	SupportedAspects  []string           `json:"supported_aspects"`
	ComposeCapability string             `json:"compose_capability"`
	DocTabs           []DocTabSpec       `json:"doc_tabs"`
	DefaultDocs       map[string]string  `json:"default_docs"`
	DefaultShots      []ShotTemplateSpec `json:"default_shots"`
	Source            string             `json:"source,omitempty"` // "builtin" or "filesystem"
}

// Registry serves loosely-coupled, hot-overridable workflow packs.
// Embedded packs provide guaranteed standalone boot; files under PacksDir override or extend them.
type Registry struct {
	bySlug map[string]PackSpec
	order  []string
}

// Load reads embedded starter packs and overlays any pack.json files found under dir (if non-empty and existing).
func Load(dir string) (*Registry, error) {
	reg := &Registry{
		bySlug: make(map[string]PackSpec),
	}

	if err := reg.loadFromFS(packs.BuiltinFS, "builtin"); err != nil {
		return nil, fmt.Errorf("load embedded packs: %w", err)
	}

	trimmed := strings.TrimSpace(dir)
	if trimmed != "" {
		if st, err := os.Stat(trimmed); err == nil && st.IsDir() {
			if err := reg.loadFromDir(trimmed); err != nil {
				return nil, fmt.Errorf("load packs from %s: %w", trimmed, err)
			}
		}
	}

	reg.rebuildOrder()
	return reg, nil
}

func (r *Registry) loadFromFS(fsys fs.FS, source string) error {
	matches, err := fs.Glob(fsys, "*/pack.json")
	if err != nil {
		return err
	}
	for _, m := range matches {
		raw, err := fs.ReadFile(fsys, m)
		if err != nil {
			return fmt.Errorf("read %s: %w", m, err)
		}
		spec, err := parseAndValidate(raw, source)
		if err != nil {
			return fmt.Errorf("%s: %w", m, err)
		}
		r.bySlug[spec.Slug] = spec
	}
	return nil
}

func (r *Registry) loadFromDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		manifestPath := filepath.Join(dir, entry.Name(), "pack.json")
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		spec, err := parseAndValidate(raw, "filesystem")
		if err != nil {
			return fmt.Errorf("%s: %w", manifestPath, err)
		}
		r.bySlug[spec.Slug] = spec
	}
	return nil
}

func parseAndValidate(raw []byte, source string) (PackSpec, error) {
	var spec PackSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return PackSpec{}, fmt.Errorf("%w: %v", ErrInvalidPack, err)
	}
	spec.Slug = strings.TrimSpace(spec.Slug)
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Category = strings.TrimSpace(spec.Category)
	spec.DefaultAspect = strings.TrimSpace(spec.DefaultAspect)
	spec.ComposeCapability = strings.TrimSpace(spec.ComposeCapability)
	if spec.ComposeCapability == "" {
		spec.ComposeCapability = "studio.compose"
	}
	if spec.Slug == "" || spec.Name == "" {
		return PackSpec{}, fmt.Errorf("%w: slug and name are required", ErrInvalidPack)
	}
	if len(spec.SupportedAspects) == 0 {
		if spec.DefaultAspect == "" {
			spec.DefaultAspect = "9:16"
		}
		spec.SupportedAspects = []string{spec.DefaultAspect}
	}
	if spec.DefaultAspect == "" {
		spec.DefaultAspect = spec.SupportedAspects[0]
	}
	for i := range spec.DefaultShots {
		s := &spec.DefaultShots[i]
		s.ShotKey = strings.TrimSpace(s.ShotKey)
		if s.ShotKey == "" {
			return PackSpec{}, fmt.Errorf("%w: default_shots[%d] missing shot_key", ErrInvalidPack, i)
		}
		if s.Track == "" {
			s.Track = "video"
		}
		if s.DurationMs < 500 || s.DurationMs > 60000 {
			s.DurationMs = 3000
		}
		if s.Capability == "" {
			s.Capability = "studio.card"
		}
		if s.Provider == "" {
			s.Provider = "builtin_studio"
		}
	}
	spec.Source = source
	return spec, nil
}

func (r *Registry) rebuildOrder() {
	order := make([]string, 0, len(r.bySlug))
	for slug := range r.bySlug {
		order = append(order, slug)
	}
	sort.Strings(order)
	r.order = order
}

func (r *Registry) List(category string) []PackSpec {
	cat := strings.TrimSpace(category)
	out := make([]PackSpec, 0, len(r.order))
	for _, slug := range r.order {
		p := r.bySlug[slug]
		if cat != "" && p.Category != cat {
			continue
		}
		out = append(out, p)
	}
	return out
}

func (r *Registry) Get(slug string) (PackSpec, error) {
	p, ok := r.bySlug[strings.TrimSpace(slug)]
	if !ok {
		return PackSpec{}, fmt.Errorf("%w: %s", ErrPackNotFound, slug)
	}
	return p, nil
}

func (p PackSpec) SupportsAspect(aspect string) bool {
	for _, a := range p.SupportedAspects {
		if a == aspect {
			return true
		}
	}
	return false
}
