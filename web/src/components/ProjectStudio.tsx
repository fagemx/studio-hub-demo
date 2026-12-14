import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  CheckCircle2,
  Clapperboard,
  Copy,
  Download,
  ExternalLink,
  FileText,
  Film,
  Layers,
  Package,
  Paperclip,
  Play,
  Plus,
  RefreshCw,
  Save,
  Sparkles,
  Trash2,
  Wand2,
} from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import { formatDateTime } from '../lib/format';
import { projectTimelineDurationMs } from '../lib/timeline';
import type {
  HandoffPack,
  ProjectDetail,
  ProjectShot,
  ProjectSummary,
  RealtimeEvent,
  ShotTake,
  SubjectAsset,
  ToastItem,
  WorkflowPack,
} from '../lib/types';
import { NativeModal } from './NativeModal';
import { useProjectDrafts } from '../hooks/useProjectDrafts';
import { useMutationLocks } from '../hooks/useMutationLocks';

interface ProjectStudioProps {
  sseEvents: RealtimeEvent[];
  onToast: (toast: Omit<ToastItem, 'id'>) => void;
  onRequireReauth: () => void;
}

const PROVIDER_OPTIONS = [
  { value: 'builtin_studio', label: '內建獨立字卡引擎（0 點）' },
  { value: 'local_tts', label: '本機聲音 Worker（0 點）' },
  { value: 'jimeng_pack', label: '即夢工作包來回（匯出+回填）' },
  { value: 'local_upload', label: '本機素材直掛（Codex / 上傳）' },
  { value: 'runninghub', label: 'RunningHub 雲端（網頁確認）' },
  { value: 'jimeng_api', label: '即夢 API（網頁確認）' },
];

function providerLabel(val: string): string {
  return PROVIDER_OPTIONS.find((p) => p.value === val)?.label ?? val;
}

export function ProjectStudio({ sseEvents, onToast, onRequireReauth }: ProjectStudioProps) {
  const newProjTitleId = useId();
  const [packs, setPacks] = useState<WorkflowPack[]>([]);
  const [projects, setProjects] = useState<ProjectSummary[]>([]);
  const [selectedProjectId, setSelectedProjectId] = useState<string | null>(null);
  const selectedProjectRef = useRef<string | null>(selectedProjectId);
  selectedProjectRef.current = selectedProjectId;
  const [detail, setDetail] = useState<ProjectDetail | null>(null);
  const [readyAssets, setReadyAssets] = useState<SubjectAsset[]>([]);
  const [loadingList, setLoadingList] = useState(true);
  const [loadingDetail, setLoadingDetail] = useState(false);

  // Active stage tab inside project: doc kind (e.g. 'brief', 'research', 'outline', 'script') | 'storyboard' | 'timeline'
  const [stageTab, setStageTab] = useState<string>('storyboard');

  // Create project modal
  const [createModalOpen, setCreateModalOpen] = useState(false);
  const [newPackSlug, setNewPackSlug] = useState('ad-short');
  const [newTitle, setNewTitle] = useState('');
  const [newAspect, setNewAspect] = useState('9:16');
  const drafts = useProjectDrafts(selectedProjectId);
  const { docDrafts, shotDrafts, setDocDrafts, setShotDrafts, mergeServer } = drafts;
  const operations = useMutationLocks();
  const creatingProject = operations.isLocked('create');
  const composing = operations.isLocked(`compose:${selectedProjectId}`);
  const requestVersion = useRef(0);
  const detailRef = useRef<ProjectDetail | null>(null);
  const detailController = useRef<AbortController | null>(null);
  const mounted = useRef(true);
  const currentProject = useCallback((id: string) => mounted.current && selectedProjectRef.current === id, []);
  const chooseProject = useCallback((id: string) => {
    if (selectedProjectRef.current === id) return;
    selectedProjectRef.current = id;
    requestVersion.current++;
    detailController.current?.abort();
    detailRef.current = null;
    setDetail(null);
    setLoadingDetail(true);
    setSelectedProjectId(id);
  }, []);

  // Modals: Handoff Pack, Provenance Inspector, Attach Asset to Shot
  const [handoffPack, setHandoffPack] = useState<HandoffPack | null>(null);
  const [inspectTake, setInspectTake] = useState<ShotTake | null>(null);
  const [attachTargetShot, setAttachTargetShot] = useState<ProjectShot | null>(null);
  const [attachAssetId, setAttachAssetId] = useState('');
  const [attachProvider, setAttachProvider] = useState('jimeng_pack');
  const [attachNote, setAttachNote] = useState('');
  const attaching = operations.isLocked(`shot:${selectedProjectId}:${attachTargetShot?.id}`);

  const loadBootstrap = useCallback(
    async (signal?: AbortSignal) => {
      setLoadingList(true);
      try {
        const [packList, projList, assetList] = await Promise.all([
          api.listPacks(undefined, signal),
          api.listProjects(30, signal),
          api.listAssets(undefined, signal),
        ]);
        if (signal?.aborted || !mounted.current) return;
        setPacks(packList);
        setProjects(projList);
        setReadyAssets(assetList.filter((a) => a.status === 'READY'));
        if (packList.length > 0 && !packList.some((p) => p.slug === newPackSlug)) {
          setNewPackSlug(packList[0].slug);
          setNewAspect(packList[0].default_aspect);
        }
        if (projList.length > 0) {
          if (!selectedProjectRef.current) chooseProject(projList[0].id);
        }
      } catch (err) {
        if ((err as Error).name !== 'AbortError') {
          onToast({ kind: 'error', title: '載入專案列表失敗', detail: formatApiError(err) });
        }
      } finally {
        if (!signal?.aborted && mounted.current) setLoadingList(false);
      }
    },
    [newPackSlug, onToast, chooseProject],
  );

  const loadProjectDetail = useCallback(
    async (projectId: string, signal?: AbortSignal) => {
      if (!currentProject(projectId)) return;
      const version = ++requestVersion.current;
      detailController.current?.abort();
      const controller = new AbortController();
      detailController.current = controller;
      const abort = () => controller.abort();
      signal?.addEventListener('abort', abort, { once: true });
      if (signal?.aborted) controller.abort();
      if (detailRef.current?.project.id !== projectId) setLoadingDetail(true);
      try {
        const d = await api.getProject(projectId, controller.signal);
        if (controller.signal.aborted || version !== requestVersion.current || !currentProject(projectId)) return;
        detailRef.current = d;
        mergeServer(projectId, d);
        setDetail(d);
      } catch (err) {
        if (!controller.signal.aborted && currentProject(projectId) && version === requestVersion.current && (err as Error).name !== 'AbortError') {
          onToast({ kind: 'error', title: '載入專案詳情失敗', detail: formatApiError(err) });
        }
      } finally {
        signal?.removeEventListener('abort', abort);
        if (currentProject(projectId) && version === requestVersion.current) setLoadingDetail(false);
      }
    },
    [onToast, mergeServer, currentProject],
  );

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      requestVersion.current++;
      detailController.current?.abort();
    };
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadBootstrap(controller.signal);
    return () => controller.abort();
  }, [loadBootstrap]);

  useEffect(() => {
    if (!selectedProjectId) {
      setDetail(null);
      return;
    }
    const controller = new AbortController();
    void loadProjectDetail(selectedProjectId, controller.signal);
    return () => controller.abort();
  }, [selectedProjectId, loadProjectDetail]);

  // Auto-refresh active project when matching SSE project event arrives
  const latestProjectEvent = useMemo(
    () =>
      sseEvents.find(
        (ev) =>
          ['project.take_ready', 'project.compose_ready', 'project.job_failed'].includes(ev.type) &&
          (!selectedProjectId || !ev.project_id || ev.project_id === selectedProjectId),
      ),
    [sseEvents, selectedProjectId],
  );

  const reloadState = useRef<{ project: string | null; timer: ReturnType<typeof setTimeout> | null; running: boolean; pending: boolean; cancelled: boolean }>({ project: null, timer: null, running: false, pending: false, cancelled: false });
  useEffect(() => {
    const state = { project: selectedProjectId, timer: null as ReturnType<typeof setTimeout> | null, running: false, pending: false, cancelled: false };
    reloadState.current = state;
    return () => { state.cancelled = true; if (state.timer) clearTimeout(state.timer); };
  }, [selectedProjectId]);
  useEffect(() => {
    if (!latestProjectEvent || !selectedProjectId) return;
    const state = reloadState.current;
    const schedule = () => {
      state.pending = true;
      if (state.cancelled || state.timer || state.running) return;
      state.timer = setTimeout(async () => {
        state.timer = null;
        if (state.cancelled || !state.project || !currentProject(state.project)) return;
        state.running = true;
        state.pending = false;
        await Promise.all([
          loadProjectDetail(state.project),
          api.listProjects(30).then((list) => { if (!state.cancelled && currentProject(state.project!)) setProjects(list); }).catch(() => undefined),
        ]);
        state.running = false;
        if (state.pending) schedule();
      }, 250);
    };
    schedule();
  }, [latestProjectEvent, selectedProjectId, loadProjectDetail, currentProject]);

  const selectedPackSpec = useMemo(
    () => packs.find((p) => p.slug === newPackSlug) ?? null,
    [packs, newPackSlug],
  );

  const stageTabs = useMemo(() => {
    const docTabs = (detail?.pack?.doc_tabs ?? [])
      .filter((t) => t.kind !== 'storyboard' && t.kind !== 'timeline')
      .map((t) => ({ id: t.kind, label: t.label, isDoc: true }));
    return [
      ...docTabs,
      { id: 'storyboard', label: '分鏡與來源調度', isDoc: false },
      { id: 'timeline', label: '剪輯台與 0 點合片', isDoc: false },
    ];
  }, [detail]);

  const characters = useMemo(
    () => (detail?.library_items ?? []).filter((i) => i.kind === 'character'),
    [detail],
  );
  const voices = useMemo(
    () => (detail?.library_items ?? []).filter((i) => i.kind === 'voice'),
    [detail],
  );

  const handleCreateProject = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!operations.acquire('create')) return;
    try {
      const created = await api.createProject({
        pack_slug: newPackSlug,
        title: newTitle.trim() || undefined,
        aspect: newAspect,
      });
      setCreateModalOpen(false);
      setNewTitle('');
      if (!mounted.current) return;
      chooseProject(created.project.id);
      detailRef.current = created;
      mergeServer(created.project.id, created);
      setDetail(created);
      setStageTab('storyboard');
      const list = await api.listProjects(30);
      setProjects(list);
      onToast({
        kind: 'success',
        title: `已建立獨立專案「${created.project.title}」`,
        detail: `已套用 ${created.project.pack_slug}（${created.shots.length} 鏡），可立即編輯文件或 0 點合片。`,
      });
    } catch (err) {
      const msg = formatApiError(err);
      if (msg.includes('CSRF')) onRequireReauth();
      onToast({ kind: 'error', title: '建立專案失敗', detail: msg });
    } finally {
      operations.release('create');
    }
  };

  const handleSaveDoc = async (docKind: string, label: string) => {
    if (!detail) return;
    const projectId = detail.project.id;
    const lockKey = `doc:${projectId}:${docKind}`;
    if (!operations.acquire(lockKey)) return;
    const submitted = drafts.getDoc(projectId, docKind);
    try {
      const res = await api.putProjectDoc(detail.project.id, docKind, {
        title: label,
        content_md: submitted,
      });
      drafts.savedDoc(projectId, docKind, submitted, res.doc);
      onToast({
        kind: 'success',
        title: `${label} 已儲存為 v${res.doc.rev_no}`,
        detail:
          res.marked_shots_stale > 0
            ? `已標記 ${res.marked_shots_stale} 個下游分鏡為「上游已改」（保留舊片不扣點）。`
            : '版本已保存並同步給本機 Codex。',
      });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '儲存文件失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleSaveShot = async (shot: ProjectShot) => {
    if (!detail) return;
    const draft = drafts.getShot(detail.project.id, shot.id);
    if (!draft) return;
    const projectId = detail.project.id;
    const lockKey = `shot:${projectId}:${shot.id}`;
    if (!operations.acquire(lockKey)) return;
    const submitted = { ...draft };
    try {
      const saved = await api.updateProjectShot(detail.project.id, shot.id, {
        title: draft.title,
        prompt: draft.prompt,
        narration: draft.narration,
        duration_ms: draft.duration_ms,
        provider: draft.provider,
        character_item_id: draft.character_item_id || undefined,
        clear_character: !draft.character_item_id && Boolean(shot.character_item_id),
        voice_item_id: draft.voice_item_id || undefined,
        clear_voice: !draft.voice_item_id && Boolean(shot.voice_item_id),
      });
      drafts.savedShot(projectId, shot.id, submitted, saved);
      onToast({ kind: 'success', title: `已更新分鏡 ${shot.shot_key}` });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '更新分鏡失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleDispatchTake = async (shot: ProjectShot) => {
    if (!detail) return;
    const draft = drafts.getShot(detail.project.id, shot.id);
    const lockKey = `shot:${detail.project.id}:${shot.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      const res = await api.dispatchShotTake(detail.project.id, shot.id, {
        provider: draft?.provider || shot.provider,
        prompt: draft?.prompt || shot.prompt,
        narration: draft?.narration || shot.narration,
      });
      onToast({
        kind: 'info',
        title: `${shot.shot_key} 已派工生成 Take v${res.take.take_no}`,
        detail: `來源：${providerLabel(res.take.provider)}，完成後將透過 SSE 即時更新。`,
      });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '派工生成失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleExportHandoff = async (shot: ProjectShot) => {
    if (!detail) return;
    const projectId = detail.project.id;
    const draft = drafts.getShot(projectId, shot.id);
    const lockKey = `shot:${projectId}:${shot.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      const hp = await api.exportHandoffPack(
        detail.project.id,
        shot.id,
        draft?.provider || 'jimeng_pack',
      );
      if (currentProject(projectId)) setHandoffPack(hp);
    } catch (err) {
      onToast({ kind: 'error', title: '匯出工作包失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleAttachTake = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!detail || !attachTargetShot || !attachAssetId) return;
    const projectId = detail.project.id;
    const lockKey = `shot:${projectId}:${attachTargetShot.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      const tk = await api.attachShotTake(detail.project.id, attachTargetShot.id, {
        asset_id: attachAssetId,
        intake_mode: attachProvider === 'jimeng_pack' ? 'pack_import' : 'local_upload',
        provider: attachProvider,
        note: attachNote.trim(),
        select_active: true,
      });
      if (currentProject(projectId)) {
        setAttachTargetShot(null);
        setAttachAssetId('');
        setAttachNote('');
      }
      onToast({
        kind: 'success',
        title: `已掛載為 ${attachTargetShot.shot_key} Take v${tk.take_no}`,
        detail: '已自動切換為剪輯台採用版本，現在可 0 點重新合片。',
      });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '掛載素材失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleSelectTake = async (shot: ProjectShot, take: ShotTake) => {
    if (!detail) return;
    const lockKey = `shot:${detail.project.id}:${shot.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      await api.selectActiveTake(detail.project.id, shot.id, take.id);
      onToast({
        kind: 'success',
        title: `${shot.shot_key} 已切換至 Take v${take.take_no}（0 點）`,
        detail: '可前往「剪輯台」一鍵 0 點重新合片。',
      });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '切換版本失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleAddShot = async () => {
    if (!detail) return;
    const lockKey = `add:${detail.project.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      const idx = detail.shots.length + 1;
      await api.createProjectShot(detail.project.id, {
        title: `0${idx} 新增分鏡`,
        duration_ms: 3000,
        provider: 'builtin_studio',
        prompt: '請輸入這一鏡的畫面重點或反轉文案',
        narration: '這是新加入的旁白字幕。',
      });
      onToast({ kind: 'success', title: `已新增第 ${idx} 鏡` });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '新增分鏡失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleDeleteShot = async (shot: ProjectShot) => {
    if (!detail) return;
    const lockKey = `shot:${detail.project.id}:${shot.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      await api.deleteProjectShot(detail.project.id, shot.id);
      onToast({ kind: 'info', title: `已移除分鏡 ${shot.shot_key}` });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '刪除分鏡失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const handleCompose = async () => {
    if (!detail) return;
    const lockKey = `compose:${detail.project.id}`;
    if (!operations.acquire(lockKey)) return;
    try {
      await api.composeProject(detail.project.id);
      onToast({
        kind: 'info',
        title: '0 點剪輯台合片已排隊',
        detail: '獨立內建 studio_renderer 正在將各鏡選定 Take 組合為成片 MP4...',
      });
      await loadProjectDetail(detail.project.id);
    } catch (err) {
      onToast({ kind: 'error', title: '合片派工失敗', detail: formatApiError(err) });
    } finally {
      operations.release(lockKey);
    }
  };

  const totalDurationSec = useMemo(() => {
    if (!detail) return 0;
    return projectTimelineDurationMs(detail.shots) / 1000;
  }, [detail]);

  return (
    <div className="space-y-6">
      {drafts.conflicts.length > 0 && selectedProjectId ? (
        <div role="status" className="rounded-xl border border-amber-500/30 bg-amber-500/10 p-3 text-sm text-amber-100">
          伺服器已更新 {drafts.conflicts.length} 項內容，已保留你的未儲存草稿。
          <button type="button" onClick={() => drafts.reloadConflicts(selectedProjectId)} className="ml-3 underline">
            載入伺服器版本
          </button>
        </div>
      ) : null}
      {/* Header */}
      <header className="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between">
        <div>
          <span className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2.5 py-0.5 text-xs font-medium text-emerald-300">
            <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
            獨立可部署 Studio OS v2
          </span>
          <h1 className="mt-2 text-2xl font-bold tracking-tight text-white">專案工作室與來源調度剪輯台</h1>
          <p className="mt-1 text-sm text-zinc-400">
            以專案為核心管理研究、企劃文案、大綱與劇本；逐鏡自由混用內建字卡、本機聲音、RunningHub 與即夢工作包，隨時 0 點換條重剪。
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => void loadBootstrap()}
            className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-2 text-xs font-medium text-zinc-200 transition hover:bg-white/[0.08]"
          >
            <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
            重新整理
          </button>
          <button
            type="button"
            onClick={() => setCreateModalOpen(true)}
            className="inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400"
          >
            <Plus className="h-4 w-4" aria-hidden="true" />
            新增獨立專案
          </button>
        </div>
      </header>

      {/* Project Selector Strip */}
      <section aria-label="專案切換列表" className="flex flex-wrap items-center gap-2">
        {loadingList ? (
          <span className="text-xs text-zinc-400">載入專案中...</span>
        ) : projects.length === 0 ? (
          <div className="w-full rounded-2xl border border-dashed border-white/15 bg-[#121620]/70 p-8 text-center">
            <Clapperboard className="mx-auto h-8 w-8 text-emerald-400/80" aria-hidden="true" />
            <h2 className="mt-3 text-base font-semibold text-white">建立你的第一個獨立短片專案</h2>
            <p className="mt-1 text-xs text-zinc-400">
              內建 4 種鬆耦合短片包（迷因 9s / 研究講解 14s / 四格廣告 12s / 短劇挑條 12s），零外部路徑依賴、開箱即可出真片。
            </p>
            <button
              type="button"
              onClick={() => setCreateModalOpen(true)}
              className="mt-4 inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 hover:bg-emerald-400"
            >
              <Plus className="h-4 w-4" aria-hidden="true" />
              選擇短片包開新專案
            </button>
          </div>
        ) : (
          projects.map((p) => {
            const active = p.id === selectedProjectId;
            return (
              <button
                key={p.id}
                type="button"
                onClick={() => chooseProject(p.id)}
                className={`flex items-center gap-2.5 rounded-xl border px-3.5 py-2 text-left transition ${
                  active
                    ? 'border-emerald-400/40 bg-emerald-500/15 text-white'
                    : 'border-white/[0.08] bg-[#121620] text-zinc-300 hover:border-white/15 hover:bg-[#171c29]'
                }`}
              >
                <span className="text-xs font-semibold">{p.title}</span>
                <span className="rounded-md bg-white/[0.06] px-1.5 py-0.5 font-mono text-[10px] text-zinc-400">
                  {p.pack_slug}
                </span>
                <span className="font-mono text-[10px] text-emerald-300">
                  {p.ready_shots}/{p.shot_count}鏡
                </span>
                {p.stale_shots > 0 ? (
                  <span className="rounded-md bg-amber-500/20 px-1.5 py-0.5 text-[10px] text-amber-300">
                    {p.stale_shots} 待檢查
                  </span>
                ) : null}
              </button>
            );
          })
        )}
      </section>

      {/* Active Project Workspace */}
      {detail ? (
        <div className="space-y-5">
          {/* Project Meta Bar + Non-linear Accessible Tablist */}
          <div className="rounded-2xl border border-white/[0.08] bg-[#121620] p-4">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <div className="flex flex-wrap items-center gap-2">
                  <h2 className="text-lg font-bold text-white">{detail.project.title}</h2>
                  <span className="rounded-full border border-sky-500/30 bg-sky-500/10 px-2 py-0.5 font-mono text-[11px] text-sky-300">
                    {detail.project.pack_slug}
                  </span>
                  <span className="rounded-full border border-white/10 bg-white/[0.04] px-2 py-0.5 font-mono text-[11px] text-zinc-300">
                    {detail.project.aspect}
                  </span>
                  <span className="font-mono text-xs text-zinc-400">總長約 {totalDurationSec.toFixed(1)}s</span>
                </div>
                {detail.pack?.tagline ? (
                  <p className="mt-1 text-xs text-zinc-400">{detail.pack.tagline}</p>
                ) : null}
              </div>

              <div className="flex items-center gap-2">
                <button
                  type="button"
                  disabled={composing}
                  onClick={() => {
                    setStageTab('timeline');
                    void handleCompose();
                  }}
                  className="inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                >
                  <Film className="h-4 w-4" aria-hidden="true" />
                  {composing ? '排隊合片中...' : '0 點合片預覽'}
                </button>
              </div>
            </div>

            {/* Single-row scrollable accessible tablist (Modern Web Guidance: non-color border-b-2 underline) */}
            <div
              role="tablist"
              aria-label="專案工作階段"
              className="mt-4 flex flex-nowrap gap-1 overflow-x-auto border-b border-white/[0.08]"
            >
              {stageTabs.map((tab) => {
                const selected = stageTab === tab.id;
                const doc = detail.docs.find((d) => d.doc_kind === tab.id);
                return (
                  <button
                    key={tab.id}
                    id={`proj-tab-${tab.id}`}
                    type="button"
                    role="tab"
                    aria-selected={selected}
                    onClick={() => setStageTab(tab.id)}
                    className={`relative shrink-0 whitespace-nowrap border-b-2 px-4 py-2.5 text-xs font-semibold transition focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400 ${
                      selected
                        ? 'border-emerald-400 text-emerald-300'
                        : 'border-transparent text-zinc-400 hover:text-zinc-100'
                    }`}
                  >
                    <span className="inline-flex items-center gap-1.5">
                      {tab.isDoc ? (
                        <FileText className="h-3.5 w-3.5" aria-hidden="true" />
                      ) : tab.id === 'storyboard' ? (
                        <Layers className="h-3.5 w-3.5" aria-hidden="true" />
                      ) : (
                        <Clapperboard className="h-3.5 w-3.5" aria-hidden="true" />
                      )}
                      {tab.label}
                      {doc ? (
                        <span className="rounded bg-white/[0.06] px-1 font-mono text-[10px] text-zinc-400">
                          v{doc.rev_no}
                        </span>
                      ) : null}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>

          {loadingDetail ? (
            <div className="rounded-2xl border border-white/[0.08] bg-[#121620] p-8 text-center text-sm text-zinc-400">
              正在同步專案狀態...
            </div>
          ) : null}

          {/* Tab Panel: Creative Document Editor */}
          {stageTabs
            .filter((t) => t.isDoc && t.id === stageTab)
            .map((tab) => {
              const doc = detail.docs.find((d) => d.doc_kind === tab.id);
              return (
                <div
                  key={tab.id}
                  role="tabpanel"
                  aria-labelledby={`proj-tab-${tab.id}`}
                >
                  <div className="rounded-2xl border border-white/[0.08] bg-[#121620] p-5">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div>
                        <h3 className="text-base font-semibold text-white">{tab.label}</h3>
                        <p className="mt-0.5 text-xs text-zinc-400">
                          版本：{doc ? `v${doc.rev_no}` : '尚未存檔'} · 來源：
                          <span className="font-mono text-emerald-300">
                            {doc?.updated_by_source === 'bridge_mcp' ? '本機 Codex (MCP)' : doc?.updated_by_source || 'web'}
                          </span>
                          {doc ? ` · ${formatDateTime(doc.created_at)}` : ''}
                        </p>
                      </div>
                      <button
                        type="button"
                        disabled={operations.isLocked(`doc:${selectedProjectId}:${tab.id}`)}
                        onClick={() => void handleSaveDoc(tab.id, tab.label)}
                        className="inline-flex items-center gap-1.5 rounded-xl bg-emerald-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
                      >
                        <Save className="h-3.5 w-3.5" aria-hidden="true" />
                        {operations.isLocked(`doc:${selectedProjectId}:${tab.id}`) ? '儲存中...' : '儲存新版本'}
                      </button>
                    </div>

                    <label htmlFor={`doc-editor-${tab.id}`} className="sr-only">
                      {tab.label} 內容
                    </label>
                    <textarea
                      id={`doc-editor-${tab.id}`}
                      name={`doc_${tab.id}`}
                      rows={12}
                      value={docDrafts[tab.id] ?? ''}
                      onChange={(e) => setDocDrafts((prev) => ({ ...prev, [tab.id]: e.target.value }))}
                      placeholder={`在此撰寫 ${tab.label}（或直接在本機 Codex 透過 studio_project_write_doc 寫入）...`}
                      className="mt-4 w-full rounded-xl border border-white/10 bg-[#0b0e16] p-4 font-mono text-sm leading-relaxed text-zinc-100 placeholder:text-zinc-500 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
                    />
                  </div>
                </div>
              );
            })}

          {/* Tab Panel: Storyboard & Multi-Provider Source Dispatch */}
          {stageTab === 'storyboard' ? (
            <div role="tabpanel" aria-labelledby="proj-tab-storyboard">
              <div className="space-y-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <p className="text-xs text-zinc-400">
                    每一鏡都可獨立指定角色、聲音與生成供應商；支援「自動派工」、「匯出即夢/外部工作包」與「掛載本機素材成新 Take」，完整保留來源配方。
                  </p>
                  <button
                    type="button"
                    disabled={operations.isLocked(`add:${selectedProjectId}`)}
                    onClick={() => void handleAddShot()}
                    className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-white/[0.08]"
                  >
                    <Plus className="h-3.5 w-3.5" aria-hidden="true" />
                    新增一鏡
                  </button>
                </div>

                {detail.shots.map((shot) => {
                  const draft = shotDrafts[shot.id] ?? {
                    title: shot.title,
                    prompt: shot.prompt,
                    narration: shot.narration,
                    duration_ms: shot.duration_ms,
                    provider: shot.provider,
                    character_item_id: shot.character_item_id ?? '',
                    voice_item_id: shot.voice_item_id ?? '',
                  };
                  const busy = operations.isLocked(`shot:${selectedProjectId}:${shot.id}`);

                  return (
                    <article
                      key={shot.id}
                      className="rounded-2xl border border-white/[0.08] bg-[#121620] p-5"
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="rounded-lg bg-white/[0.06] px-2 py-0.5 font-mono text-xs font-semibold text-emerald-300">
                            {shot.shot_key}
                          </span>
                          <input
                            aria-label={`${shot.shot_key} 標題`}
                            type="text"
                            value={draft.title}
                            onChange={(e) =>
                              setShotDrafts((prev) => ({
                                ...prev,
                                [shot.id]: { ...prev[shot.id], title: e.target.value },
                              }))
                            }
                            className="rounded-lg border border-transparent bg-transparent px-2 py-0.5 text-sm font-semibold text-white hover:border-white/10 focus:border-emerald-400/50 focus:bg-[#0b0e16] focus:outline-none"
                          />
                          {shot.stale ? (
                            <span className="inline-flex items-center gap-1 rounded-full border border-amber-500/35 bg-amber-500/15 px-2 py-0.5 text-[11px] font-medium text-amber-300">
                              <AlertTriangle className="h-3 w-3" aria-hidden="true" />
                              上游文件或設定已改
                            </span>
                          ) : null}
                        </div>

                        <div className="flex items-center gap-2">
                          <span className="font-mono text-xs text-zinc-400">
                            {(draft.duration_ms / 1000).toFixed(1)}s
                          </span>
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => void handleDeleteShot(shot)}
                            aria-label={`刪除 ${shot.shot_key}`}
                            className="rounded-lg p-1.5 text-zinc-500 hover:bg-rose-500/15 hover:text-rose-300"
                          >
                            <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                          </button>
                        </div>
                      </div>

                      {/* Shot Controls Grid */}
                      <div className="mt-4 grid gap-3 lg:grid-cols-12">
                        <div className="lg:col-span-4">
                          <label htmlFor={`prov-${shot.id}`} className="block text-[11px] font-medium text-zinc-400">
                            生成供應商（可隨時切換重拍）
                          </label>
                          <select
                            id={`prov-${shot.id}`}
                            value={draft.provider}
                            onChange={(e) =>
                              setShotDrafts((prev) => ({
                                ...prev,
                                [shot.id]: { ...prev[shot.id], provider: e.target.value },
                              }))
                            }
                            className="mt-1 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-2.5 py-2 text-xs text-white"
                          >
                            {PROVIDER_OPTIONS.map((opt) => (
                              <option key={opt.value} value={opt.value}>
                                {opt.label}
                              </option>
                            ))}
                          </select>
                        </div>

                        <div className="lg:col-span-4">
                          <label htmlFor={`char-${shot.id}`} className="block text-[11px] font-medium text-zinc-400">
                            綁定角色（來自角色庫）
                          </label>
                          <select
                            id={`char-${shot.id}`}
                            value={draft.character_item_id}
                            onChange={(e) =>
                              setShotDrafts((prev) => ({
                                ...prev,
                                [shot.id]: { ...prev[shot.id], character_item_id: e.target.value },
                              }))
                            }
                            className="mt-1 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-2.5 py-2 text-xs text-white"
                          >
                            <option value="">未綁定角色</option>
                            {characters.map((c) => (
                              <option key={c.id} value={c.id}>
                                {c.name}
                              </option>
                            ))}
                          </select>
                        </div>

                        <div className="lg:col-span-4">
                          <label htmlFor={`voice-${shot.id}`} className="block text-[11px] font-medium text-zinc-400">
                            綁定聲音（來自聲音庫）
                          </label>
                          <select
                            id={`voice-${shot.id}`}
                            value={draft.voice_item_id}
                            onChange={(e) =>
                              setShotDrafts((prev) => ({
                                ...prev,
                                [shot.id]: { ...prev[shot.id], voice_item_id: e.target.value },
                              }))
                            }
                            className="mt-1 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-2.5 py-2 text-xs text-white"
                          >
                            <option value="">未綁定聲音</option>
                            {voices.map((v) => (
                              <option key={v.id} value={v.id}>
                                {v.name}
                              </option>
                            ))}
                          </select>
                        </div>

                        <div className="lg:col-span-6">
                          <label htmlFor={`prompt-${shot.id}`} className="block text-[11px] font-medium text-zinc-400">
                            畫面提示詞 / 視覺焦點
                          </label>
                          <textarea
                            id={`prompt-${shot.id}`}
                            rows={2}
                            value={draft.prompt}
                            onChange={(e) =>
                              setShotDrafts((prev) => ({
                                ...prev,
                                [shot.id]: { ...prev[shot.id], prompt: e.target.value },
                              }))
                            }
                            className="mt-1 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-xs text-zinc-100"
                          />
                        </div>

                        <div className="lg:col-span-6">
                          <label htmlFor={`narr-${shot.id}`} className="block text-[11px] font-medium text-zinc-400">
                            旁白台詞 / 字幕
                          </label>
                          <textarea
                            id={`narr-${shot.id}`}
                            rows={2}
                            value={draft.narration}
                            onChange={(e) =>
                              setShotDrafts((prev) => ({
                                ...prev,
                                [shot.id]: { ...prev[shot.id], narration: e.target.value },
                              }))
                            }
                            className="mt-1 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-xs text-zinc-100"
                          />
                        </div>
                      </div>

                      {/* 3 Supply Modes Action Bar */}
                      <div className="mt-3.5 flex flex-wrap items-center gap-2 border-t border-white/[0.06] pt-3.5">
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void handleSaveShot(shot)}
                          className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-200 hover:bg-white/[0.08] disabled:opacity-50"
                        >
                          <Save className="h-3.5 w-3.5" aria-hidden="true" />
                          儲存設定
                        </button>
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void handleDispatchTake(shot)}
                          className="inline-flex items-center gap-1.5 rounded-xl bg-emerald-500/90 px-3 py-1.5 text-xs font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
                        >
                          <Wand2 className="h-3.5 w-3.5" aria-hidden="true" />
                          生成新條 Take
                        </button>
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => void handleExportHandoff(shot)}
                          className="inline-flex items-center gap-1.5 rounded-xl border border-sky-500/30 bg-sky-500/10 px-3 py-1.5 text-xs font-medium text-sky-300 hover:bg-sky-500/20 disabled:opacity-50"
                        >
                          <Package className="h-3.5 w-3.5" aria-hidden="true" />
                          匯出平台工作包（即夢/外部）
                        </button>
                        <button
                          type="button"
                          disabled={busy}
                          onClick={() => {
                            setAttachTargetShot(shot);
                            setAttachProvider('jimeng_pack');
                            setAttachAssetId(readyAssets[0]?.id ?? '');
                          }}
                          className="inline-flex items-center gap-1.5 rounded-xl border border-violet-500/30 bg-violet-500/10 px-3 py-1.5 text-xs font-medium text-violet-300 hover:bg-violet-500/20 disabled:opacity-50"
                        >
                          <Paperclip className="h-3.5 w-3.5" aria-hidden="true" />
                          掛載素材成 Take
                        </button>
                      </div>

                      {/* Multi-Version Takes Strip */}
                      <div className="mt-4">
                        <div className="text-[11px] font-medium text-zinc-400">
                          版本候選條（Takes：{shot.takes.length} 條）
                        </div>
                        {shot.takes.length === 0 ? (
                          <p className="mt-1.5 text-xs text-zinc-500">
                            尚未生成單鏡 Take（直接按「0 點合片預覽」時系統也會自動補出字卡預演）。
                          </p>
                        ) : (
                          <div className="mt-2 grid gap-2.5 sm:grid-cols-2 xl:grid-cols-3">
                            {shot.takes.map((tk) => {
                              const isActive = shot.active_take_id === tk.id;
                              return (
                                <div
                                  key={tk.id}
                                  className={`rounded-xl border p-3 ${
                                    isActive
                                      ? 'border-emerald-400/50 bg-emerald-500/[0.08]'
                                      : 'border-white/[0.08] bg-[#0b0e16]'
                                  }`}
                                >
                                  <div className="flex items-center justify-between gap-2">
                                    <span className="font-mono text-xs font-semibold text-white">
                                      Take v{tk.take_no}
                                    </span>
                                    <span className="rounded bg-white/[0.06] px-1.5 py-0.5 font-mono text-[10px] text-zinc-300">
                                      {tk.provider}
                                    </span>
                                  </div>
                                  <div className="mt-1 flex items-center justify-between text-[11px] text-zinc-400">
                                    <span>狀態：{tk.status}</span>
                                    <span>{(tk.duration_ms / 1000).toFixed(1)}s</span>
                                  </div>

                                  {tk.status === 'READY' && tk.media_url ? (
                                    <video
                                      src={tk.media_url}
                                      controls
                                      preload="metadata"
                                      className="mt-2 aspect-video w-full rounded-lg bg-black object-contain"
                                    />
                                  ) : null}

                                  <div className="mt-2.5 flex flex-wrap items-center gap-1.5">
                                    {isActive ? (
                                      <span className="inline-flex items-center gap-1 rounded-lg bg-emerald-500/20 px-2 py-1 text-[11px] font-semibold text-emerald-300">
                                        <CheckCircle2 className="h-3 w-3" aria-hidden="true" />
                                        剪輯台採用中
                                      </span>
                                    ) : tk.status === 'READY' ? (
                                      <button
                                        type="button"
                                        disabled={busy}
                                        onClick={() => void handleSelectTake(shot, tk)}
                                        className="rounded-lg bg-white/10 px-2 py-1 text-[11px] font-medium text-white hover:bg-emerald-500 hover:text-zinc-950"
                                      >
                                        套用此條（0 點）
                                      </button>
                                    ) : null}
                                    <button
                                      type="button"
                                      onClick={() => setInspectTake(tk)}
                                      className="rounded-lg border border-white/10 px-2 py-1 text-[11px] text-zinc-300 hover:bg-white/[0.06]"
                                    >
                                      來源配方
                                    </button>
                                  </div>
                                </div>
                              );
                            })}
                          </div>
                        )}
                      </div>
                    </article>
                  );
                })}
              </div>
            </div>
          ) : null}

          {/* Tab Panel: Editing Desk & 0-Credit Master Compose */}
          {stageTab === 'timeline' ? (
            <div role="tabpanel" aria-labelledby="proj-tab-timeline">
              <div className="grid gap-6 lg:grid-cols-12">
                {/* Timeline Track Strip */}
                <div className="space-y-4 rounded-2xl border border-white/[0.08] bg-[#121620] p-5 lg:col-span-7">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div>
                      <h3 className="text-base font-semibold text-white">時間軸軌道（Editing Desk）</h3>
                      <p className="mt-0.5 text-xs text-zinc-400">
                        共 {detail.shots.length} 鏡 · 預計總長 {totalDurationSec.toFixed(1)} 秒 · 合片狀態：
                        <span className="font-mono text-emerald-300">{detail.project.last_compose_status}</span>
                      </p>
                    </div>
                    <button
                      type="button"
                      disabled={composing}
                      onClick={() => void handleCompose()}
                      className="inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
                    >
                      <Play className="h-3.5 w-3.5" aria-hidden="true" />
                      {composing ? '正在排隊合片...' : '0 點重新組合全片'}
                    </button>
                  </div>

                  {detail.project.last_compose_error ? (
                    <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-xs text-rose-200">
                      上次合片失敗：{detail.project.last_compose_error}
                    </div>
                  ) : null}

                  <div className="space-y-2.5">
                    {detail.shots.map((sh, idx) => (
                      <div
                        key={sh.id}
                        className="flex items-center justify-between gap-3 rounded-xl border border-white/[0.08] bg-[#0b0e16] px-3.5 py-3"
                      >
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="font-mono text-[11px] text-zinc-500">#{idx + 1}</span>
                            <span className="font-mono text-xs font-semibold text-emerald-300">{sh.shot_key}</span>
                            <span className="truncate text-xs font-medium text-white">{sh.title}</span>
                          </div>
                          <p className="mt-1 truncate text-[11px] text-zinc-400">
                            {sh.narration || sh.prompt}
                          </p>
                        </div>

                        <div className="flex shrink-0 items-center gap-2">
                          <span className="rounded-md border border-white/10 bg-white/[0.04] px-2 py-0.5 font-mono text-[10px] text-zinc-300">
                            {sh.active_take
                              ? `Take v${sh.active_take.take_no} · ${sh.active_take.provider}`
                              : '自動補字卡預演'}
                          </span>
                          <span className="font-mono text-xs text-zinc-400">
                            目標 {(sh.duration_ms / 1000).toFixed(1)}s
                            {sh.active_take ? ` · 來源 ${(sh.active_take.duration_ms / 1000).toFixed(1)}s` : ''}
                          </span>
                        </div>
                      </div>
                    ))}
                  </div>
                </div>

                {/* Master Preview Player */}
                <div className="rounded-2xl border border-white/[0.08] bg-[#121620] p-5 lg:col-span-5">
                  <div className="flex items-center justify-between">
                    <h3 className="text-base font-semibold text-white">成片預覽（Master）</h3>
                    {detail.project.active_master_rev > 0 ? (
                      <span className="rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 font-mono text-[11px] text-emerald-300">
                        Master v{detail.project.active_master_rev}
                      </span>
                    ) : null}
                  </div>

                  {detail.master_url ? (
                    <div className="mt-4 space-y-3">
                      <video
                        key={detail.master_url}
                        src={detail.master_url}
                        controls
                        className="max-h-[420px] w-full rounded-xl border border-white/10 bg-black object-contain"
                      />
                      <div className="flex flex-wrap gap-2">
                        <a
                          href={detail.master_url}
                          download={`${detail.project.pack_slug}_master_v${detail.project.active_master_rev}.mp4`}
                          className="inline-flex items-center gap-1.5 rounded-xl bg-white/10 px-3 py-2 text-xs font-medium text-white hover:bg-white/15"
                        >
                          <Download className="h-3.5 w-3.5" aria-hidden="true" />
                          下載成片 MP4
                        </a>
                        {detail.manifest_url ? (
                          <a
                            href={detail.manifest_url}
                            target="_blank"
                            rel="noreferrer"
                            className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 px-3 py-2 text-xs font-medium text-zinc-300 hover:bg-white/[0.06]"
                          >
                            <ExternalLink className="h-3.5 w-3.5" aria-hidden="true" />
                            檢視來源清單與剪映骨架 JSON
                          </a>
                        ) : null}
                      </div>
                    </div>
                  ) : (
                    <div className="mt-4 flex flex-col items-center justify-center rounded-xl border border-dashed border-white/10 bg-[#0b0e16] px-6 py-12 text-center">
                      <Film className="h-8 w-8 text-zinc-600" aria-hidden="true" />
                      <p className="mt-3 text-xs font-medium text-zinc-300">尚未產出成片 Master</p>
                      <p className="mt-1 text-[11px] text-zinc-500">
                        點擊「0 點重新組合全片」，內建 studio_renderer 會在 2 秒內輸出可播成片。
                      </p>
                    </div>
                  )}
                </div>
              </div>
            </div>
          ) : null}
        </div>
      ) : null}

      {/* Modal 1: Create Project from Pluggable Pack */}
      <NativeModal
        open={createModalOpen}
        onClose={() => setCreateModalOpen(false)}
        title="新增獨立短片專案（選擇鬆耦合片型包）"
      >
        <form onSubmit={handleCreateProject} className="space-y-4">
          <div className="grid gap-2.5 sm:grid-cols-2">
            {packs.map((pk) => {
              const chosen = newPackSlug === pk.slug;
              return (
                <button
                  key={pk.slug}
                  type="button"
                  onClick={() => {
                    setNewPackSlug(pk.slug);
                    setNewAspect(pk.default_aspect);
                  }}
                  className={`rounded-xl border p-3 text-left transition ${
                    chosen
                      ? 'border-emerald-400/60 bg-emerald-500/15 text-white'
                      : 'border-white/10 bg-[#0b0e16] text-zinc-300 hover:border-white/20'
                  }`}
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-xs font-semibold">{pk.name}</span>
                    <span className="rounded bg-white/[0.06] px-1.5 py-0.5 font-mono text-[10px] text-emerald-300">
                      {pk.default_aspect}
                    </span>
                  </div>
                  <p className="mt-1.5 line-clamp-2 text-[11px] text-zinc-400">{pk.tagline}</p>
                </button>
              );
            })}
          </div>

          <div>
            <label htmlFor={newProjTitleId} className="block text-xs font-medium text-zinc-300">
              專案名稱
            </label>
            <input
              id={newProjTitleId}
              name="title"
              type="text"
              value={newTitle}
              onChange={(e) => setNewTitle(e.target.value)}
              placeholder={selectedPackSpec ? selectedPackSpec.name : '輸入專案標題'}
              className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white placeholder:text-zinc-500"
            />
          </div>

          <div>
            <span className="block text-xs font-medium text-zinc-300">畫幅比例</span>
            <div className="mt-1.5 flex gap-2">
              {(selectedPackSpec?.supported_aspects ?? ['9:16', '16:9', '1:1']).map((asp) => (
                <button
                  key={asp}
                  type="button"
                  onClick={() => setNewAspect(asp)}
                  className={`rounded-xl border px-3 py-1.5 font-mono text-xs ${
                    newAspect === asp
                      ? 'border-emerald-400/50 bg-emerald-500/15 text-emerald-200'
                      : 'border-white/10 bg-[#0b0e16] text-zinc-400'
                  }`}
                >
                  {asp}
                </button>
              ))}
            </div>
          </div>

          <div className="flex justify-end gap-2 pt-2">
            <button
              type="button"
              onClick={() => setCreateModalOpen(false)}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs text-zinc-300 hover:bg-white/[0.06]"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={creatingProject}
              className="rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
            >
              {creatingProject ? '建立中...' : '建立專案'}
            </button>
          </div>
        </form>
      </NativeModal>

      {/* Modal 2: External Platform Handoff Pack (Jimeng / ComfyUI) */}
      <NativeModal
        open={Boolean(handoffPack)}
        onClose={() => setHandoffPack(null)}
        title={handoffPack ? `外部平台工作包 · ${handoffPack.shot_key}` : '外部平台工作包'}
      >
        {handoffPack ? (
          <div className="space-y-3">
            <p className="text-xs text-zinc-400">{handoffPack.return_hint}</p>
            <div>
              <div className="flex items-center justify-between">
                <span className="text-xs font-medium text-zinc-300">編譯後完整提示詞（含角色特徵）</span>
                <button
                  type="button"
                  onClick={() => {
                    void navigator.clipboard?.writeText(handoffPack.compiled_prompt);
                    onToast({ kind: 'success', title: '已複製完整提示詞' });
                  }}
                  className="inline-flex items-center gap-1 rounded-lg bg-white/10 px-2 py-1 text-[11px] text-white hover:bg-white/15"
                >
                  <Copy className="h-3 w-3" aria-hidden="true" />
                  複製提示詞
                </button>
              </div>
              <pre className="mt-1.5 whitespace-pre-wrap rounded-xl border border-white/10 bg-[#0b0e16] p-3 font-mono text-xs text-emerald-200">
                {handoffPack.compiled_prompt || '（無提示詞）'}
              </pre>
            </div>
            <div>
              <span className="text-xs font-medium text-zinc-300">完整來源工作包 JSON</span>
              <pre className="mt-1.5 max-h-60 overflow-auto rounded-xl border border-white/10 bg-[#0b0e16] p-3 font-mono text-[11px] text-zinc-300">
                {JSON.stringify(handoffPack, null, 2)}
              </pre>
            </div>
          </div>
        ) : null}
      </NativeModal>

      {/* Modal 3: Shot Take Provenance Inspector */}
      <NativeModal
        open={Boolean(inspectTake)}
        onClose={() => setInspectTake(null)}
        title={inspectTake ? `來源配方 Provenance · Take v${inspectTake.take_no}` : '來源配方'}
      >
        {inspectTake ? (
          <div className="space-y-3">
            <p className="text-xs text-zinc-400">
              此條版本鎖定了生成當下的完整上下游配方（文件版本、供應商、提示詞、角色與聲音快照），隨時可追溯與重拍。
            </p>
            <pre className="max-h-80 overflow-auto rounded-xl border border-white/10 bg-[#0b0e16] p-3 font-mono text-[11px] text-zinc-200">
              {JSON.stringify(inspectTake.source_recipe, null, 2)}
            </pre>
          </div>
        ) : null}
      </NativeModal>

      {/* Modal 4: Attach External / Local Asset as Take */}
      <NativeModal
        open={Boolean(attachTargetShot)}
        onClose={() => setAttachTargetShot(null)}
        title={attachTargetShot ? `掛載外部／本機素材至 ${attachTargetShot.shot_key}` : '掛載素材成 Take'}
      >
        <form onSubmit={handleAttachTake} className="space-y-4">
          <p className="text-xs text-zinc-400">
            從「素材資產庫」挑選已上傳（或由本機 Codex `studio_sync_local_asset` 同步）的影片／素材，直接掛載為此鏡的新版本 Take。
          </p>
          <div>
            <label htmlFor="attach-asset" className="block text-xs font-medium text-zinc-300">
              選擇已就緒素材 <span className="text-rose-400">*</span>
            </label>
            <select
              id="attach-asset"
              required
              value={attachAssetId}
              onChange={(e) => setAttachAssetId(e.target.value)}
              className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-xs text-white"
            >
              <option value="">請選擇素材...</option>
              {readyAssets.map((a) => (
                <option key={a.id} value={a.id}>
                  [{a.kind}] {a.name} ({a.mime_type})
                </option>
              ))}
            </select>
          </div>

          <div>
            <label htmlFor="attach-prov" className="block text-xs font-medium text-zinc-300">
              來源平台標記
            </label>
            <select
              id="attach-prov"
              value={attachProvider}
              onChange={(e) => setAttachProvider(e.target.value)}
              className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-xs text-white"
            >
              <option value="jimeng_pack">即夢網頁版回填（jimeng_pack）</option>
              <option value="local_upload">本機實拍／剪輯素材（local_upload）</option>
              <option value="local_tts">本機聲音合成檔（local_tts）</option>
              <option value="runninghub">RunningHub 外部輸出（runninghub）</option>
            </select>
          </div>

          <div>
            <label htmlFor="attach-note" className="block text-xs font-medium text-zinc-300">
              版本備註（寫入來源配方）
            </label>
            <input
              id="attach-note"
              type="text"
              value={attachNote}
              onChange={(e) => setAttachNote(e.target.value)}
              placeholder="例如：即夢 3.0 運鏡較穩版本"
              className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-xs text-white"
            />
          </div>

          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={() => setAttachTargetShot(null)}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs text-zinc-300"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={attaching || !attachAssetId}
              className="rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
            >
              {attaching ? '掛載中...' : '掛載並套用為目前版本'}
            </button>
          </div>
        </form>
      </NativeModal>
    </div>
  );
}
