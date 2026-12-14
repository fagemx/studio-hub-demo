import { useState, type FormEvent } from 'react';
import { Lock, Mail, ShieldCheck, Sparkles, User as UserIcon, Building2 } from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import type { WebLoginResult } from '../lib/types';
import { NativeModal } from './NativeModal';

interface AuthFormProps {
  onSuccess: (loginRes: WebLoginResult) => void;
  defaultMode?: 'login' | 'register';
}

export function AuthForm({ onSuccess, defaultMode = 'login' }: AuthFormProps) {
  const [mode, setMode] = useState<'login' | 'register'>(defaultMode);
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [workspaceName, setWorkspaceName] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setError(null);
    setSubmitting(true);
    try {
      if (mode === 'register') {
        await api.register({
          email: email.trim(),
          password,
          display_name: displayName.trim() || undefined,
          workspace_name: workspaceName.trim() || undefined,
        });
      }
      const loginRes = await api.login({ email: email.trim(), password });
      onSuccess(loginRes);
    } catch (err) {
      setError(formatApiError(err));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="space-y-5">
      {/* Mode switcher */}
      <div className="grid grid-cols-2 rounded-xl border border-white/[0.08] bg-[#0b0d12] p-1">
        <button
          type="button"
          onClick={() => {
            setMode('login');
            setError(null);
          }}
          className={`rounded-lg py-2 text-xs font-semibold transition ${
            mode === 'login' ? 'bg-[#191d2b] text-white shadow' : 'text-zinc-400 hover:text-zinc-200'
          }`}
        >
          登入工作室
        </button>
        <button
          type="button"
          onClick={() => {
            setMode('register');
            setError(null);
          }}
          className={`rounded-lg py-2 text-xs font-semibold transition ${
            mode === 'register' ? 'bg-[#191d2b] text-white shadow' : 'text-zinc-400 hover:text-zinc-200'
          }`}
        >
          建立新工作空間
        </button>
      </div>

      <form onSubmit={handleSubmit} className="space-y-3.5">
        <div>
          <label htmlFor="auth-email" className="mb-1.5 block text-xs font-medium text-zinc-300">
            電子郵件
          </label>
          <div className="relative">
            <Mail className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
            <input
              id="auth-email"
              type="email"
              required
              autoComplete="email"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="creator@studio.local"
              className="w-full rounded-xl border border-white/10 bg-[#0b0d12] py-2.5 pl-9 pr-3 text-sm text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
            />
          </div>
        </div>

        <div>
          <label htmlFor="auth-password" className="mb-1.5 block text-xs font-medium text-zinc-300">
            密碼（至少 8 碼）
          </label>
          <div className="relative">
            <Lock className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
            <input
              id="auth-password"
              type="password"
              required
              minLength={8}
              autoComplete={mode === 'login' ? 'current-password' : 'new-password'}
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder="••••••••"
              className="w-full rounded-xl border border-white/10 bg-[#0b0d12] py-2.5 pl-9 pr-3 text-sm text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
            />
          </div>
        </div>

        {mode === 'register' ? (
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label htmlFor="auth-display-name" className="mb-1.5 block text-xs font-medium text-zinc-300">
                創作者暱稱（選填）
              </label>
              <div className="relative">
                <UserIcon className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
                <input
                  id="auth-display-name"
                  type="text"
                  value={displayName}
                  onChange={(e) => setDisplayName(e.target.value)}
                  placeholder="Alex 導演"
                  className="w-full rounded-xl border border-white/10 bg-[#0b0d12] py-2.5 pl-9 pr-3 text-sm text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
                />
              </div>
            </div>
            <div>
              <label htmlFor="auth-workspace-name" className="mb-1.5 block text-xs font-medium text-zinc-300">
                工作空間名稱（選填）
              </label>
              <div className="relative">
                <Building2 className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
                <input
                  id="auth-workspace-name"
                  type="text"
                  value={workspaceName}
                  onChange={(e) => setWorkspaceName(e.target.value)}
                  placeholder="極光創作室"
                  className="w-full rounded-xl border border-white/10 bg-[#0b0d12] py-2.5 pl-9 pr-3 text-sm text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
                />
              </div>
            </div>
          </div>
        ) : null}

        {error ? (
          <div
            role="alert"
            className="rounded-xl border border-rose-500/35 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-200"
          >
            {error}
          </div>
        ) : null}

        <button
          type="submit"
          disabled={submitting}
          className="flex w-full items-center justify-center gap-2 rounded-xl bg-emerald-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400 disabled:cursor-not-allowed disabled:opacity-60"
        >
          <Sparkles className="h-4 w-4" aria-hidden="true" />
          {submitting
            ? mode === 'login'
              ? '驗證工作階段中...'
              : '建立工作空間並登入...'
            : mode === 'login'
              ? '登入並取得網頁安全憑證'
              : '註冊並立即進入工作室'}
        </button>
      </form>

      <div className="flex items-start gap-2 rounded-xl border border-white/[0.07] bg-white/[0.02] p-3 text-[11px] leading-relaxed text-zinc-400">
        <ShieldCheck className="mt-0.5 h-4 w-4 shrink-0 text-emerald-400" aria-hidden="true" />
        <span>
          登入後會透過 HttpOnly <code className="font-mono text-zinc-300">studio_session</code> Cookie 與記憶體級{' '}
          <code className="font-mono text-zinc-300">X-CSRF-Token</code> 保護所有扣點與資產寫入請求。
        </span>
      </div>
    </div>
  );
}

interface AuthModalProps {
  open: boolean;
  onClose: () => void;
  onSuccess: (loginRes: WebLoginResult) => void;
}

export function AuthModal({ open, onClose, onSuccess }: AuthModalProps) {
  return (
    <NativeModal
      open={open}
      onClose={onClose}
      title="進入 Studio Hub 創作工作台"
      subtitle="使用網頁工作階段（Web Session + CSRF）進行免費預演、資產秒傳與安全扣點確認"
      variant="modal"
    >
      <AuthForm
        onSuccess={(res) => {
          onSuccess(res);
          onClose();
        }}
      />
    </NativeModal>
  );
}

interface AuthGateCardProps {
  title: string;
  description: string;
  onSuccess: (loginRes: WebLoginResult) => void;
}

export function AuthGateCard({ title, description, onSuccess }: AuthGateCardProps) {
  return (
    <div className="mx-auto my-8 max-w-md rounded-2xl border border-white/[0.09] bg-[#131620] p-6 shadow-studio">
      <div className="mb-5">
        <h2 className="text-lg font-semibold text-white">{title}</h2>
        <p className="mt-1 text-xs leading-relaxed text-zinc-400">{description}</p>
      </div>
      <AuthForm onSuccess={onSuccess} />
    </div>
  );
}
