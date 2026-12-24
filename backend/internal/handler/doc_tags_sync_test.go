package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

func TestExtractInlineTagsFromBlocks_RulesAndExclusions(t *testing.T) {
	blocks := []model.Block{
		{
			ID:      "b1",
			Type:    "paragraph",
			Content: "#可愛 這是測試 #dev_ops #release-2026 #cafe #add",
		},
		{
			ID:      "b2",
			Type:    "paragraph",
			Content: "連結 https://example.com/page#anchor 不該被算作標籤，# 標題也不該算，色碼 #ffffff #fff #ef4444 #1d4ed8 與純數字 #123 也不該算",
		},
		{
			ID:      "b3",
			Type:    "paragraph",
			Content: "第二行再出現 #可愛 應去重",
		},
	}

	got := extractInlineTagsFromBlocks(blocks)
	want := map[string]bool{
		"可愛":           true,
		"dev_ops":      true,
		"release-2026": true,
		"cafe":         true,
		"add":          true,
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("extractInlineTagsFromBlocks 結果不符:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestSaveDoc_DeletingLastInlineTagClearsDocMetaAndTagsIndex(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	wsID := "ws-tag-delete-sync"

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Get("/tags", docH.GetTags)
	})

	// 1. 建立含內文 #可愛 的文件
	initialDoc := model.Document{
		ID:     "doc-cute",
		Title:  "測試筆記",
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "今天很 #可愛"}},
	}
	body1, _ := json.Marshal(initialDoc)
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-cute", bytes.NewReader(body1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("建立初始文件失敗: %d %s", rec1.Code, rec1.Body.String())
	}

	// 確認初始狀態 doc 與 GET /tags 都含 可愛
	recTagsBefore := httptest.NewRecorder()
	r.ServeHTTP(recTagsBefore, httptest.NewRequest("GET", "/api/v1/workspaces/"+wsID+"/tags", nil))
	if !bytes.Contains(recTagsBefore.Body.Bytes(), []byte(`"可愛"`)) {
		t.Fatalf("預期初始 GET /tags 包含 可愛，實際: %s", recTagsBefore.Body.String())
	}

	// 2. 從正文刪除最後一個 #可愛，即使請求仍帶著舊 Tags: ["可愛"]，後端也必須精準剔除
	stalePayload := model.Document{
		ID:     "doc-cute",
		Title:  "測試筆記",
		Tags:   []string{"可愛"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "今天很開心"}},
	}
	body2, _ := json.Marshal(stalePayload)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-cute", bytes.NewReader(body2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("更新刪除標籤文件失敗: %d %s", rec2.Code, rec2.Body.String())
	}

	var saveResp struct {
		Code int            `json:"code"`
		Data model.Document `json:"data"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &saveResp); err != nil {
		t.Fatalf("解析回應失敗: %v", err)
	}
	if len(saveResp.Data.Tags) != 0 {
		t.Fatalf("刪除內文最後一個 #可愛 後回應 doc.Tags 應為空，實際: %#v", saveResp.Data.Tags)
	}

	// 檢查磁碟 doc.json 與 meta.json
	var persistedDoc model.Document
	if err := storage.ReadJSON(docH.getDocPath(wsID, "doc-cute"), &persistedDoc); err != nil {
		t.Fatalf("讀取持久化 doc.json 失敗: %v", err)
	}
	if len(persistedDoc.Tags) != 0 {
		t.Fatalf("持久化 doc.json Tags 應為空，實際: %#v", persistedDoc.Tags)
	}

	var persistedMeta model.WorkspaceMeta
	if err := storage.ReadJSON(docH.getMetaPath(wsID), &persistedMeta); err != nil {
		t.Fatalf("讀取持久化 meta.json 失敗: %v", err)
	}
	if len(persistedMeta.DocMeta["doc-cute"].Tags) != 0 {
		t.Fatalf("持久化 meta.DocMeta[doc-cute].Tags 應為空，實際: %#v", persistedMeta.DocMeta["doc-cute"].Tags)
	}

	// 檢查 GET /tags 徹底清空
	recTagsAfter := httptest.NewRecorder()
	r.ServeHTTP(recTagsAfter, httptest.NewRequest("GET", "/api/v1/workspaces/"+wsID+"/tags", nil))
	var tagsResp struct {
		Code int `json:"code"`
		Data struct {
			Tags []TagItem `json:"tags"`
		} `json:"data"`
	}
	_ = json.Unmarshal(recTagsAfter.Body.Bytes(), &tagsResp)
	if len(tagsResp.Data.Tags) != 0 {
		t.Fatalf("刪除最後一個 #可愛 後 GET /tags 應為空，實際: %#v", tagsResp.Data.Tags)
	}
}

func TestSaveDoc_HealsLegacyStaleTagsAndPreservesManualAPITags(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	wsID := "ws-tag-legacy-and-manual"

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Get("/tags", docH.GetTags)
	})

	// 場景 A：歷史殘留檔（磁碟上 Blocks 已無 #可愛，但 Tags 與 meta 殘留 ["可愛"]）
	legacyDoc := model.Document{
		ID:          "doc-legacy",
		WorkspaceID: wsID,
		Title:       "歷史殘留檔",
		Tags:        []string{"可愛"},
		Blocks:      []model.Block{{ID: "b1", Type: "paragraph", Content: "正文早就不含標籤"}},
	}
	if err := storage.WriteJSONAtomic(docH.getDocPath(wsID, legacyDoc.ID), legacyDoc); err != nil {
		t.Fatalf("寫入歷史測試檔失敗: %v", err)
	}
	docH.SyncMetaAndGraph(wsID, legacyDoc, "正文早就不含標籤")

	// 前端重新編輯並明確送出空 Tags: [] -> 必須自癒徹底清空，不得回補 existingDoc.Tags
	healPayload := model.Document{
		ID:     "doc-legacy",
		Title:  "歷史殘留檔",
		Tags:   []string{},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "正文微調一次"}},
	}
	healBytes, _ := json.Marshal(healPayload)
	recHeal := httptest.NewRecorder()
	r.ServeHTTP(recHeal, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-legacy", bytes.NewReader(healBytes)))
	if recHeal.Code != http.StatusOK {
		t.Fatalf("歷史殘留檔存檔失敗: %d %s", recHeal.Code, recHeal.Body.String())
	}
	var healedDoc model.Document
	_ = storage.ReadJSON(docH.getDocPath(wsID, "doc-legacy"), &healedDoc)
	if len(healedDoc.Tags) != 0 {
		t.Fatalf("歷史殘留檔重新儲存後應清空 Tags，實際: %#v", healedDoc.Tags)
	}
	var healedMeta model.WorkspaceMeta
	_ = storage.ReadJSON(docH.getMetaPath(wsID), &healedMeta)
	if len(healedMeta.DocMeta["doc-legacy"].Tags) != 0 {
		t.Fatalf("歷史殘留檔重新儲存後 meta Tags 應清空，實際: %#v", healedMeta.DocMeta["doc-legacy"].Tags)
	}

	// 場景 B：API 純手動 Tags: ["go"]（前後內文皆無 #go）-> 更新後必須保留 "go"
	manualDoc := model.Document{
		ID:     "doc-manual",
		Title:  "純 API 標籤筆記",
		Tags:   []string{"go"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "正文不含井字號，再加一個 #可愛"}},
	}
	bManual1, _ := json.Marshal(manualDoc)
	recM1 := httptest.NewRecorder()
	r.ServeHTTP(recM1, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-manual", bytes.NewReader(bManual1)))
	if recM1.Code != http.StatusOK {
		t.Fatalf("建立混合標籤檔失敗: %d", recM1.Code)
	}

	// 刪掉內文 #可愛，請求仍帶著 ["go", "可愛"] -> 應剔除 "可愛"，完整保留 "go"
	manualDocUpdate := model.Document{
		ID:     "doc-manual",
		Title:  "純 API 標籤筆記",
		Tags:   []string{"go", "可愛"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "正文不含井字號"}},
	}
	bManual2, _ := json.Marshal(manualDocUpdate)
	recM2 := httptest.NewRecorder()
	r.ServeHTTP(recM2, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-manual", bytes.NewReader(bManual2)))
	if recM2.Code != http.StatusOK {
		t.Fatalf("更新混合標籤檔失敗: %d", recM2.Code)
	}
	var persistedManual model.Document
	_ = storage.ReadJSON(docH.getDocPath(wsID, "doc-manual"), &persistedManual)
	if !reflect.DeepEqual(persistedManual.Tags, []string{"go"}) {
		t.Fatalf("預期剔除已刪內文標籤 #可愛 並保留 API 手動標籤 go，實際: %#v", persistedManual.Tags)
	}
}

func TestSavePublicSharedDoc_DeletingInlineTagClearsTagsAndIndex(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	wsID := "ws-public-tag-sync"

	r := chi.NewRouter()
	r.Put("/api/v1/public/docs/{id}", docH.SavePublicSharedDoc)
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Get("/tags", docH.GetTags)
	})

	doc := model.Document{
		ID:                "doc-pub-tag",
		Title:             "公開協作標籤測試",
		IsPublic:          true,
		CollaborationMode: "link_edit",
		Blocks:            []model.Block{{ID: "b1", Type: "paragraph", Content: "公開內容 #可愛"}},
	}
	b1, _ := json.Marshal(doc)
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-pub-tag", bytes.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("建立公開文件失敗: %d", rec1.Code)
	}

	// 公開協作端點刪掉內文 #可愛（即使仍附帶舊 Tags: ["可愛"]）
	pubUpdate := model.Document{
		ID:     "doc-pub-tag",
		Title:  "公開協作標籤測試",
		Tags:   []string{"可愛"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "公開內容已移除標籤"}},
	}
	b2, _ := json.Marshal(pubUpdate)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest("PUT", "/api/v1/public/docs/doc-pub-tag", bytes.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("SavePublicSharedDoc 失敗: %d %s", rec2.Code, rec2.Body.String())
	}

	var persisted model.Document
	_ = storage.ReadJSON(docH.getDocPath(wsID, "doc-pub-tag"), &persisted)
	if len(persisted.Tags) != 0 {
		t.Fatalf("SavePublicSharedDoc 刪除內文 #可愛 後 doc.Tags 應為空，實際: %#v", persisted.Tags)
	}

	recTags := httptest.NewRecorder()
	r.ServeHTTP(recTags, httptest.NewRequest("GET", "/api/v1/workspaces/"+wsID+"/tags", nil))
	if bytes.Contains(recTags.Body.Bytes(), []byte(`"可愛"`)) {
		t.Fatalf("SavePublicSharedDoc 刪除 #可愛 後 GET /tags 不應殘留: %s", recTags.Body.String())
	}
}

func TestSyncDocWithConflictCheck_DeletingInlineTagSyncsAndPreservesManualTags(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	syncH := &SyncHandler{DataDir: tempDir, DocHandler: docH}
	wsID := "ws-offline-tag-sync"

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Post("/sync", syncH.SyncDocWithConflictCheck)
		ws.Get("/tags", docH.GetTags)
	})

	// 1. 建立含手動 tag "manual" 與內文 "#可愛" 的伺服器文件
	initDoc := model.Document{
		ID:     "doc-sync-tag",
		Title:  "離線同步測試",
		Tags:   []string{"manual"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "初版 #可愛"}},
	}
	b1, _ := json.Marshal(initDoc)
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-sync-tag", bytes.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("建立初始檔失敗: %d", rec1.Code)
	}
	var savedInit struct {
		Data model.Document `json:"data"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &savedInit)

	// 2. 離線無衝突同步：移除內文 #可愛，仍帶著舊 Tags: ["manual", "可愛"]
	syncReq := ResolveConflictRequest{
		ClientBaseVer: savedInit.Data.UpdatedAt,
		ClientDoc: model.Document{
			ID:        "doc-sync-tag",
			Title:     "離線同步測試",
			Tags:      []string{"manual", "可愛"},
			UpdatedAt: savedInit.Data.UpdatedAt + 1000,
			Blocks:    []model.Block{{ID: "b1", Type: "paragraph", Content: "已移除內文標籤"}},
		},
	}
	sb, _ := json.Marshal(syncReq)
	recSync := httptest.NewRecorder()
	r.ServeHTTP(recSync, httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/sync", bytes.NewReader(sb)))
	if recSync.Code != http.StatusOK {
		t.Fatalf("SyncDocWithConflictCheck 失敗: %d %s", recSync.Code, recSync.Body.String())
	}

	var syncedDoc model.Document
	_ = storage.ReadJSON(filepath.Join(tempDir, "workspaces", wsID, "docs", "doc-sync-tag.json"), &syncedDoc)
	if !reflect.DeepEqual(syncedDoc.Tags, []string{"manual"}) {
		t.Fatalf("離線無衝突同步應剔除 #可愛 並保留 manual，實際: %#v", syncedDoc.Tags)
	}

	// 3. 衝突分支測試：先讓伺服器文章再含 #衝突標籤，再送一個過期 ClientBaseVer 但刪掉 #衝突標籤 的客戶端版本
	withConflictTag := model.Document{
		ID:     "doc-sync-tag",
		Title:  "離線同步測試",
		Tags:   []string{"manual"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "伺服器端 #衝突標籤"}},
	}
	b3, _ := json.Marshal(withConflictTag)
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-sync-tag", bytes.NewReader(b3)))
	var latestServer struct {
		Data model.Document `json:"data"`
	}
	_ = json.Unmarshal(rec3.Body.Bytes(), &latestServer)

	conflictReq := ResolveConflictRequest{
		ClientBaseVer: latestServer.Data.UpdatedAt - 5000,
		ClientDoc: model.Document{
			ID:        "doc-sync-tag",
			Title:     "離線同步測試",
			Tags:      []string{"manual", "衝突標籤"},
			UpdatedAt: latestServer.Data.UpdatedAt - 1000,
			Blocks:    []model.Block{{ID: "b1", Type: "paragraph", Content: "客戶端刪除了衝突標籤"}},
		},
	}
	cb, _ := json.Marshal(conflictReq)
	recConflict := httptest.NewRecorder()
	r.ServeHTTP(recConflict, httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/sync", bytes.NewReader(cb)))
	if recConflict.Code != http.StatusOK {
		t.Fatalf("衝突同步失敗: %d %s", recConflict.Code, recConflict.Body.String())
	}
	var conflictResp struct {
		Data struct {
			Conflict    bool           `json:"conflict"`
			ConflictDoc model.Document `json:"conflictDoc"`
		} `json:"data"`
	}
	_ = json.Unmarshal(recConflict.Body.Bytes(), &conflictResp)
	if !conflictResp.Data.Conflict {
		t.Fatalf("預期觸發衝突副本分支")
	}
	if !reflect.DeepEqual(conflictResp.Data.ConflictDoc.Tags, []string{"manual"}) {
		t.Fatalf("衝突副本應剔除客戶端已刪之 #衝突標籤 並保留 manual，實際: %#v", conflictResp.Data.ConflictDoc.Tags)
	}
}

func TestRemoveInlineTagFromContent_EdgeMatrix(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		targetTag string
		want      string
	}{
		{name: "純標籤", content: "#AI", targetTag: "AI", want: ""},
		{name: "連續重複純標籤", content: "#AI #AI", targetTag: "AI", want: ""},
		{name: "連續重複於行中", content: "這是 #AI #AI 筆記", targetTag: "AI", want: "這是 筆記"},
		{name: "行首標籤", content: "#AI 筆記", targetTag: "AI", want: "筆記"},
		{name: "行中標籤", content: "這是 #AI 筆記", targetTag: "AI", want: "這是 筆記"},
		{name: "行尾標籤", content: "這是 #AI", targetTag: "AI", want: "這是"},
		{name: "行首標籤接其他標籤", content: "#AI #LLM", targetTag: "AI", want: "#LLM"},
		{name: "行尾標籤前有其他標籤", content: "#LLM #AI", targetTag: "AI", want: "#LLM"},
		{name: "首尾雙重命中", content: "#AI 筆記 #AI", targetTag: "AI", want: "筆記"},
		{name: "保留前導縮排", content: "  #AI 筆記", targetTag: "AI", want: "  筆記"},
		{name: "前後純空白包圍", content: "  #AI  ", targetTag: "AI", want: ""},
		{name: "多行獨立標籤保留換行", content: "第一行\n#AI\n第三行", targetTag: "AI", want: "第一行\n\n第三行"},
		{name: "多行混合移除", content: "第一行 #AI\n第二行 #AI 尾巴\n#AI", targetTag: "AI", want: "第一行\n第二行 尾巴\n"},
		{name: "CRLF 換行保留", content: "第一行\r\n#AI\r\n第三行", targetTag: "AI", want: "第一行\r\n\r\n第三行"},
		{name: "絕不誤傷 URL anchor", content: "參考 https://example.com/#AI 頁面", targetTag: "AI", want: "參考 https://example.com/#AI 頁面"},
		{name: "絕不誤傷 Markdown 標題", content: "# AI 標題", targetTag: "AI", want: "# AI 標題"},
		{name: "絕不誤傷黏著前綴", content: "foo#AI 測試", targetTag: "AI", want: "foo#AI 測試"},
		{name: "絕不誤傷前綴相似標籤", content: "#AI2 #AI工具 #AI-pro #AI_v2", targetTag: "AI", want: "#AI2 #AI工具 #AI-pro #AI_v2"},
		{name: "絕不誤傷雙井字", content: "##AI 測試", targetTag: "AI", want: "##AI 測試"},
		{name: "混合命中與防誤傷", content: "#AI #AI 筆記 #AI2 #AI工具 https://example.com/#AI # AI foo#AI", targetTag: "AI", want: "筆記 #AI2 #AI工具 https://example.com/#AI # AI foo#AI"},
		{name: "含斜線標籤", content: "設計規範 #UI/UX 筆記 #UI/UX2", targetTag: "UI/UX", want: "設計規範 筆記 #UI/UX2"},
		{name: "目標帶前導井字與空白", content: "設計規範 #UI/UX 筆記", targetTag: "  ##UI/UX ", want: "設計規範 筆記"},
		{name: "中文標籤", content: "今日 #工作 進度 #工作", targetTag: "工作", want: "今日 進度"},
		{name: "空目標不變動", content: "保留 #AI", targetTag: "###", want: "保留 #AI"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := removeInlineTagFromContent(tc.content, tc.targetTag)
			if got != tc.want {
				t.Fatalf("removeInlineTagFromContent(%q, %q) = %q, want %q", tc.content, tc.targetTag, got, tc.want)
			}
		})
	}

	// 驗證 removeInlineTagFromBlocks 為純函式，絕不原地修改呼叫端的 prevBlocks
	origBlocks := []model.Block{
		{ID: "b1", Type: "paragraph", Content: "保留原文 #AI 測試"},
		{ID: "b2", Type: "paragraph", Content: "無關區塊"},
	}
	nextBlocks, changed := removeInlineTagFromBlocks(origBlocks, "#AI")
	if !changed {
		t.Fatalf("預期 removeInlineTagFromBlocks 回報 changed=true")
	}
	if origBlocks[0].Content != "保留原文 #AI 測試" {
		t.Fatalf("removeInlineTagFromBlocks 不得原地修改輸入切片，實際: %q", origBlocks[0].Content)
	}
	if nextBlocks[0].Content != "保留原文 測試" || nextBlocks[1].Content != "無關區塊" {
		t.Fatalf("removeInlineTagFromBlocks 結果不符: %#v", nextBlocks)
	}
}

func TestDeleteWorkspaceTag_BatchRemovesActiveDocsAndSkipsTrash(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	wsID := "ws-delete-tag-batch"

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Delete("/docs/{id}", docH.DeleteDoc)
		ws.Get("/tags", docH.GetTags)
		ws.Post("/tags/delete", docH.DeleteWorkspaceTag)
	})

	saveDoc := func(doc model.Document) {
		t.Helper()
		b, _ := json.Marshal(doc)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/"+doc.ID, bytes.NewReader(b)))
		if rec.Code != http.StatusOK {
			t.Fatalf("建立文件 %s 失敗: %d %s", doc.ID, rec.Code, rec.Body.String())
		}
	}

	// 3 篇活躍文件含 #AI（doc-1 含 #AI2 / #保留 / URL / 標題 / 連續重複；doc-2 含多行與公開頁；doc-3 含純手動殘留標籤）
	saveDoc(model.Document{
		ID:    "doc-1",
		Title: "混合邊界筆記",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "這是 #AI #AI 筆記 #AI2 #保留"},
			{ID: "b2", Type: "paragraph", Content: "參考 https://example.com/#AI 與 # AI 標題與 foo#AI"},
		},
	})
	saveDoc(model.Document{
		ID:       "doc-2",
		Title:    "多行公開筆記",
		IsPublic: true,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "第一行\n#AI\n第三行"},
		},
	})
	saveDoc(model.Document{
		ID:     "doc-3",
		Title:  "手動標籤殘留筆記",
		Tags:   []string{"AI", "保留"},
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "純正文無井字標籤"}},
	})
	// 1 篇垃圾桶軟刪除文件含 #AI，絕不應被誤改
	saveDoc(model.Document{
		ID:     "doc-trash",
		Title:  "垃圾桶筆記",
		Blocks: []model.Block{{ID: "b1", Type: "paragraph", Content: "軟刪除保留 #AI 內容"}},
	})
	recDel := httptest.NewRecorder()
	r.ServeHTTP(recDel, httptest.NewRequest("DELETE", "/api/v1/workspaces/"+wsID+"/docs/doc-trash", nil))
	if recDel.Code != http.StatusOK {
		t.Fatalf("軟刪除垃圾桶文件失敗: %d %s", recDel.Code, recDel.Body.String())
	}

	// 呼叫工作區級刪除標籤 API
	reqBody, _ := json.Marshal(map[string]string{"tag": "#AI"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /tags/delete 失敗: %d %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Code int `json:"code"`
		Data struct {
			Tag           string           `json:"tag"`
			UpdatedDocIDs []string         `json:"updatedDocIds"`
			UpdatedDocs   []model.Document `json:"updatedDocs"`
			RemovedCount  int              `json:"removedCount"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析回應失敗: %v", err)
	}
	if resp.Code != 0 || resp.Data.Tag != "AI" || resp.Data.RemovedCount != 3 {
		t.Fatalf("回應欄位不符預期: %+v", resp)
	}
	wantIDs := []string{"doc-1", "doc-2", "doc-3"}
	if !reflect.DeepEqual(resp.Data.UpdatedDocIDs, wantIDs) {
		t.Fatalf("updatedDocIds 不符: got=%v want=%v", resp.Data.UpdatedDocIDs, wantIDs)
	}
	if len(resp.Data.UpdatedDocs) != 3 {
		t.Fatalf("預期回傳 3 篇 updatedDocs，實際 %d", len(resp.Data.UpdatedDocs))
	}

	// 驗證 doc-1 正文、防誤傷與 tags
	var d1 model.Document
	if err := storage.ReadJSON(docH.getDocPath(wsID, "doc-1"), &d1); err != nil {
		t.Fatalf("讀取 doc-1 失敗: %v", err)
	}
	if d1.Blocks[0].Content != "這是 筆記 #AI2 #保留" {
		t.Fatalf("doc-1 區塊 0 清理結果不符: %q", d1.Blocks[0].Content)
	}
	if d1.Blocks[1].Content != "參考 https://example.com/#AI 與 # AI 標題與 foo#AI" {
		t.Fatalf("doc-1 區塊 1 誤傷非標籤內容: %q", d1.Blocks[1].Content)
	}
	if !reflect.DeepEqual(d1.Tags, []string{"AI2", "保留"}) {
		t.Fatalf("doc-1 tags 應僅剩 [AI2 保留]，實際: %#v", d1.Tags)
	}

	// 驗證 doc-2 多行換行保留與 tags 清空
	var d2 model.Document
	if err := storage.ReadJSON(docH.getDocPath(wsID, "doc-2"), &d2); err != nil {
		t.Fatalf("讀取 doc-2 失敗: %v", err)
	}
	if d2.Blocks[0].Content != "第一行\n\n第三行" {
		t.Fatalf("doc-2 多行換行結構受損: %q", d2.Blocks[0].Content)
	}
	if len(d2.Tags) != 0 {
		t.Fatalf("doc-2 tags 應為空，實際: %#v", d2.Tags)
	}

	// 驗證 doc-3 純手動殘留 AI 已被二次過濾清空，但保留 "保留"
	var d3 model.Document
	if err := storage.ReadJSON(docH.getDocPath(wsID, "doc-3"), &d3); err != nil {
		t.Fatalf("讀取 doc-3 失敗: %v", err)
	}
	if !reflect.DeepEqual(d3.Tags, []string{"保留"}) {
		t.Fatalf("doc-3 tags 應剔除 AI 並保留 [保留]，實際: %#v", d3.Tags)
	}

	// 驗證垃圾桶軟刪除文件未被誤改
	var dTrash model.Document
	if err := storage.ReadJSON(docH.getDocPath(wsID, "doc-trash"), &dTrash); err != nil {
		t.Fatalf("讀取 doc-trash 失敗: %v", err)
	}
	if dTrash.DeletedAt == 0 || dTrash.Blocks[0].Content != "軟刪除保留 #AI 內容" {
		t.Fatalf("垃圾桶軟刪除文件不應被修改，實際: deletedAt=%d content=%q", dTrash.DeletedAt, dTrash.Blocks[0].Content)
	}
	if !reflect.DeepEqual(dTrash.Tags, []string{"AI"}) {
		t.Fatalf("垃圾桶軟刪除文件 tags 不應被修改，實際: %#v", dTrash.Tags)
	}

	// 驗證 GET /tags 不再出現 AI，但完好保留 AI2 與 保留
	recTags := httptest.NewRecorder()
	r.ServeHTTP(recTags, httptest.NewRequest("GET", "/api/v1/workspaces/"+wsID+"/tags", nil))
	var tagsResp struct {
		Code int `json:"code"`
		Data struct {
			Tags []TagItem `json:"tags"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recTags.Body.Bytes(), &tagsResp); err != nil {
		t.Fatalf("解析 GET /tags 失敗: %v", err)
	}
	gotTagCounts := make(map[string]int, len(tagsResp.Data.Tags))
	for _, item := range tagsResp.Data.Tags {
		gotTagCounts[item.Name] = item.Count
	}
	wantTagCounts := map[string]int{
		"AI2": 1,
		"保留":  2,
	}
	if !reflect.DeepEqual(gotTagCounts, wantTagCounts) {
		t.Fatalf("GET /tags 統計結果不符: got=%#v want=%#v", gotTagCounts, wantTagCounts)
	}
}

func TestDeleteWorkspaceTag_SlashTag(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	wsID := "ws-delete-slash-tag"

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Get("/tags", docH.GetTags)
		ws.Post("/tags/delete", docH.DeleteWorkspaceTag)
	})

	doc := model.Document{
		ID:    "doc-design",
		Title: "設計系統",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "按鈕規範 #UI/UX 與延伸 #UI/UX2"},
		},
	}
	b, _ := json.Marshal(doc)
	recSave := httptest.NewRecorder()
	r.ServeHTTP(recSave, httptest.NewRequest("PUT", "/api/v1/workspaces/"+wsID+"/docs/doc-design", bytes.NewReader(b)))
	if recSave.Code != http.StatusOK {
		t.Fatalf("建立含斜線標籤文件失敗: %d %s", recSave.Code, recSave.Body.String())
	}

	reqBody, _ := json.Marshal(map[string]string{"tag": "UI/UX"})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("刪除 #UI/UX 失敗: %d %s", rec.Code, rec.Body.String())
	}

	var persisted model.Document
	_ = storage.ReadJSON(docH.getDocPath(wsID, "doc-design"), &persisted)
	if persisted.Blocks[0].Content != "按鈕規範 與延伸 #UI/UX2" {
		t.Fatalf("刪除 #UI/UX 後正文不符: %q", persisted.Blocks[0].Content)
	}
	if !reflect.DeepEqual(persisted.Tags, []string{"UI/UX2"}) {
		t.Fatalf("刪除 #UI/UX 後 tags 應僅剩 [UI/UX2]，實際: %#v", persisted.Tags)
	}

	recTags := httptest.NewRecorder()
	r.ServeHTTP(recTags, httptest.NewRequest("GET", "/api/v1/workspaces/"+wsID+"/tags", nil))
	if strings.Contains(recTags.Body.String(), `"name":"UI/UX"`) {
		t.Fatalf("GET /tags 不應殘留 UI/UX: %s", recTags.Body.String())
	}
	if !strings.Contains(recTags.Body.String(), `"name":"UI/UX2"`) {
		t.Fatalf("GET /tags 應保留 UI/UX2: %s", recTags.Body.String())
	}
}

func TestDeleteWorkspaceTag_AuthValidationAndNotFound(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	wsID := "ws-delete-tag-guard"

	// 建立使用者與工作區權限元資料以驗證真實成員角色檢查（users.json 格式為 map[email]model.User）
	_ = storage.WriteJSONAtomic(filepath.Join(tempDir, "users.json"), map[string]model.User{
		"owner@example.com":    {ID: "u-owner", Email: "owner@example.com", Workspaces: []string{wsID}},
		"editor@example.com":   {ID: "u-editor", Email: "editor@example.com", Workspaces: []string{wsID}},
		"viewer@example.com":   {ID: "u-viewer", Email: "viewer@example.com", Workspaces: []string{wsID}},
		"outsider@example.com": {ID: "u-outsider", Email: "outsider@example.com", Workspaces: []string{"ws-other"}},
	})
	_ = storage.WriteJSONAtomic(docH.getMetaPath(wsID), model.WorkspaceMeta{
		WorkspaceID: wsID,
		OwnerEmail:  "owner@example.com",
		Members: []model.WorkspaceMember{
			{Email: "owner@example.com", Role: "owner"},
			{Email: "editor@example.com", Role: "editor"},
			{Email: "viewer@example.com", Role: "viewer"},
		},
		DocMeta: make(map[string]model.DocSummary),
	})

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Post("/tags/delete", docH.DeleteWorkspaceTag)
	})

	// 1. Context 標記為 viewer -> 403
	reqViewerCtx := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", strings.NewReader(`{"tag":"AI"}`))
	reqViewerCtx = reqViewerCtx.WithContext(context.WithValue(reqViewerCtx.Context(), WorkspaceRoleKey, "viewer"))
	recViewerCtx := httptest.NewRecorder()
	r.ServeHTTP(recViewerCtx, reqViewerCtx)
	if recViewerCtx.Code != http.StatusForbidden {
		t.Fatalf("viewer context 應回傳 403，實際 %d", recViewerCtx.Code)
	}

	// 2. 真實使用者角色為 viewer -> 403
	reqViewerUser := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", strings.NewReader(`{"tag":"AI"}`))
	reqViewerUser = reqViewerUser.WithContext(context.WithValue(reqViewerUser.Context(), auth.UserIDKey, "u-viewer"))
	recViewerUser := httptest.NewRecorder()
	r.ServeHTTP(recViewerUser, reqViewerUser)
	if recViewerUser.Code != http.StatusForbidden {
		t.Fatalf("viewer 使用者應回傳 403，實際 %d", recViewerUser.Code)
	}

	// 3. 無工作區權限之非成員 -> 403
	reqOutsider := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", strings.NewReader(`{"tag":"AI"}`))
	reqOutsider = reqOutsider.WithContext(context.WithValue(reqOutsider.Context(), auth.UserIDKey, "u-outsider"))
	recOutsider := httptest.NewRecorder()
	r.ServeHTTP(recOutsider, reqOutsider)
	if recOutsider.Code != http.StatusForbidden {
		t.Fatalf("無權限非成員應回傳 403，實際 %d", recOutsider.Code)
	}

	// 4. 空標籤 / 純井字 / 無效 JSON -> 400
	badPayloads := []string{
		`{"tag":""}`,
		`{"tag":"   "}`,
		`{"tag":"###"}`,
		`{"tag":"  ##  "}`,
		`{invalid-json`,
	}
	for _, payload := range badPayloads {
		reqBad := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", strings.NewReader(payload))
		reqBad = reqBad.WithContext(context.WithValue(reqBad.Context(), auth.UserIDKey, "u-owner"))
		recBad := httptest.NewRecorder()
		r.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("非法請求 %s 應回傳 400，實際 %d (%s)", payload, recBad.Code, recBad.Body.String())
		}
	}

	// 5. 刪除不存在的標籤 -> 安全回傳 200 且 removedCount: 0、空陣列 []
	reqMissing := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", strings.NewReader(`{"tag":"NonExistent"}`))
	reqMissing = reqMissing.WithContext(context.WithValue(reqMissing.Context(), auth.UserIDKey, "u-owner"))
	recMissing := httptest.NewRecorder()
	r.ServeHTTP(recMissing, reqMissing)
	if recMissing.Code != http.StatusOK {
		t.Fatalf("刪除不存在標籤應回傳 200，實際 %d %s", recMissing.Code, recMissing.Body.String())
	}
	if !strings.Contains(recMissing.Body.String(), `"updatedDocIds":[]`) || !strings.Contains(recMissing.Body.String(), `"updatedDocs":[]`) {
		t.Fatalf("刪除不存在標籤應回傳空陣列而非 null，實際: %s", recMissing.Body.String())
	}
	var missingResp struct {
		Code int `json:"code"`
		Data struct {
			Tag          string `json:"tag"`
			RemovedCount int    `json:"removedCount"`
		} `json:"data"`
	}
	_ = json.Unmarshal(recMissing.Body.Bytes(), &missingResp)
	if missingResp.Code != 0 || missingResp.Data.Tag != "NonExistent" || missingResp.Data.RemovedCount != 0 {
		t.Fatalf("刪除不存在標籤回應異常: %+v", missingResp)
	}

	// 6. editor 角色允許執行工作區刪除標籤 -> 200
	reqEditor := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/tags/delete", strings.NewReader(`{"tag":"NonExistent"}`))
	reqEditor = reqEditor.WithContext(context.WithValue(reqEditor.Context(), auth.UserIDKey, "u-editor"))
	recEditor := httptest.NewRecorder()
	r.ServeHTTP(recEditor, reqEditor)
	if recEditor.Code != http.StatusOK {
		t.Fatalf("editor 角色應允許刪除標籤並回傳 200，實際 %d %s", recEditor.Code, recEditor.Body.String())
	}
}

func TestDeleteWorkspaceTag_PublicSlugConflictStillUpdatesDoc(t *testing.T) {
	tempDir := t.TempDir()
	docH := &DocHandler{DataDir: tempDir}
	ownerWs := "ws-slug-owner"
	targetWs := "ws-slug-target"

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Put("/docs/{id}", docH.SaveDoc)
		ws.Get("/tags", docH.GetTags)
		ws.Post("/tags/delete", docH.DeleteWorkspaceTag)
	})

	// 先讓 ownerWs 佔用公開 slug "shared-slug"
	ownerDocBytes, _ := json.Marshal(model.Document{
		ID:         "doc-owner-pub",
		Title:      "佔用公開頁",
		IsPublic:   true,
		PublicSlug: "shared-slug",
		Blocks:     []model.Block{{ID: "b1", Type: "paragraph", Content: "原始公開頁內容"}},
	})
	recOwner := httptest.NewRecorder()
	r.ServeHTTP(recOwner, httptest.NewRequest("PUT", "/api/v1/workspaces/"+ownerWs+"/docs/doc-owner-pub", bytes.NewReader(ownerDocBytes)))
	if recOwner.Code != http.StatusOK {
		t.Fatalf("建立 owner 公開頁失敗: %d %s", recOwner.Code, recOwner.Body.String())
	}

	// 模擬 targetWs 存在一篇歷史公開文件帶有衝突 slug 與 #AI 標籤
	targetDoc := model.Document{
		ID:         "doc-target-pub",
		Title:      "歷史公開頁",
		IsPublic:   true,
		PublicSlug: "shared-slug",
		Tags:       []string{"AI"},
		Blocks:     []model.Block{{ID: "b1", Type: "paragraph", Content: "保留正文 #AI 內容"}},
	}
	if err := storage.WriteJSONAtomic(docH.getDocPath(targetWs, targetDoc.ID), targetDoc); err != nil {
		t.Fatalf("寫入 targetDoc 失敗: %v", err)
	}
	docH.SyncMetaAndGraph(targetWs, targetDoc, "保留正文 #AI 內容")

	// 刪除 targetWs 的 #AI：即使公開頁 stageLocalPublicDocLocked 回報 slug 衝突，仍應落盤移除正文與標籤
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/workspaces/"+targetWs+"/tags/delete", strings.NewReader(`{"tag":"AI"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("預期回傳 200，實際 %d %s", rec.Code, rec.Body.String())
	}

	var updated model.Document
	if err := storage.ReadJSON(docH.getDocPath(targetWs, targetDoc.ID), &updated); err != nil {
		t.Fatalf("讀取更新後文件失敗: %v", err)
	}
	if updated.Blocks[0].Content != "保留正文 內容" {
		t.Fatalf("主文件正文應已移除 #AI，實際: %q", updated.Blocks[0].Content)
	}
	if len(updated.Tags) != 0 {
		t.Fatalf("主文件 tags 應已清空，實際: %#v", updated.Tags)
	}

	recTags := httptest.NewRecorder()
	r.ServeHTTP(recTags, httptest.NewRequest("GET", "/api/v1/workspaces/"+targetWs+"/tags", nil))
	if strings.Contains(recTags.Body.String(), `"name":"AI"`) {
		t.Fatalf("GET /tags 不應殘留 AI: %s", recTags.Body.String())
	}
}
