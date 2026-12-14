import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { OpsHealthDrawer } from '../components/OpsHealthDrawer';
import { api, ApiError, clearCsrfToken, setCsrfToken } from '../lib/api';
import {
  ADMIN_OPS_TOKEN_STORAGE_KEY,
  clearAdminOpsToken,
  getAdminOpsToken,
  setAdminOpsToken,
  type OpsHealthResponse,
  type OpsReconcileResponse,
} from '../lib/opsApi';

function jsonResp(body: unknown, status = 200, extraHeaders: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      'Content-Type': 'application/json',
      ...extraHeaders,
    },
  });
}

const HEALTHY_SNAPSHOT: OpsHealthResponse = {
  status: 'healthy',
  checked_at: '2026-12-09T06:00:00Z',
  ledger_conservation: {
    healthy: true,
    negative_wallets: 0,
    frozen_mismatch_workspaces: 0,
    orphan_active_reservations: 0,
  },
  queues: {
    order_jobs_queued: 2,
    order_jobs_running: 1,
    project_jobs_queued: 4,
    project_jobs_running: 3,
    ambiguous_invocations_reserving: 0,
    stuck_invocations_attention: 0,
  },
  self_healing_24h: {
    reconciled_inflight: 5,
    reconciled_not_found: 2,
    reaper_lease_recoveries: 1,
    spend_gate_denials: 7,
  },
  attention_items: [],
};

const CRITICAL_SNAPSHOT: OpsHealthResponse = {
  status: 'critical',
  checked_at: '2026-12-09T06:15:00Z',
  ledger_conservation: {
    healthy: false,
    negative_wallets: 1,
    frozen_mismatch_workspaces: 2,
    orphan_active_reservations: 3,
  },
  queues: {
    order_jobs_queued: 8,
    order_jobs_running: 4,
    project_jobs_queued: 6,
    project_jobs_running: 2,
    ambiguous_invocations_reserving: 5,
    stuck_invocations_attention: 2,
  },
  self_healing_24h: {
    reconciled_inflight: 11,
    reconciled_not_found: 4,
    reaper_lease_recoveries: 3,
    spend_gate_denials: 128,
  },
  attention_items: [
    {
      severity: 'warn',
      code: 'INVOCATION_RECONCILE_PENDING',
      summary: '2 upstream provider submissions awaiting reconciliation (attempts>=3)',
      action_hint: 'Verify upstream provider status or inspect provider_invocations',
    },
    {
      severity: 'critical',
      code: 'LEDGER_CONSERVATION_VIOLATION',
      summary: '<img src=x onerror=alert(1)> Ledger conservation violated',
      action_hint: '<script>alert("xss")</script> Inspect wallets and credit_reservations immediately',
    },
  ],
};

class MockEventSource {
  static instances: MockEventSource[] = [];
  url: string;
  listeners: Record<string, ((ev: Event) => void)[]> = {};
  closed = false;

  constructor(url: string) {
    this.url = url;
    MockEventSource.instances.push(this);
    queueMicrotask(() => {
      const ev = new MessageEvent('connected', { data: JSON.stringify({ workspace_id: 'ws-1' }) });
      for (const fn of this.listeners.connected ?? []) fn(ev);
    });
  }

  addEventListener(type: string, cb: (ev: Event) => void) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(cb);
  }

  close() {
    this.closed = true;
  }
}

describe('OpsHealthDrawer & Admin Ops Security Invariants', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.sessionStorage.clear();
    clearAdminOpsToken();
    clearCsrfToken();
    MockEventSource.instances = [];
    vi.restoreAllMocks();
  });

  afterEach(() => {
    clearAdminOpsToken();
    window.sessionStorage.clear();
    window.localStorage.clear();
  });

  it('surfaces 401 and 403 auth errors cleanly and NEVER writes to localStorage', async () => {
    const user = userEvent.setup();
    const localStorageSetSpy = vi.spyOn(Object.getPrototypeOf(window.localStorage), 'setItem');
    const consoleLogSpy = vi.spyOn(console, 'log').mockImplementation(() => {});

    const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
      const url = String(input);
      if (url === '/api/v1/admin/ops/health') {
        const headers = (init?.headers ?? {}) as Record<string, string>;
        const token = headers['X-Admin-Token'];
        if (!token) {
          return jsonResp(
            { error: 'admin_auth_required', message: 'valid X-Admin-Token header required' },
            401,
          );
        }
        if (token !== 'valid-ops-secret') {
          return jsonResp(
            { error: 'invalid_admin_token', message: 'invalid X-Admin-Token header' },
            403,
          );
        }
        return jsonResp(HEALTHY_SNAPSHOT);
      }
      return jsonResp({ error: 'not_found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<OpsHealthDrawer open={true} onClose={vi.fn()} />);

    const dialog = screen.getByRole('dialog');
    expect(dialog).toBeInTheDocument();

    const tokenInput = screen.getByLabelText(/Admin Token/i) as HTMLInputElement;
    expect(tokenInput.type).toBe('password');
    expect(tokenInput.getAttribute('autocomplete')).toBe('off');

    // Password visibility toggle works with accessible aria-pressed state
    const toggleBtn = screen.getByRole('button', { name: '顯示明碼' });
    expect(toggleBtn).toHaveAttribute('aria-pressed', 'false');
    await user.click(toggleBtn);
    expect(tokenInput.type).toBe('text');
    expect(screen.getByRole('button', { name: '隱藏明碼' })).toHaveAttribute('aria-pressed', 'true');
    await user.click(screen.getByRole('button', { name: '隱藏明碼' }));
    expect(tokenInput.type).toBe('password');

    // 1. Missing token -> 401 admin_auth_required
    await user.click(screen.getByRole('button', { name: /解鎖並檢視 Ops Health/ }));
    const alert401 = await screen.findByRole('alert');
    expect(alert401).toHaveTextContent(/401 admin_auth_required/);
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    expect(window.localStorage.length).toBe(0);

    // 2. Wrong token -> 403 invalid_admin_token
    await user.type(tokenInput, 'wrong-secret-xyz');
    await user.click(screen.getByRole('button', { name: /解鎖並檢視 Ops Health/ }));
    const alert403 = await screen.findByRole('alert');
    expect(alert403).toHaveTextContent(/403 invalid_admin_token/);
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    expect(getAdminOpsToken()).toBeNull();
    expect(window.localStorage.length).toBe(0);

    // Verify localStorage.setItem was never invoked for localStorage (sessionStorage may share prototype in jsdom)
    expect(window.localStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    for (const call of localStorageSetSpy.mock.instances) {
      expect(call).not.toBe(window.localStorage);
    }
    expect(consoleLogSpy).not.toHaveBeenCalled();
  });

  it('renders healthy response metrics, persists token only in sessionStorage, and supports manual Lock / Clear Token', async () => {
    const user = userEvent.setup();
    const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
      const url = String(input);
      const headers = (init?.headers ?? {}) as Record<string, string>;
      if (url === '/api/v1/admin/ops/health' && headers['X-Admin-Token'] === 'ops-token-ok') {
        return jsonResp(HEALTHY_SNAPSHOT);
      }
      return jsonResp({ error: 'invalid_admin_token' }, 403);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<OpsHealthDrawer open={true} onClose={vi.fn()} />);

    const tokenInput = screen.getByLabelText(/Admin Token/i);
    await user.type(tokenInput, 'ops-token-ok');
    await user.click(screen.getByRole('button', { name: /解鎖並檢視 Ops Health/ }));

    // All-healthy card & conservation invariant badge
    expect(await screen.findByTestId('ops-all-healthy-card')).toHaveTextContent(
      '全系統健康・零待處理異常',
    );
    expect(screen.getByTestId('ops-conservation-badge')).toHaveTextContent('帳本守恆正常');
    expect(screen.getByTestId('ops-overall-status')).toHaveTextContent(/healthy/i);

    // Verify exact storage isolation: present in sessionStorage, NEVER in localStorage
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBe('ops-token-ok');
    expect(window.localStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    expect(window.localStorage.length).toBe(0);

    // Verify queue & 24h self-healing counters render accurately
    const dialog = screen.getByRole('dialog');
    expect(dialog.querySelector('[data-metric="order_jobs_queued"]')).toHaveTextContent('2');
    expect(dialog.querySelector('[data-metric="order_jobs_running"]')).toHaveTextContent('1');
    expect(dialog.querySelector('[data-metric="project_jobs_queued"]')).toHaveTextContent('4');
    expect(dialog.querySelector('[data-metric="project_jobs_running"]')).toHaveTextContent('3');
    expect(dialog.querySelector('[data-metric="ambiguous_invocations_reserving"]')).toHaveTextContent('0');
    expect(dialog.querySelector('[data-metric="stuck_invocations_attention"]')).toHaveTextContent('0');
    expect(dialog.querySelector('[data-metric="reconciled_inflight"]')).toHaveTextContent('5');
    expect(dialog.querySelector('[data-metric="reconciled_not_found"]')).toHaveTextContent('2');
    expect(dialog.querySelector('[data-metric="reaper_lease_recoveries"]')).toHaveTextContent('1');
    expect(dialog.querySelector('[data-metric="spend_gate_denials"]')).toHaveTextContent('7');

    // Manual Lock / Clear Token immediately wipes sessionStorage & re-locks drawer
    await user.click(screen.getByRole('button', { name: /鎖定 \/ 清除 Token/ }));
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    expect(getAdminOpsToken()).toBeNull();
    expect(screen.getByLabelText(/Admin Token/i)).toBeInTheDocument();
  });

  it('renders degraded/critical attention cards, conservation violation badge, and safely escapes untrusted text (no XSS)', async () => {
    window.sessionStorage.setItem(ADMIN_OPS_TOKEN_STORAGE_KEY, 'ops-token-crit');

    const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
      const url = String(input);
      const headers = (init?.headers ?? {}) as Record<string, string>;
      if (url === '/api/v1/admin/ops/health' && headers['X-Admin-Token'] === 'ops-token-crit') {
        return jsonResp(CRITICAL_SNAPSHOT);
      }
      return jsonResp({ error: 'invalid_admin_token' }, 403);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<OpsHealthDrawer open={true} onClose={vi.fn()} />);

    expect(await screen.findByTestId('ops-conservation-badge')).toHaveTextContent('帳本守恆異常');
    expect(screen.getByTestId('ops-overall-status')).toHaveTextContent(/critical/i);

    // Conservation violation counters
    const dialog = screen.getByRole('dialog');
    expect(dialog.querySelector('[data-metric="negative_wallets"]')).toHaveTextContent('1');
    expect(dialog.querySelector('[data-metric="frozen_mismatch_workspaces"]')).toHaveTextContent('2');
    expect(dialog.querySelector('[data-metric="orphan_active_reservations"]')).toHaveTextContent('3');

    // Attention cards sorted critical first, then warn
    const list = within(dialog).getByRole('list');
    const items = within(list).getAllByRole('listitem');
    expect(items).toHaveLength(2);

    expect(items[0]).toHaveTextContent('CRITICAL');
    expect(items[0]).toHaveTextContent('LEDGER_CONSERVATION_VIOLATION');
    expect(items[0]).toHaveTextContent('<img src=x onerror=alert(1)> Ledger conservation violated');
    expect(items[0]).toHaveTextContent(
      '<script>alert("xss")</script> Inspect wallets and credit_reservations immediately',
    );

    expect(items[1]).toHaveTextContent('WARN');
    expect(items[1]).toHaveTextContent('INVOCATION_RECONCILE_PENDING');
    expect(items[1]).toHaveTextContent('Verify upstream provider status or inspect provider_invocations');

    // Strict XSS check: no injected <img> or <script> elements in DOM
    expect(dialog.querySelector('img')).toBeNull();
    expect(dialog.querySelector('script')).toBeNull();
  });

  it('triggers POST /api/v1/admin/ops/reconcile once under rapid clicks, updates health, and handles 429 cleanly', async () => {
    window.sessionStorage.setItem(ADMIN_OPS_TOKEN_STORAGE_KEY, 'ops-token-reconcile');

    const reconcileCalls: Array<{ headers: Record<string, string>; body: string }> = [];
    let resolveReconcile!: (resp: Response) => void;
    let reconcileAttempt = 0;

    const fetchMock = vi.fn<typeof fetch>((input, init) => {
      const url = String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      const headers = (init?.headers ?? {}) as Record<string, string>;

      if (url === '/api/v1/admin/ops/health' && method === 'GET') {
        return Promise.resolve(jsonResp(CRITICAL_SNAPSHOT));
      }

      if (url === '/api/v1/admin/ops/reconcile' && method === 'POST') {
        reconcileCalls.push({ headers, body: String(init?.body ?? '') });
        reconcileAttempt++;
        if (reconcileAttempt === 1) {
          return new Promise<Response>((resolve) => {
            resolveReconcile = resolve;
          });
        }
        return Promise.resolve(
          jsonResp(
            {
              error: 'rate_limit_exceeded',
              message: 'too many requests',
              retry_after_seconds: 30,
            },
            429,
            { 'Retry-After': '30' },
          ),
        );
      }

      return Promise.resolve(jsonResp({ error: 'not_found' }, 404));
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<OpsHealthDrawer open={true} onClose={vi.fn()} />);

    // Initially critical
    expect(await screen.findByTestId('ops-conservation-badge')).toHaveTextContent('帳本守恆異常');

    const reconcileBtn = screen.getByRole('button', { name: /立即執行對帳巡檢/ });

    // Fire two synchronous clicks back-to-back -> anti-reentrancy ref must allow only 1 call
    act(() => {
      fireEvent.click(reconcileBtn);
      fireEvent.click(reconcileBtn);
    });

    expect(reconcileCalls).toHaveLength(1);
    expect(reconcileBtn).toBeDisabled();
    expect(reconcileCalls[0].headers['X-Admin-Token']).toBe('ops-token-reconcile');
    expect(reconcileCalls[0].headers['Content-Type']).toBe('application/json');
    expect(JSON.parse(reconcileCalls[0].body)).toEqual({});

    const reconcileResp: OpsReconcileResponse = {
      ok: true,
      reconcile: {
        scanned: 3,
        recovered_inflight: 2,
        marked_not_found: 1,
        unknown_backoff: 0,
        skipped: 0,
      },
      health: HEALTHY_SNAPSHOT,
    };

    await act(async () => {
      resolveReconcile(jsonResp(reconcileResp));
    });

    // Health snapshot updates to healthy and displays sweep summary
    expect(await screen.findByTestId('ops-all-healthy-card')).toHaveTextContent(
      '全系統健康・零待處理異常',
    );
    const summary = screen.getByTestId('ops-reconcile-summary');
    expect(summary).toHaveTextContent(/掃描 3 筆/);
    expect(summary).toHaveTextContent(/恢復執行中 2/);
    expect(summary).toHaveTextContent(/標記不存在 1/);
    expect(reconcileBtn).toBeEnabled();

    // Second reconcile triggers 429 -> shows friendly message without crashing or clearing token
    fireEvent.click(reconcileBtn);
    const rateAlert = await screen.findByRole('alert');
    expect(rateAlert).toHaveTextContent(/429/);
    expect(rateAlert).toHaveTextContent(/30 秒/);
    expect(screen.getByTestId('ops-all-healthy-card')).toBeInTheDocument();
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBe('ops-token-reconcile');
  });

  it('opens from Sidebar Ops Health trigger and clears sessionStorage Admin Token completely on user sign-out', async () => {
    const user = userEvent.setup();
    setCsrfToken('csrf_test_signout');
    vi.stubGlobal('EventSource', MockEventSource as unknown as typeof EventSource);

    const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
      const url = String(input);
      const method = (init?.method ?? 'GET').toUpperCase();
      const headers = (init?.headers ?? {}) as Record<string, string>;

      if (url === '/api/v1/auth/me') {
        return jsonResp({
          csrf_token: 'csrf_test_signout',
          principal: {
            user_id: 'u-1',
            workspace_id: 'ws-1',
            token_id: 'tok-web-1',
            token_kind: 'web_session',
            spend_allowed: true,
            daily_spend_cap: 0,
          },
          wallet: {
            workspace_id: 'ws-1',
            available_credits: 88,
            frozen_credits: 0,
            updated_at: '2026-12-09T00:00:00Z',
          },
        });
      }

      if (url.startsWith('/api/v1/catalog/lines')) {
        return jsonResp({ lines: [] });
      }
      if (url.startsWith('/api/v1/catalog/templates')) {
        return jsonResp({ templates: [] });
      }
      if (url === '/api/v1/auth/logout' && method === 'POST') {
        return new Response(null, { status: 204 });
      }
      if (url === '/api/v1/admin/ops/health' && method === 'GET') {
        if (headers['X-Admin-Token'] === 'admin-session-wipe-check') {
          return jsonResp(HEALTHY_SNAPSHOT);
        }
        return jsonResp({ error: 'invalid_admin_token' }, 403);
      }

      return jsonResp({ error: 'not_found' }, 404);
    });
    vi.stubGlobal('fetch', fetchMock);

    render(<App />);

    // Wait for authenticated workspace UI
    const logoutBtn = await screen.findByRole('button', { name: '登出工作階段' });

    // Open discreet Ops Health drawer from Sidebar
    const opsTrigger = screen.getByRole('button', { name: /Ops Health/i });
    await user.click(opsTrigger);

    // Unlock Ops Health with Admin Token
    const tokenInput = await screen.findByLabelText(/Admin Token/i);
    await user.type(tokenInput, 'admin-session-wipe-check');
    await user.click(screen.getByRole('button', { name: /解鎖並檢視 Ops Health/ }));

    expect(await screen.findByTestId('ops-all-healthy-card')).toBeInTheDocument();
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBe(
      'admin-session-wipe-check',
    );
    expect(window.localStorage.length).toBe(0);

    // Close drawer, then sign out
    await user.click(screen.getByRole('button', { name: '關閉視窗' }));
    await user.click(logoutBtn);

    await waitFor(() => {
      expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    });
    expect(getAdminOpsToken()).toBeNull();
    expect(window.localStorage.length).toBe(0);

    // Reopening Ops Health after sign-out must prompt for Admin Token again (in-memory state cleared too)
    await user.click(screen.getByRole('button', { name: /Ops Health/i }));
    expect(await screen.findByLabelText(/Admin Token/i)).toBeInTheDocument();
    expect(screen.queryByTestId('ops-all-healthy-card')).not.toBeInTheDocument();
  });

  it('clears sessionStorage and in-memory Admin Token even when api.logout() fails with 401 or network error', async () => {
    setAdminOpsToken('expired-session-admin-token');
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBe(
      'expired-session-admin-token',
    );
    expect(getAdminOpsToken()).toBe('expired-session-admin-token');

    const fetchMock = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(
        jsonResp({ error: 'unauthorized', message: 'session expired' }, 401),
      )
      .mockRejectedValueOnce(new TypeError('network unreachable'));
    vi.stubGlobal('fetch', fetchMock);

    // 1. Expired session (401) still wipes sessionStorage + in-memory Admin Token
    let err401: unknown;
    try {
      await api.logout();
    } catch (err) {
      err401 = err;
    }
    expect(err401).toBeInstanceOf(ApiError);
    expect((err401 as ApiError).status).toBe(401);
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    expect(getAdminOpsToken()).toBeNull();

    // 2. Network error on logout also wipes sessionStorage + in-memory Admin Token
    setAdminOpsToken('network-error-admin-token');
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBe(
      'network-error-admin-token',
    );
    await expect(api.logout()).rejects.toThrow('network unreachable');
    expect(window.sessionStorage.getItem(ADMIN_OPS_TOKEN_STORAGE_KEY)).toBeNull();
    expect(getAdminOpsToken()).toBeNull();
  });
});
