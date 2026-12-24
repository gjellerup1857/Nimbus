import { h } from 'preact';
import { lazy, Suspense } from 'preact/compat';
import {
  token,
  currentWorkspaceId,
} from '../../state/auth';
import {
  workspaceMeta,
  currentDoc,
  currentDocRole,
  currentBacklinks,
  graphData,
  mindmapData,
} from '../../state/docs';
import {
  ActiveView,
  activePluginId,
  showAISidebar,
  isSharedDocView,
  showWorkspaceSettingsModal,
  settingsTargetMenu,
  sidebarCollapsed,
  activeFolderId,
  contextMenuState,
  AppTab,
  ContextMenuState,
  editorLeftSidebarMode,
  leftSidebarWidth,
  DEFAULT_LEFT_SIDEBAR_WIDTH,
  DESKTOP_SIDEBAR_RAIL_WIDTH,
  startSidebarResize,
  moveDocModalState,
  isMobile,
  isTablet,
  isTabletDown,
  isDesktop,
  breakpoint,
  mobileExplorerView,
} from '../../state/ui';
import { Sidebar } from '../Layout/Sidebar';
import { OutlineSidebar } from '../Editor/OutlineSidebar';
import { ArrowLeftIcon } from '../Common/LineIcons';
import { TabBar } from '../Layout/TabBar';
import { TaskReminderBanner } from '../Layout/NotificationPopover';
import { BlockEditor } from '../Editor/BlockEditor';
import { AIAssistantButton } from '../Common/AIAssistantButton';
import { MobileFloatingDock } from '../Mobile/MobileFloatingDock';
import { ContextMenu } from '../Common/ContextMenu';
import { FileExplorer } from '../Explorer/FileExplorer';
import { SharedWithMeView } from '../Shared/SharedWithMeView';
import { MoveDocModal } from '../Navigation/MoveDocModal';
import { installedPlugins, isPluginActive } from '../../state/plugins';
import { getWorkspacePluginAppComponent } from '../../plugins/registry';
import { Block, DocSummary, Document, Folder } from '../../types';

// 非預設首頁重型視圖與 Modal 全數採用 lazy() 動態分包
const KnowledgeGraph = lazy(() =>
  import('../Graph/KnowledgeGraph').then((m) => ({ default: m.KnowledgeGraph }))
);
const MindMap = lazy(() =>
  import('../Mindmap/MindMap').then((m) => ({ default: m.MindMap }))
);
const AIAssistant = lazy(() =>
  import('../AI/AIAssistant').then((m) => ({ default: m.AIAssistant }))
);
const CalendarView = lazy(() =>
  import('../Calendar/CalendarView').then((m) => ({ default: m.CalendarView }))
);
const TasksHub = lazy(() =>
  import('../Tasks/TasksHub').then((m) => ({ default: m.TasksHub }))
);
const MoveFolderModal = lazy(() =>
  import('../Navigation/MoveFolderModal').then((m) => ({ default: m.MoveFolderModal }))
);
const DeleteFolderConfirmModal = lazy(() =>
  import('../Navigation/DeleteFolderConfirmModal').then((m) => ({
    default: m.DeleteFolderConfirmModal,
  }))
);

export interface WorkspaceShellProps {
  effectiveView: Exclude<ActiveView, 'settings'>;
  allDocsSummaryList: DocSummary[];
  moveFolderTarget: Folder | null;
  deleteFolderTarget: Folder | null;
  isVirtualExplorerFolder: (fId?: string | null) => boolean;
  onSelectTab: (tab: AppTab) => void;
  onCloseTab: (tabId: string) => void;
  onNewDoc: (title?: string, folderId?: string) => Promise<void>;
  onLoadDoc: (
    docId: string,
    switchView?: boolean,
    options?: { targetWorkspaceId?: string; preserveBlockId?: string; historyMode?: 'push' | 'replace' }
  ) => Promise<void>;
  onSaveDoc: (doc: Document) => Promise<void>;
  onQuickCreateDoc: (
    title: string,
    folderId?: string,
    parentDocId?: string,
    isSubDoc?: boolean
  ) => Promise<Document>;
  onNavigateExplorerFolder: (folderId: string, historyMode?: 'push' | 'replace') => void;
  onExitSharedView: () => void;
  onNavigateHierarchyBack: () => boolean;
  onToggleSubDocTodo: (subDocId: string, blockId: string) => Promise<void>;
  onSwitchWorkspace: (newWsId: string) => Promise<boolean>;
  onCreateFolder: (name: string, explicitParentId?: string) => Promise<void>;
  onRenameFolder: (folderId: string, nextName: string) => Promise<void>;
  onRequestDeleteFolder: (folderId: string) => void;
  onDeleteFolder: (folderId: string, mode?: 'move_to_root' | 'trash_docs') => Promise<void>;
  onMoveFolder: (folder: Folder, targetParentId: string) => Promise<void>;
  onOpenPluginApp: (pluginId: string, pluginName?: string) => void;
  onOpenInNewTab: (st: ContextMenuState) => void;
  onCopyLink: (st: ContextMenuState) => void;
  onToggleFavorite: (st: ContextMenuState) => void;
  onMoveToFolder: (docId: string, folderId: string) => Promise<void>;
  onOpenMoveModal: (st: ContextMenuState) => void;
  onDeleteItem: (st: ContextMenuState) => Promise<void>;
  onDuplicate: (st: ContextMenuState) => Promise<void>;
  onOpenFolderInNewTab: (st: ContextMenuState) => void;
  onNewSubfolder: (parentFolderId: string) => void;
  onTriggerRenameFolder: (st: ContextMenuState) => void;
  onOpenMoveFolderModal: (st: ContextMenuState) => void;
  onUpdateFolderAppearance: (folderId: string, patch: { icon?: string; color?: string }) => Promise<void>;
  onToggleFolderTreeExpand: (folderId: string, expand: boolean) => void;
  onPublishFolder: (st: ContextMenuState) => Promise<void>;
  onExportFolder: (st: ContextMenuState) => Promise<void>;
  onCloseMoveFolderModal: () => void;
  onCloseDeleteFolderModal: () => void;
  onMoveDocSuccess: (
    doc: any,
    targetWsId: string,
    targetFolderId: string,
    movedSubDocIds?: string[]
  ) => void;
}

function ViewChunkFallback({ label = '載入中...' }: { label?: string }) {
  return (
    <div
      class="nraft-view-chunk-loading"
      role="status"
      aria-live="polite"
      style={{
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'center',
        minHeight: '180px',
        width: '100%',
        color: 'var(--gm-on-surface-muted, #5F6368)',
        fontSize: '0.88rem',
      }}
    >
      {label}
    </div>
  );
}

export function WorkspaceShell(props: WorkspaceShellProps) {
  const {
    effectiveView,
    allDocsSummaryList,
    moveFolderTarget,
    deleteFolderTarget,
    isVirtualExplorerFolder,
    onSelectTab,
    onCloseTab,
    onNewDoc,
    onLoadDoc,
    onSaveDoc,
    onQuickCreateDoc,
    onNavigateExplorerFolder,
    onExitSharedView,
    onNavigateHierarchyBack,
    onToggleSubDocTodo,
    onSwitchWorkspace,
    onCreateFolder,
    onRenameFolder,
    onRequestDeleteFolder,
    onDeleteFolder,
    onMoveFolder,
    onOpenPluginApp,
    onOpenInNewTab,
    onCopyLink,
    onToggleFavorite,
    onMoveToFolder,
    onOpenMoveModal,
    onDeleteItem,
    onDuplicate,
    onOpenFolderInNewTab,
    onNewSubfolder,
    onTriggerRenameFolder,
    onOpenMoveFolderModal,
    onUpdateFolderAppearance,
    onToggleFolderTreeExpand,
    onPublishFolder,
    onExportFolder,
    onCloseMoveFolderModal,
    onCloseDeleteFolderModal,
    onMoveDocSuccess,
  } = props;

  // 桌面端側邊欄收合改為 68px Gemini Icon Mini Rail（D3），唯讀分享檢視與平板/手機維持完整隱藏
  const isDesktopRail = isDesktop.value && sidebarCollapsed.value && !isSharedDocView.value;

  return (
    <>
      {/* 頂部全域導航列 */}
      {!isSharedDocView.value ? (
        <TabBar
          onSelectTab={onSelectTab}
          onCloseTab={onCloseTab}
          onNewTab={() => onNewDoc('無標題文件')}
          onSelectDoc={(id) => onLoadDoc(id, true)}
          onNavigateFolder={(folderId) => onNavigateExplorerFolder(folderId, 'push')}
        />
      ) : token.value ? (
        <div
          class="nraft-shared-return-bar"
          data-testid="shared-view-return-bar"
        >
          <button
            type="button"
            class="nraft-shared-return-btn"
            data-testid="shared-view-return-workspace-btn"
            onClick={onExitSharedView}
          >
            <ArrowLeftIcon size={15} />
            <span>返回我的工作區</span>
          </button>
          {!isMobile.value && (
            <span class="nraft-shared-return-bar__meta">
              唯讀分享檢視{currentDoc.value?.title ? ` · ${currentDoc.value.title}` : ''}
            </span>
          )}
        </div>
      ) : null}

      {/* 頂部導覽列下方的內容區域 (左側側邊欄 + 右側主畫布) */}
      <div class="nraft-app__content-row">
        {!sidebarCollapsed.value && isTabletDown.value && (
          <div
            class="nraft-sidebar-backdrop"
            onClick={() => (sidebarCollapsed.value = true)}
            aria-label="點擊關閉側邊欄"
          />
        )}
        <div
          class={`nraft-app__sidebar ${isDesktopRail ? 'nraft-app__sidebar--rail' : sidebarCollapsed.value ? 'nraft-app__sidebar--collapsed' : ''} ${isSharedDocView.value ? 'nraft-app__sidebar--shared' : ''}`}
          style={
            isDesktopRail
              ? {
                  position: 'relative',
                  width: `${DESKTOP_SIDEBAR_RAIL_WIDTH}px`,
                  minWidth: `${DESKTOP_SIDEBAR_RAIL_WIDTH}px`,
                  maxWidth: `${DESKTOP_SIDEBAR_RAIL_WIDTH}px`,
                }
              : sidebarCollapsed.value
              ? { width: '0px', minWidth: '0px', maxWidth: '0px', padding: '0px', borderRight: 'none', overflow: 'hidden' }
              : isMobile.value
              ? {
                  width: 'min(300px, 85vw)',
                  minWidth: 'min(300px, 85vw)',
                  maxWidth: 'min(300px, 85vw)',
                }
              : {
                  position: 'relative',
                  width: `${leftSidebarWidth.value}px`,
                  minWidth: `${leftSidebarWidth.value}px`,
                  maxWidth: `${leftSidebarWidth.value}px`,
                }
          }
        >
          {!sidebarCollapsed.value && !isTabletDown.value && (
            <div
              class="nraft-sidebar-resizer nraft-sidebar-resizer--right"
              onMouseDown={(e) => startSidebarResize(e as any, 'left', leftSidebarWidth, 180, 520)}
              onDblClick={() => (leftSidebarWidth.value = DEFAULT_LEFT_SIDEBAR_WIDTH)}
              title="拖曳伸縮側邊欄寬度（雙擊恢復默認寬度）"
            />
          )}
          {!isDesktopRail && (isSharedDocView.value || (effectiveView === 'editor' && currentDoc.value && editorLeftSidebarMode.value === 'document')) ? (
            <OutlineSidebar
              document={currentDoc.value!}
              isSharedView={isSharedDocView.value}
              renderBackdrop={false}
              onJumpToBlock={(blockId) => {
                const el = document.getElementById(`block-${blockId}`);
                if (el) el.scrollIntoView({ behavior: 'smooth', block: 'center' });
              }}
              onSelectDoc={(id) => onLoadDoc(id, true)}
              onToggleTodo={(blockId) => {
                if (!currentDoc.value || currentDocRole.value === 'viewer') return;
                const blocks = currentDoc.value.blocks || [];
                const idx = blocks.findIndex((b) => b.id === blockId);
                if (idx !== -1) {
                  const nextChecked = !blocks[idx].meta?.checked;
                  const updatedBlocks = [...blocks];
                  updatedBlocks[idx] = {
                    ...updatedBlocks[idx],
                    meta: {
                      ...updatedBlocks[idx].meta,
                      checked: nextChecked,
                      canceled: false,
                      taskStatus: nextChecked ? 'done' : 'todo',
                      status: nextChecked ? 'done' : 'todo',
                    },
                  };
                  onSaveDoc({ ...currentDoc.value, blocks: updatedBlocks });
                }
              }}
              onToggleSubDocTodo={onToggleSubDocTodo}
              onToggleTaskChecked={() => {
                if (!currentDoc.value) return;
                const isChecked = !currentDoc.value.taskChecked;
                onSaveDoc({ ...currentDoc.value, taskChecked: isChecked });
              }}
              onNewDoc={async () => {
                await onNewDoc('未命名頁面');
              }}
              onUpdateBlocks={(newBlocks: Block[]) => {
                if (!currentDoc.value) return;
                onSaveDoc({ ...currentDoc.value, blocks: newBlocks });
              }}
            />
          ) : (
            <Sidebar
              folders={workspaceMeta.value?.folders || []}
              docMeta={workspaceMeta.value?.docMeta || {}}
              currentDocId={currentDoc.value?.id}
              currentWorkspaceId={currentWorkspaceId.value}
              renderBackdrop={false}
              onSwitchWorkspace={onSwitchWorkspace}
              onSelectDoc={(id) => onLoadDoc(id, true)}
              onNewDoc={(fId) => onNewDoc('未命名頁面', fId)}
              onCreateFolder={onCreateFolder}
              onRenameFolder={onRenameFolder}
              onDeleteFolder={onRequestDeleteFolder}
              onSelectFolder={(fId) => {
                onNavigateExplorerFolder(fId, 'push');
              }}
              onOpenPluginApp={onOpenPluginApp}
            />
          )}

          {!sidebarCollapsed.value && !isSharedDocView.value && effectiveView === 'editor' && currentDoc.value && (
            <div class="nui-sidebar-mode-switcher-pill">
              <button
                type="button"
                class={`mode-pill-btn ${editorLeftSidebarMode.value === 'workspace' ? 'active' : ''}`}
                onClick={() => (editorLeftSidebarMode.value = 'workspace')}
                title="切換顯示工作區側邊欄"
                aria-label="切換顯示工作區側邊欄"
              >
                <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z" />
                </svg>
              </button>
              <button
                type="button"
                class={`mode-pill-btn ${editorLeftSidebarMode.value === 'document' ? 'active' : ''}`}
                onClick={() => (editorLeftSidebarMode.value = 'document')}
                title="切換顯示文件的側邊欄 (大綱目錄、文檔任務、附件)"
                aria-label="切換顯示文件的側邊欄"
              >
                <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z" />
                  <polyline points="14 2 14 8 20 8" />
                  <line x1="16" y1="13" x2="8" y2="13" />
                  <line x1="16" y1="17" x2="8" y2="17" />
                  <polyline points="10 9 9 9 8 9" />
                </svg>
              </button>
            </div>
          )}
        </div>

        <div class="nraft-app__body">
          <div class="nraft-app__main">
            <main class="nraft-app__view-container">
              {/* 1. 檔案總管 */}
              {effectiveView === 'explorer' && (
                <FileExplorer
                  folders={workspaceMeta.value?.folders || []}
                  docMeta={workspaceMeta.value?.docMeta || {}}
                  activeFolderIdVal={activeFolderId.value}
                  onSelectDoc={(id) => onLoadDoc(id, true)}
                  onNewDoc={(fId) => onNewDoc('未命名頁面', fId)}
                  onSelectFolder={(fId) => {
                    onNavigateExplorerFolder(fId, 'push');
                  }}
                  onOpenPluginApp={onOpenPluginApp}
                />
              )}

              {/* 2. 沉浸式文檔編輯器 */}
              {effectiveView === 'editor' && currentDoc.value && (() => {
                const isReadOnly =
                  !token.value ||
                  currentDocRole.value === 'viewer' ||
                  (isSharedDocView.value && currentDocRole.value !== 'owner' && currentDocRole.value !== 'editor');
                return (
                  <BlockEditor
                    document={currentDoc.value}
                    allDocs={allDocsSummaryList}
                    backlinks={currentBacklinks.value}
                    readOnly={isReadOnly}
                    canEdit={!isReadOnly}
                    onSave={onSaveDoc}
                    onDocLinkClick={(docId) => onLoadDoc(docId, true)}
                    onQuickCreateDoc={onQuickCreateDoc}
                    onNavigateHierarchyBack={() => {
                      onNavigateHierarchyBack();
                    }}
                  />
                );
              })()}

              {/* 4. 知識關聯圖譜 (lazy chunk，獨立按需載入 d3) */}
              {effectiveView === 'graph' && (
                <Suspense fallback={<ViewChunkFallback label="正在載入知識圖譜..." />}>
                  <KnowledgeGraph
                    data={graphData.value}
                    folders={workspaceMeta.value?.folders || []}
                    currentDocId={currentDoc.value?.id}
                    onNodeClick={(docId) => onLoadDoc(docId, true)}
                  />
                </Suspense>
              )}

              {/* 5. 層級心智圖 (lazy chunk，獨立按需載入 d3) */}
              {effectiveView === 'mindmap' && (
                <Suspense fallback={<ViewChunkFallback label="正在載入心智導圖..." />}>
                  <MindMap
                    data={mindmapData.value}
                    onDocClick={(docId) => onLoadDoc(docId, true)}
                  />
                </Suspense>
              )}

              {/* 6. 任務中心 (lazy chunk) */}
              {effectiveView === 'tasks' && (
                <Suspense fallback={<ViewChunkFallback label="正在載入任務中心..." />}>
                  <TasksHub
                    docMeta={workspaceMeta.value?.docMeta || {}}
                    onSelectDoc={(id) => onLoadDoc(id, true)}
                    onSaveDoc={onSaveDoc}
                    onNewDoc={(fId) => onNewDoc('未命名頁面', fId)}
                    onQuickCreateDoc={onQuickCreateDoc}
                  />
                </Suspense>
              )}

              {/* 7. 月曆視圖 (lazy chunk) */}
              {effectiveView === 'calendar' && (
                <Suspense fallback={<ViewChunkFallback label="正在載入月曆視圖..." />}>
                  <CalendarView
                    docMeta={workspaceMeta.value?.docMeta || {}}
                    onSelectDoc={(id) => onLoadDoc(id, true)}
                    onNewDoc={(title) => onNewDoc(title || '未命名頁面')}
                    onSaveDoc={onSaveDoc}
                    onQuickCreateDoc={onQuickCreateDoc}
                  />
                </Suspense>
              )}

              {/* 8. 與我共享視圖 */}
              {effectiveView === 'shared' && (
                <SharedWithMeView
                  onSelectDoc={async (docId, wsId) => {
                    await onLoadDoc(
                      docId,
                      true,
                      wsId && wsId !== currentWorkspaceId.value
                        ? { targetWorkspaceId: wsId }
                        : undefined
                    );
                  }}
                />
              )}

              {/* 9. 應用型工作台插件容器 (lazy chunk，未啟用 0 KB) */}
              {effectiveView === 'plugin' && (() => {
                void installedPlugins.value;
                const pid = activePluginId.value;
                if (!pid || !isPluginActive(pid)) return null;
                const PluginAppComponent = getWorkspacePluginAppComponent(pid);
                if (!PluginAppComponent) return null;
                return (
                  <div
                    class="nraft-plugin-workspace-host"
                    data-testid={`plugin-workspace-host-${pid}`}
                  >
                    <Suspense
                      fallback={
                        <div
                          class="nraft-plugin-workspace-loading"
                          data-testid="plugin-workspace-loading"
                        >
                          載入插件工作台中...
                        </div>
                      }
                    >
                      <PluginAppComponent
                        workspaceId={currentWorkspaceId.value}
                        onNavigateToBlock={(docId, blockId) => {
                          void onLoadDoc(docId, true, { preserveBlockId: blockId });
                        }}
                        onOpenAiSettings={() => {
                          settingsTargetMenu.value = 'ai';
                          showWorkspaceSettingsModal.value = true;
                        }}
                      />
                    </Suspense>
                  </div>
                );
              })()}
            </main>

            {/* AI 助手側欄 (lazy chunk) */}
            {showAISidebar.value && !isSharedDocView.value && (
              <Suspense fallback={null}>
                <AIAssistant />
              </Suspense>
            )}
          </div>
        </div>
      </div>

      {/* 全域右下角懸浮「助理」按鈕 */}
      {!isSharedDocView.value && !isMobile.value && <AIAssistantButton />}

      {/* 手機版底部常駐懸浮導航欄 */}
      {!isSharedDocView.value && isMobile.value && (
        <MobileFloatingDock
          onNewDoc={() => {
            const fId =
              mobileExplorerView.value === 'home' || isVirtualExplorerFolder(activeFolderId.value)
                ? ''
                : activeFolderId.value;
            onNewDoc('未命名頁面', fId);
          }}
        />
      )}

      {/* 自訂右鍵選單 */}
      <ContextMenu
        state={contextMenuState.value}
        folders={workspaceMeta.value?.folders || []}
        onOpenInNewTab={onOpenInNewTab}
        onCopyLink={onCopyLink}
        onToggleFavorite={onToggleFavorite}
        onMoveToFolder={onMoveToFolder}
        onOpenMoveModal={onOpenMoveModal}
        onDelete={onDeleteItem}
        onDuplicate={onDuplicate}
        onOpenFolderInNewTab={onOpenFolderInNewTab}
        onNewDocInFolder={(folderId) => onNewDoc('未命名頁面', folderId)}
        onNewSubfolder={onNewSubfolder}
        onRenameFolder={onTriggerRenameFolder}
        onOpenMoveFolderModal={onOpenMoveFolderModal}
        onUpdateFolderAppearance={onUpdateFolderAppearance}
        onToggleFolderTreeExpand={onToggleFolderTreeExpand}
        onPublishFolder={onPublishFolder}
        onExportFolder={onExportFolder}
      />

      {/* 移動資料夾父層模態窗 (lazy chunk) */}
      {moveFolderTarget && (
        <Suspense fallback={null}>
          <MoveFolderModal
            isOpen={true}
            folder={moveFolderTarget}
            folders={workspaceMeta.value?.folders || []}
            onClose={onCloseMoveFolderModal}
            onConfirmMove={onMoveFolder}
          />
        </Suspense>
      )}

      {/* 刪除資料夾雙模式安全確認模態窗 (lazy chunk) */}
      {deleteFolderTarget && (
        <Suspense fallback={null}>
          <DeleteFolderConfirmModal
            isOpen={true}
            folder={deleteFolderTarget}
            folders={workspaceMeta.value?.folders || []}
            docMeta={workspaceMeta.value?.docMeta || {}}
            onClose={onCloseDeleteFolderModal}
            onConfirmDelete={onDeleteFolder}
          />
        </Suspense>
      )}

      {/* 移動文件模態窗 */}
      {moveDocModalState.value?.isOpen && (
        <MoveDocModal
          isOpen={true}
          docId={moveDocModalState.value.docId}
          docTitle={moveDocModalState.value.docTitle}
          sourceWorkspaceId={moveDocModalState.value.sourceWorkspaceId}
          currentFolderId={moveDocModalState.value.currentFolderId}
          onClose={() => (moveDocModalState.value = null)}
          onSuccess={onMoveDocSuccess}
        />
      )}

      {/* 站內到期提醒浮動橫幅 */}
      {!isSharedDocView.value && token.value && (
        <TaskReminderBanner onSelectDoc={(id) => onLoadDoc(id, true)} />
      )}
    </>
  );
}

export default WorkspaceShell;
