import {
  Activity,
  Clapperboard,
  Coins,
  Film,
  Flame,
  FolderKanban,
  KeyRound,
  Layers,
  LayoutGrid,
  LogIn,
  LogOut,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  ShoppingBag,
  Sparkles,
  Tv,
  Users,
  Wallet as WalletIcon,
} from 'lucide-react';
import { STUDIO_CATEGORIES, formatCredits } from '../lib/format';
import type { Principal, StudioCategory, User, Wallet, Workspace, WorkspaceTab } from '../lib/types';

interface SidebarProps {
  activeTab: WorkspaceTab;
  selectedCategory: StudioCategory;
  onSelectTab: (tab: WorkspaceTab) => void;
  onSelectCategory: (cat: StudioCategory) => void;
  principal: Principal | null;
  user: User | null;
  workspace: Workspace | null;
  wallet: Wallet | null;
  hasCsrfToken: boolean;
  activeOrderCount: number;
  onOpenAuth: () => void;
  onLogout: () => void;
  loggingOut?: boolean;
  onRefreshWallet: () => void;
  onOpenOpsHealth?: () => void;
}

const CATEGORY_ICON: Record<StudioCategory, typeof Sparkles> = {
  '': Sparkles,
  meme: Flame,
  youtube: Tv,
  ecom: ShoppingBag,
  drama: Clapperboard,
};

export function Sidebar({
  activeTab,
  selectedCategory,
  onSelectTab,
  onSelectCategory,
  principal,
  user,
  workspace,
  wallet,
  hasCsrfToken,
  activeOrderCount,
  onOpenAuth,
  onLogout,
  loggingOut = false,
  onRefreshWallet,
  onOpenOpsHealth,
}: SidebarProps) {
  const navItems: { id: WorkspaceTab; label: string; icon: typeof LayoutGrid; badge?: number }[] = [
    { id: 'projects', label: '專案與剪輯台', icon: Layers },
    { id: 'library', label: '角色・聲音・梗庫', icon: Users },
    { id: 'templates', label: '範本牆', icon: LayoutGrid },
    { id: 'orders', label: '我的訂單', icon: Film, badge: activeOrderCount > 0 ? activeOrderCount : undefined },
    { id: 'assets', label: '素材資產庫', icon: FolderKanban },
    { id: 'billing', label: '點數與 MCP 橋接', icon: KeyRound },
  ];

  return (
    <aside className="flex w-full shrink-0 flex-col border-b border-white/[0.08] bg-[#0e1118]/95 backdrop-blur-xl lg:sticky lg:top-0 lg:h-dvh lg:w-72 lg:self-start lg:overflow-y-auto lg:border-b-0 lg:border-r">
      {/* Brand header */}
      <div className="flex items-center justify-between border-b border-white/[0.07] px-5 py-4">
        <div className="flex items-center gap-3">
          <div className="relative flex h-9 w-9 items-center justify-center rounded-xl bg-gradient-to-br from-emerald-400 via-teal-500 to-cyan-600 text-zinc-950 shadow-glow-emerald">
            <Clapperboard className="h-5 w-5 stroke-[2.2]" aria-hidden="true" />
          </div>
          <div>
            <div className="flex items-center gap-2">
              <span className="text-base font-bold tracking-tight text-white">Studio Hub</span>
              <span className="rounded-full border border-emerald-400/30 bg-emerald-500/10 px-1.5 py-0.5 font-mono text-[10px] font-semibold uppercase tracking-wider text-emerald-300">
                Live
              </span>
            </div>
            <p className="text-[11px] text-zinc-400">多工作室影音即時創作台</p>
          </div>
        </div>
      </div>

      {/* Live wallet balance badge */}
      <div className="px-4 pt-4">
        <div className="rounded-xl border border-white/[0.08] bg-[#131620] p-3.5 shadow-inner">
          <div className="flex items-center justify-between text-xs text-zinc-400">
            <button
              type="button"
              onClick={() => onSelectTab('billing')}
              className="inline-flex items-center gap-1.5 font-medium text-zinc-300 transition hover:text-emerald-300"
            >
              <WalletIcon className="h-3.5 w-3.5 text-emerald-400" />
              工作空間錢包
            </button>
            {principal ? (
              <button
                type="button"
                onClick={onRefreshWallet}
                aria-label="重新整理點數餘額"
                className="rounded-md p-1 text-zinc-500 transition hover:bg-white/[0.06] hover:text-zinc-200"
              >
                <RefreshCw className="h-3 w-3" />
              </button>
            ) : null}
          </div>

          {principal && wallet ? (
            <div className="mt-2.5 grid grid-cols-2 gap-2">
              <div className="rounded-lg border border-emerald-500/20 bg-emerald-500/[0.06] px-2.5 py-2">
                <div className="text-[10px] font-medium text-emerald-300/80">可用點數</div>
                <div className="mt-0.5 flex items-baseline gap-1 font-mono text-lg font-bold tabular-nums text-emerald-300">
                  {formatCredits(wallet.available_credits)}
                  <span className="text-[10px] font-normal text-emerald-400/70">點</span>
                </div>
              </div>
              <div className="rounded-lg border border-amber-500/20 bg-amber-500/[0.06] px-2.5 py-2">
                <div className="text-[10px] font-medium text-amber-300/80">凍結中</div>
                <div className="mt-0.5 flex items-baseline gap-1 font-mono text-lg font-bold tabular-nums text-amber-300">
                  {formatCredits(wallet.frozen_credits)}
                  <span className="text-[10px] font-normal text-amber-400/70">點</span>
                </div>
              </div>
            </div>
          ) : (
            <div className="mt-2.5 flex items-center justify-between rounded-lg border border-dashed border-white/10 bg-white/[0.02] px-3 py-2 text-xs text-zinc-400">
              <span className="inline-flex items-center gap-1.5">
                <Coins className="h-3.5 w-3.5 text-amber-400" />
                登入查看點數餘額
              </span>
              <button
                type="button"
                onClick={onOpenAuth}
                className="font-medium text-emerald-400 hover:text-emerald-300"
              >
                登入
              </button>
            </div>
          )}
        </div>
      </div>

      {/* Scrollable navigation area */}
      <div className="flex-1 overflow-y-auto px-3 py-4">
        {/* Workspace sections */}
        <div className="px-2 text-[11px] font-semibold uppercase tracking-wider text-zinc-500">
          工作台導航
        </div>
        <nav aria-label="工作台主導航" className="mt-2 space-y-1">
          {navItems.map((item) => {
            const Icon = item.icon;
            const isActive = activeTab === item.id;
            return (
              <button
                key={item.id}
                type="button"
                onClick={() => onSelectTab(item.id)}
                aria-current={isActive ? 'page' : undefined}
                className={`flex w-full items-center justify-between rounded-xl px-3 py-2.5 text-left text-sm font-medium transition ${
                  isActive
                    ? 'border border-emerald-500/30 bg-emerald-500/10 text-white shadow-sm'
                    : 'border border-transparent text-zinc-400 hover:bg-white/[0.04] hover:text-zinc-100'
                }`}
              >
                <span className="flex items-center gap-2.5">
                  <Icon
                    className={`h-4 w-4 ${isActive ? 'text-emerald-400' : 'text-zinc-500'}`}
                    aria-hidden="true"
                  />
                  {item.label}
                </span>
                {item.badge !== undefined ? (
                  <span className="rounded-full bg-emerald-500/20 px-2 py-0.5 font-mono text-[11px] font-semibold text-emerald-300">
                    {item.badge}
                  </span>
                ) : null}
              </button>
            );
          })}
        </nav>

        {/* Studio category filters */}
        <div className="mt-6 px-2 text-[11px] font-semibold uppercase tracking-wider text-zinc-500">
          工作室分類篩選
        </div>
        <div role="group" aria-label="工作室分類篩選" className="mt-2 space-y-1">
          {STUDIO_CATEGORIES.map((cat) => {
            const Icon = CATEGORY_ICON[cat.id];
            const isSelected = activeTab === 'templates' && selectedCategory === cat.id;
            return (
              <button
                key={cat.id || 'all'}
                type="button"
                onClick={() => {
                  onSelectCategory(cat.id);
                  if (activeTab !== 'templates') {
                    onSelectTab('templates');
                  }
                }}
                aria-pressed={isSelected}
                className={`flex w-full items-center gap-2.5 rounded-xl px-3 py-2 text-left text-sm transition ${
                  isSelected
                    ? 'bg-white/[0.08] font-medium text-white ring-1 ring-white/15'
                    : 'text-zinc-400 hover:bg-white/[0.04] hover:text-zinc-200'
                }`}
              >
                <Icon className={`h-4 w-4 ${isSelected ? cat.accent : 'text-zinc-500'}`} aria-hidden="true" />
                <span>{cat.label}</span>
              </button>
            );
          })}
        </div>
      </div>

      {/* Bottom Auth Bar */}
      <div className="border-t border-white/[0.08] bg-[#0c0f16] p-4">
        {principal ? (
          <div className="space-y-2.5">
            <div className="flex items-start justify-between gap-2">
              <div className="min-w-0">
                <p className="truncate text-sm font-medium text-zinc-100">
                  {user?.display_name ?? workspace?.name ?? '已登入創作者'}
                </p>
                <p className="truncate text-xs text-zinc-400">
                  {user?.email ?? `工作空間 ${principal.workspace_id.slice(0, 8)}`}
                </p>
              </div>
              <button
                type="button"
                onClick={onLogout}
                disabled={loggingOut}
                aria-busy={loggingOut}
                title="登出工作階段"
                aria-label="登出工作階段"
                className="rounded-lg border border-white/[0.08] bg-white/[0.03] p-1.5 text-zinc-400 transition hover:border-rose-500/40 hover:bg-rose-500/10 hover:text-rose-300"
              >
                <LogOut className="h-3.5 w-3.5" />
              </button>
            </div>

            {hasCsrfToken ? (
              <div className="flex items-center gap-1.5 rounded-lg border border-emerald-500/20 bg-emerald-500/[0.07] px-2.5 py-1.5 text-[11px] text-emerald-300">
                <ShieldCheck className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>網頁扣點憑證與 CSRF 就緒</span>
              </div>
            ) : (
              <button
                type="button"
                onClick={onOpenAuth}
                className="flex w-full items-center gap-1.5 rounded-lg border border-amber-500/30 bg-amber-500/10 px-2.5 py-1.5 text-left text-[11px] text-amber-200 transition hover:bg-amber-500/20"
              >
                <ShieldAlert className="h-3.5 w-3.5 shrink-0 text-amber-400" aria-hidden="true" />
                <span>點此重新驗證以啟用 CSRF 寫入</span>
              </button>
            )}
          </div>
        ) : (
          <button
            type="button"
            onClick={onOpenAuth}
            className="flex w-full items-center justify-center gap-2 rounded-xl bg-emerald-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400"
          >
            <LogIn className="h-4 w-4" aria-hidden="true" />
            登入 / 註冊工作室
          </button>
        )}

        {onOpenOpsHealth ? (
          <div className="mt-3 border-t border-white/[0.06] pt-2.5">
            <button
              type="button"
              onClick={onOpenOpsHealth}
              className="flex w-full items-center justify-between rounded-lg px-2.5 py-1.5 text-[11px] font-medium text-zinc-500 transition hover:bg-white/[0.04] hover:text-zinc-200 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
            >
              <span className="inline-flex items-center gap-1.5">
                <Activity className="h-3.5 w-3.5 text-zinc-500" aria-hidden="true" />
                Ops Health
              </span>
              <span className="font-mono text-[10px] uppercase tracking-wider text-zinc-600">
                Admin
              </span>
            </button>
          </div>
        ) : null}
      </div>
    </aside>
  );
}
