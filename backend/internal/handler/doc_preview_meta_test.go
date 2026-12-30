package handler

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

func TestDocPreview_ExtractDocIDFromPublicRoute(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{name: "doc path", url: "https://nraft.do/doc/doc-abc_123", want: "doc-abc_123"},
		{name: "doc path trailing slash", url: "https://nraft.do/doc/doc-abc_123/", want: "doc-abc_123"},
		{name: "share path", url: "https://nraft.do/share/share-01.v2", want: "share-01.v2"},
		{name: "share path trailing slash", url: "https://nraft.do/share/share-01.v2/", want: "share-01.v2"},
		{name: "root query doc", url: "https://nraft.do/?doc=doc-query-1&ws=ws-1", want: "doc-query-1"},
		{name: "index query doc", url: "https://nraft.do/index.html?doc=doc-index-2", want: "doc-index-2"},
		{name: "doc extra subpath rejected", url: "https://nraft.do/doc/doc-1/edit", want: ""},
		{name: "doc double trailing slash rejected", url: "https://nraft.do/doc/doc-1//", want: ""},
		{name: "share extra subpath rejected", url: "https://nraft.do/share/doc-1/sub", want: ""},
		{name: "traversal rejected", url: "https://nraft.do/doc/../secret", want: ""},
		{name: "dot prefix rejected", url: "https://nraft.do/doc/.hidden", want: ""},
		{name: "query traversal rejected", url: "https://nraft.do/?doc=../secret", want: ""},
		{name: "non-root query ignored", url: "https://nraft.do/workspace?doc=doc-1", want: ""},
		{name: "root without query", url: "https://nraft.do/", want: ""},
		{name: "doc empty id", url: "https://nraft.do/doc/", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			if got := ExtractDocIDFromPublicRoute(req); got != tc.want {
				t.Errorf("ExtractDocIDFromPublicRoute(%q) = %q，預期 %q", tc.url, got, tc.want)
			}
		})
	}

	if got := ExtractDocIDFromPublicRoute(nil); got != "" {
		t.Errorf("ExtractDocIDFromPublicRoute(nil) 預期回傳空字串，實際 %q", got)
	}
}

func TestPublicDocPreviewMeta_VisibilityAndPrivacyBoundaries(t *testing.T) {
	tempDir := t.TempDir()
	wsID := "ws-preview-test"
	docsDir := filepath.Join(tempDir, "workspaces", wsID, "docs")
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		t.Fatalf("建立測試目錄失敗: %v", err)
	}

	writeDoc := func(d model.Document) {
		t.Helper()
		d.WorkspaceID = wsID
		if err := storage.WriteJSONAtomic(filepath.Join(docsDir, d.ID+".json"), d); err != nil {
			t.Fatalf("寫入文件 %s 失敗: %v", d.ID, err)
		}
	}

	// 1. link_view 文件（含 Markdown 與受保護 /api/ 封面圖）
	writeDoc(model.Document{
		ID:                "doc-link-view",
		Title:             "  產品規格書\r\n第二行\t標題  ",
		CollaborationMode: "link_view",
		CoverImage:        "https://nraft.do/api/v1/workspaces/ws-preview-test/attachments/att-secret",
		Blocks: []model.Block{
			{ID: "b0", Type: "paragraph", Content: "按一下以新增內容"},
			{ID: "b1", Type: "image", Content: "https://cdn.example.com/should-not-be-desc.png"},
			{ID: "b2", Type: "heading", Content: "## 核心架構與 **重點摘要**"},
			{ID: "b3", Type: "paragraph", Content: "詳見 [官方文件](https://nraft.do/docs) 與 ![示意圖](https://cdn.example.com/a.png) 及 `go test`、__雙底線__ 與 *斜體*。"},
		},
	})

	// 2. link_edit 文件（含安全外部封面圖）
	writeDoc(model.Document{
		ID:                "doc-link-edit",
		Title:             "團隊共筆會議記錄",
		CollaborationMode: "link_edit",
		CoverImage:        "https://cdn.example.com/covers/meeting.jpg",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "本週進度與行動項目清單"},
		},
	})

	// 3. isPublic 文件（空白標題與無實質內容，驗證預設回退）
	writeDoc(model.Document{
		ID:       "doc-is-public",
		Title:    " \n\t ",
		IsPublic: true,
		Blocks: []model.Block{
			{ID: "b1", Type: "divider"},
			{ID: "b2", Type: "paragraph", Content: "頁面預覽將顯示在此處"},
		},
	})

	// 4. 公開祖先 + 未單獨公開的子文件
	writeDoc(model.Document{
		ID:                "doc-public-parent",
		Title:             "公開知識總覽",
		CollaborationMode: "link_view",
	})
	writeDoc(model.Document{
		ID:                "doc-public-child",
		Title:             "子頁面操作手冊",
		ParentDocID:       "doc-public-parent",
		IsSubDoc:          true,
		CollaborationMode: "collaborators_edit",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "此子頁繼承公開祖先的檢視權限"},
		},
	})

	// 5. 私有文件（collaborators_edit 且 !isPublic）
	writeDoc(model.Document{
		ID:                "doc-private",
		Title:             "機密薪資與財報",
		CollaborationMode: "collaborators_edit",
		IsPublic:          false,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "絕不可外洩的內部機密"},
		},
	})

	// 6. 已軟刪除文件（即使 isPublic=true 與 link_view 也必須攔截）
	writeDoc(model.Document{
		ID:                "doc-deleted",
		Title:             "已刪除的舊公開頁",
		IsPublic:          true,
		CollaborationMode: "link_view",
		DeletedAt:         1735000000000,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "不應出現在任何預覽中"},
		},
	})

	// 7. 已軟刪除公開祖先下的子文件（亦必須攔截）
	writeDoc(model.Document{
		ID:                "doc-deleted-parent",
		Title:             "已刪除公開祖先",
		IsPublic:          true,
		DeletedAt:         1735000000000,
	})
	writeDoc(model.Document{
		ID:                "doc-child-of-deleted",
		Title:             "孤兒私有子頁",
		ParentDocID:       "doc-deleted-parent",
		IsSubDoc:          true,
		CollaborationMode: "collaborators_edit",
	})

	meta := model.WorkspaceMeta{
		WorkspaceID: wsID,
		DocMeta: map[string]model.DocSummary{
			"doc-public-parent":    {ID: "doc-public-parent", Title: "公開知識總覽", CollaborationMode: "link_view"},
			"doc-public-child":     {ID: "doc-public-child", Title: "子頁面操作手冊", ParentDocID: "doc-public-parent", IsSubDoc: true},
			"doc-deleted-parent":   {ID: "doc-deleted-parent", Title: "已刪除公開祖先", IsPublic: true, DeletedAt: 1735000000000},
			"doc-child-of-deleted": {ID: "doc-child-of-deleted", Title: "孤兒私有子頁", ParentDocID: "doc-deleted-parent", IsSubDoc: true},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(tempDir, "workspaces", wsID, "meta.json"), meta); err != nil {
		t.Fatalf("寫入 meta.json 失敗: %v", err)
	}

	h := &DocHandler{DataDir: tempDir}

	// 驗證 1: link_view 透過 /doc/{id}
	req1 := httptest.NewRequest(http.MethodGet, "https://nraft.do/doc/doc-link-view", nil)
	req1.Host = "nraft.do"
	got1 := h.ResolvePublicDocPreviewMeta(req1)
	if got1 == nil {
		t.Fatalf("link_view 文件應回傳 PublicDocPreviewMeta，實際為 nil")
	}
	if got1.Title != "產品規格書 第二行 標題" {
		t.Errorf("標題清理不符預期: %q", got1.Title)
	}
	if got1.CanonicalURL != "https://nraft.do/doc/doc-link-view" {
		t.Errorf("CanonicalURL 不符預期: %q", got1.CanonicalURL)
	}
	if got1.ImageURL != "https://nraft.do/logo.png" {
		t.Errorf("受保護 /api/ 封面圖應回退 /logo.png，實際: %q", got1.ImageURL)
	}
	wantDesc1 := "核心架構與 重點摘要 詳見 官方文件 與 示意圖 及 go test、雙底線 與 斜體。"
	if got1.Description != wantDesc1 {
		t.Errorf("Markdown 摘要清理不符預期:\n實際: %q\n預期: %q", got1.Description, wantDesc1)
	}

	// 驗證 2: link_edit 透過 /share/{id} 且使用安全外部封面圖
	req2 := httptest.NewRequest(http.MethodGet, "http://localhost:8080/share/doc-link-edit/", nil)
	req2.Host = "localhost:8080"
	got2 := h.ResolvePublicDocPreviewMeta(req2)
	if got2 == nil {
		t.Fatalf("link_edit 文件透過 /share/ 應回傳 PublicDocPreviewMeta")
	}
	if got2.Title != "團隊共筆會議記錄" {
		t.Errorf("標題不符: %q", got2.Title)
	}
	if got2.CanonicalURL != "http://localhost:8080/doc/doc-link-edit" {
		t.Errorf("localhost 預設應推導 http，實際 CanonicalURL=%q", got2.CanonicalURL)
	}
	if got2.ImageURL != "https://cdn.example.com/covers/meeting.jpg" {
		t.Errorf("安全外部封面圖應原樣保留，實際: %q", got2.ImageURL)
	}

	// 驗證 3: isPublic 透過 /?doc={id}（空白標題與空白內容回退）
	req3 := httptest.NewRequest(http.MethodGet, "https://app.nraft.do/?doc=doc-is-public", nil)
	req3.Host = "app.nraft.do"
	got3 := h.ResolvePublicDocPreviewMeta(req3)
	if got3 == nil {
		t.Fatalf("isPublic 文件透過 /?doc= 應回傳 PublicDocPreviewMeta")
	}
	if got3.Title != "未命名頁面" {
		t.Errorf("空白標題應回退 '未命名頁面'，實際: %q", got3.Title)
	}
	if got3.Description != "透過 Nimbus 智慧筆記雲分享的文件" {
		t.Errorf("無實質內容應回退預設描述，實際: %q", got3.Description)
	}
	if got3.ImageURL != "https://app.nraft.do/logo.png" {
		t.Errorf("無封面圖應回退 /logo.png，實際: %q", got3.ImageURL)
	}

	// 驗證 4: 公開祖先下的未刪除子文件
	req4 := httptest.NewRequest(http.MethodGet, "https://nraft.do/doc/doc-public-child", nil)
	req4.Host = "nraft.do"
	got4 := h.ResolvePublicDocPreviewMeta(req4)
	if got4 == nil {
		t.Fatalf("公開祖先下的子文件應回傳 PublicDocPreviewMeta")
	}
	if got4.Title != "子頁面操作手冊" {
		t.Errorf("子文件標題不符: %q", got4.Title)
	}

	// 驗證 5: 私有文件、已刪除文件、已刪除祖先的子文件、不存在文件，全部嚴格回傳 nil
	for _, blockedPath := range []string{
		"/doc/doc-private",
		"/share/doc-private",
		"/?doc=doc-private",
		"/doc/doc-deleted",
		"/doc/doc-child-of-deleted",
		"/doc/doc-not-found",
	} {
		req := httptest.NewRequest(http.MethodGet, "https://nraft.do"+blockedPath, nil)
		req.Host = "nraft.do"
		if got := h.ResolvePublicDocPreviewMeta(req); got != nil {
			t.Errorf("隱私違規：%s 必須回傳 nil，卻回傳 %+v", blockedPath, got)
		}
	}
}

func TestPublicDocPreviewMeta_OriginFallbackAndLengthLimits(t *testing.T) {
	// 1. 長標題 (120 runes) 與長摘要 (160 runes) 截斷驗證
	longTitle := strings.Repeat("繁體中文標題測試", 30) // 240 runes
	gotTitle := sanitizeDocPreviewTitle(longTitle)
	if rc := utf8.RuneCountInString(gotTitle); rc > 120 {
		t.Errorf("標題超過 120 runes 上限: %d", rc)
	}

	longDesc := extractDocPreviewDescription([]model.Block{
		{ID: "b1", Type: "paragraph", Content: strings.Repeat("段落摘要內容測試文字", 30)},
	})
	if rc := utf8.RuneCountInString(longDesc); rc > 160 {
		t.Errorf("摘要超過 160 runes 上限: %d", rc)
	}

	// 2. Origin 推導：X-Forwarded-Proto、TLS 與非法 Host 回退 APP_BASE_URL / FLY_APP_NAME
	reqXFP := httptest.NewRequest(http.MethodGet, "http://localhost:8080/doc/d1", nil)
	reqXFP.Host = "localhost:8080"
	reqXFP.Header.Set("X-Forwarded-Proto", "https")
	if got := resolvePublicPreviewOrigin(reqXFP); got != "https://localhost:8080" {
		t.Errorf("X-Forwarded-Proto: https 應優先，實際: %q", got)
	}

	reqTLS := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8443/doc/d1", nil)
	reqTLS.Host = "127.0.0.1:8443"
	reqTLS.TLS = &tls.ConnectionState{}
	if got := resolvePublicPreviewOrigin(reqTLS); got != "https://127.0.0.1:8443" {
		t.Errorf("TLS 連線應推導 https，實際: %q", got)
	}

	t.Setenv("APP_BASE_URL", "https://custom.nraft.do/subpath/")
	t.Setenv("FLY_APP_NAME", "nraft-fallback")
	reqBadHost := httptest.NewRequest(http.MethodGet, "/doc/d1", nil)
	reqBadHost.Host = "evil.com\r\nX-Injected: 1"
	if got := resolvePublicPreviewOrigin(reqBadHost); got != "https://custom.nraft.do" {
		t.Errorf("非法 Host 應回退 APP_BASE_URL origin，實際: %q", got)
	}

	t.Setenv("APP_BASE_URL", "")
	t.Setenv("FLY_APP_NAME", "nraft-prod")
	reqEmptyHost := httptest.NewRequest(http.MethodGet, "/doc/d1", nil)
	reqEmptyHost.Host = ""
	if got := resolvePublicPreviewOrigin(reqEmptyHost); got != "https://nraft-prod.fly.dev" {
		t.Errorf("空 Host 且無 APP_BASE_URL 應回退 FLY_APP_NAME，實際: %q", got)
	}
}

func TestInjectPublicDocPreviewMeta_RealFrontendIndexHTML(t *testing.T) {
	indexPath := filepath.Join("..", "..", "..", "frontend", "index.html")
	rawHTML, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("無法讀取真實 frontend/index.html (%s): %v", indexPath, err)
	}

	meta := &PublicDocPreviewMeta{
		DocID:        "doc-line-preview",
		Title:        "2026 Q4 產品藍圖與設計規範",
		Description:  "涵蓋核心架構升級、行動端體驗優化與跨團隊協作流程摘要。",
		CanonicalURL: "https://nraft.do/doc/doc-line-preview",
		ImageURL:     "https://nraft.do/logo.png",
	}

	out := string(InjectPublicDocPreviewMeta(rawHTML, meta))

	expectedSnippets := []string{
		`<title>2026 Q4 產品藍圖與設計規範 - Nimbus</title>`,
		`<meta name="description" content="涵蓋核心架構升級、行動端體驗優化與跨團隊協作流程摘要。" />`,
		`<meta property="og:title" content="2026 Q4 產品藍圖與設計規範" />`,
		`<meta property="og:description" content="涵蓋核心架構升級、行動端體驗優化與跨團隊協作流程摘要。" />`,
		`<meta property="og:type" content="article" />`,
		`<meta property="og:site_name" content="Nimbus" />`,
		`<meta property="og:url" content="https://nraft.do/doc/doc-line-preview" />`,
		`<meta property="og:image" content="https://nraft.do/logo.png" />`,
		`<meta name="twitter:title" content="2026 Q4 產品藍圖與設計規範" />`,
		`<meta name="twitter:description" content="涵蓋核心架構升級、行動端體驗優化與跨團隊協作流程摘要。" />`,
	}
	for _, want := range expectedSnippets {
		if !strings.Contains(out, want) {
			t.Errorf("注入結果缺少預期標籤:\n預期: %s\n實際輸出:\n%s", want, out)
		}
	}

	// 確保原本的多行預設標題與描述已完全替換，且每個關鍵標籤恰好只出現一次（絕無重複）
	singleChecks := []struct {
		name  string
		token string
	}{
		{"title", "<title>"},
		{"description", `name="description"`},
		{"og:title", `property="og:title"`},
		{"og:description", `property="og:description"`},
		{"og:type", `property="og:type"`},
		{"og:site_name", `property="og:site_name"`},
		{"og:url", `property="og:url"`},
		{"og:image", `property="og:image"`},
		{"twitter:title", `name="twitter:title"`},
		{"twitter:description", `name="twitter:description"`},
	}
	for _, chk := range singleChecks {
		if c := strings.Count(out, chk.token); c != 1 {
			t.Errorf("標籤 %s (%s) 應恰好出現 1 次，實際出現 %d 次", chk.name, chk.token, c)
		}
	}

	if strings.Contains(out, `<meta property="og:title" content="Nraft.do - 知識庫"`) ||
		strings.Contains(out, `<meta property="og:title" content="Nimbus — 智慧筆記雲"`) {
		t.Errorf("預設 og:title 未被替換")
	}

	// 驗證重複呼叫 InjectPublicDocPreviewMeta 亦具冪等性，不產生重複標籤
	out2 := string(InjectPublicDocPreviewMeta([]byte(out), meta))
	for _, chk := range singleChecks {
		if c := strings.Count(out2, chk.token); c != 1 {
			t.Errorf("二次注入後標籤 %s 出現 %d 次（預期 1 次）", chk.name, c)
		}
	}
}

func TestInjectPublicDocPreviewMeta_XSSAndDollarExpansionDefense(t *testing.T) {
	baseHTML := []byte(`<!DOCTYPE html>
<html lang="zh-TW">
  <head>
    <meta
      name="description"
      content="預設描述"
    />
    <meta property="og:title" content="Nimbus — 智慧筆記雲" />
    <meta
      property="og:description"
      content="預設 OG 描述"
    />
    <meta property="og:type" content="website" />
    <meta name="twitter:title" content="Nimbus — 智慧筆記雲" />
    <meta
      name="twitter:description"
      content="預設 Twitter 描述"
    />
    <title>Nimbus — 智慧筆記雲</title>
  </head>
  <body><div id="app"></div></body>
</html>`)

	meta := &PublicDocPreviewMeta{
		DocID:        "doc-xss",
		Title:        `"><script>alert(1)</script> 預算 $1 $100 $$ $&`,
		Description:  `摘要 "><img src=x onerror=alert(1)> 費用 $1 與 $100 報價`,
		CanonicalURL: "https://nraft.do/doc/doc-xss",
		ImageURL:     "https://nraft.do/logo.png",
	}

	out := string(InjectPublicDocPreviewMeta(baseHTML, meta))

	for _, forbidden := range []string{
		`<script>alert(1)</script>`,
		`"><script>`,
		`"><img`,
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("嚴重 XSS 缺陷：輸出包含未逃逸危險字串 %q:\n%s", forbidden, out)
		}
	}

	wantTitle := `&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt; 預算 $1 $100 $$ $&amp;`
	wantDesc := `摘要 &#34;&gt;&lt;img src=x onerror=alert(1)&gt; 費用 $1 與 $100 報價`

	if !strings.Contains(out, `<title>`+wantTitle+` - Nimbus</title>`) {
		t.Errorf("<title> 逃逸或 $1/$100 保留失敗:\n%s", out)
	}
	if !strings.Contains(out, `<meta property="og:title" content="`+wantTitle+`" />`) {
		t.Errorf("og:title 逃逸或 $1/$100 保留失敗:\n%s", out)
	}
	if !strings.Contains(out, `<meta property="og:description" content="`+wantDesc+`" />`) {
		t.Errorf("og:description 逃逸或 $1/$100 保留失敗:\n%s", out)
	}
	if !strings.Contains(out, `<meta name="twitter:description" content="`+wantDesc+`" />`) {
		t.Errorf("twitter:description 逃逸或 $1/$100 保留失敗:\n%s", out)
	}

	// nil meta 應原樣回傳
	if unchanged := InjectPublicDocPreviewMeta(baseHTML, nil); string(unchanged) != string(baseHTML) {
		t.Errorf("meta 為 nil 時應原樣回傳 HTML")
	}
}

func TestRenderSingleHTML_IncludesOpenGraphAndTwitterMeta(t *testing.T) {
	doc := model.Document{
		ID:    "doc-og-single",
		Title: `LINE 分享卡片測試 "<script>"`,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "**重點摘要** 內容與 `code`"},
		},
	}

	out := RenderSingleHTML(doc)

	expected := []string{
		`<title>LINE 分享卡片測試 &#34;&lt;script&gt;&#34; - Nimbus</title>`,
		`<meta property="og:title" content="LINE 分享卡片測試 &#34;&lt;script&gt;&#34;">`,
		`<meta property="og:description" content="重點摘要 內容與 code">`,
		`<meta property="og:type" content="article">`,
		`<meta property="og:site_name" content="Nimbus">`,
		`<meta name="twitter:card" content="summary">`,
		`<meta name="twitter:title" content="LINE 分享卡片測試 &#34;&lt;script&gt;&#34;">`,
		`<meta name="twitter:description" content="重點摘要 內容與 code">`,
	}
	for _, want := range expected {
		if !strings.Contains(out, want) {
			t.Errorf("RenderSingleHTML 缺少社群預覽標籤 %s\n實際輸出:\n%s", want, out)
		}
	}
	if strings.Contains(out, `"<script>"`) {
		t.Fatalf("RenderSingleHTML 未完整逃逸標題中的 script 標籤")
	}
}

func TestRenderSitePageHTML_IncludesOpenGraphAndTwitterMeta(t *testing.T) {
	doc := model.Document{
		ID:    "doc-og-site",
		Title: `微站章節標題 <img src=x>`,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "查看 [詳細說明](https://nraft.do) 了解流程。"},
		},
	}

	out := RenderSitePageHTML("產品手冊微站", doc, []model.Document{doc})

	expected := []string{
		`<title>微站章節標題 &lt;img src=x&gt; | 產品手冊微站 - Nimbus</title>`,
		`<meta property="og:title" content="微站章節標題 &lt;img src=x&gt;">`,
		`<meta property="og:description" content="查看 詳細說明 了解流程。">`,
		`<meta property="og:type" content="article">`,
		`<meta property="og:site_name" content="Nimbus">`,
		`<meta name="twitter:card" content="summary">`,
		`<meta name="twitter:title" content="微站章節標題 &lt;img src=x&gt;">`,
		`<meta name="twitter:description" content="查看 詳細說明 了解流程。">`,
	}
	for _, want := range expected {
		if !strings.Contains(out, want) {
			t.Errorf("RenderSitePageHTML 缺少社群預覽標籤 %s\n實際輸出:\n%s", want, out)
		}
	}
}
