import { h } from 'preact';
import { lazy, Suspense } from 'preact/compat';
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'preact/hooks';
import './styles/main.scss';
import {
  token,
  currentUser,
  currentWorkspaceId,
  setAuthSession,
  clearAuthSession,
  authNoticeMessage,
} from './state/auth';
import {
  workspaceMeta,
  currentDoc,
  currentDocRole,
  currentBacklinks,
  graphData,
  mindmapData,
  lastSavedAt,
  isSaving,
  docBreadcrumbs,
  dedupeBreadcrumbs,
  buildAncestryBreadcrumbs,
  sharedDocsCache,
  upsertSharedDoc,
  mergeSharedDocs,
  removeSharedDocs,
  registerKnownSubDocIdsFromDocs,
  consumeBreadcrumbNavTarget,
  markBreadcrumbNavTarget,
  clearBreadcrumbNavTarget,
  applyLocalDocMove,
  applyLocalDocsReorder,
  applyLocalFolderCreate,
  applyLocalFolderUpdate,
  applyLocalFoldersReorder,
  applyLocalFolderDelete,
  hasPendingFolderReorder,
  normalizeFolderId,
  getWorkspaceFolderMutationSeq,
  getDocFolderMutationSeq,
  getDocContentMutationSeq,
  bumpDocContentMutationSeq,
  WORKSPACE_SYNC_CHANNEL_NAME,
  WORKSPACE_TAB_INSTANCE_ID,
} from './state/docs';
import { sortFoldersStable } from './utils/folderUtils';
import { normalizeInlineTag } from './utils/inlineTags';
import {
  collectDescendantIdsInMeta,
  extractSubDocIdsFromBlocks,
} from './utils/docFilter';
import {
  isEditableKeyboardTarget,
  isHierarchyBackShortcut,
  resolveParentHierarchyTarget,
} from './utils/breadcrumbNav';
import {
  resolveBrowserDocumentTitle,
  syncBrowserDocumentTitle,
} from './utils/documentTitle';
import {
  buildDocSharePath,
  buildDocShareUrl,
  isDocPathname,
  parseDocRoute,
  stripDocPathnameToRoot,
} from './utils/docRoute';
import {
  ActiveView,
  activeView,
  activePluginId,
  showAISidebar,
  showFormatPanel,
  isSharedDocView,
  showSettingsModal,
  showWorkspaceSettingsModal,
  showCreateWorkspaceModal,
  showPublishModal,
  showShareModal,
  showExportModal,
  sidebarCollapsed,
  isPublishing,
  toastMessage,
  activeFolderId,
  editingFolderId,
  creatingSubfolderParentId,
  folderTreeExpandCommand,
  openTabs,
  activeTabId,
  AppTab,
  ContextMenuState,
  editorLeftSidebarMode,
  appTheme,
  appAccentColor,
  appIcon,
  soundOnStartup,
  applyThemeAndAccent,
  saveAiCustomConfig,
  resetSidebarWidths,
  activeTag,
  removeWorkspaceTags,
  activeTaskInboxDocId,
  moveDocModalState,
  initResponsiveListener,
  isMobile,
  isTablet,
  isTabletDown,
  isDesktop,
  isWide,
  breakpoint,
  mobileExplorerView,
  toggleStarredDoc,
  requestJumpToBlock,
} from './state/ui';
import { ApiService } from './services/api';
import { isSafeInlineUrl } from './utils/inlineMarkdown';
import { applyAppIconToDOM, playUISound } from './utils/soundHaptics';
import { installContextMenuGuard } from './utils/contextMenuGuard';
import { LocalDocStore } from './services/idb';
import {
  fetchWorkspaceNotifications,
  fetchWorkspaceReminders,
  resetNotificationsState,
} from './state/notifications';
import { Toast } from './components/Common/Toast';
import { AuthPage } from './components/Auth/AuthPage';
import { WorkspaceShell } from './components/Workspace/WorkspaceShell';
import { activeSlidesDoc, installedPlugins, isPluginActive } from './state/plugins';
import { getWorkspacePluginAppComponent } from './plugins/registry';
import { DocSummary, Document, Folder } from './types';

// 非預設彈窗與 SSO 彈窗採 lazy() 動態分包
const SSOPopup = lazy(() =>
  import('./components/Auth/SSOPopup').then((m) => ({ default: m.SSOPopup }))
);
const WorkspaceSettings = lazy(() =>
  import('./components/Settings/WorkspaceSettings').then((m) => ({ default: m.WorkspaceSettings }))
);
const CreateWorkspaceModal = lazy(() =>
  import('./components/Workspace/CreateWorkspaceModal').then((m) => ({ default: m.CreateWorkspaceModal }))
);

/**
 * 獨立 SSO 彈窗容器：在 App 早退分支中仍同步深淺色主題、強調色與應用程式圖示，
 * 且保持自身 Hook 順序獨立，避免違反 Preact Hooks 呼叫順序規則。
 */
function SSOPopupShell() {
  useLayoutEffect(() => {
    applyThemeAndAccent(appTheme.value, appAccentColor.value);
    applyAppIconToDOM(appIcon.value);

    if (typeof window !== 'undefined' && window.matchMedia) {
      const mql = window.matchMedia('(prefers-color-scheme: dark)');
      const handleSystemChange = () => {
        if (appTheme.value === 'system') {
          applyThemeAndAccent('system', appAccentColor.value);
        }
      };
      mql.addEventListener?.('change', handleSystemChange);
      return () => mql.removeEventListener?.('change', handleSystemChange);
    }
  }, []);

  return (
    <Suspense fallback={<div class="nui-boot-shell" role="status" aria-live="polite"><div class="nui-boot-shell__spinner" /></div>}>
      <SSOPopup />
    </Suspense>
  );
}

export function App() {
  // 檢測是否為獨立第三方 SSO 彈窗視窗
  const isPopup = typeof window !== 'undefined' && (
    window.location.pathname.startsWith('/auth/sso/popup') ||
    window.location.search.includes('sso_popup=true') ||
    window.location.hash.startsWith('#/sso-popup')
  );
  if (isPopup) {
    return <SSOPopupShell />;
  }

  // WebMCP 漸進增強唯讀工具註冊（僅在支援 navigator.modelContext.registerTool 的環境按需載入並自動清理）
  useEffect(() => {
    if (
      typeof navigator === 'undefined' ||
      !('modelContext' in navigator) ||
      typeof (navigator as Navigator & { modelContext?: { registerTool?: unknown } }).modelContext?.registerTool !== 'function'
    ) {
      return;
    }
    let disposed = false;
    let cleanup: (() => void) | null = null;
    void import('./utils/webmcp')
      .then(({ registerNraftWebMCPTools }) => {
        if (disposed) return;
        cleanup = registerNraftWebMCPTools();
      })
      .catch(() => {});
    return () => {
      disposed = true;
      cleanup?.();
    };
  }, []);

  // 記錄最近一個有效的工作區視圖，確保工作區設定僅以彈窗開啟，永不跳入白屏或麵包屑
  const lastNonSettingsViewRef = useRef<Exclude<ActiveView, 'settings'>>('explorer');
  const getSafeBackgroundView = (): Exclude<ActiveView, 'settings'> => {
    if (lastNonSettingsViewRef.current === 'editor' && !currentDoc.value) {
      return 'explorer';
    }
    if (
      lastNonSettingsViewRef.current === 'plugin' &&
      (!activePluginId.value || !isPluginActive(activePluginId.value))
    ) {
      return 'explorer';
    }
    return lastNonSettingsViewRef.current;
  };
  if (activeView.value !== 'settings') {
    lastNonSettingsViewRef.current =
      activeView.value === 'editor' && !currentDoc.value ? 'explorer' : activeView.value;
  }
  const effectiveView: Exclude<ActiveView, 'settings'> =
    activeView.value === 'settings' ? getSafeBackgroundView() : activeView.value;

  const redirectSettingsViewToModal = (fallbackView: Exclude<ActiveView, 'settings'>) => {
    showWorkspaceSettingsModal.value = true;
    activeView.value = fallbackView;
    const cleanedTabs = openTabs.value.filter((t) => t.type !== 'settings');
    if (cleanedTabs.length !== openTabs.value.length) {
      openTabs.value = cleanedTabs;
      if (!cleanedTabs.some((t) => t.id === activeTabId.value)) {
        const fallbackTab = cleanedTabs.find((t) => t.type === 'all') || cleanedTabs[0];
        if (fallbackTab) activeTabId.value = fallbackTab.id;
      }
    }
    if (typeof window !== 'undefined') {
      if (window.location.hash === '#view=settings') {
        const nextHash = fallbackView === 'explorer' ? '' : `#view=${fallbackView}`;
        const nextUrl = `${stripDocPathnameToRoot(window.location.pathname)}${window.location.search}${nextHash}`;
        try {
          window.history.replaceState(null, '', nextUrl);
        } catch {
          window.location.hash = nextHash;
        }
      }
      if (localStorage.getItem('nraft_last_view') === 'settings') {
        localStorage.setItem('nraft_last_view', fallbackView);
      }
    }
  };

  // Magic Link 邀請處理狀態
  const [isAcceptingInvite, setIsAcceptingInvite] = useState(false);

  // 發布彈窗狀態
  const [publishSlug, setPublishSlug] = useState('');
  const [publishResultURL, setPublishResultURL] = useState('');
  const [isPublishingFolder, setIsPublishingFolder] = useState(false);
  const [isCloudflareDeployed, setIsCloudflareDeployed] = useState(false);

  // 資料夾移動與安全刪除確認彈窗狀態
  const [moveFolderTarget, setMoveFolderTarget] = useState<Folder | null>(null);
  const [deleteFolderTarget, setDeleteFolderTarget] = useState<Folder | null>(null);

  // 單調遞增請求序號：防止快速切換文件、切換視圖或切換工作區時舊非同步回應倒蓋最新狀態
  const initWorkspaceSeqRef = useRef<number>(0);
  const skipNextInitWorkspaceIdRef = useRef<string | null>(null);
  const loadDocSeqRef = useRef<number>(0);
  const saveDocReqSeqByDocRef = useRef<Map<string, number>>(new Map());
  const subDocTodoSaveQueueRef = useRef<Map<string, Promise<void>>>(new Map());
  const inFlightSaveCountRef = useRef<number>(0);
  const prevActiveViewRef = useRef(activeView.value);
  const allDocsSummaryList = useMemo(
    () => Object.values(workspaceMeta.value?.docMeta || {}),
    [workspaceMeta.value?.docMeta]
  );

  // 若請求飛行中主動切換至非編輯器視圖，使先前飛行中的 loadDoc 自動作廢；離開唯讀分享時重置角色
  useEffect(() => {
    const prevView = prevActiveViewRef.current;
    prevActiveViewRef.current = activeView.value;
    if (activeView.value !== 'editor') {
      loadDocSeqRef.current += 1;
      if (prevView === 'editor' && (isSharedDocView.value || currentDocRole.value === 'viewer')) {
        isSharedDocView.value = false;
        currentDoc.value = null;
        currentDocRole.value = 'owner';
      }
    }
  }, [activeView.value]);

  // 啟動時套用深淺色主題、強調色、應用程式圖示與啟動音效
  useEffect(() => {
    applyThemeAndAccent(appTheme.value, appAccentColor.value);
    applyAppIconToDOM(appIcon.value);

    if (soundOnStartup.value) {
      playUISound('startup');
    }

    if (typeof window !== 'undefined' && window.matchMedia) {
      const mql = window.matchMedia('(prefers-color-scheme: dark)');
      const handleSystemChange = () => {
        if (appTheme.value === 'system') {
          applyThemeAndAccent('system', appAccentColor.value);
        }
      };
      mql.addEventListener?.('change', handleSystemChange);
      return () => mql.removeEventListener?.('change', handleSystemChange);
    }
  }, []);

  // 防護機制：若任何路徑試圖將視圖切入 'settings'，立即導回背景視圖並以浮動彈窗顯示工作區設定
  useEffect(() => {
    if (activeView.value === 'settings') {
      redirectSettingsViewToModal(getSafeBackgroundView());
    }
  }, [activeView.value, currentDoc.value?.id]);

  // 登出或帳號清除時同步重置插件工作台狀態與插件分頁
  useEffect(() => {
    if (!token.value) {
      if (activePluginId.value !== null) {
        activePluginId.value = null;
      }
      const cleanedTabs = openTabs.value.filter((t) => t.type !== 'plugin');
      if (cleanedTabs.length !== openTabs.value.length) {
        openTabs.value = cleanedTabs;
      }
      if (activeView.value === 'plugin') {
        activeView.value = 'explorer';
      }
    }
  }, [token.value]);

  // 工作區切換或插件停用時防禦檢查
  useEffect(() => {
    const pid = activePluginId.value;
    if (activeView.value !== 'plugin' && !pid) return;
    if (activeView.value === 'plugin') {
      if (!pid || !isPluginActive(pid) || !getWorkspacePluginAppComponent(pid)) {
        activePluginId.value = null;
        activeView.value = 'explorer';
        const filtered = openTabs.value.filter(
          (t) => t.type !== 'plugin' || (t.pluginId && isPluginActive(t.pluginId))
        );
        if (filtered.length !== openTabs.value.length) {
          openTabs.value = filtered;
        }
        const allTab = openTabs.value.find((t) => t.type === 'all');
        activeTabId.value = allTab ? allTab.id : 'tab-all';
      }
    }
  }, [activeView.value, activePluginId.value, currentWorkspaceId.value, installedPlugins.value]);

  // 即時同步瀏覽器分頁標題
  const activeTaskInboxId = activeTaskInboxDocId.value;
  const activeTaskTitle = activeTaskInboxId
    ? sharedDocsCache.value[activeTaskInboxId]?.title ??
      workspaceMeta.value?.docMeta?.[activeTaskInboxId]?.title ??
      null
    : null;
  const activeFolderName =
    activeFolderId.value && activeFolderId.value !== '__trash__'
      ? workspaceMeta.value?.folders?.find((f) => f.id === activeFolderId.value)?.name ?? null
      : null;

  useEffect(() => {
    const nextTitle = resolveBrowserDocumentTitle({
      isAuthenticated: Boolean(token.value),
      isSharedDocView: isSharedDocView.value,
      effectiveView,
      currentDocTitle: currentDoc.value?.title,
      hasCurrentDoc: Boolean(currentDoc.value),
      activeTaskTitle,
      activeFolderId: activeFolderId.value,
      activeFolderName,
      activeTag: activeTag.value,
    });
    syncBrowserDocumentTitle(nextTitle);
  }, [
    token.value,
    isSharedDocView.value,
    effectiveView,
    currentDoc.value?.id,
    currentDoc.value?.title,
    activeTaskTitle,
    activeFolderId.value,
    activeFolderName,
    activeTag.value,
  ]);

  // 切入知識圖譜或心智圖時按需刷新拓撲資料
  useEffect(() => {
    const wsId = currentWorkspaceId.value;
    if (!wsId || !token.value) return;
    if (effectiveView === 'graph') {
      ApiService.getGraph(wsId)
        .then((g) => (graphData.value = g))
        .catch(() => {});
    } else if (effectiveView === 'mindmap') {
      ApiService.getMindmap(wsId)
        .then((m) => (mindmapData.value = m))
        .catch(() => {});
    }
  }, [effectiveView, currentWorkspaceId.value]);

  // 站內通知與到期提醒低頻輪詢
  useEffect(() => {
    const wsId = currentWorkspaceId.value;
    if (!token.value || !wsId || isSharedDocView.value) {
      if (!token.value) {
        resetNotificationsState();
      }
      return;
    }
    let timer: any = null;
    const pollNotifications = () => {
      if (!token.value || isSharedDocView.value || currentWorkspaceId.value !== wsId) return;
      void fetchWorkspaceNotifications(wsId);
      void fetchWorkspaceReminders(wsId);
    };
    pollNotifications();
    if (typeof window !== 'undefined') {
      window.addEventListener('focus', pollNotifications);
      timer = setInterval(pollNotifications, 60000);
    }
    return () => {
      if (typeof window !== 'undefined') {
        window.removeEventListener('focus', pollNotifications);
      }
      if (timer) clearInterval(timer);
    };
  }, [currentWorkspaceId.value, token.value, isSharedDocView.value]);

  // 切換視圖或文檔時自動恢復側邊欄預設寬度
  useEffect(() => {
    resetSidebarWidths();
  }, [
    activeView.value,
    activeTabId.value,
    activeFolderId.value,
    activeTag.value,
    currentDoc.value?.id,
    editorLeftSidebarMode.value,
  ]);

  // 多人工作區名稱與元資料即時同步（含 hasPendingFolderReorder / workspaceFolderMutationSeq 防倒蓋）
  useEffect(() => {
    if (!token.value) return;
    let timer: any = null;
    let channel: BroadcastChannel | null = null;

    const hasMetaChanged = (prev: any, nextFolders: any[], nextDocMeta: Record<string, any>, nextName?: string) => {
      if (!prev) return true;
      if (nextName && prev.name !== nextName) return true;
      const prevFolders = Array.isArray(prev.folders) ? prev.folders : [];
      if (prevFolders.length !== nextFolders.length) return true;
      for (let i = 0; i < nextFolders.length; i++) {
        const pf = prevFolders[i];
        const nf = nextFolders[i];
        if (
          !pf ||
          !nf ||
          pf.id !== nf.id ||
          pf.name !== nf.name ||
          (pf.parentId || '') !== (nf.parentId || '') ||
          (pf.icon || '') !== (nf.icon || '') ||
          (pf.color || '') !== (nf.color || '') ||
          (pf.order || 0) !== (nf.order || 0) ||
          (pf.deletedAt || 0) !== (nf.deletedAt || 0)
        ) {
          return true;
        }
      }
      const prevDocMeta = prev.docMeta || {};
      const prevKeys = Object.keys(prevDocMeta);
      const nextKeys = Object.keys(nextDocMeta);
      if (prevKeys.length !== nextKeys.length) return true;
      for (const k of nextKeys) {
        const pd = prevDocMeta[k];
        const nd = nextDocMeta[k];
        if (!pd || !nd) return true;
        const prevTags = Array.isArray(pd.tags) ? pd.tags : [];
        const nextTags = Array.isArray(nd.tags) ? nd.tags : [];
        const tagsChanged =
          prevTags.length !== nextTags.length ||
          prevTags.some((t: string, idx: number) => t !== nextTags[idx]);
        if (
          normalizeFolderId(pd.folderId) !== normalizeFolderId(nd.folderId) ||
          pd.title !== nd.title ||
          (pd.updatedAt || 0) !== (nd.updatedAt || 0) ||
          (pd.order || 0) !== (nd.order || 0) ||
          (pd.deletedAt || 0) !== (nd.deletedAt || 0) ||
          tagsChanged
        ) {
          return true;
        }
      }
      return false;
    };

    const syncLatestMeta = async () => {
      const wsId = currentWorkspaceId.value;
      if (!wsId || !token.value) return;
      if (hasPendingFolderReorder(wsId)) return;
      const preFetchMutationSeq = getWorkspaceFolderMutationSeq();
      try {
        const latest = await ApiService.getMeta(wsId);
        if (!latest || typeof latest !== 'object' || !latest.docMeta) return;
        if (currentWorkspaceId.value !== wsId) return;
        if (hasPendingFolderReorder(wsId)) return;
        if (getWorkspaceFolderMutationSeq() !== preFetchMutationSeq) return;

        const prevMeta = workspaceMeta.value;
        const existingTrashEntries: Record<string, any> = {};
        for (const [k, v] of Object.entries(prevMeta?.docMeta || {})) {
          if (v && v.deletedAt && v.deletedAt > 0) {
            existingTrashEntries[k] = v;
          }
        }
        const mergedDocMeta: Record<string, any> = {
          ...existingTrashEntries,
          ...(latest.docMeta || {}),
        };
        const rawNextFolders = Array.isArray(latest.folders) ? latest.folders : (prevMeta?.folders || []);
        const nextFolders = sortFoldersStable(rawNextFolders);

        if (hasMetaChanged(prevMeta, nextFolders, mergedDocMeta, latest.name)) {
          workspaceMeta.value = {
            ...prevMeta,
            ...latest,
            folders: nextFolders,
            docMeta: mergedDocMeta,
          };
        }

        const latestDocMeta = latest.docMeta || {};
        if (currentDoc.value && latestDocMeta[currentDoc.value.id]) {
          const serverFolder = normalizeFolderId(latestDocMeta[currentDoc.value.id].folderId);
          if (normalizeFolderId(currentDoc.value.folderId) !== serverFolder || currentDoc.value.folderId !== serverFolder) {
            currentDoc.value = {
              ...currentDoc.value,
              folderId: serverFolder,
            };
          }
        }

        const prevCache = sharedDocsCache.value;
        let cacheChanged = false;
        const nextCache = { ...prevCache };
        for (const [docId, summary] of Object.entries(latestDocMeta)) {
          const serverFolder = normalizeFolderId((summary as any)?.folderId);
          if (nextCache[docId] && (normalizeFolderId(nextCache[docId].folderId) !== serverFolder || nextCache[docId].folderId !== serverFolder)) {
            nextCache[docId] = { ...nextCache[docId], folderId: serverFolder };
            cacheChanged = true;
          }
        }
        if (cacheChanged) {
          sharedDocsCache.value = nextCache;
        }

        if (typeof LocalDocStore.getAllDocs === 'function') {
          LocalDocStore.getAllDocs()
            .then((allCached) => {
              if (!Array.isArray(allCached)) return;
              if (currentWorkspaceId.value !== wsId) return;
              if (hasPendingFolderReorder(wsId)) return;
              if (getWorkspaceFolderMutationSeq() !== preFetchMutationSeq) return;
              for (const cached of allCached) {
                if (!cached?.id) continue;
                if (cached.workspaceId && cached.workspaceId !== wsId) continue;
                const serverSummary = latestDocMeta[cached.id];
                if (!serverSummary) continue;
                const serverFolder = normalizeFolderId((serverSummary as any).folderId);
                if (cached.folderId !== serverFolder) {
                  LocalDocStore.putDoc({ ...cached, folderId: serverFolder }).catch(() => {});
                }
              }
            })
            .catch(() => {});
        }

        if (latest.name && latest.name !== prevMeta?.name && currentUser.value?.workspaces) {
          const updatedWorkspaces = (currentUser.value.workspaces as any[]).map((w: any) => {
            if (typeof w === 'object' && w.id === wsId) {
              return { ...w, name: latest.name };
            }
            return w;
          });
          currentUser.value = { ...currentUser.value, workspaces: updatedWorkspaces };
          localStorage.setItem('nraft_user', JSON.stringify(currentUser.value));
        }
      } catch {
        // 容錯靜默
      }
    };

    const onFocus = () => {
      syncLatestMeta();
    };
    if (typeof window !== 'undefined') {
      window.addEventListener('focus', onFocus);
      timer = setInterval(syncLatestMeta, 8000);
      if (typeof BroadcastChannel !== 'undefined') {
        try {
          channel = new BroadcastChannel(WORKSPACE_SYNC_CHANNEL_NAME);
          channel.onmessage = (event) => {
            const data = event.data;
            if (!data || data.senderId === WORKSPACE_TAB_INSTANCE_ID) return;
            const wsId = currentWorkspaceId.value;
            if (data.type === 'WORKSPACE_RENAMED') {
              if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
                window.dispatchEvent(new CustomEvent('nraft:workspace-list-changed', { detail: data }));
              }
              if (data.wsId === wsId) {
                syncLatestMeta();
              }
            } else if (data.type === 'WORKSPACE_DELETED') {
              if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
                window.dispatchEvent(new CustomEvent('nraft:workspace-list-changed', { detail: data }));
              }
              if (data.wsId === wsId && data.fallbackWorkspaceId && data.fallbackWorkspaceId !== wsId) {
                void handleSwitchWorkspace(data.fallbackWorkspaceId);
              }
            } else if (data.type === 'DOC_MOVED') {
              if (data.wsId === wsId) {
                const missingLocally = Boolean(data.docId && !workspaceMeta.value?.docMeta?.[data.docId]);
                void applyLocalDocMove({
                  docId: data.docId,
                  sourceWorkspaceId: data.wsId,
                  targetWorkspaceId: data.targetWsId || data.wsId,
                  targetFolderId: data.targetFolderId ?? '',
                  movedSubDocIds: data.movedSubDocIds,
                  updatedAt: data.updatedAt,
                  onCloseTab: handleCloseTab,
                  broadcast: false,
                });
                if (missingLocally) {
                  syncLatestMeta();
                }
              } else if (data.targetWsId === wsId) {
                syncLatestMeta();
              }
            } else if (data.type === 'DOC_REORDERED' && data.wsId === wsId) {
              void applyLocalDocsReorder({
                workspaceId: data.wsId,
                orderedDocIds: data.orderedDocIds || [],
                targetFolderId: data.targetFolderId ?? '',
                broadcast: false,
              });
            } else if (data.type === 'FOLDER_CREATED' && data.wsId === wsId && data.folder) {
              applyLocalFolderCreate(data.folder, data.wsId, false);
            } else if (data.type === 'FOLDER_UPDATED' && data.wsId === wsId && data.folder) {
              applyLocalFolderUpdate(data.folder, data.wsId, false);
            } else if (data.type === 'FOLDERS_REORDERED' && data.wsId === wsId) {
              applyLocalFoldersReorder(
                data.wsId,
                data.parentId ?? '',
                Array.isArray(data.orderedFolderIds) ? data.orderedFolderIds : [],
                {
                  broadcast: false,
                  ...(Array.isArray(data.authoritativeFolders)
                    ? { authoritativeFolders: data.authoritativeFolders }
                    : {}),
                }
              );
            } else if (data.type === 'FOLDER_DELETED' && data.wsId === wsId) {
              void applyLocalFolderDelete(data.folderId, data.wsId, false, {
                mode: data.mode,
                deletedFolderIds: data.deletedFolderIds,
                trashedDocIds: data.trashedDocIds,
                onCloseTab: handleCloseTab,
              });
              const deletedSet = new Set<string>(
                Array.isArray(data.deletedFolderIds) && data.deletedFolderIds.length > 0
                  ? data.deletedFolderIds
                  : [data.folderId]
              );
              if (deletedSet.has(activeFolderId.value)) {
                activeFolderId.value = 'all';
              }
            } else if (data.type === 'WORKSPACE_TAG_DELETED' && data.wsId === wsId) {
              const deletedTag = typeof data.tag === 'string' ? normalizeInlineTag(data.tag) : '';
              if (deletedTag) {
                removeWorkspaceTags([deletedTag]);
                const currentActiveTag = activeTag.value ? normalizeInlineTag(activeTag.value) : null;
                const activeFolderTag = activeFolderId.value.startsWith('tag:')
                  ? normalizeInlineTag(activeFolderId.value.slice(4))
                  : null;
                if (
                  (currentActiveTag && currentActiveTag.toLowerCase() === deletedTag.toLowerCase()) ||
                  (activeFolderTag && activeFolderTag.toLowerCase() === deletedTag.toLowerCase()) ||
                  activeFolderId.value === `tag:${deletedTag}`
                ) {
                  activeTag.value = null;
                  activeFolderId.value = 'all';
                  try {
                    localStorage.setItem('nraft_active_folder_id', 'all');
                  } catch {}
                }
              }
              void syncLatestMeta();
              const updatedDocIds: string[] = Array.isArray(data.updatedDocIds)
                ? data.updatedDocIds.filter(
                    (id: unknown): id is string => typeof id === 'string' && Boolean(id)
                  )
                : [];
              const openDocId = currentDoc.value?.id;
              if (updatedDocIds.length > 0) {
                const prevCache = sharedDocsCache.value;
                let cacheDirty = false;
                const nextCache = { ...prevCache };
                for (const id of updatedDocIds) {
                  if (id !== openDocId && id in nextCache) {
                    delete nextCache[id];
                    cacheDirty = true;
                  }
                }
                if (cacheDirty) {
                  sharedDocsCache.value = nextCache;
                }
              }
              if (openDocId && updatedDocIds.includes(openDocId)) {
                const refreshSeq = bumpDocContentMutationSeq(openDocId);
                void ApiService.getDoc(wsId, openDocId)
                  .then((res) => {
                    const freshDoc = res?.document;
                    if (!freshDoc || freshDoc.id !== openDocId) return;
                    if (
                      currentWorkspaceId.value !== wsId ||
                      currentDoc.value?.id !== openDocId ||
                      getDocContentMutationSeq(openDocId) !== refreshSeq
                    ) {
                      return;
                    }
                    const normalizedFreshDoc: Document = {
                      ...freshDoc,
                      tags: Array.isArray(freshDoc.tags)
                        ? Array.from(
                            new Set(
                              freshDoc.tags
                                .map((t) => (typeof t === 'string' ? normalizeInlineTag(t) : ''))
                                .filter(Boolean)
                            )
                          )
                        : [],
                    };
                    currentDoc.value = normalizedFreshDoc;
                    upsertSharedDoc(normalizedFreshDoc);
                    if (typeof LocalDocStore.putDoc === 'function') {
                      LocalDocStore.putDoc(normalizedFreshDoc).catch(() => {});
                    }
                  })
                  .catch(() => {});
              }
            }
          };
        } catch {}
      }
    }

    return () => {
      if (typeof window !== 'undefined') {
        window.removeEventListener('focus', onFocus);
      }
      if (timer) clearInterval(timer);
      if (channel) channel.close();
    };
  }, [currentWorkspaceId.value, token.value]);

  // 初始化拉取、Hash 路由與 Magic Link 邀請處理
  useEffect(() => {
    if (typeof window !== 'undefined') {
      const urlParams = new URLSearchParams(window.location.search);
      const invToken = urlParams.get('token');
      if (
        invToken &&
        (window.location.pathname.startsWith('/invite') ||
          window.location.pathname === '/' ||
          window.location.pathname === '')
      ) {
        acceptMagicInvite(invToken);
        return;
      }
      if (window.location.hash.startsWith('#/invite/')) {
        const hashInvToken = decodeURIComponent(window.location.hash.slice('#/invite/'.length)).trim();
        if (hashInvToken) {
          acceptMagicInvite(hashInvToken);
          return;
        }
      }
    }

    const onHistoryChange = () => {
      void handleHashRoute({ fromHistory: true });
    };
    if (
      token.value &&
      skipNextInitWorkspaceIdRef.current &&
      skipNextInitWorkspaceIdRef.current === currentWorkspaceId.value
    ) {
      skipNextInitWorkspaceIdRef.current = null;
      if (typeof window !== 'undefined') {
        window.addEventListener('hashchange', onHistoryChange);
        window.addEventListener('popstate', onHistoryChange);
      }
      return () => {
        if (
          !skipNextInitWorkspaceIdRef.current ||
          skipNextInitWorkspaceIdRef.current !== currentWorkspaceId.value
        ) {
          initWorkspaceSeqRef.current += 1;
          loadDocSeqRef.current += 1;
        }
        if (typeof window !== 'undefined') {
          window.removeEventListener('hashchange', onHistoryChange);
          window.removeEventListener('popstate', onHistoryChange);
        }
      };
    }

    void handleHashRoute({ fromHistory: false });
    if (typeof window !== 'undefined') {
      window.addEventListener('hashchange', onHistoryChange);
      window.addEventListener('popstate', onHistoryChange);
    }
    if (token.value) {
      initWorkspace();
    }
    return () => {
      if (
        !skipNextInitWorkspaceIdRef.current ||
        skipNextInitWorkspaceIdRef.current !== currentWorkspaceId.value
      ) {
        initWorkspaceSeqRef.current += 1;
        loadDocSeqRef.current += 1;
      }
      if (typeof window !== 'undefined') {
        window.removeEventListener('hashchange', onHistoryChange);
        window.removeEventListener('popstate', onHistoryChange);
      }
    };
  }, [token.value, currentWorkspaceId.value]);

  // 統一的資訊階層返回執行器（供全域 Cmd+← 快捷鍵與編輯器返回按鈕共用）
  const handleNavigateHierarchyBack = (): boolean => {
    const target = resolveParentHierarchyTarget({
      activeView: activeView.value,
      activeFolderId: activeFolderId.value,
      currentDoc: currentDoc.value,
      docBreadcrumbs: docBreadcrumbs.value,
      folders: workspaceMeta.value?.folders,
      docMeta: workspaceMeta.value?.docMeta,
      isSharedDocView: isSharedDocView.value,
      isAuthenticated: Boolean(token.value),
    });
    if (!target) return false;

    if (target.type === 'doc') {
      docBreadcrumbs.value = target.nextBreadcrumbs;
      markBreadcrumbNavTarget(target.docId);
      void loadDoc(target.docId, true, { historyMode: 'push' });
    } else if (target.type === 'folder') {
      navigateToExplorerFolder(target.folderId, 'push');
    } else if (target.type === 'all') {
      navigateToExplorerFolder('all', 'push');
    } else if (target.type === 'exit-shared') {
      handleExitSharedView();
    }
    return true;
  };

  // 全域資訊階層返回快捷鍵
  const hierarchyBackHandlerRef = useRef<(e: KeyboardEvent) => void>(() => {});
  hierarchyBackHandlerRef.current = (e: KeyboardEvent) => {
    if (e.defaultPrevented) return;
    if (!isHierarchyBackShortcut(e)) return;
    if (isEditableKeyboardTarget(e.target) || isEditableKeyboardTarget(document.activeElement)) {
      return;
    }
    if (
      showWorkspaceSettingsModal.value ||
      showSettingsModal.value ||
      showCreateWorkspaceModal.value ||
      showPublishModal.value ||
      showShareModal.value ||
      showExportModal.value ||
      Boolean(activeSlidesDoc.value) ||
      Boolean(document.querySelector('dialog[open], .nui-modal-overlay, .nraft-modal-overlay, .nraft-settings-overlay'))
    ) {
      return;
    }

    if (handleNavigateHierarchyBack()) {
      e.preventDefault();
    }
  };
  useEffect(() => {
    if (typeof window === 'undefined') return;
    const listener = (e: KeyboardEvent) => hierarchyBackHandlerRef.current(e);
    window.addEventListener('keydown', listener);
    return () => window.removeEventListener('keydown', listener);
  }, []);

  // 初始化 RWD 響應式視窗監聽器與斷點狀態
  useEffect(() => {
    const cleanup = initResponsiveListener();
    return cleanup;
  }, []);

  // 平板／手機左右抽屜嚴格互斥 + 窄桌面自動收合 Mini Rail
  const prevDrawerStateRef = useRef({
    sidebarOpen: !sidebarCollapsed.value,
    aiOpen: showAISidebar.value && !isSharedDocView.value,
    formatOpen: effectiveView === 'editor' && showFormatPanel.value && !isSharedDocView.value,
    rawFormatOpen: showFormatPanel.value,
    tabletDown: isTabletDown.value,
    narrowDesktop: isDesktop.value && !isWide.value,
  });

  useEffect(() => {
    const tabletDown = isTabletDown.value;
    const narrowDesktop = isDesktop.value && !isWide.value;
    const sidebarOpen = !sidebarCollapsed.value;
    const aiOpen = showAISidebar.value && !isSharedDocView.value;
    const formatOpen = effectiveView === 'editor' && showFormatPanel.value && !isSharedDocView.value;
    const rawFormatOpen = showFormatPanel.value;
    const prev = prevDrawerStateRef.current;

    const sidebarJustOpened = sidebarOpen && !prev.sidebarOpen;
    const aiJustOpened = aiOpen && !prev.aiOpen;
    const formatJustOpened =
      rawFormatOpen && !prev.rawFormatOpen && effectiveView === 'editor' && !isSharedDocView.value;

    if (tabletDown) {
      if (aiJustOpened) {
        if (sidebarOpen) sidebarCollapsed.value = true;
        if (showFormatPanel.value) showFormatPanel.value = false;
      } else if (formatJustOpened) {
        if (sidebarOpen) sidebarCollapsed.value = true;
        if (showAISidebar.value) showAISidebar.value = false;
      } else if (sidebarJustOpened) {
        if (showAISidebar.value) showAISidebar.value = false;
        if (showFormatPanel.value) showFormatPanel.value = false;
      } else if (sidebarOpen && (aiOpen || formatOpen)) {
        if (showAISidebar.value) showAISidebar.value = false;
        if (showFormatPanel.value) showFormatPanel.value = false;
      }
    } else if (narrowDesktop) {
      const enteredNarrowDesktop = !prev.narrowDesktop && !prev.tabletDown;
      if (aiJustOpened || formatJustOpened || (enteredNarrowDesktop && (aiOpen || formatOpen))) {
        if (sidebarOpen) {
          sidebarCollapsed.value = true;
        }
      } else if (sidebarOpen && aiOpen) {
        if (sidebarJustOpened) {
          showAISidebar.value = false;
        } else {
          sidebarCollapsed.value = true;
        }
      }
    }

    prevDrawerStateRef.current = {
      sidebarOpen: !sidebarCollapsed.value,
      aiOpen: showAISidebar.value && !isSharedDocView.value,
      formatOpen: effectiveView === 'editor' && showFormatPanel.value && !isSharedDocView.value,
      rawFormatOpen: showFormatPanel.value,
      tabletDown,
      narrowDesktop,
    };
  }, [
    isTabletDown.value,
    isDesktop.value,
    isWide.value,
    sidebarCollapsed.value,
    showAISidebar.value,
    showFormatPanel.value,
    effectiveView,
    isSharedDocView.value,
  ]);

  useEffect(() => installContextMenuGuard(), []);

  const acceptMagicInvite = async (invToken: string) => {
    setIsAcceptingInvite(true);
    try {
      const res = await ApiService.acceptInvite(invToken);
      if (res.code === 0 && res.data) {
        setAuthSession(res.data.token, res.data.user, res.data.workspaceId);
        if (typeof window !== 'undefined') {
          window.history.replaceState({}, document.title, '/');
        }
        playUISound('click');
        toastMessage.value = { text: `歡迎加入「${res.data.workspaceName}」！` };
        await initWorkspace();
      } else {
        toastMessage.value = { text: `${res.error || '無效或已過期的邀請連結'}` };
        if (typeof window !== 'undefined') {
          window.history.replaceState({}, document.title, '/');
        }
      }
    } catch (err: any) {
      toastMessage.value = { text: `加入空間失敗: ${err.message || '請稍後再試'}` };
      if (typeof window !== 'undefined') {
        window.history.replaceState({}, document.title, '/');
      }
    } finally {
      setIsAcceptingInvite(false);
    }
  };

  const applySharedDocPayload = (
    publicData: {
      document: Document;
      role?: 'owner' | 'editor' | 'viewer';
      subDocs?: Record<string, Document>;
      ancestors?: Array<{ id: string; title: string }>;
    },
    preserveBreadcrumbs = false
  ) => {
    const docObj = publicData.document;
    upsertSharedDoc(docObj);
    if (publicData.subDocs) {
      mergeSharedDocs(publicData.subDocs);
    }
    LocalDocStore.putDoc(docObj).catch(() => {});

    const metaMap = workspaceMeta.value?.docMeta;
    if (preserveBreadcrumbs && docBreadcrumbs.value.length > 0) {
      docBreadcrumbs.value = dedupeBreadcrumbs(docBreadcrumbs.value, docObj.id, metaMap);
    } else if (publicData.ancestors && publicData.ancestors.length > 0) {
      docBreadcrumbs.value = dedupeBreadcrumbs(publicData.ancestors, docObj.id, metaMap);
    } else {
      docBreadcrumbs.value = buildAncestryBreadcrumbs(docObj.id, metaMap, docObj);
    }

    currentDoc.value = docObj;
    currentDocRole.value = !token.value
      ? (docObj.collaborationMode === 'link_edit' ? 'editor' : 'viewer')
      : (publicData.role || (docObj.collaborationMode === 'link_edit' ? 'editor' : 'viewer'));
    currentBacklinks.value = [];
    lastSavedAt.value = docObj.updatedAt;
    activeView.value = 'editor';
    isSharedDocView.value = !token.value || (currentDocRole.value !== 'owner' && currentDocRole.value !== 'editor');
    if (isSharedDocView.value) {
      sidebarCollapsed.value = isTabletDown.value;
      editorLeftSidebarMode.value = 'document';
      showFormatPanel.value = false;
      showAISidebar.value = false;
      const savedTheme = typeof window !== 'undefined' ? localStorage.getItem('nraft_theme') : null;
      if (!savedTheme) {
        appTheme.value = 'light';
        applyThemeAndAccent('light', appAccentColor.value);
      }
    }
  };

  const handleExitSharedView = () => {
    loadDocSeqRef.current += 1;
    isSharedDocView.value = false;
    currentDoc.value = null;
    currentDocRole.value = 'owner';
    currentBacklinks.value = [];
    docBreadcrumbs.value = [];
    clearBreadcrumbNavTarget();
    activeView.value = 'explorer';
    activeTabId.value = 'tab-all';
    sidebarCollapsed.value = isTabletDown.value;
    if (typeof window !== 'undefined') {
      const hasDocPath = isDocPathname(window.location.pathname);
      if (
        hasDocPath ||
        window.location.hash.startsWith('#doc=') ||
        window.location.hash.startsWith('#/share/')
      ) {
        const cleanUrl = `${stripDocPathnameToRoot(window.location.pathname)}${window.location.search}`;
        try {
          window.history.replaceState(null, '', cleanUrl);
        } catch {
          window.location.hash = '';
        }
      }
      localStorage.setItem('nraft_last_view', 'explorer');
      localStorage.removeItem('nraft_active_doc_id');
    }
  };

  const updateLocationHash = (nextHash: string, historyMode: 'push' | 'replace' = 'push') => {
    if (typeof window === 'undefined') return;
    const normalized = nextHash ? (nextHash.startsWith('#') ? nextHash : `#${nextHash}`) : '';
    const basePathname = stripDocPathnameToRoot(window.location.pathname);
    const nextUrl = `${basePathname}${window.location.search}${normalized}`;
    const currentUrl = `${window.location.pathname}${window.location.search}${window.location.hash || ''}`;
    if (currentUrl === nextUrl) return;
    try {
      if (historyMode === 'push') {
        window.history.pushState(null, '', nextUrl);
      } else {
        window.history.replaceState(null, '', nextUrl);
      }
    } catch {
      window.location.hash = normalized;
    }
  };

  const navigateToExplorerFolder = (
    folderId: string,
    historyMode: 'push' | 'replace' = 'push'
  ) => {
    const targetFolder = (folderId || '').trim() || 'all';
    loadDocSeqRef.current += 1;
    clearBreadcrumbNavTarget();
    docBreadcrumbs.value = [];
    if (isSharedDocView.value || currentDocRole.value === 'viewer') {
      currentDoc.value = null;
      currentDocRole.value = 'owner';
    }
    isSharedDocView.value = false;
    activeView.value = 'explorer';
    activeFolderId.value = targetFolder;
    if (isMobile.value) {
      mobileExplorerView.value = targetFolder === 'all' ? 'all' : 'folder';
    }
    if (!targetFolder.startsWith('tag:')) {
      activeTag.value = null;
      if (targetFolder !== 'trash') {
        activeTabId.value = 'tab-all';
      }
    }
    if (typeof window !== 'undefined') {
      if (targetFolder === 'all') {
        updateLocationHash('', historyMode);
      } else if (targetFolder !== 'trash' && targetFolder !== 'folder-root' && !targetFolder.startsWith('tag:')) {
        updateLocationHash(`#folder=${targetFolder}`, historyMode);
      } else {
        updateLocationHash('', historyMode);
      }
      localStorage.setItem('nraft_last_view', 'explorer');
      localStorage.setItem('nraft_active_folder_id', targetFolder);
      localStorage.removeItem('nraft_active_doc_id');
    }
  };

  const syncDocLocationHash = (
    docId: string,
    preserveBlockId?: string,
    historyMode: 'push' | 'replace' = 'push'
  ) => {
    if (typeof window === 'undefined') return;
    const currentParsed = parseDocRoute(window.location);
    const isSameDoc = Boolean(currentParsed && currentParsed.docId === docId);
    const effectiveBlockId =
      preserveBlockId ||
      (isSameDoc ? currentParsed?.blockId : undefined);

    let cleanedSearch = '';
    if (window.location.search) {
      try {
        const params = new URLSearchParams(window.location.search);
        params.delete('doc');
        params.delete('block');
        const nextSearchStr = params.toString();
        cleanedSearch = nextSearchStr ? `?${nextSearchStr}` : '';
      } catch {
        cleanedSearch = window.location.search;
      }
    }

    const blockHash = effectiveBlockId ? `#block=${encodeURIComponent(effectiveBlockId)}` : '';
    const nextUrl = cleanedSearch
      ? `${buildDocSharePath(docId)}${cleanedSearch}${blockHash}`
      : buildDocSharePath(docId, effectiveBlockId);
    const currentUrl = `${window.location.pathname}${window.location.search}${window.location.hash || ''}`;
    if (currentUrl === nextUrl) return;

    const effectiveMode: 'push' | 'replace' = isSameDoc ? 'replace' : historyMode;
    try {
      if (effectiveMode === 'push') {
        window.history.pushState(null, '', nextUrl);
      } else {
        window.history.replaceState(null, '', nextUrl);
      }
    } catch {
      window.location.hash = blockHash;
    }
  };

  const handleHashRoute = async (routeOpts?: { fromHistory?: boolean }) => {
    if (typeof window === 'undefined') return;
    const fromHistory = Boolean(routeOpts?.fromHistory);
    const hash = window.location.hash;
    const folderMatch = hash ? hash.match(/#folder=([a-zA-Z0-9\-_]+)/) : null;
    const viewMatch = hash ? hash.match(/#view=([a-zA-Z0-9\-_]+)/) : null;

    if (viewMatch && viewMatch[1]) {
      const v = viewMatch[1];
      if (v === 'settings') {
        redirectSettingsViewToModal(getSafeBackgroundView());
        return;
      }
      if (['tasks', 'calendar', 'shared', 'graph', 'mindmap', 'explorer'].includes(v)) {
        if (isDocPathname(window.location.pathname)) {
          updateLocationHash(`#view=${v}`, 'replace');
        }
        if (fromHistory && activeView.value === v && !isSharedDocView.value) {
          return;
        }
        loadDocSeqRef.current += 1;
        clearBreadcrumbNavTarget();
        docBreadcrumbs.value = [];
        if (isSharedDocView.value || currentDocRole.value === 'viewer') {
          currentDoc.value = null;
          currentDocRole.value = 'owner';
        }
        activeView.value = v as any;
        isSharedDocView.value = false;
        localStorage.setItem('nraft_last_view', v);
        localStorage.removeItem('nraft_active_doc_id');
        return;
      }
    }

    if (folderMatch && folderMatch[1]) {
      const targetFolderId = folderMatch[1];
      if (isDocPathname(window.location.pathname)) {
        updateLocationHash(`#folder=${targetFolderId}`, 'replace');
      }
      if (
        fromHistory &&
        activeView.value === 'explorer' &&
        activeFolderId.value === targetFolderId &&
        !isSharedDocView.value
      ) {
        return;
      }
      loadDocSeqRef.current += 1;
      clearBreadcrumbNavTarget();
      docBreadcrumbs.value = [];
      if (isSharedDocView.value || currentDocRole.value === 'viewer') {
        currentDoc.value = null;
        currentDocRole.value = 'owner';
      }
      isSharedDocView.value = false;
      activeView.value = 'explorer';
      activeFolderId.value = targetFolderId;
      activeTabId.value = 'tab-all';
      localStorage.setItem('nraft_last_view', 'explorer');
      localStorage.setItem('nraft_active_folder_id', targetFolderId);
      localStorage.removeItem('nraft_active_doc_id');
      return;
    }

    const parsedDocRoute = parseDocRoute(window.location);

    if (!parsedDocRoute) {
      clearBreadcrumbNavTarget();
      docBreadcrumbs.value = [];
      if (isSharedDocView.value) {
        currentDoc.value = null;
        currentDocRole.value = 'owner';
      } else if (!currentDoc.value && currentDocRole.value === 'viewer') {
        currentDocRole.value = 'owner';
      }
      isSharedDocView.value = false;
      if (fromHistory && token.value) {
        loadDocSeqRef.current += 1;
        activeView.value = 'explorer';
        activeFolderId.value = 'all';
        activeTag.value = null;
        activeTabId.value = 'tab-all';
        localStorage.setItem('nraft_last_view', 'explorer');
        localStorage.setItem('nraft_active_folder_id', 'all');
        localStorage.removeItem('nraft_active_doc_id');
      }
      return;
    }

    const { docId: targetDocId, blockId: targetBlockId } = parsedDocRoute;

    if (fromHistory && !targetBlockId && currentDoc.value?.id === targetDocId && activeView.value === 'editor') {
      return;
    }

    if (targetBlockId && currentDoc.value?.id === targetDocId && activeView.value === 'editor') {
      requestJumpToBlock(targetDocId, targetBlockId);
      return;
    }

    if (targetBlockId) {
      requestJumpToBlock(targetDocId, targetBlockId);
    }

    if (token.value) {
      try {
        isSharedDocView.value = false;
        await loadDoc(targetDocId, true, { preserveBlockId: targetBlockId, historyMode: 'replace' });
        return;
      } catch {
        // 降級嘗試公開端點
      }
    }

    const pubReqSeq = ++loadDocSeqRef.current;
    try {
      const publicData = await ApiService.getPublicDoc(targetDocId);
      if (pubReqSeq !== loadDocSeqRef.current) {
        return;
      }
      const latestRoute = typeof window !== 'undefined' ? parseDocRoute(window.location) : null;
      if (latestRoute?.docId !== targetDocId) {
        return;
      }
      if (publicData && publicData.document) {
        const preserveBreadcrumbs = consumeBreadcrumbNavTarget(targetDocId);
        applySharedDocPayload(publicData, preserveBreadcrumbs);
        syncDocLocationHash(targetDocId, targetBlockId, 'replace');
        if (targetBlockId) {
          requestJumpToBlock(targetDocId, targetBlockId);
        }
        return;
      }
    } catch (err: any) {
      if (pubReqSeq !== loadDocSeqRef.current) {
        return;
      }
      if (authNoticeMessage.value) {
        clearAuthSession({ notice: authNoticeMessage.value });
        return;
      }
      console.warn('載入公開文檔失敗:', err);
      toastMessage.value = {
        text: `無法開啟此分享文章: ${err.message || '文件不存在或無權限'}`,
      };
    }
  };

  const initWorkspace = async () => {
    if (!token.value) return;
    const seq = ++initWorkspaceSeqRef.current;
    const wsId = currentWorkspaceId.value;
    let effectiveWsId = wsId;
    const isStaleInit = () =>
      seq !== initWorkspaceSeqRef.current || effectiveWsId !== currentWorkspaceId.value || !token.value;

    try {
      LocalDocStore.pruneExpiredDocs(3)
        .then((n) => {
          if (n > 0) console.log(`[IndexedDB] 清理了 ${n} 篇過期快取筆記`);
        })
        .catch(() => {});

      const meta = await ApiService.getMeta(wsId);
      if (isStaleInit()) return;
      if (!meta || typeof meta !== 'object' || !meta.docMeta || typeof meta.docMeta !== 'object') {
        return;
      }

      if (wsId === 'default' && meta.workspaceId && meta.workspaceId !== 'default') {
        effectiveWsId = meta.workspaceId;
        try {
          localStorage.setItem('nraft_ws', meta.workspaceId);
        } catch {}
        skipNextInitWorkspaceIdRef.current = meta.workspaceId;
        currentWorkspaceId.value = meta.workspaceId;
      }

      const mergedDocMeta: Record<string, any> = { ...meta.docMeta };
      if (typeof ApiService.getTrash === 'function') {
        try {
          const trashData = await ApiService.getTrash(effectiveWsId);
          if (isStaleInit()) return;
          if (trashData && Array.isArray(trashData.docs)) {
            for (const td of trashData.docs) {
              if (td && td.id) {
                mergedDocMeta[td.id] = {
                  ...td,
                  deletedAt: td.deletedAt && td.deletedAt > 0 ? td.deletedAt : Math.floor(Date.now() / 1000),
                };
              }
            }
          }
        } catch {}
      }
      if (isStaleInit()) return;
      workspaceMeta.value = {
        ...meta,
        folders: sortFoldersStable(Array.isArray(meta.folders) ? meta.folders : []),
        docMeta: mergedDocMeta,
      };
      if (meta?.settings && (meta.settings.aiKey || meta.settings.aiBaseUrl || meta.settings.aiModel || meta.settings.aiProvider)) {
        saveAiCustomConfig(meta.settings);
      }

      const validIds = new Set<string>(Object.keys(mergedDocMeta));
      await LocalDocStore.pruneRemovedWorkspaceDocs(effectiveWsId, validIds);
      if (isStaleInit()) return;

      const recentDocs = await ApiService.getRecentDocs(effectiveWsId, 3);
      if (isStaleInit()) return;
      if (recentDocs && recentDocs.length > 0) {
        await LocalDocStore.putBatch(recentDocs);
        if (isStaleInit()) return;
        registerKnownSubDocIdsFromDocs(recentDocs);
        console.log(`[IndexedDB] 成功快取最近 3 天的 ${recentDocs.length} 篇筆記`);
      }

      const gData = await ApiService.getGraph(effectiveWsId);
      if (isStaleInit()) return;
      graphData.value = gData;

      const mMap = await ApiService.getMindmap(effectiveWsId);
      if (isStaleInit()) return;
      mindmapData.value = mMap;

      const hash = typeof window !== 'undefined' ? window.location.hash : '';
      const folderMatch = hash ? hash.match(/#folder=([a-zA-Z0-9\-_]+)/) : null;
      const viewMatch = hash ? hash.match(/#view=([a-zA-Z0-9\-_]+)/) : null;
      const parsedDocRoute =
        !folderMatch && !viewMatch && typeof window !== 'undefined'
          ? parseDocRoute(window.location)
          : null;

      if (parsedDocRoute) {
        if (parsedDocRoute.blockId) {
          requestJumpToBlock(parsedDocRoute.docId, parsedDocRoute.blockId);
        }
        await loadDoc(parsedDocRoute.docId, true, {
          preserveBlockId: parsedDocRoute.blockId,
          historyMode: 'replace',
        });
      } else if (folderMatch && folderMatch[1]) {
        activeView.value = 'explorer';
        activeFolderId.value = folderMatch[1];
      } else if (viewMatch && viewMatch[1]) {
        const v = viewMatch[1];
        if (v === 'settings') {
          redirectSettingsViewToModal('explorer');
        } else if (['tasks', 'calendar', 'shared', 'graph', 'mindmap', 'explorer'].includes(v)) {
          activeView.value = v as any;
        }
      } else {
        const lastView = typeof window !== 'undefined' ? localStorage.getItem('nraft_last_view') : null;
        const lastDocId = typeof window !== 'undefined' ? localStorage.getItem('nraft_active_doc_id') : null;
        const lastFolderId = typeof window !== 'undefined' ? localStorage.getItem('nraft_active_folder_id') : null;

        if (lastView === 'settings') {
          if (lastDocId && meta.docMeta?.[lastDocId]) {
            await loadDoc(lastDocId, true);
            if (!isStaleInit()) redirectSettingsViewToModal('editor');
          } else {
            redirectSettingsViewToModal('explorer');
          }
        } else if (lastView === 'editor' && lastDocId && meta.docMeta?.[lastDocId]) {
          await loadDoc(lastDocId, true, { historyMode: 'replace' });
        } else if (lastView === 'explorer' && lastFolderId) {
          activeView.value = 'explorer';
          activeFolderId.value = lastFolderId;
          if (
            lastFolderId !== 'all' &&
            lastFolderId !== 'trash' &&
            lastFolderId !== 'folder-root' &&
            !lastFolderId.startsWith('tag:')
          ) {
            updateLocationHash(`#folder=${lastFolderId}`, 'replace');
          }
        } else if (lastView && ['tasks', 'calendar', 'shared', 'graph', 'mindmap'].includes(lastView)) {
          activeView.value = lastView as any;
        } else {
          activeView.value = 'explorer';
        }
      }
    } catch (err) {
      console.error('初始化失敗:', err);
    }
  };

  const loadDoc = async (
    docId: string,
    switchView = true,
    options?: { targetWorkspaceId?: string; preserveBlockId?: string; historyMode?: 'push' | 'replace' }
  ) => {
    const seq = ++loadDocSeqRef.current;
    const startWsId = currentWorkspaceId.value;
    const fetchWsId = options?.targetWorkspaceId || startWsId;
    const isCrossWorkspaceDoc = Boolean(
      options?.targetWorkspaceId && options.targetWorkspaceId !== startWsId
    );
    const isStaleLoad = () =>
      seq !== loadDocSeqRef.current || startWsId !== currentWorkspaceId.value;

    const preserveBreadcrumbs = consumeBreadcrumbNavTarget(docId);
    const syncBreadcrumbs = (docObj?: Document | null) => {
      const metaMap = isCrossWorkspaceDoc ? undefined : workspaceMeta.value?.docMeta;
      docBreadcrumbs.value = preserveBreadcrumbs
        ? dedupeBreadcrumbs(docBreadcrumbs.value, docId, metaMap)
        : buildAncestryBreadcrumbs(docId, metaMap, docObj || null);
    };

    const loadPublicFallback = async () => {
      const pub = await ApiService.getPublicDoc(docId);
      if (isStaleLoad()) return false;
      if (pub && pub.document) {
        applySharedDocPayload(pub, preserveBreadcrumbs);
        if (options?.preserveBlockId) {
          requestJumpToBlock(docId, options.preserveBlockId);
        }
        if (typeof window !== 'undefined') {
          syncDocLocationHash(docId, options?.preserveBlockId, options?.historyMode ?? 'push');
          localStorage.setItem('nraft_active_doc_id', docId);
          localStorage.setItem('nraft_last_view', 'editor');
        }
        return true;
      }
      return false;
    };

    try {
      if (!token.value || (isSharedDocView.value && !options?.targetWorkspaceId)) {
        if (await loadPublicFallback()) return;
        if (isStaleLoad()) return;
      }

      syncBreadcrumbs(null);
      const cached = await LocalDocStore.getDoc(docId);
      if (isStaleLoad()) return;
      if (cached && (!cached.workspaceId || cached.workspaceId === fetchWsId)) {
        const metaSummary = isCrossWorkspaceDoc ? undefined : workspaceMeta.value?.docMeta?.[docId];
        const alignedCached =
          metaSummary && metaSummary.folderId !== undefined
            ? { ...cached, folderId: normalizeFolderId(metaSummary.folderId) }
            : { ...cached, folderId: normalizeFolderId(cached.folderId) };
        currentDoc.value = alignedCached;
        syncBreadcrumbs(alignedCached);
      }

      const res = await ApiService.getDoc(fetchWsId, docId);
      if (isStaleLoad()) return;

      const resolvedDoc: Document = {
        ...res.document,
        workspaceId: res.document.workspaceId || fetchWsId,
      };
      currentDoc.value = resolvedDoc;
      upsertSharedDoc(resolvedDoc);
      currentBacklinks.value = res.backlinks || [];
      lastSavedAt.value = resolvedDoc.updatedAt;
      syncBreadcrumbs(resolvedDoc);

      isSharedDocView.value = false;
      const userEmail = (currentUser.value?.email || '').toLowerCase();
      const docOwner = (resolvedDoc.ownerEmail || '').toLowerCase();
      const wsOwner = (workspaceMeta.value?.ownerEmail || '').toLowerCase();

      if (res.role) {
        currentDocRole.value = res.role;
      } else if (userEmail && (userEmail === docOwner || (!isCrossWorkspaceDoc && userEmail === wsOwner))) {
        currentDocRole.value = 'owner';
      } else if (userEmail && resolvedDoc.collaborators?.some((c) => c.email.toLowerCase() === userEmail && c.role === 'editor')) {
        currentDocRole.value = 'editor';
      } else if (userEmail && resolvedDoc.collaborators?.some((c) => c.email.toLowerCase() === userEmail && c.role === 'viewer')) {
        currentDocRole.value = 'viewer';
      } else if (!isCrossWorkspaceDoc && token.value && (!resolvedDoc.ownerEmail || resolvedDoc.workspaceId === currentWorkspaceId.value)) {
        currentDocRole.value = 'owner';
      } else if (resolvedDoc.collaborationMode === 'link_edit') {
        currentDocRole.value = 'editor';
      } else if (resolvedDoc.collaborationMode === 'link_view' || resolvedDoc.isPublic) {
        currentDocRole.value = 'viewer';
      } else if (!token.value || isCrossWorkspaceDoc) {
        currentDocRole.value = 'viewer';
      } else {
        currentDocRole.value = 'owner';
      }

      await LocalDocStore.putDoc(resolvedDoc);
      if (isStaleLoad()) return;

      const tabId = `tab-doc-${docId}`;
      const existingTab = openTabs.value.find((t) => t.id === tabId);
      if (!existingTab) {
        const newTab: AppTab = {
          id: tabId,
          title: resolvedDoc.title || '未命名頁面',
          type: 'doc',
          docId: docId,
          workspaceId: isCrossWorkspaceDoc ? fetchWsId : undefined,
          closable: true,
        };
        openTabs.value = [...openTabs.value, newTab];
      }

      if (switchView) {
        activeTabId.value = tabId;
        activeView.value = 'editor';
        if (!isSharedDocView.value) {
          sidebarCollapsed.value = isTabletDown.value;
          editorLeftSidebarMode.value = 'document';
        }
      } else if (activeView.value === 'editor') {
        activeTabId.value = tabId;
      }

      if (typeof window !== 'undefined') {
        syncDocLocationHash(docId, options?.preserveBlockId, options?.historyMode ?? 'push');
        localStorage.setItem('nraft_active_doc_id', docId);
        localStorage.setItem('nraft_last_view', 'editor');
      }
    } catch (err) {
      if (isStaleLoad()) return;
      try {
        if (await loadPublicFallback()) return;
      } catch (pubErr) {
        console.warn('載入文檔失敗，使用本機快照:', err, pubErr);
      }
    }
  };

  const normalizeDocTagList = (raw?: string[] | null): string[] =>
    Array.isArray(raw)
      ? Array.from(
          new Set(
            raw
              .map((t) => (typeof t === 'string' ? t.trim().replace(/^#+/, '') : ''))
              .filter(Boolean)
          )
        )
      : [];

  const cleanupOrphanWorkspaceTags = (
    candidateRemovedTags: string[],
    docMetaMap: Record<string, DocSummary> | undefined
  ) => {
    const cleanCandidates = normalizeDocTagList(candidateRemovedTags);
    if (cleanCandidates.length === 0) return;

    const activeReferencedTags = new Set<string>();
    for (const summary of Object.values(docMetaMap || {})) {
      if (!summary || (summary.deletedAt && summary.deletedAt > 0)) continue;
      for (const rawTag of summary.tags || []) {
        const clean = typeof rawTag === 'string' ? rawTag.trim().replace(/^#+/, '') : '';
        if (clean) activeReferencedTags.add(clean);
      }
    }

    const orphanTags = cleanCandidates.filter((tag) => !activeReferencedTags.has(tag));
    if (orphanTags.length === 0) return;

    removeWorkspaceTags(orphanTags);

    const currentActiveTag = activeTag.value ? activeTag.value.trim().replace(/^#+/, '') : null;
    const activeFolderTag = activeFolderId.value.startsWith('tag:')
      ? activeFolderId.value.slice(4).trim().replace(/^#+/, '')
      : null;
    if (
      (currentActiveTag && orphanTags.includes(currentActiveTag)) ||
      (activeFolderTag && orphanTags.includes(activeFolderTag))
    ) {
      activeTag.value = null;
      activeFolderId.value = 'all';
      if (typeof window !== 'undefined') {
        localStorage.setItem('nraft_active_folder_id', 'all');
      }
    }
  };

  const handleSaveDoc = async (doc: Document) => {
    if (currentDocRole.value === 'viewer') {
      console.warn('唯讀模式下禁止儲存文檔');
      return;
    }
    inFlightSaveCountRef.current += 1;
    if (!isSaving.value) {
      isSaving.value = true;
    }
    const preSaveWsId = currentWorkspaceId.value;
    const targetSaveWsId = doc.workspaceId || preSaveWsId;
    const isCrossWorkspaceSave = Boolean(targetSaveWsId && preSaveWsId && targetSaveWsId !== preSaveWsId);
    const preSaveFolderSeq = getDocFolderMutationSeq(doc.id);
    const preSaveContentSeq = getDocContentMutationSeq(doc.id);
    const saveReqSeq = (saveDocReqSeqByDocRef.current.get(doc.id) || 0) + 1;
    saveDocReqSeqByDocRef.current.set(doc.id, saveReqSeq);
    try {
      const prevDocSnapshot =
        sharedDocsCache.value[doc.id] || (currentDoc.value?.id === doc.id ? currentDoc.value : null);
      const prevSubIds = extractSubDocIdsFromBlocks(prevDocSnapshot?.blocks, doc.id);
      const prevMetaEntry = !isCrossWorkspaceSave ? workspaceMeta.value?.docMeta?.[doc.id] : undefined;
      const prevDocTags = prevMetaEntry
        ? normalizeDocTagList(prevMetaEntry.tags)
        : normalizeDocTagList(prevDocSnapshot?.tags);
      const incomingTags = normalizeDocTagList(doc.tags);
      const docToSave: Document = {
        ...doc,
        tags: incomingTags,
      };

      if (
        currentDoc.value?.id === docToSave.id &&
        getDocContentMutationSeq(docToSave.id) === preSaveContentSeq &&
        currentDoc.value !== docToSave
      ) {
        currentDoc.value = docToSave;
      }

      if (!isCrossWorkspaceSave && workspaceMeta.value?.docMeta?.[docToSave.id]) {
        const currentSummary = workspaceMeta.value.docMeta[docToSave.id];
        const currentSummaryTags = normalizeDocTagList(currentSummary.tags);
        const optimisticTagsChanged =
          currentSummaryTags.length !== incomingTags.length ||
          currentSummaryTags.some((t, idx) => t !== incomingTags[idx]);
        if (optimisticTagsChanged) {
          const optimisticDocMeta = {
            ...workspaceMeta.value.docMeta,
            [docToSave.id]: {
              ...currentSummary,
              tags: incomingTags,
            },
          };
          workspaceMeta.value = {
            ...workspaceMeta.value,
            docMeta: optimisticDocMeta,
          };
          const optimisticRemoved = prevDocTags.filter((t) => !incomingTags.includes(t));
          if (optimisticRemoved.length > 0) {
            cleanupOrphanWorkspaceTags(optimisticRemoved, optimisticDocMeta);
          }
        }
      }

      let saved: Document;
      try {
        saved = await ApiService.saveDoc(targetSaveWsId, docToSave);
      } catch {
        saved = await ApiService.savePublicDoc(docToSave.id, docToSave);
      }

      if (currentWorkspaceId.value !== preSaveWsId) {
        return;
      }

      const contentMutatedInFlight = getDocContentMutationSeq(saved.id) !== preSaveContentSeq;
      const isStaleSaveResponse = saveDocReqSeqByDocRef.current.get(saved.id) !== saveReqSeq;
      if (contentMutatedInFlight || isStaleSaveResponse) {
        lastSavedAt.value = saved.updatedAt;
        return;
      }

      const folderMutatedInFlight = getDocFolderMutationSeq(saved.id) !== preSaveFolderSeq;
      if (!isCrossWorkspaceSave && folderMutatedInFlight) {
        const latestMetaEntry = workspaceMeta.value?.docMeta?.[saved.id];
        if (workspaceMeta.value?.docMeta && !latestMetaEntry) {
          return;
        }
        if (latestMetaEntry) {
          saved = {
            ...saved,
            folderId: normalizeFolderId(latestMetaEntry.folderId),
          };
        }
      } else {
        saved = {
          ...saved,
          folderId: normalizeFolderId(saved.folderId),
        };
      }

      const savedTags = normalizeDocTagList(saved.tags);
      saved = {
        ...saved,
        tags: savedTags,
      };

      lastSavedAt.value = saved.updatedAt;
      upsertSharedDoc(saved);
      LocalDocStore.putDoc(saved).catch(() => {});
      if (currentDoc.value?.id === saved.id) {
        currentDoc.value = saved;
      }

      if (isCrossWorkspaceSave) {
        openTabs.value = openTabs.value.map((t) =>
          t.docId === saved.id ? { ...t, title: saved.title || '未命名頁面' } : t
        );
        return;
      }

      const nextSubIds = extractSubDocIdsFromBlocks(saved.blocks, saved.id);
      const nextSubSet = new Set(nextSubIds);
      const removedSubIds = prevSubIds.filter((id) => !nextSubSet.has(id));

      if (workspaceMeta.value) {
        const nextDocMeta = { ...(workspaceMeta.value.docMeta || {}) };
        const prevSummary = nextDocMeta[saved.id] || ({} as any);
        nextDocMeta[saved.id] = {
          ...prevSummary,
          id: saved.id,
          folderId: saved.folderId,
          title: saved.title,
          createdAt: saved.createdAt,
          updatedAt: saved.updatedAt,
          isPublic: saved.isPublic,
          publicSlug: saved.publicSlug,
          publicUrl: saved.publicUrl,
          tags: savedTags,
          coverImage: saved.coverImage || saved.coverUrl,
          coverUrl: saved.coverUrl || saved.coverImage,
          icon: saved.icon,
          pageStyle: saved.pageStyle,
          docBg: saved.docBg,
          docCardBg: saved.docCardBg,
          docTextColor: saved.docTextColor,
          docFont: saved.docFont,
          dividerStyle: saved.dividerStyle,
          themePreset: saved.themePreset,
          fullWidth: saved.fullWidth,
          order: saved.order ?? prevSummary.order,
          isTask: saved.isTask,
          taskChecked: saved.taskChecked,
          taskCanceled: saved.taskCanceled,
          taskCategory: saved.taskCategory,
          taskSchedule: saved.taskSchedule,
          taskDueDate: saved.taskDueDate,
          taskReminder: saved.taskReminder,
          taskFlag: saved.taskFlag,
          revision: saved.revision ?? prevSummary.revision,
          dailyDate: saved.dailyDate ?? prevSummary.dailyDate,
          sourceDocId: saved.sourceDocId ?? prevSummary.sourceDocId,
          sourceBlockId: saved.sourceBlockId ?? prevSummary.sourceBlockId,
          taskStatus: saved.taskStatus,
          taskScheduledIso: saved.taskScheduledIso,
          taskDueIso: saved.taskDueIso,
          taskReminderAt: saved.taskReminderAt,
          parentDocId: saved.parentDocId ?? prevSummary.parentDocId,
          isSubDoc: saved.isSubDoc ?? prevSummary.isSubDoc,
        };
        for (const subId of nextSubIds) {
          if (nextDocMeta[subId]) {
            nextDocMeta[subId] = {
              ...nextDocMeta[subId],
              isSubDoc: true,
              parentDocId: saved.id,
              deletedAt: 0,
            };
          }
        }
        if (removedSubIds.length > 0) {
          const nowSec = Math.floor(Date.now() / 1000);
          const toSoftDelete = new Set<string>();
          for (const remId of removedSubIds) {
            toSoftDelete.add(remId);
            for (const descId of collectDescendantIdsInMeta(remId, nextDocMeta, sharedDocsCache.value)) {
              if (!nextSubSet.has(descId)) toSoftDelete.add(descId);
            }
          }
          const referencedElsewhere = new Set<string>();
          for (const [otherId, otherDoc] of Object.entries(sharedDocsCache.value)) {
            if (otherId === saved.id || toSoftDelete.has(otherId)) continue;
            if (otherDoc?.deletedAt && otherDoc.deletedAt > 0) continue;
            if (nextDocMeta[otherId]?.deletedAt && nextDocMeta[otherId].deletedAt! > 0) continue;
            for (const refId of extractSubDocIdsFromBlocks(otherDoc?.blocks, otherId)) {
              referencedElsewhere.add(refId);
            }
          }
          const cleanedIds: string[] = [];
          for (const delId of toSoftDelete) {
            if (referencedElsewhere.has(delId)) continue;
            if (nextDocMeta[delId]) {
              nextDocMeta[delId] = {
                ...nextDocMeta[delId],
                deletedAt: nowSec,
                isPublic: false,
                isSubDoc: true,
                parentDocId: nextDocMeta[delId].parentDocId || saved.id,
              };
            }
            cleanedIds.push(delId);
          }
          if (cleanedIds.length > 0) {
            removeSharedDocs(cleanedIds);
            for (const delId of cleanedIds) {
              LocalDocStore.deleteDoc(delId).catch(() => {});
            }
          }
        }
        workspaceMeta.value = {
          ...workspaceMeta.value,
          docMeta: nextDocMeta,
        };
        const removedTagsAfterSave = prevDocTags.filter((t) => !savedTags.includes(t));
        if (removedTagsAfterSave.length > 0) {
          cleanupOrphanWorkspaceTags(removedTagsAfterSave, nextDocMeta);
        }
      }

      openTabs.value = openTabs.value.map((t) =>
        t.docId === saved.id ? { ...t, title: saved.title || '未命名頁面' } : t
      );

      // Pre-P0 消除存檔讀放大：僅於當前正檢視圖譜／心智圖時按需更新
      if (activeView.value === 'graph') {
        ApiService.getGraph(currentWorkspaceId.value).then((g) => (graphData.value = g)).catch(() => {});
      } else if (activeView.value === 'mindmap') {
        ApiService.getMindmap(currentWorkspaceId.value).then((m) => (mindmapData.value = m)).catch(() => {});
      }
    } catch (err) {
      console.error('儲存文檔失敗:', err);
    } finally {
      inFlightSaveCountRef.current = Math.max(0, inFlightSaveCountRef.current - 1);
      if (inFlightSaveCountRef.current === 0 && isSaving.value) {
        isSaving.value = false;
      }
    }
  };

  const handleToggleSubDocTodo = async (subDocId: string, blockId: string) => {
    if (!token.value || currentDocRole.value === 'viewer' || !subDocId || !blockId) return;
    const capturedWsId = currentWorkspaceId.value;
    const wsId = currentDoc.value?.workspaceId || capturedWsId;

    const prevQueue = subDocTodoSaveQueueRef.current.get(subDocId) || Promise.resolve();
    const taskPromise = prevQueue
      .catch(() => {})
      .then(async () => {
        if (!token.value || currentDocRole.value === 'viewer' || currentWorkspaceId.value !== capturedWsId) {
          return;
        }
        const targetDoc =
          sharedDocsCache.value[subDocId] ||
          (await LocalDocStore.getDoc(subDocId).catch(() => undefined)) ||
          (token.value
            ? (await ApiService.getDoc(wsId, subDocId).catch(() => null))?.document
            : undefined);
        if (!token.value || currentWorkspaceId.value !== capturedWsId) return;
        if (!targetDoc || !Array.isArray(targetDoc.blocks)) return;

        const childIdx = targetDoc.blocks.findIndex((b) => b.id === blockId);
        if (childIdx === -1) return;

        const prevMeta = targetDoc.blocks[childIdx].meta || {};
        const prevChecked = Boolean(prevMeta.checked);
        const prevCanceled = Boolean(prevMeta.canceled);
        const prevTaskStatus = prevMeta.taskStatus;
        const prevStatus = prevMeta.status;
        const nextChecked = !prevChecked;

        const nextBlocks = [...targetDoc.blocks];
        nextBlocks[childIdx] = {
          ...nextBlocks[childIdx],
          meta: {
            ...prevMeta,
            checked: nextChecked,
            canceled: false,
            taskStatus: nextChecked ? 'done' : 'todo',
            status: nextChecked ? 'done' : 'todo',
          },
        };
        const updatedSub: Document = {
          ...targetDoc,
          blocks: nextBlocks,
          updatedAt: Date.now(),
        };
        upsertSharedDoc(updatedSub);
        LocalDocStore.putDoc(updatedSub).catch(() => {});

        try {
          const savedRes = await ApiService.saveDoc(updatedSub.workspaceId || wsId, updatedSub);
          if (currentWorkspaceId.value !== capturedWsId || !token.value) return;
          if (savedRes) {
            upsertSharedDoc(savedRes);
            LocalDocStore.putDoc(savedRes).catch(() => {});
            if (workspaceMeta.value?.docMeta?.[subDocId]) {
              workspaceMeta.value = {
                ...workspaceMeta.value,
                docMeta: {
                  ...workspaceMeta.value.docMeta,
                  [subDocId]: {
                    ...workspaceMeta.value.docMeta[subDocId],
                    updatedAt: savedRes.updatedAt || updatedSub.updatedAt,
                  },
                },
              };
            }
          }
        } catch {
          if (currentWorkspaceId.value !== capturedWsId || !token.value) return;
          const latestDoc = sharedDocsCache.value[subDocId] || updatedSub;
          if (latestDoc && Array.isArray(latestDoc.blocks)) {
            const rolledBackDoc: Document = {
              ...latestDoc,
              blocks: latestDoc.blocks.map((b) => {
                if (b.id !== blockId) return b;
                return {
                  ...b,
                  meta: {
                    ...(b.meta || {}),
                    checked: prevChecked,
                    canceled: prevCanceled,
                    taskStatus: prevTaskStatus ?? (prevChecked ? 'done' : 'todo'),
                    status: prevStatus ?? (prevChecked ? 'done' : 'todo'),
                  },
                };
              }),
              updatedAt: Date.now(),
            };
            upsertSharedDoc(rolledBackDoc);
            LocalDocStore.putDoc(rolledBackDoc).catch(() => {});
          }
          toastMessage.value = { text: '同步子任務狀態失敗，請稍後再試' };
        }
      });

    subDocTodoSaveQueueRef.current.set(subDocId, taskPromise);
    try {
      await taskPromise;
    } finally {
      if (subDocTodoSaveQueueRef.current.get(subDocId) === taskPromise) {
        subDocTodoSaveQueueRef.current.delete(subDocId);
      }
    }
  };

  const isVirtualExplorerFolder = (fId?: string | null): boolean => {
    const trimmed = (fId || '').trim();
    if (!trimmed) return true;
    return (
      trimmed === 'all' ||
      trimmed === 'folders-canvas' ||
      trimmed === 'folder-root' ||
      trimmed === 'root' ||
      trimmed === 'trash' ||
      trimmed.startsWith('tag:')
    );
  };

  const handleNewDoc = async (title = '無標題文件', folderId?: string) => {
    try {
      const candidateFolder = folderId !== undefined ? folderId : activeFolderId.value;
      const normalizedCandidate = normalizeFolderId(candidateFolder);
      const targetFolderId =
        normalizedCandidate && !isVirtualExplorerFolder(normalizedCandidate)
          ? normalizedCandidate
          : undefined;
      const newDoc = await ApiService.quickCreateDoc(currentWorkspaceId.value, title, targetFolderId);
      clearBreadcrumbNavTarget();
      docBreadcrumbs.value = [];
      isSharedDocView.value = false;
      currentDoc.value = newDoc;
      currentDocRole.value = 'owner';
      currentBacklinks.value = [];
      lastSavedAt.value = newDoc.updatedAt;

      if (workspaceMeta.value) {
        workspaceMeta.value = {
          ...workspaceMeta.value,
          docMeta: {
            ...(workspaceMeta.value.docMeta || {}),
            [newDoc.id]: {
              id: newDoc.id,
              folderId: newDoc.folderId,
              title: newDoc.title,
              createdAt: newDoc.createdAt,
              updatedAt: newDoc.updatedAt,
              isPublic: newDoc.isPublic,
              publicSlug: newDoc.publicSlug,
              publicUrl: newDoc.publicUrl,
            },
          },
        };
      }

      const tabId = `tab-doc-${newDoc.id}`;
      const newTab: AppTab = {
        id: tabId,
        title: newDoc.title,
        type: 'doc',
        docId: newDoc.id,
        closable: true,
      };
      openTabs.value = [...openTabs.value, newTab];
      activeTabId.value = tabId;
      activeView.value = 'editor';
      sidebarCollapsed.value = isTabletDown.value;
      editorLeftSidebarMode.value = 'document';
      if (typeof window !== 'undefined') {
        syncDocLocationHash(newDoc.id, undefined, 'push');
        localStorage.setItem('nraft_active_doc_id', newDoc.id);
        localStorage.setItem('nraft_last_view', 'editor');
      }
    } catch (err) {
      console.error('新建筆記失敗:', err);
    }
  };

  const handleCreateFolder = async (name: string, explicitParentId?: string) => {
    try {
      const wsId = currentWorkspaceId.value;
      const candidateActive = activeFolderId.value;
      const isVirtual =
        !candidateActive ||
        candidateActive === 'all' ||
        candidateActive === 'folders-canvas' ||
        candidateActive === 'folder-root' ||
        candidateActive === 'root' ||
        candidateActive === 'trash' ||
        candidateActive.startsWith('tag:');
      const parentId =
        explicitParentId !== undefined
          ? normalizeFolderId(explicitParentId) || undefined
          : !isVirtual
          ? candidateActive
          : undefined;
      const res = await ApiService.createFolder(wsId, name, parentId);
      if (res.code === 0 && res.data) {
        applyLocalFolderCreate(res.data, wsId);
        toastMessage.value = { text: `已建立資料夾「${name}」` };
        ApiService.getMindmap(wsId).then((m) => (mindmapData.value = m)).catch(() => {});
      } else {
        toastMessage.value = { text: res.error || '建立資料夾失敗' };
      }
    } catch (err) {
      console.error('建立資料夾失敗:', err);
      toastMessage.value = { text: '建立資料夾時發生異常' };
    }
  };

  const handleRenameFolder = async (folderId: string, nextName: string) => {
    const trimmed = nextName.trim();
    if (!trimmed) return;
    const wsId = currentWorkspaceId.value;
    const existing = workspaceMeta.value?.folders?.find((f) => f.id === folderId);
    if (!existing || existing.name === trimmed) return;

    applyLocalFolderUpdate({ ...existing, name: trimmed }, wsId, false);
    try {
      const updated = await ApiService.updateFolder(wsId, folderId, { name: trimmed });
      applyLocalFolderUpdate(updated || { ...existing, name: trimmed }, wsId, true);
      toastMessage.value = { text: `已重新命名為「${trimmed}」` };
      ApiService.getMindmap(wsId).then((m) => (mindmapData.value = m)).catch(() => {});
    } catch (err: any) {
      applyLocalFolderUpdate(existing, wsId, false);
      toastMessage.value = { text: `重新命名資料夾失敗：${err?.message || '請稍後再試'}` };
    }
  };

  const handleUpdateFolderAppearance = async (
    folderId: string,
    patch: { icon?: string; color?: string }
  ) => {
    const wsId = currentWorkspaceId.value;
    const existing = workspaceMeta.value?.folders?.find((f) => f.id === folderId);
    if (!existing) return;

    const optimistic = { ...existing, ...patch };
    applyLocalFolderUpdate(optimistic, wsId, false);
    try {
      const updated = await ApiService.updateFolder(wsId, folderId, patch);
      applyLocalFolderUpdate(updated || optimistic, wsId, true);
    } catch (err: any) {
      applyLocalFolderUpdate(existing, wsId, false);
      toastMessage.value = { text: `更新資料夾外觀失敗：${err?.message || '請稍後再試'}` };
    }
  };

  const handleMoveFolder = async (folder: Folder, targetParentId: string) => {
    const wsId = currentWorkspaceId.value;
    const normalizedParent = normalizeFolderId(targetParentId);
    const updated = await ApiService.updateFolder(wsId, folder.id, {
      parentId: normalizedParent,
    });
    applyLocalFolderUpdate(updated || { ...folder, parentId: normalizedParent }, wsId, true);
    const targetName = normalizedParent
      ? workspaceMeta.value?.folders?.find((f) => f.id === normalizedParent)?.name || '目標資料夾'
      : '頂層根目錄';
    toastMessage.value = { text: `已將「${folder.name}」移至「${targetName}」` };
    ApiService.getMindmap(wsId).then((m) => (mindmapData.value = m)).catch(() => {});
  };

  const handleDeleteFolder = async (
    folderId: string,
    mode: 'move_to_root' | 'trash_docs' = 'move_to_root'
  ) => {
    try {
      const wsId = currentWorkspaceId.value;
      const res = await ApiService.deleteFolder(wsId, folderId, mode);
      if (res.code === 0) {
        const deletedFolderIds =
          Array.isArray(res.deletedFolderIds) && res.deletedFolderIds.length > 0
            ? res.deletedFolderIds
            : [folderId];
        const trashedDocIds = Array.isArray(res.trashedDocIds) ? res.trashedDocIds : [];
        const wasCurrentDocTrashed = Boolean(
          currentDoc.value && trashedDocIds.includes(currentDoc.value.id)
        );

        await applyLocalFolderDelete(folderId, wsId, true, {
          mode,
          deletedFolderIds,
          trashedDocIds,
          onCloseTab: handleCloseTab,
        });

        if (deletedFolderIds.includes(activeFolderId.value)) {
          activeFolderId.value = 'all';
          if (typeof window !== 'undefined' && window.location.hash.startsWith('#folder=')) {
            updateLocationHash('', 'replace');
            localStorage.setItem('nraft_active_folder_id', 'all');
          }
        }
        if (wasCurrentDocTrashed && activeView.value === 'editor') {
          const remainingDocTab = openTabs.value.find((t) => t.type === 'doc' && t.docId);
          if (remainingDocTab) {
            handleSelectTab(remainingDocTab);
          } else {
            activeView.value = 'explorer';
            activeTabId.value = 'tab-all';
          }
        }

        toastMessage.value = {
          text:
            mode === 'trash_docs'
              ? `資料夾與內部 ${trashedDocIds.length} 篇文件已移至垃圾桶`
              : '資料夾已刪除，內部文件已移至未分類',
        };
        ApiService.getGraph(wsId).then((g) => (graphData.value = g)).catch(() => {});
        ApiService.getMindmap(wsId).then((m) => (mindmapData.value = m)).catch(() => {});
      } else {
        toastMessage.value = { text: res.error || '刪除資料夾失敗' };
      }
    } catch (err: any) {
      console.error('刪除資料夾失敗:', err);
      toastMessage.value = { text: `刪除資料夾失敗：${err?.message || '發生異常'}` };
    }
  };

  const handleOpenPluginApp = (pluginId: string, pluginName?: string) => {
    if (!pluginId || !isPluginActive(pluginId)) return;
    const tabId = `tab-plugin-${pluginId}`;
    const existing = openTabs.value.find(
      (t) => t.id === tabId || (t.type === 'plugin' && t.pluginId === pluginId)
    );
    if (existing) {
      activeTabId.value = existing.id;
    } else {
      const newTab: AppTab = {
        id: tabId,
        title: pluginName || pluginId,
        type: 'plugin',
        pluginId,
        closable: true,
      };
      openTabs.value = [...openTabs.value, newTab];
      activeTabId.value = newTab.id;
    }
    loadDocSeqRef.current += 1;
    if (isSharedDocView.value || currentDocRole.value === 'viewer') {
      isSharedDocView.value = false;
      currentDoc.value = null;
      currentDocRole.value = 'owner';
    }
    activePluginId.value = pluginId;
    activeView.value = 'plugin';
    sidebarCollapsed.value = isTabletDown.value;
  };

  const handleSelectTab = (tab: AppTab) => {
    const nextSidebarCollapsed = isTabletDown.value;
    if (tab.type === 'settings') {
      redirectSettingsViewToModal(getSafeBackgroundView());
      sidebarCollapsed.value = nextSidebarCollapsed;
      return;
    }
    activeTabId.value = tab.id;
    if (tab.type !== 'doc') {
      loadDocSeqRef.current += 1;
      if (isSharedDocView.value || currentDocRole.value === 'viewer') {
        isSharedDocView.value = false;
        currentDoc.value = null;
        currentDocRole.value = 'owner';
      }
    }
    if (tab.type === 'all') {
      activeView.value = 'explorer';
      activeFolderId.value = 'all';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined') {
        updateLocationHash('', 'push');
        localStorage.setItem('nraft_last_view', 'explorer');
        localStorage.removeItem('nraft_active_doc_id');
      }
    } else if (tab.type === 'folders') {
      activeView.value = 'explorer';
      activeFolderId.value = 'folders-canvas';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined' && isDocPathname(window.location.pathname)) {
        updateLocationHash('', 'replace');
      }
    } else if (tab.type === 'graph') {
      activeView.value = 'graph';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined') {
        updateLocationHash('#view=graph', 'push');
        localStorage.setItem('nraft_last_view', 'graph');
        localStorage.removeItem('nraft_active_doc_id');
      }
    } else if (tab.type === 'mindmap') {
      activeView.value = 'mindmap';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined') {
        updateLocationHash('#view=mindmap', 'push');
        localStorage.setItem('nraft_last_view', 'mindmap');
        localStorage.removeItem('nraft_active_doc_id');
      }
    } else if (tab.type === 'tasks') {
      activeView.value = 'tasks';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined') {
        updateLocationHash('#view=tasks', 'push');
        localStorage.setItem('nraft_last_view', 'tasks');
        localStorage.removeItem('nraft_active_doc_id');
      }
    } else if (tab.type === 'calendar') {
      activeView.value = 'calendar';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined') {
        updateLocationHash('#view=calendar', 'push');
        localStorage.setItem('nraft_last_view', 'calendar');
        localStorage.removeItem('nraft_active_doc_id');
      }
    } else if (tab.type === 'shared') {
      activeView.value = 'shared';
      sidebarCollapsed.value = nextSidebarCollapsed;
      if (typeof window !== 'undefined') {
        updateLocationHash('#view=shared', 'push');
        localStorage.setItem('nraft_last_view', 'shared');
        localStorage.removeItem('nraft_active_doc_id');
      }
    } else if (tab.type === 'plugin' && tab.pluginId) {
      if (isPluginActive(tab.pluginId) && getWorkspacePluginAppComponent(tab.pluginId)) {
        activePluginId.value = tab.pluginId;
        activeView.value = 'plugin';
        sidebarCollapsed.value = nextSidebarCollapsed;
      } else {
        activePluginId.value = null;
        activeView.value = 'explorer';
        openTabs.value = openTabs.value.filter((t) => t.id !== tab.id);
        const allTab = openTabs.value.find((t) => t.type === 'all');
        activeTabId.value = allTab ? allTab.id : 'tab-all';
      }
    } else if (tab.type === 'doc' && tab.docId) {
      loadDoc(
        tab.docId,
        true,
        tab.workspaceId && tab.workspaceId !== currentWorkspaceId.value
          ? { targetWorkspaceId: tab.workspaceId }
          : undefined
      );
    }
  };

  const handleCloseTab = (tabId: string) => {
    const closedTab = openTabs.value.find((t) => t.id === tabId);
    const remaining = openTabs.value.filter((t) => t.id !== tabId);
    openTabs.value = remaining;

    if (closedTab?.type === 'plugin' && closedTab.pluginId && activePluginId.value === closedTab.pluginId) {
      activePluginId.value = null;
    }

    if (activeTabId.value === tabId) {
      const nextTab = remaining[remaining.length - 1] || { id: 'tab-all', title: '所有文件', type: 'all' as const };
      if (activeView.value === 'editor' || activeView.value === 'plugin') {
        handleSelectTab(nextTab);
      } else {
        const allTab = remaining.find((t) => t.type === 'all') || nextTab;
        activeTabId.value = allTab.id;
      }
    }
  };

  const handlePublishSubmit = async () => {
    const targetDocId = currentDoc.value?.id;
    const targetFolderId = currentDoc.value?.folderId;
    const targetWsId = currentWorkspaceId.value;
    if (!targetDocId || isPublishing.value) return;
    isPublishing.value = true;
    try {
      if (isPublishingFolder) {
        const res = await ApiService.publishFolder(targetWsId, targetFolderId || '');
        if (currentWorkspaceId.value !== targetWsId) return;
        if (res.code === 0 && res.data) {
          setPublishResultURL(res.data.siteUrl);
          setIsCloudflareDeployed(!!res.data.deployedToCloudflare);
          toastMessage.value = {
            text: '已發布整份站點至 Cloudflare R2',
            url: res.data.siteUrl,
          };
          showPublishModal.value = false;
        }
      } else {
        const res = await ApiService.publishDoc(targetWsId, targetDocId, publishSlug);
        if (currentWorkspaceId.value !== targetWsId) return;
        if (res.code === 0 && res.data) {
          const pubUrl = res.data.url;
          if (currentDoc.value?.id === targetDocId) {
            setPublishResultURL(pubUrl);
            setIsCloudflareDeployed(!!res.data.deployedToCloudflare);
            const nextDoc: Document = {
              ...currentDoc.value,
              publicUrl: pubUrl,
              publicSlug: res.data.slug,
              isPublic: true,
            };
            currentDoc.value = nextDoc;
            LocalDocStore.putDoc(nextDoc).catch(() => {});
          }
          if (workspaceMeta.value?.docMeta?.[targetDocId]) {
            workspaceMeta.value = {
              ...workspaceMeta.value,
              docMeta: {
                ...workspaceMeta.value.docMeta,
                [targetDocId]: {
                  ...workspaceMeta.value.docMeta[targetDocId],
                  isPublic: true,
                  publicUrl: pubUrl,
                  publicSlug: res.data.slug,
                },
              },
            };
          }
          toastMessage.value = {
            text: '已成功發布至 Cloudflare R2 (公開存取)',
            url: pubUrl,
          };
          showPublishModal.value = false;
        } else {
          toastMessage.value = { text: '發布失敗：' + (res.error || '伺服器未回應') };
        }
      }
    } catch (err: any) {
      if (currentWorkspaceId.value === targetWsId) {
        toastMessage.value = { text: '發布連線失敗：' + (err.message || '未知錯誤') };
      }
    } finally {
      isPublishing.value = false;
    }
  };

  const handleUnpublishDoc = async () => {
    const targetDocId = currentDoc.value?.id;
    const targetWsId = currentWorkspaceId.value;
    if (!targetDocId || isPublishing.value) return;
    isPublishing.value = true;
    try {
      const res = await ApiService.unpublishDoc(targetWsId, targetDocId);
      if (currentWorkspaceId.value !== targetWsId) return;
      if (!res || res.code === 0 || res.code === undefined) {
        if (currentDoc.value?.id === targetDocId) {
          setPublishResultURL('');
          setIsCloudflareDeployed(false);
          const nextDoc: Document = {
            ...currentDoc.value,
            isPublic: false,
            publicUrl: '',
            publicSlug: '',
          };
          currentDoc.value = nextDoc;
          LocalDocStore.putDoc(nextDoc).catch(() => {});
        }
        if (workspaceMeta.value?.docMeta?.[targetDocId]) {
          workspaceMeta.value = {
            ...workspaceMeta.value,
            docMeta: {
              ...workspaceMeta.value.docMeta,
              [targetDocId]: {
                ...workspaceMeta.value.docMeta[targetDocId],
                isPublic: false,
                publicUrl: '',
                publicSlug: '',
              },
            },
          };
        }
        toastMessage.value = { text: '已取消公開，文件本體完整保留於工作區中' };
      } else {
        toastMessage.value = { text: '取消公開失敗：' + (res.error || '請稍後再試') };
      }
    } catch (err: any) {
      if (currentWorkspaceId.value === targetWsId) {
        toastMessage.value = { text: '取消公開失敗：' + (err.message || '未知錯誤') };
      }
    } finally {
      isPublishing.value = false;
    }
  };

  const handleOpenInNewTab = (st: ContextMenuState) => {
    if (st.isPublic && st.publicUrl) {
      if (!isSafeInlineUrl(st.publicUrl)) {
        toastMessage.value = { text: '偵測到不安全的公開連結，已阻擋開啟' };
        return;
      }
      window.open(st.publicUrl, '_blank', 'noopener,noreferrer');
    } else {
      toastMessage.value = { text: '此文件目前為私有，尚未公開發佈' };
    }
  };

  const handleCopyLink = (st: ContextMenuState) => {
    const url =
      st.type === 'folder'
        ? `${window.location.origin}/#folder=${st.targetId}`
        : (st.isPublic && st.publicUrl) || buildDocShareUrl(window.location.origin, st.targetId);
    navigator.clipboard.writeText(url).then(() => {
      toastMessage.value = { text: '連結已複製至剪貼簿', url };
    });
  };

  const handleOpenFolderInNewTab = (st: ContextMenuState) => {
    const url = `${window.location.origin}/#folder=${st.targetId}`;
    window.open(url, '_blank', 'noopener,noreferrer');
  };

  const handleTriggerRenameFolder = (st: ContextMenuState) => {
    if (!st.targetId || st.isRootFolder || st.targetId === 'folder-root') return;
    if (!(isMobile.value && mobileExplorerView.value === 'home')) {
      sidebarCollapsed.value = false;
      editorLeftSidebarMode.value = 'workspace';
    }
    editingFolderId.value = st.targetId;
  };

  const handleTriggerCreateSubfolder = (parentFolderId: string) => {
    sidebarCollapsed.value = false;
    editorLeftSidebarMode.value = 'workspace';
    creatingSubfolderParentId.value = parentFolderId;
  };

  const handleOpenMoveFolderModal = (st: ContextMenuState) => {
    const found = workspaceMeta.value?.folders?.find((f) => f.id === st.targetId);
    if (found) {
      setMoveFolderTarget(found);
    }
  };

  const handleToggleFolderTreeExpand = (folderId: string, expand: boolean) => {
    sidebarCollapsed.value = false;
    editorLeftSidebarMode.value = 'workspace';
    folderTreeExpandCommand.value = {
      folderId,
      expand,
      seq: (folderTreeExpandCommand.value?.seq || 0) + 1,
    };
  };

  const handlePublishFolderAction = async (st: ContextMenuState) => {
    if (isPublishing.value) return;
    isPublishing.value = true;
    try {
      const res = await ApiService.publishFolder(currentWorkspaceId.value, st.targetId);
      if (res.code === 0 && res.data?.siteUrl) {
        try {
          await navigator.clipboard.writeText(res.data.siteUrl);
        } catch {}
        toastMessage.value = {
          text: `已發佈「${st.title}」站點（共 ${res.data.pageCount || 0} 頁）`,
          url: res.data.siteUrl,
        };
      } else {
        toastMessage.value = { text: res.error || '發佈資料夾失敗' };
      }
    } catch (err: any) {
      toastMessage.value = { text: err?.message || '發佈資料夾失敗，請確認資料夾內已有文件' };
    } finally {
      isPublishing.value = false;
    }
  };

  const handleExportFolderZip = async (st: ContextMenuState) => {
    try {
      toastMessage.value = { text: `正在打包匯出「${st.title}」...` };
      const blob = await ApiService.downloadExportFolder(currentWorkspaceId.value, st.targetId);
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      const safeTitle = (st.title || st.targetId).replace(/[\\/:*?"<>|]+/g, '_');
      a.download = `${safeTitle}.zip`;
      document.body.appendChild(a);
      a.click();
      document.body.removeChild(a);
      URL.revokeObjectURL(url);
      toastMessage.value = { text: `已匯出「${st.title}.zip」` };
    } catch (err: any) {
      toastMessage.value = { text: `匯出資料夾失敗：${err?.message || '請稍後再試'}` };
    }
  };

  const handleToggleFavorite = (st: ContextMenuState) => {
    const nextStarred = toggleStarredDoc(st.targetId);
    toastMessage.value = {
      text: nextStarred
        ? `已將「${st.title || '無標題文件'}」加入收藏`
        : `已從收藏中移除「${st.title || '無標題文件'}」`,
    };
  };

  const handleMoveToFolder = async (docId: string, folderId: string) => {
    const wsId = currentWorkspaceId.value;
    const normalizedTarget = normalizeFolderId(folderId);
    try {
      const res = await ApiService.moveDoc(wsId, docId, wsId, normalizedTarget);
      await applyLocalDocMove({
        docId,
        sourceWorkspaceId: wsId,
        targetWorkspaceId: wsId,
        targetFolderId: normalizedTarget,
        movedDoc: res?.document || null,
        movedSubDocIds: res?.movedSubDocIds,
        onCloseTab: handleCloseTab,
      });
      toastMessage.value = { text: '文件已成功移動' };
      ApiService.getGraph(wsId).then((g) => (graphData.value = g)).catch(() => {});
      ApiService.getMindmap(wsId).then((m) => (mindmapData.value = m)).catch(() => {});
    } catch (e: any) {
      console.error('移動文件失敗:', e);
      toastMessage.value = { text: `移動文件失敗：${e?.message || '請稍後再試'}` };
    }
  };

  const handleOpenMoveModal = (st: ContextMenuState) => {
    moveDocModalState.value = {
      isOpen: true,
      docId: st.targetId,
      docTitle: st.title,
      sourceWorkspaceId: currentWorkspaceId.value,
      currentFolderId: st.folderId || '',
    };
  };

  const handleQuickCreateDoc = async (
    title: string,
    folderId?: string,
    parentDocId?: string,
    isSubDoc?: boolean
  ) => {
    const newDoc = await ApiService.quickCreateDoc(
      currentWorkspaceId.value,
      title,
      folderId || '',
      parentDocId || '',
      isSubDoc || Boolean(parentDocId)
    );
    if (newDoc && workspaceMeta.value) {
      const updatedMeta = { ...workspaceMeta.value };
      updatedMeta.docMeta = {
        ...updatedMeta.docMeta,
        [newDoc.id]: {
          id: newDoc.id,
          folderId: newDoc.folderId,
          title: newDoc.title,
          createdAt: newDoc.createdAt,
          updatedAt: newDoc.updatedAt,
          isPublic: newDoc.isPublic,
          publicSlug: newDoc.publicSlug,
          publicUrl: newDoc.publicUrl,
          tags: newDoc.tags,
          isTask: newDoc.isTask,
          taskChecked: newDoc.taskChecked,
          taskSchedule: newDoc.taskSchedule,
          taskCategory: newDoc.taskCategory,
          taskFlag: newDoc.taskFlag,
          revision: newDoc.revision,
          dailyDate: newDoc.dailyDate,
          sourceDocId: newDoc.sourceDocId,
          sourceBlockId: newDoc.sourceBlockId,
          taskStatus: newDoc.taskStatus,
          taskScheduledIso: newDoc.taskScheduledIso,
          taskDueIso: newDoc.taskDueIso,
          taskReminderAt: newDoc.taskReminderAt,
          parentDocId: newDoc.parentDocId || parentDocId || undefined,
          isSubDoc: newDoc.isSubDoc || isSubDoc || Boolean(parentDocId) || undefined,
        },
      };
      workspaceMeta.value = updatedMeta;
    }
    return newDoc;
  };

  const handleMoveDocSuccess = (
    doc: any,
    targetWsId: string,
    targetFolderId: string,
    movedSubDocIds?: string[]
  ) => {
    toastMessage.value = { text: '文件已成功移動' };
    const normalizedTarget = normalizeFolderId(targetFolderId);
    void applyLocalDocMove({
      docId: doc.id,
      sourceWorkspaceId: currentWorkspaceId.value,
      targetWorkspaceId: targetWsId,
      targetFolderId: normalizedTarget,
      movedDoc: doc,
      movedSubDocIds,
      onCloseTab: handleCloseTab,
    });
    ApiService.getGraph(currentWorkspaceId.value).then((g) => (graphData.value = g)).catch(() => {});
    ApiService.getMindmap(currentWorkspaceId.value).then((m) => (mindmapData.value = m)).catch(() => {});
  };

  const handleDeleteItem = async (st: ContextMenuState) => {
    if (st.type === 'doc') {
      try {
        const cachedTarget = await LocalDocStore.getDoc(st.targetId).catch(() => null);
        const mergedCache: Record<string, Document> = { ...sharedDocsCache.value };
        if (cachedTarget?.id) mergedCache[cachedTarget.id] = cachedTarget;
        if (currentDoc.value?.id) mergedCache[currentDoc.value.id] = currentDoc.value;
        const descendantIds = collectDescendantIdsInMeta(
          st.targetId,
          workspaceMeta.value?.docMeta,
          mergedCache
        );
        const delRes = await ApiService.deleteDoc(currentWorkspaceId.value, st.targetId);
        const serverSubIds = Array.isArray(delRes?.deletedSubDocIds) ? delRes.deletedSubDocIds : [];
        const mergedDescendantIds = Array.from(new Set([...descendantIds, ...serverSubIds]));
        const allDeletedIds = [st.targetId, ...mergedDescendantIds];

        await Promise.allSettled(allDeletedIds.map((id) => LocalDocStore.deleteDoc(id)));
        removeSharedDocs(allDeletedIds);

        if (workspaceMeta.value) {
          const nowSec = Math.floor(Date.now() / 1000);
          const nextDocMeta = { ...(workspaceMeta.value.docMeta || {}) };
          const deletedDocTags = allDeletedIds.flatMap((id) =>
            normalizeDocTagList(nextDocMeta[id]?.tags)
          );
          if (nextDocMeta[st.targetId]) {
            nextDocMeta[st.targetId] = {
              ...nextDocMeta[st.targetId],
              deletedAt: nowSec,
              isPublic: false,
            };
          }
          for (const subId of mergedDescendantIds) {
            if (nextDocMeta[subId]) {
              nextDocMeta[subId] = {
                ...nextDocMeta[subId],
                deletedAt: nowSec,
                isPublic: false,
                isSubDoc: true,
                parentDocId: nextDocMeta[subId].parentDocId || st.targetId,
              };
            }
          }
          workspaceMeta.value = {
            ...workspaceMeta.value,
            docMeta: nextDocMeta,
          };
          if (deletedDocTags.length > 0) {
            cleanupOrphanWorkspaceTags(deletedDocTags, nextDocMeta);
          }
        }
        const wasCurrentDoc = Boolean(currentDoc.value && allDeletedIds.includes(currentDoc.value.id));
        if (wasCurrentDoc) {
          currentDoc.value = null;
          currentDocRole.value = 'owner';
          currentBacklinks.value = [];
        }
        for (const id of allDeletedIds) {
          handleCloseTab(`tab-doc-${id}`);
        }
        if (wasCurrentDoc && activeView.value === 'editor' && !currentDoc.value) {
          const remainingDocTab = openTabs.value.find((t) => t.type === 'doc' && t.docId);
          if (remainingDocTab) {
            handleSelectTab(remainingDocTab);
          } else {
            activeView.value = 'explorer';
            activeTabId.value = 'tab-all';
          }
        }
        toastMessage.value = { text: `筆記「${st.title || '無標題文件'}」已刪除` };
        ApiService.getGraph(currentWorkspaceId.value).then((g) => (graphData.value = g)).catch(() => {});
        ApiService.getMindmap(currentWorkspaceId.value).then((m) => (mindmapData.value = m)).catch(() => {});
      } catch (err: any) {
        console.error('刪除筆記失敗:', err);
        toastMessage.value = { text: `刪除筆記失敗：${err?.message || '權限不足或連線異常'}` };
      }
    } else {
      if (st.isRootFolder || st.targetId === 'folder-root') return;
      const targetFolder =
        workspaceMeta.value?.folders?.find((f) => f.id === st.targetId) ||
        ({ id: st.targetId, name: st.title, icon: st.icon, color: st.color, parentId: st.parentId } as Folder);
      setDeleteFolderTarget(targetFolder);
    }
  };

  const handleDuplicate = async (st: ContextMenuState) => {
    try {
      const res = await ApiService.getDoc(currentWorkspaceId.value, st.targetId);
      if (res && res.document) {
        const copyDoc = await ApiService.quickCreateDoc(
          currentWorkspaceId.value,
          `${res.document.title} (副本)`,
          res.document.folderId
        );
        copyDoc.blocks = res.document.blocks;
        await handleSaveDoc(copyDoc);
        toastMessage.value = { text: '已建立副本' };
      }
    } catch (e) {
      console.error('複製失敗:', e);
    }
  };

  const handleSwitchWorkspace = async (newWsId: string): Promise<boolean> => {
    const targetId = (newWsId || '').trim();
    if (!targetId) return false;
    try {
      const data = await ApiService.switchWorkspace(targetId);
      if (data && data.token && currentUser.value) {
        const resolvedWsId = data.workspaceId || targetId;
        setAuthSession(data.token, currentUser.value, resolvedWsId);
        currentDoc.value = null;
        activePluginId.value = null;
        openTabs.value = openTabs.value.filter((t) => t.type !== 'plugin');
        activeView.value = 'explorer';
        const allTab = openTabs.value.find((t) => t.type === 'all');
        if (allTab) activeTabId.value = allTab.id;
        if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
          window.dispatchEvent(
            new CustomEvent('nraft:workspace-switched', {
              detail: { workspaceId: resolvedWsId, workspaceName: data.workspaceName },
            })
          );
        }
        toastMessage.value = { text: `已切換至「${data.workspaceName || '工作區'}」` };
        return true;
      }
      return false;
    } catch (err: any) {
      toastMessage.value = { text: '切換空間出錯：' + (err.message || '未知錯誤') };
      return false;
    }
  };

  // 處理 Magic Link 驗證中全螢幕過渡畫面（綁定雙主題外殼色，不含硬寫黑底）
  if (isAcceptingInvite) {
    return (
      <div style={{
        display: 'flex',
        flexDirection: 'column',
        alignItems: 'center',
        justifyContent: 'center',
        height: '100vh',
        background: 'var(--gm-surface-shell, #F0F4F9)',
        color: 'var(--gm-on-surface, #1F1F1F)',
        fontFamily: '-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif'
      }}>
        <div class="nui-boot-shell__spinner" aria-hidden="true" style={{ marginBottom: '20px' }} />
        <div style={{ fontSize: '18px', fontWeight: 600, letterSpacing: '-0.3px' }}>正在驗證 Magic Link 邀請函...</div>
        <div style={{ fontSize: '13px', color: 'var(--gm-on-surface-muted, #5F6368)', marginTop: '8px' }}>即將免密安全加入工作區，請稍候</div>
      </div>
    );
  }

  // 未登入畫面 (若非存取公開協作文檔，顯示 Nraft 原廠登入頁)
  if (!token.value && !currentDoc.value) {
    return <AuthPage />;
  }

  return (
    <div
      class={`nraft-app ${isMobile.value ? 'nraft-app--mobile' : ''} ${isTablet.value ? 'nraft-app--tablet' : ''} ${isDesktop.value ? 'nraft-app--desktop' : ''} ${sidebarCollapsed.value ? 'nraft-app--sidebar-collapsed' : ''}`}
      data-screen-size={breakpoint.value}
    >
      <WorkspaceShell
        effectiveView={effectiveView}
        allDocsSummaryList={allDocsSummaryList}
        moveFolderTarget={moveFolderTarget}
        deleteFolderTarget={deleteFolderTarget}
        isVirtualExplorerFolder={isVirtualExplorerFolder}
        onSelectTab={handleSelectTab}
        onCloseTab={handleCloseTab}
        onNewDoc={handleNewDoc}
        onLoadDoc={loadDoc}
        onSaveDoc={handleSaveDoc}
        onQuickCreateDoc={handleQuickCreateDoc}
        onNavigateExplorerFolder={navigateToExplorerFolder}
        onExitSharedView={handleExitSharedView}
        onNavigateHierarchyBack={handleNavigateHierarchyBack}
        onToggleSubDocTodo={handleToggleSubDocTodo}
        onSwitchWorkspace={handleSwitchWorkspace}
        onCreateFolder={handleCreateFolder}
        onRenameFolder={handleRenameFolder}
        onRequestDeleteFolder={(id) => {
          const found = workspaceMeta.value?.folders?.find((f) => f.id === id);
          if (found) setDeleteFolderTarget(found);
          else void handleDeleteFolder(id, 'move_to_root');
        }}
        onDeleteFolder={handleDeleteFolder}
        onMoveFolder={handleMoveFolder}
        onOpenPluginApp={handleOpenPluginApp}
        onOpenInNewTab={handleOpenInNewTab}
        onCopyLink={handleCopyLink}
        onToggleFavorite={handleToggleFavorite}
        onMoveToFolder={handleMoveToFolder}
        onOpenMoveModal={handleOpenMoveModal}
        onDeleteItem={handleDeleteItem}
        onDuplicate={handleDuplicate}
        onOpenFolderInNewTab={handleOpenFolderInNewTab}
        onNewSubfolder={handleTriggerCreateSubfolder}
        onTriggerRenameFolder={handleTriggerRenameFolder}
        onOpenMoveFolderModal={handleOpenMoveFolderModal}
        onUpdateFolderAppearance={handleUpdateFolderAppearance}
        onToggleFolderTreeExpand={handleToggleFolderTreeExpand}
        onPublishFolder={handlePublishFolderAction}
        onExportFolder={handleExportFolderZip}
        onCloseMoveFolderModal={() => setMoveFolderTarget(null)}
        onCloseDeleteFolderModal={() => setDeleteFolderTarget(null)}
        onMoveDocSuccess={handleMoveDocSuccess}
      />

      {/* 工作區設定彈窗 (lazy chunk) */}
      {showWorkspaceSettingsModal.value && (
        <div
          class="nui-modal-overlay"
          onClick={() => (showWorkspaceSettingsModal.value = false)}
        >
          <div
            class="nui-settings-dialog-card"
            onClick={(e) => e.stopPropagation()}
          >
            <Suspense fallback={<div class="nui-boot-shell__text" style={{ padding: '48px', textAlign: 'center' }}>正在載入工作區設定...</div>}>
              <WorkspaceSettings
                onClose={() => (showWorkspaceSettingsModal.value = false)}
                onSaveAiSettings={async (aiSettings) => {
                  const res = await ApiService.updateSettings(currentWorkspaceId.value, {
                    settings: {
                      ...(workspaceMeta.value?.settings || {}),
                      ...aiSettings,
                    },
                  });
                  if (res?.data?.workspaceId) {
                    workspaceMeta.value = {
                      ...(workspaceMeta.value || res.data),
                      settings: res.data.settings,
                    };
                  } else if (workspaceMeta.value) {
                    workspaceMeta.value = {
                      ...workspaceMeta.value,
                      settings: {
                        ...(workspaceMeta.value.settings || {}),
                        ...aiSettings,
                      },
                    };
                  }
                }}
                onSwitchWorkspace={handleSwitchWorkspace}
              />
            </Suspense>
          </div>
        </div>
      )}

      {/* 全域建立新工作區空間彈窗 (lazy chunk) */}
      {showCreateWorkspaceModal.value && (
        <Suspense fallback={null}>
          <CreateWorkspaceModal
            onClose={() => {
              showCreateWorkspaceModal.value = false;
            }}
            onWorkspaceCreated={(newWs, newToken) => {
              showCreateWorkspaceModal.value = false;
              if (newToken && currentUser.value && newWs?.id) {
                const existingWsIds = Array.isArray(currentUser.value.workspaces)
                  ? currentUser.value.workspaces
                  : [];
                const nextUser = {
                  ...currentUser.value,
                  workspaces: existingWsIds.includes(newWs.id)
                    ? existingWsIds
                    : [...existingWsIds, newWs.id],
                };
                setAuthSession(newToken, nextUser, newWs.id);
                currentDoc.value = null;
                activePluginId.value = null;
                openTabs.value = openTabs.value.filter((t) => t.type !== 'plugin');
                activeView.value = 'explorer';
                const allTab = openTabs.value.find((t) => t.type === 'all');
                if (allTab) activeTabId.value = allTab.id;
                if (typeof window !== 'undefined' && typeof window.dispatchEvent === 'function') {
                  window.dispatchEvent(
                    new CustomEvent('nraft:workspace-switched', {
                      detail: { workspaceId: newWs.id, workspaceName: newWs.name },
                    })
                  );
                }
              } else if (newWs?.id) {
                void handleSwitchWorkspace(newWs.id);
              }
            }}
          />
        </Suspense>
      )}

      {/* 詳細發布設定 Modal */}
      {showPublishModal.value && (
        <div class="nraft-modal-overlay">
          <div class="nraft-modal">
            <div class="nraft-modal__title">發佈至 Cloudflare R2</div>
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: '16px', fontSize: '0.9rem', marginBottom: '8px' }}>
              <label>
                <input
                  type="radio"
                  name="pubMode"
                  checked={!isPublishingFolder}
                  onChange={() => setIsPublishingFolder(false)}
                />{' '}
                發佈目前單篇文件
              </label>
              <label>
                <input
                  type="radio"
                  name="pubMode"
                  checked={isPublishingFolder}
                  onChange={() => setIsPublishingFolder(true)}
                />{' '}
                發佈整個資料夾站點
              </label>
            </div>

            {!isPublishingFolder && (
              <div class="nraft-modal__field">
                <label for="nraft-publish-slug">自訂 URL Slug (選填)</label>
                <input
                  id="nraft-publish-slug"
                  placeholder={currentDoc.value?.id}
                  value={publishSlug}
                  onInput={(e) => setPublishSlug((e.target as HTMLInputElement).value)}
                />
              </div>
            )}

            {(() => {
              const activePublicUrl =
                publishResultURL || (currentDoc.value?.isPublic ? currentDoc.value?.publicUrl : '');
              const safePublicUrl = activePublicUrl && isSafeInlineUrl(activePublicUrl) ? activePublicUrl : '';
              if (activePublicUrl) {
                return (
                  <div style={{ background: '#ecfdf5', padding: '14px', borderRadius: '6px', fontSize: '0.88rem', border: '1px solid #a7f3d0' }}>
                    <div style={{ fontWeight: 600, color: '#065f46', marginBottom: '6px' }}>
                      {isCloudflareDeployed || !activePublicUrl.startsWith('/public/')
                        ? '已成功持久化發佈至 Cloudflare R2 (公開存取)：'
                        : '已生成靜態發佈網址：'}
                    </div>
                    {safePublicUrl ? (
                      <a
                        href={safePublicUrl}
                        target="_blank"
                        rel="noopener noreferrer"
                        style={{ color: '#059669', wordBreak: 'break-all', fontWeight: 600 }}
                      >
                        {safePublicUrl}
                      </a>
                    ) : (
                      <span
                        data-testid="publish-modal-unsafe-url-warning"
                        style={{ color: '#dc2626', wordBreak: 'break-all', fontWeight: 600 }}
                      >
                        偵測到不安全的連結格式，已阻擋渲染超連結
                      </span>
                    )}
                  </div>
                );
              }
              return (
                <div
                  data-testid="publish-modal-private-hint"
                  style={{ background: 'rgba(113,113,122,0.08)', padding: '12px 14px', borderRadius: '6px', fontSize: '0.85rem', color: 'var(--text-secondary, #52525b)' }}
                >
                  此文件目前為私有狀態（未公開發佈），僅工作區授權成員可存取。
                </div>
              );
            })()}

            <div class="nraft-modal__actions">
              <button type="button" class="nraft-header__btn" onClick={() => (showPublishModal.value = false)}>
                關閉
              </button>
              {!isPublishingFolder && currentDoc.value?.isPublic && (
                <button
                  type="button"
                  class="nraft-header__btn"
                  disabled={isPublishing.value}
                  onClick={handleUnpublishDoc}
                >
                  取消公開
                </button>
              )}
              <button
                type="button"
                class="nraft-header__btn nraft-header__btn--primary"
                disabled={isPublishing.value}
                onClick={handlePublishSubmit}
              >
                {isPublishing.value ? '發佈中...' : '確認發佈至 R2'}
              </button>
            </div>
          </div>
        </div>
      )}

      {/* 全域最頂層提示訊息 Toast (置於根節點最末位 + 全域最高 z-index，永不被模糊遮罩或任何彈窗擋住) */}
      <Toast
        message={toastMessage.value}
        onClose={() => (toastMessage.value = null)}
        autoFadeDelayMs={500}
      />
    </div>
  );
}
