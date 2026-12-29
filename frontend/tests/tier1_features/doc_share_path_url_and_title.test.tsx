import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { h } from 'preact';
import {
  buildDocSharePath,
  buildDocShareUrl,
  isDocPathname,
  isDocRouteLocation,
  isSafeDocRouteId,
  parseDocRoute,
  stripDocPathnameToRoot,
} from '../../src/utils/docRoute';
import { ShareExportModal } from '../../src/components/Editor/ShareExportModal';
import { App } from '../../src/app';
import { ApiService } from '../../src/services/api';
import { LocalDocStore } from '../../src/services/idb';
import {
  clearAuthSession,
  currentUser,
  currentWorkspaceId,
  setAuthSession,
  token,
} from '../../src/state/auth';
import {
  currentDoc,
  currentDocRole,
  docBreadcrumbs,
  resetWorkspaceDocCaches,
  workspaceMeta,
} from '../../src/state/docs';
import { activeView, isSharedDocView, toastMessage } from '../../src/state/ui';
import { createMockBlock, createMockDocument, mountComponent, waitNextTick } from '../test_helpers';
import type { Document } from '../../src/types';

async function flushAsync(ms = 40) {
  await new Promise((r) => setTimeout(r, ms));
  await waitNextTick();
}

describe('標準 Path 文件分享連結 (/doc/{docId})、向後相容路由與瀏覽器標題驗證套件', () => {
  let unmountFn: (() => void) | null = null;
  let clipboardText = '';

  beforeEach(() => {
    vi.restoreAllMocks();
    localStorage.clear();
    resetWorkspaceDocCaches();
    window.history.replaceState(null, '', '/');
    document.title = 'Nraft.do - 知識庫';
    clipboardText = '';
    toastMessage.value = null;
    token.value = null;
    currentUser.value = null;
    currentWorkspaceId.value = 'default';
    currentDoc.value = null;
    currentDocRole.value = 'owner';
    docBreadcrumbs.value = [];
    workspaceMeta.value = null;
    activeView.value = 'explorer';
    isSharedDocView.value = false;

    Object.defineProperty(navigator, 'clipboard', {
      value: {
        writeText: vi.fn(async (text: string) => {
          clipboardText = text;
        }),
      },
      configurable: true,
    });

    vi.spyOn(ApiService, 'getWorkspaceMembers').mockResolvedValue([]);
    vi.spyOn(LocalDocStore, 'getDoc').mockResolvedValue(undefined as any);
    vi.spyOn(LocalDocStore, 'putDoc').mockResolvedValue(undefined as any);
  });

  afterEach(() => {
    if (unmountFn) {
      unmountFn();
      unmountFn = null;
    }
    window.history.replaceState(null, '', '/');
    document.title = 'Nraft.do - 知識庫';
    vi.restoreAllMocks();
  });

  it('TC-DOC-ROUTE-01: docRoute.ts 產生標準 /doc/{id} 與 #block={blockId}，並 100% 相容所有舊路由且拒絕非法 ID', () => {
    // 1. 產生標準 Path 與完整 URL
    expect(buildDocSharePath('doc-abc_123')).toBe('/doc/doc-abc_123');
    expect(buildDocSharePath('doc-abc_123', 'blk-01')).toBe('/doc/doc-abc_123#block=blk-01');
    expect(buildDocShareUrl('https://nraft.do', 'doc-abc_123')).toBe('https://nraft.do/doc/doc-abc_123');
    expect(buildDocShareUrl('https://nraft.do///', 'doc-abc_123', 'blk-01')).toBe(
      'https://nraft.do/doc/doc-abc_123#block=blk-01'
    );

    // 2. isDocPathname 與 stripDocPathnameToRoot
    expect(isDocPathname('/doc/doc-123')).toBe(true);
    expect(isDocPathname('/doc/doc-123/')).toBe(true);
    expect(isDocPathname('/share/doc_456')).toBe(true);
    expect(isDocPathname('/')).toBe(false);
    expect(isDocPathname('/doc/bad!id')).toBe(false);
    expect(isDocPathname('/doc/a/b')).toBe(false);

    expect(stripDocPathnameToRoot('/doc/doc-123')).toBe('/');
    expect(stripDocPathnameToRoot('/share/doc-123/')).toBe('/');
    expect(stripDocPathnameToRoot('/invite')).toBe('/invite');
    expect(stripDocPathnameToRoot('')).toBe('/');

    // 3. parseDocRoute / isDocRouteLocation — 新舊格式全相容
    expect(parseDocRoute({ pathname: '/doc/doc-path-1', search: '', hash: '' })).toEqual({
      docId: 'doc-path-1',
    });
    expect(
      parseDocRoute({ pathname: '/doc/doc-path-1', search: '', hash: '#block=blk-9' })
    ).toEqual({
      docId: 'doc-path-1',
      blockId: 'blk-9',
    });
    expect(parseDocRoute({ pathname: '/share/doc-share-1', search: '', hash: '' })).toEqual({
      docId: 'doc-share-1',
    });
    expect(parseDocRoute({ pathname: '/', search: '?doc=doc-query-1', hash: '' })).toEqual({
      docId: 'doc-query-1',
    });
    expect(
      parseDocRoute({ pathname: '/', search: '?doc=doc-query-1&block=blk-q', hash: '' })
    ).toEqual({
      docId: 'doc-query-1',
      blockId: 'blk-q',
    });
    expect(parseDocRoute({ pathname: '/', search: '', hash: '#doc=doc-hash-1' })).toEqual({
      docId: 'doc-hash-1',
    });
    expect(
      parseDocRoute({ pathname: '/', search: '', hash: '#doc=doc-hash-1&block=blk-h2' })
    ).toEqual({
      docId: 'doc-hash-1',
      blockId: 'blk-h2',
    });
    expect(parseDocRoute({ pathname: '/', search: '', hash: '#/share/doc-legacy-share' })).toEqual({
      docId: 'doc-legacy-share',
    });
    expect(
      parseDocRoute({
        pathname: '/',
        search: '',
        hash: '#/share/doc-legacy-share?block=blk-s1',
      })
    ).toEqual({
      docId: 'doc-legacy-share',
      blockId: 'blk-s1',
    });

    // 4. 優先序：Hash 顯式指定優先於 Pathname（確保任一頁面修改 #doc=B 立即生效）
    expect(
      parseDocRoute({
        pathname: '/doc/doc-A',
        search: '',
        hash: '#doc=doc-B&block=blk-B1',
      })
    ).toEqual({
      docId: 'doc-B',
      blockId: 'blk-B1',
    });
    expect(
      parseDocRoute({
        pathname: '/doc/doc-A',
        search: '',
        hash: '#/share/doc-C',
      })
    ).toEqual({
      docId: 'doc-C',
    });

    // 5. 安全驗證：拒絕非法 ID 與非法 blockId
    expect(isSafeDocRouteId('valid_doc-01')).toBe(true);
    expect(isSafeDocRouteId('../etc/passwd')).toBe(false);
    expect(isSafeDocRouteId('bad!id')).toBe(false);
    expect(isSafeDocRouteId('has space')).toBe(false);
    expect(isSafeDocRouteId('')).toBe(false);
    expect(isSafeDocRouteId(null)).toBe(false);

    expect(parseDocRoute({ pathname: '/doc/../secret', search: '', hash: '' })).toBeNull();
    expect(parseDocRoute({ pathname: '/doc/bad!id', search: '', hash: '' })).toBeNull();
    expect(parseDocRoute({ pathname: '/', search: '', hash: '#doc=bad/id' })).toBeNull();
    expect(parseDocRoute({ pathname: '/', search: '', hash: '#/share/bad!id' })).toBeNull();
    expect(parseDocRoute({ pathname: '/', search: '?doc=javascript:alert(1)', hash: '' })).toBeNull();
    expect(isDocRouteLocation({ pathname: '/', search: '', hash: '#folder=fld-1' })).toBe(false);
    expect(isDocRouteLocation({ pathname: '/doc/doc-ok', search: '', hash: '' })).toBe(true);

    // 合法 docId 搭配非法 blockId 時，保留合法 docId 並忽略非法 blockId
    expect(
      parseDocRoute({ pathname: '/doc/doc-ok', search: '', hash: '#block=bad!blk' })
    ).toEqual({
      docId: 'doc-ok',
    });
  });

  it('TC-DOC-ROUTE-02: ShareExportModal 公開／連結分享與私有文件皆複製 ${origin}/doc/{id}，私有文件 Toast 明確提示會隱藏標題', async () => {
    const publicDoc: Document = createMockDocument({
      id: 'doc-pub-share',
      title: '對外產品說明書',
      isPublic: true,
      collaborationMode: 'link_view',
    });

    const mountedPub = mountComponent(
      h(ShareExportModal, {
        document: publicDoc,
        initialTab: 'share',
        onClose: vi.fn(),
      })
    );
    unmountFn = mountedPub.unmount;
    await waitNextTick();

    const pubCopyBtn = mountedPub.container.querySelector('.nui-primary-blue-btn') as HTMLButtonElement;
    expect(pubCopyBtn).not.toBeNull();
    pubCopyBtn.click();
    await flushAsync(20);

    expect(clipboardText).toBe(`${window.location.origin}/doc/doc-pub-share`);
    expect(toastMessage.value?.text).toBe('已複製多人協作連結至剪貼簿！');
    expect(toastMessage.value?.url).toBe(`${window.location.origin}/doc/doc-pub-share`);

    mountedPub.unmount();
    unmountFn = null;
    clipboardText = '';
    toastMessage.value = null;

    // 私有文件
    const privateDoc: Document = createMockDocument({
      id: 'doc-priv-share',
      title: '內部薪酬機密',
      isPublic: false,
      collaborationMode: 'collaborators_edit',
    });

    const mountedPriv = mountComponent(
      h(ShareExportModal, {
        document: privateDoc,
        initialTab: 'share',
        onClose: vi.fn(),
      })
    );
    unmountFn = mountedPriv.unmount;
    await waitNextTick();

    const privCopyBtn = mountedPriv.container.querySelector('.nui-primary-blue-btn') as HTMLButtonElement;
    expect(privCopyBtn).not.toBeNull();
    privCopyBtn.click();
    await flushAsync(20);

    expect(clipboardText).toBe(`${window.location.origin}/doc/doc-priv-share`);
    expect(toastMessage.value?.text).toBe(
      '已複製內部協作連結（僅授權成員可存取；私有文件預覽會隱藏標題以保護隱私）'
    );
    expect(toastMessage.value?.url).toBe(`${window.location.origin}/doc/doc-priv-share`);
  });

  it('TC-DOC-ROUTE-03: clearAuthSession 在 /doc/doc-secret 時立即清回路徑 / 且不殘留，登出後絕不誤入公開頁', async () => {
    const getPublicDocSpy = vi.spyOn(ApiService, 'getPublicDoc').mockResolvedValue({
      document: createMockDocument({ id: 'doc-secret', title: '機密文件' }),
      workspaceId: 'ws-1',
      role: 'viewer',
    });

    setAuthSession(
      'jwt-secret-session',
      { id: 'u-sec', email: 'owner@nraft.do', workspaces: ['ws-1'] },
      'ws-1'
    );
    window.history.replaceState(null, '', '/doc/doc-secret#block=blk-1');
    expect(window.location.pathname).toBe('/doc/doc-secret');

    clearAuthSession();
    await waitNextTick();

    expect(window.location.pathname).toBe('/');
    expect(window.location.hash).toBe('');
    expect(token.value).toBeNull();
    expect(currentDoc.value).toBeNull();
    expect(isSharedDocView.value).toBe(false);

    // 登出後渲染 App 應顯示登入頁且不可呼叫 getPublicDoc
    const { container, unmount } = mountComponent(h(App, {}));
    unmountFn = unmount;
    await flushAsync(40);

    expect(container.querySelector('.nui-auth-page')).not.toBeNull();
    expect(getPublicDocSpy).not.toHaveBeenCalled();

    unmount();
    unmountFn = null;

    // preserveDocHash: true 時（如 401 保留分享路徑），路徑應被保留不清除
    window.history.replaceState(null, '', '/doc/doc-public-keep');
    clearAuthSession({ preserveDocHash: true });
    expect(window.location.pathname).toBe('/doc/doc-public-keep');

    // 已登入切換不同工作區時，應清除舊工作區的 /doc/... 路徑回 /
    setAuthSession('jwt-ws1', { id: 'u-sec', email: 'owner@nraft.do', workspaces: ['ws-1', 'ws-2'] }, 'ws-1');
    window.history.replaceState(null, '', '/doc/doc-from-ws1');
    setAuthSession('jwt-ws2', { id: 'u-sec', email: 'owner@nraft.do', workspaces: ['ws-1', 'ws-2'] }, 'ws-2');
    expect(window.location.pathname).toBe('/');
  });

  it('TC-DOC-ROUTE-04: 未登入訪客直接開啟 /doc/doc-pub-1 與舊連結 /#doc=doc-pub-1 皆載入公開分享頁並設定瀏覽器標題為「文件名稱 - Nraft.do」', async () => {
    const publicDoc: Document = createMockDocument({
      id: 'doc-pub-1',
      workspaceId: 'ws-pub-demo',
      title: '產品架構白皮書',
      collaborationMode: 'link_view',
      isPublic: true,
      blocks: [createMockBlock({ id: 'b-pub-1', type: 'paragraph', content: '公開分享正文內容' })],
    });

    const getDocSpy = vi.spyOn(ApiService, 'getDoc').mockRejectedValue(new Error('401 Unauthorized'));
    const getPubSpy = vi.spyOn(ApiService, 'getPublicDoc').mockResolvedValue({
      document: publicDoc,
      workspaceId: 'ws-pub-demo',
      role: 'viewer',
      subDocs: {},
      ancestors: [],
    });

    // 1. 直接開啟新標準路徑 /doc/doc-pub-1
    window.history.replaceState(null, '', '/doc/doc-pub-1');
    const firstMount = mountComponent(h(App, {}));
    unmountFn = firstMount.unmount;
    await flushAsync(60);

    expect(getPubSpy).toHaveBeenCalledWith('doc-pub-1');
    expect(getDocSpy).not.toHaveBeenCalled();
    expect(isSharedDocView.value).toBe(true);
    expect(currentDoc.value?.id).toBe('doc-pub-1');
    expect(document.title).toBe('產品架構白皮書 - Nraft.do');
    expect(firstMount.container.textContent).toContain('公開分享正文內容');

    firstMount.unmount();
    unmountFn = null;

    // 2. 重置狀態後直接開啟舊連結 /#doc=doc-pub-1（100% 向後相容）
    getPubSpy.mockClear();
    currentDoc.value = null;
    isSharedDocView.value = false;
    activeView.value = 'explorer';
    document.title = 'Nraft.do - 知識庫';
    window.history.replaceState(null, '', '/#doc=doc-pub-1');

    const secondMount = mountComponent(h(App, {}));
    unmountFn = secondMount.unmount;
    await flushAsync(60);

    expect(getPubSpy).toHaveBeenCalledWith('doc-pub-1');
    expect(getDocSpy).not.toHaveBeenCalled();
    expect(isSharedDocView.value).toBe(true);
    expect(currentDoc.value?.id).toBe('doc-pub-1');
    expect(document.title).toBe('產品架構白皮書 - Nraft.do');
    expect(window.location.pathname).toBe('/doc/doc-pub-1');
    expect(secondMount.container.textContent).toContain('公開分享正文內容');

    secondMount.unmount();
    unmountFn = null;

    // 3. 舊連結 /#/share/doc-pub-1 與 /?doc=doc-pub-1 同樣 100% 相容
    for (const legacyUrl of ['/#/share/doc-pub-1', '/?doc=doc-pub-1']) {
      getPubSpy.mockClear();
      currentDoc.value = null;
      isSharedDocView.value = false;
      activeView.value = 'explorer';
      document.title = 'Nraft.do - 知識庫';
      window.history.replaceState(null, '', legacyUrl);

      const legacyMount = mountComponent(h(App, {}));
      unmountFn = legacyMount.unmount;
      await flushAsync(60);

      expect(getPubSpy).toHaveBeenCalledWith('doc-pub-1');
      expect(isSharedDocView.value).toBe(true);
      expect(currentDoc.value?.id).toBe('doc-pub-1');
      expect(document.title).toBe('產品架構白皮書 - Nraft.do');

      legacyMount.unmount();
      unmountFn = null;
    }
  });
});
