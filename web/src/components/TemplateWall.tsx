import { useCallback, useEffect, useState } from 'react';
import {
  Clapperboard,
  Coins,
  Cpu,
  Flame,
  RefreshCw,
  ShoppingBag,
  Sparkles,
  Tv,
  Wand2,
} from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import { STUDIO_CATEGORIES, categoryLabel, formatCredits } from '../lib/format';
import type { StudioCategory, StudioLine, Template } from '../lib/types';

interface TemplateWallProps {
  selectedCategory: StudioCategory;
  onSelectCategory: (cat: StudioCategory) => void;
  onApplyTemplate: (template: Template, line: StudioLine | null) => void;
}

const CATEGORY_VISUALS: Record<
  string,
  { gradient: string; badge: string; Icon: typeof Sparkles; glow: string }
> = {
  meme: {
    gradient: 'from-emerald-950/90 via-[#101920] to-[#0b0d12]',
    badge: 'border-emerald-400/35 bg-emerald-500/15 text-emerald-300',
    Icon: Flame,
    glow: 'group-hover:border-emerald-400/40',
  },
  youtube: {
    gradient: 'from-sky-950/90 via-[#101827] to-[#0b0d12]',
    badge: 'border-sky-400/35 bg-sky-500/15 text-sky-300',
    Icon: Tv,
    glow: 'group-hover:border-sky-400/40',
  },
  ecom: {
    gradient: 'from-amber-950/85 via-[#1c1610] to-[#0b0d12]',
    badge: 'border-amber-400/35 bg-amber-500/15 text-amber-300',
    Icon: ShoppingBag,
    glow: 'group-hover:border-amber-400/40',
  },
  drama: {
    gradient: 'from-violet-950/90 via-[#181326] to-[#0b0d12]',
    badge: 'border-violet-400/35 bg-violet-500/15 text-violet-300',
    Icon: Clapperboard,
    glow: 'group-hover:border-violet-400/40',
  },
};

export function TemplateWall({
  selectedCategory,
  onSelectCategory,
  onApplyTemplate,
}: TemplateWallProps) {
  const [lines, setLines] = useState<StudioLine[]>([]);
  const [templates, setTemplates] = useState<Template[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const loadCatalog = useCallback(async (category: StudioCategory, signal?: AbortSignal) => {
    setLoading(true);
    setError(null);
    try {
      const [fetchedLines, fetchedTemplates] = await Promise.all([
        api.listLines(category || undefined, signal),
        api.listTemplates(category || undefined, signal),
      ]);
      setLines(fetchedLines);
      setTemplates(fetchedTemplates);
    } catch (err) {
      if ((err as { name?: string })?.name === 'AbortError') return;
      setError(formatApiError(err));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadCatalog(selectedCategory, controller.signal);
    return () => controller.abort();
  }, [selectedCategory, loadCatalog]);

  const lineBySlug = new Map(lines.map((l) => [l.slug, l]));

  return (
    <section aria-labelledby="template-wall-heading" className="space-y-6">
      {/* Hero header */}
      <div className="relative overflow-hidden rounded-2xl border border-white/[0.08] bg-[#131620] p-6 shadow-studio">
        <div className="pointer-events-none absolute -right-24 -top-24 h-64 w-64 rounded-full bg-emerald-500/10 blur-3xl" />
        <div className="pointer-events-none absolute -bottom-24 right-24 h-56 w-56 rounded-full bg-amber-500/10 blur-3xl" />

        <div className="relative flex flex-col gap-4 md:flex-row md:items-end md:justify-between">
          <div>
            <div className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-3 py-1 text-[11px] font-medium text-emerald-300">
              <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
              先免費預演、確認滿意再於網頁安全扣點
            </div>
            <h1 id="template-wall-heading" className="mt-3 text-2xl font-bold tracking-tight text-white">
              成品範本牆
            </h1>
            <p className="mt-1.5 max-w-2xl text-sm text-zinc-400">
              挑選各工作室已驗證的爆款節奏模板，一鍵「套用同款」自動帶入預設腳本與畫面比例，0 點產出免費預演並鎖定 24 小時報價。
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            {STUDIO_CATEGORIES.map((cat) => {
              const active = selectedCategory === cat.id;
              return (
                <button
                  key={cat.id || 'all'}
                  type="button"
                  onClick={() => onSelectCategory(cat.id)}
                  aria-pressed={active}
                  className={`rounded-xl border px-3 py-1.5 text-xs font-medium transition ${
                    active
                      ? 'border-emerald-400/50 bg-emerald-500/15 text-emerald-200'
                      : 'border-white/[0.08] bg-[#0b0d12]/80 text-zinc-400 hover:border-white/20 hover:text-zinc-100'
                  }`}
                >
                  {cat.label}
                </button>
              );
            })}
            <button
              type="button"
              onClick={() => void loadCatalog(selectedCategory)}
              aria-label="重新整理範本牆"
              className="rounded-xl border border-white/[0.08] bg-[#0b0d12]/80 p-2 text-zinc-400 transition hover:border-white/20 hover:text-zinc-100"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
            </button>
          </div>
        </div>
      </div>

      {/* Studio lines compact strip */}
      {lines.length > 0 ? (
        <div className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-4">
          {lines.map((line) => (
            <div
              key={line.slug}
              className="flex flex-col justify-between rounded-xl border border-white/[0.07] bg-[#131620]/80 p-4"
            >
              <div>
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate text-xs font-semibold text-zinc-100">{line.name}</span>
                  <span className="shrink-0 rounded-md border border-white/10 bg-white/[0.04] px-1.5 py-0.5 font-mono text-[10px] text-zinc-400">
                    v{line.pricing_version}
                  </span>
                </div>
                <p className="mt-1.5 line-clamp-2 text-[11px] leading-relaxed text-zinc-400">
                  {line.description}
                </p>
              </div>
              <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-white/[0.06] pt-2.5 text-[11px] text-zinc-400">
                <span className="inline-flex items-center gap-1 font-mono text-zinc-300">
                  <Cpu className="h-3 w-3 text-emerald-400" aria-hidden="true" />
                  {line.worker_type}
                </span>
                <div className="flex items-center gap-1">
                  {(line.supported_aspects ?? []).map((asp) => (
                    <span
                      key={asp}
                      className="rounded bg-white/[0.06] px-1.5 py-0.5 font-mono text-[10px] text-zinc-300"
                    >
                      {asp}
                    </span>
                  ))}
                </div>
              </div>
            </div>
          ))}
        </div>
      ) : null}

      {/* Error banner */}
      {error ? (
        <div
          role="alert"
          className="flex items-center justify-between rounded-xl border border-rose-500/35 bg-rose-500/10 px-4 py-3 text-sm text-rose-200"
        >
          <span>{error}</span>
          <button
            type="button"
            onClick={() => void loadCatalog(selectedCategory)}
            className="rounded-lg border border-rose-400/30 bg-rose-500/15 px-3 py-1 text-xs font-medium text-rose-100 hover:bg-rose-500/25"
          >
            重試
          </button>
        </div>
      ) : null}

      {/* Template cards grid */}
      {loading && templates.length === 0 ? (
        <div className="grid grid-cols-1 gap-5 md:grid-cols-2 xl:grid-cols-3">
          {[1, 2, 3].map((i) => (
            <div
              key={i}
              className="h-80 animate-pulse rounded-2xl border border-white/[0.06] bg-[#131620]"
            />
          ))}
        </div>
      ) : templates.length === 0 ? (
        <div className="rounded-2xl border border-dashed border-white/10 bg-[#131620]/60 py-16 text-center">
          <p className="text-sm font-medium text-zinc-300">此工作室分類目前尚無上架範本</p>
          <button
            type="button"
            onClick={() => onSelectCategory('')}
            className="mt-3 rounded-xl border border-white/10 bg-white/[0.05] px-4 py-2 text-xs font-medium text-zinc-200 hover:bg-white/10"
          >
            切換回全部工作室
          </button>
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-5 md:grid-cols-2 xl:grid-cols-3">
          {templates.map((tmpl) => {
            const visual = CATEGORY_VISUALS[tmpl.category] ?? CATEGORY_VISUALS.meme;
            const CategoryIcon = visual.Icon;
            const matchedLine = lineBySlug.get(tmpl.line_slug) ?? null;
            const isVertical = tmpl.aspect === '9:16';

            return (
              <article
                key={tmpl.id}
                className={`group flex flex-col overflow-hidden rounded-2xl border border-white/[0.08] bg-[#131620] shadow-studio transition duration-200 hover:-translate-y-0.5 ${visual.glow}`}
              >
                {/* Visual stage preview */}
                <div
                  className={`relative flex h-48 items-center justify-center overflow-hidden bg-gradient-to-br p-4 ${visual.gradient}`}
                >
                  {tmpl.thumbnail_url ? (
                    <img
                      src={tmpl.thumbnail_url}
                      alt={tmpl.title}
                      className="h-full w-full object-cover opacity-85 transition duration-300 group-hover:scale-105"
                    />
                  ) : (
                    <div className="relative flex flex-col items-center justify-center">
                      {/* Art-directed dark cinema frame silhouette */}
                      <div
                        className={`flex items-center justify-center rounded-xl border border-white/15 bg-black/40 shadow-inner backdrop-blur-sm transition duration-300 group-hover:scale-105 ${
                          isVertical ? 'h-24 w-14' : 'h-24 w-40'
                        }`}
                      >
                        <CategoryIcon className="h-7 w-7 text-white/75" aria-hidden="true" />
                      </div>
                    </div>
                  )}

                  {/* Top overlay badges */}
                  <div className="absolute left-3 right-3 top-3 flex items-center justify-between gap-2">
                    <span
                      className={`inline-flex items-center gap-1 rounded-full border px-2.5 py-0.5 text-[11px] font-medium backdrop-blur-md ${visual.badge}`}
                    >
                      {categoryLabel(tmpl.category)}
                    </span>

                    <div className="flex items-center gap-1.5">
                      {tmpl.featured ? (
                        <span className="rounded-full border border-amber-400/40 bg-amber-500/20 px-2 py-0.5 text-[10px] font-semibold text-amber-200 backdrop-blur-md">
                          精選推薦
                        </span>
                      ) : null}
                      <span className="rounded-full border border-white/15 bg-black/65 px-2.5 py-0.5 font-mono text-[11px] font-semibold text-zinc-100 backdrop-blur-md">
                        {tmpl.aspect}
                      </span>
                    </div>
                  </div>

                  {/* Bottom overlay bar: line slug + credit badge */}
                  <div className="absolute bottom-3 left-3 right-3 flex items-center justify-between gap-2">
                    <span className="min-w-0 truncate rounded-md border border-white/10 bg-black/60 px-2 py-0.5 font-mono text-[10px] tracking-wider text-zinc-300 backdrop-blur-md">
                      {tmpl.line_slug.toUpperCase()}
                    </span>
                    <span className="inline-flex shrink-0 items-center gap-1 rounded-lg border border-amber-400/30 bg-black/75 px-2.5 py-1 font-mono text-xs font-semibold text-amber-300 backdrop-blur-md">
                      <Coins className="h-3.5 w-3.5" aria-hidden="true" />
                      預估 {formatCredits(tmpl.estimated_credits)} 點
                    </span>
                  </div>
                </div>

                {/* Card body */}
                <div className="flex flex-1 flex-col p-5">
                  <h2 className="text-base font-semibold tracking-tight text-white">{tmpl.title}</h2>
                  <p className="mt-1.5 flex-1 text-xs leading-relaxed text-zinc-400">
                    {tmpl.tagline}
                  </p>

                  {/* Default input preview chip */}
                  {typeof tmpl.default_inputs?.script_or_topic === 'string' ||
                  typeof tmpl.default_inputs?.product_name === 'string' ||
                  typeof tmpl.default_inputs?.episode_script === 'string' ? (
                    <div className="mt-3 rounded-xl border border-white/[0.06] bg-[#0b0d12]/80 px-3 py-2 text-[11px] text-zinc-400">
                      <span className="text-zinc-500">預設範例：</span>
                      <span className="line-clamp-1 text-zinc-300">
                        {String(
                          tmpl.default_inputs.script_or_topic ??
                            tmpl.default_inputs.product_name ??
                            tmpl.default_inputs.episode_script,
                        )}
                      </span>
                    </div>
                  ) : null}

                  <div className="mt-4 flex items-center justify-between gap-3 border-t border-white/[0.07] pt-4">
                    <span className="text-[11px] text-zinc-500">
                      免費預演 <strong className="text-emerald-400">0 點</strong>
                    </span>
                    <button
                      type="button"
                      onClick={() => onApplyTemplate(tmpl, matchedLine)}
                      className="inline-flex items-center gap-1.5 rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400"
                    >
                      <Wand2 className="h-3.5 w-3.5" aria-hidden="true" />
                      套用同款
                    </button>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}
    </section>
  );
}
