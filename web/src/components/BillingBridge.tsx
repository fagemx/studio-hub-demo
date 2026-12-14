import { useCallback, useEffect, useState, type FormEvent } from 'react';
import {
  Check,
  Coins,
  Copy,
  Gift,
  KeyRound,
  Lock,
  RefreshCw,
  ShieldAlert,
  Terminal,
  Trash2,
  Wallet as WalletIcon,
} from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import { LEDGER_TYPE_META, formatCredits, formatDateTime } from '../lib/format';
import type { IssuedBridgeToken, LedgerEntry, ToastItem, Wallet } from '../lib/types';

interface BillingBridgeProps {
  wallet: Wallet | null;
  onWalletUpdated: (wallet: Wallet) => void;
  onToast: (toast: Omit<ToastItem, 'id'>) => void;
  onRequireReauth: () => void;
}

export function BillingBridge({
  wallet,
  onWalletUpdated,
  onToast,
  onRequireReauth,
}: BillingBridgeProps) {
  const [entries, setEntries] = useState<LedgerEntry[]>([]);
  const [loading, setLoading] = useState(true);

  // Redeem code state
  const [redeemInput, setRedeemInput] = useState('');
  const [redeeming, setRedeeming] = useState(false);
  const [redeemError, setRedeemError] = useState<string | null>(null);

  // Bridge MCP token state
  const [tokenLabel, setTokenLabel] = useState('Codex / Claude 本地橋接');
  const [issuing, setIssuing] = useState(false);
  const [issuedTokens, setIssuedTokens] = useState<IssuedBridgeToken[]>([]);
  const [copiedId, setCopiedId] = useState<string | null>(null);

  const loadWalletLedger = useCallback(async () => {
    setLoading(true);
    try {
      const res = await api.getWallet(50);
      onWalletUpdated(res.wallet);
      setEntries(res.entries ?? []);
    } catch (err) {
      onToast({ kind: 'error', title: '載入點數帳本失敗', detail: formatApiError(err) });
    } finally {
      setLoading(false);
    }
  }, [onToast, onWalletUpdated]);

  useEffect(() => {
    void loadWalletLedger();
  }, [loadWalletLedger]);

  const handleRedeem = async (e: FormEvent) => {
    e.preventDefault();
    const code = redeemInput.trim();
    if (!code) return;
    setRedeemError(null);
    setRedeeming(true);
    try {
      const res = await api.redeemCode(code);
      onWalletUpdated(res.wallet);
      setRedeemInput('');
      onToast({
        kind: 'success',
        title: res.replayed ? '此兌換碼已入帳（冪等重播）' : '儲值碼兌換成功',
        detail: `入帳 +${formatCredits(res.entry.credits_delta)} 點，目前可用 ${formatCredits(res.wallet.available_credits)} 點。`,
      });
      await loadWalletLedger();
    } catch (err) {
      const msg = formatApiError(err);
      setRedeemError(msg);
      if ((err as { isCsrfInvalid?: boolean })?.isCsrfInvalid) {
        onRequireReauth();
      }
    } finally {
      setRedeeming(false);
    }
  };

  const handleIssueBridgeToken = async (e: FormEvent) => {
    e.preventDefault();
    setIssuing(true);
    try {
      const issued = await api.issueBridgeToken(tokenLabel.trim() || 'studio-bridge');
      setIssuedTokens((prev) => [issued, ...prev]);
      onToast({
        kind: 'success',
        title: '已核發一次性本地 Codex / MCP 橋接 Token',
        detail: '請立即複製並保存；此 Token 僅顯示一次，且永遠無法繞過網頁扣點確認。',
      });
    } catch (err) {
      const msg = formatApiError(err);
      onToast({ kind: 'error', title: '無法核發橋接 Token', detail: msg });
      if ((err as { isCsrfInvalid?: boolean })?.isCsrfInvalid) {
        onRequireReauth();
      }
    } finally {
      setIssuing(false);
    }
  };

  const handleRevoke = async (tokenId: string) => {
    try {
      await api.revokeToken(tokenId);
      setIssuedTokens((prev) => prev.filter((t) => t.token_id !== tokenId));
      onToast({ kind: 'info', title: '已即時撤銷該橋接 Token' });
    } catch (err) {
      onToast({ kind: 'error', title: '撤銷 Token 失敗', detail: formatApiError(err) });
    }
  };

  const copyText = async (text: string, id: string, label: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopiedId(id);
      setTimeout(() => setCopiedId((cur) => (cur === id ? null : cur)), 1800);
      onToast({ kind: 'info', title: `已複製${label}` });
    } catch {
      onToast({ kind: 'warning', title: `無法自動複製${label}，請手動選取` });
    }
  };

  return (
    <section aria-labelledby="billing-bridge-heading" className="space-y-6">
      {/* Header + Live Wallet Metric Cards */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <div className="rounded-2xl border border-emerald-500/25 bg-gradient-to-br from-emerald-500/[0.10] via-[#131620] to-[#131620] p-5 shadow-studio">
          <div className="flex items-center justify-between text-xs text-emerald-300/80">
            <span className="inline-flex items-center gap-1.5 font-medium">
              <WalletIcon className="h-4 w-4 text-emerald-400" />
              可用點數（Available）
            </span>
            <button
              type="button"
              onClick={() => void loadWalletLedger()}
              aria-label="重新整理帳本"
              className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-zinc-100"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
            </button>
          </div>
          <div className="mt-3 flex items-baseline gap-2 font-mono text-3xl font-bold tabular-nums text-emerald-300">
            {formatCredits(wallet?.available_credits ?? 0)}
            <span className="text-sm font-normal text-emerald-400/70">點</span>
          </div>
          <p className="mt-2 text-[11px] text-zinc-400">可用於網頁工作台確認正式成片製作</p>
        </div>

        <div className="rounded-2xl border border-amber-500/25 bg-gradient-to-br from-amber-500/[0.09] via-[#131620] to-[#131620] p-5 shadow-studio">
          <div className="flex items-center gap-1.5 text-xs font-medium text-amber-300/85">
            <Lock className="h-4 w-4 text-amber-400" />
            凍結中點數（Frozen）
          </div>
          <div className="mt-3 flex items-baseline gap-2 font-mono text-3xl font-bold tabular-nums text-amber-300">
            {formatCredits(wallet?.frozen_credits ?? 0)}
            <span className="text-sm font-normal text-amber-400/70">點</span>
          </div>
          <p className="mt-2 text-[11px] text-zinc-400">
            進行中正式算圖的預扣金額；失敗自動全額退回可用餘額
          </p>
        </div>

        {/* Redeem Code Form */}
        <form
          onSubmit={handleRedeem}
          className="flex flex-col justify-between rounded-2xl border border-white/[0.08] bg-[#131620] p-5 shadow-studio"
        >
          <div>
            <div className="flex items-center gap-1.5 text-xs font-semibold text-zinc-200">
              <Gift className="h-4 w-4 text-emerald-400" />
              兌換預付點數碼（Prepaid Redeem）
            </div>
            <div className="mt-3 flex flex-wrap gap-2">
              <label htmlFor="redeem-code-input" className="sr-only">
                儲值兌換碼
              </label>
              <input
                id="redeem-code-input"
                type="text"
                required
                value={redeemInput}
                onChange={(e) => setRedeemInput(e.target.value)}
                placeholder="例：STUDIO2026"
                className="min-w-[140px] flex-1 rounded-xl border border-white/10 bg-[#0b0d12] px-3 py-2 font-mono text-xs uppercase text-zinc-100 placeholder:normal-case placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
              />
              <button
                type="submit"
                disabled={redeeming}
                className="shrink-0 rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-60"
              >
                {redeeming ? '兌換中...' : '兌換點數'}
              </button>
            </div>
            {redeemError ? <p className="mt-2 text-[11px] text-rose-300">{redeemError}</p> : null}
          </div>
          <p className="mt-3 text-[11px] text-zinc-500">所有入帳皆寫入不可竄改的 Append-Only 帳本流水</p>
        </form>
      </div>

      {/* Codex / MCP Bridge Token Issuance */}
      <div className="rounded-2xl border border-white/[0.08] bg-[#131620] p-6 shadow-studio">
        <div className="flex flex-col gap-4 lg:flex-row lg:items-end lg:justify-between">
          <div>
            <div className="inline-flex items-center gap-1.5 rounded-full border border-amber-400/35 bg-amber-500/10 px-3 py-1 text-[11px] font-medium text-amber-200">
              <ShieldAlert className="h-3.5 w-3.5 text-amber-400" />
              硬隔離安全原則：此 Token 無法繞過網頁扣點確認
            </div>
            <h1 id="billing-bridge-heading" className="mt-3 text-xl font-bold tracking-tight text-white">
              本地 Codex / MCP 橋接憑證
            </h1>
            <p className="mt-1 max-w-2xl text-xs leading-relaxed text-zinc-400">
              核發 <code className="font-mono text-zinc-300">bridge_mcp</code> 權杖供本機{' '}
              <code className="font-mono text-zinc-300">studio-bridge</code> 存取白名單素材、自動建單與免費預演。資料庫與 API 雙層鎖死{' '}
              <code className="font-mono text-amber-300">spend_allowed: false</code>，任何扣點必須回到本網頁工作台由你親手確認。
            </p>
          </div>

          <form onSubmit={handleIssueBridgeToken} className="flex flex-wrap items-center gap-2">
            <label htmlFor="bridge-token-label" className="sr-only">
              橋接裝置標籤
            </label>
            <input
              id="bridge-token-label"
              type="text"
              value={tokenLabel}
              onChange={(e) => setTokenLabel(e.target.value)}
              placeholder="裝置標籤（如：主力工作站）"
              className="w-56 rounded-xl border border-white/10 bg-[#0b0d12] px-3 py-2.5 text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
            />
            <button
              type="submit"
              disabled={issuing}
              className="inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-4 py-2.5 text-xs font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400 disabled:opacity-60"
            >
              <KeyRound className="h-4 w-4" aria-hidden="true" />
              {issuing ? '核發中...' : '產生本地 Codex / MCP 橋接 Token'}
            </button>
          </form>
        </div>

        {/* Newly minted tokens display */}
        {issuedTokens.length > 0 ? (
          <div className="mt-5 space-y-4">
            {issuedTokens.map((tok) => {
              const apiOrigin =
                typeof window !== 'undefined' && window.location.origin.includes('15173')
                  ? 'http://127.0.0.1:18080'
                  : typeof window !== 'undefined'
                    ? window.location.origin
                    : 'http://127.0.0.1:18080';
              const installCmd = `studio-bridge install-codex --api-url ${apiOrigin} --token ${tok.bearer_token}`;
              return (
                <div
                  key={tok.token_id}
                  className="rounded-2xl border border-emerald-500/35 bg-[#0b0d12] p-5"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-sm font-semibold text-white">{tok.label}</span>
                      <span className="rounded-full border border-amber-400/35 bg-amber-500/15 px-2.5 py-0.5 font-mono text-[10px] font-semibold text-amber-200">
                        spend_allowed: false
                      </span>
                      <span className="text-[11px] text-zinc-500">
                        有效至 {formatDateTime(tok.expires_at)}
                      </span>
                    </div>
                    <button
                      type="button"
                      onClick={() => void handleRevoke(tok.token_id)}
                      className="inline-flex items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-[11px] font-medium text-rose-300 transition hover:bg-rose-500/20"
                    >
                      <Trash2 className="h-3 w-3" />
                      立即撤銷
                    </button>
                  </div>

                  {/* Security reminder */}
                  <div className="mt-3 flex items-center gap-2 rounded-xl border border-amber-500/30 bg-amber-500/10 px-3.5 py-2 text-xs text-amber-200">
                    <ShieldAlert className="h-4 w-4 shrink-0 text-amber-400" />
                    <span>
                      安全提醒：此 Token 僅顯示一次且<strong>此 Token 無法繞過網頁扣點確認</strong>。
                    </span>
                  </div>

                  {/* Raw one-time token */}
                  <div className="mt-3">
                    <div className="text-[11px] text-zinc-400">一次性 Bearer Token（`shb_...`）</div>
                    <div className="mt-1 flex items-center gap-2 rounded-xl border border-white/10 bg-[#131620] px-3 py-2">
                      <code className="min-w-0 flex-1 overflow-x-auto font-mono text-xs text-emerald-300">
                        {tok.bearer_token}
                      </code>
                      <button
                        type="button"
                        onClick={() => void copyText(tok.bearer_token, `tok-${tok.token_id}`, '橋接 Token')}
                        className="inline-flex shrink-0 items-center gap-1 rounded-lg border border-white/10 bg-white/[0.05] px-2.5 py-1 text-[11px] text-zinc-200 hover:bg-white/10"
                      >
                        {copiedId === `tok-${tok.token_id}` ? (
                          <Check className="h-3.5 w-3.5 text-emerald-400" />
                        ) : (
                          <Copy className="h-3.5 w-3.5" />
                        )}
                        複製 Token
                      </button>
                    </div>
                  </div>

                  {/* Copyable studio-bridge install-codex snippet */}
                  <div className="mt-3">
                    <div className="inline-flex items-center gap-1.5 text-[11px] text-zinc-400">
                      <Terminal className="h-3.5 w-3.5 text-emerald-400" />
                      本機一鍵安裝至 Codex CLI 指令
                    </div>
                    <div className="mt-1 flex items-center gap-2 rounded-xl border border-white/10 bg-[#131620] px-3 py-2.5">
                      <code className="min-w-0 flex-1 overflow-x-auto font-mono text-xs text-zinc-200">
                        {installCmd}
                      </code>
                      <button
                        type="button"
                        onClick={() => void copyText(installCmd, `cmd-${tok.token_id}`, '安裝指令')}
                        className="inline-flex shrink-0 items-center gap-1 rounded-lg bg-emerald-500/20 px-2.5 py-1 text-[11px] font-medium text-emerald-200 hover:bg-emerald-500/30"
                      >
                        {copiedId === `cmd-${tok.token_id}` ? (
                          <Check className="h-3.5 w-3.5 text-emerald-400" />
                        ) : (
                          <Copy className="h-3.5 w-3.5" />
                        )}
                        複製指令
                      </button>
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
        ) : null}
      </div>

      {/* Append-Only Ledger Table */}
      <div className="overflow-hidden rounded-2xl border border-white/[0.08] bg-[#131620] shadow-studio">
        <div className="flex items-center justify-between border-b border-white/[0.08] px-5 py-4">
          <div className="flex items-center gap-2">
            <Coins className="h-4 w-4 text-amber-400" />
            <h2 className="text-sm font-semibold text-white">不可變點數流水帳本（Append-Only Ledger）</h2>
          </div>
          <span className="font-mono text-xs text-zinc-500">最近 {entries.length} 筆</span>
        </div>

        {entries.length === 0 ? (
          <div className="px-6 py-12 text-center text-xs text-zinc-500">
            尚無點數異動紀錄，可先在上方兌換儲值碼開始製作。
          </div>
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[680px] border-collapse text-left text-xs">
              <thead>
                <tr className="border-b border-white/[0.07] bg-[#0e1118] text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                  <th className="px-5 py-3">時間</th>
                  <th className="px-4 py-3">類型</th>
                  <th className="px-4 py-3 text-right">可用變動</th>
                  <th className="px-4 py-3 text-right">凍結變動</th>
                  <th className="px-4 py-3 text-right">結餘（可用 / 凍結）</th>
                  <th className="px-5 py-3">備註</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/[0.05]">
                {entries.map((entry) => {
                  const meta = LEDGER_TYPE_META[entry.entry_type] ?? {
                    label: entry.entry_type,
                    badgeClass: 'bg-zinc-800 text-zinc-300 border-zinc-700',
                  };
                  return (
                    <tr key={entry.id} className="transition hover:bg-white/[0.02]">
                      <td className="whitespace-nowrap px-5 py-3 font-mono text-zinc-400">
                        {formatDateTime(entry.created_at)}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3">
                        <span
                          className={`inline-flex rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${meta.badgeClass}`}
                        >
                          {meta.label}
                        </span>
                      </td>
                      <td
                        className={`whitespace-nowrap px-4 py-3 text-right font-mono font-semibold tabular-nums ${
                          entry.credits_delta > 0
                            ? 'text-emerald-400'
                            : entry.credits_delta < 0
                              ? 'text-amber-300'
                              : 'text-zinc-500'
                        }`}
                      >
                        {entry.credits_delta > 0 ? `+${formatCredits(entry.credits_delta)}` : formatCredits(entry.credits_delta)}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-right font-mono tabular-nums text-zinc-300">
                        {entry.frozen_delta > 0 ? `+${formatCredits(entry.frozen_delta)}` : formatCredits(entry.frozen_delta)}
                      </td>
                      <td className="whitespace-nowrap px-4 py-3 text-right font-mono tabular-nums text-zinc-200">
                        {formatCredits(entry.available_after)}{' '}
                        <span className="text-zinc-500">/ {formatCredits(entry.frozen_after)}</span>
                      </td>
                      <td className="max-w-xs truncate px-5 py-3 text-zinc-400" title={entry.note}>
                        {entry.note || '—'}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </section>
  );
}
