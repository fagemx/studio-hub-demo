import type { AssetKind, OrderStatus, StudioCategory } from './types';

export const STUDIO_CATEGORIES: { id: StudioCategory; label: string; shortLabel: string; accent: string }[] = [
  { id: '', label: '全部工作室', shortLabel: '全部', accent: 'text-zinc-200' },
  { id: 'meme', label: '迷因短影音', shortLabel: '迷因', accent: 'text-emerald-400' },
  { id: 'youtube', label: 'YouTube 講解', shortLabel: 'YouTube', accent: 'text-sky-400' },
  { id: 'ecom', label: '電商帶貨', shortLabel: '電商', accent: 'text-amber-400' },
  { id: 'drama', label: 'AI 短劇', shortLabel: '短劇', accent: 'text-violet-400' },
];

export const ASSET_KIND_OPTIONS: { value: AssetKind; label: string; hint: string }[] = [
  { value: 'product', label: '商品素材', hint: '去背商品圖 / 主視覺 PNG/WEBP' },
  { value: 'character', label: '角色主體', hint: '固定人設三視圖 / 臉部參考' },
  { value: 'voice', label: '聲紋參考', hint: '配音聲紋樣本 WAV/MP3' },
  { value: 'audio', label: '配樂音效', hint: 'BGM 或拍點音效檔案' },
  { value: 'video', label: '參考影片', hint: '運鏡或動作參考 MP4/MOV' },
  { value: 'brand_theme', label: '品牌規範', hint: '色彩字型 JSON 設定檔' },
  { value: 'reference', label: '其他參考', hint: '通用參考素材' },
];

export const ORDER_STATUS_META: Record<
  OrderStatus,
  { label: string; pillClass: string; dotClass: string; active: boolean }
> = {
  DRAFT: {
    label: '草稿待預演',
    pillClass: 'bg-zinc-800/90 text-zinc-200 border-zinc-700/80',
    dotClass: 'bg-zinc-400',
    active: false,
  },
  PREVIEW_QUEUED: {
    label: '免費預演排隊中',
    pillClass: 'bg-sky-500/15 text-sky-300 border-sky-500/30',
    dotClass: 'bg-sky-400 animate-pulse',
    active: true,
  },
  PREVIEW_READY: {
    label: '預演就緒・待確認扣點',
    pillClass: 'bg-amber-500/15 text-amber-300 border-amber-500/35',
    dotClass: 'bg-amber-400',
    active: false,
  },
  PAID_QUEUED: {
    label: '正式算圖排隊中',
    pillClass: 'bg-indigo-500/15 text-indigo-300 border-indigo-500/35',
    dotClass: 'bg-indigo-400 animate-pulse',
    active: true,
  },
  RENDERING: {
    label: '高畫質算圖中',
    pillClass: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/35',
    dotClass: 'bg-emerald-400 animate-pulse',
    active: true,
  },
  COMPLETED: {
    label: '成片已完成',
    pillClass: 'bg-emerald-500/20 text-emerald-200 border-emerald-400/40',
    dotClass: 'bg-emerald-400',
    active: false,
  },
  FAILED_REFUNDED: {
    label: '失敗並已自動退款',
    pillClass: 'bg-rose-500/15 text-rose-300 border-rose-500/35',
    dotClass: 'bg-rose-400',
    active: false,
  },
};

export const LEDGER_TYPE_META: Record<string, { label: string; badgeClass: string }> = {
  TOPUP: { label: '管理儲值', badgeClass: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30' },
  REDEEM: { label: '兌換碼入帳', badgeClass: 'bg-emerald-500/15 text-emerald-300 border-emerald-500/30' },
  RESERVE: { label: '預扣凍結', badgeClass: 'bg-amber-500/15 text-amber-300 border-amber-500/30' },
  SETTLE: { label: '成片結算', badgeClass: 'bg-sky-500/15 text-sky-300 border-sky-500/30' },
  REFUND: { label: '失敗退款', badgeClass: 'bg-violet-500/15 text-violet-300 border-violet-500/30' },
};

export const INPUT_FIELD_LABELS: Record<string, { label: string; placeholder: string; multiline?: boolean }> = {
  script_or_topic: {
    label: '腳本或主題構想',
    placeholder: '輸入你的爆款腳本、反轉梗或講解主題...',
    multiline: true,
  },
  episode_script: {
    label: '單集劇本與場景張力',
    placeholder: '輸入角色動作、台詞衝突與斷崖反轉...',
    multiline: true,
  },
  product_name: {
    label: '商品名稱',
    placeholder: '例如：極光保濕精華',
  },
  selling_points: {
    label: '核心賣點（建議 3 點）',
    placeholder: '例如：3秒吸收、敏感肌友善、買一送一',
    multiline: true,
  },
  duration_sec: {
    label: '目標片長（秒）',
    placeholder: '15',
  },
  theme: {
    label: '視覺主題風格',
    placeholder: 'warm_paper',
  },
  asset_ids: {
    label: '綁定資產 ID（逗號分隔）',
    placeholder: '從素材資產庫複製資產 ID',
  },
};

export function categoryLabel(category: string): string {
  const found = STUDIO_CATEGORIES.find((c) => c.id === category);
  return found ? found.label : category || '工作室';
}

export function assetKindLabel(kind: string): string {
  const found = ASSET_KIND_OPTIONS.find((k) => k.value === kind);
  return found ? found.label : kind;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '0 B';
  if (bytes < 1024) return `${bytes} B`;
  const kb = bytes / 1024;
  if (kb < 1024) return `${kb.toFixed(1)} KB`;
  const mb = kb / 1024;
  return `${mb.toFixed(2)} MB`;
}

export function formatDateTime(iso?: string | null): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return new Intl.DateTimeFormat('zh-TW', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  }).format(d);
}

export function formatShortHash(hash?: string, length = 12): string {
  if (!hash) return '—';
  if (hash.length <= length) return hash;
  return `${hash.slice(0, length)}…`;
}

export function formatCredits(n: number): string {
  return new Intl.NumberFormat('zh-TW').format(n);
}

export function formatEventLabel(type: string): string {
  switch (type) {
    case 'order.preview_queued':
      return '已排入免費預演佇列';
    case 'job.claimed':
      return '算圖工人已接單';
    case 'job.progress':
      return '即時算圖進度更新';
    case 'order.preview_ready':
      return '免費預演就緒（已鎖定 24h 報價）';
    case 'order.paid_queued':
      return '扣點確認完成・進入高優正式佇列';
    case 'order.completed':
      return '正式成片完成交付';
    case 'job.failed':
      return '作業失敗回報';
    case 'project.take_queued':
      return '分鏡新版本排隊中';
    case 'project.take_ready':
      return '分鏡新版本已就緒';
    case 'project.compose_queued':
      return '0 點剪輯台合片排隊中';
    case 'project.compose_ready':
      return '剪輯台成片已完成（0 點）';
    case 'project.job_progress':
      return '專案渲染進度更新';
    case 'project.job_failed':
      return '專案算圖失敗';
    default:
      return type;
  }
}
