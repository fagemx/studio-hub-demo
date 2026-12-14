import { useCallback, useEffect, useRef, useState } from 'react';
import { AssetVault } from './components/AssetVault';
import { AuthGateCard, AuthModal } from './components/AuthModal';
import { BillingBridge } from './components/BillingBridge';
import { OpsHealthDrawer } from './components/OpsHealthDrawer';
import { OrderCreateDrawer } from './components/OrderCreateDrawer';
import { OrdersWorkbench } from './components/OrdersWorkbench';
import { ProjectStudio } from './components/ProjectStudio';
import { Sidebar } from './components/Sidebar';
import { StudioLibrary } from './components/StudioLibrary';
import { TemplateWall } from './components/TemplateWall';
import { ToastHost } from './components/ToastHost';
import { useStudioEvents } from './hooks/useStudioEvents';
import { ApiError, api, clearCsrfToken, formatApiError, getCsrfToken } from './lib/api';
import { clearAdminOpsToken } from './lib/opsApi';
import { formatEventLabel } from './lib/format';
import type {
  OrderDetail,
  Principal,
  RealtimeEvent,
  StudioCategory,
  StudioLine,
  Template,
  ToastItem,
  User,
  Wallet,
  WebLoginResult,
  Workspace,
  WorkspaceTab,
} from './lib/types';

export function App() {
  const [activeTab, setActiveTab] = useState<WorkspaceTab>('templates');
  const [selectedCategory, setSelectedCategory] = useState<StudioCategory>('');

  // Auth & wallet state
  const [authChecked, setAuthChecked] = useState(false);
  const [principal, setPrincipal] = useState<Principal | null>(null);
  const [user, setUser] = useState<User | null>(null);
  const [workspace, setWorkspace] = useState<Workspace | null>(null);
  const [wallet, setWallet] = useState<Wallet | null>(null);
  const [hasCsrfToken, setHasCsrfToken] = useState(() => Boolean(getCsrfToken()));
  const [authModalOpen, setAuthModalOpen] = useState(false);
  const [opsHealthOpen, setOpsHealthOpen] = useState(false);
  const [loggingOut, setLoggingOut] = useState(false);
  const logoutPending = useRef(false);
  const authEpoch = useRef(0);
  const meRequest = useRef(0);
  const walletRefresh = useRef({ timer: null as ReturnType<typeof setTimeout> | null, running: false, pending: false, cancelled: false, controller: null as AbortController | null });

  // Template -> Order drawer state
  const [drawerTemplate, setDrawerTemplate] = useState<Template | null>(null);
  const [drawerLine, setDrawerLine] = useState<StudioLine | null>(null);
  const [pendingTemplateAfterAuth, setPendingTemplateAfterAuth] = useState<{
    template: Template;
    line: StudioLine | null;
  } | null>(null);

  // Orders workbench state
  const [selectedOrderId, setSelectedOrderId] = useState<string | null>(null);
  const [activeOrderCount, setActiveOrderCount] = useState(0);

  // Toast notifications
  const [toasts, setToasts] = useState<ToastItem[]>([]);
  const toastTimers = useRef(new Map<string, ReturnType<typeof setTimeout>>());

  const pushToast = useCallback((toast: Omit<ToastItem, 'id'>) => {
    const id = `${Date.now()}-${Math.random().toString(36).slice(2, 7)}`;
    setToasts((prev) => [{ ...toast, id }, ...prev].slice(0, 4));
    const timer = setTimeout(() => {
      toastTimers.current.delete(id);
      setToasts((prev) => prev.filter((t) => t.id !== id));
    }, 5200);
    toastTimers.current.set(id, timer);
    while (toastTimers.current.size > 4) {
      const oldest = toastTimers.current.keys().next().value!;
      clearTimeout(toastTimers.current.get(oldest));
      toastTimers.current.delete(oldest);
    }
  }, []);

  const dismissToast = useCallback((id: string) => {
    clearTimeout(toastTimers.current.get(id));
    toastTimers.current.delete(id);
    setToasts((prev) => prev.filter((t) => t.id !== id));
  }, []);

  const refreshMe = useCallback(async (signal?: AbortSignal) => {
    const epoch = authEpoch.current;
    const request = ++meRequest.current;
    try {
      const me = await api.getMe(signal);
      if (signal?.aborted || epoch !== authEpoch.current || request !== meRequest.current || logoutPending.current) return;
      setPrincipal(me.principal);
      setWallet(me.wallet);
      setHasCsrfToken(Boolean(getCsrfToken()));
    } catch (err) {
      if (signal?.aborted || (err as Error).name === 'AbortError' || epoch !== authEpoch.current || request !== meRequest.current || logoutPending.current) return;
      if (err instanceof ApiError && err.isUnauthorized) {
        clearCsrfToken();
        setHasCsrfToken(false);
        setPrincipal(null);
        setWallet(null);
      }
    } finally {
      if (!signal?.aborted && epoch === authEpoch.current && request === meRequest.current) setAuthChecked(true);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void refreshMe(controller.signal);
    return () => controller.abort();
  }, [refreshMe]);

  useEffect(() => {
    walletRefresh.current.cancelled = false;
    return () => {
      meRequest.current++;
      walletRefresh.current.cancelled = true;
      if (walletRefresh.current.timer) clearTimeout(walletRefresh.current.timer);
      walletRefresh.current.controller?.abort();
      for (const timer of toastTimers.current.values()) clearTimeout(timer);
      toastTimers.current.clear();
    };
  }, []);

  const scheduleWalletRefresh = useCallback(() => {
    const state = walletRefresh.current;
    const schedule = () => {
      if (state.cancelled) return;
      state.pending = true;
      if (state.timer || state.running) return;
      state.timer = setTimeout(async () => {
        state.timer = null;
        if (state.cancelled) return;
        state.running = true;
        state.pending = false;
        state.controller = new AbortController();
        await refreshMe(state.controller.signal);
        state.running = false;
        if (state.pending) schedule();
      }, 250);
    };
    schedule();
  }, [refreshMe]);

  const clearSession = useCallback(() => {
    authEpoch.current++;
    meRequest.current++;
    walletRefresh.current.cancelled = true;
    if (walletRefresh.current.timer) clearTimeout(walletRefresh.current.timer);
    walletRefresh.current.controller?.abort();
    walletRefresh.current = { timer: null, running: false, pending: false, cancelled: false, controller: null };
    clearCsrfToken();
    clearAdminOpsToken();
    setOpsHealthOpen(false);
    setHasCsrfToken(false);
    setPrincipal(null);
    setUser(null);
    setWorkspace(null);
    setWallet(null);
    setSelectedOrderId(null);
    setActiveOrderCount(0);
    setDrawerTemplate(null);
    setDrawerLine(null);
    setPendingTemplateAfterAuth(null);
    for (const timer of toastTimers.current.values()) clearTimeout(timer);
    toastTimers.current.clear();
    setToasts([]);
    setAuthChecked(true);
  }, []);

  const handleRealtimeEvent = useCallback(
    (ev: RealtimeEvent) => {
      if (
        ev.type === 'order.preview_ready' ||
        ev.type === 'order.completed' ||
        ev.type === 'project.take_ready' ||
        ev.type === 'project.compose_ready'
      ) {
        pushToast({
          kind: 'success',
          title: formatEventLabel(ev.type),
          detail: ev.message,
        });
        scheduleWalletRefresh();
      } else if (ev.type === 'job.failed' || ev.type === 'project.job_failed') {
        pushToast({
          kind: 'error',
          title: '作業執行失敗',
          detail: ev.message || '系統已自動檢查退款與重試狀態。',
        });
        scheduleWalletRefresh();
      }
    },
    [pushToast, scheduleWalletRefresh],
  );

  const sse = useStudioEvents({
    enabled: Boolean(principal),
    sessionKey: principal?.token_id,
    onEvent: handleRealtimeEvent,
    onSessionInvalid: clearSession,
  });

  const handleAuthSuccess = useCallback(
    (res: WebLoginResult) => {
      authEpoch.current++;
      setUser(res.user);
      setWorkspace(res.workspace);
      setHasCsrfToken(Boolean(res.csrf_token));
      void refreshMe();
      pushToast({
        kind: 'success',
        title: `歡迎回到 ${res.workspace.name}`,
        detail: '已建立 HttpOnly 工作階段並於記憶體載入 X-CSRF-Token。',
      });
      if (pendingTemplateAfterAuth) {
        setDrawerTemplate(pendingTemplateAfterAuth.template);
        setDrawerLine(pendingTemplateAfterAuth.line);
        setPendingTemplateAfterAuth(null);
      }
    },
    [pendingTemplateAfterAuth, pushToast, refreshMe],
  );

  const handleLogout = useCallback(async () => {
    if (logoutPending.current) return;
    logoutPending.current = true;
    setLoggingOut(true);
    meRequest.current++;
    try {
      await api.logout();
      clearSession();
      pushToast({ kind: 'info', title: '已登出工作階段' });
    } catch (err) {
      pushToast({ kind: 'error', title: '無法確認登出，請重試', detail: formatApiError(err) });
    } finally {
      logoutPending.current = false;
      setLoggingOut(false);
    }
  }, [pushToast, clearSession]);

  const handleApplyTemplate = useCallback(
    (template: Template, line: StudioLine | null) => {
      if (!principal) {
        setPendingTemplateAfterAuth({ template, line });
        setAuthModalOpen(true);
        pushToast({
          kind: 'info',
          title: '請先登入工作室',
          detail: '登入後將自動為你開啟「套用同款」開單抽屜。',
        });
        return;
      }
      setDrawerTemplate(template);
      setDrawerLine(line);
    },
    [principal, pushToast],
  );

  const handleOrderCreated = useCallback(
    (detail: OrderDetail) => {
      setSelectedOrderId(detail.order.id);
      setActiveTab('orders');
      pushToast({
        kind: 'success',
        title: `草稿訂單「${detail.order.title}」已建立`,
        detail: '可立即點擊「免費預演（0 點）」查看毛片並鎖定報價。',
      });
    },
    [pushToast],
  );

  const handleRequireReauth = useCallback(() => {
    setHasCsrfToken(false);
    setAuthModalOpen(true);
  }, []);

  return (
    <div className="studio-grid-bg flex min-h-dvh flex-col bg-[#0b0d12] text-zinc-100 lg:flex-row">
      <Sidebar
        activeTab={activeTab}
        selectedCategory={selectedCategory}
        onSelectTab={setActiveTab}
        onSelectCategory={setSelectedCategory}
        principal={principal}
        user={user}
        workspace={workspace}
        wallet={wallet}
        hasCsrfToken={hasCsrfToken}
        activeOrderCount={activeOrderCount}
        onOpenAuth={() => setAuthModalOpen(true)}
        onLogout={handleLogout}
        loggingOut={loggingOut}
        onRefreshWallet={() => void refreshMe()}
        onOpenOpsHealth={() => setOpsHealthOpen(true)}
      />

      <main className="min-w-0 flex-1 overflow-y-auto px-4 py-6 sm:px-6 lg:px-8">
        <div className="mx-auto max-w-7xl">
          {activeTab === 'projects' ? (
            principal ? (
              <ProjectStudio
                sseEvents={sse.events}
                onToast={pushToast}
                onRequireReauth={handleRequireReauth}
              />
            ) : authChecked ? (
              <AuthGateCard
                title="登入以開啟「專案工作室與來源調度剪輯台」"
                description="管理研究筆記、廣告文案、劇本與大綱，逐鏡混用內建字卡、本機聲音、RunningHub 與即夢，並一鍵 0 點合片。"
                onSuccess={handleAuthSuccess}
              />
            ) : null
          ) : null}

          {activeTab === 'library' ? (
            principal ? (
              <StudioLibrary onToast={pushToast} onRequireReauth={handleRequireReauth} />
            ) : authChecked ? (
              <AuthGateCard
                title="登入以管理「角色庫・聲音庫・梗與手法庫」"
                description="建立跨專案複用的角色定裝、本機配音聲紋與爆款梗卡，自動寫入每一條 Take 的來源配方。"
                onSuccess={handleAuthSuccess}
              />
            ) : null
          ) : null}

          {activeTab === 'templates' ? (
            <TemplateWall
              selectedCategory={selectedCategory}
              onSelectCategory={setSelectedCategory}
              onApplyTemplate={handleApplyTemplate}
            />
          ) : null}

          {activeTab === 'orders' ? (
            principal ? (
              <OrdersWorkbench
                selectedOrderId={selectedOrderId}
                onSelectOrderId={setSelectedOrderId}
                sseStatus={sse.status}
                sseEvents={sse.events}
                onClearSseEvents={sse.clearEvents}
                onWalletUpdated={setWallet}
                onOrdersCountChange={setActiveOrderCount}
                onToast={pushToast}
                onRequireReauth={handleRequireReauth}
              />
            ) : authChecked ? (
              <AuthGateCard
                title="登入以開啟「我的訂單與即時創作台」"
                description="查看免費預演毛片、即時 SSE 算圖進度，並透過網頁專屬安全閘門確認扣點製作。"
                onSuccess={handleAuthSuccess}
              />
            ) : null
          ) : null}

          {activeTab === 'assets' ? (
            principal ? (
              <AssetVault onToast={pushToast} onRequireReauth={handleRequireReauth} />
            ) : authChecked ? (
              <AuthGateCard
                title="登入以管理工作空間素材資產庫"
                description="上傳去背商品圖、角色主體與聲紋素材，享受 SHA-256 秒傳去重與租戶隔離保存。"
                onSuccess={handleAuthSuccess}
              />
            ) : null
          ) : null}

          {activeTab === 'billing' ? (
            principal ? (
              <BillingBridge
                wallet={wallet}
                onWalletUpdated={setWallet}
                onToast={pushToast}
                onRequireReauth={handleRequireReauth}
              />
            ) : authChecked ? (
              <AuthGateCard
                title="登入以檢視點數錢包與 MCP 橋接"
                description="檢視不可變點數帳本、兌換預付儲值碼，並核發唯讀非扣點型本地 Codex / MCP 橋接 Token。"
                onSuccess={handleAuthSuccess}
              />
            ) : null
          ) : null}
        </div>
      </main>

      <OrderCreateDrawer
        template={drawerTemplate}
        line={drawerLine}
        open={drawerTemplate !== null}
        onClose={() => {
          setDrawerTemplate(null);
          setDrawerLine(null);
        }}
        onCreated={handleOrderCreated}
      />

      <AuthModal
        open={authModalOpen}
        onClose={() => setAuthModalOpen(false)}
        onSuccess={handleAuthSuccess}
      />

      <OpsHealthDrawer open={opsHealthOpen} onClose={() => setOpsHealthOpen(false)} />

      <ToastHost toasts={toasts} onDismiss={dismissToast} />
    </div>
  );
}

export default App;
