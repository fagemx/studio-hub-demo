package bridge

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type PackSummary struct {
	Slug              string           `json:"slug"`
	Version           string           `json:"version"`
	Name              string           `json:"name"`
	Category          string           `json:"category"`
	Tagline           string           `json:"tagline"`
	DefaultAspect     string           `json:"default_aspect"`
	SupportedAspects  []string         `json:"supported_aspects"`
	ComposeCapability string           `json:"compose_capability"`
	DocTabs           []map[string]any `json:"doc_tabs,omitempty"`
}

func (c *Client) ListPacks(ctx context.Context, category string) ([]PackSummary, error) {
	path := "/api/v1/packs"
	if cat := strings.TrimSpace(category); cat != "" {
		path += "?category=" + url.QueryEscape(cat)
	}
	var resp struct {
		Packs []PackSummary `json:"packs"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Packs == nil {
		return []PackSummary{}, nil
	}
	return resp.Packs, nil
}

func (c *Client) ListProjects(ctx context.Context, limit int) ([]map[string]any, error) {
	path := "/api/v1/projects"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var resp struct {
		Projects []map[string]any `json:"projects"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Projects == nil {
		return []map[string]any{}, nil
	}
	return resp.Projects, nil
}

func (c *Client) CreateProject(ctx context.Context, packSlug, title, aspect string) (map[string]any, error) {
	if strings.TrimSpace(packSlug) == "" {
		return nil, errors.New("pack_slug is required")
	}
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/projects", map[string]any{
		"pack_slug": strings.TrimSpace(packSlug),
		"title":     strings.TrimSpace(title),
		"aspect":    strings.TrimSpace(aspect),
	}, &out)
	return out, err
}

func (c *Client) GetProject(ctx context.Context, projectID string) (map[string]any, error) {
	pid := strings.TrimSpace(projectID)
	if pid == "" {
		return nil, errors.New("project_id is required")
	}
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/projects/"+url.PathEscape(pid), nil, &out)
	return out, err
}

func (c *Client) PutProjectDoc(ctx context.Context, projectID, docKind, title, contentMD string, structured map[string]any) (map[string]any, error) {
	pid := strings.TrimSpace(projectID)
	kind := strings.TrimSpace(docKind)
	if pid == "" || kind == "" {
		return nil, errors.New("project_id and doc_kind are required")
	}
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPut, "/api/v1/projects/"+url.PathEscape(pid)+"/docs/"+url.PathEscape(kind), map[string]any{
		"title":      title,
		"content_md": contentMD,
		"structured": structured,
	}, &out)
	return out, err
}

func (c *Client) ListLibraryItems(ctx context.Context, kind string) ([]map[string]any, error) {
	path := "/api/v1/library"
	if k := strings.TrimSpace(kind); k != "" {
		path += "?kind=" + url.QueryEscape(k)
	}
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	if resp.Items == nil {
		return []map[string]any{}, nil
	}
	return resp.Items, nil
}

func (c *Client) CreateLibraryItem(ctx context.Context, body map[string]any) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/library", body, &out)
	return out, err
}

func (c *Client) UpdateShot(ctx context.Context, projectID, shotID string, body map[string]any) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPatch, "/api/v1/projects/"+url.PathEscape(projectID)+"/shots/"+url.PathEscape(shotID), body, &out)
	return out, err
}

func (c *Client) DispatchShotTake(ctx context.Context, projectID, shotID string, body map[string]any) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(projectID)+"/shots/"+url.PathEscape(shotID)+"/takes", body, &out)
	return out, err
}

func (c *Client) AttachShotTake(ctx context.Context, projectID, shotID string, body map[string]any) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(projectID)+"/shots/"+url.PathEscape(shotID)+"/takes/attach", body, &out)
	return out, err
}

func (c *Client) ExportHandoffPack(ctx context.Context, projectID, shotID, provider string) (map[string]any, error) {
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/shots/" + url.PathEscape(shotID) + "/handoff-pack"
	if p := strings.TrimSpace(provider); p != "" {
		path += "?provider=" + url.QueryEscape(p)
	}
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) SelectActiveTake(ctx context.Context, projectID, shotID, takeID string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(projectID)+"/shots/"+url.PathEscape(shotID)+"/select-take", map[string]any{
		"take_id": strings.TrimSpace(takeID),
	}, &out)
	return out, err
}

func (c *Client) ComposeProject(ctx context.Context, projectID string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/projects/"+url.PathEscape(projectID)+"/compose", map[string]any{}, &out)
	return out, err
}
