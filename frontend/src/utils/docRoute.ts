export interface ParsedDocRoute {
  docId: string;
  blockId?: string;
}

const SAFE_DOC_ROUTE_ID_RE = /^[a-zA-Z0-9\-_]+$/;
const DOC_PATHNAME_RE = /^\/(?:doc|share)\/([a-zA-Z0-9\-_]+)\/?$/;

/**
 * 驗證文件或區塊 ID 是否僅包含安全 URL 路徑字元（字母、數字、連字號、底線）
 */
export function isSafeDocRouteId(raw?: string | null): boolean {
  return typeof raw === 'string' && SAFE_DOC_ROUTE_ID_RE.test(raw);
}

/**
 * 產生標準 Path 風格文件分享路徑：
 * - 無 blockId：/doc/{docId}
 * - 有 blockId：/doc/{docId}#block={blockId}
 */
export function buildDocSharePath(docId: string, blockId?: string): string {
  const cleanDocId = encodeURIComponent(String(docId || '').trim());
  const cleanBlockId = typeof blockId === 'string' ? blockId.trim() : '';
  if (cleanBlockId) {
    return `/doc/${cleanDocId}#block=${encodeURIComponent(cleanBlockId)}`;
  }
  return `/doc/${cleanDocId}`;
}

/**
 * 產生完整標準 Path 風格文件分享網址（供 LINE / Slack / Discord 預覽抓取動態文件標題）
 */
export function buildDocShareUrl(origin: string, docId: string, blockId?: string): string {
  const normalizedOrigin = String(origin || '').replace(/\/+$/, '');
  return `${normalizedOrigin}${buildDocSharePath(docId, blockId)}`;
}

/**
 * 判斷 pathname 是否為文件分享路徑（/doc/{id} 或 /share/{id}）
 */
export function isDocPathname(pathname?: string | null): boolean {
  if (typeof pathname !== 'string') return false;
  return DOC_PATHNAME_RE.test(pathname);
}

/**
 * 若 pathname 為 /doc/... 或 /share/...，還原為根路徑 '/'；否則維持原 pathname（預設 '/'）
 */
export function stripDocPathnameToRoot(pathname?: string | null): string {
  if (isDocPathname(pathname)) return '/';
  return pathname || '/';
}

function safeDecodeAndValidateId(raw?: string | null): string | undefined {
  if (!raw) return undefined;
  try {
    const decoded = decodeURIComponent(raw).trim();
    return isSafeDocRouteId(decoded) ? decoded : undefined;
  } catch {
    return undefined;
  }
}

function parseBlockId(hash: string, search: string): string | undefined {
  if (hash) {
    const hashBlockMatch = hash.match(/(?:#|&|\?)block=([^&#]+)/);
    if (hashBlockMatch && hashBlockMatch[1]) {
      const valid = safeDecodeAndValidateId(hashBlockMatch[1]);
      if (valid) return valid;
    }
  }
  if (search) {
    try {
      const raw = new URLSearchParams(search).get('block');
      if (raw) {
        const trimmed = raw.trim();
        if (isSafeDocRouteId(trimmed)) return trimmed;
        const decoded = safeDecodeAndValidateId(trimmed);
        if (decoded) return decoded;
      }
    } catch {
      // 忽略無效查詢字串
    }
  }
  return undefined;
}

/**
 * 從 location 物件解析文件路由（支援新 Path URL 並 100% 向後相容舊 Hash / Query 連結）
 * 優先序：
 * 1. Hash 顯式指定 #/share/{id} 或 #doc={id}（確保任意頁面切換 #doc=B 時即時生效）
 * 2. Pathname 匹配 /doc/{id} 或 /share/{id}
 * 3. Query 參數 ?doc={id}
 */
export function parseDocRoute(
  loc?: { pathname?: string; search?: string; hash?: string } | null
): ParsedDocRoute | null {
  if (!loc) return null;
  const pathname = typeof loc.pathname === 'string' ? loc.pathname : '';
  const search = typeof loc.search === 'string' ? loc.search : '';
  const hash = typeof loc.hash === 'string' ? loc.hash : '';

  let docId: string | undefined;

  // 1. Hash 顯式指定 #/share/{id} 或 #doc={id}
  if (hash.startsWith('#/share/')) {
    const shareMatch = hash.match(/^#\/share\/([^?&#/]+)\/?(?:[?&].*)?$/);
    docId = shareMatch ? safeDecodeAndValidateId(shareMatch[1]) : undefined;
    if (!docId) return null;
  } else if (/(?:^#|&)doc=/.test(hash)) {
    const hashDocMatch = hash.match(/(?:^#|&)doc=([^&#]+)/);
    docId = hashDocMatch ? safeDecodeAndValidateId(hashDocMatch[1]) : undefined;
    if (!docId) return null;
  }

  // 2. Pathname 匹配 /doc/{id} 或 /share/{id}
  if (!docId && pathname) {
    const pathMatch = pathname.match(DOC_PATHNAME_RE);
    if (pathMatch && isSafeDocRouteId(pathMatch[1])) {
      docId = pathMatch[1];
    }
  }

  // 3. Query 參數 ?doc={id}
  if (!docId && search) {
    try {
      const rawDoc = new URLSearchParams(search).get('doc');
      if (rawDoc) {
        const trimmed = rawDoc.trim();
        if (isSafeDocRouteId(trimmed)) {
          docId = trimmed;
        }
      }
    } catch {
      // 忽略無效查詢字串
    }
  }

  if (!docId) return null;

  const blockId = parseBlockId(hash, search);
  return blockId ? { docId, blockId } : { docId };
}

/**
 * 判斷指定 location 是否指向文件路由
 */
export function isDocRouteLocation(
  loc?: { pathname?: string; search?: string; hash?: string } | null
): boolean {
  return parseDocRoute(loc) !== null;
}
