package handler

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

var validDocIDRegex = regexp.MustCompile(`^[a-zA-Z0-9\-_]+$`)

// ReorderFoldersRequest 定義同一父層資料夾原子批次重排的請求結構。
type ReorderFoldersRequest struct {
	ParentID         string   `json:"parentId"`
	OrderedFolderIDs []string `json:"orderedFolderIds"`
}

// normalizeFolderParentID 將父資料夾 ID 去除前後空白，並將 ""、"folder-root"、"root" 統一正規化為 ""（頂層）。
func normalizeFolderParentID(id string) string {
	return normalizeFolderID(id)
}

// isActiveRealFolder 判斷資料夾是否為未軟刪除且非系統保留偽資料夾的活躍真實資料夾。
func isActiveRealFolder(f model.Folder) bool {
	return f.ID != "" && f.ID != "folder-root" && f.Name != "根目錄" && f.DeletedAt == 0
}

// hasValidPositiveOrder 判斷排序值是否為合法有限正數。
func hasValidPositiveOrder(order float64) bool {
	return order > 0 && !math.IsNaN(order) && !math.IsInf(order, 0)
}

// sortFoldersStable 使用嚴格弱序穩定排序資料夾切片：
// 1. 兩筆皆 Order > 0：依 Order 升序（相等維持原相對順序）；
// 2. 僅其中一筆 Order > 0：已排序資料夾（Order > 0）排於前面，未指派（Order <= 0）排於後面；
// 3. 兩筆皆 Order <= 0：維持原始相對順序。
func sortFoldersStable(folders []model.Folder) {
	if len(folders) <= 1 {
		return
	}
	sort.SliceStable(folders, func(i, j int) bool {
		aValid := hasValidPositiveOrder(folders[i].Order)
		bValid := hasValidPositiveOrder(folders[j].Order)
		if aValid && bValid {
			return folders[i].Order < folders[j].Order
		}
		if aValid != bValid {
			return aValid
		}
		return false
	})
}

// nextFolderOrderLocked 計算指定父層下新增或移入資料夾的預設末尾順序：max(maxOrder, siblingCount) + 1。
func nextFolderOrderLocked(folders []model.Folder, parentID string, excludeFolderID string) float64 {
	targetParent := normalizeFolderParentID(parentID)
	var maxOrder float64
	siblingCount := 0
	for _, f := range folders {
		if !isActiveRealFolder(f) || f.ID == excludeFolderID {
			continue
		}
		if normalizeFolderParentID(f.ParentID) != targetParent {
			continue
		}
		siblingCount++
		if hasValidPositiveOrder(f.Order) && f.Order > maxOrder {
			maxOrder = f.Order
		}
	}
	base := maxOrder
	if float64(siblingCount) > base {
		base = float64(siblingCount)
	}
	return base + 1
}

func isReservedFolderID(id string) bool {
	switch strings.ToLower(id) {
	case "folder-root", "root", "all", "trash":
		return true
	default:
		return false
	}
}

func isValidReorderFolderID(id string) bool {
	return isSafeDocID(id) && !isReservedFolderID(id)
}

// ReorderDocs 批次重新排序指定資料夾或頂層底下的文件清單；
// 以 *string 區分未傳 parentFolderId（僅改順序）與明確傳 ""/"folder-root"/"root"（移回未分類），
// 並級聯更新子孫 SubDocs、graph.json 與 Cloudflare R2 新舊路徑物件。
func (h *DocHandler) ReorderDocs(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")

	var req struct {
		ParentFolderID *string  `json:"parentFolderId"`
		OrderedDocIDs  []string `json:"orderedDocIds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request payload"}`, http.StatusBadRequest)
		return
	}

	unlock := h.lockWorkspace(wsID)

	metaPath := h.getMetaPath(wsID)
	var meta model.WorkspaceMeta
	if err := storage.ReadJSON(metaPath, &meta); err != nil {
		unlock()
		http.Error(w, `{"error":"Workspace meta not found"}`, http.StatusNotFound)
		return
	}

	if meta.DocMeta == nil {
		meta.DocMeta = make(map[string]model.DocSummary)
	}

	hasParentFolder := req.ParentFolderID != nil
	targetFolderID := ""
	if hasParentFolder {
		targetFolderID = normalizeFolderID(*req.ParentFolderID)
		if targetFolderID != "" && !isValidActiveFolder(&meta, targetFolderID) {
			unlock()
			http.Error(w, `{"error":"Parent folder does not exist"}`, http.StatusBadRequest)
			return
		}
	}

	// 檢查 docID 格式並去重，防止路徑遍歷、跳號與重複 R2 上傳
	seenOrdered := make(map[string]bool, len(req.OrderedDocIDs))
	uniqueDocIDs := make([]string, 0, len(req.OrderedDocIDs))
	for _, docID := range req.OrderedDocIDs {
		if strings.Contains(docID, "/") || strings.Contains(docID, "\\") || strings.Contains(docID, "..") || !validDocIDRegex.MatchString(docID) {
			unlock()
			http.Error(w, `{"error":"Invalid document ID format"}`, http.StatusBadRequest)
			return
		}
		if !seenOrdered[docID] {
			seenOrdered[docID] = true
			uniqueDocIDs = append(uniqueDocIDs, docID)
		}
	}

	type r2DocSyncItem struct {
		doc           model.Document
		oldFolders    []string
		folderChanged bool
	}
	r2SyncOrder := make([]string, 0, len(uniqueDocIDs))
	r2SyncByID := make(map[string]*r2DocSyncItem, len(uniqueDocIDs))
	enqueueR2Sync := func(doc model.Document, folderChanged bool, oldFolders ...string) {
		if existing, ok := r2SyncByID[doc.ID]; ok {
			existing.doc = doc
			if folderChanged {
				existing.folderChanged = true
			}
			existing.oldFolders = append(existing.oldFolders, oldFolders...)
			return
		}
		r2SyncOrder = append(r2SyncOrder, doc.ID)
		r2SyncByID[doc.ID] = &r2DocSyncItem{
			doc:           doc,
			oldFolders:    append([]string(nil), oldFolders...),
			folderChanged: folderChanged,
		}
	}

	graphFolderUpdates := make(map[string]string)
	now := time.Now().UnixMilli()

	// 依照傳入的 ID 順序更新 Order 權重（1.0, 2.0, 3.0...）與 FolderID（若明確傳入 parentFolderId）
	for i, docID := range uniqueDocIDs {
		orderVal := float64(i + 1)
		summary, exists := meta.DocMeta[docID]
		if !exists {
			// docID 不存在於當前工作區的 DocMeta 中，絕對不觸碰磁碟檔案
			continue
		}

		oldSummaryFolder := summary.FolderID
		summaryOrderChanged := summary.Order != orderVal
		summary.Order = orderVal
		summaryFolderChanged := false
		if hasParentFolder && (summary.FolderID != targetFolderID || normalizeFolderID(summary.FolderID) != targetFolderID) {
			summary.FolderID = targetFolderID
			summary.UpdatedAt = now
			summaryFolderChanged = true
		}
		meta.DocMeta[docID] = summary

		// 僅在 Order 或 FolderID 實際改變時重寫磁碟與同步 R2，避免大型資料夾排序觸發無謂全量上傳
		docPath := h.getDocPath(wsID, docID)
		var doc model.Document
		docFolderChanged := false
		if err := storage.ReadJSON(docPath, &doc); err == nil {
			oldDocFolder := doc.FolderID
			docOrderChanged := doc.Order != orderVal
			if hasParentFolder && (doc.FolderID != targetFolderID || normalizeFolderID(doc.FolderID) != targetFolderID) {
				doc.FolderID = targetFolderID
				doc.UpdatedAt = now
				docFolderChanged = true
			}
			if docOrderChanged {
				doc.Order = orderVal
			}
			if docOrderChanged || summaryOrderChanged || docFolderChanged || summaryFolderChanged {
				_ = storage.WriteJSONAtomic(docPath, doc)
				enqueueR2Sync(doc, docFolderChanged || summaryFolderChanged, oldDocFolder, oldSummaryFolder)
			}
		}

		if hasParentFolder && (summaryFolderChanged || docFolderChanged) {
			graphFolderUpdates[docID] = targetFolderID

			// 級聯更新子孫 SubDocs 之 FolderID（跳過仍被其他活躍文件共享引用的 SubDoc）
			descendantIDs := h.collectDescendantSubDocIDs(wsID, docID, &meta, true)
			if len(descendantIDs) > 0 {
				excludedIDs := make(map[string]bool, len(descendantIDs)+1)
				excludedIDs[docID] = true
				for _, id := range descendantIDs {
					excludedIDs[id] = true
				}
				for _, subID := range descendantIDs {
					if otherRef, _ := h.isSubDocReferencedByOtherActiveDoc(wsID, subID, excludedIDs, &meta); otherRef {
						continue
					}
					oldSubSummaryFolder := ""
					if subSummary, ok := meta.DocMeta[subID]; ok {
						oldSubSummaryFolder = subSummary.FolderID
						if subSummary.FolderID != targetFolderID {
							subSummary.FolderID = targetFolderID
							subSummary.UpdatedAt = now
							meta.DocMeta[subID] = subSummary
						}
					}
					subPath := h.getDocPath(wsID, subID)
					var subDoc model.Document
					if storage.ReadJSON(subPath, &subDoc) == nil {
						oldSubFolder := subDoc.FolderID
						if subDoc.FolderID != targetFolderID || oldSubSummaryFolder != targetFolderID {
							subDoc.FolderID = targetFolderID
							subDoc.UpdatedAt = now
							_ = storage.WriteJSONAtomic(subPath, subDoc)
							enqueueR2Sync(subDoc, true, oldSubFolder, oldSubSummaryFolder)
						}
					}
					graphFolderUpdates[subID] = targetFolderID
				}
			}
		}
	}

	meta.UpdatedAt = now
	if err := storage.WriteJSONAtomic(metaPath, meta); err != nil {
		unlock()
		http.Error(w, `{"error":"Failed to save reordered metadata"}`, http.StatusInternalServerError)
		return
	}
	if len(graphFolderUpdates) > 0 {
		h.updateGraphNodesFolderLocked(wsID, graphFolderUpdates)
	}
	ownerEmail := ResolveWorkspaceOwnerEmail(h.DataDir, wsID)
	unlock()

	if h.R2Publisher != nil && ownerEmail != "" {
		r2Pub := h.R2Publisher
		for _, id := range r2SyncOrder {
			item := r2SyncByID[id]
			dispatchR2Job(h.R2Queue, "doc:"+wsID+":"+item.doc.ID, func(ctx context.Context) error {
				syncErr := r2Pub.SyncWorkspaceDoc(ctx, ownerEmail, wsID, item.doc.FolderID, item.doc.ID, item.doc)
				logR2SyncErr("SyncWorkspaceDoc", wsID, item.doc.ID, syncErr)
				if syncErr == nil && item.folderChanged {
					cands := append(append([]string(nil), item.oldFolders...), "root")
					deleteDocOldR2Keys(ctx, r2Pub, ownerEmail, wsID, item.doc.ID, item.doc.FolderID, false, cands...)
				}
				return syncErr
			})
		}
		dispatchWorkspaceMetaR2Sync(h.R2Queue, r2Pub, h.DataDir, wsID, ownerEmail)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"code": 0,
		"ok":   true,
	})
}

// ReorderFolders 在單一工作區寫鎖內原子批次重排指定父層下的資料夾順序，
// 賦予連續 1-based Order 並同步穩定排序 meta.Folders 切片後單次原子落盤；
// 嚴格保持鎖內零網路 I/O，所有 R2 同步於釋放寫鎖後背景派發。
func (h *DocHandler) ReorderFolders(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")
	if !isSafeDocID(wsID) {
		http.Error(w, `{"error":"Invalid workspace ID"}`, http.StatusBadRequest)
		return
	}

	// 雙重縱深權限防線：於無鎖狀態下查核成員資格並阻擋 viewer 與非成員，避免鎖重入死鎖
	if role, ok := r.Context().Value(WorkspaceRoleKey).(string); ok && role != "owner" && role != "editor" {
		http.Error(w, `{"error":"Forbidden: 您沒有重新排序資料夾的權限"}`, http.StatusForbidden)
		return
	}
	if userID := auth.GetUserID(r); userID != "" {
		wsRole, _, _ := GetWorkspaceUserRole(h.DataDir, userID, wsID)
		if wsRole != "owner" && wsRole != "editor" {
			http.Error(w, `{"error":"Forbidden: 您沒有重新排序資料夾的權限"}`, http.StatusForbidden)
			return
		}
	}

	var req ReorderFoldersRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if len(req.OrderedFolderIDs) == 0 {
		http.Error(w, `{"error":"orderedFolderIds cannot be empty"}`, http.StatusBadRequest)
		return
	}

	targetParent := normalizeFolderParentID(req.ParentID)
	if targetParent != "" && !isValidReorderFolderID(targetParent) {
		http.Error(w, `{"error":"Invalid parent folder ID"}`, http.StatusBadRequest)
		return
	}

	seen := make(map[string]bool, len(req.OrderedFolderIDs))
	for _, folderID := range req.OrderedFolderIDs {
		if !isValidReorderFolderID(folderID) {
			http.Error(w, `{"error":"Invalid folder ID format"}`, http.StatusBadRequest)
			return
		}
		if seen[folderID] {
			http.Error(w, `{"error":"Duplicate folder ID in orderedFolderIds"}`, http.StatusBadRequest)
			return
		}
		seen[folderID] = true
	}

	unlock := h.lockWorkspace(wsID)

	metaPath := h.getMetaPath(wsID)
	var meta model.WorkspaceMeta
	if err := storage.ReadJSON(metaPath, &meta); err != nil {
		unlock()
		http.Error(w, `{"error":"Failed to read workspace metadata"}`, http.StatusInternalServerError)
		return
	}

	if targetParent != "" && !isValidActiveFolder(&meta, targetParent) {
		unlock()
		http.Error(w, `{"error":"Parent folder does not exist"}`, http.StatusBadRequest)
		return
	}

	// 建立目標父層下的活躍真實資料夾索引表與既有順序快照
	siblingIdxByID := make(map[string]int)
	existingSiblings := make([]model.Folder, 0)
	for i, f := range meta.Folders {
		if !isActiveRealFolder(f) {
			continue
		}
		if normalizeFolderParentID(f.ParentID) == targetParent {
			siblingIdxByID[f.ID] = i
			existingSiblings = append(existingSiblings, f)
		}
	}

	// 核對每個傳入 ID 均屬於目標父層之活躍真實資料夾（杜絕跨父層／不存在／已軟刪除篡改）
	for _, folderID := range req.OrderedFolderIDs {
		if _, ok := siblingIdxByID[folderID]; !ok {
			unlock()
			http.Error(w, `{"error":"Folder does not exist in target parent level"}`, http.StatusBadRequest)
			return
		}
	}

	// 保留同層中未列於請求（例如併發新建）的活躍兄弟資料夾，按既有穩定順序追加至末尾
	sortFoldersStable(existingSiblings)
	finalSiblingIDs := make([]string, 0, len(existingSiblings))
	finalSiblingIDs = append(finalSiblingIDs, req.OrderedFolderIDs...)
	for _, sib := range existingSiblings {
		if !seen[sib.ID] {
			finalSiblingIDs = append(finalSiblingIDs, sib.ID)
		}
	}

	changedFolders := make([]model.Folder, 0, len(finalSiblingIDs))
	for idx, folderID := range finalSiblingIDs {
		mIdx := siblingIdxByID[folderID]
		nextOrder := float64(idx + 1)
		if meta.Folders[mIdx].Order != nextOrder {
			meta.Folders[mIdx].Order = nextOrder
			changedFolders = append(changedFolders, meta.Folders[mIdx])
		}
	}

	sortFoldersStable(meta.Folders)
	meta.UpdatedAt = time.Now().UnixMilli()
	if err := storage.WriteJSONAtomic(metaPath, &meta); err != nil {
		unlock()
		http.Error(w, `{"error":"Failed to save reordered folders"}`, http.StatusInternalServerError)
		return
	}

	cleanOrderedFolders := make([]model.Folder, 0, len(meta.Folders))
	for _, f := range meta.Folders {
		if isActiveRealFolder(f) {
			cleanOrderedFolders = append(cleanOrderedFolders, f)
		}
	}
	sortFoldersStable(cleanOrderedFolders)

	ownerEmail := ResolveWorkspaceOwnerEmail(h.DataDir, wsID)
	unlock()

	// 鎖外透過背景 Write-Behind 佇列同步已更新資料夾與工作區 Meta 至 Cloudflare R2
	if h.R2Publisher != nil && ownerEmail != "" {
		r2Pub := h.R2Publisher
		for _, folder := range changedFolders {
			folderCopy := folder
			dispatchR2Job(h.R2Queue, "folder:"+wsID+":"+folderCopy.ID, func(ctx context.Context) error {
				err := r2Pub.SyncWorkspaceFolder(ctx, ownerEmail, wsID, folderCopy.ID, folderCopy)
				logR2SyncErr("SyncWorkspaceFolder", wsID, folderCopy.ID, err)
				return err
			})
		}
		dispatchWorkspaceMetaR2Sync(h.R2Queue, r2Pub, h.DataDir, wsID, ownerEmail)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"folders": cleanOrderedFolders,
	})
}
