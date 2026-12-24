package handler

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/publish"
	"nraft.do/backend/internal/storage"
)

// docSummaryFromDocument 將完整文件統一映射為工作區 Meta 索引摘要，消除跨 Handler 重複欄位對照
func docSummaryFromDocument(doc *model.Document, excerpt string) model.DocSummary {
	if doc == nil {
		return model.DocSummary{}
	}
	return model.DocSummary{
		ID:                doc.ID,
		FolderID:          doc.FolderID,
		Title:             doc.Title,
		OwnerEmail:        doc.OwnerEmail,
		Collaborators:     doc.Collaborators,
		CollaborationMode: doc.CollaborationMode,
		CreatedAt:         doc.CreatedAt,
		UpdatedAt:         doc.UpdatedAt,
		IsPublic:          doc.IsPublic,
		PublicSlug:        doc.PublicSlug,
		PublicURL:         doc.PublicURL,
		Excerpt:           excerpt,
		Tags:              doc.Tags,
		CoverImage:        doc.CoverImage,
		CoverURL:          doc.CoverURL,
		Icon:              doc.Icon,
		PageStyle:         doc.PageStyle,
		DocBg:             doc.DocBg,
		DocCardBg:         doc.DocCardBg,
		DocTextColor:      doc.DocTextColor,
		DocFont:           doc.DocFont,
		DividerStyle:      doc.DividerStyle,
		ThemePreset:       doc.ThemePreset,
		FullWidth:         doc.FullWidth,
		Order:             doc.Order,
		DeletedAt:         doc.DeletedAt,
		IsTask:            doc.IsTask,
		TaskChecked:       doc.TaskChecked,
		TaskCanceled:      doc.TaskCanceled,
		TaskCategory:      doc.TaskCategory,
		TaskSchedule:      doc.TaskSchedule,
		TaskDueDate:       doc.TaskDueDate,
		TaskReminder:      doc.TaskReminder,
		TaskFlag:          doc.TaskFlag,
		ParentDocID:       doc.ParentDocID,
		IsSubDoc:          doc.IsSubDoc,
		Revision:          doc.Revision,
		DailyDate:         doc.DailyDate,
		TaskStatus:        doc.TaskStatus,
		TaskScheduledISO:  doc.TaskScheduledISO,
		TaskDueISO:        doc.TaskDueISO,
	}
}

// mergeExistingDocFields 將磁碟既有文件的受保護權限、公開連結、子頁結構與時間順序欄位安全併入更新目標
func mergeExistingDocFields(dst, existing *model.Document, isSingleDocCollab bool) {
	if dst == nil || existing == nil {
		return
	}
	if isSingleDocCollab {
		// 單篇外部協作者 / link_edit 不得竄改文件的擁有者、協作者名單、權限模式、公開設定或歸屬結構
		dst.OwnerEmail = existing.OwnerEmail
		dst.Collaborators = existing.Collaborators
		dst.CollaborationMode = existing.CollaborationMode
		dst.PublicSlug = existing.PublicSlug
		dst.PublicURL = existing.PublicURL
		dst.IsPublic = existing.IsPublic
		dst.IsSubDoc = existing.IsSubDoc
		dst.ParentDocID = existing.ParentDocID
		dst.DeletedAt = existing.DeletedAt
	} else {
		if strings.TrimSpace(dst.PublicSlug) == "" && existing.PublicSlug != "" {
			dst.PublicSlug = existing.PublicSlug
			dst.PublicURL = existing.PublicURL
			if !dst.IsPublic {
				dst.IsPublic = existing.IsPublic
			}
		} else if !dst.IsPublic && existing.IsPublic {
			// 既有已公開文件在一般存檔與離線同步時維持公開（取消公開須走明確 Unpublish API）
			dst.IsPublic = true
		}
		if dst.OwnerEmail == "" && existing.OwnerEmail != "" {
			dst.OwnerEmail = existing.OwnerEmail
		}
		if dst.Collaborators == nil && len(existing.Collaborators) > 0 {
			dst.Collaborators = existing.Collaborators
		}
		if dst.CollaborationMode == "" && existing.CollaborationMode != "" {
			dst.CollaborationMode = existing.CollaborationMode
		}
		if !dst.IsSubDoc && existing.IsSubDoc {
			dst.IsSubDoc = existing.IsSubDoc
		}
		if dst.ParentDocID == "" && existing.ParentDocID != "" {
			dst.ParentDocID = existing.ParentDocID
		}
		if dst.DeletedAt == 0 && existing.DeletedAt != 0 {
			dst.DeletedAt = existing.DeletedAt
		}
	}
	if dst.CreatedAt == 0 && existing.CreatedAt != 0 {
		dst.CreatedAt = existing.CreatedAt
	}
	if dst.Order == 0 && existing.Order != 0 {
		dst.Order = existing.Order
	}
}

// dispatchDocR2Sync 統一在工作區鎖外分派單篇文件至 R2 同步，並視需要清理舊資料夾殘留物件
func dispatchDocR2Sync(
	q *storage.WriteBehindQueue,
	r2Pub *publish.R2Publisher,
	ownerEmail, wsID string,
	doc model.Document,
	oldFolders ...string,
) {
	if r2Pub == nil || strings.TrimSpace(ownerEmail) == "" || strings.TrimSpace(wsID) == "" || strings.TrimSpace(doc.ID) == "" {
		return
	}
	docSnap := doc
	var cleanOlds []string
	if len(oldFolders) > 0 {
		cleanOlds = append([]string(nil), oldFolders...)
	}
	dispatchR2Job(q, "doc:"+wsID+":"+docSnap.ID, func(ctx context.Context) error {
		syncErr := r2Pub.SyncWorkspaceDoc(ctx, ownerEmail, wsID, docSnap.FolderID, docSnap.ID, docSnap)
		logR2SyncErr("SyncWorkspaceDoc", wsID, docSnap.ID, syncErr)
		if syncErr == nil && len(cleanOlds) > 0 {
			deleteDocOldR2Keys(ctx, r2Pub, ownerEmail, wsID, docSnap.ID, docSnap.FolderID, false, cleanOlds...)
		}
		return syncErr
	})
}

// resolveWorkspaceAlias 統一解析 "default" / "ws-default" / 空工作區別名為指定使用者的主工作區 ID
func resolveWorkspaceAlias(dataDir, wsID, userID string) string {
	trimmed := strings.TrimSpace(wsID)
	if trimmed == "" || trimmed == "default" || trimmed == "ws-default" {
		if strings.TrimSpace(userID) != "" {
			if u, _ := ResolveUserByID(dataDir, userID); u != nil && len(u.Workspaces) > 0 {
				return strings.TrimSpace(u.Workspaces[0])
			}
		}
	}
	return trimmed
}

// ==================== 全域工作區目錄與文件位置輕量快取索引 ====================

type wsDocsDirState struct {
	modNano int64
	size    int64
	docs    map[string]struct{}
}

type dataDirLocationIndex struct {
	mu           sync.RWMutex
	wsDirModNano int64
	wsDirSize    int64
	wsDirValid   bool
	wsList       []string // 已排序之安全工作區 ID 列表

	// docID -> set of wsID
	byDocID map[string]map[string]struct{}
	// wsID -> docs 目錄 stat 狀態與已知 docID 集合
	wsDocs       map[string]*wsDocsDirState
	bootstrapped bool
}

var globalLocationIndexes sync.Map // cleanDataDir -> *dataDirLocationIndex

func getLocationIndex(dataDir string) *dataDirLocationIndex {
	key := filepath.Clean(dataDir)
	if v, ok := globalLocationIndexes.Load(key); ok {
		return v.(*dataDirLocationIndex)
	}
	idx := &dataDirLocationIndex{
		byDocID: make(map[string]map[string]struct{}),
		wsDocs:  make(map[string]*wsDocsDirState),
	}
	actual, _ := globalLocationIndexes.LoadOrStore(key, idx)
	return actual.(*dataDirLocationIndex)
}

// listWorkspaceIDsCached 以單次 os.Stat 驗證快取列舉 dataDir/workspaces 下所有安全工作區 ID（免除重複 os.ReadDir）
func listWorkspaceIDsCached(dataDir string) []string {
	idx := getLocationIndex(dataDir)
	wsBaseDir := filepath.Join(dataDir, "workspaces")
	fi, err := os.Stat(wsBaseDir)
	if err != nil {
		idx.mu.Lock()
		idx.wsDirValid = false
		idx.wsList = nil
		idx.mu.Unlock()
		return nil
	}
	modNano := fi.ModTime().UnixNano()
	sz := fi.Size()

	idx.mu.RLock()
	if idx.wsDirValid && idx.wsDirModNano == modNano && idx.wsDirSize == sz {
		out := idx.wsList
		idx.mu.RUnlock()
		return out
	}
	idx.mu.RUnlock()

	entries, readErr := os.ReadDir(wsBaseDir)
	if readErr != nil {
		return nil
	}
	list := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && isSafeDocID(entry.Name()) {
			list = append(list, entry.Name())
		}
	}
	sort.Strings(list)

	idx.mu.Lock()
	idx.wsDirModNano = modNano
	idx.wsDirSize = sz
	idx.wsDirValid = true
	idx.wsList = list
	idx.mu.Unlock()
	return list
}

func invalidateWorkspaceDirCache(dataDir string) {
	idx := getLocationIndex(dataDir)
	idx.mu.Lock()
	idx.wsDirValid = false
	idx.mu.Unlock()
}

// registerDocLocation 在新增或搬移文件落盤後即時寫入位置索引，讓熱路徑直接命中
func registerDocLocation(dataDir, wsID, docID string) {
	if dataDir == "" || !isSafeDocID(wsID) || !isSafeDocID(docID) {
		return
	}
	idx := getLocationIndex(dataDir)
	docsDir := filepath.Join(dataDir, "workspaces", wsID, "docs")
	fi, statErr := os.Stat(docsDir)

	idx.mu.Lock()
	defer idx.mu.Unlock()

	wsSet := idx.byDocID[docID]
	if wsSet == nil {
		wsSet = make(map[string]struct{}, 1)
		idx.byDocID[docID] = wsSet
	}
	wsSet[wsID] = struct{}{}

	st := idx.wsDocs[wsID]
	if st != nil {
		if st.docs == nil {
			st.docs = make(map[string]struct{})
		}
		st.docs[docID] = struct{}{}
		if statErr == nil {
			st.modNano = fi.ModTime().UnixNano()
			st.size = fi.Size()
		}
	}
}

// unregisterDocLocation 在永久清除或搬出文件時移除位置索引記錄
func unregisterDocLocation(dataDir, wsID, docID string) {
	if dataDir == "" || wsID == "" || docID == "" {
		return
	}
	idx := getLocationIndex(dataDir)
	docsDir := filepath.Join(dataDir, "workspaces", wsID, "docs")
	fi, statErr := os.Stat(docsDir)

	idx.mu.Lock()
	defer idx.mu.Unlock()

	if wsSet, ok := idx.byDocID[docID]; ok {
		delete(wsSet, wsID)
		if len(wsSet) == 0 {
			delete(idx.byDocID, docID)
		}
	}
	if st := idx.wsDocs[wsID]; st != nil {
		delete(st.docs, docID)
		if statErr == nil {
			st.modNano = fi.ModTime().UnixNano()
			st.size = fi.Size()
		}
	}
}

// unregisterWorkspaceLocation 在工作區刪除時清除該工作區所有文件位置快取
func unregisterWorkspaceLocation(dataDir, wsID string) {
	if dataDir == "" || wsID == "" {
		return
	}
	idx := getLocationIndex(dataDir)
	idx.mu.Lock()
	defer idx.mu.Unlock()

	idx.wsDirValid = false
	if st, ok := idx.wsDocs[wsID]; ok {
		for docID := range st.docs {
			if wsSet, exists := idx.byDocID[docID]; exists {
				delete(wsSet, wsID)
				if len(wsSet) == 0 {
					delete(idx.byDocID, docID)
				}
			}
		}
		delete(idx.wsDocs, wsID)
	}
	// 防禦性清理任何未登記於 wsDocs 的殘留引用
	for docID, wsSet := range idx.byDocID {
		delete(wsSet, wsID)
		if len(wsSet) == 0 {
			delete(idx.byDocID, docID)
		}
	}
}

// syncWorkspaceDocsDirLocked 依 docs/ 目錄 stat 檢查差異並增量更新該工作區於索引中的檔名集合（零 JSON 解析）
func (idx *dataDirLocationIndex) syncWorkspaceDocsDirLocked(dataDir, wsID string) {
	docsDir := filepath.Join(dataDir, "workspaces", wsID, "docs")
	fi, err := os.Stat(docsDir)
	if err != nil {
		if old, ok := idx.wsDocs[wsID]; ok {
			for docID := range old.docs {
				if wsSet := idx.byDocID[docID]; wsSet != nil {
					delete(wsSet, wsID)
					if len(wsSet) == 0 {
						delete(idx.byDocID, docID)
					}
				}
			}
			delete(idx.wsDocs, wsID)
		}
		return
	}
	modNano := fi.ModTime().UnixNano()
	sz := fi.Size()
	if cur, ok := idx.wsDocs[wsID]; ok && cur.modNano == modNano && cur.size == sz {
		return
	}

	entries, readErr := os.ReadDir(docsDir)
	if readErr != nil {
		return
	}

	newDocs := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		dID := strings.TrimSuffix(e.Name(), ".json")
		if !isSafeDocID(dID) {
			continue
		}
		newDocs[dID] = struct{}{}
	}

	if old, ok := idx.wsDocs[wsID]; ok {
		for oldDocID := range old.docs {
			if _, still := newDocs[oldDocID]; !still {
				if wsSet := idx.byDocID[oldDocID]; wsSet != nil {
					delete(wsSet, wsID)
					if len(wsSet) == 0 {
						delete(idx.byDocID, oldDocID)
					}
				}
			}
		}
	}

	for dID := range newDocs {
		wsSet := idx.byDocID[dID]
		if wsSet == nil {
			wsSet = make(map[string]struct{}, 1)
			idx.byDocID[dID] = wsSet
		}
		wsSet[wsID] = struct{}{}
	}

	idx.wsDocs[wsID] = &wsDocsDirState{
		modNano: modNano,
		size:    sz,
		docs:    newDocs,
	}
}

// lookupDocCandidateWorkspaces 回傳所有包含 docID 的候選工作區 ID（熱路徑零磁碟掃描，Miss 或目錄變更時自動同步補齊）
func lookupDocCandidateWorkspaces(dataDir, docID string) []string {
	idx := getLocationIndex(dataDir)

	// 1. 快路徑：已建置索引且 workspaces 頂層目錄未變，直接檢查記憶體快取
	wsBaseDir := filepath.Join(dataDir, "workspaces")
	fi, statErr := os.Stat(wsBaseDir)
	if statErr != nil {
		return nil
	}
	wsModNano := fi.ModTime().UnixNano()
	wsSize := fi.Size()

	idx.mu.RLock()
	if idx.bootstrapped && idx.wsDirValid && idx.wsDirModNano == wsModNano && idx.wsDirSize == wsSize {
		if wsSet, ok := idx.byDocID[docID]; ok && len(wsSet) > 0 {
			cands := make([]string, 0, len(wsSet))
			for w := range wsSet {
				cands = append(cands, w)
			}
			idx.mu.RUnlock()
			sort.Strings(cands)
			return cands
		}
	}
	idx.mu.RUnlock()

	// 2. 增量同步工作區清單與各 docs 目錄 stat（僅對 mtime 變動的工作區執行 ReadDir，不讀 JSON）
	wsList := listWorkspaceIDsCached(dataDir)
	activeSet := make(map[string]struct{}, len(wsList))
	for _, w := range wsList {
		activeSet[w] = struct{}{}
	}

	idx.mu.Lock()
	for cachedWs := range idx.wsDocs {
		if _, alive := activeSet[cachedWs]; !alive {
			if old := idx.wsDocs[cachedWs]; old != nil {
				for dID := range old.docs {
					if wsSet := idx.byDocID[dID]; wsSet != nil {
						delete(wsSet, cachedWs)
						if len(wsSet) == 0 {
							delete(idx.byDocID, dID)
						}
					}
				}
			}
			delete(idx.wsDocs, cachedWs)
		}
	}
	for _, wsID := range wsList {
		idx.syncWorkspaceDocsDirLocked(dataDir, wsID)
	}
	idx.bootstrapped = true

	var cands []string
	if wsSet, ok := idx.byDocID[docID]; ok && len(wsSet) > 0 {
		cands = make([]string, 0, len(wsSet))
		for w := range wsSet {
			cands = append(cands, w)
		}
	}
	idx.mu.Unlock()

	sort.Strings(cands)
	return cands
}
