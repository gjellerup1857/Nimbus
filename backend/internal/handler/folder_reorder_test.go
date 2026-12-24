package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

func setupFolderReorderRouter(t *testing.T, withMiddleware bool) (*chi.Mux, string, *DocHandler, *MockS3ClientExtended) {
	t.Helper()
	tempDir, publisher, mockS3 := setupExtendedTestEnv(t)
	h := &DocHandler{DataDir: tempDir, R2Publisher: publisher}

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		if withMiddleware {
			ws.Use(WorkspaceAccessMiddleware(tempDir))
		}
		ws.Get("/meta", h.GetMeta)
		ws.Post("/folders", h.CreateFolder)
		ws.Put("/folders/{id}", h.UpdateFolder)
		ws.Post("/folders/reorder", h.ReorderFolders)
	})
	return r, tempDir, h, mockS3
}

func seedFolderReorderWorkspace(t *testing.T, tempDir, wsID string, folders []model.Folder) {
	t.Helper()
	if err := storage.WriteJSONAtomic(filepath.Join(tempDir, "users.json"), map[string]model.User{
		"owner@example.com":    {ID: "u-owner", Email: "owner@example.com", Workspaces: []string{wsID}},
		"editor@example.com":   {ID: "u-editor", Email: "editor@example.com", Workspaces: []string{wsID}},
		"viewer@example.com":   {ID: "u-viewer", Email: "viewer@example.com", Workspaces: []string{wsID}},
		"outsider@example.com": {ID: "u-outsider", Email: "outsider@example.com", Workspaces: []string{"ws-other"}},
	}); err != nil {
		t.Fatalf("寫入測試 users.json 失敗: %v", err)
	}
	metaPath := filepath.Join(tempDir, "workspaces", wsID, "meta.json")
	meta := model.WorkspaceMeta{
		WorkspaceID: wsID,
		Name:        "資料夾排序測試空間",
		OwnerEmail:  "owner@example.com",
		Members: []model.WorkspaceMember{
			{Email: "owner@example.com", Role: "owner"},
			{Email: "editor@example.com", Role: "editor"},
			{Email: "viewer@example.com", Role: "viewer"},
		},
		Folders: folders,
		DocMeta: make(map[string]model.DocSummary),
	}
	if err := storage.WriteJSONAtomic(metaPath, &meta); err != nil {
		t.Fatalf("寫入測試 meta.json 失敗: %v", err)
	}
}

func extractFolderIDs(folders []model.Folder) []string {
	ids := make([]string, 0, len(folders))
	for _, f := range folders {
		ids = append(ids, f.ID)
	}
	return ids
}

func extractSiblingFolders(folders []model.Folder, parentID string) []model.Folder {
	normParent := normalizeFolderParentID(parentID)
	out := make([]model.Folder, 0)
	for _, f := range folders {
		if isActiveRealFolder(f) && normalizeFolderParentID(f.ParentID) == normParent {
			out = append(out, f)
		}
	}
	return out
}

func TestReorderFolders_ConsecutiveReordersPersistAndMatchGetMeta(t *testing.T) {
	r, tempDir, h, mockS3 := setupFolderReorderRouter(t, true)
	wsID := "ws-folder-reorder-5x"

	seedFolderReorderWorkspace(t, tempDir, wsID, []model.Folder{
		{ID: "folder-root", Name: "根目錄", Order: 0},
		{ID: "folder-a", Name: "A", Order: 1},
		{ID: "folder-b", Name: "B", Order: 2},
		{ID: "folder-c", Name: "C", Order: 3},
		{ID: "folder-d", Name: "D", Order: 4},
		{ID: "folder-deleted", Name: "已刪除", Order: 5, DeletedAt: 1700000000000},
	})

	permutations := [][]string{
		{"folder-d", "folder-b", "folder-a", "folder-c"},
		{"folder-c", "folder-d", "folder-b", "folder-a"},
		{"folder-b", "folder-a", "folder-c", "folder-d"},
		{"folder-a", "folder-d", "folder-c", "folder-b"},
		{"folder-c", "folder-a", "folder-d", "folder-b"},
	}

	for step, expectedIDs := range permutations {
		payload, _ := json.Marshal(ReorderFoldersRequest{
			ParentID:         "",
			OrderedFolderIDs: expectedIDs,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewReader(payload))
		req = req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, "u-owner"))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次重排失敗: status=%d body=%s", step+1, rec.Code, rec.Body.String())
		}

		var resp struct {
			Status  string         `json:"status"`
			Folders []model.Folder `json:"folders"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("第 %d 次重排解析回應失敗: %v", step+1, err)
		}
		if resp.Status != "ok" {
			t.Fatalf("第 %d 次重排預期 status=ok，實際 %q", step+1, resp.Status)
		}
		if got := extractFolderIDs(resp.Folders); !reflect.DeepEqual(got, expectedIDs) {
			t.Fatalf("第 %d 次重排回應順序不符: got=%v want=%v", step+1, got, expectedIDs)
		}
		for i, f := range resp.Folders {
			wantOrder := float64(i + 1)
			if f.Order != wantOrder {
				t.Fatalf("第 %d 次重排回應 Order 不連續: folder=%s got=%v want=%v", step+1, f.ID, f.Order, wantOrder)
			}
		}

		// 驗證磁碟 meta.json 物理順序與 Order
		var diskMeta model.WorkspaceMeta
		if err := storage.ReadJSON(h.getMetaPath(wsID), &diskMeta); err != nil {
			t.Fatalf("第 %d 次重排後讀取 meta.json 失敗: %v", step+1, err)
		}
		diskActive := extractSiblingFolders(diskMeta.Folders, "")
		if got := extractFolderIDs(diskActive); !reflect.DeepEqual(got, expectedIDs) {
			t.Fatalf("第 %d 次重排後磁碟順序不符: got=%v want=%v", step+1, got, expectedIDs)
		}
		for i, f := range diskActive {
			if f.Order != float64(i+1) {
				t.Fatalf("第 %d 次重排後磁碟 Order 異常: folder=%s got=%v want=%v", step+1, f.ID, f.Order, float64(i+1))
			}
		}

		// 驗證後續 GetMeta 輸出完全一致
		reqMeta := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/meta", nil)
		reqMeta = reqMeta.WithContext(context.WithValue(reqMeta.Context(), auth.UserIDKey, "u-owner"))
		recMeta := httptest.NewRecorder()
		r.ServeHTTP(recMeta, reqMeta)
		if recMeta.Code != http.StatusOK {
			t.Fatalf("第 %d 次重排後 GetMeta 失敗: %d", step+1, recMeta.Code)
		}
		var metaResp struct {
			Code int                 `json:"code"`
			Data model.WorkspaceMeta `json:"data"`
		}
		if err := json.Unmarshal(recMeta.Body.Bytes(), &metaResp); err != nil {
			t.Fatalf("第 %d 次 GetMeta 解析失敗: %v", step+1, err)
		}
		if got := extractFolderIDs(metaResp.Data.Folders); !reflect.DeepEqual(got, expectedIDs) {
			t.Fatalf("第 %d 次 GetMeta 順序不符: got=%v want=%v", step+1, got, expectedIDs)
		}
	}

	// 驗證 R2 同步確實於鎖外寫入 meta.json 與已異動資料夾
	r2MetaKey := fmt.Sprintf("users/owner@example.com/workspaces/%s/meta.json", wsID)
	r2FolderKey := fmt.Sprintf("users/owner@example.com/workspaces/%s/folders/folder-c/folder.json", wsID)
	mockS3.Lock()
	_, hasR2Meta := mockS3.Uploaded[r2MetaKey]
	_, hasR2Folder := mockS3.Uploaded[r2FolderKey]
	mockS3.Unlock()
	if !hasR2Meta || !hasR2Folder {
		t.Fatalf("重排後預期 R2 已同步 meta 與資料夾: hasMeta=%v hasFolder=%v", hasR2Meta, hasR2Folder)
	}
}

func TestReorderFolders_SubfolderIsolationAndConcurrentNewSiblingAppended(t *testing.T) {
	r, tempDir, h, _ := setupFolderReorderRouter(t, true)
	wsID := "ws-folder-reorder-sub"

	seedFolderReorderWorkspace(t, tempDir, wsID, []model.Folder{
		{ID: "top-1", Name: "頂層1", ParentID: "", Order: 1},
		{ID: "top-2", Name: "頂層2", ParentID: "", Order: 2},
		{ID: "child-1", Name: "子1", ParentID: "top-1", Order: 1},
		{ID: "child-2", Name: "子2", ParentID: "top-1", Order: 2},
		{ID: "child-3", Name: "子3", ParentID: "top-1", Order: 3},
		{ID: "child-new-concurrent", Name: "併發新建子資料夾", ParentID: "top-1", Order: 4},
		{ID: "other-child", Name: "另一父層子資料夾", ParentID: "top-2", Order: 1},
	})

	// 僅傳入舊快照看到的 3 個子資料夾（模擬第 4 個子資料夾由併發建立而尚未出現在前端列表）
	payload, _ := json.Marshal(ReorderFoldersRequest{
		ParentID:         "top-1",
		OrderedFolderIDs: []string{"child-3", "child-1", "child-2"},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewReader(payload))
	req = req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, "u-editor"))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("子資料夾重排失敗: status=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Status  string         `json:"status"`
		Folders []model.Folder `json:"folders"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析回應失敗: %v", err)
	}

	// 1. 頂層資料夾完全未受污染
	topFolders := extractSiblingFolders(resp.Folders, "")
	if got := extractFolderIDs(topFolders); !reflect.DeepEqual(got, []string{"top-1", "top-2"}) {
		t.Fatalf("頂層資料夾不應被子層重排污染: got=%v", got)
	}
	if topFolders[0].Order != 1 || topFolders[1].Order != 2 {
		t.Fatalf("頂層資料夾 Order 不應被改動: %+v", topFolders)
	}

	// 2. top-1 底下應為 [child-3, child-1, child-2, child-new-concurrent]，且 Order 連續 1..4
	subFolders := extractSiblingFolders(resp.Folders, "top-1")
	wantSub := []string{"child-3", "child-1", "child-2", "child-new-concurrent"}
	if got := extractFolderIDs(subFolders); !reflect.DeepEqual(got, wantSub) {
		t.Fatalf("子層順序不符（未列出的併發兄弟應自動追加於末尾）: got=%v want=%v", got, wantSub)
	}
	for i, f := range subFolders {
		if f.Order != float64(i+1) {
			t.Fatalf("子層 Order 不連續: folder=%s got=%v want=%v", f.ID, f.Order, float64(i+1))
		}
	}

	// 3. top-2 的子資料夾不受影響
	otherSubs := extractSiblingFolders(resp.Folders, "top-2")
	if len(otherSubs) != 1 || otherSubs[0].ID != "other-child" || otherSubs[0].Order != 1 {
		t.Fatalf("其他父層子資料夾受影響: %+v", otherSubs)
	}

	// 4. 確認磁碟落盤一致
	var diskMeta model.WorkspaceMeta
	if err := storage.ReadJSON(h.getMetaPath(wsID), &diskMeta); err != nil {
		t.Fatalf("讀取磁碟 meta.json 失敗: %v", err)
	}
	if got := extractFolderIDs(extractSiblingFolders(diskMeta.Folders, "top-1")); !reflect.DeepEqual(got, wantSub) {
		t.Fatalf("磁碟子層順序不符: got=%v want=%v", got, wantSub)
	}
}

func TestReorderFolders_SecurityAndBoundaryValidation(t *testing.T) {
	rWithMW, tempDir, h, _ := setupFolderReorderRouter(t, true)
	// 另建不掛 middleware 的 router 驗證 handler 自身雙重授權防線
	rDirect := chi.NewRouter()
	rDirect.Route("/api/v1/workspaces/{ws}", func(ws chi.Router) {
		ws.Post("/folders/reorder", h.ReorderFolders)
	})

	wsID := "ws-folder-reorder-guard"
	initialFolders := []model.Folder{
		{ID: "top-1", Name: "頂層1", ParentID: "", Order: 1},
		{ID: "top-2", Name: "頂層2", ParentID: "", Order: 2},
		{ID: "child-1", Name: "子1", ParentID: "top-1", Order: 1},
		{ID: "deleted-1", Name: "已刪", ParentID: "", Order: 3, DeletedAt: 1700000000000},
	}
	seedFolderReorderWorkspace(t, tempDir, wsID, initialFolders)

	validPayload := `{"parentId":"","orderedFolderIds":["top-2","top-1"]}`

	// 1. viewer（經過 middleware）-> 403
	reqViewerMW := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewBufferString(validPayload))
	reqViewerMW = reqViewerMW.WithContext(context.WithValue(reqViewerMW.Context(), auth.UserIDKey, "u-viewer"))
	recViewerMW := httptest.NewRecorder()
	rWithMW.ServeHTTP(recViewerMW, reqViewerMW)
	if recViewerMW.Code != http.StatusForbidden {
		t.Fatalf("viewer 經由 middleware 應回 403，實際 %d", recViewerMW.Code)
	}

	// 2. viewer（直打 handler：Context 角色與真實 users.json 雙重防線）-> 403
	reqViewerCtx := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewBufferString(validPayload))
	reqViewerCtx = reqViewerCtx.WithContext(context.WithValue(reqViewerCtx.Context(), WorkspaceRoleKey, "viewer"))
	recViewerCtx := httptest.NewRecorder()
	rDirect.ServeHTTP(recViewerCtx, reqViewerCtx)
	if recViewerCtx.Code != http.StatusForbidden {
		t.Fatalf("viewer context 直打 handler 應回 403，實際 %d", recViewerCtx.Code)
	}

	reqViewerUser := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewBufferString(validPayload))
	reqViewerUser = reqViewerUser.WithContext(context.WithValue(reqViewerUser.Context(), auth.UserIDKey, "u-viewer"))
	recViewerUser := httptest.NewRecorder()
	rDirect.ServeHTTP(recViewerUser, reqViewerUser)
	if recViewerUser.Code != http.StatusForbidden {
		t.Fatalf("viewer user 直打 handler 應回 403，實際 %d", recViewerUser.Code)
	}

	// 3. 非成員（經過 middleware 與直打 handler）-> 403
	for _, tc := range []struct {
		name   string
		router *chi.Mux
	}{
		{name: "middleware", router: rWithMW},
		{name: "direct", router: rDirect},
	} {
		reqOut := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewBufferString(validPayload))
		reqOut = reqOut.WithContext(context.WithValue(reqOut.Context(), auth.UserIDKey, "u-outsider"))
		recOut := httptest.NewRecorder()
		tc.router.ServeHTTP(recOut, reqOut)
		if recOut.Code != http.StatusForbidden {
			t.Fatalf("非成員（%s）應回 403，實際 %d", tc.name, recOut.Code)
		}
	}

	// 4. 所有非法／越權邊界請求一律回 400
	badCases := []struct {
		name string
		body string
	}{
		{"invalid JSON", `{not-json`},
		{"empty array", `{"parentId":"","orderedFolderIds":[]}`},
		{"empty string ID", `{"parentId":"","orderedFolderIds":["top-1",""]}`},
		{"duplicate ID", `{"parentId":"","orderedFolderIds":["top-1","top-1"]}`},
		{"reserved folder-root", `{"parentId":"","orderedFolderIds":["folder-root"]}`},
		{"reserved root", `{"parentId":"","orderedFolderIds":["root"]}`},
		{"reserved all", `{"parentId":"","orderedFolderIds":["all"]}`},
		{"reserved trash", `{"parentId":"","orderedFolderIds":["trash"]}`},
		{"path traversal ID", `{"parentId":"","orderedFolderIds":["../secret"]}`},
		{"slash in ID", `{"parentId":"","orderedFolderIds":["top/1"]}`},
		{"whitespace in ID", `{"parentId":"","orderedFolderIds":["top-1 "]}`},
		{"nonexistent ID", `{"parentId":"","orderedFolderIds":["folder-does-not-exist"]}`},
		{"soft-deleted ID", `{"parentId":"","orderedFolderIds":["deleted-1"]}`},
		{"cross-parent child in root", `{"parentId":"","orderedFolderIds":["top-1","child-1"]}`},
		{"cross-parent root in child", `{"parentId":"top-1","orderedFolderIds":["top-2"]}`},
		{"invalid parent traversal", `{"parentId":"../escape","orderedFolderIds":["top-1"]}`},
		{"reserved parent trash", `{"parentId":"trash","orderedFolderIds":["top-1"]}`},
		{"nonexistent parent", `{"parentId":"folder-missing-parent","orderedFolderIds":["top-1"]}`},
	}

	for _, tc := range badCases {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewBufferString(tc.body))
		req = req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, "u-owner"))
		rec := httptest.NewRecorder()
		rWithMW.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("邊界測項 %q 預期 400，實際 %d (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 驗證所有 403/400 請求均未篡改磁碟 meta.json
	var diskMeta model.WorkspaceMeta
	if err := storage.ReadJSON(h.getMetaPath(wsID), &diskMeta); err != nil {
		t.Fatalf("讀取磁碟 meta.json 失敗: %v", err)
	}
	topNow := extractSiblingFolders(diskMeta.Folders, "")
	if got := extractFolderIDs(topNow); !reflect.DeepEqual(got, []string{"top-1", "top-2"}) {
		t.Fatalf("失敗請求不應改動既有資料夾順序: got=%v", got)
	}
}

func TestCreateFolderAndGetMeta_StableOrderAndLegacyZeroOrder(t *testing.T) {
	r, tempDir, h, _ := setupFolderReorderRouter(t, true)
	wsID := "ws-folder-stable-meta"

	// 混合已排序（無序物理存放）與歷史未指派（order: 0）資料夾
	seedFolderReorderWorkspace(t, tempDir, wsID, []model.Folder{
		{ID: "legacy-a", Name: "舊資料夾A", ParentID: "", Order: 0},
		{ID: "ordered-2", Name: "已排2", ParentID: "", Order: 2},
		{ID: "legacy-b", Name: "舊資料夾B", ParentID: "", Order: 0},
		{ID: "ordered-1", Name: "已排1", ParentID: "", Order: 1},
		{ID: "folder-root", Name: "根目錄", ParentID: "", Order: 0},
	})

	// 1. GetMeta 應將已排序資料夾（1, 2）排在前、歷史 order:0 資料夾排於其後並維持原相對順序（legacy-a -> legacy-b）
	reqMeta := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/meta", nil)
	reqMeta = reqMeta.WithContext(context.WithValue(reqMeta.Context(), auth.UserIDKey, "u-owner"))
	recMeta := httptest.NewRecorder()
	r.ServeHTTP(recMeta, reqMeta)
	if recMeta.Code != http.StatusOK {
		t.Fatalf("GetMeta 失敗: %d", recMeta.Code)
	}
	var metaResp struct {
		Data model.WorkspaceMeta `json:"data"`
	}
	_ = json.Unmarshal(recMeta.Body.Bytes(), &metaResp)
	wantInitial := []string{"ordered-1", "ordered-2", "legacy-a", "legacy-b"}
	if got := extractFolderIDs(metaResp.Data.Folders); !reflect.DeepEqual(got, wantInitial) {
		t.Fatalf("GetMeta 穩定排序結果不符: got=%v want=%v", got, wantInitial)
	}

	// 2. 先重排讓所有頂層資料夾具連續正順序 1..4，再呼叫 CreateFolder 驗證預設追加至末尾（Order = 5）
	reorderBody, _ := json.Marshal(ReorderFoldersRequest{
		ParentID:         "",
		OrderedFolderIDs: []string{"ordered-1", "ordered-2", "legacy-a", "legacy-b"},
	})
	reqReorder := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewReader(reorderBody))
	reqReorder = reqReorder.WithContext(context.WithValue(reqReorder.Context(), auth.UserIDKey, "u-owner"))
	recReorder := httptest.NewRecorder()
	r.ServeHTTP(recReorder, reqReorder)
	if recReorder.Code != http.StatusOK {
		t.Fatalf("前置重排失敗: %d %s", recReorder.Code, recReorder.Body.String())
	}

	createBody, _ := json.Marshal(map[string]interface{}{"name": "新建末尾資料夾"})
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders", bytes.NewReader(createBody))
	reqCreate = reqCreate.WithContext(context.WithValue(reqCreate.Context(), auth.UserIDKey, "u-owner"))
	recCreate := httptest.NewRecorder()
	r.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusOK {
		t.Fatalf("CreateFolder 失敗: %d %s", recCreate.Code, recCreate.Body.String())
	}
	var createResp struct {
		Data model.Folder `json:"data"`
	}
	_ = json.Unmarshal(recCreate.Body.Bytes(), &createResp)
	if createResp.Data.Order != 5 {
		t.Fatalf("新建資料夾預設 Order 應追加至末尾 5，實際 %v", createResp.Data.Order)
	}

	// 確認 GetMeta 中新建資料夾位於末尾而非搶插隊首
	recMeta2 := httptest.NewRecorder()
	r.ServeHTTP(recMeta2, reqMeta)
	var metaResp2 struct {
		Data model.WorkspaceMeta `json:"data"`
	}
	_ = json.Unmarshal(recMeta2.Body.Bytes(), &metaResp2)
	wantAfterCreate := []string{"ordered-1", "ordered-2", "legacy-a", "legacy-b", createResp.Data.ID}
	if got := extractFolderIDs(metaResp2.Data.Folders); !reflect.DeepEqual(got, wantAfterCreate) {
		t.Fatalf("CreateFolder 後 GetMeta 順序異常: got=%v want=%v", got, wantAfterCreate)
	}

	// 3. UpdateFolder 移入新父層且未顯式指定 Order，自動指派目標父層末尾順序並維持磁碟物理順序一致
	childCreateBody, _ := json.Marshal(map[string]interface{}{"name": "已有子1", "parentId": "ordered-1"})
	reqChild := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders", bytes.NewReader(childCreateBody))
	reqChild = reqChild.WithContext(context.WithValue(reqChild.Context(), auth.UserIDKey, "u-owner"))
	recChild := httptest.NewRecorder()
	r.ServeHTTP(recChild, reqChild)
	var childResp struct {
		Data model.Folder `json:"data"`
	}
	_ = json.Unmarshal(recChild.Body.Bytes(), &childResp)

	moveBody, _ := json.Marshal(map[string]interface{}{"parentId": "ordered-1"})
	reqMove := httptest.NewRequest(http.MethodPut, "/api/v1/workspaces/"+wsID+"/folders/"+createResp.Data.ID, bytes.NewReader(moveBody))
	reqMove = reqMove.WithContext(context.WithValue(reqMove.Context(), auth.UserIDKey, "u-owner"))
	recMove := httptest.NewRecorder()
	r.ServeHTTP(recMove, reqMove)
	if recMove.Code != http.StatusOK {
		t.Fatalf("UpdateFolder 移入新父層失敗: %d %s", recMove.Code, recMove.Body.String())
	}
	var moveResp struct {
		Data model.Folder `json:"data"`
	}
	_ = json.Unmarshal(recMove.Body.Bytes(), &moveResp)
	if moveResp.Data.ParentID != "ordered-1" || moveResp.Data.Order != 2 {
		t.Fatalf("UpdateFolder 移入新父層應自動指派目標父層末尾 Order=2，實際 %+v", moveResp.Data)
	}

	var diskMeta model.WorkspaceMeta
	if err := storage.ReadJSON(h.getMetaPath(wsID), &diskMeta); err != nil {
		t.Fatalf("讀取磁碟 meta.json 失敗: %v", err)
	}
	orderedSubs := extractSiblingFolders(diskMeta.Folders, "ordered-1")
	if got := extractFolderIDs(orderedSubs); !reflect.DeepEqual(got, []string{childResp.Data.ID, createResp.Data.ID}) {
		t.Fatalf("UpdateFolder 後目標父層磁碟順序異常: got=%v", got)
	}
}

func TestReorderFolders_ConcurrentRaceSafety(t *testing.T) {
	r, tempDir, h, _ := setupFolderReorderRouter(t, true)
	wsID := "ws-folder-reorder-race"

	seedFolderReorderWorkspace(t, tempDir, wsID, []model.Folder{
		{ID: "f-1", Name: "一", Order: 1},
		{ID: "f-2", Name: "二", Order: 2},
		{ID: "f-3", Name: "三", Order: 3},
		{ID: "f-4", Name: "四", Order: 4},
		{ID: "f-5", Name: "五", Order: 5},
	})

	orders := [][]string{
		{"f-1", "f-2", "f-3", "f-4", "f-5"},
		{"f-5", "f-4", "f-3", "f-2", "f-1"},
		{"f-3", "f-1", "f-5", "f-2", "f-4"},
		{"f-2", "f-4", "f-1", "f-5", "f-3"},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// 8 個併發重排 goroutine，各執行 6 次
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				seq := orders[(worker+i)%len(orders)]
				payload, _ := json.Marshal(ReorderFoldersRequest{
					ParentID:         "",
					OrderedFolderIDs: seq,
				})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/folders/reorder", bytes.NewReader(payload))
				req = req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, "u-owner"))
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("worker=%d iter=%d status=%d body=%s", worker, i, rec.Code, rec.Body.String())
					return
				}
			}
		}(g)
	}

	// 2 個併發 GetMeta 讀取 goroutine，驗證讀寫鎖併發安全
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/meta", nil)
				req = req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, "u-owner"))
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("concurrent GetMeta status=%d", rec.Code)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("併發測試失敗: %v", err)
	}

	// 驗證最終磁碟 meta.json 無損毀、5 個資料夾全在且 Order 嚴格為連續 1..5 無重複
	var diskMeta model.WorkspaceMeta
	if err := storage.ReadJSON(h.getMetaPath(wsID), &diskMeta); err != nil {
		t.Fatalf("併發後讀取磁碟 meta.json 損毀: %v", err)
	}
	active := extractSiblingFolders(diskMeta.Folders, "")
	if len(active) != 5 {
		t.Fatalf("併發後活躍資料夾數量異常: got=%d want=5", len(active))
	}
	seenIDs := make(map[string]bool, 5)
	seenOrders := make(map[float64]bool, 5)
	for i, f := range active {
		if seenIDs[f.ID] {
			t.Fatalf("併發後出現重複資料夾 ID: %s", f.ID)
		}
		seenIDs[f.ID] = true
		wantOrder := float64(i + 1)
		if f.Order != wantOrder || seenOrders[f.Order] {
			t.Fatalf("併發後資料夾 Order 不連續或重複: idx=%d folder=%+v", i, f)
		}
		seenOrders[f.Order] = true
	}
}
