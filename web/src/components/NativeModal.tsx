import { useEffect, useId, useRef, type ReactNode } from 'react';
import { X } from 'lucide-react';

interface NativeModalProps {
  open: boolean;
  onClose: () => void;
  title: string;
  subtitle?: string;
  variant?: 'modal' | 'drawer';
  children: ReactNode;
}

/**
 * Accessible native <dialog> modal / slide-over drawer following Modern Web Guidance:
 * - Uses native showModal() (top-layer, inert background, Esc dismiss, focus return)
 * - No redundant role="dialog" / aria-modal
 * - Progressive light-dismiss via closedby="any" + pointer fallback when unsupported
 */
export function NativeModal({
  open,
  onClose,
  title,
  subtitle,
  variant = 'modal',
  children,
}: NativeModalProps) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);
  const titleId = useId();

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;

    if (open) {
      if (!dialog.open) {
        dialog.showModal();
      }
    } else if (dialog.open) {
      dialog.close();
    }
  }, [open]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;

    const handleClose = () => {
      dialog.returnValue = '';
      onClose();
    };

    dialog.addEventListener('close', handleClose);

    // Light-dismiss fallback for browsers without native dialog.closedBy
    let cleanupFallback: (() => void) | undefined;
    if (typeof HTMLDialogElement !== 'undefined' && !('closedBy' in HTMLDialogElement.prototype)) {
      let pressedOutside = false;
      const isOutside = (e: PointerEvent) => {
        const rect = dialog.getBoundingClientRect();
        return (
          e.clientX < rect.left ||
          e.clientX > rect.right ||
          e.clientY < rect.top ||
          e.clientY > rect.bottom
        );
      };
      const onPointerDown = (e: PointerEvent) => {
        pressedOutside = isOutside(e);
      };
      const onPointerUp = (e: PointerEvent) => {
        if (pressedOutside && isOutside(e) && dialog.open) {
          dialog.close();
        }
        pressedOutside = false;
      };
      dialog.addEventListener('pointerdown', onPointerDown);
      dialog.addEventListener('pointerup', onPointerUp);
      cleanupFallback = () => {
        dialog.removeEventListener('pointerdown', onPointerDown);
        dialog.removeEventListener('pointerup', onPointerUp);
      };
    }

    return () => {
      dialog.removeEventListener('close', handleClose);
      cleanupFallback?.();
    };
  }, [onClose]);

  const dialogClass =
    variant === 'drawer'
      ? 'fixed inset-y-0 right-0 left-auto m-0 h-dvh max-h-dvh w-full max-w-xl bg-transparent p-0'
      : 'fixed inset-0 m-auto max-h-[90dvh] w-[min(92vw,460px)] overflow-y-auto bg-transparent p-0';

  const panelClass =
    variant === 'drawer'
      ? 'flex h-full flex-col border-l border-white/10 bg-[#11141e] shadow-studio'
      : 'overflow-hidden rounded-2xl border border-white/10 bg-[#131620] shadow-studio';

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      className={dialogClass}
      {...({ closedby: 'any' } as Record<string, string>)}
    >
      {open ? (
        <div className={panelClass}>
          <div className="flex items-start justify-between gap-4 border-b border-white/[0.08] px-6 py-4">
            <div className="min-w-0">
              <h1 id={titleId} className="truncate text-base font-semibold tracking-tight text-zinc-50">
                {title}
              </h1>
              {subtitle ? <p className="mt-1 text-xs text-zinc-400">{subtitle}</p> : null}
            </div>
            <button
              type="button"
              onClick={() => dialogRef.current?.close()}
              aria-label="關閉視窗"
              className="rounded-lg border border-white/[0.08] bg-white/[0.03] p-1.5 text-zinc-400 transition hover:border-white/20 hover:bg-white/[0.08] hover:text-zinc-100"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
          <div className={variant === 'drawer' ? 'flex-1 overflow-y-auto px-6 py-5' : 'px-6 py-5'}>
            {children}
          </div>
        </div>
      ) : null}
    </dialog>
  );
}
