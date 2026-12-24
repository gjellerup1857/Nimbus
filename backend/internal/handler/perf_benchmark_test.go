package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

// ==================== 前後對照效能基準測試 (Benchmarks) ====================

// BenchmarkAuthAndWorkspaceMiddleware 壓測 100 名使用者 + 500 篇文件的工作區：
// 對比零鎖 UserCache + Write-Through MetaCache vs 舊版每次請求持鎖磁碟重讀 users.json 與 meta.json
func BenchmarkAuthAndWorkspaceMiddleware(b *testing.B) {
	tempDir := b.TempDir()
	wsID := "ws-bench-mw"
	nowMs := time.Now().UnixMilli()

	users := make(map[string]model.User, 100)
	for i := 0; i < 100; i++ {
		em := fmt.Sprintf("user%03d@bench.nraft.do", i)
		users[em] = model.User{
			ID:           fmt.Sprintf("usr-%03d", i),
			Email:        em,
			DisplayName:  fmt.Sprintf("User %03d", i),
			Workspaces:   []string{wsID},
			TokenVersion: 3,
			CreatedAt:    nowMs,
		}
	}
	if err := storage.WriteJSONAtomic(filepath.Join(tempDir, "users.json"), users); err != nil {
		b.Fatal(err)
	}

	docMeta := make(map[string]model.DocSummary, 500)
	for i := 0; i < 500; i++ {
		dID := fmt.Sprintf("doc-%04d", i)
		docMeta[dID] = model.DocSummary{
			ID:                dID,
			Title:             fmt.Sprintf("架構設計文件 #%04d", i),
			OwnerEmail:        "user000@bench.nraft.do",
			CollaborationMode: "collaborators_edit",
			UpdatedAt:         nowMs - int64(i*1000),
			Revision:          1,
		}
	}
	meta := model.WorkspaceMeta{
		WorkspaceID: wsID,
		Name:        "效能基準工作區",
		Type:        "team",
		OwnerEmail:  "user000@bench.nraft.do",
		Members: []model.WorkspaceMember{
			{Email: "user000@bench.nraft.do", Name: "Owner", Role: "owner", AddedAt: nowMs},
			{Email: "user050@bench.nraft.do", Name: "Editor", Role: "editor", AddedAt: nowMs},
		},
		DocMeta: docMeta,
	}
	if err := writeWorkspaceMetaAtomic(tempDir, wsID, meta); err != nil {
		b.Fatal(err)
	}

	tok, err := auth.GenerateTokenWithVersion("usr-050", wsID, 3)
	if err != nil {
		b.Fatal(err)
	}

	r := chi.NewRouter()
	r.Route("/api/v1/workspaces/{ws}", func(sub chi.Router) {
		sub.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				claims, err := ValidateActiveToken(tempDir, tok)
				if err != nil {
					writeErr(w, http.StatusUnauthorized, "Unauthorized")
					return
				}
				ctx := context.WithValue(req.Context(), auth.UserIDKey, claims.UserID)
				next.ServeHTTP(w, req.WithContext(ctx))
			})
		})
		sub.Use(WorkspaceAccessMiddleware(tempDir))
		sub.Get("/meta", func(w http.ResponseWriter, req *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	})

	// 預熱快取
	warmRec := httptest.NewRecorder()
	r.ServeHTTP(warmRec, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/meta", nil))
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warmup failed: %d %s", warmRec.Code, warmRec.Body.String())
	}

	b.Run("Cached_UserCache_MetaCache", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/meta", nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d", rec.Code)
			}
		}
	})

	b.Run("Baseline_UncachedDiskRead", func(b *testing.B) {
		usersPath := filepath.Join(tempDir, "users.json")
		metaPath := filepath.Join(tempDir, "workspaces", wsID, "meta.json")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// 模擬舊版每次請求解析 JWT 後讀 users.json 查 TokenVersion、再讀 users.json 查 User、再讀 meta.json 判角色
			var uMap1 map[string]model.User
			_ = storage.ReadJSON(usersPath, &uMap1)
			var uMap2 map[string]model.User
			_ = storage.ReadJSON(usersPath, &uMap2)
			var m model.WorkspaceMeta
			_ = storage.ReadJSON(metaPath, &m)
		}
	})
}

func seed500DocsWorkspace(b *testing.B, trashCount int) (string, string, *DocHandler) {
	b.Helper()
	tempDir := b.TempDir()
	wsID := "ws-bench-500"
	nowMs := time.Now().UnixMilli()

	docMeta := make(map[string]model.DocSummary, 500)
	docs := make([]model.Document, 0, 500)
	for i := 0; i < 500; i++ {
		dID := fmt.Sprintf("doc-%04d", i)
		content := fmt.Sprintf("這是一般日常研發會議筆記內容編號 %04d，涵蓋架構評審、資料庫索引、網路安全與快取設計。", i)
		if i == 250 || i == 420 {
			content += " 關鍵專有名詞 QuantumPhotonAccelerator 高速檢索命中點。"
		}
		var deletedAt int64
		if i < trashCount {
			deletedAt = nowMs - int64(i*1000)
		}
		doc := model.Document{
			ID:                dID,
			WorkspaceID:       wsID,
			Title:             fmt.Sprintf("文件標題 #%04d", i),
			OwnerEmail:        "owner@bench.dev",
			CollaborationMode: "collaborators_edit",
			CreatedAt:         nowMs,
			UpdatedAt:         nowMs - int64(i*1000),
			DeletedAt:         deletedAt,
			Revision:          1,
			Blocks: []model.Block{
				{ID: "b1", Type: "paragraph", Content: content},
			},
		}
		if err := storage.WriteJSONAtomic(filepath.Join(tempDir, "workspaces", wsID, "docs", dID+".json"), doc); err != nil {
			b.Fatal(err)
		}
		docMeta[dID] = docSummaryFromDocument(&doc, "")
		docs = append(docs, doc)
	}

	meta := model.WorkspaceMeta{
		WorkspaceID: wsID,
		Name:        "500 篇壓測空間",
		OwnerEmail:  "owner@bench.dev",
		DocMeta:     docMeta,
	}
	if err := writeWorkspaceMetaAtomic(tempDir, wsID, meta); err != nil {
		b.Fatal(err)
	}

	idx, err := storage.GetWorkspaceIndex(tempDir, wsID)
	if err != nil {
		b.Fatal(err)
	}
	if err := idx.UpsertDocsBatch(docs, "owner@bench.dev"); err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() {
		storage.CloseWorkspaceIndex(tempDir, wsID)
	})
	return tempDir, wsID, &DocHandler{DataDir: tempDir}
}

// BenchmarkSearchDocs_500Docs 對比 SQLite FTS5 全文檢索 vs 舊版逐檔掃描 500 篇磁碟 JSON
func BenchmarkSearchDocs_500Docs(b *testing.B) {
	tempDir, wsID, docH := seed500DocsWorkspace(b, 0)
	r := chi.NewRouter()
	r.Get("/api/v1/workspaces/{ws}/search", docH.SearchDocs)

	// 確認 FTS5 路徑可精準命中 2 篇
	checkRec := httptest.NewRecorder()
	r.ServeHTTP(checkRec, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/search?q=QuantumPhotonAccelerator", nil))
	if checkRec.Code != http.StatusOK || !strings.Contains(checkRec.Body.String(), "doc-0250") || !strings.Contains(checkRec.Body.String(), "doc-0420") {
		b.Fatalf("FTS5 search warmup unexpected result: %d %s", checkRec.Code, checkRec.Body.String())
	}

	b.Run("FTS5_Indexed", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/search?q=QuantumPhotonAccelerator", nil))
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d", rec.Code)
			}
		}
	})

	b.Run("Baseline_LegacyDiskLinearScan", func(b *testing.B) {
		metaPath := filepath.Join(tempDir, "workspaces", wsID, "meta.json")
		lowerQ := strings.ToLower("QuantumPhotonAccelerator")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var meta model.WorkspaceMeta
			_ = storage.ReadJSON(metaPath, &meta)
			hits := 0
			for docID := range meta.DocMeta {
				var doc model.Document
				if storage.ReadJSON(docH.getDocPath(wsID, docID), &doc) != nil {
					continue
				}
				for _, blk := range doc.Blocks {
					if strings.Contains(strings.ToLower(blk.Content), lowerQ) {
						hits++
						break
					}
				}
			}
			if hits != 2 {
				b.Fatalf("expected 2 hits, got %d", hits)
			}
		}
	})
}

// BenchmarkGetTrash_500Docs 對比 SQLite ListTrashedDocsMeta/QueryDocGraphMeta vs 舊版全掃 500 篇磁碟
func BenchmarkGetTrash_500Docs(b *testing.B) {
	tempDir, wsID, docH := seed500DocsWorkspace(b, 15)
	r := chi.NewRouter()
	r.Get("/api/v1/workspaces/{ws}/trash", docH.GetTrash)

	warmRec := httptest.NewRecorder()
	r.ServeHTTP(warmRec, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/trash", nil))
	if warmRec.Code != http.StatusOK {
		b.Fatalf("GetTrash warmup failed: %d", warmRec.Code)
	}

	b.Run("SQLite_Indexed", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/trash", nil))
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d", rec.Code)
			}
		}
	})

	b.Run("Baseline_LegacyDiskScan", func(b *testing.B) {
		metaPath := filepath.Join(tempDir, "workspaces", wsID, "meta.json")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var meta model.WorkspaceMeta
			_ = storage.ReadJSON(metaPath, &meta)
			refSubs := make(map[string]bool)
			for docID := range meta.DocMeta {
				var d model.Document
				if storage.ReadJSON(docH.getDocPath(wsID, docID), &d) == nil {
					for _, subID := range extractBlockSubDocIDs(d) {
						refSubs[subID] = true
					}
				}
			}
			cnt := 0
			for docID, s := range meta.DocMeta {
				if s.DeletedAt > 0 && !s.IsSubDoc && s.ParentDocID == "" && !refSubs[docID] {
					cnt++
				}
			}
			if cnt != 15 {
				b.Fatalf("expected 15 trash docs, got %d", cnt)
			}
		}
	})
}

// BenchmarkListWorkspaces_50WS 對比 50 個工作區（每區 20 篇文件）下快取索引 vs 舊版全站掃描
func BenchmarkListWorkspaces_50WS(b *testing.B) {
	tempDir := b.TempDir()
	nowMs := time.Now().UnixMilli()
	targetUserID := "usr-target"
	targetEmail := "target@bench.dev"

	users := map[string]model.User{
		targetEmail: {
			ID:                 targetUserID,
			Email:              targetEmail,
			DisplayName:        "Target",
			DefaultWorkspaceID: "ws-00",
			Workspaces:         []string{"ws-00", "ws-01"},
			CreatedAt:          nowMs,
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(tempDir, "users.json"), users); err != nil {
		b.Fatal(err)
	}

	for w := 0; w < 50; w++ {
		wsID := fmt.Sprintf("ws-%02d", w)
		ownerEm := fmt.Sprintf("other%02d@bench.dev", w)
		if w < 2 {
			ownerEm = targetEmail
		}
		docMeta := make(map[string]model.DocSummary, 20)
		for d := 0; d < 20; d++ {
			dID := fmt.Sprintf("doc-%02d-%02d", w, d)
			doc := model.Document{
				ID:                dID,
				WorkspaceID:       wsID,
				Title:             fmt.Sprintf("文件 %s", dID),
				OwnerEmail:        ownerEm,
				CollaborationMode: "collaborators_edit",
				UpdatedAt:         nowMs,
				Revision:          1,
			}
			if w == 25 && d == 0 {
				doc.Collaborators = []model.DocCollaborator{{Email: targetEmail, Role: "viewer"}}
			}
			_ = storage.WriteJSONAtomic(filepath.Join(tempDir, "workspaces", wsID, "docs", dID+".json"), doc)
			docMeta[dID] = docSummaryFromDocument(&doc, "")
		}
		meta := model.WorkspaceMeta{
			WorkspaceID: wsID,
			Name:        fmt.Sprintf("工作區 %02d", w),
			Type:        "team",
			OwnerEmail:  ownerEm,
			Members:     []model.WorkspaceMember{{Email: ownerEm, Role: "owner"}},
			DocMeta:     docMeta,
		}
		_ = writeWorkspaceMetaAtomic(tempDir, wsID, meta)
	}

	wsH := &WorkspaceHandler{DataDir: tempDir}
	makeReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces", nil)
		return req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, targetUserID))
	}

	// 預熱
	warmRec := httptest.NewRecorder()
	wsH.ListWorkspaces(warmRec, makeReq())
	if warmRec.Code != http.StatusOK {
		b.Fatalf("ListWorkspaces warmup failed: %d", warmRec.Code)
	}

	b.Run("Cached_WorkspaceAndMetaIndex", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rec := httptest.NewRecorder()
			wsH.ListWorkspaces(rec, makeReq())
			if rec.Code != http.StatusOK {
				b.Fatalf("unexpected status %d", rec.Code)
			}
		}
	})

	b.Run("Baseline_LegacyFullDiskScan", func(b *testing.B) {
		wsBase := filepath.Join(tempDir, "workspaces")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			entries, _ := os.ReadDir(wsBase)
			found := 0
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				var m model.WorkspaceMeta
				if storage.ReadJSON(filepath.Join(wsBase, e.Name(), "meta.json"), &m) != nil {
					continue
				}
				if strings.EqualFold(m.OwnerEmail, targetEmail) {
					found++
					continue
				}
				for docID := range m.DocMeta {
					var d model.Document
					if storage.ReadJSON(filepath.Join(wsBase, e.Name(), "docs", docID+".json"), &d) == nil {
						for _, c := range d.Collaborators {
							if strings.EqualFold(c.Email, targetEmail) {
								found++
								break
							}
						}
					}
				}
			}
			if found != 3 {
				b.Fatalf("expected 3 accessible workspaces, got %d", found)
			}
		}
	})
}

// legacyRenderEscapedInlineStyles 模擬優化前的雙重正則比對與無短路 13 趟掃描基線
func legacyRenderEscapedInlineStyles(escaped string) string {
	var protected []string
	stash := func(fragment string) string {
		idx := len(protected)
		protected = append(protected, fragment)
		return fmt.Sprintf("\x00PH_%d\x00", idx)
	}
	out := strings.ReplaceAll(escaped, "\x00", "")
	out = reInlineCode.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineCode.FindStringSubmatch(m)
		if len(sub) != 2 {
			return m
		}
		return stash(fmt.Sprintf(`<code class="inline-code">%s</code>`, sub[1]))
	})
	out = reInlineMentionDoc.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineMentionDoc.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		return stash(fmt.Sprintf(`<span class="mention-chip">@%s</span>`, sub[1]))
	})
	out = reInlineBracketDoc.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineBracketDoc.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		return stash(fmt.Sprintf(`<span class="mention-chip">%s</span>`, sub[1]))
	})
	out = reInlineDateChip.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineDateChip.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		return stash(fmt.Sprintf(`<span class="mention-chip">📅 %s</span>`, sub[1]))
	})
	out = reInlineMemberChip.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineMemberChip.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		return stash(fmt.Sprintf(`<span class="mention-chip">@%s</span>`, sub[1]))
	})
	out = reInlineCommentChip.ReplaceAllString(out, `$1`)
	out = reInlineLink.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineLink.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		return stash(`<a class="inline-link" href="`+sub[2]+`" target="_blank" rel="noopener noreferrer">`) + sub[1] + stash(`</a>`)
	})
	out = reInlineHighlightTyped.ReplaceAllStringFunc(out, func(m string) string {
		sub := reInlineHighlightTyped.FindStringSubmatch(m)
		if len(sub) != 3 {
			return m
		}
		return fmt.Sprintf(`<mark style="background:#fef08a;color:#18181b;padding:0.06em 0.22em;border-radius:3px;">%s</mark>`, sub[2])
	})
	out = reInlineHighlightDefault.ReplaceAllString(out, `<mark style="background:#fef08a;color:#18181b;padding:0.06em 0.22em;border-radius:3px;">$1</mark>`)
	out = reInlineBold.ReplaceAllString(out, `<strong>$1</strong>`)
	out = reInlineStrike.ReplaceAllString(out, `<del>$1</del>`)
	out = reInlineItalic.ReplaceAllString(out, `<em>$1</em>`)
	if len(protected) > 0 {
		out = reInlinePlaceholder.ReplaceAllStringFunc(out, func(m string) string {
			idx, err := strconv.Atoi(m[4 : len(m)-1])
			if err != nil || idx < 0 || idx >= len(protected) {
				return m
			}
			return protected[idx]
		})
	}
	return out
}

// BenchmarkPublishRenderHTML 對比優化後的單趟正則 + 純文字短路渲染 vs 舊版雙重匹配渲染
func BenchmarkPublishRenderHTML(b *testing.B) {
	blocks := make([]model.Block, 0, 120)
	for i := 0; i < 120; i++ {
		switch i % 4 {
		case 0:
			blocks = append(blocks, model.Block{
				ID:      fmt.Sprintf("p-plain-%d", i),
				Type:    "paragraph",
				Content: "這是一段沒有行內 Markdown 標記的純文字內容段落，用來衡量真實文件中大量純文字區塊的快速短路效能表現。",
			})
		case 1:
			blocks = append(blocks, model.Block{
				ID:      fmt.Sprintf("p-rich-%d", i),
				Type:    "paragraph",
				Content: "支援 **粗體重點**、*斜體強調*、~~刪除線~~、`fmt.Println(x)`、==[hl:blue]螢光重點== 與 [官方文件](https://nraft.do/docs) 以及 @[系統架構](doc-arch-1)。",
			})
		case 2:
			blocks = append(blocks, model.Block{
				ID:      fmt.Sprintf("code-%d", i),
				Type:    "code",
				Content: "package main\nfunc main() { println(\"hello nraft\") }",
				Meta:    map[string]interface{}{"language": "go"},
			})
		default:
			blocks = append(blocks, model.Block{
				ID:      fmt.Sprintf("h-%d", i),
				Type:    "heading",
				Content: fmt.Sprintf("章節標題 %d：效能調優與安全強化", i),
				Meta:    map[string]interface{}{"level": 2},
			})
		}
	}
	doc := model.Document{
		ID:     "doc-bench-pub",
		Title:  "Nraft.do 公開渲染壓測文件",
		Blocks: blocks,
	}

	b.Run("Optimized_RenderSingleHTML", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			out := RenderSingleHTML(doc)
			if len(out) == 0 {
				b.Fatal("empty html")
			}
		}
	})

	b.Run("Optimized_InlineStylesOnly", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, blk := range blocks {
				_ = renderEscapedInlineStyles(blk.Content)
			}
		}
	})

	b.Run("Baseline_LegacyInlineStyles", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for _, blk := range blocks {
				_ = legacyRenderEscapedInlineStyles(blk.Content)
			}
		}
	})
}

// ==================== 安全性與新重構回歸驗證測試 ====================

func TestSecurity_SyncUpdateSettings_NoInternalTokenLeak(t *testing.T) {
	tempDir := t.TempDir()
	wsID := "ws-sec-settings"
	ownerID := "u-owner-sec"
	ownerEmail := "owner@sec.test"

	_ = storage.WriteJSONAtomic(filepath.Join(tempDir, "users.json"), map[string]model.User{
		ownerEmail: {ID: ownerID, Email: ownerEmail, Workspaces: []string{wsID}},
	})
	_ = writeWorkspaceMetaAtomic(tempDir, wsID, model.WorkspaceMeta{
		WorkspaceID:         wsID,
		Name:                "舊名稱",
		OwnerEmail:          ownerEmail,
		Members:             []model.WorkspaceMember{{Email: ownerEmail, Role: "owner"}},
		ActiveInviteTokens:  map[string]string{"inv-secret-1": "bob@sec.test"},
		RevokedInviteTokens: map[string]int64{"inv-old-2": 1700000000000},
		MemberRevokedAfter:  map[string]int64{"kicked@sec.test": 1700000000000},
	})

	syncH := &SyncHandler{DataDir: tempDir}
	r := chi.NewRouter()
	r.Put("/api/v1/workspaces/{ws}/settings", syncH.UpdateSettings)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/workspaces/"+wsID+"/settings", bytes.NewBufferString(`{"name":"新空間名稱"}`))
	req = req.WithContext(context.WithValue(req.Context(), auth.UserIDKey, ownerID))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateSettings 預期 200，實際 %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, forbidden := range []string{"activeInviteTokens", "revokedInviteTokens", "memberRevokedAfter", "inv-secret-1", "inv-old-2", "kicked@sec.test"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("UpdateSettings 回應洩漏內部追蹤欄位 %q: %s", forbidden, body)
		}
	}
}

func TestSecurity_SyncGetRecentDocs_DaysCapped(t *testing.T) {
	tempDir := t.TempDir()
	wsID := "ws-recent-cap"
	_ = writeWorkspaceMetaAtomic(tempDir, wsID, model.WorkspaceMeta{
		WorkspaceID: wsID,
		Name:        "Recent Cap",
		DocMeta:     map[string]model.DocSummary{},
	})

	syncH := &SyncHandler{DataDir: tempDir}
	r := chi.NewRouter()
	r.Get("/api/v1/workspaces/{ws}/sync/recent", syncH.GetRecentDocs)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/sync/recent?days=999999", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GetRecentDocs 失敗: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Since int64 `json:"since"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	minExpected := time.Now().AddDate(0, 0, -366).UnixMilli()
	if resp.Data.Since < minExpected {
		t.Fatalf("days 應被截斷上限 365 天，實際 since=%d 早於 %d", resp.Data.Since, minExpected)
	}
}

func TestSecurity_PublicHandler_SymlinkEscapeAndDocsIntroAllowed(t *testing.T) {
	tempDir := t.TempDir()
	wsID := "ws-pub-root"
	pubDir := filepath.Join(tempDir, "workspaces", wsID, "public")
	_ = os.MkdirAll(pubDir, 0755)
	_ = os.WriteFile(filepath.Join(pubDir, "docs-intro.html"), []byte("<h1>Docs Intro OK</h1>"), 0644)

	secretPath := filepath.Join(tempDir, "secret.txt")
	_ = os.WriteFile(secretPath, []byte("TOP_SECRET_DATA"), 0644)
	_ = os.Symlink(secretPath, filepath.Join(pubDir, "escape.html"))

	router := SetupPublicTestRouter(tempDir)

	// 1. 合法檔名 docs-intro.html 不應被過度寬泛前綴誤殺
	recOK := httptest.NewRecorder()
	router.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/public/"+wsID+"/docs-intro.html", nil))
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), "Docs Intro OK") {
		t.Fatalf("docs-intro.html 應回 200，實際 %d: %s", recOK.Code, recOK.Body.String())
	}

	// 2. Symlink 逃逸必須被 os.OpenRoot 嚴格攔截
	recSym := httptest.NewRecorder()
	router.ServeHTTP(recSym, httptest.NewRequest(http.MethodGet, "/public/"+wsID+"/escape.html", nil))
	if recSym.Code == http.StatusOK || strings.Contains(recSym.Body.String(), "TOP_SECRET_DATA") {
		t.Fatalf("嚴重漏洞：Symlink 逃逸未被 os.OpenRoot 阻擋，status=%d body=%s", recSym.Code, recSym.Body.String())
	}

	// 3. 內部系統目錄 docs/ 依然必須回 403
	recDocs := httptest.NewRecorder()
	router.ServeHTTP(recDocs, httptest.NewRequest(http.MethodGet, "/public/"+wsID+"/docs/secret.json", nil))
	if recDocs.Code != http.StatusForbidden {
		t.Fatalf("docs/ 路徑應回 403，實際 %d", recDocs.Code)
	}
}

func TestSecurity_TasksBatchCreate_NoJSONInjection(t *testing.T) {
	tempDir := t.TempDir()
	wsID := "ws-task-inj"
	taskH := &TaskHandler{DataDir: tempDir}
	r := chi.NewRouter()
	r.Post("/api/v1/workspaces/{ws}/tasks/batch-create", taskH.BatchCreateTasks)

	payload := `{"items":[{"title":"測試任務","scheduledIso":"bad\",\"injected\":true,\"x\":\""}]}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/tasks/batch-create", strings.NewReader(payload)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("預期 400，實際 %d", rec.Code)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("回應必須為合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if _, injected := parsed["injected"]; injected {
		t.Fatalf("嚴重漏洞：錯誤訊息遭 JSON 注入 extra key: %s", rec.Body.String())
	}
}

func TestSecurity_AttachmentUpload_SniffSpoofedHTMLAndETag304(t *testing.T) {
	tempDir := t.TempDir()
	wsID := "ws-att-sec"
	attH := &AttachmentHandler{DataDir: tempDir}
	r := chi.NewRouter()
	r.Post("/api/v1/workspaces/{ws}/attachments", attH.UploadAttachment)
	r.Get("/api/v1/workspaces/{ws}/attachments/{id}", attH.DownloadAttachment)

	// 1. 偽裝 Content-Type 為 image/png 但實際內容為 <svg><script>alert(1)</script></svg>
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="fake.png"`)
	h.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+wsID+"/attachments", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	r.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusOK {
		t.Fatalf("上傳失敗: %d %s", upRec.Code, upRec.Body.String())
	}

	var upResp struct {
		Data struct {
			ID          string `json:"id"`
			ContentType string `json:"contentType"`
		} `json:"data"`
	}
	_ = json.Unmarshal(upRec.Body.Bytes(), &upResp)
	if upResp.Data.ContentType != "application/octet-stream" {
		t.Fatalf("偽裝成 image/png 的 SVG 必須強制降級為 application/octet-stream，實際: %q", upResp.Data.ContentType)
	}

	// 驗證 .meta.json 已紀錄 storedFileName
	var meta AttachmentMeta
	if err := storage.ReadJSON(filepath.Join(tempDir, "workspaces", wsID, "attachments", upResp.Data.ID+".meta.json"), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.StoredFileName != upResp.Data.ID+".png" {
		t.Fatalf("StoredFileName 應記錄為 %s.png，實際 %q", upResp.Data.ID, meta.StoredFileName)
	}

	// 2. 下載驗證 ETag 與 If-None-Match 304 Not Modified
	dlRec1 := httptest.NewRecorder()
	r.ServeHTTP(dlRec1, httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/attachments/"+upResp.Data.ID, nil))
	if dlRec1.Code != http.StatusOK {
		t.Fatalf("下載失敗: %d", dlRec1.Code)
	}
	etag := dlRec1.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("DownloadAttachment 缺少 ETag Header")
	}
	if dlRec1.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("下載 Content-Type 應為 application/octet-stream，實際 %q", dlRec1.Header().Get("Content-Type"))
	}

	dlReq2 := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+wsID+"/attachments/"+upResp.Data.ID, nil)
	dlReq2.Header.Set("If-None-Match", etag)
	dlRec2 := httptest.NewRecorder()
	r.ServeHTTP(dlRec2, dlReq2)
	if dlRec2.Code != http.StatusNotModified {
		t.Fatalf("帶相符 ETag 應回 304 Not Modified，實際 %d", dlRec2.Code)
	}
}

func TestSecurity_MCPSearchNotesRejectEmptyAndViewerRedactsCollabs(t *testing.T) {
	tempDir := t.TempDir()
	ownerToken, ownerWs, viewerToken, _ := setupMCPTestWorkspace(t, tempDir)
	mcpHandler := &MCPHandler{DataDir: tempDir}

	// 植入含協作者個資的文件
	doc := model.Document{
		ID:            "doc-mcp-collab",
		WorkspaceID:   ownerWs,
		Title:         "機密名單測試",
		OwnerEmail:    "owner@mcp.test",
		Collaborators: []model.DocCollaborator{{Email: "secret-partner@mcp.test", Role: "editor"}},
		Blocks:        []model.Block{{ID: "b1", Type: "paragraph", Content: "內文"}},
	}
	_ = storage.WriteJSONAtomic(filepath.Join(tempDir, "workspaces", ownerWs, "docs", doc.ID+".json"), doc)

	callMCP := func(token, name string, args map[string]interface{}) *httptest.ResponseRecorder {
		paramsBytes, _ := json.Marshal(map[string]interface{}{"name": name, "arguments": args})
		body, _ := json.Marshal(JSONRPCRequest{JSONRPC: "2.0", ID: 1, Method: "tools/call", Params: paramsBytes})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mcpHandler.ServeHTTP(rec, req)
		return rec
	}

	// 1. search_notes 空白 query 必須被拒絕 (400)
	emptyRec := callMCP(ownerToken, "search_notes", map[string]interface{}{"workspace_id": ownerWs, "query": "   "})
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("search_notes 空 query 應回 400，實際 %d: %s", emptyRec.Code, emptyRec.Body.String())
	}

	// 2. viewer 呼叫 read_document 不得看見 Collaborators 個資
	viewerRec := callMCP(viewerToken, "read_document", map[string]interface{}{"workspace_id": ownerWs, "doc_id": doc.ID})
	if viewerRec.Code != http.StatusOK {
		t.Fatalf("viewer read_document 應回 200，實際 %d", viewerRec.Code)
	}
	if strings.Contains(viewerRec.Body.String(), "secret-partner@mcp.test") {
		t.Fatalf("viewer read_document 外洩 Collaborators 個資: %s", viewerRec.Body.String())
	}
}

func TestSecurity_PublishHTML_NoExternalHighlightCDN(t *testing.T) {
	doc := model.Document{
		ID:    "doc-pub-csp",
		Title: "純內聯程式碼區塊測試",
		Blocks: []model.Block{
			{ID: "c1", Type: "code", Content: "fmt.Println(\"ok\")", Meta: map[string]interface{}{"language": "go"}},
		},
	}
	singleHTML := RenderSingleHTML(doc)
	siteHTML := RenderSitePageHTML("測試微站", doc, []model.Document{doc})

	reScriptTag := regexp.MustCompile(`(?i)<script\b`)
	for name, htmlOut := range map[string]string{"single": singleHTML, "site": siteHTML} {
		if strings.Contains(htmlOut, "highlight.min.js") || strings.Contains(htmlOut, "cdnjs.cloudflare.com") {
			t.Fatalf("%s HTML 仍含無 SRI 外部 CDN 資源:\n%s", name, htmlOut)
		}
		if reScriptTag.MatchString(htmlOut) {
			t.Fatalf("%s HTML 不應包含與 CSP script-src 'none' 衝突的 <script> 標籤", name)
		}
	}
}
