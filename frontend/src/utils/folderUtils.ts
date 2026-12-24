import { DocSummary, Folder } from '../types';

export interface FolderColorPreset {
  id: string;
  label: string;
  value: string;
}

export const FOLDER_COLOR_PRESETS: FolderColorPreset[] = [
  { id: 'default', label: '預設', value: '' },
  { id: 'blue', label: '晴空藍', value: '#2080f0' },
  { id: 'pink', label: '珊瑚粉', value: '#e11d48' },
  { id: 'green', label: '翡翠綠', value: '#10b981' },
  { id: 'purple', label: '紫羅蘭', value: '#8b5cf6' },
  { id: 'yellow', label: '琥珀黃', value: '#f59e0b' },
  { id: 'cyan', label: '湖水青', value: '#0ea5e9' },
  { id: 'gray', label: '霧感灰', value: '#71717a' },
];

export const FOLDER_ICON_PRESETS: Array<{ value: string; label: string }> = [
  { value: '', label: '預設' },
  { value: '📁', label: '資料夾' },
  { value: '📂', label: '展開夾' },
  { value: '💼', label: '工作' },
  { value: '🚀', label: '專案' },
  { value: '📚', label: '知識庫' },
  { value: '💡', label: '靈感' },
  { value: '🎨', label: '設計' },
  { value: '🧩', label: '模組' },
  { value: '🔒', label: '私密' },
  { value: '⭐', label: '重點' },
  { value: '🌿', label: '生活' },
];

/**
 * 將父資料夾 ID 去除前後空白，並將 ""、"folder-root"、"root" 統一正規化為 ""（頂層）。
 */
export function normalizeFolderParentId(id?: string | null): string {
  if (!id) return '';
  const trimmed = id.trim();
  if (!trimmed || trimmed === 'folder-root' || trimmed === 'root') return '';
  return trimmed;
}

/**
 * 判斷資料夾排序值是否為合法有限正數（order > 0）。
 */
export function hasPositiveFolderOrder(order?: number): boolean {
  return typeof order === 'number' && Number.isFinite(order) && order > 0;
}

/**
 * 嚴格弱序（Strict Weak Ordering）資料夾比較器，與後端 sortFoldersStable 數學同構：
 * 1. 具有限正數 order > 0 者排於前方，依 a.order - b.order 升序；
 * 2. 未指派（!Number.isFinite(order) || order <= 0）者排於後方；
 * 3. 同權重回傳 0，由穩定排序保留原始相對順序。
 */
export function compareFoldersStable(
  a: Pick<Folder, 'order'>,
  b: Pick<Folder, 'order'>
): number {
  const aValid = hasPositiveFolderOrder(a?.order);
  const bValid = hasPositiveFolderOrder(b?.order);
  if (aValid && bValid) {
    return (a.order as number) - (b.order as number);
  }
  if (aValid !== bValid) {
    return aValid ? -1 : 1;
  }
  return 0;
}

/**
 * 以嚴格弱序穩定排序資料夾陣列（不 mutate 原陣列）。
 */
export function sortFoldersStable<T extends Pick<Folder, 'order'>>(
  folders?: readonly T[] | null
): T[] {
  if (!Array.isArray(folders) || folders.length === 0) return [];
  if (folders.length === 1) return [folders[0]];
  return folders.slice().sort(compareFoldersStable);
}

export function cleanActiveFolders(folders?: readonly Folder[] | null): Folder[] {
  if (!Array.isArray(folders) || folders.length === 0) return [];
  return sortFoldersStable(
    folders.filter(
      (f) =>
        Boolean(f) &&
        Boolean(f.id) &&
        f.id !== 'folder-root' &&
        f.name !== '根目錄' &&
        (!f.deletedAt || f.deletedAt <= 0)
    )
  );
}

/**
 * 取得指定父層底下的活躍兄弟資料夾，依嚴格弱序穩定排序，供拖放與重排計算共用。
 */
export function getSortedSiblingFolders(
  folders: readonly Folder[] | undefined | null,
  parentId?: string | null
): Folder[] {
  const targetParent = normalizeFolderParentId(parentId);
  return cleanActiveFolders(folders).filter(
    (f) => normalizeFolderParentId(f.parentId) === targetParent
  );
}

export function buildFolderHierarchy(folders?: readonly Folder[] | null): {
  rootFolders: Folder[];
  childrenMap: Record<string, Folder[]>;
  folderMap: Record<string, Folder>;
} {
  const clean = cleanActiveFolders(folders);
  const folderMap: Record<string, Folder> = {};
  for (const f of clean) {
    folderMap[f.id] = f;
  }

  const rootFolders: Folder[] = [];
  const childrenMap: Record<string, Folder[]> = {};
  for (const f of clean) {
    const pid = normalizeFolderParentId(f.parentId);
    if (!pid || !folderMap[pid] || pid === f.id) {
      rootFolders.push(f);
    } else {
      if (!childrenMap[pid]) childrenMap[pid] = [];
      childrenMap[pid].push(f);
    }
  }

  return { rootFolders, childrenMap, folderMap };
}

/**
 * 收集指定資料夾底下的所有子孫資料夾 ID（不含自身，且具備環狀參照防護）。
 */
export function collectDescendantFolderIds(folders: Folder[], rootFolderId: string): Set<string> {
  const { childrenMap } = buildFolderHierarchy(folders);
  const result = new Set<string>();
  const queue = [...(childrenMap[rootFolderId] || []).map((c) => c.id)];

  while (queue.length > 0) {
    const curr = queue.shift()!;
    if (curr === rootFolderId || result.has(curr)) continue;
    result.add(curr);
    for (const child of childrenMap[curr] || []) {
      if (!result.has(child.id)) {
        queue.push(child.id);
      }
    }
  }
  return result;
}

/**
 * 取得通往目標資料夾的所有祖先 ID（由根至父），供編輯／新增子資料夾時自動展開路徑。
 */
export function getAncestorFolderIds(folders: Folder[], folderId: string): string[] {
  const { folderMap } = buildFolderHierarchy(folders);
  const ancestors: string[] = [];
  const visited = new Set<string>([folderId]);
  let curr = folderMap[folderId]?.parentId ? normalizeFolderParentId(folderMap[folderId].parentId) : '';

  while (curr && !visited.has(curr) && folderMap[curr]) {
    visited.add(curr);
    ancestors.unshift(curr);
    curr = folderMap[curr].parentId ? normalizeFolderParentId(folderMap[curr].parentId) : '';
  }
  return ancestors;
}

export function computeFolderDeletionStats(
  folders: Folder[],
  docMeta: Record<string, DocSummary>,
  folderId: string
): {
  directChildCount: number;
  subFolderCount: number;
  directDocCount: number;
  totalDocCount: number;
} {
  const clean = cleanActiveFolders(folders);
  const descendantSet = collectDescendantFolderIds(clean, folderId);
  const subtreeSet = new Set<string>([folderId, ...descendantSet]);
  const directChildCount = clean.filter((f) => normalizeFolderParentId(f.parentId) === folderId).length;

  let directDocCount = 0;
  let totalDocCount = 0;
  for (const d of Object.values(docMeta || {})) {
    if (!d || (d.deletedAt && d.deletedAt > 0) || d.isSubDoc || d.parentDocId) continue;
    const fId = normalizeFolderParentId(d.folderId);
    if (fId === folderId) {
      directDocCount += 1;
    }
    if (subtreeSet.has(fId)) {
      totalDocCount += 1;
    }
  }

  return {
    directChildCount,
    subFolderCount: descendantSet.size,
    directDocCount,
    totalDocCount,
  };
}
