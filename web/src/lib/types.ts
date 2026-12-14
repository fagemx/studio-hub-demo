export type StudioCategory = '' | 'meme' | 'youtube' | 'ecom' | 'drama';

export type WorkspaceTab = 'projects' | 'library' | 'templates' | 'orders' | 'assets' | 'billing';

export interface User {
  id: string;
  email: string;
  display_name: string;
  created_at: string;
  updated_at: string;
}

export interface Workspace {
  id: string;
  owner_user_id: string;
  name: string;
  plan_tier: string;
  daily_free_quota: number;
  created_at: string;
  updated_at: string;
}

export interface Principal {
  user_id: string;
  workspace_id: string;
  token_id: string;
  token_kind: 'web_session' | 'bridge_mcp' | 'api_key' | string;
  spend_allowed: boolean;
  daily_spend_cap: number;
  expires_at?: string;
}

export interface Wallet {
  workspace_id: string;
  available_credits: number;
  frozen_credits: number;
  updated_at: string;
}

export interface RegisterInput {
  email: string;
  password: string;
  display_name?: string;
  workspace_name?: string;
}

export interface RegisterResult {
  user: User;
  workspace: Workspace;
}

export interface LoginInput {
  email: string;
  password: string;
}

export interface WebLoginResult {
  csrf_token: string;
  expires_at: string;
  user: User;
  workspace: Workspace;
}

export interface MeResult {
  principal: Principal;
  wallet: Wallet;
  csrf_token?: string;
}

export interface IssuedBridgeToken {
  token_id: string;
  bearer_token: string;
  token_kind: string;
  label: string;
  spend_allowed: boolean;
  expires_at: string;
}

export type LedgerEntryType = 'TOPUP' | 'REDEEM' | 'RESERVE' | 'SETTLE' | 'REFUND' | string;

export interface LedgerEntry {
  id: string;
  workspace_id: string;
  order_id?: string;
  revision_id?: string;
  reservation_id?: string;
  entry_type: LedgerEntryType;
  credits_delta: number;
  frozen_delta: number;
  available_after: number;
  frozen_after: number;
  provider_cost_usd_micros: number;
  idempotency_key: string;
  note: string;
  created_at: string;
}

export interface CreditReservation {
  id: string;
  workspace_id: string;
  order_id: string;
  revision_id: string;
  reserved_credits: number;
  settled_credits: number;
  status: 'ACTIVE' | 'SETTLED' | 'REFUNDED' | string;
  reserve_idempotency_key: string;
  finalize_idempotency_key?: string;
  created_at: string;
  finalized_at?: string;
}

export interface WalletLedgerResult {
  wallet: Wallet;
  entries: LedgerEntry[];
}

export interface RedeemResult {
  wallet: Wallet;
  entry: LedgerEntry;
  replayed: boolean;
}

export interface PricingRule {
  base_credits: number;
  per_second_credits: number;
  default_seconds: number;
  margin_multiplier: number;
}

export interface StudioLine {
  slug: string;
  name: string;
  category: string;
  description: string;
  worker_type: string;
  supported_aspects: string[];
  input_schema: {
    required?: string[];
  };
  pricing_rule: PricingRule;
  pricing_version: number;
  active: boolean;
  created_at: string;
  updated_at: string;
}

export interface Template {
  id: string;
  slug: string;
  line_slug: string;
  title: string;
  tagline: string;
  category: string;
  aspect: string;
  preview_video_url: string;
  thumbnail_url: string;
  default_inputs: Record<string, unknown>;
  locked_params: Record<string, unknown>;
  estimated_credits: number;
  featured: boolean;
  active: boolean;
  created_at: string;
  updated_at: string;
}

export type AssetKind =
  | 'product'
  | 'character'
  | 'voice'
  | 'audio'
  | 'video'
  | 'brand_theme'
  | 'reference';

export interface SubjectAsset {
  id: string;
  workspace_id: string;
  kind: AssetKind | string;
  name: string;
  sha256: string;
  storage_key: string;
  mime_type: string;
  size_bytes: number;
  status: 'PENDING' | 'READY' | string;
  metadata: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}

export interface PresignedPost {
  url: string;
  form_fields: Record<string, string>;
  max_bytes: number;
}

export interface InitAssetInput {
  kind: AssetKind;
  name: string;
  sha256: string;
  size_bytes: number;
  metadata?: Record<string, unknown>;
}

export interface InitUploadResult {
  asset: SubjectAsset;
  deduplicated: boolean;
  upload_url?: string;
  upload_post?: PresignedPost;
}

export type OrderStatus =
  | 'DRAFT'
  | 'PREVIEW_QUEUED'
  | 'PREVIEW_READY'
  | 'PAID_QUEUED'
  | 'RENDERING'
  | 'COMPLETED'
  | 'FAILED_REFUNDED';

export interface Order {
  id: string;
  workspace_id: string;
  created_by_user_id: string;
  line_slug: string;
  template_id?: string;
  title: string;
  aspect: string;
  current_revision_id?: string;
  status: OrderStatus;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface OrderRevision {
  id: string;
  order_id: string;
  workspace_id: string;
  rev_no: number;
  parent_revision_id?: string;
  kind: 'INITIAL' | 'EDIT' | 'RESHOOT' | string;
  inputs: Record<string, unknown>;
  pricing_version: number;
  quote_credits: number;
  quote_hash: string;
  quote_expires_at?: string;
  reservation_id?: string;
  preview_storage_key: string;
  output_storage_key: string;
  manifest_storage_key: string;
  qc_report: Record<string, unknown>;
  created_at: string;
}

export interface JobStep {
  id: string;
  order_id: string;
  revision_id: string;
  workspace_id: string;
  step_key: string;
  mode: string;
  worker_type: string;
  priority: number;
  no_spend: boolean;
  status: 'QUEUED' | 'RUNNING' | 'SUCCEEDED' | 'FAILED' | string;
  leased_by: string;
  lease_expires_at?: string;
  available_at: string;
  progress_pct: number;
  progress_message: string;
  attempts: number;
  max_attempts: number;
  payload: Record<string, unknown>;
  result: Record<string, unknown>;
  last_error: string;
  created_at: string;
  updated_at: string;
  completed_at?: string;
}

export interface OrderDetail {
  order: Order;
  current_revision: OrderRevision;
  revisions?: OrderRevision[];
  jobs?: JobStep[];
  preview_url?: string;
  output_url?: string;
}

export interface CreateOrderInput {
  line_slug?: string;
  template_slug?: string;
  title?: string;
  aspect?: string;
  inputs?: Record<string, unknown>;
}

export interface CreateRevisionInput {
  kind: 'EDIT' | 'RESHOOT';
  inputs: Record<string, unknown>;
}

export interface ApproveSpendInput {
  quote_hash: string;
  idempotency_key: string;
}

export interface ApproveSpendResult {
  order: Order;
  revision: OrderRevision;
  reservation: {
    wallet: Wallet;
    reservation: CreditReservation;
    entry?: LedgerEntry;
    replayed: boolean;
  };
  job: JobStep;
}

export type RealtimeEventType =
  | 'order.preview_queued'
  | 'job.claimed'
  | 'job.progress'
  | 'order.preview_ready'
  | 'order.paid_queued'
  | 'order.completed'
  | 'job.failed'
  | 'project.take_queued'
  | 'project.take_ready'
  | 'project.compose_queued'
  | 'project.compose_ready'
  | 'project.job_progress'
  | 'project.job_failed';

export interface RealtimeEvent {
  type: RealtimeEventType | string;
  workspace_id: string;
  order_id?: string;
  revision_id?: string;
  project_id?: string;
  shot_id?: string;
  take_id?: string;
  job_id?: string;
  status: string;
  progress_pct: number;
  message?: string;
  timestamp: string;
}

// ---------- Studio OS v2: Pluggable Packs, Projects, Docs, Libraries, Shots & Takes ----------

export interface PackDocTabSpec {
  kind: string;
  label: string;
  description: string;
}

export interface PackShotTemplateSpec {
  shot_key: string;
  title: string;
  track: string;
  duration_ms: number;
  capability: string;
  provider: string;
  prompt: string;
  narration: string;
  params?: Record<string, unknown>;
}

export interface WorkflowPack {
  slug: string;
  version: string;
  name: string;
  category: string;
  tagline: string;
  default_aspect: string;
  supported_aspects: string[];
  compose_capability: string;
  doc_tabs: PackDocTabSpec[];
  default_docs: Record<string, string>;
  default_shots: PackShotTemplateSpec[];
  source?: string;
}

export type LibraryItemKind = 'character' | 'voice' | 'hook_card' | 'style_card' | 'brand_kit';

export interface LibraryItem {
  id: string;
  workspace_id: string;
  kind: LibraryItemKind | string;
  name: string;
  summary: string;
  tags: string[];
  spec: Record<string, unknown>;
  primary_asset_id?: string;
  primary_asset_url?: string;
  asset_ids: string[];
  created_at: string;
  updated_at: string;
}

export interface StudioProject {
  id: string;
  workspace_id: string;
  created_by_user_id: string;
  pack_slug: string;
  title: string;
  aspect: string;
  status: 'ACTIVE' | 'ARCHIVED' | string;
  settings: Record<string, unknown>;
  active_master_storage_key: string;
  active_master_manifest_key: string;
  active_master_rev: number;
  last_compose_status: 'IDLE' | 'QUEUED' | 'COMPOSING' | 'READY' | 'FAILED' | string;
  last_compose_error: string;
  created_at: string;
  updated_at: string;
}

export interface ProjectSummary extends StudioProject {
  pack_name?: string;
  shot_count: number;
  ready_shots: number;
  stale_shots: number;
  master_url?: string;
  total_duration_ms: number;
}

export interface ProjectDoc {
  id: string;
  project_id: string;
  workspace_id: string;
  doc_kind: string;
  rev_no: number;
  title: string;
  content_md: string;
  structured: Record<string, unknown>;
  updated_by_source: string;
  created_at: string;
}

export interface ShotTake {
  id: string;
  project_id: string;
  shot_id: string;
  workspace_id: string;
  take_no: number;
  intake_mode: 'worker' | 'pack_import' | 'local_upload' | string;
  capability: string;
  provider: string;
  status: 'QUEUED' | 'RENDERING' | 'READY' | 'FAILED' | string;
  asset_id?: string;
  storage_key: string;
  manifest_storage_key: string;
  duration_ms: number;
  cost_credits: number;
  source_recipe: Record<string, unknown>;
  job_id?: string;
  error_message: string;
  media_url?: string;
  created_at: string;
  updated_at: string;
}

export interface ProjectShot {
  id: string;
  project_id: string;
  workspace_id: string;
  shot_key: string;
  sort_order: number;
  title: string;
  track: string;
  duration_ms: number;
  capability: string;
  provider: string;
  prompt: string;
  narration: string;
  character_item_id?: string;
  voice_item_id?: string;
  params: Record<string, unknown>;
  active_take_id?: string;
  source_doc_rev: number;
  stale: boolean;
  takes: ShotTake[];
  active_take?: ShotTake;
  created_at: string;
  updated_at: string;
}

export interface ProjectJob {
  id: string;
  workspace_id: string;
  project_id: string;
  shot_id?: string;
  take_id?: string;
  job_kind: 'shot_render' | 'project_compose' | string;
  capability: string;
  provider: string;
  status: string;
  progress_pct: number;
  progress_message: string;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface ProjectDetail {
  project: StudioProject;
  pack?: WorkflowPack;
  docs: ProjectDoc[];
  doc_revision_counts?: Record<string, number>;
  shots: ProjectShot[];
  library_items: LibraryItem[];
  recent_jobs: ProjectJob[];
  master_url?: string;
  manifest_url?: string;
}

export interface HandoffPack {
  version: string;
  project_id: string;
  project_title: string;
  pack_slug: string;
  aspect: string;
  shot_id: string;
  shot_key: string;
  shot_title: string;
  target_provider: string;
  capability: string;
  duration_ms: number;
  compiled_prompt: string;
  narration: string;
  doc_revisions: Record<string, number>;
  character?: LibraryItem;
  voice?: LibraryItem;
  reference_urls?: Record<string, string>;
  params: Record<string, unknown>;
  return_hint: string;
  generated_at: string;
}

export interface HealthResponse {
  status: 'ok' | 'degraded' | string;
  env: string;
  no_spend: boolean;
  checks: Record<string, string>;
}

export interface ToastItem {
  id: string;
  kind: 'success' | 'info' | 'warning' | 'error';
  title: string;
  detail?: string;
}
