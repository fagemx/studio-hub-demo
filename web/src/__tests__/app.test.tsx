import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { clearCsrfToken, getCsrfToken, setCsrfToken } from '../lib/api';

const MOCK_LINES = [
  {
    slug: 'meme-puppet-v1',
    name: '迷因反轉短劇工作室',
    category: 'meme',
    description: '確定性 3D 偶戲角色對嘴＋動態字卡',
    worker_type: 'channel_studio',
    supported_aspects: ['9:16'],
    input_schema: { required: ['script_or_topic'] },
    pricing_rule: { base_credits: 6, per_second_credits: 0.2, default_seconds: 15, margin_multiplier: 1 },
    pricing_version: 1,
    active: true,
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:00:00Z',
  },
  {
    slug: 'yt-explainer-v1',
    name: 'YouTube 商業與知識講解工作室',
    category: 'youtube',
    description: '去背 3D 主講人同框動態折線圖與重點字卡',
    worker_type: 'channel_studio',
    supported_aspects: ['16:9', '9:16'],
    input_schema: { required: ['script_or_topic'] },
    pricing_rule: { base_credits: 12, per_second_credits: 0.3, default_seconds: 30, margin_multiplier: 1 },
    pricing_version: 1,
    active: true,
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:00:00Z',
  },
];

const MOCK_TEMPLATES = [
  {
    id: '11111111-1111-4111-8111-111111111001',
    slug: 'meme-office-counter-twist',
    line_slug: 'meme-puppet-v1',
    title: '職場反轉三拍迷因短片',
    tagline: '一句離譜需求 → 三秒神反轉，零生片費極速出片',
    category: 'meme',
    aspect: '9:16',
    preview_video_url: '',
    thumbnail_url: '',
    default_inputs: {
      script_or_topic: '老闆半夜傳訊息說這個功能明天上線很簡單吧',
      duration_sec: 15,
      theme: 'warm_paper',
    },
    locked_params: { channel_pack: 'drama-short', fps: 24 },
    estimated_credits: 9,
    featured: true,
    active: true,
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:00:00Z',
  },
  {
    id: '11111111-1111-4111-8111-111111111002',
    slug: 'yt-biz-chip-war-explainer',
    line_slug: 'yt-explainer-v1',
    title: '商業數據拆解（主講人＋動態折線圖）',
    tagline: '16:9 YouTube 深度解析，自動對齊語音時間軸與數據字卡',
    category: 'youtube',
    aspect: '16:9',
    preview_video_url: '',
    thumbnail_url: '',
    default_inputs: {
      script_or_topic: '為什麼 AI 算力大戰真正賺錢的是賣鏟子的人',
      duration_sec: 24,
      theme: 'warm_paper',
    },
    locked_params: { channel_pack: 'business-analysis', fps: 24 },
    estimated_credits: 20,
    featured: true,
    active: true,
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:00:00Z',
  },
];

const MOCK_ORDER_ID = '22222222-2222-4222-8222-222222222001';
const MOCK_QUOTE_HASH = 'aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899';

const MOCK_ORDER_PREVIEW_READY = {
  order: {
    id: MOCK_ORDER_ID,
    workspace_id: 'ws-1',
    created_by_user_id: 'u-1',
    line_slug: 'meme-puppet-v1',
    title: '職場反轉三拍迷因短片',
    aspect: '9:16',
    current_revision_id: 'rev-1',
    status: 'PREVIEW_READY',
    last_error: '',
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:05:00Z',
  },
  current_revision: {
    id: 'rev-1',
    order_id: MOCK_ORDER_ID,
    workspace_id: 'ws-1',
    rev_no: 1,
    kind: 'INITIAL',
    inputs: { script_or_topic: '老闆半夜傳訊息', duration_sec: 15 },
    pricing_version: 1,
    quote_credits: 9,
    quote_hash: MOCK_QUOTE_HASH,
    quote_expires_at: '2099-12-06T00:05:00Z',
    preview_storage_key: 'workspaces/ws-1/preview.mp4',
    output_storage_key: '',
    manifest_storage_key: '',
    qc_report: {},
    created_at: '2026-12-05T00:00:00Z',
  },
  revisions: [],
  jobs: [
    {
      id: 'job-preview-1',
      order_id: MOCK_ORDER_ID,
      revision_id: 'rev-1',
      workspace_id: 'ws-1',
      step_key: 'preview_animatic',
      mode: 'PREVIEW_ANIMATIC',
      worker_type: 'channel_studio',
      priority: 10,
      no_spend: true,
      status: 'SUCCEEDED',
      leased_by: 'worker-local-1',
      available_at: '2026-12-05T00:00:00Z',
      progress_pct: 100,
      progress_message: 'preview ready',
      attempts: 1,
      max_attempts: 2,
      payload: {},
      result: {},
      last_error: '',
      created_at: '2026-12-05T00:00:00Z',
      updated_at: '2026-12-05T00:05:00Z',
    },
  ],
  preview_url: 'http://127.0.0.1:19000/studio-hub/preview.mp4',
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
      this.emit('connected', JSON.stringify({ workspace_id: 'ws-1' }));
    });
  }

  addEventListener(type: string, cb: (ev: Event) => void) {
    if (!this.listeners[type]) this.listeners[type] = [];
    this.listeners[type].push(cb);
  }

  emit(type: string, data: string) {
    const ev = new MessageEvent(type, { data });
    for (const fn of this.listeners[type] ?? []) {
      fn(ev);
    }
  }

  close() {
    this.closed = true;
  }
}

function jsonResp(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('Studio Hub Web Workbench UI', () => {
  let approveCalls: Array<{ url: string; headers: Record<string, string>; body: Record<string, unknown> }>;

  beforeEach(() => {
    clearCsrfToken();
    setCsrfToken('csrf_web_session_token_999');
    MockEventSource.instances = [];
    approveCalls = [];
    vi.stubGlobal('EventSource', MockEventSource as unknown as typeof EventSource);

    let currentOrderDetail = structuredClone(MOCK_ORDER_PREVIEW_READY);

    const fetchMock = vi.fn<typeof fetch>(async (input, init) => {
      const url = typeof input === 'string' ? input : input.toString();
      const method = (init?.method ?? 'GET').toUpperCase();

      if (url === '/api/v1/auth/me') {
        return jsonResp({
          csrf_token: 'csrf_web_session_token_999',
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
            available_credits: 120,
            frozen_credits: 0,
            updated_at: '2026-12-05T00:00:00Z',
          },
        });
      }

      if (url.startsWith('/api/v1/catalog/lines')) {
        const u = new URL(url, 'http://127.0.0.1:15173');
        const cat = u.searchParams.get('category');
        const filtered = cat ? MOCK_LINES.filter((l) => l.category === cat) : MOCK_LINES;
        return jsonResp({ lines: filtered });
      }

      if (url.startsWith('/api/v1/catalog/templates')) {
        const u = new URL(url, 'http://127.0.0.1:15173');
        const cat = u.searchParams.get('category');
        const filtered = cat ? MOCK_TEMPLATES.filter((t) => t.category === cat) : MOCK_TEMPLATES;
        return jsonResp({ templates: filtered });
      }

      if (url.startsWith('/api/v1/orders') && method === 'GET' && !url.includes(MOCK_ORDER_ID)) {
        return jsonResp({ orders: [currentOrderDetail.order] });
      }

      if (url === `/api/v1/orders/${MOCK_ORDER_ID}` && method === 'GET') {
        return jsonResp(currentOrderDetail);
      }

      if (url === `/api/v1/orders/${MOCK_ORDER_ID}/approve-spend` && method === 'POST') {
        const headers = (init?.headers ?? {}) as Record<string, string>;
        const body = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
        approveCalls.push({ url, headers, body });

        currentOrderDetail = {
          ...currentOrderDetail,
          order: { ...currentOrderDetail.order, status: 'PAID_QUEUED' },
          jobs: [
            ...currentOrderDetail.jobs,
            {
              id: 'job-final-1',
              order_id: MOCK_ORDER_ID,
              revision_id: 'rev-1',
              workspace_id: 'ws-1',
              step_key: 'render_final',
              mode: 'render_final',
              worker_type: 'channel_studio',
              priority: 100,
              no_spend: true,
              status: 'QUEUED',
              leased_by: '',
              available_at: '2026-12-05T00:06:00Z',
              progress_pct: 0,
              progress_message: 'queued',
              attempts: 0,
              max_attempts: 3,
              payload: {},
              result: {},
              last_error: '',
              created_at: '2026-12-05T00:06:00Z',
              updated_at: '2026-12-05T00:06:00Z',
            },
          ],
        };

        return jsonResp(
          {
            order: currentOrderDetail.order,
            revision: currentOrderDetail.current_revision,
            reservation: {
              wallet: {
                workspace_id: 'ws-1',
                available_credits: 111,
                frozen_credits: 9,
                updated_at: '2026-12-05T00:06:00Z',
              },
              reservation: {
                id: 'res-1',
                workspace_id: 'ws-1',
                order_id: MOCK_ORDER_ID,
                revision_id: 'rev-1',
                reserved_credits: 9,
                settled_credits: 0,
                status: 'ACTIVE',
                reserve_idempotency_key: String(body.idempotency_key),
                created_at: '2026-12-05T00:06:00Z',
              },
              replayed: false,
            },
            job: {
              id: 'job-final-1',
              order_id: MOCK_ORDER_ID,
              revision_id: 'rev-1',
              workspace_id: 'ws-1',
              step_key: 'render_final',
              mode: 'RENDER_FINAL',
              worker_type: 'channel_studio',
              priority: 100,
              no_spend: false,
              status: 'QUEUED',
              leased_by: '',
              available_at: '2026-12-05T00:06:00Z',
              progress_pct: 0,
              progress_message: 'queued',
              attempts: 0,
              max_attempts: 3,
              payload: {},
              result: {},
              last_error: '',
              created_at: '2026-12-05T00:06:00Z',
              updated_at: '2026-12-05T00:06:00Z',
            },
          },
          202,
        );
      }

      if (url.startsWith('/api/v1/assets') && method === 'GET') {
        return jsonResp({ assets: [] });
      }

      if (url === '/api/v1/assets/init' && method === 'POST') {
        const body = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
        return jsonResp({
          asset: {
            id: 'asset-dedup-1',
            workspace_id: 'ws-1',
            kind: body.kind,
            name: body.name,
            sha256: body.sha256,
            storage_key: `workspaces/ws-1/blobs/${String(body.sha256)}`,
            mime_type: 'image/png',
            size_bytes: body.size_bytes,
            status: 'READY',
            metadata: {},
            created_at: '2026-12-05T00:00:00Z',
            updated_at: '2026-12-05T00:00:00Z',
          },
          deduplicated: true,
        });
      }

      if (url.startsWith('/api/v1/billing/wallet') && method === 'GET') {
        return jsonResp({
          wallet: {
            workspace_id: 'ws-1',
            available_credits: 120,
            frozen_credits: 0,
            updated_at: '2026-12-05T00:00:00Z',
          },
          entries: [
            {
              id: 'le-1',
              workspace_id: 'ws-1',
              entry_type: 'REDEEM',
              credits_delta: 120,
              frozen_delta: 0,
              available_after: 120,
              frozen_after: 0,
              provider_cost_usd_micros: 0,
              idempotency_key: 'redeem-1',
              note: 'BETA-120',
              created_at: '2026-12-05T00:00:00Z',
            },
          ],
        });
      }

      if (url === '/api/v1/auth/bridge-tokens' && method === 'POST') {
        return jsonResp(
          {
            token_id: 'bt-1',
            bearer_token: 'shb_test_bridge_token_value',
            token_kind: 'bridge_mcp',
            label: 'Codex / Claude 本地橋接',
            spend_allowed: false,
            expires_at: '2027-01-05T00:00:00Z',
          },
          201,
        );
      }

      return jsonResp({ error: 'not_found', message: `unhandled ${method} ${url}` }, 404);
    });

    vi.stubGlobal('fetch', fetchMock);
  });

  it('renders Template Wall categories & cards and opens pre-filled Order Drawer on 套用同款', async () => {
    const user = userEvent.setup();
    render(<App />);

    // Sidebar studio categories exist
    const sidebarCategoryGroup = screen.getByRole('group', { name: '工作室分類篩選' });
    expect(within(sidebarCategoryGroup).getByRole('button', { name: '全部工作室' })).toBeInTheDocument();
    expect(within(sidebarCategoryGroup).getByRole('button', { name: '迷因短影音' })).toBeInTheDocument();
    expect(within(sidebarCategoryGroup).getByRole('button', { name: 'YouTube 講解' })).toBeInTheDocument();
    expect(within(sidebarCategoryGroup).getByRole('button', { name: '電商帶貨' })).toBeInTheDocument();
    expect(within(sidebarCategoryGroup).getByRole('button', { name: 'AI 短劇' })).toBeInTheDocument();

    // Template cards render with aspect badge and estimated credits
    expect(await screen.findByText('職場反轉三拍迷因短片')).toBeInTheDocument();
    expect(screen.getByText('商業數據拆解（主講人＋動態折線圖）')).toBeInTheDocument();
    expect(screen.getByText('預估 9 點')).toBeInTheDocument();
    expect(screen.getByText('預估 20 點')).toBeInTheDocument();

    // Clicking 「套用同款」 opens Order Creation Drawer pre-filled with template default_inputs
    const applyButtons = screen.getAllByRole('button', { name: /套用同款/ });
    await user.click(applyButtons[0]);

    expect(await screen.findByText('套用同款・職場反轉三拍迷因短片')).toBeInTheDocument();
    const scriptField = screen.getByLabelText(/腳本或主題構想/) as HTMLTextAreaElement;
    expect(scriptField.value).toBe('老闆半夜傳訊息說這個功能明天上線很簡單吧');
  });

  it('shows locked quote and Web-only 確認扣點製作 on PREVIEW_READY order and sends quote_hash + idempotency_key + X-CSRF-Token', async () => {
    // F5 discards the module's memory token while the HttpOnly session survives.
    clearCsrfToken();
    const user = userEvent.setup();
    render(<App />);

    // Wait for auth/me wallet to load
    await screen.findByText('120');

    // Switch to 我的訂單
    await user.click(screen.getByRole('button', { name: /我的訂單/ }));

    // Locked quote, truncated quote_hash, preview video, and Web-only approve button appear
    expect(await screen.findByText('已鎖定 24 小時正式成片報價')).toBeInTheDocument();
    expect(screen.getByText('aabbccddeeff…')).toBeInTheDocument();
    expect(screen.getByText('僅限網頁工作台扣點閘門')).toBeInTheDocument();

    const videoEl = document.querySelector('video');
    expect(videoEl).not.toBeNull();
    expect(videoEl?.getAttribute('src')).toBe('http://127.0.0.1:19000/studio-hub/preview.mp4');

    const approveBtn = screen.getByRole('button', { name: /確認扣點製作/ });
    await user.click(approveBtn);

    await waitFor(() => {
      expect(approveCalls).toHaveLength(1);
    });

    const call = approveCalls[0];
    expect(call.url).toBe(`/api/v1/orders/${MOCK_ORDER_ID}/approve-spend`);
    expect(call.headers['X-CSRF-Token']).toBe('csrf_web_session_token_999');
    expect(call.body.quote_hash).toBe(MOCK_QUOTE_HASH);
    expect(typeof call.body.idempotency_key).toBe('string');
    expect(String(call.body.idempotency_key)).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i,
    );

    // Wallet updates from 120 -> 111 available & 9 frozen
    expect(await screen.findByText('111')).toBeInTheDocument();
    expect(screen.getByText('已確認扣點並送入正式高優佇列')).toBeInTheDocument();
    expect(screen.getByText('預扣 9 點，算圖完成後自動依實耗結算。')).toBeInTheDocument();
    // Paid render_final job step must NOT be mislabeled as "0 點預演" even when no_spend=true
    expect(await screen.findByText('正式扣點 · 模擬')).toBeInTheDocument();
  });

  it('computes SHA-256 on Asset Vault upload and displays 秒傳去重命中 on deduplicated hit', async () => {
    const user = userEvent.setup();
    render(<App />);
    await screen.findByText('120');

    await user.click(screen.getByRole('button', { name: /素材資產庫/ }));
    await screen.findByRole('heading', { name: '素材資產庫' });

    const fileInput = document.getElementById('asset-file-input') as HTMLInputElement;
    const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
    const file = new File([pngBytes], 'hero-product.png', { type: 'image/png' });

    await user.upload(fileInput, file);

    expect(await screen.findByText('秒傳去重命中')).toBeInTheDocument();
  });

  it.each([
    ['FAILED_REFUNDED', '這筆任務已退款'],
    ['COMPLETED', '成片已完成'],
    ['RENDERING', '高畫質算圖中'],
    ['PAID_QUEUED', '正式算圖排隊中'],
  ])('reuses the approval key after a lost response and reports %s without announcing a new charge', async (status, title) => {
    const fallback = globalThis.fetch;
    const attempts: Record<string, unknown>[] = [];
    let reject!: (err: Error) => void;
    vi.stubGlobal('fetch', vi.fn<typeof fetch>((input, init) => {
      if (String(input).endsWith('/approve-spend')) {
        attempts.push(JSON.parse(String(init?.body)));
        if (attempts.length === 2) {
          return Promise.resolve(jsonResp({
            order: { ...MOCK_ORDER_PREVIEW_READY.order, status },
            reservation: { replayed: true },
          }, 200));
        }
        return new Promise((_resolve, fail) => { reject = fail; });
      }
      return fallback(input, init);
    }));
    render(<App />);
    await screen.findByText('120');
    fireEvent.click(screen.getByRole('button', { name: /我的訂單/ }));
    const button = await screen.findByRole('button', { name: /確認扣點製作/ });
    act(() => { fireEvent.click(button); fireEvent.click(button); });
    expect(attempts).toHaveLength(1);
    expect(button).toBeDisabled();
    await act(async () => reject(new TypeError('network response lost')));
    expect(button).toBeEnabled();
    fireEvent.click(button);
    expect(attempts).toHaveLength(2);
    expect(attempts[1].idempotency_key).toBe(attempts[0].idempotency_key);
    const toast = (await screen.findByText('這次沒有再扣點。')).closest('[role="status"]');
    expect(toast).toHaveTextContent(title);
    expect(toast).not.toHaveTextContent(/預扣|結算|送入|已排隊/);
  });

  it('coalesces order event reloads and never allows parallel event requests', async () => {
    const fallback = globalThis.fetch;
    const lists: Array<(r: Response) => void> = [];
    const details: Array<(r: Response) => void> = [];
    let deferReads = false;
    vi.stubGlobal('fetch', vi.fn<typeof fetch>((input, init) => {
      const url = String(input);
      if (deferReads && url.startsWith('/api/v1/orders?')) return new Promise((resolve) => lists.push(resolve));
      if (deferReads && url === `/api/v1/orders/${MOCK_ORDER_ID}`) return new Promise((resolve) => details.push(resolve));
      return fallback(input, init);
    }));
    const view = render(<App />);
    await screen.findByText('120');
    fireEvent.click(screen.getByRole('button', { name: /我的訂單/ }));
    await screen.findByRole('button', { name: /確認扣點製作/ });
    deferReads = true;
    vi.useFakeTimers();
    try {
      const burst = () => { for (let i = 0; i < 50; i++) MockEventSource.instances[0].emit('order.preview_ready', JSON.stringify({ type: 'order.preview_ready', order_id: MOCK_ORDER_ID, message: String(i) })); };
      act(burst);
      await act(async () => { vi.advanceTimersByTime(250); });
      expect(lists).toHaveLength(1);
      expect(details).toHaveLength(1);
      act(burst);
      await act(async () => { vi.advanceTimersByTime(1000); });
      expect(lists).toHaveLength(1);
      expect(details).toHaveLength(1);
      await act(async () => {
        lists[0](jsonResp({ orders: [MOCK_ORDER_PREVIEW_READY.order] }));
        details[0](jsonResp(MOCK_ORDER_PREVIEW_READY));
      });
      await act(async () => { vi.advanceTimersByTime(250); });
      expect(lists).toHaveLength(2);
      expect(details).toHaveLength(2);
      view.unmount();
      expect(vi.getTimerCount()).toBe(0);
    } finally { vi.useRealTimers(); }
  });

  it('mints one-time bridge_mcp token with security reminder and copyable studio-bridge install-codex snippet', async () => {
    const user = userEvent.setup();
    render(<App />);
    await screen.findByText('120');

    await user.click(screen.getByRole('button', { name: /點數與 MCP 橋接/ }));
    await screen.findByRole('heading', { name: '本地 Codex / MCP 橋接憑證' });

    await user.click(screen.getByRole('button', { name: /產生本地 Codex \/ MCP 橋接 Token/ }));

    expect(await screen.findByText('shb_test_bridge_token_value')).toBeInTheDocument();
    expect(screen.getAllByText(/此 Token 無法繞過網頁扣點確認/).length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText(/studio-bridge install-codex/)).toBeInTheDocument();
  });

  it('streams live SSE job.progress events into the workbench progress bar and event log', async () => {
    const user = userEvent.setup();
    render(<App />);
    await screen.findByText('120');

    await user.click(screen.getByRole('button', { name: /我的訂單/ }));
    expect(await screen.findByTestId('sse-status-badge')).toHaveTextContent('SSE 即時串流已連線');

    const es = MockEventSource.instances[0];
    expect(es?.url).toBe('/api/v1/events/stream');

    act(() => {
      es.emit(
        'job.progress',
        JSON.stringify({
          type: 'job.progress',
          workspace_id: 'ws-1',
          order_id: MOCK_ORDER_ID,
          status: 'RUNNING',
          progress_pct: 68,
          message: 'Remotion 字卡合成中',
          timestamp: '2026-12-05T00:07:00Z',
        }),
      );
    });

    expect(await screen.findByText('68%')).toBeInTheDocument();
    expect(screen.getAllByText('Remotion 字卡合成中').length).toBeGreaterThanOrEqual(1);
    const bar = screen.getByRole('progressbar');
    expect(bar).toHaveAttribute('aria-valuenow', '68');
  });

  it('waits for a single real logout, closes SSE and stays logged out after reload', async () => {
    const fallback = globalThis.fetch;
    let complete!: () => void;
    let loggedOut = false;
    const fetchMock = vi.fn<typeof fetch>((input, init) => {
      if (input === '/api/v1/auth/logout') return new Promise((resolve) => { complete = () => { loggedOut = true; resolve(new Response(null, { status: 204 })); }; });
      if (input === '/api/v1/auth/me' && loggedOut) return Promise.resolve(jsonResp({ error: 'unauthorized' }, 401));
      return fallback(input, init);
    });
    vi.stubGlobal('fetch', fetchMock);
    const view = render(<App />);
    const logout = await screen.findByRole('button', { name: '登出工作階段' });
    act(() => { fireEvent.click(logout); fireEvent.click(logout); });
    expect(fetchMock.mock.calls.filter(([url]) => url === '/api/v1/auth/logout')).toHaveLength(1);
    expect(logout).toBeDisabled();
    expect(screen.getByText('120')).toBeInTheDocument();
    await act(async () => complete());
    expect(await screen.findByText('已登出工作階段')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '登出工作階段' })).not.toBeInTheDocument();
    expect(getCsrfToken()).toBeNull();
    expect(MockEventSource.instances.every((s) => s.closed)).toBe(true);
    view.unmount();
    render(<App />);
    await waitFor(() => expect(fetchMock.mock.calls.filter(([url]) => url === '/api/v1/auth/me')).toHaveLength(2));
    expect(screen.queryByRole('button', { name: '登出工作階段' })).not.toBeInTheDocument();
  });

  it('preserves the authenticated UI and token when server logout fails', async () => {
    const fallback = globalThis.fetch;
    vi.stubGlobal('fetch', vi.fn<typeof fetch>((input, init) => input === '/api/v1/auth/logout'
      ? Promise.resolve(jsonResp({ error: 'internal_error' }, 500)) : fallback(input, init)));
    render(<App />);
    const logout = await screen.findByRole('button', { name: '登出工作階段' });
    fireEvent.click(logout);
    expect(await screen.findByText('無法確認登出，請重試')).toBeInTheDocument();
    expect(logout).toBeEnabled();
    expect(screen.getByText('120')).toBeInTheDocument();
    expect(getCsrfToken()).toBe('csrf_web_session_token_999');
    expect(MockEventSource.instances[0].closed).toBe(false);
  });

  it('bounds notification timers and keeps one wallet refresh in flight during event bursts', async () => {
    const fallback = globalThis.fetch;
    const pending: Array<(r: Response) => void> = [];
    let meCalls = 0;
    vi.stubGlobal('fetch', vi.fn<typeof fetch>((input, init) => {
      if (input === '/api/v1/auth/me' && ++meCalls > 1) return new Promise((resolve) => pending.push(resolve));
      return fallback(input, init);
    }));
    const view = render(<App />);
    await screen.findByRole('button', { name: '登出工作階段' });
    vi.useFakeTimers();
    try {
      const source = MockEventSource.instances[0];
      const burst = () => { for (let i = 0; i < 50; i++) source.emit('project.take_ready', JSON.stringify({ type: 'project.take_ready', message: String(i) })); };
      act(burst);
      // Four visible notification timers plus one debounced wallet refresh.
      expect(vi.getTimerCount()).toBeLessThanOrEqual(5);
      await act(async () => { vi.advanceTimersByTime(250); });
      expect(pending).toHaveLength(1);
      act(burst);
      await act(async () => { vi.advanceTimersByTime(1000); });
      expect(pending).toHaveLength(1);
      await act(async () => pending[0](jsonResp({ principal: { user_id: 'u-1', workspace_id: 'ws-1', token_id: 'tok-web-1', token_kind: 'web_session' }, csrf_token: 'csrf_web_session_token_999', wallet: { available_credits: 120, frozen_credits: 0 } })));
      await act(async () => { vi.advanceTimersByTime(250); });
      expect(pending).toHaveLength(2);
      view.unmount();
      expect(vi.getTimerCount()).toBe(0);
    } finally { vi.useRealTimers(); }
  });
});
