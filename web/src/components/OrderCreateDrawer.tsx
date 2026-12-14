import { useEffect, useMemo, useState, type FormEvent } from 'react';
import { Code2, Coins, Layers, SlidersHorizontal, Sparkles } from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import { INPUT_FIELD_LABELS, categoryLabel, formatCredits } from '../lib/format';
import type { OrderDetail, StudioLine, Template } from '../lib/types';
import { NativeModal } from './NativeModal';

interface OrderCreateDrawerProps {
  template: Template | null;
  line: StudioLine | null;
  open: boolean;
  onClose: () => void;
  onCreated: (detail: OrderDetail) => void;
}

export function OrderCreateDrawer({
  template,
  line,
  open,
  onClose,
  onCreated,
}: OrderCreateDrawerProps) {
  const [title, setTitle] = useState('');
  const [aspect, setAspect] = useState('9:16');
  const [fields, setFields] = useState<Record<string, string>>({});
  const [jsonMode, setJsonMode] = useState(false);
  const [rawJson, setRawJson] = useState('{}');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const aspectOptions = useMemo(() => {
    const supported = line?.supported_aspects ?? [];
    if (template?.aspect && !supported.includes(template.aspect)) {
      return [template.aspect, ...supported];
    }
    return supported.length > 0 ? supported : ['9:16', '16:9'];
  }, [line, template]);

  const orderedKeys = useMemo(() => {
    const keys = new Set<string>();
    for (const reqKey of line?.input_schema?.required ?? []) {
      keys.add(reqKey);
    }
    for (const defKey of Object.keys(template?.default_inputs ?? {})) {
      keys.add(defKey);
    }
    return Array.from(keys);
  }, [line, template]);

  useEffect(() => {
    if (!template || !open) return;
    setTitle(template.title);
    setAspect(template.aspect || aspectOptions[0] || '9:16');
    const defaults = template.default_inputs ?? {};
    const initialStrings: Record<string, string> = {};
    for (const k of orderedKeys) {
      const val = defaults[k];
      if (val === undefined || val === null) {
        initialStrings[k] = '';
      } else if (typeof val === 'string' || typeof val === 'number' || typeof val === 'boolean') {
        initialStrings[k] = String(val);
      } else {
        initialStrings[k] = JSON.stringify(val);
      }
    }
    setFields(initialStrings);
    setRawJson(JSON.stringify(defaults, null, 2));
    setJsonMode(false);
    setError(null);
  }, [template, open, aspectOptions, orderedKeys]);

  const buildInputsPayload = (): Record<string, unknown> => {
    if (jsonMode) {
      const parsed = JSON.parse(rawJson);
      if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        throw new Error('JSON 參數必須是物件格式 { ... }');
      }
      return parsed as Record<string, unknown>;
    }
    const defaults = template?.default_inputs ?? {};
    const out: Record<string, unknown> = {};
    for (const [k, rawVal] of Object.entries(fields)) {
      const trimmed = rawVal.trim();
      if (k === 'duration_sec' || typeof defaults[k] === 'number') {
        const num = Number(trimmed);
        if (trimmed !== '' && !Number.isNaN(num)) {
          out[k] = num;
        }
      } else if (typeof defaults[k] === 'boolean') {
        out[k] = trimmed === 'true';
      } else if (trimmed !== '') {
        out[k] = rawVal;
      }
    }
    return out;
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!template) return;
    setError(null);
    setSubmitting(true);
    try {
      const inputs = buildInputsPayload();
      const created = await api.createOrder({
        template_slug: template.slug,
        line_slug: template.line_slug,
        title: title.trim() || template.title,
        aspect,
        inputs,
      });
      onCreated(created);
      onClose();
    } catch (err) {
      setError(formatApiError(err));
    } finally {
      setSubmitting(false);
    }
  };

  const requiredSet = new Set(line?.input_schema?.required ?? []);

  return (
    <NativeModal
      open={open && template !== null}
      onClose={onClose}
      title={template ? `套用同款・${template.title}` : '建立創作訂單'}
      subtitle={
        template
          ? `${categoryLabel(template.category)} · ${template.line_slug} · 預估 ${formatCredits(template.estimated_credits)} 點（建立草稿免費）`
          : undefined
      }
      variant="drawer"
    >
      {template ? (
        <form onSubmit={handleSubmit} className="flex h-full flex-col gap-5">
          {/* Summary pill strip */}
          <div className="flex flex-wrap items-center gap-2 rounded-xl border border-white/[0.08] bg-[#0b0d12] p-3 text-xs">
            <span className="inline-flex items-center gap-1 rounded-md border border-white/10 bg-white/[0.04] px-2 py-1 font-mono text-zinc-300">
              <Layers className="h-3 w-3 text-emerald-400" />
              {template.slug}
            </span>
            <span className="inline-flex items-center gap-1 rounded-md border border-amber-500/25 bg-amber-500/10 px-2 py-1 font-medium text-amber-300">
              <Coins className="h-3 w-3" />
              成片預估 {formatCredits(template.estimated_credits)} 點 · 預演 0 點
            </span>
          </div>

          {/* Title */}
          <div>
            <label htmlFor="order-title" className="mb-1.5 block text-xs font-medium text-zinc-300">
              訂單標題
            </label>
            <input
              id="order-title"
              type="text"
              required
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              className="w-full rounded-xl border border-white/10 bg-[#0b0d12] px-3.5 py-2.5 text-sm text-zinc-100 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
            />
          </div>

          {/* Aspect selector */}
          <div>
            <span className="mb-1.5 block text-xs font-medium text-zinc-300">輸出畫面比例</span>
            <div className="flex flex-wrap gap-2">
              {aspectOptions.map((opt) => (
                <button
                  key={opt}
                  type="button"
                  onClick={() => setAspect(opt)}
                  aria-pressed={aspect === opt}
                  className={`rounded-xl border px-3.5 py-2 font-mono text-xs font-semibold transition ${
                    aspect === opt
                      ? 'border-emerald-400/60 bg-emerald-500/15 text-emerald-200'
                      : 'border-white/10 bg-[#0b0d12] text-zinc-400 hover:border-white/20 hover:text-zinc-200'
                  }`}
                >
                  {opt}
                </button>
              ))}
            </div>
          </div>

          {/* Mode switch: Form vs Raw JSON */}
          <div className="flex items-center justify-between border-t border-white/[0.08] pt-4">
            <span className="text-xs font-semibold text-zinc-200">創作輸入參數（已預填範本預設值）</span>
            <button
              type="button"
              onClick={() => {
                if (!jsonMode) {
                  try {
                    setRawJson(JSON.stringify(buildInputsPayload(), null, 2));
                  } catch {
                    // keep previous rawJson
                  }
                }
                setJsonMode((prev) => !prev);
              }}
              className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.03] px-2.5 py-1 text-[11px] text-zinc-300 transition hover:bg-white/[0.08]"
            >
              {jsonMode ? (
                <>
                  <SlidersHorizontal className="h-3 w-3 text-emerald-400" />
                  切換表單模式
                </>
              ) : (
                <>
                  <Code2 className="h-3 w-3 text-amber-400" />
                  JSON 進階編輯
                </>
              )}
            </button>
          </div>

          {jsonMode ? (
            <div>
              <label htmlFor="order-json-inputs" className="sr-only">
                JSON 參數
              </label>
              <textarea
                id="order-json-inputs"
                rows={8}
                value={rawJson}
                onChange={(e) => setRawJson(e.target.value)}
                className="w-full rounded-xl border border-white/10 bg-[#0b0d12] p-3 font-mono text-xs text-emerald-200 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
              />
            </div>
          ) : (
            <div className="space-y-3.5">
              {orderedKeys.map((key) => {
                const meta = INPUT_FIELD_LABELS[key];
                const isRequired = requiredSet.has(key);
                const val = fields[key] ?? '';
                const inputId = `order-field-${key}`;
                return (
                  <div key={key}>
                    <label htmlFor={inputId} className="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-zinc-300">
                      <span>{meta?.label ?? key}</span>
                      {isRequired ? <span className="text-rose-400">*</span> : null}
                      <span className="font-mono text-[10px] text-zinc-500">({key})</span>
                    </label>
                    {meta?.multiline ? (
                      <textarea
                        id={inputId}
                        rows={3}
                        required={isRequired}
                        value={val}
                        placeholder={meta.placeholder}
                        onChange={(e) => setFields((prev) => ({ ...prev, [key]: e.target.value }))}
                        className="w-full rounded-xl border border-white/10 bg-[#0b0d12] px-3.5 py-2.5 text-sm text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
                      />
                    ) : (
                      <input
                        id={inputId}
                        type={key === 'duration_sec' ? 'number' : 'text'}
                        min={key === 'duration_sec' ? 5 : undefined}
                        max={key === 'duration_sec' ? 600 : undefined}
                        required={isRequired}
                        value={val}
                        placeholder={meta?.placeholder ?? `輸入 ${key}`}
                        onChange={(e) => setFields((prev) => ({ ...prev, [key]: e.target.value }))}
                        className="w-full rounded-xl border border-white/10 bg-[#0b0d12] px-3.5 py-2.5 text-sm text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none focus:ring-2 focus:ring-emerald-500/20"
                      />
                    )}
                  </div>
                );
              })}
            </div>
          )}

          {error ? (
            <div
              role="alert"
              className="rounded-xl border border-rose-500/35 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-200"
            >
              {error}
            </div>
          ) : null}

          <div className="mt-auto flex items-center justify-end gap-3 border-t border-white/[0.08] pt-4">
            <button
              type="button"
              onClick={onClose}
              className="rounded-xl border border-white/10 bg-white/[0.03] px-4 py-2.5 text-xs font-medium text-zinc-300 transition hover:bg-white/[0.08]"
            >
              取消
            </button>
            <button
              type="submit"
              disabled={submitting}
              className="inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-5 py-2.5 text-xs font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400 disabled:opacity-60"
            >
              <Sparkles className="h-4 w-4" aria-hidden="true" />
              {submitting ? '建立草稿訂單中...' : '建立草稿訂單並進入創作台'}
            </button>
          </div>
        </form>
      ) : null}
    </NativeModal>
  );
}
