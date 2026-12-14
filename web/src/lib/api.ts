import { clearAdminOpsToken } from './opsApi';
import type {
  ApproveSpendInput,
  ApproveSpendResult,
  CreateOrderInput,
  CreateRevisionInput,
  HandoffPack,
  HealthResponse,
  InitAssetInput,
  InitUploadResult,
  IssuedBridgeToken,
  JobStep,
  LibraryItem,
  LibraryItemKind,
  LoginInput,
  MeResult,
  Order,
  OrderDetail,
  PresignedPost,
  ProjectDetail,
  ProjectDoc,
  ProjectJob,
  ProjectShot,
  ProjectSummary,
  RedeemResult,
  RegisterInput,
  RegisterResult,
  ShotTake,
  StudioLine,
  SubjectAsset,
  Template,
  WalletLedgerResult,
  WebLoginResult,
  WorkflowPack,
} from './types';

export interface ApiErrorPayload {
  error?: string;
  message?: string;
  retry_after_seconds?: number;
  workbench_url?: string;
  request_id?: string;
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly retryAfterSeconds?: number;
  readonly workbenchUrl?: string;
  readonly requestId?: string;

  constructor(
    status: number,
    code: string,
    message: string,
    opts?: {
      retryAfterSeconds?: number;
      workbenchUrl?: string;
      requestId?: string;
    },
  ) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.retryAfterSeconds = opts?.retryAfterSeconds;
    this.workbenchUrl = opts?.workbenchUrl;
    this.requestId = opts?.requestId;
  }

  get isUnauthorized(): boolean {
    return this.status === 401;
  }

  get isSpendWebOnly(): boolean {
    return this.status === 403 && this.code === 'spend_confirmation_web_only';
  }

  get isCsrfInvalid(): boolean {
    return this.status === 403 && this.code === 'csrf_invalid';
  }

  get isRateLimited(): boolean {
    return this.status === 429;
  }

  get isInsufficientCredits(): boolean {
    return this.status === 402 || this.code === 'insufficient_credits';
  }
}

export function formatApiError(err: unknown): string {
  if (err instanceof ApiError) {
    switch (err.code) {
      case 'spend_confirmation_web_only':
        return '扣點確認嚴格限制於已登入的網頁工作台操作，MCP / Bridge Token 無法繞過扣點閘門。';
      case 'csrf_invalid':
        return '網頁安全憑證（CSRF Token）已失效或缺失，請重新登入以恢復操作權限。';
      case 'rate_limit_exceeded':
        return err.retryAfterSeconds
          ? `請求過於頻繁，請於 ${err.retryAfterSeconds} 秒後重試。`
          : '請求過於頻繁，請稍後再試。';
      case 'preview_quota_exceeded':
        return err.message || '目前已有進行中的免費預演，或今日免費預演額度已達上限。';
      case 'too_many_pending_uploads':
        return '未提交的上傳暫存過多，請稍後重試。';
      case 'insufficient_credits':
        return '可用點數不足，請先前往「點數與 MCP 橋接」兌換儲值碼。';
      case 'quote_expired':
        return '此 24 小時報價已過期，請重新建立版本或重新免費預演以更新報價。';
      case 'quote_or_state_conflict':
        return err.message || '訂單狀態或報價雜湊不符，請重新整理訂單詳情。';
      case 'invalid_credentials':
        return '電子郵件或密碼錯誤，請再試一次。';
      case 'email_exists':
        return '此電子郵件已被註冊，請直接登入或更換信箱。';
      case 'unsupported_mime':
        return err.message || '檔案真實 MIME 格式不在白名單內（僅支援常見圖／影／音／JSON）。';
      case 'asset_too_large':
        return '檔案超過 200 MiB 上傳限制。';
      case 'redeem_code_not_found':
        return '找不到此儲值兌換碼，請確認拼寫。';
      case 'redeem_code_expired':
        return '此儲值兌換碼已過期。';
      case 'redeem_code_exhausted':
        return '此儲值兌換碼已被兌換完畢。';
      case 'redeem_code_already_claimed':
        return '此工作空間已兌換過這組儲值碼。';
      default:
        if (err.isRateLimited) {
          return err.retryAfterSeconds
            ? `已達速率限制，請於 ${err.retryAfterSeconds} 秒後再試。`
            : '已達速率限制，請稍後再試。';
        }
        return err.message || `API 請求失敗（HTTP ${err.status}）`;
    }
  }
  if (err instanceof Error) {
    return err.message;
  }
  return '發生未知錯誤，請稍後再試。';
}

const MUTATING_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE']);

// Strictly in-memory CSRF token (never persisted to localStorage).
let memoryCsrfToken: string | null = null;
let sessionGeneration = 0;
let meGeneration = 0;

export function setCsrfToken(token: string | null): void {
  sessionGeneration++;
  const trimmed = token?.trim() ?? '';
  memoryCsrfToken = trimmed.length > 0 ? trimmed : null;
}

export function getCsrfToken(): string | null {
  return memoryCsrfToken;
}

export function clearCsrfToken(): void {
  sessionGeneration++;
  memoryCsrfToken = null;
}

interface RequestOptions {
  method?: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  body?: unknown;
  signal?: AbortSignal;
}

async function request<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const method = opts.method ?? 'GET';
  const headers: Record<string, string> = {
    Accept: 'application/json',
  };

  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }

  if (MUTATING_METHODS.has(method) && memoryCsrfToken) {
    headers['X-CSRF-Token'] = memoryCsrfToken;
  }

  const res = await fetch(path, {
    method,
    credentials: 'include',
    headers,
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    signal: opts.signal,
  });

  if (res.status === 204) {
    return undefined as T;
  }

  const contentType = res.headers.get('content-type') ?? '';
  let parsed: unknown = null;
  if (contentType.includes('application/json')) {
    try {
      parsed = await res.json();
    } catch {
      parsed = null;
    }
  } else {
    const text = await res.text();
    if (text) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = { message: text };
      }
    }
  }

  if (!res.ok) {
    const payload = (parsed && typeof parsed === 'object' ? parsed : {}) as ApiErrorPayload;
    const retryHeader = res.headers.get('retry-after');
    const retryAfterSeconds =
      typeof payload.retry_after_seconds === 'number'
        ? payload.retry_after_seconds
        : retryHeader && !Number.isNaN(Number(retryHeader))
          ? Number(retryHeader)
          : undefined;
    const code = payload.error ?? `http_${res.status}`;
    const message = payload.message ?? payload.error ?? `HTTP ${res.status}`;
    throw new ApiError(res.status, code, message, {
      retryAfterSeconds,
      workbenchUrl: payload.workbench_url,
      requestId: payload.request_id ?? res.headers.get('x-request-id') ?? undefined,
    });
  }

  return parsed as T;
}

function buildQuery(params: Record<string, string | number | undefined>): string {
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== '') {
      sp.set(k, String(v));
    }
  }
  const qs = sp.toString();
  return qs ? `?${qs}` : '';
}

export const api = {
  getHealth: (signal?: AbortSignal) => request<HealthResponse>('/healthz', { signal }),

  // Catalog (public)
  listLines: async (category?: string, signal?: AbortSignal): Promise<StudioLine[]> => {
    const data = await request<{ lines: StudioLine[] }>(
      `/api/v1/catalog/lines${buildQuery({ category })}`,
      { signal },
    );
    return data.lines ?? [];
  },

  listTemplates: async (category?: string, signal?: AbortSignal): Promise<Template[]> => {
    const data = await request<{ templates: Template[] }>(
      `/api/v1/catalog/templates${buildQuery({ category })}`,
      { signal },
    );
    return data.templates ?? [];
  },

  // Auth & Bridge Tokens
  register: (input: RegisterInput) =>
    request<RegisterResult>('/api/v1/auth/register', { method: 'POST', body: input }),

  login: async (input: LoginInput): Promise<WebLoginResult> => {
    const res = await request<WebLoginResult>('/api/v1/auth/login', {
      method: 'POST',
      body: input,
    });
    setCsrfToken(res.csrf_token);
    return res;
  },

  getMe: async (signal?: AbortSignal): Promise<MeResult> => {
    const generation = sessionGeneration;
    const requestGeneration = ++meGeneration;
    let me: MeResult;
    try {
      me = await request<MeResult>('/api/v1/auth/me', { signal });
    } catch (err) {
      // An old session's 401 must not invalidate a subsequent login.
      if (signal?.aborted || generation !== sessionGeneration || requestGeneration !== meGeneration) {
        throw new DOMException('Session request superseded', 'AbortError');
      }
      throw err;
    }
    if (signal?.aborted) throw new DOMException('Request aborted', 'AbortError');
    if (generation === sessionGeneration && requestGeneration === meGeneration) {
      setCsrfToken(me.principal.token_kind === 'web_session' ? me.csrf_token ?? null : null);
    }
    return me;
  },

  logout: async (): Promise<void> => {
    try {
      await request<void>('/api/v1/auth/logout', { method: 'POST' });
      clearCsrfToken();
    } finally {
      clearAdminOpsToken();
    }
  },

  issueBridgeToken: (label: string) =>
    request<IssuedBridgeToken>('/api/v1/auth/bridge-tokens', {
      method: 'POST',
      body: { label },
    }),

  revokeToken: (tokenId: string) =>
    request<{ revoked: boolean }>(`/api/v1/auth/tokens/${encodeURIComponent(tokenId)}`, {
      method: 'DELETE',
    }),

  // Billing & Wallet
  getWallet: (limit = 50, signal?: AbortSignal) =>
    request<WalletLedgerResult>(`/api/v1/billing/wallet${buildQuery({ limit })}`, { signal }),

  redeemCode: (code: string) =>
    request<RedeemResult>('/api/v1/billing/redeem', {
      method: 'POST',
      body: { code },
    }),

  // Asset Vault
  initAssetUpload: (input: InitAssetInput) =>
    request<InitUploadResult>('/api/v1/assets/init', {
      method: 'POST',
      body: input,
    }),

  uploadFileToPresignedPost: async (uploadPost: PresignedPost, file: File): Promise<void> => {
    const formData = new FormData();
    for (const [key, value] of Object.entries(uploadPost.form_fields)) {
      formData.append(key, value);
    }
    // S3 / MinIO / R2 POST policy requires the file field to be appended last.
    formData.append('file', file);

    const res = await fetch(uploadPost.url, {
      method: 'POST',
      body: formData,
    });
    if (!res.ok) {
      throw new ApiError(res.status, 'storage_upload_failed', `物件儲存上傳失敗（HTTP ${res.status}）`);
    }
  },

  commitAssetUpload: (assetId: string) =>
    request<SubjectAsset>(`/api/v1/assets/${encodeURIComponent(assetId)}/commit`, {
      method: 'POST',
    }),

  listAssets: async (kind?: string, signal?: AbortSignal): Promise<SubjectAsset[]> => {
    const data = await request<{ assets: SubjectAsset[] }>(
      `/api/v1/assets${buildQuery({ kind })}`,
      { signal },
    );
    return data.assets ?? [];
  },

  // Orders & Workbench
  createOrder: (input: CreateOrderInput) =>
    request<OrderDetail>('/api/v1/orders', {
      method: 'POST',
      body: input,
    }),

  listOrders: async (limit = 30, signal?: AbortSignal): Promise<Order[]> => {
    const data = await request<{ orders: Order[] }>(
      `/api/v1/orders${buildQuery({ limit })}`,
      { signal },
    );
    return data.orders ?? [];
  },

  getOrder: (orderId: string, signal?: AbortSignal) =>
    request<OrderDetail>(`/api/v1/orders/${encodeURIComponent(orderId)}`, { signal }),

  createRevision: (orderId: string, input: CreateRevisionInput) =>
    request<OrderDetail>(`/api/v1/orders/${encodeURIComponent(orderId)}/revisions`, {
      method: 'POST',
      body: input,
    }),

  requestPreview: (orderId: string) =>
    request<JobStep>(`/api/v1/orders/${encodeURIComponent(orderId)}/preview`, {
      method: 'POST',
    }),

  approveSpend: (orderId: string, input: ApproveSpendInput) =>
    request<ApproveSpendResult>(`/api/v1/orders/${encodeURIComponent(orderId)}/approve-spend`, {
      method: 'POST',
      body: input,
    }),

  // ---------- Studio OS v2: Pluggable Packs, Workspace Libraries, Projects & Editing Desk ----------

  listPacks: async (category?: string, signal?: AbortSignal): Promise<WorkflowPack[]> => {
    const data = await request<{ packs: WorkflowPack[] }>(
      `/api/v1/packs${buildQuery({ category })}`,
      { signal },
    );
    return data.packs ?? [];
  },

  listLibraryItems: async (kind?: string, signal?: AbortSignal): Promise<LibraryItem[]> => {
    const data = await request<{ items: LibraryItem[] }>(
      `/api/v1/library${buildQuery({ kind })}`,
      { signal },
    );
    return data.items ?? [];
  },

  createLibraryItem: (input: {
    kind: LibraryItemKind;
    name: string;
    summary?: string;
    tags?: string[];
    spec?: Record<string, unknown>;
    primary_asset_id?: string;
  }) =>
    request<LibraryItem>('/api/v1/library', {
      method: 'POST',
      body: input,
    }),

  deleteLibraryItem: (itemId: string) =>
    request<{ deleted: boolean }>(`/api/v1/library/${encodeURIComponent(itemId)}`, {
      method: 'DELETE',
    }),

  listProjects: async (limit = 30, signal?: AbortSignal): Promise<ProjectSummary[]> => {
    const data = await request<{ projects: ProjectSummary[] }>(
      `/api/v1/projects${buildQuery({ limit })}`,
      { signal },
    );
    return data.projects ?? [];
  },

  createProject: (input: { pack_slug: string; title?: string; aspect?: string }) =>
    request<ProjectDetail>('/api/v1/projects', {
      method: 'POST',
      body: input,
    }),

  getProject: (projectId: string, signal?: AbortSignal) =>
    request<ProjectDetail>(`/api/v1/projects/${encodeURIComponent(projectId)}`, { signal }),

  putProjectDoc: (
    projectId: string,
    docKind: string,
    input: { title?: string; content_md: string; structured?: Record<string, unknown> },
  ) =>
    request<{ doc: ProjectDoc; marked_shots_stale: number }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/docs/${encodeURIComponent(docKind)}`,
      { method: 'PUT', body: input },
    ),

  createProjectShot: (
    projectId: string,
    input: {
      title: string;
      duration_ms?: number;
      provider?: string;
      prompt?: string;
      narration?: string;
      character_item_id?: string;
      voice_item_id?: string;
    },
  ) =>
    request<ProjectShot>(`/api/v1/projects/${encodeURIComponent(projectId)}/shots`, {
      method: 'POST',
      body: input,
    }),

  updateProjectShot: (
    projectId: string,
    shotId: string,
    input: {
      title?: string;
      duration_ms?: number;
      provider?: string;
      capability?: string;
      prompt?: string;
      narration?: string;
      character_item_id?: string;
      clear_character?: boolean;
      voice_item_id?: string;
      clear_voice?: boolean;
    },
  ) =>
    request<ProjectShot>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/shots/${encodeURIComponent(shotId)}`,
      { method: 'PATCH', body: input },
    ),

  deleteProjectShot: (projectId: string, shotId: string) =>
    request<{ deleted: boolean }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/shots/${encodeURIComponent(shotId)}`,
      { method: 'DELETE' },
    ),

  dispatchShotTake: (
    projectId: string,
    shotId: string,
    input?: { provider?: string; capability?: string; prompt?: string; narration?: string },
  ) =>
    request<{ take: ShotTake; job: ProjectJob }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/shots/${encodeURIComponent(shotId)}/takes`,
      { method: 'POST', body: input ?? {} },
    ),

  attachShotTake: (
    projectId: string,
    shotId: string,
    input: {
      asset_id: string;
      intake_mode?: 'pack_import' | 'local_upload';
      provider?: string;
      note?: string;
      select_active?: boolean;
    },
  ) =>
    request<ShotTake>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/shots/${encodeURIComponent(shotId)}/takes/attach`,
      { method: 'POST', body: input },
    ),

  exportHandoffPack: (projectId: string, shotId: string, provider?: string) =>
    request<HandoffPack>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/shots/${encodeURIComponent(shotId)}/handoff-pack${buildQuery({ provider })}`,
    ),

  selectActiveTake: (projectId: string, shotId: string, takeId: string) =>
    request<ProjectShot>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/shots/${encodeURIComponent(shotId)}/select-take`,
      { method: 'POST', body: { take_id: takeId } },
    ),

  composeProject: (projectId: string) =>
    request<ProjectJob>(`/api/v1/projects/${encodeURIComponent(projectId)}/compose`, {
      method: 'POST',
      body: {},
    }),
};
