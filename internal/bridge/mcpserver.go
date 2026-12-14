package bridge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const bridgeInstructions = `Studio Hub local bridge connects local media assets inside explicitly allow-listed sandbox directories to Studio Hub.
Security policy:
1. All local filesystem reads and writes are strictly confined to the configured allow-dir sandbox.
2. Spend Gate: Paid render approval is strictly restricted to the human user in the browser workbench. NEVER attempt to bypass spend confirmation; when an order reaches PREVIEW_READY, present workbench_approve_url to the human user so they can review the preview and click Approve Spend in their browser.`

type ListTemplatesInput struct {
	Category string `json:"category,omitempty" jsonschema:"Optional studio category filter (meme, youtube, ecom, drama)"`
}

type ListTemplatesOutput struct {
	Templates []Template `json:"templates" jsonschema:"Matching active Studio Hub templates"`
}

type ListLocalFilesInput struct {
	Dir      string `json:"dir,omitempty" jsonschema:"Optional directory inside the sandbox to list (defaults to all allowed roots)"`
	MaxFiles int    `json:"max_files,omitempty" jsonschema:"Maximum number of media files to return (default 100, max 500)"`
}

type ListLocalFilesOutput struct {
	AllowedRoots []string    `json:"allowed_roots" jsonschema:"Configured sandbox root directories"`
	Files        []LocalFile `json:"files" jsonschema:"Discovered media files inside the sandbox"`
}

type SyncLocalAssetInput struct {
	LocalPath string `json:"local_path" jsonschema:"Absolute path or sandbox-relative path to the local media file"`
	Kind      string `json:"kind,omitempty" jsonschema:"Optional asset kind (product, character, voice, audio, video, brand_theme, reference); auto-inferred when omitted"`
	Name      string `json:"name,omitempty" jsonschema:"Optional display name; defaults to the file base name"`
}

type RequestPreviewInput struct {
	OrderID string `json:"order_id" jsonschema:"Order UUID returned by studio_create_order"`
}

type GetOrderInput struct {
	OrderID string `json:"order_id" jsonschema:"Order UUID to inspect"`
}

type GetOrderOutput struct {
	Order                    Order           `json:"order" jsonschema:"Current order state"`
	CurrentRevision          OrderRevision   `json:"current_revision" jsonschema:"Active immutable revision and credit quote"`
	Revisions                []OrderRevision `json:"revisions,omitempty" jsonschema:"All order revisions"`
	Jobs                     []JobStep       `json:"jobs,omitempty" jsonschema:"Execution jobs for this order"`
	PreviewURL               string          `json:"preview_url,omitempty" jsonschema:"Presigned URL for the free preview video when ready"`
	OutputURL                string          `json:"output_url,omitempty" jsonschema:"Presigned URL for the final paid output video when completed"`
	WorkbenchApproveURL      string          `json:"workbench_approve_url,omitempty" jsonschema:"Browser URL where the human user must click Approve Spend when status is PREVIEW_READY"`
	PaidConfirmationRequired bool            `json:"paid_confirmation_required" jsonschema:"True when status is PREVIEW_READY and human browser approval is required before paid rendering"`
	PaidConfirmationGuidance string          `json:"paid_confirmation_guidance" jsonschema:"Explicit guidance stating paid confirmation must be clicked by the human at workbench_approve_url"`
}

type DownloadOutputInput struct {
	OrderID  string `json:"order_id" jsonschema:"Order UUID"`
	Which    string `json:"which,omitempty" jsonschema:"Artifact to download: 'preview' or 'output' (defaults to 'output' if available, else 'preview')"`
	DestPath string `json:"dest_path,omitempty" jsonschema:"Destination file path (relative to first sandbox root or absolute path inside sandbox)"`
}

type ListPacksInput struct {
	Category string `json:"category,omitempty" jsonschema:"Optional category filter (meme, youtube, ecom, drama)"`
}

type ListPacksOutput struct {
	Packs []PackSummary `json:"packs" jsonschema:"Available hot-swappable Studio Hub workflow packs"`
}

type ProjectManageInput struct {
	Action    string `json:"action" jsonschema:"Operation: 'list', 'create', or 'get'"`
	ProjectID string `json:"project_id,omitempty" jsonschema:"Project UUID (required for 'get')"`
	PackSlug  string `json:"pack_slug,omitempty" jsonschema:"Workflow pack slug (required for 'create', e.g., meme-short, explainer-short, ad-short, drama-short)"`
	Title     string `json:"title,omitempty" jsonschema:"Optional project title when creating"`
	Aspect    string `json:"aspect,omitempty" jsonschema:"Optional aspect ratio (9:16, 16:9, 1:1)"`
}

type ProjectManageOutput struct {
	Projects []map[string]any `json:"projects,omitempty" jsonschema:"Project summaries when action=list"`
	Detail   map[string]any   `json:"detail,omitempty" jsonschema:"Project detail with docs, shots, takes, and master URL when action=create|get"`
}

type ProjectWriteDocInput struct {
	ProjectID  string         `json:"project_id" jsonschema:"Target project UUID"`
	DocKind    string         `json:"doc_kind" jsonschema:"Document kind: research, brief, outline, script, storyboard, timeline, or notes"`
	Title      string         `json:"title,omitempty" jsonschema:"Document heading/title"`
	ContentMD  string         `json:"content_md" jsonschema:"Markdown content written from local Codex/research"`
	Structured map[string]any `json:"structured,omitempty" jsonschema:"Optional structured JSON metadata (metrics, slots, hooks)"`
}

type LibraryManageInput struct {
	Action         string         `json:"action" jsonschema:"Operation: 'list' or 'create'"`
	Kind           string         `json:"kind,omitempty" jsonschema:"Library item kind: character, voice, hook_card, style_card, or brand_kit"`
	Name           string         `json:"name,omitempty" jsonschema:"Display name (required for create)"`
	Summary        string         `json:"summary,omitempty" jsonschema:"Short description"`
	Tags           []string       `json:"tags,omitempty" jsonschema:"Optional tags"`
	Spec           map[string]any `json:"spec,omitempty" jsonschema:"Structured spec (e.g., appearance_prompt for character, provider/speed for voice)"`
	PrimaryAssetID string         `json:"primary_asset_id,omitempty" jsonschema:"Optional READY subject_asset UUID from studio_sync_local_asset"`
}

type LibraryManageOutput struct {
	Items []map[string]any `json:"items,omitempty" jsonschema:"Library items when action=list"`
	Item  map[string]any   `json:"item,omitempty" jsonschema:"Created library item when action=create"`
}

type ShotManageInput struct {
	Action          string `json:"action" jsonschema:"Operation: 'update', 'render_free_take', 'handoff_pack', 'attach_asset', or 'select_take'"`
	ProjectID       string `json:"project_id" jsonschema:"Project UUID"`
	ShotID          string `json:"shot_id" jsonschema:"Shot UUID"`
	Prompt          string `json:"prompt,omitempty" jsonschema:"Updated visual prompt"`
	Narration       string `json:"narration,omitempty" jsonschema:"Updated narration/subtitle line"`
	Provider        string `json:"provider,omitempty" jsonschema:"Target provider (e.g. builtin_studio, local_tts, jimeng_pack, local_upload)"`
	Capability      string `json:"capability,omitempty" jsonschema:"Optional worker capability override"`
	CharacterItemID string `json:"character_item_id,omitempty" jsonschema:"Optional workspace character library item UUID"`
	VoiceItemID     string `json:"voice_item_id,omitempty" jsonschema:"Optional workspace voice library item UUID"`
	AssetID         string `json:"asset_id,omitempty" jsonschema:"READY subject_asset UUID (required for attach_asset)"`
	IntakeMode      string `json:"intake_mode,omitempty" jsonschema:"pack_import or local_upload (for attach_asset)"`
	TakeID          string `json:"take_id,omitempty" jsonschema:"Shot take UUID (required for select_take)"`
	Note            string `json:"note,omitempty" jsonschema:"Optional provenance note for attach_asset"`
}

type ProjectComposeInput struct {
	ProjectID string `json:"project_id" jsonschema:"Project UUID to compose at 0 credits from active takes"`
}

// NewMCPServer builds the Studio Hub Stdio MCP server registering 13 safe tools.
// By hard security design, no spend-approval tool is ever registered.
func NewMCPServer(client *Client, sandbox *Sandbox, version string) (*mcp.Server, error) {
	if client == nil {
		return nil, errors.New("bridge client is required")
	}
	if sandbox == nil {
		return nil, ErrEmptySandbox
	}
	if version == "" {
		version = "dev"
	}

	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "studio-hub-bridge",
			Version: version,
		},
		&mcp.ServerOptions{
			Instructions: bridgeInstructions,
		},
	)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_list_templates",
		Description: "List active Studio Hub production templates, optionally filtered by category (meme, youtube, ecom, drama).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListTemplatesInput) (*mcp.CallToolResult, ListTemplatesOutput, error) {
		templates, err := client.ListTemplates(ctx, in.Category)
		if err != nil {
			return nil, ListTemplatesOutput{}, err
		}
		if templates == nil {
			templates = []Template{}
		}
		return nil, ListTemplatesOutput{Templates: templates}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_list_local_files",
		Description: "List media files inside the explicitly allowed local sandbox directories with relative path, byte size, and inferred asset kind.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in ListLocalFilesInput) (*mcp.CallToolResult, ListLocalFilesOutput, error) {
		files, err := sandbox.ListFiles(in.Dir, in.MaxFiles)
		if err != nil {
			return nil, ListLocalFilesOutput{}, err
		}
		if files == nil {
			files = []LocalFile{}
		}
		roots := sandbox.Roots()
		if roots == nil {
			roots = []string{}
		}
		return nil, ListLocalFilesOutput{
			AllowedRoots: roots,
			Files:        files,
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_sync_local_asset",
		Description: "Validate a local media file inside the sandbox, compute SHA-256 for workspace deduplication, upload via presigned multipart POST if needed, and commit it as a READY Studio Hub asset.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in SyncLocalAssetInput) (*mcp.CallToolResult, SyncAssetResult, error) {
		res, err := client.SyncLocalAsset(ctx, sandbox, in.LocalPath, in.Kind, in.Name)
		if err != nil {
			return nil, SyncAssetResult{}, err
		}
		return nil, res, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_create_order",
		Description: "Create a new Studio Hub video order from a template_slug or line_slug and structured inputs (referencing synced asset_ids).",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CreateOrderRequest) (*mcp.CallToolResult, OrderDetail, error) {
		detail, err := client.CreateOrder(ctx, in)
		if err != nil {
			return nil, OrderDetail{}, err
		}
		return nil, detail, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_request_preview",
		Description: "Queue a free (0-credit) preview animatic render for a Studio Hub order.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in RequestPreviewInput) (*mcp.CallToolResult, JobStep, error) {
		job, err := client.RequestPreview(ctx, in.OrderID)
		if err != nil {
			return nil, JobStep{}, err
		}
		return nil, job, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_get_order",
		Description: "Inspect order status, quote, jobs, and preview/output URLs. Paid confirmation CANNOT be triggered via MCP: when status is PREVIEW_READY, the human user must open workbench_approve_url in their browser and click Approve Spend.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in GetOrderInput) (*mcp.CallToolResult, GetOrderOutput, error) {
		detail, err := client.GetOrder(ctx, in.OrderID)
		if err != nil {
			return nil, GetOrderOutput{}, err
		}
		needApproval := detail.Order.Status == OrderStatusPreviewReady
		guidance := detail.HumanApprovalNotice
		if guidance == "" {
			if needApproval {
				guidance = fmt.Sprintf(
					"Paid confirmation must be clicked by the human user in the browser workbench at %s.",
					detail.WorkbenchApproveURL,
				)
			} else {
				guidance = "Paid confirmation is strictly web-only and must be clicked by the human user in the Studio Hub browser workbench once status reaches PREVIEW_READY."
			}
		}
		return nil, GetOrderOutput{
			Order:                    detail.Order,
			CurrentRevision:          detail.CurrentRevision,
			Revisions:                detail.Revisions,
			Jobs:                     detail.Jobs,
			PreviewURL:               detail.PreviewURL,
			OutputURL:                detail.OutputURL,
			WorkbenchApproveURL:      detail.WorkbenchApproveURL,
			PaidConfirmationRequired: needApproval,
			PaidConfirmationGuidance: guidance,
		}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_download_output",
		Description: "Download an order's preview or final output video atomically (bounded <= 500 MiB) into a sandbox-validated local destination path.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in DownloadOutputInput) (*mcp.CallToolResult, DownloadResult, error) {
		res, err := client.DownloadOutput(ctx, sandbox, in.OrderID, in.Which, in.DestPath)
		if err != nil {
			return nil, DownloadResult{}, err
		}
		return nil, res, nil
	})

	// --- Wave 3 / Studio OS v2 Project, Library, Shot Provenance & 0-Credit Compose Tools ---

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_list_packs",
		Description: "List hot-swappable Studio Hub workflow packs (meme-short, explainer-short, ad-short, drama-short) with their doc tabs and starter shot structure.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ListPacksInput) (*mcp.CallToolResult, ListPacksOutput, error) {
		packs, err := client.ListPacks(ctx, in.Category)
		if err != nil {
			return nil, ListPacksOutput{}, err
		}
		return nil, ListPacksOutput{Packs: packs}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_project_manage",
		Description: "List, create (from any pack_slug), or inspect a Studio Hub Project including versioned creative docs, shots, multi-version takes with provenance, and master preview URL.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ProjectManageInput) (*mcp.CallToolResult, ProjectManageOutput, error) {
		switch strings.ToLower(strings.TrimSpace(in.Action)) {
		case "list":
			list, err := client.ListProjects(ctx, 30)
			if err != nil {
				return nil, ProjectManageOutput{}, err
			}
			return nil, ProjectManageOutput{Projects: list}, nil
		case "create":
			detail, err := client.CreateProject(ctx, in.PackSlug, in.Title, in.Aspect)
			if err != nil {
				return nil, ProjectManageOutput{}, err
			}
			return nil, ProjectManageOutput{Detail: detail}, nil
		case "get":
			detail, err := client.GetProject(ctx, in.ProjectID)
			if err != nil {
				return nil, ProjectManageOutput{}, err
			}
			return nil, ProjectManageOutput{Detail: detail}, nil
		default:
			return nil, ProjectManageOutput{}, fmt.Errorf("unsupported action %q: use list, create, or get", in.Action)
		}
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_project_write_doc",
		Description: "Save a new versioned creative document (research, brief, outline, script, storyboard, notes) inside a Project directly from Codex/local research. Updating upstream docs safely marks downstream shots stale without deleting takes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ProjectWriteDocInput) (*mcp.CallToolResult, map[string]any, error) {
		res, err := client.PutProjectDoc(ctx, in.ProjectID, in.DocKind, in.Title, in.ContentMD, in.Structured)
		if err != nil {
			return nil, nil, err
		}
		return nil, res, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_library_manage",
		Description: "List or create reusable workspace Studio Library items: characters (with appearance prompt & ref image), voices (local TTS / reference audio), hook cards, style cards, or brand kits.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in LibraryManageInput) (*mcp.CallToolResult, LibraryManageOutput, error) {
		switch strings.ToLower(strings.TrimSpace(in.Action)) {
		case "list":
			items, err := client.ListLibraryItems(ctx, in.Kind)
			if err != nil {
				return nil, LibraryManageOutput{}, err
			}
			return nil, LibraryManageOutput{Items: items}, nil
		case "create":
			body := map[string]any{
				"kind":    in.Kind,
				"name":    in.Name,
				"summary": in.Summary,
				"tags":    in.Tags,
				"spec":    in.Spec,
			}
			if strings.TrimSpace(in.PrimaryAssetID) != "" {
				body["primary_asset_id"] = strings.TrimSpace(in.PrimaryAssetID)
			}
			item, err := client.CreateLibraryItem(ctx, body)
			if err != nil {
				return nil, LibraryManageOutput{}, err
			}
			return nil, LibraryManageOutput{Item: item}, nil
		default:
			return nil, LibraryManageOutput{}, fmt.Errorf("unsupported action %q: use list or create", in.Action)
		}
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_shot_manage",
		Description: "Manage a Project shot with full source provenance: update prompt/narration/character/voice/provider, render a 0-credit built-in/local take, export a portable handoff pack for external platforms (e.g. Jimeng), attach a synced local/external asset as Take vN, or switch active take (0 credits). Paid external provider dispatch remains strictly Web-only.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ShotManageInput) (*mcp.CallToolResult, map[string]any, error) {
		switch strings.ToLower(strings.TrimSpace(in.Action)) {
		case "update":
			body := map[string]any{}
			if strings.TrimSpace(in.Prompt) != "" {
				body["prompt"] = in.Prompt
			}
			if strings.TrimSpace(in.Narration) != "" {
				body["narration"] = in.Narration
			}
			if strings.TrimSpace(in.Provider) != "" {
				body["provider"] = in.Provider
			}
			if strings.TrimSpace(in.Capability) != "" {
				body["capability"] = in.Capability
			}
			if strings.TrimSpace(in.CharacterItemID) != "" {
				body["character_item_id"] = in.CharacterItemID
			}
			if strings.TrimSpace(in.VoiceItemID) != "" {
				body["voice_item_id"] = in.VoiceItemID
			}
			res, err := client.UpdateShot(ctx, in.ProjectID, in.ShotID, body)
			return nil, res, err
		case "render_free_take":
			provider := strings.TrimSpace(in.Provider)
			if provider == "" {
				provider = "builtin_studio"
			}
			res, err := client.DispatchShotTake(ctx, in.ProjectID, in.ShotID, map[string]any{
				"provider":   provider,
				"capability": in.Capability,
				"prompt":     in.Prompt,
				"narration":  in.Narration,
			})
			return nil, res, err
		case "handoff_pack":
			res, err := client.ExportHandoffPack(ctx, in.ProjectID, in.ShotID, in.Provider)
			return nil, res, err
		case "attach_asset":
			res, err := client.AttachShotTake(ctx, in.ProjectID, in.ShotID, map[string]any{
				"asset_id":      in.AssetID,
				"intake_mode":   in.IntakeMode,
				"provider":      in.Provider,
				"note":          in.Note,
				"select_active": true,
			})
			return nil, res, err
		case "select_take":
			res, err := client.SelectActiveTake(ctx, in.ProjectID, in.ShotID, in.TakeID)
			return nil, res, err
		default:
			return nil, nil, fmt.Errorf("unsupported action %q: use update, render_free_take, handoff_pack, attach_asset, or select_take", in.Action)
		}
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "studio_project_compose",
		Description: "Queue a 0-credit Editing Desk timeline composition assembling all selected shot takes into the project master MP4.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ProjectComposeInput) (*mcp.CallToolResult, map[string]any, error) {
		res, err := client.ComposeProject(ctx, in.ProjectID)
		if err != nil {
			return nil, nil, err
		}
		return nil, res, nil
	})

	return server, nil
}
