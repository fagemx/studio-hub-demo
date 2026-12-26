import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  Activity,
  AlertTriangle,
  CheckCircle2,
  Clock,
  Coins,
  Copy,
  Download,
  Film,
  GitBranch,
  Play,
  Radio,
  RefreshCw,
  RotateCcw,
  ShieldCheck,
  Sparkles,
  Terminal,
} from 'lucide-react';
import type { SseStatus } from '../hooks/useStudioEvents';
import { api, formatApiError } from '../lib/api';
import { generateIdempotencyKey } from '../lib/crypto';
import {
  INPUT_FIELD_LABELS,
  ORDER_STATUS_META,
  formatCredits,
  formatDateTime,
  formatEventLabel,
  formatShortHash,
} from '../lib/format';
import type { Order, OrderDetail, RealtimeEvent, ToastItem, Wallet } from '../lib/types';

interface OrdersWorkbenchProps {
  selectedOrderId: string | null;
  onSelectOrderId: (id: string | null) => void;
  sseStatus: SseStatus;
  sseEvents: RealtimeEvent[];
  onClearSseEvents: () => void;
  onWalletUpdated: (wallet: Wallet) => void;
  onOrdersCountChange: (activeCount: number) => void;
  onToast: (toast: Omit<ToastItem, 'id'>) => void;
  onRequireReauth: () => void;
}

export function OrdersWorkbench({
  selectedOrderId,
  onSelectOrderId,
  sseStatus,
  sseEvents,
  onClearSseEvents,
  onWalletUpdated,
  onOrdersCountChange,
  onToast,
  onRequireReauth,
}: OrdersWorkbenchProps) {
  const [orders, setOrders] = useState<Order[]>([]);
  const [detail, setDetail] = useState<OrderDetail | null>(null);
  const [loadingList, setLoadingList] = useState(true);
  const [loadingDetail, setLoadingDetail] = useState(false);
  const [actionBusy, setActionBusy] = useState<'preview' | 'approve' | 'revision' | null>(null);
  const actionPending = useRef(false);
  const approvalKeys = useRef(new Map<string, string>());
  const [actionError, setActionError] = useState<string | null>(null);
  const mounted = useRef(true);
  const selectedOrder = useRef(selectedOrderId);
  selectedOrder.current = selectedOrderId;
  const listVersion = useRef(0);
  const detailVersion = useRef(0);
  const detailController = useRef<AbortController | null>(null);
  const [showEventLog, setShowEventLog] = useState(true);

  // Revision form state (Rev +1)
  const [revKind, setRevKind] = useState<'EDIT' | 'RESHOOT'>('RESHOOT');
  const [revInputs, setRevInputs] = useState<Record<string, string>>({});

  const loadOrders = useCallback(
    async (silent = false) => {
      const version = ++listVersion.current;
      if (!silent) setLoadingList(true);
      try {
        const list = await api.listOrders(30);
        if (!mounted.current || version !== listVersion.current) return;
        setOrders(list);
        const activeCount = list.filter((o) => ORDER_STATUS_META[o.status]?.active).length;
        onOrdersCountChange(activeCount);
        if (!selectedOrder.current && list.length > 0) {
          onSelectOrderId(list[0].id);
        }
      } catch (err) {
        if (!silent && mounted.current && version === listVersion.current) {
          onToast({ kind: 'error', title: '載入訂單清單失敗', detail: formatApiError(err) });
        }
      } finally {
        if (!silent && mounted.current && version === listVersion.current) setLoadingList(false);
      }
    },
    [onOrdersCountChange, onSelectOrderId, onToast],
  );

  const loadOrderDetail = useCallback(
    async (orderId: string, silent = false) => {
      if (!mounted.current || selectedOrder.current !== orderId) return;
      const version = ++detailVersion.current;
      detailController.current?.abort();
      const controller = new AbortController();
      detailController.current = controller;
      if (!silent) setLoadingDetail(true);
      setActionError(null);
      try {
        const res = await api.getOrder(orderId, controller.signal);
        if (controller.signal.aborted || !mounted.current || selectedOrder.current !== orderId || version !== detailVersion.current) return;
        setDetail(res);
      } catch (err) {
        if (!silent && !controller.signal.aborted && mounted.current && selectedOrder.current === orderId && version === detailVersion.current) {
          setActionError(formatApiError(err));
        }
      } finally {
        if (!silent && mounted.current && selectedOrder.current === orderId && version === detailVersion.current) setLoadingDetail(false);
      }
    },
    [],
  );

  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; listVersion.current++; detailVersion.current++; detailController.current?.abort(); };
  }, []);

  useEffect(() => {
    void loadOrders();
  }, [loadOrders]);

  useEffect(() => {
    detailVersion.current++;
    detailController.current?.abort();
    setDetail(null);
    if (!selectedOrderId) {
      setDetail(null);
      return;
    }
    void loadOrderDetail(selectedOrderId);
  }, [selectedOrderId, loadOrderDetail]);

  // Sync revision edit fields whenever the inspected revision changes
  useEffect(() => {
    const inputs = detail?.current_revision?.inputs;
    if (!inputs) {
      setRevInputs({});
      return;
    }
    const mapped: Record<string, string> = {};
    for (const [k, v] of Object.entries(inputs)) {
      mapped[k] = typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean' ? String(v) : JSON.stringify(v);
    }
    setRevInputs(mapped);
  }, [detail?.current_revision?.id, detail?.current_revision?.inputs]);

  // React to latest SSE event for instant live updates
  const latestEvent = sseEvents[0];
  const reload = useRef({ timer: null as ReturnType<typeof setTimeout> | null, running: false, pending: false, detail: false, cancelled: false });
  useEffect(() => {
    const state = { timer: null as ReturnType<typeof setTimeout> | null, running: false, pending: false, detail: false, cancelled: false };
    reload.current = state;
    return () => { state.cancelled = true; if (state.timer) clearTimeout(state.timer); };
  }, [selectedOrderId]);
  useEffect(() => {
    if (!latestEvent) return;
    if (
      latestEvent.type === 'order.preview_queued' ||
      latestEvent.type === 'order.preview_ready' ||
      latestEvent.type === 'order.paid_queued' ||
      latestEvent.type === 'order.completed' ||
      latestEvent.type === 'job.failed'
    ) {
      const state = reload.current;
      state.pending = true;
      state.detail ||= Boolean(selectedOrderId && latestEvent.order_id === selectedOrderId);
      const schedule = () => {
        if (state.cancelled || state.timer || state.running) return;
        state.timer = setTimeout(async () => {
          state.timer = null;
          if (state.cancelled) return;
          state.running = true;
          state.pending = false;
          const includeDetail = state.detail;
          state.detail = false;
          await Promise.all([loadOrders(true), includeDetail && selectedOrderId ? loadOrderDetail(selectedOrderId, true) : Promise.resolve()]);
          state.running = false;
          if (state.pending) schedule();
        }, 250);
      };
      schedule();
    }
  }, [latestEvent, selectedOrderId, loadOrders, loadOrderDetail]);

  const orderEvents = useMemo(
    () => (selectedOrderId ? sseEvents.filter((ev) => ev.order_id === selectedOrderId) : sseEvents),
    [sseEvents, selectedOrderId],
  );

  const liveProgress = useMemo(() => {
    if (!detail) return null;
    const latestOrderEv = orderEvents[0];
    const latestJob = detail.jobs?.[0];
    if (latestOrderEv && (latestOrderEv.type === 'job.progress' || latestOrderEv.type === 'job.claimed')) {
      return {
        pct: Math.max(0, Math.min(100, latestOrderEv.progress_pct)),
        message: latestOrderEv.message || formatEventLabel(latestOrderEv.type),
        worker: latestJob?.leased_by || '算圖節點',
      };
    }
    if (latestJob && (latestJob.status === 'QUEUED' || latestJob.status === 'RUNNING')) {
      return {
        pct: Math.max(0, Math.min(100, latestJob.progress_pct)),
        message: latestJob.progress_message || (latestJob.status === 'QUEUED' ? '排隊等待算圖工人認領...' : '算圖執行中...'),
        worker: latestJob.leased_by || latestJob.worker_type,
      };
    }
    return null;
  }, [detail, orderEvents]);

  const handleRequestPreview = async () => {
    if (!detail || actionPending.current) return;
    actionPending.current = true;
    setActionBusy('preview');
    setActionError(null);
    try {
      await api.requestPreview(detail.order.id);
      onToast({
        kind: 'info',
        title: '免費預演已排入佇列（0 點）',
        detail: '可透過上方即時 SSE 進度條追蹤預演完成狀態。',
      });
      await Promise.all([loadOrders(true), loadOrderDetail(detail.order.id, true)]);
    } catch (err) {
      const msg = formatApiError(err);
      setActionError(msg);
      if ((err as { isCsrfInvalid?: boolean })?.isCsrfInvalid) {
        onRequireReauth();
      }
    } finally {
      actionPending.current = false;
      setActionBusy(null);
    }
  };

  const handleApproveSpend = async () => {
    if (!detail || actionPending.current) return;
    const quoteHash = detail.current_revision.quote_hash;
    if (!quoteHash) {
      setActionError('目前版本尚未鎖定報價雜湊，請先完成免費預演。');
      return;
    }

    actionPending.current = true;
    setActionBusy('approve');
    setActionError(null);
    try {
      const approvalId = `${detail.order.id}:${detail.current_revision.id}:${quoteHash}`;
      const idempotencyKey = approvalKeys.current.get(approvalId) ?? generateIdempotencyKey();
      approvalKeys.current.set(approvalId, idempotencyKey);
      const res = await api.approveSpend(detail.order.id, {
        quote_hash: quoteHash,
        idempotency_key: idempotencyKey,
      });
      if (res.reservation?.wallet) {
        onWalletUpdated(res.reservation.wallet);
      }
      if (res.reservation?.replayed) {
        onToast({
          kind: 'info',
          title: res.order.status === 'FAILED_REFUNDED' ? '這筆任務已退款' : ORDER_STATUS_META[res.order.status].label,
          detail: '這次沒有再扣點。',
        });
      } else {
        onToast({
          kind: 'success',
          title: '已確認扣點並送入正式高優佇列',
          detail: `預扣 ${formatCredits(detail.current_revision.quote_credits)} 點，算圖完成後自動依實耗結算。`,
        });
      }
      await Promise.all([loadOrders(true), loadOrderDetail(detail.order.id, true)]);
    } catch (err) {
      const msg = formatApiError(err);
      setActionError(msg);
      onToast({ kind: 'error', title: '扣點確認未通過', detail: msg });
      if ((err as { isCsrfInvalid?: boolean })?.isCsrfInvalid) {
        onRequireReauth();
      }
    } finally {
      actionPending.current = false;
      setActionBusy(null);
    }
  };

  const handleCreateRevision = async (e: FormEvent) => {
    e.preventDefault();
    if (!detail || actionPending.current) return;
    actionPending.current = true;
    setActionBusy('revision');
    setActionError(null);
    try {
      const origInputs = detail.current_revision.inputs ?? {};
      const nextInputs: Record<string, unknown> = {};
      for (const [k, rawVal] of Object.entries(revInputs)) {
        if (k === 'duration_sec' || typeof origInputs[k] === 'number') {
          const num = Number(rawVal);
          if (!Number.isNaN(num) && rawVal.trim() !== '') {
            nextInputs[k] = num;
          }
        } else if (rawVal.trim() !== '') {
          nextInputs[k] = rawVal;
        }
      }
      const updated = await api.createRevision(detail.order.id, {
        kind: revKind,
        inputs: nextInputs,
      });
      setDetail(updated);
      onToast({
        kind: 'success',
        title: `已建立新版本 Rev #${updated.current_revision.rev_no}`,
        detail: '新版本已回到草稿狀態，可再次免費預演並確認報價。',
      });
      await loadOrders(true);
    } catch (err) {
      const msg = formatApiError(err);
      setActionError(msg);
      if ((err as { isCsrfInvalid?: boolean })?.isCsrfInvalid) {
        onRequireReauth();
      }
    } finally {
      actionPending.current = false;
      setActionBusy(null);
    }
  };

  const handleCopy = async (text: string, label: string) => {
    try {
      await navigator.clipboard.writeText(text);
      onToast({ kind: 'info', title: `已複製${label}` });
    } catch {
      onToast({ kind: 'warning', title: `無法自動複製${label}，請手動選取` });
    }
  };

  const sseMeta: Record<SseStatus, { label: string; badge: string; dot: string }> = {
    connected: {
      label: 'SSE 即時串流已連線',
      badge: 'border-emerald-500/35 bg-emerald-500/10 text-emerald-300',
      dot: 'bg-emerald-400 animate-pulse',
    },
    connecting: {
      label: 'SSE 連線建立中...',
      badge: 'border-sky-500/35 bg-sky-500/10 text-sky-300',
      dot: 'bg-sky-400 animate-pulse',
    },
    reconnecting: {
      label: 'SSE 重新連線中...',
      badge: 'border-amber-500/35 bg-amber-500/10 text-amber-300',
      dot: 'bg-amber-400 animate-pulse',
    },
    disconnected: {
      label: 'SSE 未連線',
      badge: 'border-zinc-700 bg-zinc-800/80 text-zinc-400',
      dot: 'bg-zinc-500',
    },
  };

  const quoteExpired =
    detail?.current_revision.quote_expires_at != null &&
    new Date(detail.current_revision.quote_expires_at).getTime() < Date.now();

  return (
    <section aria-labelledby="orders-workbench-heading" className="space-y-5">
      {/* Top live SSE telemetry bar */}
      <div className="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-white/[0.08] bg-[#131620] px-5 py-3.5 shadow-studio">
        <div className="flex flex-wrap items-center gap-3">
          <h1 id="orders-workbench-heading" className="text-lg font-bold tracking-tight text-white">
            我的訂單與即時創作台
          </h1>
          <span
            data-testid="sse-status-badge"
            className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${sseMeta[sseStatus].badge}`}
          >
            <span className={`h-1.5 w-1.5 rounded-full ${sseMeta[sseStatus].dot}`} />
            {sseMeta[sseStatus].label}
          </span>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setShowEventLog((v) => !v)}
            className="inline-flex items-center gap-1.5 rounded-xl border border-white/10 bg-[#0b0d12] px-3 py-1.5 text-xs text-zinc-300 transition hover:border-white/20 hover:text-white"
          >
            <Terminal className="h-3.5 w-3.5 text-emerald-400" />
            即時事件日誌 ({sseEvents.length})
          </button>
          <button
            type="button"
            onClick={() => {
              void loadOrders();
              if (selectedOrderId) void loadOrderDetail(selectedOrderId);
            }}
            aria-label="重新整理訂單與狀態"
            className="rounded-xl border border-white/10 bg-[#0b0d12] p-2 text-zinc-400 transition hover:border-white/20 hover:text-zinc-100"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loadingList || loadingDetail ? 'animate-spin' : ''}`} />
          </button>
        </div>
      </div>

      {/* Main split workbench */}
      <div className="grid grid-cols-1 gap-5 xl:grid-cols-12">
        {/* Left: Orders List */}
        <div className="space-y-2.5 xl:col-span-4">
          <div className="flex items-center justify-between px-1 text-xs text-zinc-400">
            <span>工作空間訂單 ({orders.length})</span>
            <span className="font-mono text-[11px] text-zinc-500">最新優先</span>
          </div>

          {loadingList && orders.length === 0 ? (
            <div className="space-y-2.5">
              {[1, 2, 3].map((n) => (
                <div key={n} className="h-24 animate-pulse rounded-xl border border-white/[0.06] bg-[#131620]" />
              ))}
            </div>
          ) : orders.length === 0 ? (
            <div className="rounded-2xl border border-dashed border-white/10 bg-[#131620]/60 p-8 text-center">
              <Film className="mx-auto h-8 w-8 text-zinc-600" />
              <p className="mt-3 text-sm font-medium text-zinc-300">尚未建立任何創作訂單</p>
              <p className="mt-1 text-xs text-zinc-500">
                前往「範本牆」點擊任一範本的「套用同款」即可開始免費預演。
              </p>
            </div>
          ) : (
            <div className="space-y-2">
              {orders.map((ord) => {
                const statusMeta = ORDER_STATUS_META[ord.status] ?? ORDER_STATUS_META.DRAFT;
                const isSelected = ord.id === selectedOrderId;
                return (
                  <button
                    key={ord.id}
                    type="button"
                    onClick={() => onSelectOrderId(ord.id)}
                    aria-current={isSelected ? 'true' : undefined}
                    className={`w-full rounded-xl border p-4 text-left transition ${
                      isSelected
                        ? 'border-emerald-500/45 bg-[#171d29] shadow-sm'
                        : 'border-white/[0.07] bg-[#131620] hover:border-white/15 hover:bg-[#161a26]'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <span className="line-clamp-1 text-sm font-semibold text-zinc-100">{ord.title}</span>
                      <span className="shrink-0 rounded bg-white/[0.06] px-1.5 py-0.5 font-mono text-[10px] text-zinc-300">
                        {ord.aspect}
                      </span>
                    </div>
                    <div className="mt-2.5 flex flex-wrap items-center justify-between gap-2">
                      <span
                        className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${statusMeta.pillClass}`}
                      >
                        <span className={`h-1.5 w-1.5 rounded-full ${statusMeta.dotClass}`} />
                        {statusMeta.label}
                      </span>
                      <span className="font-mono text-[10px] text-zinc-500">{formatDateTime(ord.updated_at)}</span>
                    </div>
                  </button>
                );
              })}
            </div>
          )}
        </div>

        {/* Right: Order Detailed Inspector */}
        <div className="space-y-4 xl:col-span-8">
          {!selectedOrderId ? (
            <div className="flex min-h-[360px] flex-col items-center justify-center rounded-2xl border border-dashed border-white/10 bg-[#131620]/60 p-10 text-center">
              <Radio className="h-9 w-9 text-zinc-600" />
              <p className="mt-3 text-sm font-medium text-zinc-300">選擇左側任一訂單檢視即時算圖工作台</p>
            </div>
          ) : loadingDetail && !detail ? (
            <div className="h-96 animate-pulse rounded-2xl border border-white/[0.06] bg-[#131620]" />
          ) : detail ? (
            <div className="space-y-4">
              {/* Order Header Card */}
              <div className="rounded-2xl border border-white/[0.08] bg-[#131620] p-6 shadow-studio">
                <div className="flex flex-wrap items-start justify-between gap-4">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span
                        className={`inline-flex items-center gap-1.5 rounded-full border px-3 py-1 text-xs font-semibold ${
                          (ORDER_STATUS_META[detail.order.status] ?? ORDER_STATUS_META.DRAFT).pillClass
                        }`}
                      >
                        <span
                          className={`h-2 w-2 rounded-full ${
                            (ORDER_STATUS_META[detail.order.status] ?? ORDER_STATUS_META.DRAFT).dotClass
                          }`}
                        />
                        {(ORDER_STATUS_META[detail.order.status] ?? ORDER_STATUS_META.DRAFT).label}
                      </span>
                      <span className="rounded-lg border border-white/10 bg-[#0b0d12] px-2 py-0.5 font-mono text-xs text-zinc-300">
                        Rev #{detail.current_revision.rev_no} · {detail.current_revision.kind}
                      </span>
                      <span className="rounded-lg border border-white/10 bg-[#0b0d12] px-2 py-0.5 font-mono text-xs text-zinc-400">
                        {detail.order.aspect}
                      </span>
                    </div>

                    <h2 className="mt-3 text-xl font-bold tracking-tight text-white">{detail.order.title}</h2>
                    <div className="mt-1.5 flex flex-wrap items-center gap-3 text-xs text-zinc-400">
                      <span className="font-mono text-zinc-300">{detail.order.line_slug}</span>
                      <button
                        type="button"
                        onClick={() => void handleCopy(detail.order.id, '訂單 ID')}
                        className="inline-flex items-center gap-1 font-mono text-[11px] text-zinc-500 transition hover:text-zinc-200"
                      >
                        ID: {detail.order.id.slice(0, 8)}…
                        <Copy className="h-3 w-3" />
                      </button>
                      <span>更新於 {formatDateTime(detail.order.updated_at)}</span>
                    </div>
                  </div>
                </div>

                {/* Live progress bar when queued / rendering */}
                {liveProgress || ORDER_STATUS_META[detail.order.status]?.active ? (
                  <div className="mt-5 rounded-xl border border-emerald-500/25 bg-emerald-500/[0.06] p-4">
                    <div className="flex items-center justify-between text-xs">
                      <span className="inline-flex items-center gap-2 font-medium text-emerald-200">
                        <Activity className="h-4 w-4 animate-pulse text-emerald-400" />
                        {liveProgress?.message ?? '作業排程執行中...'}
                      </span>
                      <span className="font-mono font-bold tabular-nums text-emerald-300">
                        {liveProgress?.pct ?? 0}%
                      </span>
                    </div>
                    <div className="mt-2.5 h-2 overflow-hidden rounded-full bg-black/50">
                      <div
                        role="progressbar"
                        aria-valuenow={liveProgress?.pct ?? 0}
                        aria-valuemin={0}
                        aria-valuemax={100}
                        style={{ width: `${Math.max(4, liveProgress?.pct ?? 6)}%` }}
                        className="h-full rounded-full bg-gradient-to-r from-emerald-500 via-teal-400 to-cyan-400 transition-all duration-300"
                      />
                    </div>
                    {liveProgress?.worker ? (
                      <div className="mt-2 text-[11px] text-zinc-400">
                        執行節點：<code className="font-mono text-zinc-300">{liveProgress.worker}</code>
                      </div>
                    ) : null}
                  </div>
                ) : null}

                {/* Error callout */}
                {actionError || detail.order.last_error ? (
                  <div
                    role="alert"
                    className="mt-4 flex items-start gap-2.5 rounded-xl border border-rose-500/35 bg-rose-500/10 p-3.5 text-xs text-rose-200"
                  >
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-rose-400" />
                    <div>
                      <p className="font-semibold">操作提醒</p>
                      <p className="mt-0.5">{actionError || detail.order.last_error}</p>
                    </div>
                  </div>
                ) : null}

                {/* STATE 1: DRAFT -> Free Preview */}
                {detail.order.status === 'DRAFT' ? (
                  <div className="mt-6 rounded-xl border border-white/[0.08] bg-[#0b0d12] p-5">
                    <div className="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
                      <div>
                        <h3 className="text-sm font-semibold text-white">步驟一：啟動免費預演（Animatic）</h3>
                        <p className="mt-1 text-xs text-zinc-400">
                          免費預演不消耗任何點數，完成後將回傳預覽影片並鎖定 24 小時固定點數報價。
                        </p>
                      </div>
                      <button
                        type="button"
                        disabled={actionBusy !== null}
                        onClick={() => void handleRequestPreview()}
                        className="inline-flex shrink-0 items-center justify-center gap-2 rounded-xl bg-emerald-500 px-5 py-2.5 text-sm font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400 disabled:opacity-60"
                      >
                        <Play className="h-4 w-4 fill-current" aria-hidden="true" />
                        {actionBusy === 'preview' ? '送出預演中...' : '免費預演（0 點）'}
                      </button>
                    </div>
                  </div>
                ) : null}

                {/* STATE 2: PREVIEW_READY -> Preview Video + Locked 24h Quote + Web-Only Approve Spend */}
                {detail.order.status === 'PREVIEW_READY' ? (
                  <div className="mt-6 grid grid-cols-1 gap-5 lg:grid-cols-12">
                    {/* Preview Video Player */}
                    <div className="overflow-hidden rounded-xl border border-white/10 bg-black lg:col-span-7">
                      <div className="flex items-center justify-between border-b border-white/[0.08] bg-[#0e1118] px-3.5 py-2 text-xs text-zinc-300">
                        <span className="inline-flex items-center gap-1.5 font-medium">
                          <Film className="h-3.5 w-3.5 text-amber-400" />
                          免費預演毛片預覽
                        </span>
                        <span className="font-mono text-[10px] text-zinc-500">{detail.order.aspect}</span>
                      </div>
                      {detail.preview_url ? (
                        <video
                          controls
                          playsInline
                          preload="metadata"
                          src={detail.preview_url}
                          className="max-h-[420px] w-full bg-black object-contain"
                        />
                      ) : (
                        <div className="flex h-56 items-center justify-center text-xs text-zinc-500">
                          預覽簽名網址暫未就緒，請重新整理訂單。
                        </div>
                      )}
                    </div>

                    {/* Locked 24h Quote & Web-Only Spend Approval */}
                    <div className="flex flex-col justify-between rounded-xl border border-amber-500/35 bg-gradient-to-b from-amber-500/[0.08] to-[#0b0d12] p-5 lg:col-span-5">
                      <div>
                        <div className="inline-flex items-center gap-1.5 rounded-full border border-emerald-400/35 bg-emerald-500/10 px-2.5 py-0.5 text-[11px] font-medium text-emerald-300">
                          <ShieldCheck className="h-3.5 w-3.5" />
                          僅限網頁工作台扣點閘門
                        </div>

                        <h3 className="mt-3 text-sm font-semibold text-white">已鎖定 24 小時正式成片報價</h3>

                        <div className="mt-4 rounded-xl border border-white/10 bg-black/40 p-4">
                          <div className="text-[11px] text-zinc-400">鎖定預扣點數（採實耗多退少不補）</div>
                          <div className="mt-1 flex items-baseline gap-1.5 font-mono text-3xl font-bold tabular-nums text-amber-300">
                            <Coins className="h-5 w-5 self-center text-amber-400" aria-hidden="true" />
                            {formatCredits(detail.current_revision.quote_credits)}
                            <span className="text-sm font-medium text-amber-300/80">點</span>
                          </div>

                          <dl className="mt-3 space-y-2 border-t border-white/[0.08] pt-3 text-xs">
                            <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                              <dt className="shrink-0 whitespace-nowrap text-zinc-500">報價雜湊</dt>
                              <dd className="ml-auto flex items-center gap-1 whitespace-nowrap font-mono text-[11px] text-zinc-200" title={detail.current_revision.quote_hash}>
                                <span>{formatShortHash(detail.current_revision.quote_hash, 12)}</span>
                                <button
                                  type="button"
                                  onClick={() => void handleCopy(detail.current_revision.quote_hash, '報價雜湊')}
                                  aria-label="複製完整報價雜湊"
                                  className="text-zinc-500 hover:text-zinc-200"
                                >
                                  <Copy className="h-3 w-3" />
                                </button>
                              </dd>
                            </div>
                            <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                              <dt className="flex shrink-0 items-center gap-1 whitespace-nowrap text-zinc-500">
                                <Clock className="h-3 w-3 shrink-0" />
                                報價有效至
                              </dt>
                              <dd className={`ml-auto whitespace-nowrap font-mono text-[11px] ${quoteExpired ? 'text-rose-400' : 'text-zinc-300'}`}>
                                {formatDateTime(detail.current_revision.quote_expires_at)}
                              </dd>
                            </div>
                          </dl>
                        </div>
                      </div>

                      <div className="mt-5 space-y-2.5">
                        <button
                          type="button"
                          disabled={actionBusy !== null || quoteExpired}
                          onClick={() => void handleApproveSpend()}
                          className="flex w-full items-center justify-center gap-2 rounded-xl bg-amber-400 px-4 py-3 text-sm font-bold text-zinc-950 shadow-glow-amber transition hover:bg-amber-300 disabled:cursor-not-allowed disabled:opacity-50"
                        >
                          <Sparkles className="h-4 w-4" aria-hidden="true" />
                          {actionBusy === 'approve' ? '正在驗證 CSRF 與鎖定扣點...' : '確認扣點製作'}
                        </button>
                        <p className="text-center text-[11px] text-zinc-500">
                          自動攜帶 <code className="font-mono text-zinc-400">X-CSRF-Token</code> 與唯一冪等鍵防重複扣款
                        </p>
                      </div>
                    </div>
                  </div>
                ) : null}

                {/* STATE 3: COMPLETED -> Final Video Player + Download + Rev +1 Form */}
                {detail.order.status === 'COMPLETED' ? (
                  <div className="mt-6 space-y-5">
                    <div className="overflow-hidden rounded-xl border border-emerald-500/30 bg-black">
                      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-white/[0.08] bg-[#0e1514] px-4 py-2.5">
                        <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-emerald-300">
                          <CheckCircle2 className="h-4 w-4" />
                          正式成片交付就緒（Rev #{detail.current_revision.rev_no}）
                        </span>
                        {detail.output_url ? (
                          <a
                            href={detail.output_url}
                            download={`${detail.order.title}-rev${detail.current_revision.rev_no}.mp4`}
                            className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
                          >
                            <Download className="h-3.5 w-3.5" />
                            下載成片 MP4
                          </a>
                        ) : null}
                      </div>
                      {detail.output_url ? (
                        <video
                          controls
                          playsInline
                          preload="metadata"
                          src={detail.output_url}
                          className="max-h-[460px] w-full bg-black object-contain"
                        />
                      ) : (
                        <div className="flex h-52 items-center justify-center text-xs text-zinc-500">
                          成片網址暫未取得，請重新整理。
                        </div>
                      )}
                    </div>
                  </div>
                ) : null}

                {/* Rev +1 Form for COMPLETED or FAILED_REFUNDED */}
                {detail.order.status === 'COMPLETED' || detail.order.status === 'FAILED_REFUNDED' ? (
                  <form
                    onSubmit={handleCreateRevision}
                    className="mt-5 space-y-4 rounded-xl border border-white/[0.08] bg-[#0b0d12] p-5"
                  >
                    <div className="flex flex-wrap items-center justify-between gap-3">
                      <div className="flex items-center gap-2">
                        <GitBranch className="h-4 w-4 text-emerald-400" />
                        <h3 className="text-sm font-semibold text-white">開新版本重抽（Rev +1）</h3>
                      </div>
                      <div className="inline-flex rounded-lg border border-white/10 bg-[#131620] p-0.5 text-xs">
                        <button
                          type="button"
                          onClick={() => setRevKind('EDIT')}
                          className={`rounded-md px-3 py-1 font-medium transition ${
                            revKind === 'EDIT' ? 'bg-emerald-500/20 text-emerald-200' : 'text-zinc-400 hover:text-zinc-200'
                          }`}
                        >
                          EDIT 局部修片
                        </button>
                        <button
                          type="button"
                          onClick={() => setRevKind('RESHOOT')}
                          className={`rounded-md px-3 py-1 font-medium transition ${
                            revKind === 'RESHOOT' ? 'bg-emerald-500/20 text-emerald-200' : 'text-zinc-400 hover:text-zinc-200'
                          }`}
                        >
                          RESHOOT 重抽版本
                        </button>
                      </div>
                    </div>

                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                      {Object.entries(revInputs).map(([key, val]) => {
                        const meta = INPUT_FIELD_LABELS[key];
                        const isLong = meta?.multiline || val.length > 48;
                        return (
                          <div key={key} className={isLong ? 'sm:col-span-2' : ''}>
                            <label htmlFor={`rev-input-${key}`} className="mb-1 block text-xs text-zinc-400">
                              {meta?.label ?? key} <span className="font-mono text-[10px] text-zinc-500">({key})</span>
                            </label>
                            {isLong ? (
                              <textarea
                                id={`rev-input-${key}`}
                                rows={2}
                                value={val}
                                onChange={(e) => setRevInputs((prev) => ({ ...prev, [key]: e.target.value }))}
                                className="w-full rounded-xl border border-white/10 bg-[#131620] px-3 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                              />
                            ) : (
                              <input
                                id={`rev-input-${key}`}
                                type="text"
                                value={val}
                                onChange={(e) => setRevInputs((prev) => ({ ...prev, [key]: e.target.value }))}
                                className="w-full rounded-xl border border-white/10 bg-[#131620] px-3 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                              />
                            )}
                          </div>
                        );
                      })}
                    </div>

                    <div className="flex justify-end">
                      <button
                        type="submit"
                        disabled={actionBusy !== null}
                        className="inline-flex items-center gap-1.5 rounded-xl border border-emerald-500/40 bg-emerald-500/15 px-4 py-2 text-xs font-semibold text-emerald-200 transition hover:bg-emerald-500/25 disabled:opacity-50"
                      >
                        <RotateCcw className="h-3.5 w-3.5" />
                        {actionBusy === 'revision' ? '建立新版本中...' : `建立 Rev #${detail.current_revision.rev_no + 1} 並回到免費預演`}
                      </button>
                    </div>
                  </form>
                ) : null}

                {/* Current Revision Inputs Summary */}
                <div className="mt-5 rounded-xl border border-white/[0.06] bg-[#0b0d12]/80 p-4">
                  <div className="text-[11px] font-semibold uppercase tracking-wider text-zinc-500">
                    Rev #{detail.current_revision.rev_no} 輸入參數快照
                  </div>
                  <dl className="mt-2.5 grid grid-cols-1 gap-2 text-xs sm:grid-cols-2">
                    {Object.entries(detail.current_revision.inputs ?? {}).map(([k, v]) => (
                      <div key={k} className="rounded-lg border border-white/[0.05] bg-[#131620]/70 px-3 py-2">
                        <dt className="text-[10px] text-zinc-500">{INPUT_FIELD_LABELS[k]?.label ?? k}</dt>
                        <dd className="mt-0.5 break-words text-zinc-200">
                          {typeof v === 'string' || typeof v === 'number' || typeof v === 'boolean'
                            ? String(v)
                            : JSON.stringify(v)}
                        </dd>
                      </div>
                    ))}
                  </dl>
                </div>
              </div>

              {/* Revisions & Jobs History */}
              <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
                {/* Revision timeline */}
                <div className="rounded-2xl border border-white/[0.08] bg-[#131620] p-4">
                  <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                    不可變版本歷程 ({detail.revisions?.length ?? 1})
                  </h3>
                  <ul className="mt-3 space-y-2">
                    {(detail.revisions && detail.revisions.length > 0
                      ? detail.revisions
                      : [detail.current_revision]
                    ).map((rev) => (
                      <li
                        key={rev.id}
                        className="flex items-center justify-between rounded-xl border border-white/[0.06] bg-[#0b0d12] px-3 py-2.5 text-xs"
                      >
                        <div>
                          <span className="font-mono font-semibold text-zinc-100">Rev #{rev.rev_no}</span>
                          <span className="ml-2 rounded bg-white/[0.06] px-1.5 py-0.5 font-mono text-[10px] text-zinc-400">
                            {rev.kind}
                          </span>
                        </div>
                        <div className="text-right font-mono text-[11px] text-zinc-400">
                          {rev.quote_credits > 0 ? `${formatCredits(rev.quote_credits)} 點` : '尚未報價'}
                        </div>
                      </li>
                    ))}
                  </ul>
                </div>

                {/* Job steps */}
                <div className="rounded-2xl border border-white/[0.08] bg-[#131620] p-4">
                  <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                    算圖作業步驟 ({detail.jobs?.length ?? 0})
                  </h3>
                  {detail.jobs && detail.jobs.length > 0 ? (
                    <ul className="mt-3 space-y-2">
                      {detail.jobs.map((job) => (
                        <li
                          key={job.id}
                          className="rounded-xl border border-white/[0.06] bg-[#0b0d12] px-3 py-2.5 text-xs"
                        >
                          <div className="flex items-center justify-between">
                            <span className="font-mono font-medium text-zinc-200">{job.step_key}</span>
                            <span className="font-mono text-[11px] text-emerald-300">
                              {job.status} · {job.progress_pct}%
                            </span>
                          </div>
                          <div className="mt-1 flex items-center justify-between gap-2 text-[11px] text-zinc-500">
                            <span className="truncate">{job.progress_message || job.worker_type}</span>
                            <span className="shrink-0 whitespace-nowrap">
                              {job.mode.toLowerCase() === 'preview_animatic'
                                ? '0 點預演'
                                : job.no_spend
                                  ? '正式扣點 · 模擬'
                                  : '正式扣點'}
                            </span>
                          </div>
                        </li>
                      ))}
                    </ul>
                  ) : (
                    <p className="mt-3 text-xs text-zinc-500">尚無排程作業，點擊「免費預演（0 點）」開始。</p>
                  )}
                </div>
              </div>
            </div>
          ) : null}

          {/* Live SSE Event Log Panel */}
          {showEventLog ? (
            <div className="rounded-2xl border border-white/[0.08] bg-[#10131c] p-4">
              <div className="flex items-center justify-between">
                <span className="inline-flex items-center gap-2 text-xs font-semibold text-zinc-300">
                  <Terminal className="h-3.5 w-3.5 text-emerald-400" />
                  即時 SSE 工作空間事件流（/api/v1/events/stream）
                </span>
                {sseEvents.length > 0 ? (
                  <button
                    type="button"
                    onClick={onClearSseEvents}
                    className="text-[11px] text-zinc-500 hover:text-zinc-300"
                  >
                    清除紀錄
                  </button>
                ) : null}
              </div>
              {sseEvents.length === 0 ? (
                <p className="mt-2.5 font-mono text-[11px] text-zinc-500">
                  等待事件推播中... 當工人認領、回報進度或完成預演／成片時會即時顯示於此。
                </p>
              ) : (
                <ul className="mt-3 max-h-44 space-y-1.5 overflow-y-auto font-mono text-[11px]">
                  {sseEvents.map((ev, idx) => (
                    <li
                      key={`${ev.timestamp}-${ev.type}-${idx}`}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-white/[0.05] bg-[#0b0d12] px-3 py-1.5"
                    >
                      <span className="flex items-center gap-2">
                        <span className="text-emerald-400">{ev.type}</span>
                        <span className="text-zinc-300">{ev.message || formatEventLabel(ev.type)}</span>
                      </span>
                      <span className="text-zinc-500">
                        {ev.progress_pct}% · {formatDateTime(ev.timestamp)}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          ) : null}
        </div>
      </div>
    </section>
  );
}
