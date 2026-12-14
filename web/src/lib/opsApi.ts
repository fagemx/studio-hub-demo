export const ADMIN_OPS_TOKEN_STORAGE_KEY = 'studio_hub_admin_ops_token';

export type OpsHealthStatus = 'healthy' | 'degraded' | 'critical';

export interface OpsLedgerConservation {
  healthy: boolean;
  negative_wallets: number;
  frozen_mismatch_workspaces: number;
  orphan_active_reservations: number;
}

export interface OpsQueuesSnapshot {
  order_jobs_queued: number;
  order_jobs_running: number;
  project_jobs_queued: number;
  project_jobs_running: number;
  ambiguous_invocations_reserving: number;
  stuck_invocations_attention: number;
}

export interface OpsSelfHealing24h {
  reconciled_inflight: number;
  reconciled_not_found: number;
  reaper_lease_recoveries: number;
  spend_gate_denials: number;
}

export interface OpsAttentionItem {
  severity: 'critical' | 'warn' | 'info' | string;
  code: string;
  summary: string;
  action_hint: string;
}

export interface OpsHealthResponse {
  status: OpsHealthStatus | string;
  checked_at: string;
  ledger_conservation: OpsLedgerConservation;
  queues: OpsQueuesSnapshot;
  self_healing_24h: OpsSelfHealing24h;
  attention_items: OpsAttentionItem[];
}

export interface OpsReconcileStats {
  scanned: number;
  recovered_inflight: number;
  marked_not_found: number;
  unknown_backoff: number;
  skipped?: number;
  skipped_race?: number;
}

export interface OpsReconcileResponse {
  ok: boolean;
  reconcile: OpsReconcileStats;
  health: OpsHealthResponse;
}

interface OpsErrorPayload {
  error?: string;
  message?: string;
  retry_after_seconds?: number;
  request_id?: string;
}

export class OpsApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly retryAfterSeconds?: number;
  readonly requestId?: string;

  constructor(
    status: number,
    code: string,
    message: string,
    opts?: {
      retryAfterSeconds?: number;
      requestId?: string;
    },
  ) {
    super(message);
    this.name = 'OpsApiError';
    this.status = status;
    this.code = code;
    this.retryAfterSeconds = opts?.retryAfterSeconds;
    this.requestId = opts?.requestId;
  }

  get isUnauthorized(): boolean {
    return this.status === 401;
  }

  get isForbidden(): boolean {
    return this.status === 403;
  }

  get isAuthRejected(): boolean {
    return this.status === 401 || this.status === 403;
  }

  get isRateLimited(): boolean {
    return this.status === 429;
  }
}

// In-memory fallback ONLY when window.sessionStorage is unavailable.
// NEVER persisted to localStorage or cookies.
let memoryAdminOpsToken: string | null = null;
const clearListeners = new Set<() => void>();

function getSessionStorageSafe(): Storage | null {
  if (typeof window === 'undefined') return null;
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

export function getAdminOpsToken(): string | null {
  const storage = getSessionStorageSafe();
  if (storage) {
    try {
      const raw = storage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY);
      const trimmed = raw?.trim() ?? '';
      memoryAdminOpsToken = trimmed.length > 0 ? trimmed : null;
      return memoryAdminOpsToken;
    } catch {
      return memoryAdminOpsToken;
    }
  }
  return memoryAdminOpsToken;
}

export function setAdminOpsToken(token: string | null): void {
  const trimmed = token?.trim() ?? '';
  if (!trimmed) {
    clearAdminOpsToken();
    return;
  }
  memoryAdminOpsToken = trimmed;
  const storage = getSessionStorageSafe();
  if (storage) {
    try {
      storage.setItem(ADMIN_OPS_TOKEN_STORAGE_KEY, trimmed);
    } catch {
      // Keep memory-only fallback when sessionStorage quota/privacy throws.
    }
  }
}

export function clearAdminOpsToken(): void {
  memoryAdminOpsToken = null;
  const storage = getSessionStorageSafe();
  if (storage) {
    try {
      storage.removeItem(ADMIN_OPS_TOKEN_STORAGE_KEY);
    } catch {
      // Ignore storage access errors in restricted contexts.
    }
  }
  for (const listener of clearListeners) {
    listener();
  }
}

export function onAdminOpsTokenCleared(listener: () => void): () => void {
  clearListeners.add(listener);
  return () => {
    clearListeners.delete(listener);
  };
}

export function formatOpsError(err: unknown): string {
  if (err instanceof OpsApiError) {
    if (err.status === 401 || err.code === 'admin_auth_required') {
      return '需要有效的管理員診斷 Token（401 admin_auth_required），請輸入 X-Admin-Token 後重試。';
    }
    if (err.status === 403 || err.code === 'invalid_admin_token') {
      return '管理員診斷 Token 驗證失敗（403 invalid_admin_token），請檢查 X-Admin-Token 是否正確。';
    }
    if (err.isRateLimited || err.code === 'rate_limit_exceeded') {
      return err.retryAfterSeconds
        ? `對帳巡檢觸發過於頻繁（429 速率限制），請於 ${err.retryAfterSeconds} 秒後再試。`
        : '對帳巡檢觸發過於頻繁（429 速率限制），請稍後再試。';
    }
    return err.message || `運維診斷請求失敗（HTTP ${err.status}）`;
  }
  if (err instanceof Error) {
    return err.message;
  }
  return '無法連線至運維診斷服務，請稍後再試。';
}

async function opsRequest<T>(
  path: string,
  adminToken: string,
  opts: {
    method?: 'GET' | 'POST';
    body?: Record<string, unknown>;
    signal?: AbortSignal;
  } = {},
): Promise<T> {
  const method = opts.method ?? 'GET';
  const trimmedToken = adminToken.trim();
  const headers: Record<string, string> = {
    Accept: 'application/json',
  };
  if (trimmedToken.length > 0) {
    headers['X-Admin-Token'] = trimmedToken;
  }
  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }

  const res = await fetch(path, {
    method,
    credentials: 'omit',
    cache: 'no-store',
    headers,
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    signal: opts.signal,
  });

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
    const payload = (parsed && typeof parsed === 'object' ? parsed : {}) as OpsErrorPayload;
    const retryHeader = res.headers.get('retry-after');
    const retryAfterSeconds =
      typeof payload.retry_after_seconds === 'number'
        ? payload.retry_after_seconds
        : retryHeader && !Number.isNaN(Number(retryHeader))
          ? Number(retryHeader)
          : undefined;
    const code = payload.error ?? `http_${res.status}`;
    const message = payload.message ?? payload.error ?? `HTTP ${res.status}`;
    throw new OpsApiError(res.status, code, message, {
      retryAfterSeconds,
      requestId: payload.request_id ?? res.headers.get('x-request-id') ?? undefined,
    });
  }

  return parsed as T;
}

export function fetchOpsHealth(adminToken: string, signal?: AbortSignal): Promise<OpsHealthResponse> {
  return opsRequest<OpsHealthResponse>('/api/v1/admin/ops/health', adminToken, {
    method: 'GET',
    signal,
  });
}

export function triggerOpsReconcile(
  adminToken: string,
  signal?: AbortSignal,
): Promise<OpsReconcileResponse> {
  return opsRequest<OpsReconcileResponse>('/api/v1/admin/ops/reconcile', adminToken, {
    method: 'POST',
    body: {},
    signal,
  });
}
