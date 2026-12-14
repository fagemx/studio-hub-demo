import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  Activity,
  AlertTriangle,
  CheckCircle2,
  Eye,
  EyeOff,
  Info,
  KeyRound,
  Lock,
  RefreshCw,
  RotateCw,
  ShieldAlert,
  ShieldCheck,
  X,
} from 'lucide-react';
import { formatDateTime } from '../lib/format';
import {
  OpsApiError,
  clearAdminOpsToken,
  fetchOpsHealth,
  formatOpsError,
  getAdminOpsToken,
  onAdminOpsTokenCleared,
  setAdminOpsToken,
  triggerOpsReconcile,
  type OpsAttentionItem,
  type OpsHealthResponse,
  type OpsReconcileStats,
} from '../lib/opsApi';
import { NativeModal } from './NativeModal';

interface OpsHealthDrawerProps {
  open: boolean;
  onClose: () => void;
}

const SEVERITY_ORDER: Record<string, number> = {
  critical: 0,
  warn: 1,
  info: 2,
};

function severityMeta(severity: string): {
  label: string;
  cardClass: string;
  badgeClass: string;
  Icon: typeof ShieldAlert;
} {
  const normalized = severity.toLowerCase();
  if (normalized === 'critical') {
    return {
      label: 'CRITICAL',
      cardClass: 'border-rose-500/35 bg-rose-500/[0.08]',
      badgeClass: 'border-rose-500/40 bg-rose-500/20 text-rose-200',
      Icon: ShieldAlert,
    };
  }
  if (normalized === 'warn' || normalized === 'warning') {
    return {
      label: 'WARN',
      cardClass: 'border-amber-500/35 bg-amber-500/[0.07]',
      badgeClass: 'border-amber-500/40 bg-amber-500/20 text-amber-200',
      Icon: AlertTriangle,
    };
  }
  return {
    label: normalized ? normalized.toUpperCase() : 'INFO',
    cardClass: 'border-sky-500/30 bg-sky-500/[0.07]',
    badgeClass: 'border-sky-500/35 bg-sky-500/20 text-sky-200',
    Icon: Info,
  };
}

function overallStatusMeta(status: string): {
  label: string;
  pillClass: string;
  Icon: typeof CheckCircle2;
} {
  const normalized = status.toLowerCase();
  if (normalized === 'critical') {
    return {
      label: '嚴重異常・critical',
      pillClass: 'border-rose-500/40 bg-rose-500/15 text-rose-200',
      Icon: ShieldAlert,
    };
  }
  if (normalized === 'degraded') {
    return {
      label: '需要注意・degraded',
      pillClass: 'border-amber-500/40 bg-amber-500/15 text-amber-200',
      Icon: AlertTriangle,
    };
  }
  return {
    label: '全系統健康・healthy',
    pillClass: 'border-emerald-500/35 bg-emerald-500/15 text-emerald-200',
    Icon: CheckCircle2,
  };
}

function formatMetricCount(value: number): string {
  return new Intl.NumberFormat('zh-TW').format(value);
}

export function OpsHealthDrawer({ open, onClose }: OpsHealthDrawerProps) {
  const tokenInputId = useId();
  const tokenHintId = useId();
  const tokenErrorId = useId();
  const toggleWarningId = useId();

  const [activeToken, setActiveToken] = useState<string | null>(() => getAdminOpsToken());
  const [tokenInput, setTokenInput] = useState('');
  const [showToken, setShowToken] = useState(false);

  const [health, setHealth] = useState<OpsHealthResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [reconciling, setReconciling] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [sweepSummary, setSweepSummary] = useState<OpsReconcileStats | null>(null);

  const tokenInputRef = useRef<HTMLInputElement | null>(null);
  const healthAbortRef = useRef<AbortController | null>(null);
  const reconcileAbortRef = useRef<AbortController | null>(null);
  const loadingRef = useRef(false);
  const reconcilingRef = useRef(false);
  const requestEpochRef = useRef(0);

  const abortInFlight = useCallback(() => {
    healthAbortRef.current?.abort();
    healthAbortRef.current = null;
    reconcileAbortRef.current?.abort();
    reconcileAbortRef.current = null;
    loadingRef.current = false;
    reconcilingRef.current = false;
  }, []);

  const resetLocalState = useCallback(
    (preserveError?: string | null) => {
      requestEpochRef.current++;
      abortInFlight();
      setActiveToken(null);
      setTokenInput('');
      setShowToken(false);
      setHealth(null);
      setSweepSummary(null);
      setLoading(false);
      setReconciling(false);
      setError(preserveError ?? null);
    },
    [abortInFlight],
  );

  // Subscribe to global clearAdminOpsToken() calls (e.g. sign-out in Sidebar/App or api.logout()).
  useEffect(() => {
    return onAdminOpsTokenCleared(() => {
      resetLocalState(null);
    });
  }, [resetLocalState]);

  useEffect(() => {
    return () => {
      abortInFlight();
    };
  }, [abortInFlight]);

  const loadHealth = useCallback(
    async (candidateToken: string, persistOnSuccess: boolean) => {
      healthAbortRef.current?.abort();
      const controller = new AbortController();
      healthAbortRef.current = controller;
      const epoch = ++requestEpochRef.current;

      loadingRef.current = true;
      setLoading(true);
      setError(null);

      try {
        const snapshot = await fetchOpsHealth(candidateToken, controller.signal);
        if (controller.signal.aborted || epoch !== requestEpochRef.current) return;

        const trimmed = candidateToken.trim();
        if (persistOnSuccess && trimmed.length > 0) {
          setAdminOpsToken(trimmed);
        }
        setActiveToken(trimmed);
        setTokenInput('');
        setShowToken(false);
        setHealth(snapshot);
      } catch (err) {
        if (
          controller.signal.aborted ||
          (err instanceof Error && err.name === 'AbortError') ||
          epoch !== requestEpochRef.current
        ) {
          return;
        }
        const message = formatOpsError(err);
        if (err instanceof OpsApiError && err.isAuthRejected) {
          // Rejected token is never persisted; wipe any stale sessionStorage entry and re-lock.
          clearAdminOpsToken();
          setError(message);
          queueMicrotask(() => tokenInputRef.current?.focus());
          return;
        }
        setError(message);
      } finally {
        if (epoch === requestEpochRef.current) {
          loadingRef.current = false;
          setLoading(false);
        }
      }
    },
    [],
  );

  // Sync with sessionStorage whenever the drawer opens; abort in-flight ops when closing.
  useEffect(() => {
    if (!open) {
      abortInFlight();
      setLoading(false);
      setReconciling(false);
      setError(null);
      setShowToken(false);
      return;
    }

    const stored = getAdminOpsToken();
    if (stored) {
      setActiveToken(stored);
      void loadHealth(stored, false);
    } else {
      setActiveToken(null);
      setHealth(null);
      setSweepSummary(null);
    }
  }, [open, abortInFlight, loadHealth]);

  const handleUnlockSubmit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (loadingRef.current) return;
    await loadHealth(tokenInput.trim(), true);
  };

  const handleRefresh = () => {
    if (loadingRef.current || reconcilingRef.current || !activeToken) return;
    void loadHealth(activeToken, false);
  };

  const handleLockAndClear = () => {
    clearAdminOpsToken();
    queueMicrotask(() => tokenInputRef.current?.focus());
  };

  const handleTriggerReconcile = async () => {
    // Strict synchronous in-flight guard prevents duplicate clicks before React commits disabled state.
    if (reconcilingRef.current || !activeToken) return;
    reconcilingRef.current = true;
    setReconciling(true);
    setError(null);

    reconcileAbortRef.current?.abort();
    const controller = new AbortController();
    reconcileAbortRef.current = controller;
    const epoch = ++requestEpochRef.current;

    try {
      const result = await triggerOpsReconcile(activeToken, controller.signal);
      if (controller.signal.aborted || epoch !== requestEpochRef.current) return;
      setHealth(result.health);
      setSweepSummary(result.reconcile);
    } catch (err) {
      if (
        controller.signal.aborted ||
        (err instanceof Error && err.name === 'AbortError') ||
        epoch !== requestEpochRef.current
      ) {
        return;
      }
      const message = formatOpsError(err);
      if (err instanceof OpsApiError && err.isAuthRejected) {
        clearAdminOpsToken();
        setError(message);
        queueMicrotask(() => tokenInputRef.current?.focus());
        return;
      }
      setError(message);
    } finally {
      reconcilingRef.current = false;
      if (epoch === requestEpochRef.current) {
        setReconciling(false);
      }
    }
  };

  const sortedAttentionItems = useMemo<OpsAttentionItem[]>(() => {
    const items = health?.attention_items ?? [];
    return [...items].sort((a, b) => {
      const rankA = SEVERITY_ORDER[a.severity.toLowerCase()] ?? 9;
      const rankB = SEVERITY_ORDER[b.severity.toLowerCase()] ?? 9;
      return rankA - rankB;
    });
  }, [health]);

  const isUnlocked = Boolean(activeToken);
  const statusInfo = health ? overallStatusMeta(health.status) : null;
  const skippedCount = sweepSummary ? (sweepSummary.skipped ?? sweepSummary.skipped_race ?? 0) : 0;

  return (
    <NativeModal
      open={open}
      onClose={onClose}
      title="Ops Health・運維診斷與自癒巡檢"
      subtitle="帳本守恆不變量、上游提交對帳佇列與 24 小時自動自癒統計"
      variant="drawer"
    >
      {!isUnlocked ? (
        <div className="flex flex-col gap-5">
          <div className="rounded-xl border border-white/[0.08] bg-[#0b0d12] p-4">
            <div className="flex items-start gap-3">
              <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl border border-emerald-500/30 bg-emerald-500/10 text-emerald-300">
                <KeyRound className="h-4 w-4" aria-hidden="true" />
              </div>
              <div className="min-w-0">
                <h2 className="text-sm font-semibold text-zinc-100">需要管理員診斷憑證</h2>
                <p id={tokenHintId} className="mt-1 text-xs leading-relaxed text-zinc-400">
                  請輸入伺服器設定的 <code className="font-mono text-zinc-300">X-Admin-Token</code> 以檢視系統健康度與觸發對帳巡檢。Token 僅暫存於目前分頁的{' '}
                  <code className="font-mono text-zinc-300">sessionStorage</code> 與記憶體，絕不寫入{' '}
                  <code className="font-mono text-zinc-300">localStorage</code> 或 Cookie，並於登出或鎖定時立即清除。
                </p>
              </div>
            </div>
          </div>

          <form onSubmit={handleUnlockSubmit} noValidate className="space-y-4">
            <div>
              <label
                htmlFor={tokenInputId}
                className="mb-1.5 block text-xs font-medium text-zinc-200"
              >
                Admin Token（X-Admin-Token）
              </label>
              <div className="relative flex items-center">
                <input
                  ref={tokenInputRef}
                  id={tokenInputId}
                  name="admin_ops_token"
                  type={showToken ? 'text' : 'password'}
                  autoComplete="off"
                  autoCorrect="off"
                  autoCapitalize="none"
                  spellCheck={false}
                  enterKeyHint="done"
                  required
                  autoFocus
                  aria-invalid={error ? 'true' : undefined}
                  aria-describedby={error ? `${tokenHintId} ${tokenErrorId}` : tokenHintId}
                  value={tokenInput}
                  onChange={(e) => {
                    setTokenInput(e.target.value);
                    if (error) setError(null);
                  }}
                  placeholder="輸入 X-Admin-Token"
                  className="w-full rounded-xl border border-white/15 bg-[#0b0d12] py-2.5 pl-3.5 pr-11 font-mono text-sm text-zinc-100 placeholder:text-zinc-600 focus-visible:border-emerald-400 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400/50"
                />
                <button
                  type="button"
                  onClick={() => setShowToken((prev) => !prev)}
                  aria-pressed={showToken}
                  aria-label={showToken ? '隱藏明碼' : '顯示明碼'}
                  aria-describedby={toggleWarningId}
                  className="absolute right-2 flex h-8 w-8 items-center justify-center rounded-lg text-zinc-400 transition hover:bg-white/[0.06] hover:text-zinc-100 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
                >
                  {showToken ? (
                    <EyeOff className="h-4 w-4" aria-hidden="true" />
                  ) : (
                    <Eye className="h-4 w-4" aria-hidden="true" />
                  )}
                </button>
                <span id={toggleWarningId} className="sr-only">
                  警告：啟用顯示後會在螢幕上以明碼呈現管理員 Token。
                </span>
              </div>
            </div>

            {error ? (
              <div
                id={tokenErrorId}
                role="alert"
                className="flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs leading-relaxed text-rose-200"
              >
                <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-rose-300" aria-hidden="true" />
                <span>{error}</span>
              </div>
            ) : null}

            <button
              type="submit"
              disabled={loading}
              aria-busy={loading}
              className="flex w-full items-center justify-center gap-2 rounded-xl bg-emerald-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400 disabled:cursor-not-allowed disabled:opacity-60"
            >
              <Activity className="h-4 w-4" aria-hidden="true" />
              {loading ? '驗證並載入系統狀態中…' : '解鎖並檢視 Ops Health'}
            </button>
          </form>
        </div>
      ) : (
        <div className="space-y-5">
          {/* Top toolbar: overall status + refresh / reconcile / lock */}
          <div className="rounded-xl border border-white/[0.08] bg-[#0b0d12] p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2.5">
              {statusInfo ? (
                <span
                  data-testid="ops-overall-status"
                  className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-xs font-semibold ${statusInfo.pillClass}`}
                >
                  <statusInfo.Icon className="h-3.5 w-3.5" aria-hidden="true" />
                  {statusInfo.label}
                </span>
              ) : (
                <span className="inline-flex items-center gap-1.5 rounded-full border border-white/10 bg-white/[0.04] px-2.5 py-1 text-xs text-zinc-300">
                  <Activity className="h-3.5 w-3.5 text-emerald-400" aria-hidden="true" />
                  {loading ? '載入診斷快照中…' : '等待健康快照'}
                </span>
              )}

              {health?.checked_at ? (
                <span className="font-mono text-[11px] text-zinc-400">
                  檢查時間{' '}
                  <time dateTime={health.checked_at}>{formatDateTime(health.checked_at)}</time>
                </span>
              ) : null}
            </div>

            <div className="mt-3 flex flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={handleRefresh}
                disabled={loading || reconciling}
                aria-busy={loading}
                className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-white/20 hover:bg-white/[0.08] disabled:cursor-not-allowed disabled:opacity-50"
              >
                <RefreshCw
                  className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`}
                  aria-hidden="true"
                />
                重新整理
              </button>

              <button
                type="button"
                onClick={() => void handleTriggerReconcile()}
                disabled={reconciling || loading}
                aria-busy={reconciling}
                className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/35 bg-emerald-500/15 px-3 py-1.5 text-xs font-semibold text-emerald-200 transition hover:bg-emerald-500/25 disabled:cursor-not-allowed disabled:opacity-50"
              >
                <RotateCw
                  className={`h-3.5 w-3.5 ${reconciling ? 'animate-spin' : ''}`}
                  aria-hidden="true"
                />
                {reconciling ? '對帳巡檢執行中…' : '立即執行對帳巡檢'}
              </button>

              <button
                type="button"
                onClick={handleLockAndClear}
                className="ml-auto inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.03] px-3 py-1.5 text-xs font-medium text-zinc-400 transition hover:border-rose-500/35 hover:bg-rose-500/10 hover:text-rose-200"
              >
                <Lock className="h-3.5 w-3.5" aria-hidden="true" />
                鎖定 / 清除 Token
              </button>
            </div>
          </div>

          {/* Inline alert for 429 rate limits or transient fetch errors */}
          {error ? (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs leading-relaxed text-rose-200"
            >
              <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-rose-300" aria-hidden="true" />
              <span>{error}</span>
            </div>
          ) : null}

          {/* Manual reconcile sweep summary */}
          {sweepSummary ? (
            <div
              role="status"
              data-testid="ops-reconcile-summary"
              className="flex items-start justify-between gap-3 rounded-xl border border-emerald-500/30 bg-emerald-500/[0.08] px-3.5 py-2.5 text-xs text-emerald-100"
            >
              <div className="space-y-1">
                <p className="font-semibold text-emerald-200">對帳巡檢已完成</p>
                <p className="font-mono text-[11px] text-emerald-200/90 tabular-nums">
                  掃描 {formatMetricCount(sweepSummary.scanned)} 筆 · 恢復執行中{' '}
                  {formatMetricCount(sweepSummary.recovered_inflight)} · 標記不存在{' '}
                  {formatMetricCount(sweepSummary.marked_not_found)} · 退避重試{' '}
                  {formatMetricCount(sweepSummary.unknown_backoff)} · 略過{' '}
                  {formatMetricCount(skippedCount)}
                </p>
              </div>
              <button
                type="button"
                onClick={() => setSweepSummary(null)}
                aria-label="關閉巡檢摘要"
                className="rounded-md p-1 text-emerald-300/70 transition hover:bg-emerald-500/20 hover:text-emerald-100"
              >
                <X className="h-3.5 w-3.5" aria-hidden="true" />
              </button>
            </div>
          ) : null}

          {health ? (
            <>
              {/* Section 1: Needs Attention */}
              <section className="space-y-2.5">
                <div className="flex items-center justify-between">
                  <h2 className="text-xs font-semibold uppercase tracking-wider text-zinc-300">
                    需要處理的事（Attention Items）
                  </h2>
                  <span className="rounded-full border border-white/10 bg-white/[0.04] px-2 py-0.5 font-mono text-[11px] tabular-nums text-zinc-300">
                    {formatMetricCount(sortedAttentionItems.length)}
                  </span>
                </div>

                {sortedAttentionItems.length === 0 ? (
                  health.status.toLowerCase() === 'healthy' ? (
                    <div
                      data-testid="ops-all-healthy-card"
                      className="flex items-start gap-3 rounded-xl border border-emerald-500/30 bg-emerald-500/[0.08] p-4"
                    >
                      <CheckCircle2
                        className="mt-0.5 h-5 w-5 shrink-0 text-emerald-400"
                        aria-hidden="true"
                      />
                      <div>
                        <p className="text-sm font-semibold text-emerald-200">
                          全系統健康・零待處理異常
                        </p>
                        <p className="mt-1 text-xs text-emerald-200/75">
                          帳本守恆、上游提交對帳與扣點閘門指標皆處於安全範圍。
                        </p>
                      </div>
                    </div>
                  ) : (
                    <div className="flex items-start gap-3 rounded-xl border border-amber-500/35 bg-amber-500/[0.08] p-4">
                      <AlertTriangle
                        className="mt-0.5 h-5 w-5 shrink-0 text-amber-300"
                        aria-hidden="true"
                      />
                      <div>
                        <p className="text-sm font-semibold text-amber-200">
                          系統回報非健康狀態（{health.status}）
                        </p>
                        <p className="mt-1 text-xs text-amber-200/80">
                          請檢視下方帳本守恆燈號與佇列水位數據。
                        </p>
                      </div>
                    </div>
                  )
                ) : (
                  <ul role="list" className="space-y-2.5">
                    {sortedAttentionItems.map((item, idx) => {
                      const meta = severityMeta(item.severity);
                      const Icon = meta.Icon;
                      return (
                        <li
                          key={`${item.code}-${idx}`}
                          className={`rounded-xl border p-3.5 ${meta.cardClass}`}
                        >
                          <div className="flex flex-wrap items-center gap-2">
                            <span
                              className={`inline-flex items-center gap-1 rounded-md border px-2 py-0.5 font-mono text-[10px] font-semibold tracking-wider ${meta.badgeClass}`}
                            >
                              <Icon className="h-3 w-3" aria-hidden="true" />
                              {meta.label}
                            </span>
                            <span className="rounded-md border border-white/10 bg-black/30 px-2 py-0.5 font-mono text-[11px] text-zinc-200">
                              {item.code}
                            </span>
                          </div>
                          <p className="mt-2 text-xs font-medium leading-relaxed text-zinc-100">
                            {item.summary}
                          </p>
                          <p className="mt-1.5 rounded-lg border border-white/[0.06] bg-black/25 px-2.5 py-1.5 text-[11px] leading-relaxed text-zinc-300">
                            <span className="font-semibold text-zinc-200">建議處置：</span>
                            {item.action_hint}
                          </p>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </section>

              {/* Section 2: Ledger Conservation */}
              <section className="space-y-2.5">
                <div className="flex items-center justify-between gap-2">
                  <h2 className="text-xs font-semibold uppercase tracking-wider text-zinc-300">
                    資金與帳本守恆燈號（Ledger Conservation）
                  </h2>
                  {health.ledger_conservation.healthy ? (
                    <span
                      data-testid="ops-conservation-badge"
                      className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/35 bg-emerald-500/15 px-2.5 py-0.5 text-[11px] font-semibold text-emerald-200"
                    >
                      <ShieldCheck className="h-3.5 w-3.5" aria-hidden="true" />
                      帳本守恆正常
                    </span>
                  ) : (
                    <span
                      data-testid="ops-conservation-badge"
                      className="inline-flex items-center gap-1.5 rounded-full border border-rose-500/40 bg-rose-500/20 px-2.5 py-0.5 text-[11px] font-semibold text-rose-200"
                    >
                      <ShieldAlert className="h-3.5 w-3.5" aria-hidden="true" />
                      帳本守恆異常
                    </span>
                  )}
                </div>

                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                  <MetricTile
                    label="負餘額錢包"
                    sublabel="negative_wallets"
                    value={health.ledger_conservation.negative_wallets}
                    tone={health.ledger_conservation.negative_wallets > 0 ? 'critical' : 'healthy'}
                  />
                  <MetricTile
                    label="凍結差額工作區"
                    sublabel="frozen_mismatch_workspaces"
                    value={health.ledger_conservation.frozen_mismatch_workspaces}
                    tone={
                      health.ledger_conservation.frozen_mismatch_workspaces > 0
                        ? 'critical'
                        : 'healthy'
                    }
                  />
                  <MetricTile
                    label="孤兒預扣"
                    sublabel="orphan_active_reservations"
                    value={health.ledger_conservation.orphan_active_reservations}
                    tone={
                      health.ledger_conservation.orphan_active_reservations > 0
                        ? 'critical'
                        : 'healthy'
                    }
                  />
                </div>
              </section>

              {/* Section 3: Queues & 24h Self-Healing */}
              <section className="space-y-3">
                <h2 className="text-xs font-semibold uppercase tracking-wider text-zinc-300">
                  佇列水位與 24h 自動自癒統計
                </h2>

                <div className="rounded-xl border border-white/[0.08] bg-[#0b0d12] p-3.5">
                  <h3 className="text-[11px] font-semibold text-zinc-400">即時佇列水位（Queues）</h3>
                  <div className="mt-2.5 grid grid-cols-2 gap-2.5">
                    <MetricTile
                      label="訂單作業排隊中"
                      sublabel="order_jobs_queued"
                      value={health.queues.order_jobs_queued}
                    />
                    <MetricTile
                      label="訂單作業執行中"
                      sublabel="order_jobs_running"
                      value={health.queues.order_jobs_running}
                    />
                    <MetricTile
                      label="專案作業排隊中"
                      sublabel="project_jobs_queued"
                      value={health.queues.project_jobs_queued}
                    />
                    <MetricTile
                      label="專案作業執行中"
                      sublabel="project_jobs_running"
                      value={health.queues.project_jobs_running}
                    />
                    <MetricTile
                      label="未定上游提交（RESERVING）"
                      sublabel="ambiguous_invocations_reserving"
                      value={health.queues.ambiguous_invocations_reserving}
                      tone={health.queues.ambiguous_invocations_reserving > 0 ? 'warn' : 'neutral'}
                    />
                    <MetricTile
                      label="卡住待介入提交（>=3 次）"
                      sublabel="stuck_invocations_attention"
                      value={health.queues.stuck_invocations_attention}
                      tone={health.queues.stuck_invocations_attention > 0 ? 'warn' : 'neutral'}
                    />
                  </div>
                </div>

                <div className="rounded-xl border border-white/[0.08] bg-[#0b0d12] p-3.5">
                  <h3 className="text-[11px] font-semibold text-zinc-400">
                    24h 自動自癒與安全統計（Self-Healing 24h）
                  </h3>
                  <div className="mt-2.5 grid grid-cols-2 gap-2.5">
                    <MetricTile
                      label="對帳恢復執行中"
                      sublabel="reconciled_inflight"
                      value={health.self_healing_24h.reconciled_inflight}
                    />
                    <MetricTile
                      label="對帳確認未建立"
                      sublabel="reconciled_not_found"
                      value={health.self_healing_24h.reconciled_not_found}
                    />
                    <MetricTile
                      label="租約超時自動回收"
                      sublabel="reaper_lease_recoveries"
                      value={health.self_healing_24h.reaper_lease_recoveries}
                    />
                    <MetricTile
                      label="扣點閘門阻擋（403）"
                      sublabel="spend_gate_denials"
                      value={health.self_healing_24h.spend_gate_denials}
                      tone={health.self_healing_24h.spend_gate_denials >= 100 ? 'warn' : 'neutral'}
                    />
                  </div>
                </div>
              </section>
            </>
          ) : loading ? (
            <div className="rounded-xl border border-white/[0.08] bg-[#0b0d12] p-6 text-center text-xs text-zinc-400">
              正在讀取帳本守恆與佇列健康指標…
            </div>
          ) : null}
        </div>
      )}
    </NativeModal>
  );
}

interface MetricTileProps {
  label: string;
  sublabel: string;
  value: number;
  tone?: 'neutral' | 'healthy' | 'warn' | 'critical';
}

function MetricTile({ label, sublabel, value, tone = 'neutral' }: MetricTileProps) {
  const toneClasses: Record<NonNullable<MetricTileProps['tone']>, { box: string; num: string }> = {
    neutral: {
      box: 'border-white/[0.08] bg-[#131620]',
      num: 'text-zinc-100',
    },
    healthy: {
      box: 'border-emerald-500/20 bg-emerald-500/[0.05]',
      num: 'text-emerald-300',
    },
    warn: {
      box: 'border-amber-500/35 bg-amber-500/[0.08]',
      num: 'text-amber-300',
    },
    critical: {
      box: 'border-rose-500/40 bg-rose-500/[0.10]',
      num: 'text-rose-300',
    },
  };

  const styles = toneClasses[tone];

  return (
    <div className={`rounded-xl border px-3 py-2.5 ${styles.box}`} data-metric={sublabel}>
      <div className="text-[11px] font-medium text-zinc-300">{label}</div>
      <div className={`mt-1 font-mono text-xl font-bold tabular-nums ${styles.num}`}>
        {formatMetricCount(value)}
      </div>
      <div className="mt-0.5 truncate font-mono text-[10px] text-zinc-500">{sublabel}</div>
    </div>
  );
}
