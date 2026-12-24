package handler

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

// SearchResultItem 單筆搜尋結果
type SearchResultItem struct {
	DocID     string `json:"docId"`
	Title     string `json:"title"`
	Snippet   string `json:"snippet"`
	MatchType string `json:"matchType"` // "title" | "content" | "tag"
}

func extractBlockSearchableContent(blk model.Block) string {
	content := blk.Content
	if blk.Type == "kanban" {
		if kbLines := extractKanbanTextLines(blk); len(kbLines) > 0 {
			content = strings.Join(kbLines, " ")
		}
	} else if blk.Type == "link" && blk.Meta != nil {
		parts := make([]string, 0, 3)
		if t, ok := blk.Meta["linkTitle"].(string); ok && strings.TrimSpace(t) != "" {
			parts = append(parts, strings.TrimSpace(t))
		}
		if d, ok := blk.Meta["linkDescription"].(string); ok && strings.TrimSpace(d) != "" {
			parts = append(parts, strings.TrimSpace(d))
		}
		if u, ok := blk.Meta["url"].(string); ok && strings.TrimSpace(u) != "" {
			parts = append(parts, strings.TrimSpace(u))
		} else if strings.TrimSpace(blk.Content) != "" {
			parts = append(parts, strings.TrimSpace(blk.Content))
		}
		if len(parts) > 0 {
			content = strings.Join(parts, " ")
		}
	}
	return content
}

// buildContentSearchSnippet 使用 O(N) strings.Index 取代雙層 rune 迴圈，並處理大小寫轉換 rune 數變化（如土耳其文 İ）防 Panic
func buildContentSearchSnippet(content, lowerQ string, queryRuneLen int) (string, bool) {
	if queryRuneLen <= 0 || content == "" {
		return "", false
	}
	lowerContent := strings.ToLower(content)
	byteIdx := strings.Index(lowerContent, lowerQ)
	if byteIdx < 0 {
		return "", false
	}

	matchPos := utf8.RuneCountInString(lowerContent[:byteIdx])
	runes := []rune(content)
	lowerRunes := []rune(lowerContent)

	snippetRunes := runes
	if len(lowerRunes) != len(runes) {
		snippetRunes = lowerRunes
	}
	start := matchPos - 30
	if start < 0 {
		start = 0
	}
	if start > len(snippetRunes) {
		start = len(snippetRunes)
	}
	end := matchPos + queryRuneLen + 50
	if end > len(snippetRunes) {
		end = len(snippetRunes)
	}
	if end < start {
		end = start
	}
	snippet := string(snippetRunes[start:end])
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < len(snippetRunes) {
		snippet = snippet + "..."
	}
	return snippet, true
}

// SearchDocs 在工作區所有活躍文檔中跨標題、區塊內容與標籤執行全文搜尋（>=3 runes 優先走 SQLite FTS5 trigram 索引）
func (h *DocHandler) SearchDocs(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")
	if !isSafeDocID(wsID) {
		writeErr(w, http.StatusBadRequest, "Invalid workspace ID")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		query = strings.TrimSpace(r.URL.Query().Get("query"))
	}

	if query == "" {
		writeOK(w, map[string]interface{}{
			"results": []SearchResultItem{},
		})
		return
	}

	userID := auth.GetUserID(r)
	var wsRole, userEmail string
	if userID != "" {
		wsRole, userEmail, _ = getWorkspaceUserRoleCached(h.DataDir, userID, wsID)
	}

	unlock := h.rLockWorkspace(wsID)
	defer unlock()

	cachedMeta, _ := readMetaCached(h.DataDir, wsID)
	var docMeta map[string]model.DocSummary
	if userID != "" {
		if wsRole == "owner" || wsRole == "editor" || wsRole == "viewer" {
			if cachedMeta != nil {
				docMeta = cachedMeta.meta.DocMeta
			}
		} else {
			var metaCopy model.WorkspaceMeta
			if cachedMeta != nil {
				metaCopy = cachedMeta.meta
			}
			filtered, allowed := FilterMetaForUser(h.DataDir, wsID, wsRole, userEmail, metaCopy)
			if !allowed {
				writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的搜尋權限")
				return
			}
			docMeta = filtered.DocMeta
		}
	} else if cachedMeta != nil {
		docMeta = cachedMeta.meta.DocMeta
	}

	lowerQ := strings.ToLower(query)
	queryRuneLen := utf8.RuneCountInString(lowerQ)
	var results []SearchResultItem
	matchedDocIDs := make(map[string]bool)

	// 1. 優先搜尋 Title（標題命中，全記憶體零拷貝掃描）
	for docID, summary := range docMeta {
		if summary.DeletedAt > 0 {
			continue
		}
		if strings.Contains(strings.ToLower(summary.Title), lowerQ) {
			matchedDocIDs[docID] = true
			snippet := summary.Excerpt
			if snippet == "" {
				snippet = summary.Title
			}
			results = append(results, SearchResultItem{
				DocID:     docID,
				Title:     summary.Title,
				Snippet:   snippet,
				MatchType: "title",
			})
		}
	}

	// 2. 次之搜尋 Tags（標籤命中，全記憶體零拷貝掃描）
	for docID, summary := range docMeta {
		if summary.DeletedAt > 0 || matchedDocIDs[docID] {
			continue
		}
		for _, tag := range summary.Tags {
			cleanTag := strings.TrimPrefix(tag, "#")
			if strings.Contains(strings.ToLower(cleanTag), lowerQ) {
				matchedDocIDs[docID] = true
				results = append(results, SearchResultItem{
					DocID:     docID,
					Title:     summary.Title,
					Snippet:   fmt.Sprintf("標籤命中: #%s", cleanTag),
					MatchType: "tag",
				})
				break
			}
		}
	}

	// 3. 搜尋 Blocks 內容（>= 3 runes 優先走 SQLite FTS5 trigram 索引縮小候選集，避免逐檔全盤掃描）
	var candidateIDs []string
	usedFTS := false
	if queryRuneLen >= 3 {
		if idx, err := storage.GetWorkspaceIndex(h.DataDir, wsID); err == nil {
			if ftsIDs, ok, ftsErr := idx.SearchDocsFTS(query, 500); ftsErr == nil && ok {
				usedFTS = true
				candidateIDs = make([]string, 0, len(ftsIDs))
				for _, docID := range ftsIDs {
					if summary, exists := docMeta[docID]; exists && summary.DeletedAt == 0 && !matchedDocIDs[docID] {
						candidateIDs = append(candidateIDs, docID)
					}
				}
			}
		}
	}
	if !usedFTS {
		candidateIDs = make([]string, 0, len(docMeta))
		for docID, summary := range docMeta {
			if summary.DeletedAt == 0 && !matchedDocIDs[docID] {
				candidateIDs = append(candidateIDs, docID)
			}
		}
	}

	for _, docID := range candidateIDs {
		summary, exists := docMeta[docID]
		if !exists || summary.DeletedAt > 0 || matchedDocIDs[docID] {
			continue
		}

		docPath := h.getDocPath(wsID, docID)
		var doc model.Document
		if err := storage.ReadJSON(docPath, &doc); err != nil || doc.DeletedAt > 0 {
			continue
		}

		for _, blk := range doc.Blocks {
			content := extractBlockSearchableContent(blk)
			if snippet, hit := buildContentSearchSnippet(content, lowerQ, queryRuneLen); hit {
				matchedDocIDs[docID] = true
				results = append(results, SearchResultItem{
					DocID:     docID,
					Title:     summary.Title,
					Snippet:   snippet,
					MatchType: "content",
				})
				break
			}
		}
	}

	if results == nil {
		results = []SearchResultItem{}
	}

	writeOK(w, map[string]interface{}{
		"results": results,
	})
}

// TagItem 標籤統計項目
type TagItem struct {
	Name   string   `json:"name"`
	Count  int      `json:"count"`
	DocIDs []string `json:"docIds"`
}

// GetTags 聚合工作區內所有活躍文檔的標籤、出現頻率與文檔關聯清單
func (h *DocHandler) GetTags(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")
	if !isSafeDocID(wsID) {
		http.Error(w, `{"error":"Invalid workspace ID"}`, http.StatusBadRequest)
		return
	}

	userID := auth.GetUserID(r)
	var wsRole, userEmail string
	if userID != "" {
		wsRole, userEmail, _ = getWorkspaceUserRoleCached(h.DataDir, userID, wsID)
	}

	unlock := h.rLockWorkspace(wsID)
	defer unlock()

	meta, _ := readMetaCopyCached(h.DataDir, wsID)

	if userID != "" {
		filtered, allowed := FilterMetaForUser(h.DataDir, wsID, wsRole, userEmail, meta)
		if !allowed {
			writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的標籤檢視權限")
			return
		}
		meta = filtered
	}

	tagMap := make(map[string][]string) // tag -> []docID

	for docID, summary := range meta.DocMeta {
		if summary.DeletedAt > 0 {
			continue
		}
		for _, tag := range summary.Tags {
			cleanTag := strings.TrimPrefix(strings.TrimSpace(tag), "#")
			if cleanTag == "" {
				continue
			}
			tagMap[cleanTag] = append(tagMap[cleanTag], docID)
		}
	}

	var tags []TagItem
	for name, docIDs := range tagMap {
		// 確保 docIDs 去重
		uniqueDocIDs := make([]string, 0, len(docIDs))
		seen := make(map[string]bool)
		for _, id := range docIDs {
			if !seen[id] {
				seen[id] = true
				uniqueDocIDs = append(uniqueDocIDs, id)
			}
		}

		tags = append(tags, TagItem{
			Name:   name,
			Count:  len(uniqueDocIDs),
			DocIDs: uniqueDocIDs,
		})
	}

	// 依出現次數降序，次數相同依標籤名稱升序
	sort.Slice(tags, func(i, j int) bool {
		if tags[i].Count != tags[j].Count {
			return tags[i].Count > tags[j].Count
		}
		return tags[i].Name < tags[j].Name
	})

	if tags == nil {
		tags = []TagItem{}
	}

	writeOK(w, map[string]interface{}{
		"tags": tags,
	})
}

type deleteWorkspaceTagR2SyncItem struct {
	doc        model.Document
	ownerEmail string
}

// DeleteWorkspaceTag 工作區級批次移除指定標籤：
// 清理所有活躍文件內文中的獨立 `#<tag>` 與 doc.Tags，原子落盤並同步 meta.json、graph.json 與 index.sqlite；
// 嚴格保持鎖內零網路 I/O，所有 R2 同步與插件鉤子於釋放工作區寫鎖後非同步派發。
func (h *DocHandler) DeleteWorkspaceTag(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")
	if !isSafeDocID(wsID) {
		http.Error(w, `{"error":"Invalid workspace ID"}`, http.StatusBadRequest)
		return
	}

	// 雙重縱深權限防線：阻擋 viewer 與無權限成員（無鎖狀態下查驗，避免鎖重入死鎖）
	if role, ok := r.Context().Value(WorkspaceRoleKey).(string); ok && role != "owner" && role != "editor" {
		http.Error(w, `{"error":"Forbidden: 您沒有刪除此工作區標籤的權限"}`, http.StatusForbidden)
		return
	}
	if userID := auth.GetUserID(r); userID != "" {
		wsRole, _, _ := GetWorkspaceUserRole(h.DataDir, userID, wsID)
		if wsRole != "owner" && wsRole != "editor" {
			http.Error(w, `{"error":"Forbidden: 您沒有刪除此工作區標籤的權限"}`, http.StatusForbidden)
			return
		}
	}

	var req struct {
		Tag string `json:"tag"`
	}
	if err := decodeJSON(w, r, 1<<20, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	cleanTag := normalizeInlineTag(req.Tag)
	if cleanTag == "" {
		writeErr(w, http.StatusBadRequest, "tag is required")
		return
	}

	unlock := h.lockWorkspace(wsID)

	var meta model.WorkspaceMeta
	_ = storage.ReadJSON(h.getMetaPath(wsID), &meta)

	candidateDocIDs := make([]string, 0)
	for docID, summary := range meta.DocMeta {
		if summary.DeletedAt > 0 || !isSafeDocID(docID) {
			continue
		}
		for _, tag := range summary.Tags {
			if normalizeInlineTag(tag) == cleanTag {
				candidateDocIDs = append(candidateDocIDs, docID)
				break
			}
		}
	}
	sort.Strings(candidateDocIDs)

	updatedDocIDs := make([]string, 0, len(candidateDocIDs))
	updatedDocs := make([]model.Document, 0, len(candidateDocIDs))
	failedDocIDs := make([]string, 0)
	postR2Jobs := make([]func(), 0)
	r2SyncDocs := make([]deleteWorkspaceTagR2SyncItem, 0, len(candidateDocIDs))
	metaDirty := false
	var wsOwnerEmail string

	if len(candidateDocIDs) > 0 {
		wsOwnerEmail = ResolveWorkspaceOwnerEmail(h.DataDir, wsID)
		nowMs := time.Now().UnixMilli()

		for _, docID := range candidateDocIDs {
			docPath := h.getDocPath(wsID, docID)
			var doc model.Document
			if err := storage.ReadJSON(docPath, &doc); err != nil || doc.DeletedAt > 0 {
				continue
			}

			prevBlocks := doc.Blocks
			nextBlocks, blocksChanged := removeInlineTagFromBlocks(doc.Blocks, cleanTag)

			tagsChanged := false
			filteredTags := make([]string, 0, len(doc.Tags))
			for _, t := range doc.Tags {
				norm := normalizeInlineTag(t)
				if norm == cleanTag {
					tagsChanged = true
					continue
				}
				if norm != "" {
					filteredTags = append(filteredTags, t)
				}
			}

			if !blocksChanged && !tagsChanged {
				// 磁碟文件本體已不含目標標籤但 meta.json 仍殘留：僅自癒同步 meta/graph/index，不偽造修改文件
				excerpt := populateDocDerivedFields(&doc)
				finalTags := make([]string, 0, len(doc.Tags))
				for _, t := range doc.Tags {
					if normalizeInlineTag(t) == cleanTag {
						continue
					}
					finalTags = append(finalTags, t)
				}
				doc.Tags = finalTags
				h.SyncMetaAndGraph(wsID, doc, excerpt)
				metaDirty = true
				continue
			}

			doc.Blocks = nextBlocks
			doc.Tags = filteredTags
			excerpt := populateDocDerivedFieldsWithPrevBlocks(&doc, prevBlocks)

			// 二次保證徹底過濾目標標籤（防止舊資料非內文標籤殘留）
			finalTags := make([]string, 0, len(doc.Tags))
			for _, t := range doc.Tags {
				if normalizeInlineTag(t) == cleanTag {
					continue
				}
				finalTags = append(finalTags, t)
			}
			doc.Tags = finalTags

			doc.UpdatedAt = nowMs
			doc.Revision++

			var pubJob func()
			if doc.IsPublic && doc.DeletedAt == 0 {
				var pubErr error
				pubJob, pubErr = h.stageLocalPublicDocLocked(wsID, &doc)
				if pubErr != nil {
					// 刪除標籤未更動 PublicSlug，公開靜態頁同步異常僅記 Warning 並略過公開頁 R2，不阻斷主文件落盤
					log.Printf("[DeleteWorkspaceTag Warning] stageLocalPublicDocLocked ws=%s doc=%s err=%v", wsID, docID, pubErr)
					pubJob = nil
				}
			}

			if err := storage.WriteJSONAtomic(docPath, doc); err != nil {
				log.Printf("[DeleteWorkspaceTag Error] WriteJSONAtomic ws=%s doc=%s err=%v", wsID, docID, err)
				failedDocIDs = append(failedDocIDs, docID)
				continue
			}

			if pubJob != nil {
				postR2Jobs = append(postR2Jobs, pubJob)
			}
			h.SyncMetaAndGraph(wsID, doc, excerpt)

			updatedDocIDs = append(updatedDocIDs, docID)
			updatedDocs = append(updatedDocs, doc)
			syncOwner := wsOwnerEmail
			if syncOwner == "" {
				syncOwner = doc.OwnerEmail
			}
			r2SyncDocs = append(r2SyncDocs, deleteWorkspaceTagR2SyncItem{
				doc:        cloneDocumentForHook(doc),
				ownerEmail: syncOwner,
			})
		}
	}

	unlock()

	// 鎖外非同步通知插件存檔鉤子（深拷貝防併發競態，具 recover 防護不影響主回應）
	if HasPluginDocSavedHooks() && len(r2SyncDocs) > 0 {
		hookSnaps := make([]model.Document, len(r2SyncDocs))
		for i, item := range r2SyncDocs {
			hookSnaps[i] = cloneDocumentForHook(item.doc)
		}
		go func(targetWsID string, snaps []model.Document) {
			for _, snap := range snaps {
				func(s model.Document) {
					defer func() {
						if rec := recover(); rec != nil {
							log.Printf("[DeleteWorkspaceTag PluginHook Panic] ws=%s doc=%s recovered: %v", targetWsID, s.ID, rec)
						}
					}()
					NotifyPluginDocSaved(targetWsID, s)
				}(snap)
			}
		}(wsID, hookSnaps)
	}

	// 釋放工作區寫鎖後再派發所有 R2 同步任務（鎖內零網路 I/O）
	for _, job := range postR2Jobs {
		job()
	}
	if h.R2Publisher != nil {
		r2Pub := h.R2Publisher
		for _, item := range r2SyncDocs {
			dispatchDocR2Sync(h.R2Queue, r2Pub, item.ownerEmail, wsID, item.doc)
		}
		if (len(updatedDocIDs) > 0 || metaDirty) && wsOwnerEmail != "" {
			dispatchWorkspaceMetaR2Sync(h.R2Queue, r2Pub, h.DataDir, wsID, wsOwnerEmail)
		}
	}

	if len(failedDocIDs) > 0 {
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"code":  http.StatusInternalServerError,
			"error": fmt.Sprintf("刪除標籤時有 %d 篇文件落盤失敗，請稍後重試", len(failedDocIDs)),
			"data": map[string]interface{}{
				"tag":           cleanTag,
				"updatedDocIds": updatedDocIDs,
				"failedDocIds":  failedDocIDs,
				"removedCount":  len(updatedDocIDs),
			},
		})
		return
	}

	writeOK(w, map[string]interface{}{
		"tag":           cleanTag,
		"updatedDocIds": updatedDocIDs,
		"updatedDocs":   updatedDocs,
		"removedCount":  len(updatedDocIDs),
	})
}
