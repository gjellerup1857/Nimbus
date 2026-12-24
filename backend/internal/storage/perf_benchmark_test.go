package storage

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nraft.do/backend/internal/model"
)

// ---------------------------------------------------------------------------
// 單元測試：驗證 atomic.go、FTS5、反查表、SQL 下推、IdleTTL/LRU、v2->v3 遷移與熱路徑自癒
// ---------------------------------------------------------------------------

func TestWriteJSONAtomic_CompactAndGetLockZeroAlloc(t *testing.T) {
	tmpDir := t.TempDir()
	fp := filepath.Join(tmpDir, "doc.json")

	doc := model.Document{
		ID:          "doc-compact",
		WorkspaceID: "ws-1",
		Title:       "緊湊 JSON 測試",
		Tags:        []string{"perf", "sqlite"},
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "驗證緊湊寫入與相容讀取"},
		},
	}
	if err := WriteJSONAtomic(fp, doc); err != nil {
		t.Fatalf("WriteJSONAtomic failed: %v", err)
	}

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("read raw json failed: %v", err)
	}
	if bytes.Contains(raw, []byte("\n  ")) {
		t.Fatalf("expected compact JSON without pretty indentation, got: %s", string(raw))
	}

	var decoded model.Document
	if err := ReadJSON(fp, &decoded); err != nil {
		t.Fatalf("ReadJSON failed: %v", err)
	}
	if decoded.ID != doc.ID || decoded.Title != doc.Title || len(decoded.Blocks) != 1 {
		t.Fatalf("decoded mismatch: %+v", decoded)
	}

	// 驗證 getLock 對絕對路徑零配置且不同格式同一路徑對應同一鎖
	cleanPath := filepath.Join(tmpDir, "a", "b.json")
	dirtyPath := filepath.Join(tmpDir, "a", ".", "c", "..", "b.json")
	if getLock(cleanPath) != getLock(dirtyPath) {
		t.Fatalf("equivalent paths must map to the same shard lock")
	}
	allocs := testing.AllocsPerRun(200, func() {
		_ = getLock(cleanPath)
	})
	if allocs > 0 {
		t.Fatalf("getLock on clean absolute path expected 0 allocs, got %.2f", allocs)
	}
}

func TestWorkspaceIndex_FTS5SubDocAttachmentsAndTrashMeta(t *testing.T) {
	tmpDir := t.TempDir()
	wsID := "ws-v3-indexes"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		t.Fatalf("GetWorkspaceIndex failed: %v", err)
	}

	nowMs := time.Now().UnixMilli()
	docA := model.Document{
		ID:         "doc-a",
		Title:      "分散式快取架構設計",
		Tags:       []string{"#架構優化", "SQLite"},
		CoverImage: "/api/v1/workspaces/ws-v3-indexes/attachments/att-11223344aabbccdd",
		UpdatedAt:  nowMs,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "本文詳解跨國支付閘道快取策略與極速倒排索引實作"},
			{ID: "b2", Type: "card", Content: "子頁卡片", Meta: map[string]interface{}{"group": "card", "subDocId": "sub-shared"}},
			{ID: "b3", Type: "page", Content: "專屬子頁", Meta: map[string]interface{}{"group": "page", "childDocId": "sub-only-a"}},
			{ID: "b4", Type: "image", Content: "", Meta: map[string]interface{}{"url": "/attachments/att-deadbeef00112233"}},
			{
				ID: "b5", Type: "kanban", Content: "",
				Meta: map[string]interface{}{
					"title": "Q4 里程碑看板",
					"columns": []interface{}{
						map[string]interface{}{
							"title": "進行中",
							"cards": []interface{}{
								map[string]interface{}{"title": "看板卡片專屬關鍵字XYZ", "tag": "效能", "description": "降延遲 80%"},
							},
						},
					},
				},
			},
		},
	}
	docB := model.Document{
		ID:        "doc-b",
		Title:     "另一篇引用同子頁的文檔",
		UpdatedAt: nowMs + 10,
		Blocks: []model.Block{
			{ID: "b1", Type: "card", Content: "共用子頁", Meta: map[string]interface{}{"group": "card", "subDocId": "sub-shared"}},
		},
	}
	docTrashed := model.Document{
		ID:        "doc-trashed",
		Title:     "已進垃圾桶的機密草案",
		DeletedAt: nowMs + 20,
		UpdatedAt: nowMs + 20,
		CoverURL:  "/attachments/att-9988776655443322",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "垃圾桶專屬字詞不應出現在搜尋"},
			{ID: "b2", Type: "card", Content: "軟刪父文檔的子頁", Meta: map[string]interface{}{"group": "card", "subDocId": "sub-trashed-ref"}},
		},
	}

	if err := idx.UpsertDocsBatch([]model.Document{docA, docB, docTrashed}, "owner@test.dev"); err != nil {
		t.Fatalf("UpsertDocsBatch failed: %v", err)
	}

	// 1. FTS5 全文檢索：中文子字串、看板卡片、標籤、短詞降級、排除軟刪文件
	hits, usedFTS, err := idx.SearchDocsFTS("支付閘道快取", 20)
	if err != nil || !usedFTS || len(hits) != 1 || hits[0] != "doc-a" {
		t.Fatalf("FTS5 Chinese match failed: hits=%v usedFTS=%v err=%v", hits, usedFTS, err)
	}
	kbHits, usedFTS, err := idx.SearchDocsFTS("專屬關鍵字XYZ", 20)
	if err != nil || !usedFTS || len(kbHits) != 1 || kbHits[0] != "doc-a" {
		t.Fatalf("FTS5 kanban match failed: hits=%v usedFTS=%v err=%v", kbHits, usedFTS, err)
	}
	tagHits, usedFTS, err := idx.SearchDocsFTS("架構優化", 20)
	if err != nil || !usedFTS || len(tagHits) != 1 || tagHits[0] != "doc-a" {
		t.Fatalf("FTS5 tag match failed: hits=%v usedFTS=%v err=%v", tagHits, usedFTS, err)
	}
	trashHits, usedFTS, err := idx.SearchDocsFTS("垃圾桶專屬字詞", 20)
	if err != nil || !usedFTS || len(trashHits) != 0 {
		t.Fatalf("soft-deleted doc must not appear in FTS5 search: hits=%v usedFTS=%v err=%v", trashHits, usedFTS, err)
	}
	_, usedShort, err := idx.SearchDocsFTS("Go", 20)
	if err != nil || usedShort {
		t.Fatalf("short query (<3 runes) must return usedFTS=false, got used=%v err=%v", usedShort, err)
	}

	// 2. sub_doc_refs 反查表：活躍引用、排除名單、軟刪父文件不計入活躍引用
	refShared, indexed, err := idx.IsSubDocReferencedByOther("sub-shared", []string{"doc-a"})
	if err != nil || !indexed || !refShared {
		t.Fatalf("sub-shared should still be referenced by doc-b, got ref=%v indexed=%v err=%v", refShared, indexed, err)
	}
	refSharedBothExcluded, indexed, err := idx.IsSubDocReferencedByOther("sub-shared", []string{"doc-a", "doc-b"})
	if err != nil || !indexed || refSharedBothExcluded {
		t.Fatalf("sub-shared should not be referenced when both doc-a and doc-b are excluded, got ref=%v err=%v", refSharedBothExcluded, err)
	}
	refOnlyA, indexed, err := idx.IsSubDocReferencedByOther("sub-only-a", []string{"doc-a"})
	if err != nil || !indexed || refOnlyA {
		t.Fatalf("sub-only-a should not be referenced by other docs, got ref=%v err=%v", refOnlyA, err)
	}
	refTrashedParent, indexed, err := idx.IsSubDocReferencedByOther("sub-trashed-ref", nil)
	if err != nil || !indexed || refTrashedParent {
		t.Fatalf("soft-deleted parent doc must not keep active sub_doc_refs entry, got ref=%v err=%v", refTrashedParent, err)
	}

	// 3. doc_attachments_idx 反查表：包含活躍與垃圾桶文件，永久刪除才釋放
	attMap, indexed, err := idx.ListReferencedAttachmentIDs()
	if err != nil || !indexed {
		t.Fatalf("ListReferencedAttachmentIDs failed: indexed=%v err=%v", indexed, err)
	}
	for _, wantAtt := range []string{"att-11223344aabbccdd", "att-deadbeef00112233", "att-9988776655443322"} {
		if _, ok := attMap[wantAtt]; !ok {
			t.Fatalf("expected attachment %s to be indexed, got map=%v", wantAtt, attMap)
		}
	}

	// 永久刪除 doc-trashed 後其附件應從索引移除
	if err := idx.DeleteDoc("doc-trashed"); err != nil {
		t.Fatalf("DeleteDoc failed: %v", err)
	}
	attMapAfterPurge, indexed, err := idx.ListReferencedAttachmentIDs()
	if err != nil || !indexed {
		t.Fatalf("ListReferencedAttachmentIDs after purge failed: err=%v", err)
	}
	if _, stillExists := attMapAfterPurge["att-9988776655443322"]; stillExists {
		t.Fatalf("purged doc attachment should be removed from doc_attachments_idx")
	}

	// 4. ListTrashedDocsMeta 驗證
	docTrashed2 := model.Document{ID: "doc-t2", Title: "垃圾桶文檔 2", DeletedAt: nowMs + 100, UpdatedAt: nowMs + 100}
	docTrashed1 := model.Document{ID: "doc-t1", Title: "垃圾桶文檔 1", DeletedAt: nowMs + 50, UpdatedAt: nowMs + 50}
	if err := idx.UpsertDocsBatch([]model.Document{docTrashed1, docTrashed2}, "owner@test.dev"); err != nil {
		t.Fatalf("upsert trashed docs failed: %v", err)
	}
	trashedMeta, err := idx.ListTrashedDocsMeta()
	if err != nil || len(trashedMeta) != 2 {
		t.Fatalf("expected 2 trashed docs meta, got len=%d err=%v", len(trashedMeta), err)
	}
	if trashedMeta[0].DocID != "doc-t2" || trashedMeta[1].DocID != "doc-t1" {
		t.Fatalf("expected trashed docs ordered by deleted_at DESC, got %+v", trashedMeta)
	}
}

func TestWorkspaceIndex_SQLPushdownTasksAndNotificationsAndCommentsUpsert(t *testing.T) {
	tmpDir := t.TempDir()
	wsID := "ws-sql-pushdown"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		t.Fatalf("GetWorkspaceIndex failed: %v", err)
	}

	nowMs := time.Now().UnixMilli()
	// 寫入含任務與多條評論的文件
	doc1 := model.Document{
		ID: "doc-1", Title: "任務與評論文件 1", OwnerEmail: "alice@test.dev", UpdatedAt: nowMs,
		Blocks: []model.Block{
			{ID: "t1", Type: "todo", Content: "待辦一", Meta: map[string]interface{}{"taskStatus": "todo"}},
			{ID: "t2", Type: "todo", Content: "已完成", Meta: map[string]interface{}{"checked": true}},
			{
				ID: "p1", Type: "paragraph", Content: "評論段落",
				Meta: map[string]interface{}{
					"comments": []interface{}{
						map[string]interface{}{"id": "c1", "author": "Bob", "content": "初版意見", "createdAt": float64(nowMs + 1)},
						map[string]interface{}{"id": "c2", "author": "Carol", "content": "已解決意見", "createdAt": float64(nowMs + 2), "resolvedAt": float64(nowMs + 3)},
					},
				},
			},
		},
	}
	doc2 := model.Document{
		ID: "doc-2", Title: "任務文件 2", OwnerEmail: "bob@test.dev", UpdatedAt: nowMs + 10,
		Blocks: []model.Block{
			{ID: "t1", Type: "todo", Content: "進行中任務", Meta: map[string]interface{}{"taskStatus": "in_progress"}},
		},
	}
	if err := idx.UpsertDocsBatch([]model.Document{doc1, doc2}, "alice@test.dev"); err != nil {
		t.Fatalf("UpsertDocsBatch failed: %v", err)
	}

	// 驗證 QueryTasksFiltered SQL 下推
	activeTasks, err := idx.QueryTasksFiltered(TaskQueryFilter{ExcludeDone: true})
	if err != nil || len(activeTasks) != 2 {
		t.Fatalf("expected 2 active tasks, got %d err=%v", len(activeTasks), err)
	}
	doc1Todo, err := idx.QueryTasksFiltered(TaskQueryFilter{
		Statuses:      []string{"todo"},
		AllowedDocIDs: map[string]bool{"doc-1": true},
		Limit:         1,
	})
	if err != nil || len(doc1Todo) != 1 || doc1Todo[0].BlockID != "t1" {
		t.Fatalf("QueryTasksFiltered status+doc pushdown failed: %+v err=%v", doc1Todo, err)
	}

	// 插入不同可見性的通知：私密 mention、成員提醒
	_ = idx.InsertNotification(model.NotificationItem{
		ID: "n-mention-bob", UserEmail: "bob@test.dev", Kind: "mention", DocID: "doc-1",
		Actor: "alice", Payload: map[string]interface{}{"msg": "私密提及 Bob"}, CreatedAt: nowMs + 10,
	})
	_ = idx.InsertNotification(model.NotificationItem{
		ID: "n-rem-doc1", UserEmail: "alice@test.dev", Kind: "task_reminder", DocID: "doc-1",
		Actor: "system", Payload: map[string]interface{}{"msg": "任務提醒"}, CreatedAt: nowMs + 11,
	})

	// Alice（工作區成員，有權限存取 doc-1）：應看不到 bob 的私密 mention，應看到 c1(未讀)、c2(已讀)、n-rem-doc1(未讀)
	aliceItems, aliceUnread, err := idx.ListNotifications("alice@test.dev", map[string]bool{"doc-1": true}, true, false, 50)
	if err != nil {
		t.Fatalf("ListNotifications alice failed: %v", err)
	}
	if aliceUnread != 2 || len(aliceItems) != 3 {
		t.Fatalf("expected alice unread=2 total=3, got unread=%d total=%d items=%+v", aliceUnread, len(aliceItems), aliceItems)
	}

	// 僅查未讀 + LIMIT 1：unreadCount 仍須是精確總未讀數 2，但列表長度為 1
	aliceUnreadOnly, aliceUnreadTotal, err := idx.ListNotifications("alice@test.dev", map[string]bool{"doc-1": true}, true, true, 1)
	if err != nil || aliceUnreadTotal != 2 || len(aliceUnreadOnly) != 1 {
		t.Fatalf("expected unreadOnly limit=1 to return total=2 len=1, got total=%d len=%d err=%v", aliceUnreadTotal, len(aliceUnreadOnly), err)
	}

	// 標記其中一則為已讀（測試 ids 下推）
	remAfterOne, err := idx.MarkNotificationsRead("alice@test.dev", map[string]bool{"doc-1": true}, true, []string{"n-rem-doc1"}, false, nowMs+100)
	if err != nil || remAfterOne != 1 {
		t.Fatalf("expected 1 unread left for alice, got %d err=%v", remAfterOne, err)
	}

	// 再次 Upsert doc1（更新 c1 內容，保留既讀狀態且刪除 c2）：驗證 Upsert 不破壞已讀且批次清掉 c2
	c1ID := CommentNotificationID("doc-1", "p1", "c1")
	_, _ = idx.MarkNotificationsRead("alice@test.dev", map[string]bool{"doc-1": true}, true, []string{c1ID}, false, nowMs+120)
	doc1.Blocks[2].Meta["comments"] = []interface{}{
		map[string]interface{}{"id": "c1", "author": "Bob", "content": "修訂後意見", "createdAt": float64(nowMs + 1)},
	}
	if err := idx.UpsertDoc(doc1, "alice@test.dev"); err != nil {
		t.Fatalf("UpsertDoc comment update failed: %v", err)
	}
	c1After, err := idx.GetNotificationByID(c1ID)
	if err != nil || c1After == nil || c1After.ReadAt == 0 || c1After.Payload["content"] != "修訂後意見" {
		t.Fatalf("comment upsert must update content while preserving read_at: %+v err=%v", c1After, err)
	}
	c2After, err := idx.GetNotificationByID(CommentNotificationID("doc-1", "p1", "c2"))
	if err != nil || c2After != nil {
		t.Fatalf("removed comment c2 notification must be deleted, got %+v err=%v", c2After, err)
	}

	// 驗證 Bob 仍保有無被 Alice 影響的個人未讀數（c1 對 Bob 仍是未讀 + n-mention-bob + n-rem-doc1 = 3）
	_, bobUnread, err := idx.ListNotifications("bob@test.dev", map[string]bool{"doc-1": true}, true, false, 50)
	if err != nil || bobUnread != 3 {
		t.Fatalf("expected bob unread=3 (isolated from alice reads), got %d err=%v", bobUnread, err)
	}
}

func TestWorkspaceIndex_SchemaV2MigrationPreservesNotificationsAndIdleSweep(t *testing.T) {
	tmpDir := t.TempDir()
	wsID := "ws-v2-migrate"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	docsDir := filepath.Join(tmpDir, "workspaces", wsID, "docs")
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UnixMilli()
	diskDoc := model.Document{
		ID: "doc-legacy", Title: "舊版工作區遺留文件", UpdatedAt: nowMs,
		CoverImage: "/attachments/att-aabbccdd11223344",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "舊版遷移驗證專屬內文內容"},
			{ID: "b2", Type: "card", Meta: map[string]interface{}{"group": "card", "subDocId": "sub-legacy-1"}},
		},
	}
	if err := WriteJSONAtomic(filepath.Join(docsDir, "doc-legacy.json"), diskDoc); err != nil {
		t.Fatal(err)
	}

	// 建立資料庫並寫入一筆珍貴的歷史通知，然後模擬降級回 schema_version=2 並刪除 v3 表
	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.InsertNotification(model.NotificationItem{
		ID: "keep-my-notif", UserEmail: "owner@test.dev", Kind: "share",
		DocID: "doc-legacy", Actor: "alice", Payload: map[string]interface{}{"msg": "不可遺失"}, CreatedAt: nowMs,
	}); err != nil {
		t.Fatal(err)
	}
	CloseWorkspaceIndex(tmpDir, wsID)

	dbPath := filepath.Join(tmpDir, "workspaces", wsID, "index.sqlite")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		UPDATE schema_meta SET value = '2' WHERE key = 'schema_version';
		DROP TABLE IF EXISTS docs_fts;
		DROP TABLE IF EXISTS sub_doc_refs;
		DROP TABLE IF EXISTS doc_attachments_idx;
	`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()

	// 重新開啟應平滑原地升級 2->3：既保留通知，又回填 FTS5 / sub_doc_refs / doc_attachments_idx
	idx2, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		t.Fatalf("v2->v3 migration open failed: %v", err)
	}
	keptNotif, err := idx2.GetNotificationByID("keep-my-notif")
	if err != nil || keptNotif == nil {
		t.Fatalf("v2->v3 migration must preserve existing notifications, got %+v err=%v", keptNotif, err)
	}
	hits, usedFTS, err := idx2.SearchDocsFTS("舊版遷移驗證", 10)
	if err != nil || !usedFTS || len(hits) != 1 || hits[0] != "doc-legacy" {
		t.Fatalf("v2->v3 migration must backfill docs_fts: hits=%v usedFTS=%v err=%v", hits, usedFTS, err)
	}
	hasSub, indexed, err := idx2.IsSubDocReferencedByOther("sub-legacy-1", nil)
	if err != nil || !indexed || !hasSub {
		t.Fatalf("v2->v3 migration must backfill sub_doc_refs: hasSub=%v indexed=%v err=%v", hasSub, indexed, err)
	}
	atts, indexed, err := idx2.ListReferencedAttachmentIDs()
	if err != nil || !indexed {
		t.Fatalf("v2->v3 migration must backfill doc_attachments_idx: err=%v", err)
	}
	if _, ok := atts["att-aabbccdd11223344"]; !ok {
		t.Fatalf("expected att-aabbccdd11223344 backfilled, got %v", atts)
	}

	// 驗證 IdleTTL 回收與自動重開
	idx2.lastAccessNs.Store(time.Now().Add(-30 * time.Minute).UnixNano())
	reclaimed := SweepIdleWorkspaceIndexes(10 * time.Minute)
	if reclaimed < 1 {
		t.Fatalf("expected at least 1 idle workspace index reclaimed, got %d", reclaimed)
	}
	// 回收後無痛重開並能繼續查詢
	hitsAfterReopen, usedFTS, err := idx2.SearchDocsFTS("舊版遷移驗證", 10)
	if err != nil || !usedFTS || len(hitsAfterReopen) != 1 {
		t.Fatalf("query after idle reclaim must transparently reopen: hits=%v usedFTS=%v err=%v", hitsAfterReopen, usedFTS, err)
	}

	// 驗證執行期間原地覆寫短亂碼也能即時自癒
	if err := os.WriteFile(dbPath, []byte("CORRUPTED_SHORT_PAYLOAD"), 0644); err != nil {
		t.Fatal(err)
	}
	hitsAfterCorrupt, usedFTS, err := idx2.SearchDocsFTS("舊版遷移驗證", 10)
	if err != nil || !usedFTS || len(hitsAfterCorrupt) != 1 {
		t.Fatalf("hot-path in-place corruption must self-heal: hits=%v usedFTS=%v err=%v", hitsAfterCorrupt, usedFTS, err)
	}
}

// ---------------------------------------------------------------------------
// 效能基準測試（Benchmarks）
// ---------------------------------------------------------------------------

func BenchmarkWriteJSONAtomic(b *testing.B) {
	tmpDir := b.TempDir()
	fp := filepath.Join(tmpDir, "bench-doc.json")
	nowMs := time.Now().UnixMilli()
	doc := model.Document{
		ID:          "doc-bench-1",
		WorkspaceID: "ws-bench",
		Title:       "高效能原子寫入效能基準測試文件",
		OwnerEmail:  "bench@nraft.do",
		CreatedAt:   nowMs,
		UpdatedAt:   nowMs,
		Tags:        []string{"performance", "storage", "sqlite", "go"},
		Blocks:      make([]model.Block, 0, 20),
	}
	for i := 0; i < 20; i++ {
		doc.Blocks = append(doc.Blocks, model.Block{
			ID:      fmt.Sprintf("blk-%d", i),
			Type:    "paragraph",
			Content: fmt.Sprintf("第 %d 段測試正文：驗證 WriteJSONAtomic 改用緊湊序列化與零配置內聯 FNV-1a 鎖分片的吞吐表現。", i),
			Meta:    map[string]interface{}{"align": "left", "indent": 0},
		})
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc.Revision = int64(i)
		if err := WriteJSONAtomic(fp, doc); err != nil {
			b.Fatalf("WriteJSONAtomic failed: %v", err)
		}
	}
}

func BenchmarkSQLiteUpsertDoc(b *testing.B) {
	tmpDir := b.TempDir()
	wsID := "ws-bench-upsert"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		b.Fatalf("GetWorkspaceIndex failed: %v", err)
	}

	nowMs := time.Now().UnixMilli()
	doc := model.Document{
		ID:         "doc-upsert-bench",
		Title:      "即時同步基準文檔",
		OwnerEmail: "bench@nraft.do",
		UpdatedAt:  nowMs,
		Tags:       []string{"backend", "sqlite"},
		CoverImage: "/attachments/att-0123456789abcdef",
		Blocks: []model.Block{
			{ID: "p1", Type: "paragraph", Content: "高頻自動儲存路徑測試，涵蓋 FTS5、子頁反查與附件反查同步"},
			{ID: "t1", Type: "todo", Content: "完成儲存層基準調校", Meta: map[string]interface{}{"taskSchedule": "明天"}},
			{ID: "c1", Type: "card", Content: "子卡片", Meta: map[string]interface{}{"group": "card", "subDocId": "sub-bench-1"}},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc.UpdatedAt = nowMs + int64(i)
		if err := idx.UpsertDoc(doc, "bench@nraft.do"); err != nil {
			b.Fatalf("UpsertDoc failed: %v", err)
		}
	}
}

func BenchmarkSQLiteQueryTasks(b *testing.B) {
	tmpDir := b.TempDir()
	wsID := "ws-bench-tasks"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		b.Fatalf("GetWorkspaceIndex failed: %v", err)
	}

	nowMs := time.Now().UnixMilli()
	docs := make([]model.Document, 0, 100)
	for i := 0; i < 100; i++ {
		status := "todo"
		if i%3 == 0 {
			status = "done"
		}
		docs = append(docs, model.Document{
			ID:         fmt.Sprintf("doc-task-%03d", i),
			Title:      fmt.Sprintf("任務文件 #%d", i),
			OwnerEmail: "bench@nraft.do",
			UpdatedAt:  nowMs + int64(i),
			Blocks: []model.Block{
				{ID: "t1", Type: "todo", Content: fmt.Sprintf("待辦事項 A-%d", i), Meta: map[string]interface{}{"taskStatus": status, "taskScheduledIso": "2026-12-25"}},
				{ID: "t2", Type: "todo", Content: fmt.Sprintf("待辦事項 B-%d", i), Meta: map[string]interface{}{"taskStatus": "todo", "taskDueIso": "2026-12-30"}},
			},
		})
	}
	if err := idx.UpsertDocsBatch(docs, "bench@nraft.do"); err != nil {
		b.Fatalf("seed tasks failed: %v", err)
	}

	b.Run("QueryTasks_All200", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tasks, err := idx.QueryTasks()
			if err != nil || len(tasks) != 200 {
				b.Fatalf("QueryTasks failed: len=%d err=%v", len(tasks), err)
			}
		}
	})

	b.Run("QueryTasksFiltered_ActiveLimit50", func(b *testing.B) {
		filter := TaskQueryFilter{ExcludeDone: true, Limit: 50}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tasks, err := idx.QueryTasksFiltered(filter)
			if err != nil || len(tasks) != 50 {
				b.Fatalf("QueryTasksFiltered failed: len=%d err=%v", len(tasks), err)
			}
		}
	})
}

func BenchmarkSQLiteSearchFTS_500Docs(b *testing.B) {
	tmpDir := b.TempDir()
	wsID := "ws-bench-fts500"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	docsDir := filepath.Join(tmpDir, "workspaces", wsID, "docs")
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		b.Fatalf("mkdir docs failed: %v", err)
	}

	const totalDocs = 500
	nowMs := time.Now().UnixMilli()
	docs := make([]model.Document, 0, totalDocs)
	docPaths := make([]string, 0, totalDocs)

	for i := 0; i < totalDocs; i++ {
		content := fmt.Sprintf("一般工作筆記第 %d 篇：日常開發紀錄、API 設計檢討與系統維運日誌，包含效能監控與快取分析。", i)
		if i == 250 || i == 420 {
			content += " 本篇特別收錄核心機密演算法：量子級零拷貝索引引擎極致加速方案。"
		}
		doc := model.Document{
			ID:        fmt.Sprintf("doc-%04d", i),
			Title:     fmt.Sprintf("工程技術筆記 #%04d", i),
			UpdatedAt: nowMs + int64(i),
			Tags:      []string{"engineering", "notes"},
			Blocks: []model.Block{
				{ID: "b1", Type: "paragraph", Content: content},
				{ID: "b2", Type: "paragraph", Content: "補充說明：持續優化 I/O 延遲與記憶體分配，確保高併發下維持低 P99 回應時間。"},
				{ID: "b3", Type: "paragraph", Content: "結語：搭配自動化基準測試與回歸驗證守護穩定度。"},
			},
		}
		docs = append(docs, doc)
		p := filepath.Join(docsDir, doc.ID+".json")
		docPaths = append(docPaths, p)
		if err := WriteJSONAtomic(p, doc); err != nil {
			b.Fatalf("write seed doc failed: %v", err)
		}
	}

	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		b.Fatalf("GetWorkspaceIndex failed: %v", err)
	}
	// 驗證 FTS5 已就緒且命中精確 2 篇
	hits, usedFTS, err := idx.SearchDocsFTS("量子級零拷貝", 50)
	if err != nil || !usedFTS || len(hits) != 2 {
		b.Fatalf("seed verification failed: hits=%v usedFTS=%v err=%v", hits, usedFTS, err)
	}

	query := "量子級零拷貝"
	lowerQuery := strings.ToLower(query)

	b.Run("FTS5_Indexed", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, ok, err := idx.SearchDocsFTS(query, 50)
			if err != nil || !ok || len(res) != 2 {
				b.Fatalf("SearchDocsFTS failed: len=%d ok=%v err=%v", len(res), ok, err)
			}
		}
	})

	b.Run("LinearDiskScan_Baseline", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			matched := 0
			for _, p := range docPaths {
				var d model.Document
				if err := ReadJSON(p, &d); err != nil {
					continue
				}
				if strings.Contains(strings.ToLower(d.Title), lowerQuery) {
					matched++
					continue
				}
				for _, blk := range d.Blocks {
					if strings.Contains(strings.ToLower(blk.Content), lowerQuery) {
						matched++
						break
					}
				}
			}
			if matched != 2 {
				b.Fatalf("LinearDiskScan mismatch: got=%d want=2", matched)
			}
		}
	})
}

func BenchmarkSQLiteSubDocRefLookup(b *testing.B) {
	tmpDir := b.TempDir()
	wsID := "ws-bench-subdoc"
	defer CloseWorkspaceIndex(tmpDir, wsID)

	docsDir := filepath.Join(tmpDir, "workspaces", wsID, "docs")
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		b.Fatalf("mkdir docs failed: %v", err)
	}

	const totalDocs = 300
	nowMs := time.Now().UnixMilli()
	docPaths := make([]string, 0, totalDocs)
	for i := 0; i < totalDocs; i++ {
		subID := fmt.Sprintf("sub-doc-%04d", i)
		if i == 295 {
			subID = "sub-target-shared"
		}
		doc := model.Document{
			ID:        fmt.Sprintf("parent-%04d", i),
			Title:     fmt.Sprintf("父文檔 #%d", i),
			UpdatedAt: nowMs + int64(i),
			Blocks: []model.Block{
				{ID: "c1", Type: "card", Content: "子頁", Meta: map[string]interface{}{"group": "card", "subDocId": subID}},
			},
		}
		p := filepath.Join(docsDir, doc.ID+".json")
		docPaths = append(docPaths, p)
		if err := WriteJSONAtomic(p, doc); err != nil {
			b.Fatalf("write seed parent doc failed: %v", err)
		}
	}

	idx, err := GetWorkspaceIndex(tmpDir, wsID)
	if err != nil {
		b.Fatalf("GetWorkspaceIndex failed: %v", err)
	}
	exclude := []string{"parent-0001"}

	b.Run("SubDocRefs_O1_SQLite", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ref, indexed, err := idx.IsSubDocReferencedByOther("sub-target-shared", exclude)
			if err != nil || !indexed || !ref {
				b.Fatalf("IsSubDocReferencedByOther failed: ref=%v indexed=%v err=%v", ref, indexed, err)
			}
		}
	})

	b.Run("SubDocRefs_LinearDiskScan_Baseline", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			found := false
			for _, p := range docPaths {
				var d model.Document
				if err := ReadJSON(p, &d); err != nil || d.ID == "parent-0001" {
					continue
				}
				for _, refID := range extractSubDocIDsFromBlocks(d) {
					if refID == "sub-target-shared" {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			if !found {
				b.Fatalf("linear scan failed to find sub-target-shared")
			}
		}
	})
}
