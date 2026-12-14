import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError, api, clearCsrfToken, formatApiError, getCsrfToken, setCsrfToken } from '../lib/api';
import { computeFileSHA256 } from '../lib/crypto';

function jsonResponse(body: unknown, status = 200, extraHeaders: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      'Content-Type': 'application/json',
      ...extraHeaders,
    },
  });
}

describe('Studio Hub API Client', () => {
  beforeEach(() => {
    clearCsrfToken();
    vi.restoreAllMocks();
  });

  it('stores csrf_token in memory on login and attaches X-CSRF-Token on mutating POST requests', async () => {
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(
        jsonResponse({
          csrf_token: 'csrf_test_secret_123',
          expires_at: '2026-12-12T00:00:00Z',
          user: {
            id: 'u-1',
            email: 'director@studio.local',
            display_name: 'Director',
            created_at: '2026-12-05T00:00:00Z',
            updated_at: '2026-12-05T00:00:00Z',
          },
          workspace: {
            id: 'ws-1',
            owner_user_id: 'u-1',
            name: 'Director Studio',
            plan_tier: 'free',
            daily_free_quota: 5,
            created_at: '2026-12-05T00:00:00Z',
            updated_at: '2026-12-05T00:00:00Z',
          },
        }),
      )
      .mockResolvedValueOnce(jsonResponse({ lines: [] }))
      .mockResolvedValueOnce(
        jsonResponse(
          {
            order: { id: 'ord-1', status: 'PAID_QUEUED' },
            revision: { id: 'rev-1', rev_no: 1 },
            reservation: { wallet: { available_credits: 91, frozen_credits: 9 }, replayed: false },
            job: { id: 'job-1', status: 'QUEUED' },
          },
          202,
        ),
      );

    vi.stubGlobal('fetch', fetchMock);

    await api.login({ email: 'director@studio.local', password: 'password123' });
    expect(getCsrfToken()).toBe('csrf_test_secret_123');

    // GET request should include credentials but NOT X-CSRF-Token
    await api.listLines();
    const [, getInit] = fetchMock.mock.calls[1];
    expect(getInit?.credentials).toBe('include');
    expect((getInit?.headers as Record<string, string>)['X-CSRF-Token']).toBeUndefined();

    // POST request MUST include credentials: 'include' AND X-CSRF-Token
    await api.approveSpend('ord-1', {
      quote_hash: 'abc123def456',
      idempotency_key: '11111111-2222-4333-8444-555555555555',
    });

    const [postUrl, postInit] = fetchMock.mock.calls[2];
    expect(postUrl).toBe('/api/v1/orders/ord-1/approve-spend');
    expect(postInit?.method).toBe('POST');
    expect(postInit?.credentials).toBe('include');
    expect((postInit?.headers as Record<string, string>)['X-CSRF-Token']).toBe('csrf_test_secret_123');
    expect(JSON.parse(String(postInit?.body))).toEqual({
      quote_hash: 'abc123def456',
      idempotency_key: '11111111-2222-4333-8444-555555555555',
    });
  });

  it('handles 403 spend_confirmation_web_only cleanly with typed ApiError and zh-TW guidance', async () => {
    setCsrfToken('csrf_abc');
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValueOnce(
      jsonResponse(
        {
          error: 'spend_confirmation_web_only',
          message: 'Paid confirmation is strictly restricted to the authenticated web workbench.',
          workbench_url: 'http://127.0.0.1:15173/workbench',
        },
        403,
      ),
    );
    vi.stubGlobal('fetch', fetchMock);

    let caught: unknown;
    try {
      await api.approveSpend('ord-1', {
        quote_hash: 'hash-1',
        idempotency_key: 'idem-1',
      });
    } catch (err) {
      caught = err;
    }

    expect(caught).toBeInstanceOf(ApiError);
    const apiErr = caught as ApiError;
    expect(apiErr.status).toBe(403);
    expect(apiErr.code).toBe('spend_confirmation_web_only');
    expect(apiErr.isSpendWebOnly).toBe(true);
    expect(apiErr.workbenchUrl).toBe('http://127.0.0.1:15173/workbench');
    expect(formatApiError(apiErr)).toContain('網頁工作台');
  });

  it('recovers CSRF after a refresh before the first write without using browser storage', async () => {
    const storageWrite = vi.spyOn(Storage.prototype, 'setItem');
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(jsonResponse({ principal: { token_kind: 'web_session' }, csrf_token: 'restored' }))
      .mockResolvedValueOnce(jsonResponse({}));
    vi.stubGlobal('fetch', fetchMock);
    await api.getMe();
    await api.redeemCode('BETA');
    expect(fetchMock.mock.calls[1][1]?.headers).toMatchObject({ 'X-CSRF-Token': 'restored' });
    expect(storageWrite).not.toHaveBeenCalled();
  });

  it('clears memory only after a successful server logout and rejects failed logout', async () => {
    setCsrfToken('session-csrf');
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(jsonResponse({ error: 'internal_error' }, 500))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    vi.stubGlobal('fetch', fetchMock);
    await expect(api.logout()).rejects.toMatchObject({ status: 500 });
    expect(getCsrfToken()).toBe('session-csrf');
    await api.logout();
    expect(fetchMock.mock.calls[1]).toEqual(['/api/v1/auth/logout', expect.objectContaining({ method: 'POST', credentials: 'include', headers: expect.objectContaining({ 'X-CSRF-Token': 'session-csrf' }) })]);
    expect(getCsrfToken()).toBeNull();
  });

  it('ignores delayed me responses after logout and out-of-order session refreshes', async () => {
    let finishOld!: (r: Response) => void;
    const fetchMock = vi.fn<typeof fetch>()
      .mockImplementationOnce(() => new Promise((resolve) => { finishOld = resolve; }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    vi.stubGlobal('fetch', fetchMock);
    setCsrfToken('old');
    const oldMe = api.getMe();
    await api.logout();
    finishOld(jsonResponse({ principal: { token_kind: 'web_session' }, csrf_token: 'old' }));
    await oldMe;
    expect(getCsrfToken()).toBeNull();

    fetchMock.mockImplementationOnce(() => new Promise((resolve) => { finishOld = resolve; }))
      .mockResolvedValueOnce(jsonResponse({ principal: { token_kind: 'web_session' }, csrf_token: 'latest' }));
    const first = api.getMe();
    await api.getMe();
    finishOld(jsonResponse({ principal: { token_kind: 'web_session' }, csrf_token: 'stale' }));
    await first;
    expect(getCsrfToken()).toBe('latest');
  });

  it('does not retain a cookie CSRF token for a Bearer principal or aborted me response', async () => {
    setCsrfToken('cookie');
    vi.stubGlobal('fetch', vi.fn<typeof fetch>().mockResolvedValue(jsonResponse({ principal: { token_kind: 'bridge_mcp' } })));
    await api.getMe();
    expect(getCsrfToken()).toBeNull();
    const controller = new AbortController();
    controller.abort();
    vi.stubGlobal('fetch', vi.fn<typeof fetch>().mockResolvedValue(jsonResponse({ principal: { token_kind: 'web_session' }, csrf_token: 'aborted' })));
    await expect(api.getMe(controller.signal)).rejects.toMatchObject({ name: 'AbortError' });
    expect(getCsrfToken()).toBeNull();
  });

  it('cannot propagate a stale session 401 into a subsequent login', async () => {
    let finish!: (r: Response) => void;
    vi.stubGlobal('fetch', vi.fn<typeof fetch>(() => new Promise((resolve) => { finish = resolve; })));
    const oldSession = api.getMe();
    setCsrfToken('new-login');
    finish(jsonResponse({ error: 'unauthorized' }, 401));
    await expect(oldSession).rejects.toMatchObject({ name: 'AbortError' });
    expect(getCsrfToken()).toBe('new-login');
  });

  it('handles 429 rate_limit_exceeded cleanly with retryAfterSeconds', async () => {
    setCsrfToken('csrf_abc');
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValueOnce(
      jsonResponse(
        {
          error: 'rate_limit_exceeded',
          message: 'too many requests; please retry shortly',
          retry_after_seconds: 42,
          request_id: 'req-429-test',
        },
        429,
        { 'Retry-After': '42' },
      ),
    );
    vi.stubGlobal('fetch', fetchMock);

    let caught: unknown;
    try {
      await api.redeemCode('BETA-500');
    } catch (err) {
      caught = err;
    }

    expect(caught).toBeInstanceOf(ApiError);
    const apiErr = caught as ApiError;
    expect(apiErr.status).toBe(429);
    expect(apiErr.isRateLimited).toBe(true);
    expect(apiErr.retryAfterSeconds).toBe(42);
    expect(apiErr.requestId).toBe('req-429-test');
    expect(formatApiError(apiErr)).toContain('42 秒');
  });

  it('computes real SHA-256 digest in browser environment via Web Crypto', async () => {
    const file = new File(['hello studio hub'], 'sample.txt', { type: 'text/plain' });
    const digest = await computeFileSHA256(file);
    // SHA-256("hello studio hub")
    expect(digest).toMatch(/^[0-9a-f]{64}$/);
    const digest2 = await computeFileSHA256(new Blob(['hello studio hub']));
    expect(digest).toBe(digest2);
  });

  it('uploads multipart FormData directly to presigned upload_post without leaking CSRF header', async () => {
    setCsrfToken('csrf_must_not_leak_to_s3');
    const fetchMock = vi.fn<typeof fetch>().mockResolvedValueOnce(new Response(null, { status: 204 }));
    vi.stubGlobal('fetch', fetchMock);

    const file = new File(['pngbytes'], 'hero.png', { type: 'image/png' });
    await api.uploadFileToPresignedPost(
      {
        url: 'http://127.0.0.1:19000/studio-hub',
        form_fields: {
          key: 'workspaces/ws-1/blobs/abc',
          policy: 'base64policy',
          'x-amz-signature': 'sig123',
        },
        max_bytes: 1024,
      },
      file,
    );

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe('http://127.0.0.1:19000/studio-hub');
    expect(init?.method).toBe('POST');
    expect(init?.headers).toBeUndefined();
    expect(init?.body).toBeInstanceOf(FormData);
    const fd = init?.body as FormData;
    const keys = Array.from(fd.keys());
    expect(keys[keys.length - 1]).toBe('file');
    expect(fd.get('key')).toBe('workspaces/ws-1/blobs/abc');
    expect(fd.get('policy')).toBe('base64policy');
  });
});
