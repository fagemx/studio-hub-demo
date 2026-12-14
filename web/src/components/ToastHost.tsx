import { AlertCircle, AlertTriangle, CheckCircle2, Info, X } from 'lucide-react';
import type { ToastItem } from '../lib/types';

interface ToastHostProps {
  toasts: ToastItem[];
  onDismiss: (id: string) => void;
}

const STYLE_MAP: Record<ToastItem['kind'], { border: string; iconClass: string; Icon: typeof Info }> = {
  success: {
    border: 'border-emerald-500/35 bg-[#11191a]/95',
    iconClass: 'text-emerald-400',
    Icon: CheckCircle2,
  },
  info: {
    border: 'border-sky-500/35 bg-[#111622]/95',
    iconClass: 'text-sky-400',
    Icon: Info,
  },
  warning: {
    border: 'border-amber-500/35 bg-[#1b1710]/95',
    iconClass: 'text-amber-400',
    Icon: AlertTriangle,
  },
  error: {
    border: 'border-rose-500/40 bg-[#1c1116]/95',
    iconClass: 'text-rose-400',
    Icon: AlertCircle,
  },
};

export function ToastHost({ toasts, onDismiss }: ToastHostProps) {
  if (toasts.length === 0) return null;

  return (
    <div
      aria-live="polite"
      className="pointer-events-none fixed bottom-5 right-5 z-50 flex w-full max-w-sm flex-col gap-2.5"
    >
      {toasts.map((toast) => {
        const { border, iconClass, Icon } = STYLE_MAP[toast.kind];
        return (
          <div
            key={toast.id}
            role="status"
            className={`pointer-events-auto flex items-start gap-3 rounded-xl border px-4 py-3 shadow-studio backdrop-blur-md ${border}`}
          >
            <Icon className={`mt-0.5 h-4 w-4 shrink-0 ${iconClass}`} aria-hidden="true" />
            <div className="min-w-0 flex-1">
              <p className="text-sm font-medium text-zinc-100">{toast.title}</p>
              {toast.detail ? <p className="mt-0.5 text-xs text-zinc-400">{toast.detail}</p> : null}
            </div>
            <button
              type="button"
              onClick={() => onDismiss(toast.id)}
              aria-label="關閉通知"
              className="rounded-md p-1 text-zinc-400 transition hover:bg-white/10 hover:text-zinc-100"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        );
      })}
    </div>
  );
}
