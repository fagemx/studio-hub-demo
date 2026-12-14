import { act, fireEvent, render, renderHook, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ProjectStudio } from '../components/ProjectStudio';
import { api } from '../lib/api';
import type { ProjectDetail, ProjectSummary, RealtimeEvent } from '../lib/types';
import { shotDraft, useProjectDrafts } from '../hooks/useProjectDrafts';
import { projectTimelineDurationMs } from '../lib/timeline';

const MOCK_PACKS = [
  {
    slug: 'ad-short',
    version: '1.0.0',
    name: '四格廣告短片包（12 秒賣點結構）',
    category: 'ecom',
    tagline: '開頭鉤子 / 核心賣點 / 反轉證明 / CTA',
    default_aspect: '9:16',
    supported_aspects: ['9:16', '16:9', '1:1'],
    compose_capability: 'studio.compose',
    doc_tabs: [
      { kind: 'brief', label: '四格企劃文案', description: '文案與核心梗' },
      { kind: 'script', label: '口播與字幕', description: '逐鏡台詞' },
      { kind: 'storyboard', label: '四格分鏡', description: '逐鏡調度' },
    ],
    default_docs: { brief: '# 初始文案', script: '1. 初始口播' },
    default_shots: [],
  },
];

const MOCK_PROJECT_DETAIL = {
  project: {
    id: 'proj-1',
    workspace_id: 'ws-1',
    created_by_user_id: 'u-1',
    pack_slug: 'ad-short',
    title: '獨立工作台首支四格廣告',
    aspect: '9:16',
    status: 'ACTIVE',
    settings: {},
    active_master_storage_key: '',
    active_master_manifest_key: '',
    active_master_rev: 0,
    last_compose_status: 'IDLE',
    last_compose_error: '',
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:00:00Z',
  },
  pack: MOCK_PACKS[0],
  docs: [
    {
      id: 'doc-1',
      project_id: 'proj-1',
      workspace_id: 'ws-1',
      doc_kind: 'brief',
      rev_no: 1,
      title: '四格企劃文案',
      content_md: '# 初始文案',
      structured: {},
      updated_by_source: 'bridge_mcp',
      created_at: '2026-12-05T00:00:00Z',
    },
  ],
  shots: [
    {
      id: 'shot-1',
      project_id: 'proj-1',
      workspace_id: 'ws-1',
      shot_key: 'S01_hook',
      sort_order: 10,
      title: '01 開頭鉤子',
      track: 'video',
      duration_ms: 3000,
      capability: 'studio.card',
      provider: 'builtin_studio',
      prompt: '痛點鉤子畫面',
      narration: '還在跨五個平台切來切去？',
      params: {},
      source_doc_rev: 1,
      stale: false,
      takes: [
        {
          id: 'take-1',
          project_id: 'proj-1',
          shot_id: 'shot-1',
          workspace_id: 'ws-1',
          take_no: 1,
          intake_mode: 'worker',
          capability: 'studio.card',
          provider: 'builtin_studio',
          status: 'READY',
          storage_key: 'workspaces/ws-1/shot1.mp4',
          manifest_storage_key: '',
          duration_ms: 3000,
          cost_credits: 0,
          source_recipe: { provider: 'builtin_studio', prompt: '痛點鉤子畫面' },
          error_message: '',
          media_url: 'http://127.0.0.1:19000/shot1.mp4',
          created_at: '2026-12-05T00:00:00Z',
          updated_at: '2026-12-05T00:00:00Z',
        },
      ],
      active_take_id: 'take-1',
      created_at: '2026-12-05T00:00:00Z',
      updated_at: '2026-12-05T00:00:00Z',
    },
  ],
  library_items: [
    {
      id: 'char-1',
      workspace_id: 'ws-1',
      kind: 'character',
      name: '林清晏',
      summary: '冷靜女主',
      tags: ['女主'],
      spec: { appearance_prompt: '清冷眼神' },
      asset_ids: [],
      created_at: '2026-12-05T00:00:00Z',
      updated_at: '2026-12-05T00:00:00Z',
    },
  ],
  recent_jobs: [],
};

function fixture(): ProjectDetail {
  const d = structuredClone(MOCK_PROJECT_DETAIL) as ProjectDetail;
  d.docs.push({ ...d.docs[0], id: 'doc-2', doc_kind: 'script', title: '口播與字幕', content_md: '初始口播' });
  d.shots.push({ ...d.shots[0], id: 'shot-2', shot_key: 'S02', title: '第二鏡', takes: [], active_take_id: undefined });
  return d;
}
function summary(d: ProjectDetail): ProjectSummary {
  return { ...d.project, shot_count: d.shots.length, ready_shots: 0, stale_shots: 0, total_duration_ms: 6000 };
}
function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}
function readyEvent(n: number): RealtimeEvent {
  return { type: 'project.take_ready', project_id: 'proj-1', workspace_id: 'ws-1', status: 'READY', progress_pct: 100, message: String(n), timestamp: String(n) };
}

describe('Four-track displayed timeline duration', () => {
  it('uses the 2s target video instead of the 5s take source and excludes auxiliary durations', () => {
    const data = fixture();
    const video = { ...data.shots[0], duration_ms: 2000, active_take: { ...data.shots[0].takes[0], duration_ms: 5000 } };
    const shots = [video, ...['voice', 'sfx', 'overlay'].map((track) => ({ ...data.shots[1], track, duration_ms: 2000 }))];
    expect(projectTimelineDurationMs(shots)).toBe(2000);
  });

  it('includes explicit video gaps while auxiliary offsets and tails never extend the base', () => {
    const data = fixture();
    const shots = [
      { ...data.shots[0], duration_ms: 2000, sort_order: 10 },
      { ...data.shots[1], duration_ms: 2000, sort_order: 20, params: { start_ms: 5000 } },
      { ...data.shots[1], track: 'voice', duration_ms: 10000, params: { start_ms: 1000 } },
    ];
    expect(projectTimelineDurationMs(shots)).toBe(7000);
  });

  it('defaults to sequential video targets in server sort order', () => {
    const data = fixture();
    const shots = [
      { ...data.shots[1], duration_ms: 3000, sort_order: 30 },
      { ...data.shots[0], duration_ms: 2000, sort_order: 10, params: { start_ms: 1000 } },
      { ...data.shots[1], duration_ms: 1000, sort_order: 20, params: {} },
    ];
    expect(projectTimelineDurationMs(shots)).toBe(7000);
  });
});

describe('Project draft reconciliation', () => {
  it('preserves each dirty item across refresh and another document save, and supports explicit conflict reload', () => {
    const data = fixture();
    const { result } = renderHook(() => useProjectDrafts('proj-1'));
    act(() => result.current.mergeServer('proj-1', data));
    act(() => {
      result.current.setDocDrafts((p) => ({ ...p, brief: 'local brief', script: 'saved script' }));
      result.current.setShotDrafts((p) => ({ ...p, 'shot-1': { ...p['shot-1'], prompt: 'local prompt' } }));
    });
    data.docs[1] = { ...data.docs[1], id: 'script-v2', rev_no: 2, content_md: 'saved script' };
    act(() => result.current.savedDoc('proj-1', 'script', 'saved script', data.docs[1]));
    data.docs[0] = { ...data.docs[0], id: 'brief-v2', rev_no: 2, content_md: 'remote brief' };
    data.shots[0].prompt = 'remote prompt';
    act(() => result.current.mergeServer('proj-1', data));
    expect(result.current.docDrafts).toMatchObject({ brief: 'local brief', script: 'saved script' });
    expect(result.current.shotDrafts['shot-1'].prompt).toBe('local prompt');
    expect(result.current.conflicts.sort()).toEqual(['doc:brief', 'shot:shot-1']);
    act(() => result.current.reloadConflicts('proj-1'));
    expect(result.current.docDrafts.brief).toBe('remote brief');
    expect(result.current.shotDrafts['shot-1'].prompt).toBe('remote prompt');
    expect(result.current.conflicts).toHaveLength(0);
  });

  it('acks only submitted versions so edits during saves remain dirty through subsequent refresh', () => {
    const data = fixture();
    const { result } = renderHook(() => useProjectDrafts('proj-1'));
    act(() => result.current.mergeServer('proj-1', data));
    const submittedShot = { ...shotDraft(data.shots[0]), prompt: 'submitted' };
    act(() => {
      result.current.setDocDrafts((p) => ({ ...p, brief: 'newer local text' }));
      result.current.setShotDrafts((p) => ({ ...p, 'shot-1': { ...submittedShot, prompt: 'newer local prompt' } }));
    });
    data.docs[0] = { ...data.docs[0], id: 'brief-v2', rev_no: 2, content_md: 'submitted' };
    data.shots[0].prompt = 'submitted';
    act(() => {
      result.current.savedDoc('proj-1', 'brief', 'submitted', data.docs[0]);
      result.current.savedShot('proj-1', 'shot-1', submittedShot, data.shots[0]);
      result.current.mergeServer('proj-1', data);
    });
    expect(result.current.docDrafts.brief).toBe('newer local text');
    expect(result.current.shotDrafts['shot-1'].prompt).toBe('newer local prompt');
    expect(result.current.conflicts).toHaveLength(0);
    data.docs[0].rev_no++;
    data.docs[0].content_md = 'external change';
    act(() => result.current.mergeServer('proj-1', data));
    expect(result.current.conflicts).toContain('doc:brief');
    expect(result.current.docDrafts.brief).toBe('newer local text');
  });

  it('isolates drafts and late save acknowledgements by project', () => {
    const data = fixture();
    const { result, rerender } = renderHook(({ id }) => useProjectDrafts(id), { initialProps: { id: 'proj-1' } });
    act(() => { result.current.mergeServer('proj-1', data); result.current.setDocDrafts((p) => ({ ...p, brief: 'one draft', script: 'submitted' })); });
    rerender({ id: 'proj-2' });
    act(() => { result.current.mergeServer('proj-2', data); result.current.setDocDrafts((p) => ({ ...p, brief: 'two draft' })); });
    act(() => result.current.savedDoc('proj-1', 'script', 'submitted', { ...data.docs[1], content_md: 'submitted', rev_no: 2 }));
    expect(result.current.docDrafts.brief).toBe('two draft');
    rerender({ id: 'proj-1' });
    expect(result.current.docDrafts.brief).toBe('one draft');
    expect(result.current.docDrafts.script).toBe('submitted');
  });
});

describe('ProjectStudio refresh and mutation races', () => {
  let data: ProjectDetail;
  const toast = vi.fn();
  const reauth = vi.fn();
  beforeEach(() => {
    vi.restoreAllMocks();
    data = fixture();
    vi.spyOn(api, 'listPacks').mockResolvedValue([data.pack!]);
    vi.spyOn(api, 'listProjects').mockImplementation(async () => [summary(data)]);
    vi.spyOn(api, 'listAssets').mockResolvedValue([]);
    vi.spyOn(api, 'getProject').mockImplementation(async () => structuredClone(data));
  });
  afterEach(() => vi.useRealTimers());
  const ui = (events: RealtimeEvent[] = []) => <ProjectStudio sseEvents={events} onToast={toast} onRequireReauth={reauth} />;

  it('preserves a dirty brief while saving another doc and while SSE changes the server version', async () => {
    vi.spyOn(api, 'putProjectDoc').mockImplementation(async (_id, kind, input) => {
      const index = data.docs.findIndex((d) => d.doc_kind === kind);
      data.docs[index] = { ...data.docs[index], id: `${kind}-v2`, rev_no: 2, content_md: input.content_md };
      return { doc: structuredClone(data.docs[index]), marked_shots_stale: 0 };
    });
    const view = render(ui());
    await screen.findByLabelText('S01_hook 標題');
    fireEvent.click(screen.getByRole('tab', { name: /四格企劃文案/ }));
    fireEvent.change(screen.getByLabelText('四格企劃文案 內容'), { target: { value: 'unsaved brief' } });
    fireEvent.click(screen.getByRole('tab', { name: /口播與字幕/ }));
    fireEvent.change(screen.getByLabelText('口播與字幕 內容'), { target: { value: 'saved script' } });
    fireEvent.click(screen.getByRole('button', { name: '儲存新版本' }));
    await waitFor(() => expect(api.getProject).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole('tab', { name: /四格企劃文案/ }));
    expect(screen.getByLabelText('四格企劃文案 內容')).toHaveValue('unsaved brief');
    data.docs[0] = { ...data.docs[0], id: 'brief-v2', rev_no: 2, content_md: 'server brief' };
    view.rerender(ui([readyEvent(1)]));
    expect(await screen.findByText(/已保留你的未儲存草稿/)).toBeInTheDocument();
    expect(screen.getByLabelText('四格企劃文案 內容')).toHaveValue('unsaved brief');
    fireEvent.click(screen.getByRole('button', { name: '載入伺服器版本' }));
    expect(screen.getByLabelText('四格企劃文案 內容')).toHaveValue('server brief');
  });

  it('keeps edits made during a save and prevents duplicate save entry', async () => {
    const pending = deferred<Awaited<ReturnType<typeof api.putProjectDoc>>>();
    const save = vi.spyOn(api, 'putProjectDoc').mockReturnValue(pending.promise);
    render(ui());
    await screen.findByLabelText('S01_hook 標題');
    fireEvent.click(screen.getByRole('tab', { name: /四格企劃文案/ }));
    const field = screen.getByLabelText('四格企劃文案 內容');
    fireEvent.change(field, { target: { value: 'submitted' } });
    const button = screen.getByRole('button', { name: '儲存新版本' });
    act(() => { fireEvent.click(button); fireEvent.click(button); });
    expect(save).toHaveBeenCalledTimes(1);
    fireEvent.change(field, { target: { value: 'edited while saving' } });
    data.docs[0] = { ...data.docs[0], id: 'brief-v2', rev_no: 2, content_md: 'submitted' };
    await act(async () => pending.resolve({ doc: structuredClone(data.docs[0]), marked_shots_stale: 0 }));
    expect(field).toHaveValue('edited while saving');
    expect(screen.getByRole('button', { name: '儲存新版本' })).toBeEnabled();
  });

  it('renders target duration separately from the source take length', async () => {
    data.shots[0].duration_ms = 2000;
    data.shots[0].active_take = { ...data.shots[0].takes[0], duration_ms: 5000 };
    data.shots[1].track = 'overlay';
    render(ui());
    await screen.findByLabelText('S01_hook 標題');
    expect(screen.getByText('總長約 2.0s')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('tab', { name: '剪輯台與 0 點合片' }));
    expect(screen.getByText('目標 2.0s · 來源 5.0s')).toBeInTheDocument();
    expect(screen.getByText(/預計總長 2.0 秒/)).toBeInTheDocument();
  });

  it('locks each shot independently until its own operation ends', async () => {
    const one = deferred<Awaited<ReturnType<typeof api.updateProjectShot>>>();
    const two = deferred<Awaited<ReturnType<typeof api.updateProjectShot>>>();
    const save = vi.spyOn(api, 'updateProjectShot').mockImplementation((_id, shotId) => shotId === 'shot-1' ? one.promise : two.promise);
    render(ui());
    await screen.findByLabelText('S01_hook 標題');
    const buttons = screen.getAllByRole('button', { name: '儲存設定' });
    act(() => { fireEvent.click(buttons[0]); fireEvent.click(buttons[1]); fireEvent.click(buttons[0]); });
    expect(save).toHaveBeenCalledTimes(2);
    expect(buttons[0]).toBeDisabled();
    expect(buttons[1]).toBeDisabled();
    await act(async () => two.resolve(data.shots[1]));
    expect(buttons[0]).toBeDisabled();
    expect(buttons[1]).toBeEnabled();
    fireEvent.click(buttons[0]);
    expect(save).toHaveBeenCalledTimes(2);
    await act(async () => one.resolve(data.shots[0]));
    expect(buttons[0]).toBeEnabled();
  });

  it('coalesces event bursts with one in-flight reload and cancels its timer on unmount', async () => {
    const view = render(ui());
    await screen.findByLabelText('S01_hook 標題');
    vi.useFakeTimers();
    const pending = deferred<ProjectDetail>();
    vi.mocked(api.getProject).mockReturnValueOnce(pending.promise);
    for (let i = 0; i < 50; i++) view.rerender(ui([readyEvent(i)]));
    await act(async () => { vi.advanceTimersByTime(250); });
    expect(api.getProject).toHaveBeenCalledTimes(2);
    for (let i = 50; i < 100; i++) view.rerender(ui([readyEvent(i)]));
    await act(async () => { vi.advanceTimersByTime(1000); });
    expect(api.getProject).toHaveBeenCalledTimes(2);
    await act(async () => pending.resolve(structuredClone(data)));
    await act(async () => { vi.advanceTimersByTime(250); });
    expect(api.getProject).toHaveBeenCalledTimes(3);
    view.rerender(ui([readyEvent(101)]));
    view.unmount();
    await act(async () => { vi.advanceTimersByTime(1000); });
    expect(api.getProject).toHaveBeenCalledTimes(3);
  });

  it('discards late responses for the old project and retains its draft when switching back', async () => {
    const second = fixture();
    second.project = { ...second.project, id: 'proj-2', title: '第二個專案' };
    second.shots[0].title = 'project two shot';
    vi.mocked(api.listProjects).mockResolvedValue([summary(data), summary(second)]);
    vi.mocked(api.getProject).mockImplementation(async (id) => structuredClone(id === 'proj-2' ? second : data));
    const view = render(ui());
    await screen.findByLabelText('S01_hook 標題');
    fireEvent.change(screen.getByLabelText('S01_hook 標題'), { target: { value: 'one local draft' } });
    // Selecting the already active row must not clear the editor.
    fireEvent.click(screen.getByRole('button', { name: /獨立工作台首支四格廣告/ }));
    expect(screen.getByLabelText('S01_hook 標題')).toHaveValue('one local draft');
    const old = deferred<ProjectDetail>();
    vi.mocked(api.getProject).mockReturnValueOnce(old.promise);
    view.rerender(ui([readyEvent(1)]));
    await waitFor(() => expect(api.getProject).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole('button', { name: /第二個專案/ }));
    expect(await screen.findByDisplayValue('project two shot')).toBeInTheDocument();
    await act(async () => old.resolve(structuredClone(data)));
    expect(screen.getByLabelText('S01_hook 標題')).toHaveValue('project two shot');
    fireEvent.click(screen.getByRole('button', { name: /獨立工作台首支四格廣告/ }));
    expect(await screen.findByDisplayValue('one local draft')).toBeInTheDocument();
  });
});

describe('ProjectStudio v2 Workbench', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it('renders project tabs, exports handoff pack, and queues 0-credit timeline compose', async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input.toString();
      const method = init?.method ?? 'GET';

      if (url.startsWith('/api/v1/packs')) {
        return new Response(JSON.stringify({ packs: MOCK_PACKS }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.startsWith('/api/v1/projects?') || url === '/api/v1/projects') {
        return new Response(
          JSON.stringify({
            projects: [
              {
                ...MOCK_PROJECT_DETAIL.project,
                shot_count: 1,
                ready_shots: 1,
                stale_shots: 0,
                total_duration_ms: 3000,
              },
            ],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      if (url.startsWith('/api/v1/assets')) {
        return new Response(JSON.stringify({ assets: [] }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url === '/api/v1/projects/proj-1' && method === 'GET') {
        return new Response(JSON.stringify(MOCK_PROJECT_DETAIL), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        });
      }
      if (url.includes('/handoff-pack')) {
        return new Response(
          JSON.stringify({
            version: '1.0',
            project_id: 'proj-1',
            project_title: '獨立工作台首支四格廣告',
            pack_slug: 'ad-short',
            aspect: '9:16',
            shot_id: 'shot-1',
            shot_key: 'S01_hook',
            shot_title: '01 開頭鉤子',
            target_provider: 'jimeng_pack',
            capability: 'studio.card',
            duration_ms: 3000,
            compiled_prompt: '痛點鉤子畫面\n[角色 林清晏] 清冷眼神',
            narration: '還在跨五個平台切來切去？',
            doc_revisions: { brief: 1 },
            params: {},
            return_hint: '在即夢生成完成後回填掛載。',
            generated_at: '2026-12-05T00:00:00Z',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      if (url === '/api/v1/projects/proj-1/compose' && method === 'POST') {
        return new Response(
          JSON.stringify({
            id: 'job-comp-1',
            project_id: 'proj-1',
            job_kind: 'project_compose',
            capability: 'studio.compose',
            status: 'QUEUED',
          }),
          { status: 202, headers: { 'Content-Type': 'application/json' } },
        );
      }
      return new Response(JSON.stringify({ error: 'unexpected_route', url }), { status: 404 });
    });

    vi.stubGlobal('fetch', fetchMock);
    const toastSpy = vi.fn();
    const user = userEvent.setup();

    render(
      <ProjectStudio
        sseEvents={[]}
        onToast={toastSpy}
        onRequireReauth={vi.fn()}
      />,
    );

    // Wait for project to load with shot S01_hook and Take v1
    await waitFor(() => {
      expect(screen.getByText('S01_hook')).toBeInTheDocument();
    });
    expect(screen.getByText('Take v1')).toBeInTheDocument();
    expect(screen.getByText('剪輯台採用中')).toBeInTheDocument();

    // Switch to upstream brief doc tab (non-linear navigation)
    await user.click(screen.getByRole('tab', { name: /四格企劃文案/ }));
    expect(screen.getByDisplayValue('# 初始文案')).toBeInTheDocument();

    // Switch back to storyboard & export Jimeng handoff pack
    await user.click(screen.getByRole('tab', { name: /分鏡與來源調度/ }));
    await user.click(screen.getByRole('button', { name: /匯出平台工作包/ }));
    await waitFor(() => {
      expect(screen.getByText(/外部平台工作包 · S01_hook/)).toBeInTheDocument();
    });
    expect(screen.getAllByText(/\[角色 林清晏\] 清冷眼神/).length).toBeGreaterThanOrEqual(1);

    // Close modal before clicking toolbar compose button
    await user.click(screen.getByRole('button', { name: '關閉視窗' }));

    // Trigger 0-credit timeline compose
    await user.click(screen.getByRole('button', { name: /0 點合片預覽/ }));
    await waitFor(() => {
      expect(toastSpy).toHaveBeenCalledWith(
        expect.objectContaining({ title: '0 點剪輯台合片已排隊' }),
      );
    });
  });
});
