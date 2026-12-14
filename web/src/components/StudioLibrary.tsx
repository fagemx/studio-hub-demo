import { useCallback, useEffect, useId, useState } from 'react';
import {
  AudioLines,
  Image as ImageIcon,
  Palette,
  Plus,
  RefreshCw,
  Sparkles,
  Trash2,
  UserRound,
} from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import { formatDateTime } from '../lib/format';
import type { LibraryItem, LibraryItemKind, SubjectAsset, ToastItem } from '../lib/types';

interface StudioLibraryProps {
  onToast: (toast: Omit<ToastItem, 'id'>) => void;
  onRequireReauth: () => void;
}

const KIND_META: {
  id: '' | LibraryItemKind;
  label: string;
  desc: string;
  badgeClass: string;
}[] = [
  { id: '', label: '全部資產庫', desc: '跨專案共用的工作室資產', badgeClass: 'bg-zinc-800 text-zinc-200 border-zinc-700' },
  { id: 'character', label: '角色庫', desc: '固定人設、外貌詞與定裝圖', badgeClass: 'bg-violet-500/15 text-violet-300 border-violet-500/30' },
  { id: 'voice', label: '聲音庫', desc: '本機 TTS、克隆聲紋與參考音', badgeClass: 'bg-sky-500/15 text-sky-300 border-sky-500/30' },
  { id: 'hook_card', label: '梗與手法卡', desc: '可複用開場鉤子與轉場招式', badgeClass: 'bg-amber-500/15 text-amber-300 border-amber-500/30' },
  { id: 'style_card', label: '畫風錨點', desc: '防漂移畫風與色調規則', badgeClass: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30' },
  { id: 'brand_kit', label: '品牌與片尾', desc: '品牌 CTA、字型與片尾設定', badgeClass: 'bg-rose-500/15 text-rose-300 border-rose-500/30' },
];

function kindBadge(kind: string) {
  return KIND_META.find((k) => k.id === kind) ?? KIND_META[0];
}

export function StudioLibrary({ onToast, onRequireReauth }: StudioLibraryProps) {
  const formHeadingId = useId();
  const [filterKind, setFilterKind] = useState<'' | LibraryItemKind>('');
  const [items, setItems] = useState<LibraryItem[]>([]);
  const [assets, setAssets] = useState<SubjectAsset[]>([]);
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);

  // Create form state
  const [kind, setKind] = useState<LibraryItemKind>('character');
  const [name, setName] = useState('');
  const [summary, setSummary] = useState('');
  const [tagsRaw, setTagsRaw] = useState('');
  const [specPrimary, setSpecPrimary] = useState('');
  const [voiceProvider, setVoiceProvider] = useState('local_tts');
  const [primaryAssetId, setPrimaryAssetId] = useState('');

  const loadData = useCallback(
    async (signal?: AbortSignal) => {
      setLoading(true);
      try {
        const [libList, assetList] = await Promise.all([
          api.listLibraryItems(filterKind || undefined, signal),
          api.listAssets(undefined, signal),
        ]);
        setItems(libList);
        setAssets(assetList.filter((a) => a.status === 'READY'));
      } catch (err) {
        if ((err as Error).name !== 'AbortError') {
          onToast({ kind: 'error', title: '載入工作室資產庫失敗', detail: formatApiError(err) });
        }
      } finally {
        setLoading(false);
      }
    },
    [filterKind, onToast],
  );

  useEffect(() => {
    const controller = new AbortController();
    void loadData(controller.signal);
    return () => controller.abort();
  }, [loadData]);

  const handleCreate = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    setSubmitting(true);
    try {
      const tags = tagsRaw
        .split(/[,，\s]+/)
        .map((s) => s.trim())
        .filter(Boolean);
      const spec: Record<string, unknown> = {};
      if (kind === 'character' && specPrimary.trim()) {
        spec.appearance_prompt = specPrimary.trim();
      } else if (kind === 'voice') {
        spec.provider = voiceProvider;
        if (specPrimary.trim()) spec.tone_notes = specPrimary.trim();
      } else if (kind === 'hook_card' && specPrimary.trim()) {
        spec.hook_pattern = specPrimary.trim();
      } else if (specPrimary.trim()) {
        spec.style_prompt = specPrimary.trim();
      }

      await api.createLibraryItem({
        kind,
        name: name.trim(),
        summary: summary.trim(),
        tags,
        spec,
        primary_asset_id: primaryAssetId || undefined,
      });
      setName('');
      setSummary('');
      setTagsRaw('');
      setSpecPrimary('');
      setPrimaryAssetId('');
      onToast({ kind: 'success', title: `已新增至${kindBadge(kind).label}`, detail: '現在可在任意專案的分鏡中直接綁定使用。' });
      await loadData();
    } catch (err) {
      const msg = formatApiError(err);
      if (msg.includes('CSRF')) onRequireReauth();
      onToast({ kind: 'error', title: '新增失敗', detail: msg });
    } finally {
      setSubmitting(false);
    }
  };

  const handleDelete = async (item: LibraryItem) => {
    try {
      await api.deleteLibraryItem(item.id);
      setItems((prev) => prev.filter((x) => x.id !== item.id));
      onToast({ kind: 'info', title: `已移除「${item.name}」` });
    } catch (err) {
      onToast({ kind: 'error', title: '刪除失敗', detail: formatApiError(err) });
    }
  };

  return (
    <div className="space-y-6">
      <header className="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between">
        <div>
          <span className="inline-flex items-center gap-1.5 rounded-full border border-violet-500/30 bg-violet-500/10 px-2.5 py-0.5 text-xs font-medium text-violet-300">
            <Sparkles className="h-3.5 w-3.5" aria-hidden="true" />
            跨專案共用資產中樞
          </span>
          <h1 className="mt-2 text-2xl font-bold tracking-tight text-white">角色庫・聲音庫・梗與手法庫</h1>
          <p className="mt-1 text-sm text-zinc-400">
            集中管理角色定裝、本機配音聲線與爆款梗卡；建立後可在任何短片專案分鏡中直接綁定，並自動寫入每條 Take 的來源配方。
          </p>
        </div>
        <button
          type="button"
          onClick={() => void loadData()}
          className="inline-flex items-center gap-2 self-start rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2 text-xs font-medium text-zinc-200 transition hover:bg-white/[0.08]"
        >
          <RefreshCw className="h-3.5 w-3.5" aria-hidden="true" />
          重新整理
        </button>
      </header>

      {/* Filter pills */}
      <div className="flex flex-wrap gap-2" role="group" aria-label="資產類型篩選">
        {KIND_META.map((k) => {
          const active = filterKind === k.id;
          return (
            <button
              key={k.id || 'all'}
              type="button"
              onClick={() => setFilterKind(k.id)}
              aria-pressed={active}
              className={`rounded-xl border px-3 py-1.5 text-xs font-medium transition ${
                active
                  ? 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200'
                  : 'border-white/[0.08] bg-white/[0.03] text-zinc-400 hover:bg-white/[0.06] hover:text-zinc-200'
              }`}
            >
              {k.label}
            </button>
          );
        })}
      </div>

      <div className="grid gap-6 lg:grid-cols-12">
        {/* Create form */}
        <section className="rounded-2xl border border-white/[0.08] bg-[#121620] p-5 lg:col-span-4">
          <h2 id={formHeadingId} className="flex items-center gap-2 text-base font-semibold text-white">
            <Plus className="h-4 w-4 text-emerald-400" aria-hidden="true" />
            新增工作室資產
          </h2>
          <form
            aria-labelledby={formHeadingId}
            onSubmit={handleCreate}
            className="mt-4 space-y-4"
          >
            <div>
              <label htmlFor="lib-kind" className="block text-xs font-medium text-zinc-300">
                資產分類 <span aria-hidden="true" className="text-rose-400">*</span>
              </label>
              <select
                id="lib-kind"
                name="kind"
                value={kind}
                onChange={(e) => setKind(e.target.value as LibraryItemKind)}
                className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2.5 text-sm text-white focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
              >
                <option value="character">角色庫（Character）</option>
                <option value="voice">聲音庫（Voice / 本機 TTS）</option>
                <option value="hook_card">梗與手法卡（Hook Card）</option>
                <option value="style_card">畫風錨點（Style Card）</option>
                <option value="brand_kit">品牌與片尾（Brand Kit）</option>
              </select>
            </div>

            <div>
              <label htmlFor="lib-name" className="block text-xs font-medium text-zinc-300">
                名稱 <span aria-hidden="true" className="text-rose-400">*</span>
              </label>
              <input
                id="lib-name"
                name="name"
                type="text"
                required
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder={
                  kind === 'character'
                    ? '例如：林清晏（主講女主）'
                    : kind === 'voice'
                      ? '例如：本機克隆低沉男聲'
                      : '例如：3 秒反差痛點開場梗'
                }
                className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white placeholder:text-zinc-500 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
              />
            </div>

            <div>
              <label htmlFor="lib-summary" className="block text-xs font-medium text-zinc-300">
                一句話說明
              </label>
              <input
                id="lib-summary"
                name="summary"
                type="text"
                value={summary}
                onChange={(e) => setSummary(e.target.value)}
                placeholder="用途、語氣或適用場景"
                className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white placeholder:text-zinc-500 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
              />
            </div>

            {kind === 'voice' ? (
              <div>
                <label htmlFor="lib-voice-provider" className="block text-xs font-medium text-zinc-300">
                  預設配音來源
                </label>
                <select
                  id="lib-voice-provider"
                  name="voice_provider"
                  value={voiceProvider}
                  onChange={(e) => setVoiceProvider(e.target.value)}
                  className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
                >
                  <option value="local_tts">本機聲音 Worker（0 雲端費）</option>
                  <option value="local_upload">本機自錄音檔（studio-bridge 直掛）</option>
                  <option value="cloud_tts">雲端配音供應商</option>
                </select>
              </div>
            ) : null}

            <div>
              <label htmlFor="lib-spec" className="block text-xs font-medium text-zinc-300">
                {kind === 'character'
                  ? '外貌特徵提示詞（自動帶入即夢 / RunningHub 工作包）'
                  : kind === 'voice'
                    ? '語速 / 情緒 / 模型設定備註'
                    : kind === 'hook_card'
                      ? '梗結構或台詞範本'
                      : '風格或品牌規則描述'}
              </label>
              <textarea
                id="lib-spec"
                name="spec"
                rows={3}
                value={specPrimary}
                onChange={(e) => setSpecPrimary(e.target.value)}
                placeholder="輸入可跨專案複用的核心提示詞或規則..."
                className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white placeholder:text-zinc-500 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
              />
            </div>

            <div>
              <label htmlFor="lib-asset" className="block text-xs font-medium text-zinc-300">
                綁定參考檔案（來自素材資產庫 READY 檔案）
              </label>
              <select
                id="lib-asset"
                name="primary_asset_id"
                value={primaryAssetId}
                onChange={(e) => setPrimaryAssetId(e.target.value)}
                className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
              >
                <option value="">不綁定檔案（純文字規格）</option>
                {assets.map((a) => (
                  <option key={a.id} value={a.id}>
                    [{a.kind}] {a.name}
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label htmlFor="lib-tags" className="block text-xs font-medium text-zinc-300">
                標籤（逗號分隔）
              </label>
              <input
                id="lib-tags"
                name="tags"
                type="text"
                value={tagsRaw}
                onChange={(e) => setTagsRaw(e.target.value)}
                placeholder="例如：古風, 女主, 講解"
                className="mt-1.5 w-full rounded-xl border border-white/10 bg-[#0b0e16] px-3 py-2 text-sm text-white placeholder:text-zinc-500 focus-visible:outline focus-visible:outline-2 focus-visible:outline-emerald-400"
              />
            </div>

            <button
              type="submit"
              disabled={submitting}
              className="flex w-full items-center justify-center gap-2 rounded-xl bg-emerald-500 px-4 py-2.5 text-sm font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
            >
              <Plus className="h-4 w-4" aria-hidden="true" />
              {submitting ? '儲存中...' : '儲存到工作室資產庫'}
            </button>
          </form>
        </section>

        {/* Item Grid */}
        <section className="lg:col-span-8">
          {loading ? (
            <div className="rounded-2xl border border-white/[0.08] bg-[#121620] p-10 text-center text-sm text-zinc-400">
              正在載入工作室資產庫...
            </div>
          ) : items.length === 0 ? (
            <div className="rounded-2xl border border-dashed border-white/10 bg-[#121620]/60 p-10 text-center">
              <p className="text-sm font-medium text-zinc-300">目前還沒有建立角色、聲音或梗卡</p>
              <p className="mt-1 text-xs text-zinc-500">
                從左側建立第一張角色或聲音卡（或直接請本機 Codex 呼叫 studio_library_manage 寫入）。
              </p>
            </div>
          ) : (
            <div className="grid gap-4 sm:grid-cols-2">
              {items.map((item) => {
                const meta = kindBadge(item.kind);
                const Icon =
                  item.kind === 'character'
                    ? UserRound
                    : item.kind === 'voice'
                      ? AudioLines
                      : item.kind === 'style_card'
                        ? Palette
                        : Sparkles;
                return (
                  <article
                    key={item.id}
                    className="flex flex-col justify-between rounded-2xl border border-white/[0.08] bg-[#121620] p-4 transition hover:border-white/15"
                  >
                    <div>
                      <div className="flex items-start justify-between gap-2">
                        <span className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[11px] font-medium ${meta.badgeClass}`}>
                          <Icon className="h-3 w-3" aria-hidden="true" />
                          {meta.label}
                        </span>
                        <button
                          type="button"
                          onClick={() => void handleDelete(item)}
                          aria-label={`刪除 ${item.name}`}
                          className="rounded-lg p-1 text-zinc-500 transition hover:bg-rose-500/15 hover:text-rose-300"
                        >
                          <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                        </button>
                      </div>

                      <h3 className="mt-2.5 text-base font-semibold text-white">{item.name}</h3>
                      {item.summary ? <p className="mt-1 text-xs text-zinc-400">{item.summary}</p> : null}

                      {item.primary_asset_url ? (
                        <div className="mt-3 overflow-hidden rounded-xl border border-white/10 bg-black/30 p-2">
                          {item.kind === 'voice' ? (
                            <audio controls src={item.primary_asset_url} className="w-full h-8" />
                          ) : (
                            <div className="flex items-center gap-2 text-xs text-zinc-300">
                              <ImageIcon className="h-4 w-4 text-emerald-400" aria-hidden="true" />
                              <a
                                href={item.primary_asset_url}
                                target="_blank"
                                rel="noreferrer"
                                className="truncate underline hover:text-emerald-300"
                              >
                                已連結參考素材（點此檢視）
                              </a>
                            </div>
                          )}
                        </div>
                      ) : null}

                      {item.spec && Object.keys(item.spec).length > 0 ? (
                        <pre className="mt-3 max-h-24 overflow-y-auto whitespace-pre-wrap break-words rounded-lg border border-white/[0.06] bg-[#0b0e16] p-2.5 font-mono text-[11px] text-zinc-300">
                          {JSON.stringify(item.spec, null, 2)}
                        </pre>
                      ) : null}
                    </div>

                    <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-white/[0.06] pt-2.5">
                      <div className="flex flex-wrap gap-1">
                        {(item.tags ?? []).map((t) => (
                          <span
                            key={t}
                            className="rounded-md bg-white/[0.05] px-1.5 py-0.5 text-[10px] text-zinc-400"
                          >
                            #{t}
                          </span>
                        ))}
                      </div>
                      <span className="font-mono text-[10px] text-zinc-500">
                        {formatDateTime(item.updated_at)}
                      </span>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </section>
      </div>
    </div>
  );
}
