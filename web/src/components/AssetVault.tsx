import { useCallback, useEffect, useRef, useState, type DragEvent } from 'react';
import {
  CheckCircle2,
  Copy,
  FileAudio,
  FileCode2,
  FileImage,
  FileVideo,
  Fingerprint,
  FolderKanban,
  RefreshCw,
  UploadCloud,
  Zap,
} from 'lucide-react';
import { api, formatApiError } from '../lib/api';
import { computeFileSHA256 } from '../lib/crypto';
import {
  ASSET_KIND_OPTIONS,
  assetKindLabel,
  formatBytes,
  formatDateTime,
  formatShortHash,
} from '../lib/format';
import type { AssetKind, SubjectAsset, ToastItem } from '../lib/types';

interface AssetVaultProps {
  onToast: (toast: Omit<ToastItem, 'id'>) => void;
  onRequireReauth: () => void;
}

type UploadPhase = 'idle' | 'hashing' | 'initializing' | 'uploading' | 'committing';

export function AssetVault({ onToast, onRequireReauth }: AssetVaultProps) {
  const [assets, setAssets] = useState<SubjectAsset[]>([]);
  const [filterKind, setFilterKind] = useState<string>('');
  const [uploadKind, setUploadKind] = useState<AssetKind>('product');
  const [loading, setLoading] = useState(true);
  const [phase, setPhase] = useState<UploadPhase>('idle');
  const [activeFileName, setActiveFileName] = useState<string | null>(null);
  const [dragActive, setDragActive] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const fileInputRef = useRef<HTMLInputElement | null>(null);

  const loadAssets = useCallback(async (kind: string) => {
    setLoading(true);
    setError(null);
    try {
      const list = await api.listAssets(kind || undefined);
      setAssets(list);
    } catch (err) {
      setError(formatApiError(err));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadAssets(filterKind);
  }, [filterKind, loadAssets]);

  const processFile = async (file: File) => {
    setError(null);
    setActiveFileName(file.name);
    try {
      // Step 1: Real browser SHA-256 via Web Crypto SubtleCrypto
      setPhase('hashing');
      const sha256 = await computeFileSHA256(file);

      // Step 2: Init upload & tenant-isolated SHA-256 dedup check
      setPhase('initializing');
      const initRes = await api.initAssetUpload({
        kind: uploadKind,
        name: file.name,
        sha256,
        size_bytes: file.size,
        metadata: {
          original_filename: file.name,
          client_type: file.type || 'application/octet-stream',
        },
      });

      if (initRes.deduplicated) {
        onToast({
          kind: 'success',
          title: '秒傳去重命中',
          detail: `檔案「${file.name}」SHA-256 已存在工作空間資產庫，零流量直接複用！`,
        });
        await loadAssets(filterKind);
        return;
      }

      // Step 3: Direct multipart FormData POST to signed storage policy (upload_post)
      if (!initRes.upload_post) {
        throw new Error('伺服器未回傳簽名上傳表單（upload_post）');
      }
      setPhase('uploading');
      await api.uploadFileToPresignedPost(initRes.upload_post, file);

      // Step 4: Commit upload so backend verifies real MIME magic bytes & promotes to READY
      setPhase('committing');
      const committed = await api.commitAssetUpload(initRes.asset.id);
      onToast({
        kind: 'success',
        title: '素材上傳並通過安全驗簽',
        detail: `${committed.name}（${committed.mime_type} · ${formatBytes(committed.size_bytes)}）已就緒。`,
      });
      await loadAssets(filterKind);
    } catch (err) {
      const msg = formatApiError(err);
      setError(msg);
      onToast({ kind: 'error', title: '素材上傳失敗', detail: msg });
      if ((err as { isCsrfInvalid?: boolean })?.isCsrfInvalid) {
        onRequireReauth();
      }
    } finally {
      setPhase('idle');
      setActiveFileName(null);
      if (fileInputRef.current) {
        fileInputRef.current.value = '';
      }
    }
  };

  const handleDrop = (e: DragEvent<HTMLDivElement>) => {
    e.preventDefault();
    setDragActive(false);
    const file = e.dataTransfer.files?.[0];
    if (file) {
      void processFile(file);
    }
  };

  const handleCopy = async (value: string, label: string) => {
    try {
      await navigator.clipboard.writeText(value);
      onToast({ kind: 'info', title: `已複製${label}` });
    } catch {
      onToast({ kind: 'warning', title: `無法自動複製${label}` });
    }
  };

  const renderMimeIcon = (mime: string) => {
    if (mime.startsWith('image/')) return <FileImage className="h-5 w-5 text-emerald-400" />;
    if (mime.startsWith('video/')) return <FileVideo className="h-5 w-5 text-sky-400" />;
    if (mime.startsWith('audio/')) return <FileAudio className="h-5 w-5 text-amber-400" />;
    return <FileCode2 className="h-5 w-5 text-violet-400" />;
  };

  const phaseText: Record<UploadPhase, string> = {
    idle: '',
    hashing: '正在於瀏覽器計算 SHA-256 指紋...',
    initializing: '正在檢查工作空間秒傳去重並簽發上傳憑證...',
    uploading: '正在透過 Presigned POST 直傳至物件儲存...',
    committing: '正在執行後端 MIME 魔術位元組安全驗簽...',
  };

  return (
    <section aria-labelledby="asset-vault-heading" className="space-y-6">
      {/* Header & Upload Dropzone */}
      <div className="rounded-2xl border border-white/[0.08] bg-[#131620] p-6 shadow-studio">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div>
            <div className="inline-flex items-center gap-1.5 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-3 py-1 text-[11px] font-medium text-emerald-300">
              <Zap className="h-3.5 w-3.5" aria-hidden="true" />
              租戶隔離 SHA-256 秒傳去重 ＋ MIME 魔術位元組驗簽
            </div>
            <h1 id="asset-vault-heading" className="mt-3 text-2xl font-bold tracking-tight text-white">
              素材資產庫
            </h1>
            <p className="mt-1 text-sm text-zinc-400">
              上傳商品圖、角色三視圖、聲紋或參考影片，瀏覽器端自動計算 SHA-256，重複素材即刻秒傳複用。
            </p>
          </div>
        </div>

        {/* Kind selector before upload */}
        <div className="mt-5">
          <span className="mb-2 block text-xs font-medium text-zinc-300">選擇即將上傳的素材分類</span>
          <div className="flex flex-wrap gap-2">
            {ASSET_KIND_OPTIONS.map((opt) => (
              <button
                key={opt.value}
                type="button"
                onClick={() => setUploadKind(opt.value)}
                aria-pressed={uploadKind === opt.value}
                className={`rounded-xl border px-3 py-1.5 text-xs font-medium transition ${
                  uploadKind === opt.value
                    ? 'border-emerald-400/50 bg-emerald-500/15 text-emerald-200'
                    : 'border-white/[0.08] bg-[#0b0d12] text-zinc-400 hover:border-white/20 hover:text-zinc-200'
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>
        </div>

        {/* Drag & drop area */}
        <div
          onDragOver={(e) => {
            e.preventDefault();
            setDragActive(true);
          }}
          onDragLeave={() => setDragActive(false)}
          onDrop={handleDrop}
          className={`mt-4 flex flex-col items-center justify-center rounded-2xl border-2 border-dashed px-6 py-9 text-center transition ${
            dragActive
              ? 'border-emerald-400 bg-emerald-500/10'
              : 'border-white/15 bg-[#0b0d12]/80 hover:border-white/25'
          }`}
        >
          <div className="flex h-12 w-12 items-center justify-center rounded-2xl border border-white/10 bg-[#131620] text-emerald-400">
            <UploadCloud className="h-6 w-6" aria-hidden="true" />
          </div>

          {phase !== 'idle' ? (
            <div className="mt-3 space-y-1">
              <p className="text-sm font-semibold text-emerald-300">{phaseText[phase]}</p>
              {activeFileName ? (
                <p className="font-mono text-xs text-zinc-400">{activeFileName}</p>
              ) : null}
            </div>
          ) : (
            <>
              <p className="mt-3 text-sm font-medium text-zinc-100">
                拖曳素材檔案至此處，或點擊按鈕選取
              </p>
              <p className="mt-1 text-xs text-zinc-500">
                支援 PNG / JPG / WEBP / MP4 / MOV / WEBM / WAV / MP3 / JSON（單檔上限 200 MiB）
              </p>
              <input
                ref={fileInputRef}
                id="asset-file-input"
                type="file"
                className="sr-only"
                onChange={(e) => {
                  const file = e.target.files?.[0];
                  if (file) void processFile(file);
                }}
              />
              <button
                type="button"
                onClick={() => fileInputRef.current?.click()}
                className="mt-4 inline-flex items-center gap-2 rounded-xl bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 shadow-glow-emerald transition hover:bg-emerald-400"
              >
                <UploadCloud className="h-4 w-4" />
                選取檔案上傳（{assetKindLabel(uploadKind)}）
              </button>
            </>
          )}
        </div>

        {error ? (
          <div
            role="alert"
            className="mt-4 rounded-xl border border-rose-500/35 bg-rose-500/10 px-4 py-2.5 text-xs text-rose-200"
          >
            {error}
          </div>
        ) : null}
      </div>

      {/* Filter bar + Grid of READY assets */}
      <div className="space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-1.5">
            <button
              type="button"
              onClick={() => setFilterKind('')}
              aria-pressed={filterKind === ''}
              className={`rounded-xl border px-3 py-1.5 text-xs font-medium transition ${
                filterKind === ''
                  ? 'border-emerald-400/50 bg-emerald-500/15 text-emerald-200'
                  : 'border-white/[0.08] bg-[#131620] text-zinc-400 hover:text-zinc-200'
              }`}
            >
              全部素材
            </button>
            {ASSET_KIND_OPTIONS.map((opt) => (
              <button
                key={opt.value}
                type="button"
                onClick={() => setFilterKind(opt.value)}
                aria-pressed={filterKind === opt.value}
                className={`rounded-xl border px-3 py-1.5 text-xs font-medium transition ${
                  filterKind === opt.value
                    ? 'border-emerald-400/50 bg-emerald-500/15 text-emerald-200'
                    : 'border-white/[0.08] bg-[#131620] text-zinc-400 hover:text-zinc-200'
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>

          <button
            type="button"
            onClick={() => void loadAssets(filterKind)}
            aria-label="重新整理資產列表"
            className="rounded-xl border border-white/[0.08] bg-[#131620] p-2 text-zinc-400 hover:text-zinc-100"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? 'animate-spin' : ''}`} />
          </button>
        </div>

        {loading && assets.length === 0 ? (
          <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
            {[1, 2, 3].map((n) => (
              <div key={n} className="h-40 animate-pulse rounded-2xl border border-white/[0.06] bg-[#131620]" />
            ))}
          </div>
        ) : assets.length === 0 ? (
          <div className="rounded-2xl border border-dashed border-white/10 bg-[#131620]/60 py-14 text-center">
            <FolderKanban className="mx-auto h-8 w-8 text-zinc-600" />
            <p className="mt-3 text-sm font-medium text-zinc-300">目前尚無已驗簽就緒（READY）的素材</p>
            <p className="mt-1 text-xs text-zinc-500">拖曳檔案到上方區域立即建立租戶隔離素材庫。</p>
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-4 md:grid-cols-2 xl:grid-cols-3">
            {assets.map((asset) => (
              <article
                key={asset.id}
                className="flex flex-col justify-between rounded-2xl border border-white/[0.08] bg-[#131620] p-4 shadow-studio transition hover:border-white/20"
              >
                <div>
                  <div className="flex items-start justify-between gap-3">
                    <div className="flex min-w-0 items-center gap-3">
                      <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-xl border border-white/10 bg-[#0b0d12]">
                        {renderMimeIcon(asset.mime_type)}
                      </div>
                      <div className="min-w-0">
                        <h2 className="truncate text-sm font-semibold text-zinc-100" title={asset.name}>
                          {asset.name}
                        </h2>
                        <div className="mt-0.5 flex items-center gap-2 text-[11px] text-zinc-400">
                          <span>{assetKindLabel(asset.kind)}</span>
                          <span>·</span>
                          <span className="font-mono">{formatBytes(asset.size_bytes)}</span>
                        </div>
                      </div>
                    </div>
                    <span className="inline-flex shrink-0 items-center gap-1 rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] font-semibold text-emerald-300">
                      <CheckCircle2 className="h-3 w-3" />
                      {asset.status}
                    </span>
                  </div>

                  <div className="mt-3.5 space-y-1.5 rounded-xl border border-white/[0.06] bg-[#0b0d12] p-3 text-[11px]">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-zinc-500">MIME 類型</span>
                      <span className="font-mono text-zinc-200">{asset.mime_type || '—'}</span>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-1 text-zinc-500">
                        <Fingerprint className="h-3 w-3 text-emerald-400" />
                        SHA-256
                      </span>
                      <button
                        type="button"
                        onClick={() => void handleCopy(asset.sha256, 'SHA-256 指紋')}
                        title={asset.sha256}
                        className="inline-flex items-center gap-1 font-mono text-zinc-300 hover:text-emerald-300"
                      >
                        {formatShortHash(asset.sha256, 14)}
                        <Copy className="h-3 w-3" />
                      </button>
                    </div>
                  </div>
                </div>

                <div className="mt-3.5 flex items-center justify-between border-t border-white/[0.06] pt-3 text-[11px] text-zinc-500">
                  <span>{formatDateTime(asset.created_at)}</span>
                  <button
                    type="button"
                    onClick={() => void handleCopy(asset.id, '資產 ID')}
                    className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.03] px-2.5 py-1 font-mono text-[11px] text-zinc-300 transition hover:bg-white/[0.08]"
                  >
                    <Copy className="h-3 w-3" />
                    複製資產 ID
                  </button>
                </div>
              </article>
            ))}
          </div>
        )}
      </div>
    </section>
  );
}
