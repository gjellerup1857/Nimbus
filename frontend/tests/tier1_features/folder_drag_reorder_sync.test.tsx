import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { h, render } from 'preact';
import { act } from 'preact/test-utils';
import '../test_helpers';
import { createMockDocument } from '../test_helpers';
import {
  compareFoldersStable,
  sortFoldersStable,
  cleanActiveFolders,
} from '../../src/utils/folderUtils';
import { Sidebar, computeReorderedFolderIds } from '../../src/components/Layout/Sidebar';
import { FileExplorer } from '../../src/components/Explorer/FileExplorer';
import { MobileHomeView } from '../../src/components/Mobile/MobileHomeView';
import { App } from '../../src/app';
import { ApiService } from '../../src/services/api';
import { LocalDocStore } from '../../src/services/idb';
import { token, currentUser, currentWorkspaceId } from '../../src/state/auth';
import {
  workspaceMeta,
  currentDoc,
  currentDocRole,
  sharedDocsCache,
  knownSubDocIds,
  resetWorkspaceDocCaches,
  resetFolderReorderQueueForTest,
  applyLocalFolderCreate,
  applyLocalFolderUpdate,
  applyLocalFoldersReorder,
  enqueueFolderReorder,
  hasPendingFolderReorder,
  getWorkspaceFolderMutationSeq,
} from '../../src/state/docs';
import {
  activeView,
  activeFolderId,
  activeTag,
  customWorkspaceTags,
  openTabs,
  activeTabId,
  sidebarCollapsed,
  editorLeftSidebarMode,
  isSharedDocView,
  breakpoint,
  viewportWidth,
  mobileExplorerView,
  STARRED_STORAGE_KEY,
  syncStarredDocsFromStorage,
  toastMessage,
  showWorkspaceSettingsModal,
  settingsTargetMenu,
} from '../../src/state/ui';
import { resetPluginsStateForTest } from '../../src/state/plugins';
import { resetNotificationsState } from '../../src/state/notifications';
import type { DocSummary, Folder } from '../../src/types';

const WORKSPACE_ID = 'ws-folder-drag-reorder-test';

interface MockDataTransfer {
  effectAllowed: string;
  dropEffect: string;
  setData: (type: string, val: string) => void;
  getData: (type: string) => string;
}

function createMockDataTransfer(initial?: Record<string, string>): MockDataTransfer {
  const store = new Map<string, string>(Object.entries(initial || {}));
  return {
    effectAllowed: 'all',
    dropEffect: 'none',
    setData(type: string, val: string) {
      store.set(type, val);
    },
    getData(type: string) {
      return store.get(type) || '';
    },
  };
}

function createDragEvent(
  type: 'dragstart' | 'dragover' | 'dragleave' | 'drop' | 'dragend',
  options?: {
    clientY?: number;
    dataTransfer?: MockDataTransfer;
    relatedTarget?: EventTarget | null;
  }
): DragEvent {
  const evt = new Event(type, { bubbles: true, cancelable: true }) as DragEvent;
  if (typeof options?.clientY === 'number') {
    Object.defineProperty(evt, 'clientY', { value: options.clientY, configurable: true });
  } else {
    Object.defineProperty(evt, 'clientY', { value: 0, configurable: true });
  }
  Object.defineProperty(evt, 'dataTransfer', {
    value: options?.dataTransfer ?? createMockDataTransfer(),
    configurable: true,
  });
  if (options && 'relatedTarget' in options) {
    Object.defineProperty(evt, 'relatedTarget', {
      value: options.relatedTarget ?? null,
      configurable: true,
    });
  }
  return evt;
}

function createDeferred<T>() {
  let resolve!: (value: T | PromiseLike<T>) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flushMicrotasks(rounds = 8): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function getSidebarFolderRowEls(root: HTMLElement): HTMLElement[] {
  return Array.from(
    root.querySelectorAll('.nraft-sidebar__folder-row[data-folder-id]')
  ) as HTMLElement[];
}

function getSidebarFolderRowIds(root: HTMLElement): string[] {
  return getSidebarFolderRowEls(root)
    .map((el) => el.getAttribute('data-folder-id') || '')
    .filter(Boolean);
}

function getSidebarFolderRowById(root: HTMLElement, folderId: string): HTMLElement | null {
  return root.querySelector(
    `.nraft-sidebar__folder-row[data-folder-id="${folderId}"]`
  ) as HTMLElement | null;
}

function getUncategorizedRow(root: HTMLElement): HTMLElement | null {
  const rows = Array.from(root.querySelectorAll('.nraft-sidebar__folder-row')) as HTMLElement[];
  return rows.find((el) => !el.hasAttribute('data-folder-id') && el.textContent?.includes('未分類')) || null;
}

/**
 * 依目前 DOM 排列次序為所有自訂資料夾列套用遞增的模擬 getBoundingClientRect，
 * 以便精準測試上半區（before）與下半區（after）座標落點計算。
 */
function bindDynamicFolderRowRects(root: HTMLElement, rowHeight = 32, startTop = 100): void {
  const rows = getSidebarFolderRowEls(root);
  rows.forEach((row, idx) => {
    const top = startTop + idx * rowHeight;
    const rect: DOMRect = {
      x: 12,
      y: top,
      top,
      left: 12,
      width: 220,
      height: rowHeight,
      bottom: top + rowHeight,
      right: 232,
      toJSON: () => ({}),
    };
    vi.spyOn(row, 'getBoundingClientRect').mockReturnValue(rect);
  });
}

async function performFolderDragDrop(
  root: HTMLElement,
  draggedId: string,
  targetId: string,
  position: 'before' | 'after'
): Promise<void> {
  bindDynamicFolderRowRects(root);
  const sourceRow = getSidebarFolderRowById(root, draggedId);
  const targetRow = getSidebarFolderRowById(root, targetId);
  expect(sourceRow).toBeTruthy();
  expect(targetRow).toBeTruthy();

  const rect = targetRow!.getBoundingClientRect();
  const clientY = position === 'before' ? rect.top + 4 : rect.bottom - 4;
  const dt = createMockDataTransfer();

  await act(async () => {
    sourceRow!.dispatchEvent(createDragEvent('dragstart', { dataTransfer: dt }));
  });
  await act(async () => {
    targetRow!.dispatchEvent(createDragEvent('dragover', { clientY, dataTransfer: dt }));
  });
  expect(targetRow!.getAttribute('data-drop-position')).toBe(position);

  await act(async () => {
    targetRow!.dispatchEvent(createDragEvent('drop', { clientY, dataTransfer: dt }));
  });
  await act(async () => {
    sourceRow!.dispatchEvent(createDragEvent('dragend', { dataTransfer: dt }));
  });
}

/**
 * 訂閱 workspaceMeta.value 的 Sidebar 測試宿主，忠實還原 App.tsx 的 props 傳遞行為。
 */
function SidebarHost({
  onSelectDoc = () => {},
  onNewDoc = () => {},
  onCreateFolder = () => {},
  onDeleteFolder = () => {},
}: {
  onSelectDoc?: (id: string) => void;
  onNewDoc?: (folderId?: string) => void;
  onCreateFolder?: (name: string, parentId?: string) => void;
  onDeleteFolder?: (id: string) => void;
}) {
  const meta = workspaceMeta.value;
  return (
    <Sidebar
      folders={meta?.folders || []}
      docMeta={meta?.docMeta || {}}
      currentWorkspaceId={currentWorkspaceId.value || meta?.workspaceId || ''}
      onSelectDoc={onSelectDoc}
      onNewDoc={onNewDoc}
      onCreateFolder={onCreateFolder}
      onDeleteFolder={onDeleteFolder}
    />
  );
}

/**
 * 建立模擬有狀態的後端 reorderFolders：比照 Go ReorderFolders 更新同層 1-based order 並以嚴格弱序回傳。
 */
function createStatefulReorderMock(initialServerFolders: Folder[]) {
  let serverFolders: Folder[] = JSON.parse(JSON.stringify(initialServerFolders));
  const spy = vi
    .spyOn(ApiService, 'reorderFolders')
    .mockImplementation(async (_wsId: string, parentId: string, orderedFolderIds: string[]) => {
      const normParent = (pid?: string | null) => {
        const t = (pid || '').trim();
        return !t || t === 'folder-root' || t === 'root' ? '' : t;
      };
      const targetParent = normParent(parentId);
      const siblings = cleanActiveFolders(serverFolders).filter(
        (f) => normParent(f.parentId) === targetParent
      );
      const siblingIds = new Set(siblings.map((f) => f.id));
      const finalIds: string[] = [];
      const seen = new Set<string>();
      for (const id of orderedFolderIds) {
        if (siblingIds.has(id) && !seen.has(id)) {
          seen.add(id);
          finalIds.push(id);
        }
      }
      for (const s of siblings) {
        if (!seen.has(s.id)) {
          seen.add(s.id);
          finalIds.push(s.id);
        }
      }
      const orderMap = new Map(finalIds.map((id, idx) => [id, idx + 1]));
      serverFolders = sortFoldersStable(
        serverFolders.map((f) =>
          (!f.deletedAt || f.deletedAt <= 0) &&
          f.id !== 'folder-root' &&
          f.name !== '根目錄' &&
          normParent(f.parentId) === targetParent &&
          orderMap.has(f.id)
            ? { ...f, order: orderMap.get(f.id)! }
            : f
        )
      );
      return {
        status: 'ok',
        folders: cleanActiveFolders(serverFolders).map((f) => ({ ...f })),
      };
    });
  return {
    spy,
    getServerFolders: () => serverFolders.map((f) => ({ ...f })),
  };
}

describe('資料夾原子拖曳重排、序列化佇列與全站多視圖排序同步回歸測試', () => {
  let container: HTMLDivElement;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    localStorage.clear();
    if (typeof window !== 'undefined') {
      window.location.hash = '';
    }

    vi.restoreAllMocks();
    resetFolderReorderQueueForTest();
    resetWorkspaceDocCaches();
    resetPluginsStateForTest();
    resetNotificationsState();

    viewportWidth.value = 1280;
    breakpoint.value = 'desktop';
    mobileExplorerView.value = 'home';
    sidebarCollapsed.value = false;
    editorLeftSidebarMode.value = 'document';
    isSharedDocView.value = false;
    currentDocRole.value = 'owner';
    activeView.value = 'explorer';
    activeFolderId.value = 'all';
    activeTag.value = null;
    customWorkspaceTags.value = [];
    openTabs.value = [{ id: 'tab-all', title: '所有文件', type: 'all', closable: false }];
    activeTabId.value = 'tab-all';
    toastMessage.value = null;
    showWorkspaceSettingsModal.value = false;
    settingsTargetMenu.value = null;
    knownSubDocIds.value = new Set();
    sharedDocsCache.value = {};
    currentDoc.value = null;

    localStorage.setItem(STARRED_STORAGE_KEY, JSON.stringify({}));
    syncStarredDocsFromStorage();

    token.value = 'test-jwt-token';
    currentWorkspaceId.value = WORKSPACE_ID;
    currentUser.value = {
      id: 'usr-tester',
      email: 'tester@nraft.do',
      displayName: 'Tester',
      workspaces: [WORKSPACE_ID],
    } as any;
    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '資料夾排序測試空間',
      ownerEmail: 'tester@nraft.do',
      folders: [],
      docMeta: {},
      settings: {},
    } as any;

    vi.spyOn(ApiService, 'listWorkspaces').mockResolvedValue([
      {
        id: WORKSPACE_ID,
        name: '資料夾排序測試空間',
        type: 'personal',
        role: 'owner',
        memberCount: 1,
      } as any,
    ]);
  });

  afterEach(() => {
    render(null, container);
    if (container.parentNode) {
      container.parentNode.removeChild(container);
    }
    resetFolderReorderQueueForTest();
    vi.useRealTimers();
    vi.restoreAllMocks();

    currentDoc.value = null;
    token.value = null;
    activeTag.value = null;
    activeFolderId.value = 'all';
    activeView.value = 'explorer';
    toastMessage.value = null;
    localStorage.clear();
  });

  // =========================================================================
  // 1. 純函式邊界
  // =========================================================================
  it('TC-FOLDER-01: sortFoldersStable、cleanActiveFolders（歷史 order:0 置後且嚴格傳遞）與 computeReorderedFolderIds 邊界覆蓋', () => {
    // 1a. sortFoldersStable 不 mutate 原陣列，歷史 order<=0 / NaN / undefined 置於正數後且保留相對原序
    const rawList: Folder[] = [
      { id: 'legacy-1', name: '舊A', order: 0 },
      { id: 'ord-3', name: '三', order: 3 },
      { id: 'legacy-neg', name: '負數', order: -2 },
      { id: 'ord-1a', name: '一A', order: 1 },
      { id: 'legacy-nan', name: 'NaN', order: Number.NaN },
      { id: 'ord-1b', name: '一B', order: 1 },
      { id: 'legacy-undef', name: '未設' },
      { id: 'ord-2', name: '二', order: 2 },
    ];
    const snapshotBefore = rawList.map((f) => f.id);
    const sorted = sortFoldersStable(rawList);
    expect(rawList.map((f) => f.id)).toEqual(snapshotBefore);
    expect(sorted.map((f) => f.id)).toEqual([
      'ord-1a',
      'ord-1b',
      'ord-2',
      'ord-3',
      'legacy-1',
      'legacy-neg',
      'legacy-nan',
      'legacy-undef',
    ]);

    // 1b. 驗證 compareFoldersStable 嚴格弱序傳遞性、反自反與反對稱
    const samples: Array<Pick<Folder, 'order'>> = [
      { order: 1 },
      { order: 1 },
      { order: 2.5 },
      { order: 10 },
      { order: 0 },
      { order: -5 },
      { order: Number.NaN },
      { order: Number.POSITIVE_INFINITY },
      { order: undefined },
    ];
    for (const a of samples) {
      expect(compareFoldersStable(a, a)).toBe(0);
      for (const b of samples) {
        const ab = compareFoldersStable(a, b);
        const ba = compareFoldersStable(b, a);
        expect(Math.sign(ab) + Math.sign(ba)).toBe(0);
        for (const c of samples) {
          const bc = compareFoldersStable(b, c);
          const ac = compareFoldersStable(a, c);
          if (ab < 0 && bc < 0) expect(ac).toBeLessThan(0);
          if (ab === 0 && bc === 0) expect(ac).toBe(0);
          if (ab <= 0 && bc <= 0) expect(ac).toBeLessThanOrEqual(0);
        }
      }
    }

    // 1c. cleanActiveFolders 過濾 folder-root / 根目錄 / deletedAt > 0 並穩定排序
    const dirtyFolders: Folder[] = [
      { id: 'folder-root', name: '未分類', order: 1 },
      { id: 'legacy-x', name: '舊X', order: 0 },
      { id: 'f-root-cn', name: '根目錄', order: 1 },
      { id: 'f-deleted', name: '已刪除', order: 1, deletedAt: 1700000001 },
      { id: 'f-b', name: 'B', order: 2 },
      { id: 'legacy-y', name: '舊Y', order: 0 },
      { id: 'f-a', name: 'A', order: 1 },
      { id: '', name: '空ID', order: 1 },
    ];
    expect(cleanActiveFolders(dirtyFolders).map((f) => f.id)).toEqual([
      'f-a',
      'f-b',
      'legacy-x',
      'legacy-y',
    ]);

    // 1d. computeReorderedFolderIds 全分支驗證
    const siblings = [{ id: 'A' }, { id: 'B' }, { id: 'C' }, { id: 'D' }];
    // before / after 雙向拖放
    expect(computeReorderedFolderIds(siblings, 'A', 'C', 'after')).toEqual(['B', 'C', 'A', 'D']);
    expect(computeReorderedFolderIds(siblings, 'A', 'C', 'before')).toEqual(['B', 'A', 'C', 'D']);
    expect(computeReorderedFolderIds(siblings, 'D', 'B', 'before')).toEqual(['A', 'D', 'B', 'C']);
    expect(computeReorderedFolderIds(siblings, 'D', 'B', 'after')).toEqual(['A', 'B', 'D', 'C']);
    // 無座標 null 回退
    expect(computeReorderedFolderIds(siblings, 'A', 'C', null)).toEqual(['B', 'C', 'A', 'D']);
    expect(computeReorderedFolderIds(siblings, 'D', 'B', null)).toEqual(['A', 'D', 'B', 'C']);
    // 同位 / 無變化回傳 null
    expect(computeReorderedFolderIds(siblings, 'A', 'B', 'before')).toBeNull();
    expect(computeReorderedFolderIds(siblings, 'B', 'A', 'after')).toBeNull();
    expect(computeReorderedFolderIds(siblings, 'C', 'D', 'before')).toBeNull();
    // 自身 / 不存在 / 長度不足回傳 null
    expect(computeReorderedFolderIds(siblings, 'B', 'B', 'before')).toBeNull();
    expect(computeReorderedFolderIds(siblings, 'MISSING', 'B', 'after')).toBeNull();
    expect(computeReorderedFolderIds(siblings, 'A', 'MISSING', 'before')).toBeNull();
    expect(computeReorderedFolderIds([{ id: 'ONLY' }], 'ONLY', 'ONLY', 'after')).toBeNull();
    expect(computeReorderedFolderIds([], 'A', 'B', 'after')).toBeNull();
  });

  // =========================================================================
  // 2. 連續 5 次拖曳不打亂（直接重現原 Bug 條件）
  // =========================================================================
  it('TC-FOLDER-02: 物理順序與 order 錯位且含軟刪除資料夾時，連續 5 次雙向拖曳 100% 精準排序不回彈打亂', async () => {
    const scrambledInitial: Folder[] = [
      { id: 'f-3', name: 'AI', parentId: '', order: 3 },
      { id: 'f-deleted', name: '已刪除干擾項', parentId: '', order: 1, deletedAt: 1700000000000 },
      { id: 'f-1', name: 'NativePay', parentId: '', order: 1 },
      { id: 'folder-root', name: '根目錄', parentId: '', order: 0 },
      { id: 'f-5', name: '證據', parentId: '', order: 5 },
      { id: 'f-2', name: '新韻', parentId: '', order: 2 },
      { id: 'f-4', name: '產品開發', parentId: '', order: 4 },
    ];

    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '連續拖曳測試空間',
      folders: scrambledInitial,
      docMeta: {},
      settings: {},
    } as any;

    const { spy: reorderSpy } = createStatefulReorderMock(scrambledInitial);

    await act(async () => {
      render(<SidebarHost />, container);
    });

    // 初始 DOM 應嚴格依 order 升序並排除 folder-root 與已軟刪除資料夾
    expect(getSidebarFolderRowIds(container)).toEqual(['f-1', 'f-2', 'f-3', 'f-4', 'f-5']);

    const dragSteps: Array<{
      label: string;
      draggedId: string;
      targetId: string;
      position: 'before' | 'after';
      expected: string[];
    }> = [
      {
        label: '第1次：跨多格下拖 after (f-1 -> f-4 after)',
        draggedId: 'f-1',
        targetId: 'f-4',
        position: 'after',
        expected: ['f-2', 'f-3', 'f-4', 'f-1', 'f-5'],
      },
      {
        label: '第2次：跨多格上拖 before (f-5 -> f-2 before)',
        draggedId: 'f-5',
        targetId: 'f-2',
        position: 'before',
        expected: ['f-5', 'f-2', 'f-3', 'f-4', 'f-1'],
      },
      {
        label: '第3次：相鄰交換下拖 after (f-2 -> f-3 after)',
        draggedId: 'f-2',
        targetId: 'f-3',
        position: 'after',
        expected: ['f-5', 'f-3', 'f-2', 'f-4', 'f-1'],
      },
      {
        label: '第4次：相鄰交換上拖 before (f-1 -> f-4 before)',
        draggedId: 'f-1',
        targetId: 'f-4',
        position: 'before',
        expected: ['f-5', 'f-3', 'f-2', 'f-1', 'f-4'],
      },
      {
        label: '第5次：下拖 before 居中插位 (f-5 -> f-1 before)',
        draggedId: 'f-5',
        targetId: 'f-1',
        position: 'before',
        expected: ['f-3', 'f-2', 'f-5', 'f-1', 'f-4'],
      },
    ];

    for (const step of dragSteps) {
      await performFolderDragDrop(container, step.draggedId, step.targetId, step.position);
      // 樂觀 0ms 即時斷言
      expect(getSidebarFolderRowIds(container), `${step.label}（樂觀即時）`).toEqual(step.expected);

      // 等待 API 回應落盤定錨後再斷言絕不回彈
      await act(async () => {
        await flushMicrotasks(12);
      });
      expect(getSidebarFolderRowIds(container), `${step.label}（API 落盤後）`).toEqual(step.expected);

      const activeNow = cleanActiveFolders(workspaceMeta.value?.folders);
      expect(activeNow.map((f) => f.id)).toEqual(step.expected);
      expect(activeNow.map((f) => f.order)).toEqual([1, 2, 3, 4, 5]);
    }

    expect(reorderSpy).toHaveBeenCalledTimes(5);
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(false);
  });

  // =========================================================================
  // 3. 序列化合併佇列與慢速／亂序回應防倒蓋 + 最終失敗 getMeta 校正
  // =========================================================================
  it('TC-FOLDER-03: 序列化合併佇列 maxInFlight=1、過期舊回應不倒蓋本地狀態，最終失敗顯示錯誤 toast 並由 getMeta 校正', async () => {
    const initialFolders: Folder[] = [
      { id: 'f-a', name: 'A', parentId: '', order: 1 },
      { id: 'f-b', name: 'B', parentId: '', order: 2 },
      { id: 'f-c', name: 'C', parentId: '', order: 3 },
      { id: 'f-d', name: 'D', parentId: '', order: 4 },
    ];
    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '佇列測試空間',
      folders: initialFolders,
      docMeta: {},
      settings: {},
    } as any;

    let inFlight = 0;
    let maxInFlight = 0;
    const sentPayloads: string[][] = [];
    const deferreds: Array<ReturnType<typeof createDeferred<{ status: string; folders?: Folder[] }>>> = [];

    const reorderSpy = vi
      .spyOn(ApiService, 'reorderFolders')
      .mockImplementation((_wsId, _parentId, orderedIds) => {
        inFlight += 1;
        maxInFlight = Math.max(maxInFlight, inFlight);
        sentPayloads.push([...orderedIds]);
        const d = createDeferred<{ status: string; folders?: Folder[] }>();
        deferreds.push(d);
        return d.promise.finally(() => {
          inFlight -= 1;
        });
      });

    const seq1 = ['f-b', 'f-a', 'f-c', 'f-d'];
    const seq2 = ['f-c', 'f-b', 'f-a', 'f-d'];
    const seq3 = ['f-d', 'f-c', 'f-b', 'f-a'];
    const seq4 = ['f-c', 'f-d', 'f-a', 'f-b'];

    // 第 1 次發起並掛起
    const p1 = enqueueFolderReorder(WORKSPACE_ID, '', seq1);
    expect(reorderSpy).toHaveBeenCalledTimes(1);
    expect(inFlight).toBe(1);
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(true);

    // 飛行期間快速連續觸發第 2、3、4 次
    const p2 = enqueueFolderReorder(WORKSPACE_ID, '', seq2);
    const p3 = enqueueFolderReorder(WORKSPACE_ID, '', seq3);
    const p4 = enqueueFolderReorder(WORKSPACE_ID, '', seq4);

    // 飛行中僅允許 1 支請求，本地立即呈現第 4 次順序
    expect(reorderSpy).toHaveBeenCalledTimes(1);
    expect(maxInFlight).toBe(1);
    expect(cleanActiveFolders(workspaceMeta.value?.folders).map((f) => f.id)).toEqual(seq4);

    // 第 1 次刻意回傳過期舊順序（原始 A, B, C, D）
    deferreds[0].resolve({
      status: 'ok',
      folders: [
        { id: 'f-a', name: 'A', parentId: '', order: 1 },
        { id: 'f-b', name: 'B', parentId: '', order: 2 },
        { id: 'f-c', name: 'C', parentId: '', order: 3 },
        { id: 'f-d', name: 'D', parentId: '', order: 4 },
      ],
    });
    await flushMicrotasks(12);

    // 本地狀態絕不被過期舊回應倒蓋，並自動合併第 2/3 次、緊接送出第 4 次！
    expect(cleanActiveFolders(workspaceMeta.value?.folders).map((f) => f.id)).toEqual(seq4);
    expect(reorderSpy).toHaveBeenCalledTimes(2);
    expect(sentPayloads).toEqual([seq1, seq4]);
    expect(maxInFlight).toBe(1);

    // 第 2 支請求（第 4 次快照）成功落盤定錨
    deferreds[1].resolve({
      status: 'ok',
      folders: seq4.map((id, idx) => ({
        id,
        name: id.slice(-1).toUpperCase(),
        parentId: '',
        order: idx + 1,
      })),
    });
    const outcomes = await Promise.all([p1, p2, p3, p4]);
    expect(outcomes).toEqual([true, true, true, true]);
    expect(maxInFlight).toBe(1);
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(false);
    expect(cleanActiveFolders(workspaceMeta.value?.folders).map((f) => f.id)).toEqual(seq4);

    // Part B: 驗證最終次失敗時彈出錯誤 toast 並透過 ApiService.getMeta 校正（非過期本地快照）
    const serverAuthoritativeFolders: Folder[] = [
      { id: 'f-d', name: 'D', parentId: '', order: 1 },
      { id: 'f-b', name: 'B', parentId: '', order: 2 },
      { id: 'f-a', name: 'A', parentId: '', order: 3 },
      { id: 'f-c', name: 'C', parentId: '', order: 4 },
    ];
    const getMetaSpy = vi.spyOn(ApiService, 'getMeta').mockResolvedValue({
      workspaceId: WORKSPACE_ID,
      name: '佇列測試空間',
      folders: serverAuthoritativeFolders,
      docMeta: {},
      settings: {},
    } as any);

    const failPromise = enqueueFolderReorder(WORKSPACE_ID, '', ['f-a', 'f-b', 'f-c', 'f-d']);
    expect(deferreds).toHaveLength(3);
    deferreds[2].reject(new Error('伺服器暫時不可用'));

    const failOutcome = await failPromise;
    expect(failOutcome).toBe(false);
    expect(toastMessage.value?.text).toContain('資料夾排序儲存失敗');
    expect(toastMessage.value?.text).toContain('伺服器暫時不可用');
    expect(getMetaSpy).toHaveBeenCalledTimes(1);
    expect(getMetaSpy).toHaveBeenCalledWith(WORKSPACE_ID);
    expect(cleanActiveFolders(workspaceMeta.value?.folders).map((f) => f.id)).toEqual([
      'f-d',
      'f-b',
      'f-a',
      'f-c',
    ]);
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(false);
  });

  // =========================================================================
  // 4. MutationSeq 與 hasPendingFolderReorder 競態防護
  // =========================================================================
  it('TC-FOLDER-04: hasPendingFolderReorder 與 MutationSeq 嚴格遞增，並阻擋 App syncLatestMeta 舊輪詢倒蓋本地排序', async () => {
    const initialFolders: Folder[] = [
      { id: 'f-1', name: '一', parentId: '', order: 1 },
      { id: 'f-2', name: '二', parentId: '', order: 2 },
      { id: 'f-3', name: '三', parentId: '', order: 3 },
    ];
    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '競態防護空間',
      folders: initialFolders,
      docMeta: {},
      settings: {},
    } as any;

    // 4a. 驗證三組本地資料夾異動 helper 均嚴格遞增 MutationSeq
    const seq0 = getWorkspaceFolderMutationSeq();
    applyLocalFolderCreate({ id: 'f-4', name: '四', parentId: '', order: 4 }, WORKSPACE_ID, false);
    const seq1 = getWorkspaceFolderMutationSeq();
    expect(seq1).toBeGreaterThan(seq0);

    applyLocalFolderUpdate(
      { id: 'f-4', name: '四（更新）', parentId: '', order: 4 },
      WORKSPACE_ID,
      false
    );
    const seq2 = getWorkspaceFolderMutationSeq();
    expect(seq2).toBeGreaterThan(seq1);

    applyLocalFoldersReorder(WORKSPACE_ID, '', ['f-3', 'f-1', 'f-2', 'f-4'], { broadcast: false });
    const seq3 = getWorkspaceFolderMutationSeq();
    expect(seq3).toBeGreaterThan(seq2);

    // 4b. 驗證請求飛行期間 hasPendingFolderReorder 為 true，完成後變 false
    const deferredReorder = createDeferred<{ status: string; folders?: Folder[] }>();
    vi.spyOn(ApiService, 'reorderFolders').mockReturnValueOnce(deferredReorder.promise);

    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(false);
    const pReorder = enqueueFolderReorder(WORKSPACE_ID, '', ['f-4', 'f-3', 'f-2', 'f-1']);
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(true);
    expect(hasPendingFolderReorder('ws-other')).toBe(false);

    deferredReorder.resolve({
      status: 'ok',
      folders: [
        { id: 'f-4', name: '四（更新）', parentId: '', order: 1 },
        { id: 'f-3', name: '三', parentId: '', order: 2 },
        { id: 'f-2', name: '二', parentId: '', order: 3 },
        { id: 'f-1', name: '一', parentId: '', order: 4 },
      ],
    });
    await pReorder;
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(false);

    // 4c. 掛載完整 App 驗證 syncLatestMeta() 在飛行中跳過與在取得過期回應時依 MutationSeq 拒收
    vi.spyOn(LocalDocStore, 'pruneExpiredDocs').mockResolvedValue(0);
    vi.spyOn(LocalDocStore, 'pruneRemovedWorkspaceDocs').mockResolvedValue(0 as any);
    vi.spyOn(LocalDocStore, 'putBatch').mockResolvedValue(undefined);
    vi.spyOn(LocalDocStore, 'putDoc').mockResolvedValue(undefined);
    vi.spyOn(LocalDocStore, 'getDoc').mockResolvedValue(null as any);
    vi.spyOn(LocalDocStore, 'getAllDocs').mockResolvedValue([]);
    vi.spyOn(ApiService, 'getTrash').mockResolvedValue({ docs: [] } as any);
    vi.spyOn(ApiService, 'getRecentDocs').mockResolvedValue([]);
    vi.spyOn(ApiService, 'getGraph').mockResolvedValue({ nodes: [], links: [], backlinks: {} } as any);
    vi.spyOn(ApiService, 'getMindmap').mockResolvedValue(null as any);
    if (typeof (ApiService as any).getSharedWithMeDocs === 'function') {
      vi.spyOn(ApiService as any, 'getSharedWithMeDocs').mockResolvedValue([]);
    }
    if (typeof (ApiService as any).getNotifications === 'function') {
      vi.spyOn(ApiService as any, 'getNotifications').mockResolvedValue({
        notifications: [],
        unreadCount: 0,
      });
    }
    if (typeof (ApiService as any).getReminders === 'function') {
      vi.spyOn(ApiService as any, 'getReminders').mockResolvedValue({ reminders: [] });
    }

    const staleMetaFromServer = {
      workspaceId: WORKSPACE_ID,
      name: '競態防護空間',
      folders: [
        { id: 'f-1', name: '一', parentId: '', order: 1 },
        { id: 'f-2', name: '二', parentId: '', order: 2 },
        { id: 'f-3', name: '三', parentId: '', order: 3 },
      ],
      docMeta: {},
      settings: {},
    };

    const delayedPollDeferred = createDeferred<any>();
    let getMetaCallCount = 0;
    const getMetaSpy = vi.spyOn(ApiService, 'getMeta').mockImplementation(() => {
      getMetaCallCount += 1;
      if (getMetaCallCount === 1) {
        return Promise.resolve(staleMetaFromServer as any);
      }
      return delayedPollDeferred.promise;
    });

    await act(async () => {
      render(<App />, container);
    });
    await act(async () => {
      await flushMicrotasks(20);
    });
    expect(getMetaSpy).toHaveBeenCalledTimes(1);

    // 情境 1：重排請求飛行期間觸發 window focus -> syncLatestMeta 直接跳過，不額外呼叫 getMeta
    const pendingDragDeferred = createDeferred<{ status: string; folders?: Folder[] }>();
    vi.spyOn(ApiService, 'reorderFolders').mockReturnValueOnce(pendingDragDeferred.promise);
    const pendingReorder = enqueueFolderReorder(WORKSPACE_ID, '', ['f-3', 'f-1', 'f-2']);
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(true);

    await act(async () => {
      window.dispatchEvent(new Event('focus'));
      await flushMicrotasks(10);
    });
    expect(getMetaSpy).toHaveBeenCalledTimes(1);

    pendingDragDeferred.resolve({
      status: 'ok',
      folders: [
        { id: 'f-3', name: '三', parentId: '', order: 1 },
        { id: 'f-1', name: '一', parentId: '', order: 2 },
        { id: 'f-2', name: '二', parentId: '', order: 3 },
      ],
    });
    await pendingReorder;
    expect(hasPendingFolderReorder(WORKSPACE_ID)).toBe(false);

    // 情境 2：focus 觸發第 2 次 getMeta（掛起中），期間本地發生新重排（遞增 MutationSeq），
    // 當過期 getMeta 回應抵達時，必須因 MutationSeq 不符被直接丟棄，絕不倒蓋！
    await act(async () => {
      window.dispatchEvent(new Event('focus'));
      await flushMicrotasks(4);
    });
    expect(getMetaSpy).toHaveBeenCalledTimes(2);

    applyLocalFoldersReorder(WORKSPACE_ID, '', ['f-2', 'f-3', 'f-1'], { broadcast: false });
    expect(cleanActiveFolders(workspaceMeta.value?.folders).map((f) => f.id)).toEqual([
      'f-2',
      'f-3',
      'f-1',
    ]);

    delayedPollDeferred.resolve(staleMetaFromServer);
    await act(async () => {
      await flushMicrotasks(15);
    });
    expect(cleanActiveFolders(workspaceMeta.value?.folders).map((f) => f.id)).toEqual([
      'f-2',
      'f-3',
      'f-1',
    ]);
  });

  // =========================================================================
  // 5. 拒絕路徑、生命週期清理與文件拖入保留
  // =========================================================================
  it('TC-FOLDER-05: 拒絕未分類/自身/跨父層拖放、dragleave 子元素不閃爍與 dragend 清零，且保留文件拖入自訂資料夾與未分類', async () => {
    const folders: Folder[] = [
      { id: 'f-top-1', name: '頂層一', parentId: '', order: 1 },
      { id: 'f-top-2', name: '頂層二', parentId: '', order: 2 },
      { id: 'f-sub-1', name: '子層一', parentId: 'f-top-1', order: 1 },
    ];
    const docInTop1 = createMockDocument({
      id: 'doc-drag-1',
      workspaceId: WORKSPACE_ID,
      folderId: 'f-top-1',
      title: '可拖動文件',
    });
    const docMeta: Record<string, DocSummary> = {
      'doc-drag-1': {
        id: 'doc-drag-1',
        workspaceId: WORKSPACE_ID,
        folderId: 'f-top-1',
        title: '可拖動文件',
        updatedAt: Date.now(),
        order: 1,
      },
    };
    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '拒絕路徑測試空間',
      folders,
      docMeta,
      settings: {},
    } as any;

    const reorderSpy = vi.spyOn(ApiService, 'reorderFolders').mockResolvedValue({
      status: 'ok',
      folders,
    });
    const moveDocSpy = vi.spyOn(ApiService, 'moveDoc').mockImplementation(
      async (_wsId, docId, _targetWsId, targetFolderId) =>
        ({
          document: { ...docInTop1, id: docId, folderId: targetFolderId },
          movedSubDocIds: [],
        }) as any
    );
    vi.spyOn(LocalDocStore, 'getDoc').mockResolvedValue(null as any);
    vi.spyOn(LocalDocStore, 'putDoc').mockResolvedValue(undefined);

    await act(async () => {
      render(<SidebarHost />, container);
    });

    // 展開頂層一，讓子資料夾 f-sub-1 與文件 doc-drag-1 均呈現於 DOM
    const top1Row = getSidebarFolderRowById(container, 'f-top-1')!;
    const expandChevron = top1Row.querySelector('.folder-expand-chevron') as HTMLElement;
    await act(async () => {
      expandChevron.click();
    });

    bindDynamicFolderRowRects(container);
    const rootRow = getUncategorizedRow(container)!;
    const top2Row = getSidebarFolderRowById(container, 'f-top-2')!;
    const sub1Row = getSidebarFolderRowById(container, 'f-sub-1')!;
    expect(rootRow).toBeTruthy();
    expect(top2Row).toBeTruthy();
    expect(sub1Row).toBeTruthy();

    // 5a. 拖曳資料夾 f-top-1 經過 (1) 未分類、(2) 自身、(3) 不同父層 f-sub-1 -> 皆不可 preventDefault，不顯示樣式，drop 不呼叫 API
    const dtFolder = createMockDataTransfer();
    await act(async () => {
      top1Row.dispatchEvent(createDragEvent('dragstart', { dataTransfer: dtFolder }));
    });
    expect(top1Row.classList.contains('nraft-sidebar__folder-row--dragging')).toBe(true);

    for (const forbiddenTarget of [rootRow, top1Row, sub1Row]) {
      const overEvt = createDragEvent('dragover', { clientY: 140, dataTransfer: dtFolder });
      await act(async () => {
        forbiddenTarget.dispatchEvent(overEvt);
      });
      expect(overEvt.defaultPrevented).toBe(false);
      expect(forbiddenTarget.classList.contains('drag-over')).toBe(false);
      expect(forbiddenTarget.getAttribute('data-drop-position')).toBeNull();
    }

    // 對跨父層目標強行派發 drop 亦不呼叫 reorderFolders
    await act(async () => {
      sub1Row.dispatchEvent(createDragEvent('drop', { clientY: 140, dataTransfer: dtFolder }));
    });
    expect(reorderSpy).not.toHaveBeenCalled();

    // 5b. 驗證 dragleave relatedTarget 在列內子元素時指示線不消失，離開與 dragend 後全數清零
    await act(async () => {
      top1Row.dispatchEvent(createDragEvent('dragstart', { dataTransfer: dtFolder }));
    });
    const top2Rect = top2Row.getBoundingClientRect();
    const validOverEvt = createDragEvent('dragover', {
      clientY: top2Rect.top + 4,
      dataTransfer: dtFolder,
    });
    await act(async () => {
      top2Row.dispatchEvent(validOverEvt);
    });
    expect(validOverEvt.defaultPrevented).toBe(true);
    expect(top2Row.getAttribute('data-drop-position')).toBe('before');
    expect(top2Row.classList.contains('nraft-sidebar__folder-row--drop-before')).toBe(true);

    // dragleave 到子元素 .folder-name -> 指示線必須保留
    const innerNameEl = top2Row.querySelector('.folder-name') as HTMLElement;
    expect(innerNameEl).toBeTruthy();
    await act(async () => {
      top2Row.dispatchEvent(
        createDragEvent('dragleave', { dataTransfer: dtFolder, relatedTarget: innerNameEl })
      );
    });
    expect(top2Row.getAttribute('data-drop-position')).toBe('before');

    // dragleave 到外部元素 document.body -> 指示線清除
    await act(async () => {
      top2Row.dispatchEvent(
        createDragEvent('dragleave', { dataTransfer: dtFolder, relatedTarget: document.body })
      );
    });
    expect(top2Row.getAttribute('data-drop-position')).toBeNull();
    expect(top2Row.classList.contains('nraft-sidebar__folder-row--drop-before')).toBe(false);

    // 重新顯示指示線後觸發 dragend -> --dragging、data-drop-position 與 drag-over 全數清零
    await act(async () => {
      top2Row.dispatchEvent(
        createDragEvent('dragover', { clientY: top2Rect.bottom - 4, dataTransfer: dtFolder })
      );
    });
    expect(top2Row.getAttribute('data-drop-position')).toBe('after');
    await act(async () => {
      top1Row.dispatchEvent(createDragEvent('dragend', { dataTransfer: dtFolder }));
    });
    expect(top1Row.classList.contains('nraft-sidebar__folder-row--dragging')).toBe(false);
    expect(top2Row.getAttribute('data-drop-position')).toBeNull();
    expect(top2Row.classList.contains('nraft-sidebar__folder-row--drop-after')).toBe(false);
    expect(top2Row.classList.contains('drag-over')).toBe(false);

    // 5c. 拖曳文件至自訂資料夾 f-top-2 與未分類 folder-root，顯示 drag-over（無 data-drop-position）並觸發 moveDoc
    const docEl = container.querySelector('.nraft-sidebar__doc-item') as HTMLElement;
    expect(docEl).toBeTruthy();
    const dtDoc = createMockDataTransfer();

    await act(async () => {
      docEl.dispatchEvent(createDragEvent('dragstart', { dataTransfer: dtDoc }));
    });
    const docOverFolderEvt = createDragEvent('dragover', { clientY: top2Rect.top + 8, dataTransfer: dtDoc });
    await act(async () => {
      top2Row.dispatchEvent(docOverFolderEvt);
    });
    expect(docOverFolderEvt.defaultPrevented).toBe(true);
    expect(top2Row.classList.contains('drag-over')).toBe(true);
    expect(top2Row.getAttribute('data-drop-position')).toBeNull();

    await act(async () => {
      top2Row.dispatchEvent(createDragEvent('drop', { clientY: top2Rect.top + 8, dataTransfer: dtDoc }));
      await flushMicrotasks(10);
    });
    expect(moveDocSpy).toHaveBeenCalledWith(WORKSPACE_ID, 'doc-drag-1', WORKSPACE_ID, 'f-top-2');
    expect(workspaceMeta.value?.docMeta['doc-drag-1']?.folderId).toBe('f-top-2');

    // 再把文件拖入「未分類」（先展開 f-top-2 找到該文件）
    const top2Chevron = top2Row.querySelector('.folder-expand-chevron') as HTMLElement;
    await act(async () => {
      top2Chevron.click();
    });
    const docInTop2El = container.querySelector('.nraft-sidebar__doc-item') as HTMLElement;
    expect(docInTop2El).toBeTruthy();
    const dtDocRoot = createMockDataTransfer();
    await act(async () => {
      docInTop2El.dispatchEvent(createDragEvent('dragstart', { dataTransfer: dtDocRoot }));
    });
    const docOverRootEvt = createDragEvent('dragover', { clientY: 80, dataTransfer: dtDocRoot });
    await act(async () => {
      rootRow.dispatchEvent(docOverRootEvt);
    });
    expect(docOverRootEvt.defaultPrevented).toBe(true);
    expect(rootRow.classList.contains('drag-over')).toBe(true);
    expect(rootRow.getAttribute('data-drop-position')).toBeNull();

    await act(async () => {
      rootRow.dispatchEvent(createDragEvent('drop', { clientY: 80, dataTransfer: dtDocRoot }));
      await flushMicrotasks(10);
    });
    expect(moveDocSpy).toHaveBeenCalledWith(WORKSPACE_ID, 'doc-drag-1', WORKSPACE_ID, '');
    expect(workspaceMeta.value?.docMeta['doc-drag-1']?.folderId).toBe('');
    expect(reorderSpy).not.toHaveBeenCalled();
  });

  // =========================================================================
  // 6. 子資料夾獨立重排
  // =========================================================================
  it('TC-FOLDER-06: 同父層子資料夾拖曳重排僅傳送該 parentId 與子資料夾序列，絕不污染頂層資料夾 order', async () => {
    const initialFolders: Folder[] = [
      { id: 'top-1', name: '頂層甲', parentId: '', order: 1 },
      { id: 'top-2', name: '頂層乙', parentId: '', order: 2 },
      { id: 'sub-1', name: '子甲', parentId: 'top-1', order: 1 },
      { id: 'sub-2', name: '子乙', parentId: 'top-1', order: 2 },
      { id: 'sub-3', name: '子丙', parentId: 'top-1', order: 3 },
      { id: 'other-sub', name: '乙之子', parentId: 'top-2', order: 1 },
    ];
    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '子資料夾重排空間',
      folders: initialFolders,
      docMeta: {},
      settings: {},
    } as any;

    const { spy: reorderSpy } = createStatefulReorderMock(initialFolders);

    await act(async () => {
      render(<SidebarHost />, container);
    });

    // 展開 top-1 顯示三個子資料夾
    const top1Chevron = getSidebarFolderRowById(container, 'top-1')!.querySelector(
      '.folder-expand-chevron'
    ) as HTMLElement;
    await act(async () => {
      top1Chevron.click();
    });

    expect(getSidebarFolderRowIds(container)).toEqual([
      'top-1',
      'sub-1',
      'sub-2',
      'sub-3',
      'top-2',
    ]);

    // 將 sub-3 拖曳至 sub-1 上半區（before）
    await performFolderDragDrop(container, 'sub-3', 'sub-1', 'before');
    await act(async () => {
      await flushMicrotasks(12);
    });

    expect(reorderSpy).toHaveBeenCalledTimes(1);
    expect(reorderSpy).toHaveBeenCalledWith(WORKSPACE_ID, 'top-1', ['sub-3', 'sub-1', 'sub-2']);

    // 驗證 DOM 順序：頂層維持 [top-1, top-2]，top-1 底下子層為 [sub-3, sub-1, sub-2]
    expect(getSidebarFolderRowIds(container)).toEqual([
      'top-1',
      'sub-3',
      'sub-1',
      'sub-2',
      'top-2',
    ]);

    // 驗證頂層資料夾與其他父層子資料夾的 order 完全未被污染
    const allAfter = cleanActiveFolders(workspaceMeta.value?.folders);
    const byId = new Map(allAfter.map((f) => [f.id, f]));
    expect(byId.get('top-1')?.order).toBe(1);
    expect(byId.get('top-2')?.order).toBe(2);
    expect(byId.get('other-sub')?.order).toBe(1);
    expect(byId.get('sub-3')?.order).toBe(1);
    expect(byId.get('sub-1')?.order).toBe(2);
    expect(byId.get('sub-2')?.order).toBe(3);
  });

  // =========================================================================
  // 7. 全站多視圖排序 100% 一致
  // =========================================================================
  it('TC-FOLDER-07: 同一份未排序原始 folders 在 Sidebar、FileExplorer 頂部篩選頁籤列與看板欄位、MobileHomeView 排序 100% 一致', async () => {
    const unsortedRawFolders: Folder[] = [
      { id: 'f-dev', name: '產品開發', parentId: '', order: 4 },
      { id: 'folder-root', name: '根目錄', parentId: '', order: 0 },
      { id: 'f-native', name: 'NativePay', parentId: '', order: 1 },
      { id: 'f-deleted', name: '軟刪資料夾', parentId: '', order: 2, deletedAt: 1700000123 },
      { id: 'f-evidence', name: '證據', parentId: '', order: 5 },
      { id: 'f-xinyun', name: '新韻', parentId: '', order: 2 },
      { id: 'f-ai', name: 'AI', parentId: '', order: 3 },
    ];
    const expectedIds = ['f-native', 'f-xinyun', 'f-ai', 'f-dev', 'f-evidence'];
    const expectedNames = ['NativePay', '新韻', 'AI', '產品開發', '證據'];

    workspaceMeta.value = {
      workspaceId: WORKSPACE_ID,
      name: '全站多視圖一致測試',
      folders: unsortedRawFolders,
      docMeta: {},
      settings: {},
    } as any;

    vi.spyOn(LocalDocStore, 'getAllDocs').mockResolvedValue([]);

    // 建立三個獨立掛載容器同時比對
    const sidebarBox = document.createElement('div');
    const explorerBox = document.createElement('div');
    const mobileBox = document.createElement('div');
    container.append(sidebarBox, explorerBox, mobileBox);

    function ExplorerHost() {
      const meta = workspaceMeta.value;
      return (
        <FileExplorer
          folders={meta?.folders || []}
          docMeta={meta?.docMeta || {}}
          activeFolderIdVal="all"
          onSelectDoc={() => {}}
          onNewDoc={() => {}}
          onSelectFolder={() => {}}
        />
      );
    }

    function MobileHost() {
      const meta = workspaceMeta.value;
      return (
        <MobileHomeView
          folders={meta?.folders || []}
          docMeta={meta?.docMeta || {}}
          onSelectDoc={() => {}}
          onOpenAllDocs={() => {}}
          onSelectFolder={() => {}}
          onOpenShared={() => {}}
          onNewDoc={() => {}}
        />
      );
    }

    await act(async () => {
      render(<SidebarHost />, sidebarBox);
      render(<ExplorerHost />, explorerBox);
      render(<MobileHost />, mobileBox);
    });

    const readMultiViewOrders = async () => {
      // 1. Sidebar 左側欄
      const sidebarRows = getSidebarFolderRowEls(sidebarBox);
      const sidebarIds = sidebarRows.map((el) => el.getAttribute('data-folder-id') || '');
      const sidebarNames = sidebarRows.map(
        (el) => el.querySelector('.folder-name')?.textContent?.trim() || ''
      );

      // 2. FileExplorer 頂部資料夾篩選頁籤列（排除前兩顆「全部」與「已收藏」）
      const filterPills = Array.from(
        explorerBox.querySelectorAll('.nui-explorer-filter-bar .ws-filter-pill')
      ) as HTMLElement[];
      const explorerTabNames = filterPills
        .slice(2)
        .map((btn) => {
          const nameSpan = Array.from(btn.querySelectorAll('span')).find(
            (s) => !s.classList.contains('ws-count-pill')
          );
          return nameSpan?.textContent?.trim() || '';
        });

      // 3. FileExplorer 看板欄位順序
      const kanbanTabBtn = explorerBox.querySelector(
        '.nui-view-segmented-control button[aria-label="看板視圖"]'
      ) as HTMLButtonElement;
      expect(kanbanTabBtn).toBeTruthy();
      await act(async () => {
        kanbanTabBtn.click();
      });
      const kanbanCols = Array.from(
        explorerBox.querySelectorAll('.nui-kanban-column[data-kanban-col]')
      ).filter((el) => el.getAttribute('data-kanban-col') !== 'uncategorized');
      const kanbanIds = kanbanCols.map((el) => el.getAttribute('data-kanban-col') || '');
      const kanbanNames = kanbanCols.map(
        (el) => el.querySelector('.nui-kanban-column__title')?.textContent?.trim() || ''
      );

      // 切回網格視圖以供後續再次比對
      const gridTabBtn = explorerBox.querySelector(
        '.nui-view-segmented-control button[aria-label="網格視圖"]'
      ) as HTMLButtonElement;
      await act(async () => {
        gridTabBtn.click();
      });

      // 4. MobileHomeView 首頁資料夾區
      const mobileItems = Array.from(
        mobileBox.querySelectorAll('.nui-mobile-folder-item')
      ) as HTMLElement[];
      const mobileIds = mobileItems.map((el) =>
        (el.getAttribute('data-testid') || '').replace(/^mobile-folder-/, '')
      );
      const mobileNames = mobileItems.map(
        (el) => el.querySelector('.folder-item-name')?.textContent?.trim() || ''
      );

      return {
        sidebarIds,
        sidebarNames,
        explorerTabNames,
        kanbanIds,
        kanbanNames,
        mobileIds,
        mobileNames,
      };
    };

    const before = await readMultiViewOrders();
    expect(before.sidebarIds).toEqual(expectedIds);
    expect(before.kanbanIds).toEqual(expectedIds);
    expect(before.mobileIds).toEqual(expectedIds);
    expect(before.sidebarNames).toEqual(expectedNames);
    expect(before.explorerTabNames).toEqual(expectedNames);
    expect(before.kanbanNames).toEqual(expectedNames);
    expect(before.mobileNames).toEqual(expectedNames);

    // 觸發一次本地重排後，驗證全部 4 個視圖即時同步為新順序 100% 一致
    const reorderedIds = ['f-evidence', 'f-ai', 'f-native', 'f-dev', 'f-xinyun'];
    const reorderedNames = ['證據', 'AI', 'NativePay', '產品開發', '新韻'];
    await act(async () => {
      applyLocalFoldersReorder(WORKSPACE_ID, '', reorderedIds, { broadcast: false });
    });

    const after = await readMultiViewOrders();
    expect(after.sidebarIds).toEqual(reorderedIds);
    expect(after.kanbanIds).toEqual(reorderedIds);
    expect(after.mobileIds).toEqual(reorderedIds);
    expect(after.sidebarNames).toEqual(reorderedNames);
    expect(after.explorerTabNames).toEqual(reorderedNames);
    expect(after.kanbanNames).toEqual(reorderedNames);
    expect(after.mobileNames).toEqual(reorderedNames);

    render(null, sidebarBox);
    render(null, explorerBox);
    render(null, mobileBox);
  });
});
