/**
 * Nraft.do 共用純函式格式化工具（檔案大小、相對時間）
 */

const KB = 1024;
const MB = 1024 * 1024;
const GB = 1024 * 1024 * 1024;

/**
 * 將位元組數轉為人類可讀檔案大小字串（B / KB / MB / GB）
 */
export function formatFileSize(bytes?: number | string | null): string {
  if (bytes === null || bytes === undefined || bytes === '') return '0 B';
  const num = typeof bytes === 'number' ? bytes : Number(bytes);
  if (!Number.isFinite(num) || num <= 0) return '0 B';
  if (num < KB) return `${Math.round(num)} B`;
  if (num < MB) return `${(num / KB).toFixed(1)} KB`;
  if (num < GB) return `${(num / MB).toFixed(1)} MB`;
  return `${(num / GB).toFixed(2)} GB`;
}

/**
 * 將時間戳（毫秒）、ISO 字串或 Date 物件轉為繁體中文相對時間字串
 */
export function formatRelativeTime(
  isoOrMs?: string | number | Date | null,
  nowMs: number = Date.now()
): string {
  if (isoOrMs === null || isoOrMs === undefined || isoOrMs === '') return '';

  let ts: number;
  if (isoOrMs instanceof Date) {
    ts = isoOrMs.getTime();
  } else if (typeof isoOrMs === 'number') {
    ts = isoOrMs;
  } else {
    const trimmed = String(isoOrMs).trim();
    if (!trimmed) return '';
    if (/^\d+$/.test(trimmed)) {
      ts = Number(trimmed);
    } else {
      ts = Date.parse(trimmed);
    }
  }

  if (!Number.isFinite(ts) || ts <= 0) return '';

  const diffMs = nowMs - ts;
  if (diffMs < 60_000) return '剛剛';

  const diffMinutes = Math.floor(diffMs / 60_000);
  if (diffMinutes < 60) return `${diffMinutes} 分鐘前`;

  const diffHours = Math.floor(diffMs / 3_600_000);
  if (diffHours < 24) return `${diffHours} 小時前`;

  const diffDays = Math.floor(diffMs / 86_400_000);
  if (diffDays < 7) return `${diffDays} 天前`;

  const targetDate = new Date(ts);
  const nowDate = new Date(nowMs);
  const month = String(targetDate.getMonth() + 1).padStart(2, '0');
  const day = String(targetDate.getDate()).padStart(2, '0');
  if (targetDate.getFullYear() === nowDate.getFullYear()) {
    return `${month}/${day}`;
  }
  return `${targetDate.getFullYear()}/${month}/${day}`;
}
