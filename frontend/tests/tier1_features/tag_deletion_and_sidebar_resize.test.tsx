import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { h, render } from 'preact';
import { act } from 'preact/test-utils';
import '../test_helpers';
import { createMockBlock, createMockDocument } from '../test_helpers';
import {
  extractInlineTagsFromBlocks,
  reconcileDocTagsOnBlocksChange,
} from '../../src/utils/inlineTags';
import {
  SIDEBAR_SECTION_HEIGHTS_STORAGE_KEY,
  SIDEBAR_SECTION_MIN_HEIGHT,
  SIDEBAR_SECTION_MAX_HEIGHT,
  sidebarSectionHeights,
  activeResizingSidebarSection,
  syncSidebarSectionHeightsFromStorage,
} from '../../src/utils/sidebarSectionResize';
import { App } from '../../src/app';
import { Sidebar } from '../../src/components/Layout/Sidebar';
import { WorkspaceSettings } from '../../src/components/Settings/WorkspaceSettings';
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
  WORKSPACE_SYNC_CHANNEL_NAME,
  WORKSPACE_TAB_INSTANCE_ID,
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
import {
  installedPlugins,
  customPlugins,
  resetPluginsStateForTest,
} from '../../src/state/plugins';
import { resetNotificationsState } from '../../src/state/notifications';
import type { DocSummary, Document, Folder } from '../../src/types';

const WORKSPACE_ID = 'ws-tag-resize-test';

function setupWorkspaceMocks(initialDocs: Document[], folders: Folder[] = []) {
  const docsById = new Map<string, Document>();
  const docMetaMap: Record<string, DocSummary> = {};

  for (const doc of initialDocs) {
    const cloned: Document = JSON.parse(JSON.stringify(doc));
    docsById.set(cloned.id, cloned);
    docMetaMap[cloned.id] = {
      id: cloned.id,
      workspaceId: cloned.workspaceId || WORKSPACE_ID,
      folderId: cloned.folderId || '',
      title: cloned.title,
      tags: Array.isArray(cloned.tags) ? [...cloned.tags] : [],
      createdAt: cloned.createdAt,
      updatedAt: cloned.updatedAt,
      order: cloned.order,
    };
  }

  const savedPayloads: Document[] = [];

  vi.spyOn(LocalDocStore, 'pruneExpiredDocs').mockResolvedValue(0);
  vi.spyOn(LocalDocStore, 'pruneRemovedWorkspaceDocs').mockResolvedValue(0 as any);
  vi.spyOn(LocalDocStore, 'putBatch').mockImplementation(async (docs: Document[]) => {
    for (const d of docs) {
      docsById.set(d.id, JSON.parse(JSON.stringify(d)));
    }
  });
  vi.spyOn(LocalDocStore, 'putDoc').mockImplementation(async (doc: Document) => {
    docsById.set(doc.id, JSON.parse(JSON.stringify(doc)));
  });
  vi.spyOn(LocalDocStore, 'getDoc').mockImplementation(async (id: string) => {
    const found = docsById.get(id);
    return found ? (JSON.parse(JSON.stringify(found)) as Document) : null;
  });
  vi.spyOn(LocalDocStore, 'getAllDocs').mockImplementation(async () =>
    Array.from(docsById.values()).map((d) => JSON.parse(JSON.stringify(d)) as Document)
  );
  vi.spyOn(LocalDocStore, 'deleteDoc').mockImplementation(async (id: string) => {
    docsById.delete(id);
  });
  if (typeof (LocalDocStore as any).putSnapshot === 'function') {
    vi.spyOn(LocalDocStore as any, 'putSnapshot').mockResolvedValue(undefined);
  }

  vi.spyOn(ApiService, 'listWorkspaces').mockResolvedValue([
    {
      id: WORKSPACE_ID,
      name: '標籤與縮放測試空間',
      type: 'personal',
      role: 'owner',
      memberCount: 1,
    } as any,
  ]);
  vi.spyOn(ApiService, 'getMeta').mockImplementation(async () => ({
    workspaceId: WORKSPACE_ID,
    name: '標籤與縮放測試空間',
    ownerEmail: 'tester@nraft.do',
    folders: JSON.parse(JSON.stringify(folders)),
    docMeta: JSON.parse(JSON.stringify(docMetaMap)),
    settings: {},
  } as any));
  vi.spyOn(ApiService, 'getTrash').mockResolvedValue({ docs: [] } as any);
  vi.spyOn(ApiService, 'getRecentDocs').mockImplementation(async () =>
    Array.from(docsById.values()).map((d) => JSON.parse(JSON.stringify(d)) as Document)
  );
  vi.spyOn(ApiService, 'getGraph').mockResolvedValue({ nodes: [], links: [], backlinks: {} } as any);
  vi.spyOn(ApiService, 'getMindmap').mockResolvedValue(null as any);
  vi.spyOn(ApiService, 'getDoc').mockImplementation(async (_wsId: string, docId: string) => {
    const found = docsById.get(docId);
    if (!found) {
      throw new Error(`Document not found: ${docId}`);
    }
    return {
      document: JSON.parse(JSON.stringify(found)),
      backlinks: [],
      role: 'owner',
    } as any;
  });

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

  const saveDocSpy = vi.spyOn(ApiService, 'saveDoc').mockImplementation(async (_wsId, payload) => {
    const captured: Document = JSON.parse(JSON.stringify(payload));
    savedPayloads.push(captured);

    const normalizedTags = Array.isArray(captured.tags) ? [...captured.tags] : [];
    const nextUpdatedAt = (captured.updatedAt || Date.now()) + 10;

    // 同步更新後端記憶體狀態
    const persistedDoc: Document = {
      ...captured,
      tags: normalizedTags,
      updatedAt: nextUpdatedAt,
    };
    docsById.set(captured.id, persistedDoc);
    docMetaMap[captured.id] = {
      ...(docMetaMap[captured.id] || {
        id: captured.id,
        workspaceId: WORKSPACE_ID,
        folderId: captured.folderId || '',
        createdAt: captured.createdAt,
      }),
      title: captured.title,
      folderId: captured.folderId || '',
      tags: normalizedTags,
      updatedAt: nextUpdatedAt,
    };

    // 模擬後端 Go struct `Tags []string json:"tags,omitempty"`：空陣列時省略 tags key，驗證前端正規化回 []
    const responseDoc: any = {
      ...persistedDoc,
    };
    if (normalizedTags.length === 0) {
      delete responseDoc.tags;
    }
    return responseDoc as Document;
  });

  return { saveDocSpy, savedPayloads, docMetaMap, docsById };
}

function findCardByTitle(root: HTMLElement, title: string): HTMLElement | null {
  const cards = Array.from(root.querySelectorAll('.nui-document-card'));
  for (const card of cards) {
    const titleEl = card.querySelector('.nui-card-title');
    if (titleEl?.textContent?.trim() === title) {
      return card as HTMLElement;
    }
  }
  return null;
}

function findSidebarTagRow(root: HTMLElement, tagName: string): HTMLElement | null {
  const rows = Array.from(root.querySelectorAll('.nraft-sidebar__tag-row'));
  for (const row of rows) {
    const nameEl = row.querySelector('.folder-name');
    if (nameEl?.textContent?.trim() === tagName) {
      return row as HTMLElement;
    }
  }
  return null;
}

function createDragMouseEvent(type: string, clientY: number, button = 0): MouseEvent {
  return new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    clientY,
    button,
  });
}

function createDragPointerEvent(type: string, clientY: number, button = 0): Event {
  if (typeof PointerEvent !== 'undefined') {
    const evt = new PointerEvent(type, {
      bubbles: true,
      cancelable: true,
      clientY,
      button,
      pointerId: 1,
      pointerType: 'mouse',
    });
    if (typeof (evt as any).clientY !== 'number' || (evt as any).clientY !== clientY) {
      Object.defineProperty(evt, 'clientY', { value: clientY, configurable: true });
    }
    if (typeof (evt as any).button !== 'number' || (evt as any).button !== button) {
      Object.defineProperty(evt, 'button', { value: button, configurable: true });
    }
    return evt;
  }
  return createDragMouseEvent(type, clientY, button);
}

describe('標籤刪除全鏈路同步與側欄四分區垂直拉伸整合測試', () => {
  let container: HTMLDivElement;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    localStorage.clear();
    if (typeof window !== 'undefined') {
      window.history.replaceState(null, '', '/');
      window.location.hash = '';
    }

    vi.restoreAllMocks();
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

    sidebarSectionHeights.value = {};
    activeResizingSidebarSection.value = null;
    document.body.style.cursor = '';
    document.body.style.userSelect = '';
    document.body.classList.remove('is-resizing-sidebar-section');

    localStorage.setItem(STARRED_STORAGE_KEY, JSON.stringify({}));
    syncStarredDocsFromStorage();
    syncSidebarSectionHeightsFromStorage();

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
      name: '標籤與縮放測試空間',
      ownerEmail: 'tester@nraft.do',
      folders: [],
      docMeta: {},
      settings: {},
    } as any;
  });

  afterEach(() => {
    render(null, container);
    if (container.parentNode) {
      container.parentNode.removeChild(container);
    }
    vi.useRealTimers();
    vi.restoreAllMocks();

    currentDoc.value = null;
    token.value = null;
    activeTag.value = null;
    activeFolderId.value = 'all';
    activeView.value = 'explorer';
    customWorkspaceTags.value = [];
    showWorkspaceSettingsModal.value = false;
    settingsTargetMenu.value = null;
    viewportWidth.value = 1280;
    breakpoint.value = 'desktop';
    mobileExplorerView.value = 'home';
    sidebarCollapsed.value = false;
    sidebarSectionHeights.value = {};
    activeResizingSidebarSection.value = null;
    document.body.style.cursor = '';
    document.body.style.userSelect = '';
    document.body.classList.remove('is-resizing-sidebar-section');
    localStorage.clear();
    if (typeof window !== 'undefined') {
      window.history.replaceState(null, '', '/');
      window.location.hash = '';
    }
  });

  it('TC-TAG-01: extractInlineTagsFromBlocks 精準解析中英文標籤並排除標題/URL/數字/色碼，刪除最後一個 #可愛 後 reconcileDocTagsOnBlocksChange 回傳 []', () => {
    const mixedBlocks = [
      createMockBlock({
        id: 'b-heading-syntax',
        type: 'paragraph',
        content: '# 這是標題不是標籤，## 二級標題也不是',
      }),
      createMockBlock({
        id: 'b-url-and-noise',
        type: 'paragraph',
        content:
          '請看 https://nraft.do/docs#anchor 與 ref#subanchor，排除 #123 #2026 與色碼 #fff #ffffff #ef4444 #1d4ed8',
      }),
      createMockBlock({
        id: 'b-valid-tags',
        type: 'paragraph',
        content: '#可愛 的小貓與 #Roadmap 計畫 #add #cafe 重複 #可愛',
      }),
    ];

    const extracted = extractInlineTagsFromBlocks(mixedBlocks);
    expect(extracted).toEqual(['可愛', 'Roadmap', 'add', 'cafe']);

    // 單一標籤文件：刪除內文最後一個 #可愛 後，對帳結果必須回傳 []
    const prevBlocks = [
      createMockBlock({ id: 'b-1', type: 'paragraph', content: '今日心情超好 #可愛' }),
    ];
    const nextBlocksAfterDelete = [
      createMockBlock({ id: 'b-1', type: 'paragraph', content: '今日心情超好' }),
    ];
    expect(reconcileDocTagsOnBlocksChange(['可愛'], prevBlocks, nextBlocksAfterDelete)).toEqual([]);

    // 多區塊部分刪除：刪掉 #可愛 但另一區塊仍含 #保留，應僅保留 #保留
    const prevMulti = [
      createMockBlock({ id: 'b-1', type: 'paragraph', content: '第一段 #可愛' }),
      createMockBlock({ id: 'b-2', type: 'paragraph', content: '第二段 #保留' }),
    ];
    const nextMulti = [
      createMockBlock({ id: 'b-1', type: 'paragraph', content: '第一段' }),
      createMockBlock({ id: 'b-2', type: 'paragraph', content: '第二段 #保留' }),
    ];
    expect(reconcileDocTagsOnBlocksChange(['可愛', '保留'], prevMulti, nextMulti)).toEqual(['保留']);
  });

  it('TC-TAG-02: 刪除最後一個 #可愛 全鏈路同步（App / BlockEditor / FileExplorer / Sidebar 與失效標籤篩選自動退回）', async () => {
    vi.useFakeTimers();

    const onlyDoc = createMockDocument({
      id: 'doc-cute-only',
      workspaceId: WORKSPACE_ID,
      folderId: '',
      title: '貓咪觀察日記',
      tags: ['可愛'],
      blocks: [
        createMockBlock({
          id: 'blk-cute-1',
          type: 'paragraph',
          content: '今天遇到一隻橘貓 #可愛',
        }),
      ],
      createdAt: 1700000001000,
      updatedAt: 1700000002000,
    });

    // 模擬歷史殘留於 customWorkspaceTags 的「可愛」
    customWorkspaceTags.value = ['可愛'];
    localStorage.setItem('nraft_workspace_tags', JSON.stringify(['可愛']));

    const { saveDocSpy, savedPayloads } = setupWorkspaceMocks([onlyDoc]);

    await act(async () => {
      render(<App />, container);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(50);
    });

    // 1. 初始畫面確認：側邊欄顯示 #可愛（計數 1），檔案總管卡片顯示 #可愛
    const initialTagRow = findSidebarTagRow(container, '可愛');
    expect(initialTagRow).toBeTruthy();
    expect(initialTagRow?.querySelector('.folder-doc-count')?.textContent?.trim()).toBe('1');

    const initialCard = findCardByTitle(container, '貓咪觀察日記');
    expect(initialCard).toBeTruthy();
    expect(initialCard?.textContent).toContain('#可愛');

    // 2. 點擊側邊欄 #可愛 進入標籤篩選視圖
    await act(async () => {
      initialTagRow!.click();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20);
    });
    expect(activeTag.value).toBe('可愛');
    expect(activeFolderId.value).toBe('tag:可愛');
    expect(findCardByTitle(container, '貓咪觀察日記')).toBeTruthy();

    // 3. 點擊卡片進入編輯器，刪除內文中的 #可愛 並等待 500ms 防抖觸發存檔
    await act(async () => {
      findCardByTitle(container, '貓咪觀察日記')!.click();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(50);
    });

    expect(activeView.value).toBe('editor');
    const editable = container.querySelector('.nraft-block-item__paragraph') as HTMLDivElement;
    expect(editable).toBeTruthy();

    await act(async () => {
      editable.focus();
      editable.textContent = '今天遇到一隻橘貓';
      editable.dispatchEvent(new Event('input', { bubbles: true }));
    });

    // 推進計時器觸發 BlockEditor 500ms 自動存檔並等待 saveDoc Promise 完成
    await act(async () => {
      await vi.advanceTimersByTimeAsync(560);
    });

    // 4. 斷言傳給 ApiService.saveDoc 的 tags 為 []
    expect(saveDocSpy).toHaveBeenCalledTimes(1);
    expect(savedPayloads).toHaveLength(1);
    expect(savedPayloads[0].id).toBe('doc-cute-only');
    expect(savedPayloads[0].tags).toEqual([]);

    // 5. 斷言 workspaceMeta.docMeta、customWorkspaceTags 與失效標籤篩選視圖皆同步清理
    expect(workspaceMeta.value?.docMeta['doc-cute-only']?.tags).toEqual([]);
    expect(customWorkspaceTags.value).not.toContain('可愛');
    expect(JSON.parse(localStorage.getItem('nraft_workspace_tags') || '[]')).not.toContain('可愛');
    expect(activeTag.value).toBeNull();
    expect(activeFolderId.value).toBe('all');

    // 6. 切回檔案總管視圖，驗證 FileExplorer 卡片與 Sidebar 標籤清單皆不再顯示 #可愛
    await act(async () => {
      activeView.value = 'explorer';
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30);
    });

    const updatedCard = findCardByTitle(container, '貓咪觀察日記');
    expect(updatedCard).toBeTruthy();
    expect(updatedCard?.querySelectorAll('.nui-card-tag-chip').length).toBe(0);
    expect(updatedCard?.textContent).not.toContain('#可愛');

    const tagsContent = container.querySelector('[data-testid="sidebar-tags-content"]');
    expect(tagsContent).toBeTruthy();
    expect(findSidebarTagRow(container, '可愛')).toBeNull();
    expect(tagsContent?.textContent).not.toContain('可愛');
  });

  it('TC-TAG-03: 多文件共用 #可愛 保護——僅一篇移除 #可愛 後，該篇卡片清空，另一篇與側欄仍保留 #可愛 且計數為 1', async () => {
    vi.useFakeTimers();

    const docOne = createMockDocument({
      id: 'doc-cat-1',
      workspaceId: WORKSPACE_ID,
      folderId: '',
      title: '小貓一號',
      tags: ['可愛'],
      blocks: [
        createMockBlock({
          id: 'blk-cat-1',
          type: 'paragraph',
          content: '毛茸茸的小貓 #可愛',
        }),
      ],
      createdAt: 1700000010000,
      updatedAt: 1700000011000,
    });

    const docTwo = createMockDocument({
      id: 'doc-cat-2',
      workspaceId: WORKSPACE_ID,
      folderId: '',
      title: '小貓二號',
      tags: ['可愛'],
      blocks: [
        createMockBlock({
          id: 'blk-cat-2',
          type: 'paragraph',
          content: '圓滾滾的小貓 #可愛',
        }),
      ],
      createdAt: 1700000020000,
      updatedAt: 1700000021000,
    });

    customWorkspaceTags.value = ['可愛'];
    localStorage.setItem('nraft_workspace_tags', JSON.stringify(['可愛']));

    const { saveDocSpy, savedPayloads } = setupWorkspaceMocks([docOne, docTwo]);

    await act(async () => {
      render(<App />, container);
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(50);
    });

    // 初始驗證：兩篇卡片皆顯示 #可愛，側欄 #可愛 計數為 2
    expect(findCardByTitle(container, '小貓一號')?.textContent).toContain('#可愛');
    expect(findCardByTitle(container, '小貓二號')?.textContent).toContain('#可愛');
    const beforeTagRow = findSidebarTagRow(container, '可愛');
    expect(beforeTagRow).toBeTruthy();
    expect(beforeTagRow?.querySelector('.folder-doc-count')?.textContent?.trim()).toBe('2');

    // 點擊「小貓一號」進入編輯器，刪除內文 #可愛 並觸發存檔
    await act(async () => {
      findCardByTitle(container, '小貓一號')!.click();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(50);
    });

    expect(activeView.value).toBe('editor');
    const editable = container.querySelector('.nraft-block-item__paragraph') as HTMLDivElement;
    expect(editable).toBeTruthy();

    await act(async () => {
      editable.focus();
      editable.textContent = '毛茸茸的小貓';
      editable.dispatchEvent(new Event('input', { bubbles: true }));
    });

    await act(async () => {
      await vi.advanceTimersByTimeAsync(560);
    });

    expect(saveDocSpy).toHaveBeenCalledTimes(1);
    expect(savedPayloads[0].id).toBe('doc-cat-1');
    expect(savedPayloads[0].tags).toEqual([]);

    expect(workspaceMeta.value?.docMeta['doc-cat-1']?.tags).toEqual([]);
    expect(workspaceMeta.value?.docMeta['doc-cat-2']?.tags).toEqual(['可愛']);
    expect(customWorkspaceTags.value).toContain('可愛');

    // 切回檔案總管，驗證兩張卡片與側欄計數
    await act(async () => {
      activeView.value = 'explorer';
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30);
    });

    const cardOneAfter = findCardByTitle(container, '小貓一號');
    const cardTwoAfter = findCardByTitle(container, '小貓二號');
    expect(cardOneAfter).toBeTruthy();
    expect(cardTwoAfter).toBeTruthy();

    expect(cardOneAfter?.querySelectorAll('.nui-card-tag-chip').length).toBe(0);
    expect(cardOneAfter?.textContent).not.toContain('#可愛');

    expect(cardTwoAfter?.querySelectorAll('.nui-card-tag-chip').length).toBe(1);
    expect(cardTwoAfter?.textContent).toContain('#可愛');

    const afterTagRow = findSidebarTagRow(container, '可愛');
    expect(afterTagRow).toBeTruthy();
    expect(afterTagRow?.querySelector('.folder-doc-count')?.textContent?.trim()).toBe('1');
  });

  describe('側欄四分區上下拖拉調整高度 (Sidebar Vertical Resize)', () => {
    const sampleFolders: Folder[] = [
      { id: 'f-product', name: '產品規劃', parentId: '', order: 1 },
      { id: 'f-design', name: '設計規範', parentId: '', order: 2 },
    ];

    const sampleDocMeta: Record<string, DocSummary> = {
      'doc-fav-1': {
        id: 'doc-fav-1',
        workspaceId: WORKSPACE_ID,
        folderId: 'f-product',
        title: '核心願景文件',
        tags: ['設計', '架構'],
        updatedAt: 1700000100000,
        order: 1,
      },
      'doc-normal-2': {
        id: 'doc-normal-2',
        workspaceId: WORKSPACE_ID,
        folderId: 'f-design',
        title: '側邊欄規範',
        tags: ['設計'],
        updatedAt: 1700000200000,
        order: 2,
      },
    };

    const renderSidebar = async () => {
      vi.spyOn(ApiService, 'listWorkspaces').mockResolvedValue([]);
      workspaceMeta.value = {
        workspaceId: WORKSPACE_ID,
        name: '側欄測試空間',
        folders: sampleFolders,
        docMeta: sampleDocMeta,
        settings: {},
      } as any;
      localStorage.setItem(STARRED_STORAGE_KEY, JSON.stringify({ 'doc-fav-1': true }));
      syncStarredDocsFromStorage();
      installedPlugins.value = {
        'word-count-reading-time': {
          pluginId: 'word-count-reading-time',
          enabled: true,
          config: { wpm: 300 },
          installedAt: Date.now(),
        },
      };
      customPlugins.value = [];

      await act(async () => {
        render(
          <Sidebar
            folders={sampleFolders}
            docMeta={sampleDocMeta}
            currentWorkspaceId={WORKSPACE_ID}
            onSelectDoc={vi.fn()}
            onNewDoc={vi.fn()}
            onCreateFolder={vi.fn()}
            onDeleteFolder={vi.fn()}
          />,
          container
        );
      });
    };

    it('TC-RESIZE-01: 四條上下拖拉分隔線 DOM 位置正確，拖拉 folders 與 tags 夾緊於 [44, 560]、持久化 localStorage 並還原 body 樣式', async () => {
      await renderSidebar();

      const favHandle = container.querySelector(
        '[data-testid="sidebar-resize-handle-favorites"]'
      ) as HTMLDivElement;
      const pluginsHandle = container.querySelector(
        '[data-testid="sidebar-resize-handle-plugins"]'
      ) as HTMLDivElement;
      const foldersHandle = container.querySelector(
        '[data-testid="sidebar-resize-handle-folders"]'
      ) as HTMLDivElement;
      const tagsHandle = container.querySelector(
        '[data-testid="sidebar-resize-handle-tags"]'
      ) as HTMLDivElement;

      const handles = [favHandle, pluginsHandle, foldersHandle, tagsHandle];
      for (const handle of handles) {
        expect(handle).toBeTruthy();
        expect(handle.getAttribute('role')).toBe('separator');
        expect(handle.getAttribute('aria-orientation')).toBe('horizontal');
      }

      // 驗證四個分區與分隔線及「知識視覺化」的嚴格 DOM 順序
      const foldersContent = container.querySelector(
        '[data-testid="sidebar-folders-content"]'
      ) as HTMLDivElement;
      const tagsSection = container.querySelector('.nraft-sidebar__section--tags') as HTMLDivElement;
      const tagsContent = container.querySelector(
        '[data-testid="sidebar-tags-content"]'
      ) as HTMLDivElement;
      const vizSection = container.querySelector('.nraft-sidebar__viz-tools') as HTMLDivElement;

      expect(foldersContent).toBeTruthy();
      expect(tagsSection).toBeTruthy();
      expect(tagsContent).toBeTruthy();
      expect(vizSection).toBeTruthy();

      const isBefore = (a: Node, b: Node) =>
        Boolean(a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING);

      expect(isBefore(favHandle, pluginsHandle)).toBe(true);
      expect(isBefore(pluginsHandle, foldersContent)).toBe(true);
      // folders 分隔線位於資料夾內容與標籤區塊之間
      expect(isBefore(foldersContent, foldersHandle)).toBe(true);
      expect(isBefore(foldersHandle, tagsSection)).toBe(true);
      // tags 分隔線位於標籤內容與知識視覺化之間
      expect(isBefore(tagsContent, tagsHandle)).toBe(true);
      expect(isBefore(tagsHandle, vizSection)).toBe(true);

      // 模擬初始量測高度，避免測試依賴 happy-dom 預設 0 高度
      vi.spyOn(foldersContent, 'getBoundingClientRect').mockReturnValue({
        width: 240,
        height: 160,
        top: 0,
        left: 0,
        bottom: 160,
        right: 240,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      } as DOMRect);
      vi.spyOn(tagsContent, 'getBoundingClientRect').mockReturnValue({
        width: 240,
        height: 96,
        top: 0,
        left: 0,
        bottom: 96,
        right: 240,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      } as DOMRect);

      // 1. 拖拉資料夾分隔線（folders）：驗證套用高度、上限 560 夾緊、下限 44 夾緊、持久化與 body 樣式還原
      await act(async () => {
        foldersHandle.dispatchEvent(createDragMouseEvent('mousedown', 200));
      });
      expect(document.body.style.cursor).toBe('row-resize');
      expect(document.body.style.userSelect).toBe('none');
      expect(document.body.classList.contains('is-resizing-sidebar-section')).toBe(true);
      expect(foldersHandle.getAttribute('data-resizing')).toBe('true');

      // 向下拖拉 +80px → 240px
      await act(async () => {
        window.dispatchEvent(createDragMouseEvent('mousemove', 280));
      });
      expect(foldersContent.style.height).toBe('240px');
      expect(foldersContent.classList.contains('nraft-sidebar__section-body--resizable')).toBe(true);
      expect(foldersHandle.getAttribute('aria-valuenow')).toBe('240');

      // 超過最大高度上限 → 夾緊於 560px
      await act(async () => {
        window.dispatchEvent(createDragMouseEvent('mousemove', 1200));
      });
      expect(foldersContent.style.height).toBe(`${SIDEBAR_SECTION_MAX_HEIGHT}px`);
      expect(foldersHandle.getAttribute('aria-valuenow')).toBe(String(SIDEBAR_SECTION_MAX_HEIGHT));

      // 低於最小高度下限 → 夾緊於 44px
      await act(async () => {
        window.dispatchEvent(createDragMouseEvent('mousemove', -300));
      });
      expect(foldersContent.style.height).toBe(`${SIDEBAR_SECTION_MIN_HEIGHT}px`);
      expect(foldersHandle.getAttribute('aria-valuenow')).toBe(String(SIDEBAR_SECTION_MIN_HEIGHT));

      // 定位至 220px 後放開
      await act(async () => {
        window.dispatchEvent(createDragMouseEvent('mousemove', 260));
        window.dispatchEvent(createDragMouseEvent('mouseup', 260));
      });
      expect(foldersContent.style.height).toBe('220px');
      expect(foldersContent.classList.contains('nraft-sidebar__section-body--resizable')).toBe(true);
      expect(document.body.style.cursor).toBe('');
      expect(document.body.style.userSelect).toBe('');
      expect(document.body.classList.contains('is-resizing-sidebar-section')).toBe(false);
      expect(foldersHandle.getAttribute('data-resizing')).toBeNull();

      const storedAfterFolders = JSON.parse(
        localStorage.getItem(SIDEBAR_SECTION_HEIGHTS_STORAGE_KEY) || '{}'
      );
      expect(storedAfterFolders).toEqual({ folders: 220 });

      // 2. 拖拉標籤分隔線（tags，使用 PointerEvent）：驗證上限/下限夾緊、持久化與 body 樣式還原
      await act(async () => {
        tagsHandle.dispatchEvent(createDragPointerEvent('pointerdown', 300));
      });
      expect(document.body.style.cursor).toBe('row-resize');
      expect(document.body.style.userSelect).toBe('none');

      // 超出上限夾緊於 560px
      await act(async () => {
        window.dispatchEvent(createDragPointerEvent('pointermove', 1500));
      });
      expect(tagsContent.style.height).toBe(`${SIDEBAR_SECTION_MAX_HEIGHT}px`);

      // 低於下限夾緊於 44px
      await act(async () => {
        window.dispatchEvent(createDragPointerEvent('pointermove', -200));
      });
      expect(tagsContent.style.height).toBe(`${SIDEBAR_SECTION_MIN_HEIGHT}px`);

      // 拖至 156px（96 + 60）後放開
      await act(async () => {
        window.dispatchEvent(createDragPointerEvent('pointermove', 360));
        window.dispatchEvent(createDragPointerEvent('pointerup', 360));
      });
      expect(tagsContent.style.height).toBe('156px');
      expect(tagsContent.classList.contains('nraft-sidebar__section-body--resizable')).toBe(true);
      expect(document.body.style.cursor).toBe('');
      expect(document.body.style.userSelect).toBe('');
      expect(document.body.classList.contains('is-resizing-sidebar-section')).toBe(false);

      const storedAfterTags = JSON.parse(
        localStorage.getItem(SIDEBAR_SECTION_HEIGHTS_STORAGE_KEY) || '{}'
      );
      expect(storedAfterTags).toEqual({ folders: 220, tags: 156 });
    });

    it('TC-RESIZE-02: 收起中插件拖拉自動展開並套用高度；收藏拖拉後雙擊重設回自然高度並同步更新 localStorage', async () => {
      await renderSidebar();

      const pluginsToggle = container.querySelector(
        '[data-testid="sidebar-plugins-toggle"]'
      ) as HTMLButtonElement;
      const pluginsHandle = container.querySelector(
        '[data-testid="sidebar-resize-handle-plugins"]'
      ) as HTMLDivElement;
      const favHandle = container.querySelector(
        '[data-testid="sidebar-resize-handle-favorites"]'
      ) as HTMLDivElement;

      // 初始驗證：插件區塊預設收起（aria-expanded="false", data-chevron-state="right"）
      expect(pluginsToggle.getAttribute('aria-expanded')).toBe('false');
      expect(pluginsToggle.getAttribute('data-chevron-state')).toBe('right');
      expect(container.querySelector('[data-testid="sidebar-plugins-content"]')).toBeNull();

      // 對收起中的插件分隔線執行拖拉（plugins 預設高度 64，往下拉 +90px → 154px）
      await act(async () => {
        pluginsHandle.dispatchEvent(createDragMouseEvent('mousedown', 100));
      });
      await act(async () => {
        window.dispatchEvent(createDragMouseEvent('mousemove', 190));
        window.dispatchEvent(createDragMouseEvent('mouseup', 190));
      });

      // 驗證插件自動展開並套用拖拉高度與持久化
      expect(pluginsToggle.getAttribute('aria-expanded')).toBe('true');
      expect(pluginsToggle.getAttribute('data-chevron-state')).toBe('up');

      const pluginsContent = container.querySelector(
        '[data-testid="sidebar-plugins-content"]'
      ) as HTMLDivElement;
      expect(pluginsContent).toBeTruthy();
      expect(pluginsContent.style.height).toBe('154px');
      expect(pluginsContent.classList.contains('nraft-sidebar__section-body--resizable')).toBe(true);
      expect(
        JSON.parse(localStorage.getItem(SIDEBAR_SECTION_HEIGHTS_STORAGE_KEY) || '{}')
      ).toEqual({ plugins: 154 });

      // 對收藏分隔線執行拖拉（favorites 預設高度 64，往下拉 +120px → 184px）
      const favContent = container.querySelector(
        '[data-testid="sidebar-favorites-content"]'
      ) as HTMLDivElement;
      expect(favContent).toBeTruthy();
      vi.spyOn(favContent, 'getBoundingClientRect').mockReturnValue({
        width: 240,
        height: 64,
        top: 0,
        left: 0,
        bottom: 64,
        right: 240,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      } as DOMRect);

      await act(async () => {
        favHandle.dispatchEvent(createDragMouseEvent('mousedown', 100));
      });
      await act(async () => {
        window.dispatchEvent(createDragMouseEvent('mousemove', 220));
        window.dispatchEvent(createDragMouseEvent('mouseup', 220));
      });

      expect(favContent.style.height).toBe('184px');
      expect(favContent.classList.contains('nraft-sidebar__section-body--resizable')).toBe(true);
      expect(
        JSON.parse(localStorage.getItem(SIDEBAR_SECTION_HEIGHTS_STORAGE_KEY) || '{}')
      ).toEqual({ plugins: 154, favorites: 184 });

      // 雙擊收藏分隔線重設為自然高度，同步自 localStorage 清除 favorites（保留 plugins）
      await act(async () => {
        favHandle.dispatchEvent(new MouseEvent('dblclick', { bubbles: true, cancelable: true }));
      });

      expect(favContent.style.height).toBe('');
      expect(favContent.classList.contains('nraft-sidebar__section-body--resizable')).toBe(false);
      expect(sidebarSectionHeights.value.favorites).toBeUndefined();
      expect(favHandle.getAttribute('aria-valuenow')).toBeNull();
      expect(
        JSON.parse(localStorage.getItem(SIDEBAR_SECTION_HEIGHTS_STORAGE_KEY) || '{}')
      ).toEqual({ plugins: 154 });
    });
  });

  describe('工作區設定標籤管理、批次刪除與跨分頁同步', () => {
    class MockBroadcastChannel {
      private static channels = new Map<string, Set<MockBroadcastChannel>>();
      static postedMessages: Array<{ channel: string; data: any }> = [];
      public onmessage: ((event: MessageEvent) => void) | null = null;
      constructor(public name: string) {
        if (!MockBroadcastChannel.channels.has(name)) {
          MockBroadcastChannel.channels.set(name, new Set());
        }
        MockBroadcastChannel.channels.get(name)!.add(this);
      }
      postMessage(data: any) {
        MockBroadcastChannel.postedMessages.push({ channel: this.name, data });
        const peers = MockBroadcastChannel.channels.get(this.name);
        if (!peers) return;
        for (const peer of Array.from(peers)) {
          if (peer !== this && typeof peer.onmessage === 'function') {
            peer.onmessage({ data } as MessageEvent);
          }
        }
      }
      close() {
        MockBroadcastChannel.channels.get(this.name)?.delete(this);
      }
      static reset() {
        MockBroadcastChannel.channels.clear();
        MockBroadcastChannel.postedMessages = [];
      }
    }

    const withMockBroadcastChannel = async (fn: () => Promise<void>) => {
      const origGlobal = (globalThis as any).BroadcastChannel;
      const origWindow = typeof window !== 'undefined' ? (window as any).BroadcastChannel : undefined;
      MockBroadcastChannel.reset();
      (globalThis as any).BroadcastChannel = MockBroadcastChannel;
      if (typeof window !== 'undefined') {
        (window as any).BroadcastChannel = MockBroadcastChannel;
      }
      try {
        await fn();
      } finally {
        MockBroadcastChannel.reset();
        (globalThis as any).BroadcastChannel = origGlobal;
        if (typeof window !== 'undefined') {
          (window as any).BroadcastChannel = origWindow;
        }
      }
    };

    const clickSettingsNavTab = async (root: HTMLElement, label: string) => {
      const navBtns = Array.from(root.querySelectorAll('.nraft-settings-nav-item')) as HTMLButtonElement[];
      const target = navBtns.find((btn) => btn.textContent?.trim() === label);
      expect(target).toBeTruthy();
      await act(async () => {
        target!.click();
      });
    };

    const buildThreeAiDocs = (): Document[] => [
      createMockDocument({
        id: 'doc-ai-1',
        workspaceId: WORKSPACE_ID,
        folderId: '',
        title: 'AI 筆記一',
        tags: ['AI'],
        blocks: [
          createMockBlock({
            id: 'blk-ai-1',
            type: 'paragraph',
            content: '探索 #AI 工作流',
          }),
        ],
        createdAt: 1700001001000,
        updatedAt: 1700001002000,
      }),
      createMockDocument({
        id: 'doc-ai-2',
        workspaceId: WORKSPACE_ID,
        folderId: '',
        title: 'AI 筆記二',
        tags: ['AI'],
        blocks: [
          createMockBlock({
            id: 'blk-ai-2',
            type: 'paragraph',
            content: '整理 #AI 提示詞',
          }),
        ],
        createdAt: 1700001003000,
        updatedAt: 1700001004000,
      }),
      createMockDocument({
        id: 'doc-ai-3',
        workspaceId: WORKSPACE_ID,
        folderId: '',
        title: 'AI 筆記三',
        tags: ['AI'],
        blocks: [
          createMockBlock({
            id: 'blk-ai-3',
            type: 'paragraph',
            content: '檢視 #AI 測試',
          }),
        ],
        createdAt: 1700001005000,
        updatedAt: 1700001006000,
      }),
    ];

    it('TC-TAG-WS-01: 工作區設定「標籤」分頁動態聚合文章內文 #AI 篇數、排除垃圾桶標籤、嚴守不反向寫入並防重複/空井號/IME 誤觸', async () => {
      const aiDocs = buildThreeAiDocs();
      const { docMetaMap } = setupWorkspaceMocks(aiDocs);
      docMetaMap['doc-trashed-1'] = {
        id: 'doc-trashed-1',
        workspaceId: WORKSPACE_ID,
        folderId: '',
        title: '已刪除筆記',
        tags: ['已刪'],
        createdAt: 1700001007000,
        updatedAt: 1700001008000,
        deletedAt: 1700001009000,
      };
      workspaceMeta.value = {
        workspaceId: WORKSPACE_ID,
        name: '標籤與縮放測試空間',
        ownerEmail: 'tester@nraft.do',
        folders: [],
        docMeta: docMetaMap,
        settings: {},
      } as any;
      customWorkspaceTags.value = [];

      await act(async () => {
        render(
          <WorkspaceSettings onClose={vi.fn()} onSaveAiSettings={vi.fn()} />,
          container
        );
      });
      await act(async () => {
        await Promise.resolve();
      });

      // 點擊左側選單「標籤」進入標籤分頁
      await clickSettingsNavTab(container, '標籤');

      expect(container.querySelector('[data-testid="settings-tags-view"]')).toBeTruthy();
      expect(container.querySelector('[data-testid="settings-tags-empty"]')).toBeNull();

      // 驗證顯示 #AI 且計數為 3 篇文件，並排除已軟刪除的 #已刪
      const aiRow = container.querySelector('[data-testid="settings-tag-row"][data-tag="AI"]') as HTMLElement;
      expect(aiRow).toBeTruthy();
      expect(aiRow.getAttribute('data-tag-count')).toBe('3');
      expect(aiRow.getAttribute('data-tag-source')).toBe('doc');
      expect(aiRow.querySelector('[data-testid="settings-tag-count"]')?.textContent?.trim()).toBe('3 篇文件');
      expect(container.querySelector('[data-testid="settings-tag-row"][data-tag="已刪"]')).toBeNull();

      // 核心不變量：絕不將內文標籤反向寫入 customWorkspaceTags
      expect(customWorkspaceTags.value).toEqual([]);

      const input = container.querySelector('[data-testid="settings-tag-input"]') as HTMLInputElement;
      const addBtn = container.querySelector('[data-testid="settings-tag-add-btn"]') as HTMLButtonElement;
      expect(input).toBeTruthy();
      expect(addBtn).toBeTruthy();

      // 1. 輸入 #AI 重複送出 -> 提示已存在且不污染 customWorkspaceTags
      await act(async () => {
        input.value = '#AI';
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        addBtn.click();
      });
      expect(toastMessage.value?.text).toBe('標籤「#AI」已存在');
      expect(customWorkspaceTags.value).toEqual([]);

      // 2. 大小寫不同（ai）按 Enter 送出 -> 同樣判定已存在且不寫入
      toastMessage.value = null;
      await act(async () => {
        input.value = 'ai';
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        input.dispatchEvent(
          new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
        );
      });
      expect(toastMessage.value?.text).toBe('標籤「#AI」已存在');
      expect(customWorkspaceTags.value).toEqual([]);

      // 3. 輸入純 ### 不新增
      toastMessage.value = null;
      await act(async () => {
        input.value = '###';
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        addBtn.click();
      });
      expect(customWorkspaceTags.value).toEqual([]);
      expect(container.querySelectorAll('[data-testid="settings-tag-row"]').length).toBe(1);

      // 4. IME 組字中（isComposing: true）按 Enter 不送出
      await act(async () => {
        input.value = '組字中';
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
      const imeEnterEvt = new KeyboardEvent('keydown', {
        key: 'Enter',
        bubbles: true,
        cancelable: true,
      });
      Object.defineProperty(imeEnterEvt, 'isComposing', { value: true, configurable: true });
      await act(async () => {
        input.dispatchEvent(imeEnterEvt);
      });
      expect(customWorkspaceTags.value).toEqual([]);
      expect(container.querySelector('[data-testid="settings-tag-row"][data-tag="組字中"]')).toBeNull();

      // 5. 輸入「待辦」正式新增 -> 顯示 #待辦 與「自訂」
      await act(async () => {
        input.value = '待辦';
        input.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        addBtn.click();
      });
      expect(customWorkspaceTags.value).toEqual(['待辦']);
      const todoRow = container.querySelector('[data-testid="settings-tag-row"][data-tag="待辦"]') as HTMLElement;
      expect(todoRow).toBeTruthy();
      expect(todoRow.getAttribute('data-tag-count')).toBe('0');
      expect(todoRow.getAttribute('data-tag-source')).toBe('custom');
      expect(todoRow.querySelector('[data-testid="settings-tag-count"]')?.textContent?.trim()).toBe('自訂');
    });

    it('TC-TAG-WS-02: 工作區設定點擊標籤跳轉篩選（桌面關閉彈窗切換視圖，手機同步切離 home 至 folder）', async () => {
      const aiDocs = buildThreeAiDocs();
      const { docMetaMap } = setupWorkspaceMocks(aiDocs);
      workspaceMeta.value = {
        workspaceId: WORKSPACE_ID,
        name: '標籤與縮放測試空間',
        ownerEmail: 'tester@nraft.do',
        folders: [],
        docMeta: docMetaMap,
        settings: {},
      } as any;
      customWorkspaceTags.value = [];

      // 桌面模式測試
      viewportWidth.value = 1280;
      breakpoint.value = 'desktop';
      activeView.value = 'editor';
      activeTag.value = null;
      activeFolderId.value = 'all';
      const onCloseDesktop = vi.fn();
      settingsTargetMenu.value = 'tags';

      await act(async () => {
        render(
          <WorkspaceSettings onClose={onCloseDesktop} onSaveAiSettings={vi.fn()} />,
          container
        );
      });
      await act(async () => {
        await Promise.resolve();
      });

      const desktopTrigger = container.querySelector(
        '[data-testid="settings-tag-trigger"][data-tag="AI"]'
      ) as HTMLButtonElement;
      expect(desktopTrigger).toBeTruthy();

      await act(async () => {
        desktopTrigger.click();
      });

      expect(onCloseDesktop).toHaveBeenCalledTimes(1);
      expect(activeTag.value).toBe('AI');
      expect(activeFolderId.value).toBe('tag:AI');
      expect(activeView.value).toBe('explorer');
      expect(localStorage.getItem('nraft_active_folder_id')).toBe('tag:AI');

      // 手機模式測試（isMobile 為 computed(() => breakpoint.value === 'mobile')）
      render(null, container);
      viewportWidth.value = 390;
      breakpoint.value = 'mobile';
      mobileExplorerView.value = 'home';
      activeView.value = 'editor';
      activeTag.value = null;
      activeFolderId.value = 'all';
      const onCloseMobile = vi.fn();
      settingsTargetMenu.value = 'tags';

      await act(async () => {
        render(
          <WorkspaceSettings onClose={onCloseMobile} onSaveAiSettings={vi.fn()} />,
          container
        );
      });
      await act(async () => {
        await Promise.resolve();
      });

      const mobileTrigger = container.querySelector(
        '[data-testid="settings-tag-trigger"][data-tag="AI"]'
      ) as HTMLButtonElement;
      expect(mobileTrigger).toBeTruthy();

      await act(async () => {
        mobileTrigger.click();
      });

      expect(onCloseMobile).toHaveBeenCalledTimes(1);
      expect(activeTag.value).toBe('AI');
      expect(activeFolderId.value).toBe('tag:AI');
      expect(activeView.value).toBe('explorer');
      expect(mobileExplorerView.value).toBe('folder');
    });

    it('TC-TAG-WS-03: 工作區設定刪除文章標籤全鏈路端對端同步、編輯器取消待發防抖防倒蓋、API 失敗保底絕不假刪除', async () => {
      await withMockBroadcastChannel(async () => {
        vi.useFakeTimers();

        const aiDocs = buildThreeAiDocs();
        const { saveDocSpy, docMetaMap, docsById } = setupWorkspaceMocks(aiDocs);
        const putBatchSpy = vi.spyOn(LocalDocStore, 'putBatch');

        const cleanedDocs: Document[] = aiDocs.map((d) => ({
          ...JSON.parse(JSON.stringify(d)),
          tags: [],
          updatedAt: d.updatedAt + 500,
          blocks: d.blocks.map((b) => ({
            ...b,
            content: b.content.replace(/#AI\s*/g, '').trim(),
          })),
        }));

        const deleteWorkspaceTagSpy = vi
          .spyOn(ApiService, 'deleteWorkspaceTag')
          .mockImplementation(async (_wsId, tag) => {
            if (tag === 'AI') {
              for (const doc of cleanedDocs) {
                docsById.set(doc.id, JSON.parse(JSON.stringify(doc)));
                docMetaMap[doc.id] = {
                  ...docMetaMap[doc.id],
                  tags: [],
                  updatedAt: doc.updatedAt,
                };
              }
              return {
                tag: 'AI',
                updatedDocIds: cleanedDocs.map((d) => d.id),
                updatedDocs: JSON.parse(JSON.stringify(cleanedDocs)),
                removedCount: 3,
              };
            }
            throw new Error('伺服器暫時不可用');
          });

        // 啟動完整 App 並先篩選 #AI，再點開 doc-ai-1 進入 BlockEditor
        await act(async () => {
          render(<App />, container);
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(50);
        });

        const sidebarAiRow = findSidebarTagRow(container, 'AI');
        expect(sidebarAiRow).toBeTruthy();
        await act(async () => {
          sidebarAiRow!.click();
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(20);
        });
        expect(activeTag.value).toBe('AI');
        expect(activeFolderId.value).toBe('tag:AI');

        // 點擊第一張卡片進入編輯器
        const firstCard = findCardByTitle(container, 'AI 筆記一');
        expect(firstCard).toBeTruthy();
        await act(async () => {
          firstCard!.click();
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(50);
        });
        expect(activeView.value).toBe('editor');
        expect(currentDoc.value?.id).toBe('doc-ai-1');

        // 模擬使用者在編輯器內剛輸入文字，啟動 500ms 待發防抖存檔（但尚未到期）
        const editable = container.querySelector('.nraft-block-item__paragraph') as HTMLDivElement;
        expect(editable).toBeTruthy();
        await act(async () => {
          editable.focus();
          editable.textContent = '探索 #AI 工作流 未送出草稿';
          editable.dispatchEvent(new Event('input', { bubbles: true }));
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(100);
        });
        expect(saveDocSpy).toHaveBeenCalledTimes(0);

        // 在防抖到期前開啟工作區設定並切換至「標籤」分頁
        await act(async () => {
          settingsTargetMenu.value = 'tags';
          showWorkspaceSettingsModal.value = true;
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(30);
        });

        // 1. 點擊刪除鈕 -> 顯示行內二次確認列
        const deleteBtn = container.querySelector(
          '[data-testid="settings-tag-delete-btn"][data-tag="AI"]'
        ) as HTMLButtonElement;
        expect(deleteBtn).toBeTruthy();
        await act(async () => {
          deleteBtn.click();
        });

        const confirmRow = container.querySelector(
          '[data-testid="settings-tag-delete-confirm"][data-tag="AI"]'
        ) as HTMLElement;
        expect(confirmRow).toBeTruthy();
        expect(confirmRow.textContent).toContain('將從 3 篇文件中移除 #AI');

        // 2. 點擊取消 -> 收合確認列且不呼叫後端 API
        const cancelBtn = confirmRow.querySelector(
          '[data-testid="settings-tag-cancel-delete-btn"]'
        ) as HTMLButtonElement;
        expect(cancelBtn).toBeTruthy();
        await act(async () => {
          cancelBtn.click();
        });
        expect(container.querySelector('[data-testid="settings-tag-delete-confirm"]')).toBeNull();
        expect(deleteWorkspaceTagSpy).toHaveBeenCalledTimes(0);

        // 3. 再次點擊刪除並點擊「確認刪除」
        const deleteBtnAgain = container.querySelector(
          '[data-testid="settings-tag-delete-btn"][data-tag="AI"]'
        ) as HTMLButtonElement;
        await act(async () => {
          deleteBtnAgain.click();
        });
        const confirmBtn = container.querySelector(
          '[data-testid="settings-tag-confirm-delete-btn"]'
        ) as HTMLButtonElement;
        expect(confirmBtn).toBeTruthy();
        await act(async () => {
          confirmBtn.click();
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(30);
        });

        expect(deleteWorkspaceTagSpy).toHaveBeenCalledTimes(1);
        expect(deleteWorkspaceTagSpy).toHaveBeenCalledWith(WORKSPACE_ID, 'AI');

        // 驗證 workspaceMeta、sharedDocsCache、LocalDocStore、currentDoc、編輯器與篩選全部同步
        for (const docId of ['doc-ai-1', 'doc-ai-2', 'doc-ai-3']) {
          expect(workspaceMeta.value?.docMeta[docId]?.tags).toEqual([]);
          expect(sharedDocsCache.value[docId]?.tags).toEqual([]);
        }
        expect(putBatchSpy).toHaveBeenCalled();
        const batchCallDocs = putBatchSpy.mock.calls.flatMap((c) => c[0] as Document[]);
        expect(batchCallDocs.some((d) => d.id === 'doc-ai-1' && (d.tags || []).length === 0)).toBe(true);

        expect(currentDoc.value?.id).toBe('doc-ai-1');
        expect(currentDoc.value?.tags).toEqual([]);
        expect(currentDoc.value?.blocks[0]?.content).not.toContain('#AI');
        const updatedEditable = container.querySelector('.nraft-block-item__paragraph') as HTMLDivElement;
        expect(updatedEditable?.textContent).not.toContain('#AI');

        expect(activeTag.value).toBeNull();
        expect(activeFolderId.value).toBe('all');
        expect(localStorage.getItem('nraft_active_folder_id')).toBe('all');
        expect(container.querySelector('[data-testid="settings-tag-row"][data-tag="AI"]')).toBeNull();
        expect(container.querySelector('[data-testid="settings-tags-empty"]')).toBeTruthy();

        // 驗證已透過 BroadcastChannel 廣播 WORKSPACE_TAG_DELETED
        const tagBroadcast = MockBroadcastChannel.postedMessages.find(
          (m) => m.channel === WORKSPACE_SYNC_CHANNEL_NAME && m.data?.type === 'WORKSPACE_TAG_DELETED'
        );
        expect(tagBroadcast).toBeTruthy();
        expect(tagBroadcast?.data).toMatchObject({
          type: 'WORKSPACE_TAG_DELETED',
          wsId: WORKSPACE_ID,
          tag: 'AI',
          updatedDocIds: ['doc-ai-1', 'doc-ai-2', 'doc-ai-3'],
        });

        // 推進計時器 > 600ms：確認原本待發的編輯器防抖存檔已被外部更新取消，絕不把舊 #AI 倒寫回後端
        await act(async () => {
          await vi.advanceTimersByTimeAsync(700);
        });
        expect(saveDocSpy).toHaveBeenCalledTimes(0);

        // 4. API 失敗保底驗證：deleteWorkspaceTag reject 時顯示錯誤 toast，且不假刪除任何資料
        customWorkspaceTags.value = ['保留'];
        workspaceMeta.value = {
          ...workspaceMeta.value!,
          docMeta: {
            ...workspaceMeta.value!.docMeta,
            'doc-ai-2': {
              ...workspaceMeta.value!.docMeta['doc-ai-2'],
              tags: ['保留'],
            },
          },
        };
        await act(async () => {
          await vi.advanceTimersByTimeAsync(20);
        });

        const keepDeleteBtn = container.querySelector(
          '[data-testid="settings-tag-delete-btn"][data-tag="保留"]'
        ) as HTMLButtonElement;
        expect(keepDeleteBtn).toBeTruthy();
        await act(async () => {
          keepDeleteBtn.click();
        });
        const keepConfirmBtn = container.querySelector(
          '[data-testid="settings-tag-confirm-delete-btn"]'
        ) as HTMLButtonElement;
        expect(keepConfirmBtn).toBeTruthy();
        await act(async () => {
          keepConfirmBtn.click();
        });
        await act(async () => {
          await vi.advanceTimersByTimeAsync(30);
        });

        expect(deleteWorkspaceTagSpy).toHaveBeenCalledWith(WORKSPACE_ID, '保留');
        expect(toastMessage.value?.text).toContain('刪除標籤「#保留」失敗');
        expect(toastMessage.value?.text).toContain('伺服器暫時不可用');
        expect(workspaceMeta.value?.docMeta['doc-ai-2']?.tags).toEqual(['保留']);
        expect(customWorkspaceTags.value).toEqual(['保留']);
        expect(
          container.querySelector('[data-testid="settings-tag-row"][data-tag="保留"]')
        ).toBeTruthy();
      });
    });

    it('TC-TAG-WS-04: 純自訂標籤直刪不打 API、跨工作區瞬態隔離、Viewer 權限禁用與 Sidebar Popover 防污染', async () => {
      const aiDocs = buildThreeAiDocs();
      const { docMetaMap } = setupWorkspaceMocks(aiDocs);
      const deleteWorkspaceTagSpy = vi.spyOn(ApiService, 'deleteWorkspaceTag').mockResolvedValue({
        tag: 'AI',
        updatedDocIds: [],
        updatedDocs: [],
        removedCount: 0,
      });

      // (a) 純自訂標籤（count === 0）直刪不呼叫後端 API
      workspaceMeta.value = {
        workspaceId: WORKSPACE_ID,
        name: '標籤與縮放測試空間',
        ownerEmail: 'tester@nraft.do',
        folders: [],
        docMeta: docMetaMap,
        settings: {},
      } as any;
      customWorkspaceTags.value = ['待辦'];
      settingsTargetMenu.value = 'tags';

      await act(async () => {
        render(<WorkspaceSettings onClose={vi.fn()} onSaveAiSettings={vi.fn()} />, container);
      });
      await act(async () => {
        await Promise.resolve();
      });

      const todoRow = container.querySelector('[data-testid="settings-tag-row"][data-tag="待辦"]') as HTMLElement;
      expect(todoRow).toBeTruthy();
      expect(todoRow.getAttribute('data-tag-count')).toBe('0');
      expect(todoRow.getAttribute('data-tag-source')).toBe('custom');

      const todoDeleteBtn = container.querySelector(
        '[data-testid="settings-tag-delete-btn"][data-tag="待辦"]'
      ) as HTMLButtonElement;
      await act(async () => {
        todoDeleteBtn.click();
      });

      expect(customWorkspaceTags.value).toEqual([]);
      expect(container.querySelector('[data-testid="settings-tag-row"][data-tag="待辦"]')).toBeNull();
      expect(container.querySelector('[data-testid="settings-tag-delete-confirm"]')).toBeNull();
      expect(deleteWorkspaceTagSpy).toHaveBeenCalledTimes(0);

      // (b) 跨工作區切換瞬態隔離：currentWorkspaceId 已切換為 ws-other，但 workspaceMeta 仍停留在舊空間 WORKSPACE_ID
      render(null, container);
      currentWorkspaceId.value = 'ws-other';
      settingsTargetMenu.value = 'tags';
      await act(async () => {
        render(<WorkspaceSettings onClose={vi.fn()} onSaveAiSettings={vi.fn()} />, container);
      });
      await act(async () => {
        await Promise.resolve();
      });

      expect(container.querySelector('[data-testid="settings-tag-row"][data-tag="AI"]')).toBeNull();
      expect(container.querySelector('[data-testid="settings-tags-empty"]')).toBeTruthy();

      // (c) Viewer 權限防護：role === 'viewer' 時 count > 0 的刪除鈕為 disabled 且不展開確認列
      render(null, container);
      currentWorkspaceId.value = WORKSPACE_ID;
      vi.spyOn(ApiService, 'listWorkspaces').mockResolvedValue([
        {
          id: WORKSPACE_ID,
          name: '唯讀協作空間',
          type: 'team',
          role: 'viewer',
          memberCount: 2,
        } as any,
      ]);
      settingsTargetMenu.value = 'tags';
      await act(async () => {
        render(<WorkspaceSettings onClose={vi.fn()} onSaveAiSettings={vi.fn()} />, container);
      });
      await act(async () => {
        await new Promise((r) => setTimeout(r, 10));
      });

      const viewerAiDeleteBtn = container.querySelector(
        '[data-testid="settings-tag-delete-btn"][data-tag="AI"]'
      ) as HTMLButtonElement;
      expect(viewerAiDeleteBtn).toBeTruthy();
      expect(viewerAiDeleteBtn.disabled).toBe(true);
      await act(async () => {
        viewerAiDeleteBtn.click();
      });
      expect(container.querySelector('[data-testid="settings-tag-delete-confirm"]')).toBeNull();
      expect(deleteWorkspaceTagSpy).toHaveBeenCalledTimes(0);

      // (d) Sidebar 標籤搜尋 Popover 輸入既有文章標籤 ai / #AI 按 Enter -> 切換篩選且不污染 customWorkspaceTags
      render(null, container);
      customWorkspaceTags.value = [];
      activeTag.value = null;
      activeFolderId.value = 'all';

      await act(async () => {
        render(
          <Sidebar
            folders={[]}
            docMeta={docMetaMap}
            currentWorkspaceId={WORKSPACE_ID}
            onSelectDoc={vi.fn()}
            onNewDoc={vi.fn()}
            onCreateFolder={vi.fn()}
            onDeleteFolder={vi.fn()}
          />,
          container
        );
      });

      const openPopoverBtn = container.querySelector(
        'button[aria-label="搜尋或新增標籤"]'
      ) as HTMLButtonElement;
      expect(openPopoverBtn).toBeTruthy();
      await act(async () => {
        openPopoverBtn.click();
      });

      const popoverInput = container.querySelector('.popover-search-input') as HTMLInputElement;
      expect(popoverInput).toBeTruthy();
      await act(async () => {
        popoverInput.value = 'ai';
        popoverInput.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        popoverInput.dispatchEvent(
          new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
        );
      });

      expect(activeTag.value).toBe('AI');
      expect(activeFolderId.value).toBe('tag:AI');
      expect(customWorkspaceTags.value).toEqual([]);

      // 再測帶井號的 #AI
      activeTag.value = null;
      activeFolderId.value = 'all';
      await act(async () => {
        const reopenBtn = container.querySelector(
          'button[aria-label="搜尋或新增標籤"]'
        ) as HTMLButtonElement;
        if (!container.querySelector('.popover-search-input')) {
          reopenBtn.click();
        }
      });
      const popoverInput2 = container.querySelector('.popover-search-input') as HTMLInputElement;
      expect(popoverInput2).toBeTruthy();
      await act(async () => {
        popoverInput2.value = '#AI';
        popoverInput2.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        popoverInput2.dispatchEvent(
          new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
        );
      });

      expect(activeTag.value).toBe('AI');
      expect(activeFolderId.value).toBe('tag:AI');
      expect(customWorkspaceTags.value).toEqual([]);
    });

    it('TC-TAG-WS-05: 跨分頁 BroadcastChannel 接收 WORKSPACE_TAG_DELETED 即時同步 docMeta、開啟中文件、快取與篩選狀態並隔離跨空間廣播', async () => {
      await withMockBroadcastChannel(async () => {
        const aiDocs = buildThreeAiDocs().slice(0, 2);
        const { docMetaMap, docsById } = setupWorkspaceMocks(aiDocs);
        const putDocSpy = vi.spyOn(LocalDocStore, 'putDoc');
        const getDocSpy = vi.spyOn(ApiService, 'getDoc');
        const getMetaSpy = vi.spyOn(ApiService, 'getMeta');

        customWorkspaceTags.value = ['AI', '保留'];
        localStorage.setItem('nraft_workspace_tags', JSON.stringify(['AI', '保留']));

        await act(async () => {
          render(<App />, container);
        });
        await act(async () => {
          await new Promise((r) => setTimeout(r, 40));
        });

        // 切換至 #AI 篩選並開啟 doc-ai-1 進入編輯器
        const sidebarAiRow = findSidebarTagRow(container, 'AI');
        expect(sidebarAiRow).toBeTruthy();
        await act(async () => {
          sidebarAiRow!.click();
        });
        await act(async () => {
          findCardByTitle(container, 'AI 筆記一')!.click();
        });
        await act(async () => {
          await new Promise((r) => setTimeout(r, 40));
        });

        expect(activeTag.value).toBe('AI');
        expect(activeFolderId.value).toBe('tag:AI');
        expect(currentDoc.value?.id).toBe('doc-ai-1');

        // 預先模擬未開啟文件 doc-ai-2 已存在舊版快取於 sharedDocsCache
        sharedDocsCache.value = {
          ...sharedDocsCache.value,
          'doc-ai-2': JSON.parse(JSON.stringify(docsById.get('doc-ai-2')!)),
        };

        const getMetaCallsBefore = getMetaSpy.mock.calls.length;
        const getDocCallsBefore = getDocSpy.mock.calls.length;

        // 模擬另一分頁已完成後端刪除，更新遠端資料狀態
        for (const docId of ['doc-ai-1', 'doc-ai-2']) {
          const prev = docsById.get(docId)!;
          const updated: Document = {
            ...JSON.parse(JSON.stringify(prev)),
            tags: [],
            updatedAt: prev.updatedAt + 1000,
            blocks: prev.blocks.map((b) => ({
              ...b,
              content: b.content.replace(/#AI\s*/g, '').trim(),
            })),
          };
          docsById.set(docId, updated);
          docMetaMap[docId] = {
            ...docMetaMap[docId],
            tags: [],
            updatedAt: updated.updatedAt,
          };
        }

        const peerChannel = new MockBroadcastChannel(WORKSPACE_SYNC_CHANNEL_NAME);

        // 先驗證：跨空間廣播與本分頁自身廣播必須被忽略
        await act(async () => {
          peerChannel.postMessage({
            type: 'WORKSPACE_TAG_DELETED',
            wsId: 'ws-unrelated',
            tag: 'AI',
            updatedDocIds: ['doc-ai-1'],
            senderId: 'tab-other-peer',
            timestamp: Date.now(),
          });
          peerChannel.postMessage({
            type: 'WORKSPACE_TAG_DELETED',
            wsId: WORKSPACE_ID,
            tag: 'AI',
            updatedDocIds: ['doc-ai-1'],
            senderId: WORKSPACE_TAB_INSTANCE_ID,
            timestamp: Date.now(),
          });
        });
        expect(activeTag.value).toBe('AI');
        expect(customWorkspaceTags.value).toContain('AI');
        expect(getMetaSpy.mock.calls.length).toBe(getMetaCallsBefore);
        expect(getDocSpy.mock.calls.length).toBe(getDocCallsBefore);

        // 正式由另一分頁發送同空間 WORKSPACE_TAG_DELETED 廣播
        await act(async () => {
          peerChannel.postMessage({
            type: 'WORKSPACE_TAG_DELETED',
            wsId: WORKSPACE_ID,
            tag: 'AI',
            updatedDocIds: ['doc-ai-1', 'doc-ai-2'],
            senderId: 'tab-other-peer',
            timestamp: Date.now(),
          });
        });
        await act(async () => {
          await new Promise((r) => setTimeout(r, 40));
        });

        peerChannel.close();

        // 驗證跨分頁完整同步
        expect(customWorkspaceTags.value).toEqual(['保留']);
        expect(activeTag.value).toBeNull();
        expect(activeFolderId.value).toBe('all');
        expect(localStorage.getItem('nraft_active_folder_id')).toBe('all');

        expect(getMetaSpy.mock.calls.length).toBeGreaterThan(getMetaCallsBefore);
        expect(workspaceMeta.value?.docMeta['doc-ai-1']?.tags).toEqual([]);
        expect(workspaceMeta.value?.docMeta['doc-ai-2']?.tags).toEqual([]);

        expect(getDocSpy).toHaveBeenCalledWith(WORKSPACE_ID, 'doc-ai-1');
        expect(currentDoc.value?.id).toBe('doc-ai-1');
        expect(currentDoc.value?.tags).toEqual([]);
        expect(currentDoc.value?.blocks[0]?.content).not.toContain('#AI');
        expect(sharedDocsCache.value['doc-ai-1']?.tags).toEqual([]);
        expect(sharedDocsCache.value['doc-ai-2']).toBeUndefined();
        expect(putDocSpy).toHaveBeenCalledWith(
          expect.objectContaining({ id: 'doc-ai-1', tags: [] })
        );
      });
    });
  });
});
