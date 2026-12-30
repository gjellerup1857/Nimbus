package main

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"nraft.do/backend/internal/handler"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

func TestBuildCORSOptions_ExposesAIHeaders(t *testing.T) {
	opts := buildCORSOptions()
	required := []string{
		"Link",
		"X-AI-Upstream-Error",
		"X-AI-Resolved-Model",
		"X-AI-Fallback-From",
	}

	seen := make(map[string]bool, len(opts.ExposedHeaders))
	for _, h := range opts.ExposedHeaders {
		seen[h] = true
	}
	for _, want := range required {
		if !seen[want] {
			t.Errorf("buildCORSOptions().ExposedHeaders 缺少必要標頭 %q，實際清單: %v", want, opts.ExposedHeaders)
		}
	}

	// 驗證真實經由 go-chi/cors 中介軟體送出跨網域請求時，Access-Control-Expose-Headers 確實暴露所有 AI 標頭
	r := chi.NewRouter()
	r.Use(cors.Handler(opts))
	r.Post("/api/v1/ai/chat", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-AI-Upstream-Error", "1")
		w.Header().Set("X-AI-Resolved-Model", "openrouter/free")
		w.Header().Set("X-AI-Fallback-From", "scaledown/toolcall:free")
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/ai/chat", nil)
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	exposed := rec.Header().Get("Access-Control-Expose-Headers")
	for _, want := range []string{"X-AI-Upstream-Error", "X-AI-Resolved-Model", "X-AI-Fallback-From"} {
		if !strings.Contains(strings.ToLower(exposed), strings.ToLower(want)) {
			t.Errorf("跨域回應 Access-Control-Expose-Headers 應包含 %q，實際: %q", want, exposed)
		}
	}
}

func TestBuildAllowedCORSOrigins_ProductionExcludesLocalhost(t *testing.T) {
	t.Setenv("APP_ENV", "production")
	t.Setenv("FLY_APP_NAME", "")
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://nraft.do, * , https://app.nraft.do/")

	origins := buildAllowedCORSOrigins()
	for _, o := range origins {
		if strings.Contains(o, "localhost") || o == "*" {
			t.Errorf("生產環境不應包含 localhost 或萬用 * 來源，實際清單: %v", origins)
		}
	}
	if len(origins) != 2 || origins[0] != "https://nraft.do" || origins[1] != "https://app.nraft.do" {
		t.Errorf("生產環境允許來源不符合預期: %v", origins)
	}
}

func TestSecurityHeadersMiddleware_MainSiteAndPublicIsolation(t *testing.T) {
	r := chi.NewRouter()
	r.Use(securityHeadersMiddleware)
	r.Get("/", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><html><body>OK</body></html>"))
	})
	r.Get("/public/ws-1/demo.html", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'none'")
		_, _ = w.Write([]byte("<h1>Public</h1>"))
	})

	// 1. 主站 HTTPS 請求（透過 X-Forwarded-Proto 或 TLS）應包含完整安全標頭與無 script unsafe-inline 的 CSP
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("缺少 X-Content-Type-Options: nosniff，實際: %q", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("主站缺少 X-Frame-Options: DENY，實際: %q", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Errorf("Referrer-Policy 不符: %q", got)
	}
	if got := rec.Header().Get("Permissions-Policy"); !strings.Contains(got, "camera=()") || !strings.Contains(got, "usb=()") {
		t.Errorf("Permissions-Policy 不符: %q", got)
	}
	if got := rec.Header().Get("Cross-Origin-Opener-Policy"); got != "same-origin-allow-popups" {
		t.Errorf("COOP 標頭不符: %q", got)
	}
	if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains" {
		t.Errorf("HTTPS 請求缺少 HSTS 標頭，實際: %q", got)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatalf("主站 HTML 缺少 Content-Security-Policy")
	}
	// 驗證 script-src 嚴格不含 'unsafe-inline'
	for _, directive := range strings.Split(csp, ";") {
		d := strings.TrimSpace(directive)
		if strings.HasPrefix(d, "script-src ") && strings.Contains(d, "'unsafe-inline'") {
			t.Errorf("script-src 絕不可包含 'unsafe-inline'，實際: %q", d)
		}
	}
	if !strings.Contains(csp, "https://accounts.google.com/gsi/client") {
		t.Errorf("CSP 應允許 Google Identity Services script，實際: %q", csp)
	}

	// 2. 直接 TLS 連線也應加上 HSTS
	tlsReq := httptest.NewRequest(http.MethodGet, "/", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	tlsRec := httptest.NewRecorder()
	r.ServeHTTP(tlsRec, tlsReq)
	if got := tlsRec.Header().Get("Strict-Transport-Security"); got == "" {
		t.Errorf("TLS 請求應加上 Strict-Transport-Security")
	}

	// 3. /public/ 路徑不應被加上 X-Frame-Options，且不覆蓋其既有 CSP
	pubReq := httptest.NewRequest(http.MethodGet, "/public/ws-1/demo.html", nil)
	pubRec := httptest.NewRecorder()
	r.ServeHTTP(pubRec, pubReq)

	if got := pubRec.Header().Get("X-Frame-Options"); got != "" {
		t.Errorf("/public/ 不應由全域中介軟體寫入 X-Frame-Options，實際: %q", got)
	}
	if got := pubRec.Header().Get("Content-Security-Policy"); got != "default-src 'self'; script-src 'none'" {
		t.Errorf("/public/ 自訂 CSP 不應被覆蓋，實際: %q", got)
	}
}

func TestGzipMiddleware_CompressesTextAndSkipsSSEAndPrecompressed(t *testing.T) {
	r := chi.NewRouter()
	r.Use(gzipMiddleware)

	payload := strings.Repeat("Nraft.do knowledge workspace payload ", 30)
	r.Get("/api/v1/data", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"msg":"` + payload + `"}`))
	})
	r.Post("/api/v1/workspaces/ws-1/ai/chat", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("SSE 端點必須支援 http.Flusher")
		}
		_, _ = w.Write([]byte("data: hello\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	})
	r.Get("/events", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = w.Write([]byte("data: event\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	})
	r.Get("/assets/logo.png", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("fake-png-binary"))
	})
	r.Get("/no-content", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	// 1. 一般 JSON 回應應走 Gzip 壓縮並帶 Vary: Accept-Encoding
	req := httptest.NewRequest(http.MethodGet, "/api/v1/data", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("預期 JSON 回應啟用 gzip 壓縮，實際 Content-Encoding=%q", rec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Errorf("缺少 Vary: Accept-Encoding，實際: %q", rec.Header().Get("Vary"))
	}
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("解壓縮 gzip 回應失敗: %v", err)
	}
	unzipped, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !strings.Contains(string(unzipped), payload) {
		t.Errorf("解壓縮內容與預期不符: err=%v", err)
	}

	// 2. /ai/chat SSE 路徑嚴格跳過 Gzip
	sseReq := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", nil)
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseRec := httptest.NewRecorder()
	r.ServeHTTP(sseRec, sseReq)
	if sseRec.Header().Get("Content-Encoding") != "" {
		t.Errorf("/ai/chat 應嚴格跳過 gzip，實際 Content-Encoding=%q", sseRec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(sseRec.Body.String(), "data: hello") {
		t.Errorf("SSE 內容不正確: %q", sseRec.Body.String())
	}

	// 3. 其他回應若設 Content-Type: text/event-stream 也應跳過 Gzip
	evReq := httptest.NewRequest(http.MethodGet, "/events", nil)
	evReq.Header.Set("Accept-Encoding", "gzip")
	evRec := httptest.NewRecorder()
	r.ServeHTTP(evRec, evReq)
	if evRec.Header().Get("Content-Encoding") != "" {
		t.Errorf("text/event-stream 應跳過 gzip，實際 Content-Encoding=%q", evRec.Header().Get("Content-Encoding"))
	}

	// 4. 已壓縮圖片副檔名 (.png) 應跳過 Gzip
	pngReq := httptest.NewRequest(http.MethodGet, "/assets/logo.png", nil)
	pngReq.Header.Set("Accept-Encoding", "gzip")
	pngRec := httptest.NewRecorder()
	r.ServeHTTP(pngRec, pngReq)
	if pngRec.Header().Get("Content-Encoding") != "" {
		t.Errorf(".png 應跳過 gzip，實際 Content-Encoding=%q", pngRec.Header().Get("Content-Encoding"))
	}

	// 5. 204 No Content 不可輸出任何 gzip body 或 Content-Encoding
	ncReq := httptest.NewRequest(http.MethodGet, "/no-content", nil)
	ncReq.Header.Set("Accept-Encoding", "gzip")
	ncRec := httptest.NewRecorder()
	r.ServeHTTP(ncRec, ncReq)
	if ncRec.Code != http.StatusNoContent || ncRec.Header().Get("Content-Encoding") != "" || ncRec.Body.Len() != 0 {
		t.Errorf("204 回應不應被 gzip 壓縮: code=%d encoding=%q bodyLen=%d", ncRec.Code, ncRec.Header().Get("Content-Encoding"), ncRec.Body.Len())
	}
}

func TestStaticFileHandler_DiscoveryCachingHiddenFilesAndSymlinkEscape(t *testing.T) {
	staticDir := t.TempDir()
	outsideDir := t.TempDir()

	writeTestFile := func(base, rel, content string) {
		t.Helper()
		full := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatalf("建立目錄失敗: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatalf("寫入檔案失敗: %v", err)
		}
	}

	writeTestFile(staticDir, "index.html", "<!doctype html><html><body>SPA SHELL</body></html>")
	writeTestFile(staticDir, "assets/app-abc123.js", "console.log('ok');")
	writeTestFile(staticDir, "theme-init.js", "window.__theme='light';")
	writeTestFile(staticDir, "logo.svg", "<svg></svg>")
	writeTestFile(staticDir, "logo.png", "png-logo")
	writeTestFile(staticDir, "apple-touch-icon.png", "png-apple")
	writeTestFile(staticDir, "favicon-32x32.png", "png-32")
	writeTestFile(staticDir, "favicon-16x16.png", "png-16")
	writeTestFile(staticDir, "nimbus-icon-192.png", "png-192")
	writeTestFile(staticDir, "nimbus-icon-512.png", "png-512")
	writeTestFile(staticDir, "robots.txt", "User-agent: *\nAllow: /\n")
	writeTestFile(staticDir, "llms.txt", "# Nraft.do\n")
	writeTestFile(staticDir, ".well-known/ard.json", `{"version":"1.0"}`)
	writeTestFile(staticDir, ".well-known/mcp/server-card.json", `{"name":"nraft"}`)
	writeTestFile(staticDir, ".well-known/secret.json", `{"secret":true}`)
	writeTestFile(staticDir, ".env", "JWT_SECRET=super-secret")
	writeTestFile(staticDir, ".git/config", "[core]")
	writeTestFile(outsideDir, "secret.txt", "OUTSIDE_SECRET")
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(staticDir, "escape.txt")); err != nil {
		t.Fatalf("建立測試 symlink 失敗: %v", err)
	}

	h, closeFn, err := newStaticFileHandler(staticDir)
	if err != nil {
		t.Fatalf("建立 newStaticFileHandler 失敗: %v", err)
	}
	defer func() { _ = closeFn() }()

	// 1. 首頁 "/"：BFCache 友善快取（無 no-store）與 ARD Link header
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / 預期 200，實際 %d", rec.Code)
	}
	cc := rec.Header().Get("Cache-Control")
	if cc != "no-cache, must-revalidate" || strings.Contains(cc, "no-store") {
		t.Errorf("首頁 Cache-Control 應為 'no-cache, must-revalidate' 以支援 BFCache，實際: %q", cc)
	}
	if link := rec.Header().Get("Link"); link != `</.well-known/ard.json>; rel="ard"` {
		t.Errorf("首頁缺少 ARD Link 探索標頭，實際: %q", link)
	}

	// 2. /assets/* 應設定 1 年 immutable 快取
	assetRec := httptest.NewRecorder()
	h.ServeHTTP(assetRec, httptest.NewRequest(http.MethodGet, "/assets/app-abc123.js", nil))
	if assetRec.Code != http.StatusOK || assetRec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("/assets/* 快取設定不符: code=%d cc=%q", assetRec.Code, assetRec.Header().Get("Cache-Control"))
	}

	// 3. /theme-init.js、/logo.svg 與 Nimbus 多尺寸圖示應設定 86400s 快取
	for _, p := range []string{
		"/theme-init.js",
		"/logo.svg",
		"/logo.png",
		"/apple-touch-icon.png",
		"/favicon-32x32.png",
		"/favicon-16x16.png",
		"/nimbus-icon-192.png",
		"/nimbus-icon-512.png",
	} {
		r2 := httptest.NewRecorder()
		h.ServeHTTP(r2, httptest.NewRequest(http.MethodGet, p, nil))
		if r2.Code != http.StatusOK || r2.Header().Get("Cache-Control") != "public, max-age=86400" {
			t.Errorf("%s 快取設定不符: code=%d cc=%q", p, r2.Code, r2.Header().Get("Cache-Control"))
		}
	}

	// 4. SEO / AI / ARD 白名單探索檔：精準 Content-Type 與 3600s 快取，存在的回 200，不存在的回 404（絕不落入 SPA fallback）
	existingDiscovery := map[string]string{
		"/robots.txt":                       "text/plain; charset=utf-8",
		"/llms.txt":                         "text/markdown; charset=utf-8",
		"/.well-known/ard.json":             "application/json; charset=utf-8",
		"/.well-known/mcp/server-card.json": "application/json; charset=utf-8",
	}
	for p, wantCT := range existingDiscovery {
		r3 := httptest.NewRecorder()
		h.ServeHTTP(r3, httptest.NewRequest(http.MethodGet, p, nil))
		if r3.Code != http.StatusOK {
			t.Errorf("%s 預期 200，實際 %d", p, r3.Code)
		}
		if gotCT := r3.Header().Get("Content-Type"); gotCT != wantCT {
			t.Errorf("%s Content-Type 預期 %q，實際 %q", p, wantCT, gotCT)
		}
		if gotCC := r3.Header().Get("Cache-Control"); gotCC != "public, max-age=3600" {
			t.Errorf("%s Cache-Control 預期 public, max-age=3600，實際 %q", p, gotCC)
		}
	}

	missingDiscovery := []string{"/sitemap.xml", "/manifest.webmanifest", "/.well-known/ai-catalog.json"}
	for _, p := range missingDiscovery {
		r4 := httptest.NewRecorder()
		h.ServeHTTP(r4, httptest.NewRequest(http.MethodGet, p, nil))
		if r4.Code != http.StatusNotFound {
			t.Errorf("不存在的探索檔 %s 應回傳 404（絕不落入 SPA index.html），實際 code=%d body=%q", p, r4.Code, r4.Body.String())
		}
		if strings.Contains(r4.Body.String(), "SPA SHELL") {
			t.Errorf("不存在的探索檔 %s 錯誤落入 SPA fallback！", p)
		}
	}

	// 5. 隱藏檔 (.env, .git/config, 未白名單 /.well-known/secret.json) 一律回 404
	for _, p := range []string{"/.env", "/.git/config", "/.well-known/secret.json", "/sub/.hidden"} {
		r5 := httptest.NewRecorder()
		h.ServeHTTP(r5, httptest.NewRequest(http.MethodGet, p, nil))
		if r5.Code != http.StatusNotFound {
			t.Errorf("隱藏檔 %s 應回傳 404，實際 code=%d", p, r5.Code)
		}
	}

	// 6. Symlink 逃逸防護（os.OpenRoot 必阻斷指向靜態目錄外的 symlink，不會洩漏 OUTSIDE_SECRET）
	symRec := httptest.NewRecorder()
	h.ServeHTTP(symRec, httptest.NewRequest(http.MethodGet, "/escape.txt", nil))
	if strings.Contains(symRec.Body.String(), "OUTSIDE_SECRET") {
		t.Fatalf("os.OpenRoot 未阻斷 symlink 逃逸，竟洩漏靜態目錄外檔案內容！")
	}

	// 7. 一般前端 SPA 路由仍正常回傳 index.html
	spaRec := httptest.NewRecorder()
	h.ServeHTTP(spaRec, httptest.NewRequest(http.MethodGet, "/workspace/doc-123", nil))
	if spaRec.Code != http.StatusOK || !strings.Contains(spaRec.Body.String(), "SPA SHELL") {
		t.Errorf("SPA 客戶端路由應正常回傳 index.html，實際 code=%d", spaRec.Code)
	}
}

func TestStaticFileHandler_DocPreviewMetaInjectionAndPrivacy(t *testing.T) {
	staticDir := t.TempDir()
	dataDir := t.TempDir()
	wsID := "ws-ssr-og"
	docsDir := filepath.Join(dataDir, "workspaces", wsID, "docs")
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		t.Fatalf("建立測試文件目錄失敗: %v", err)
	}

	// 使用與真實 frontend/index.html 一致的多行 <meta> 結構
	indexHTML := `<!DOCTYPE html>
<html lang="zh-TW">
  <head>
    <meta charset="UTF-8" />
    <meta
      name="description"
      content="Nimbus 預設描述"
    />
    <meta property="og:title" content="Nimbus — 智慧筆記雲" />
    <meta
      property="og:description"
      content="Nimbus 預設 OG 描述"
    />
    <meta property="og:type" content="website" />
    <meta name="twitter:card" content="summary" />
    <meta name="twitter:title" content="Nimbus — 智慧筆記雲" />
    <meta
      name="twitter:description"
      content="Nimbus 預設 Twitter 描述"
    />
    <title>Nimbus — 智慧筆記雲</title>
  </head>
  <body><div id="app"></div></body>
</html>`
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte(indexHTML), 0644); err != nil {
		t.Fatalf("寫入 index.html 失敗: %v", err)
	}

	writeDoc := func(d model.Document) {
		t.Helper()
		d.WorkspaceID = wsID
		if err := storage.WriteJSONAtomic(filepath.Join(docsDir, d.ID+".json"), d); err != nil {
			t.Fatalf("寫入測試文件 %s 失敗: %v", d.ID, err)
		}
	}

	writeDoc(model.Document{
		ID:                "doc-public-view",
		Title:             "LINE 分享文件標題",
		CollaborationMode: "link_view",
		CoverImage:        "/api/v1/workspaces/" + wsID + "/attachments/att-private",
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "**重點內容** 供 LINE 卡片顯示。"},
		},
	})
	writeDoc(model.Document{
		ID:                "doc-private-secret",
		Title:             "機密內部計畫書-絕不可外洩",
		CollaborationMode: "collaborators_edit",
		IsPublic:          false,
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "機密內容"},
		},
	})
	writeDoc(model.Document{
		ID:                "doc-deleted-public",
		Title:             "已刪除的公開文件標題",
		CollaborationMode: "link_view",
		IsPublic:          true,
		DeletedAt:         1735000000000,
	})

	docHandler := &handler.DocHandler{DataDir: dataDir}
	h, closeFn, err := newStaticFileHandlerWithMeta(staticDir, docHandler.ResolvePublicDocPreviewMeta)
	if err != nil {
		t.Fatalf("建立 newStaticFileHandlerWithMeta 失敗: %v", err)
	}
	defer func() { _ = closeFn() }()

	// 1. 公開文件 GET /doc/{id}：注入文件名稱與完整 OG 標籤，並維持 no-cache, must-revalidate
	pubReq := httptest.NewRequest(http.MethodGet, "https://nraft.do/doc/doc-public-view", nil)
	pubReq.Host = "nraft.do"
	pubRec := httptest.NewRecorder()
	h.ServeHTTP(pubRec, pubReq)

	if pubRec.Code != http.StatusOK {
		t.Fatalf("GET /doc/doc-public-view 預期 200，實際 %d", pubRec.Code)
	}
	if ct := pubRec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("Content-Type 不符: %q", ct)
	}
	if cc := pubRec.Header().Get("Cache-Control"); cc != "no-cache, must-revalidate" {
		t.Errorf("公開文件 Cache-Control 應為 no-cache, must-revalidate，實際: %q", cc)
	}
	if link := pubRec.Header().Get("Link"); link != `</.well-known/ard.json>; rel="ard"` {
		t.Errorf("缺少 ARD Link 標頭，實際: %q", link)
	}
	body := pubRec.Body.String()
	for _, want := range []string{
		`<title>LINE 分享文件標題 - Nimbus</title>`,
		`<meta property="og:title" content="LINE 分享文件標題" />`,
		`<meta property="og:description" content="重點內容 供 LINE 卡片顯示。" />`,
		`<meta property="og:type" content="article" />`,
		`<meta property="og:site_name" content="Nimbus" />`,
		`<meta property="og:url" content="https://nraft.do/doc/doc-public-view" />`,
		`<meta property="og:image" content="https://nraft.do/logo.png" />`,
		`<meta name="twitter:title" content="LINE 分享文件標題" />`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("公開文件 HTML 缺少預期標籤 %s\n實際輸出:\n%s", want, body)
		}
	}

	// 2. 公開文件 HEAD /doc/{id}：應回傳 200 且 body 為空，並回報與 GET 相同的 Content-Length
	headReq := httptest.NewRequest(http.MethodHead, "https://nraft.do/doc/doc-public-view", nil)
	headReq.Host = "nraft.do"
	headRec := httptest.NewRecorder()
	h.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD /doc/doc-public-view 預期 200，實際 %d", headRec.Code)
	}
	if headRec.Body.Len() != 0 {
		t.Errorf("HEAD 回應 body 應為空，實際長度 %d", headRec.Body.Len())
	}
	if headRec.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD 回應缺少 Content-Length")
	}

	// 3. 公開文件透過 /share/{id} 與 /?doc={id} 亦正常注入
	for _, pathURL := range []string{
		"https://nraft.do/share/doc-public-view",
		"https://nraft.do/?doc=doc-public-view",
	} {
		req := httptest.NewRequest(http.MethodGet, pathURL, nil)
		req.Host = "nraft.do"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<meta property="og:title" content="LINE 分享文件標題" />`) {
			t.Errorf("%s 應注入公開文件 og:title，實際 code=%d", pathURL, rec.Code)
		}
	}

	// 4. 私有文件、已刪除文件、不存在文件：回傳預設 index.html，絕不洩漏標題，且 Cache-Control: no-store
	for _, tc := range []struct {
		url           string
		forbiddenText string
	}{
		{"https://nraft.do/doc/doc-private-secret", "機密內部計畫書-絕不可外洩"},
		{"https://nraft.do/?doc=doc-private-secret", "機密內部計畫書-絕不可外洩"},
		{"https://nraft.do/doc/doc-deleted-public", "已刪除的公開文件標題"},
		{"https://nraft.do/doc/doc-missing-404", "LINE 分享文件標題"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		req.Host = "nraft.do"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Errorf("%s 預期 200（SPA index.html），實際 %d", tc.url, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s Cache-Control 應為 no-store，實際 %q", tc.url, cc)
		}
		gotBody := rec.Body.String()
		if !strings.Contains(gotBody, `<title>Nimbus — 智慧筆記雲</title>`) {
			t.Errorf("%s 應回傳預設標題 'Nimbus — 智慧筆記雲'", tc.url)
		}
		if strings.Contains(gotBody, tc.forbiddenText) {
			t.Fatalf("嚴重隱私外洩：%s 回應竟包含 %q", tc.url, tc.forbiddenText)
		}
	}

	// 5. 文件改名（UpdatedAt 更新）但 index.html 檔案時間未變時，帶 If-Modified-Since: index.html ModTime 必回 200 與最新標題而非誤回 304
	indexPath := filepath.Join(staticDir, "index.html")
	indexOldModTime := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(indexPath, indexOldModTime, indexOldModTime); err != nil {
		t.Fatalf("設定 index.html 時間失敗: %v", err)
	}
	renamedUpdatedAt := indexOldModTime.Add(2 * time.Hour)
	writeDoc(model.Document{
		ID:                "doc-public-view",
		Title:             "改名後的最新文件標題",
		CollaborationMode: "link_view",
		UpdatedAt:         renamedUpdatedAt.UnixMilli(),
		Blocks: []model.Block{
			{ID: "b1", Type: "paragraph", Content: "更新後的預覽摘要"},
		},
	})

	imsReq := httptest.NewRequest(http.MethodGet, "https://nraft.do/doc/doc-public-view", nil)
	imsReq.Host = "nraft.do"
	imsReq.Header.Set("If-Modified-Since", indexOldModTime.UTC().Format(http.TimeFormat))
	imsRec := httptest.NewRecorder()
	h.ServeHTTP(imsRec, imsReq)

	if imsRec.Code != http.StatusOK {
		t.Fatalf("文件改名後帶舊 index.html If-Modified-Since 應回傳 200 OK（絕不可誤回 304），實際 %d", imsRec.Code)
	}
	if !strings.Contains(imsRec.Body.String(), `<meta property="og:title" content="改名後的最新文件標題" />`) {
		t.Errorf("200 回應應包含改名後的最新標題，實際:\n%s", imsRec.Body.String())
	}
	if gotLM := imsRec.Header().Get("Last-Modified"); gotLM != renamedUpdatedAt.UTC().Format(http.TimeFormat) {
		t.Errorf("Last-Modified 應反映較新的文件 UpdatedAt (%q)，實際: %q", renamedUpdatedAt.UTC().Format(http.TimeFormat), gotLM)
	}
}

func TestTrustedRealIPMiddleware_PreventsHeaderSpoofing(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.RemoteAddr))
	})
	handler := trustedRealIPMiddleware(next)

	// 1. 預設非受信任代理環境：忽略偽造的 Fly-Client-IP 與 X-Forwarded-For
	t.Setenv("TRUST_PROXY", "")
	t.Setenv("FLY_APP_NAME", "")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/register", nil)
	req.RemoteAddr = "203.0.113.10:54321"
	req.Header.Set("Fly-Client-IP", "1.2.3.4")
	req.Header.Set("X-Forwarded-For", "5.6.7.8")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Body.String() != "203.0.113.10:54321" {
		t.Errorf("未啟用 TRUST_PROXY 時不應信任偽造標頭，預期保留 203.0.113.10:54321，實際: %q", rec.Body.String())
	}

	// 2. Fly.io 環境下優先信任 Fly-Client-IP
	t.Setenv("FLY_APP_NAME", "nraft-prod")
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/auth/register", nil)
	req2.RemoteAddr = "172.16.0.2:12345"
	req2.Header.Set("Fly-Client-IP", "198.51.100.42")
	req2.Header.Set("X-Forwarded-For", "9.9.9.9")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)

	if rec2.Body.String() != "198.51.100.42" {
		t.Errorf("FLY_APP_NAME 啟用時應優先採用 Fly-Client-IP，實際: %q", rec2.Body.String())
	}

	// 3. TRUST_PROXY=true 且無 Fly-Client-IP 時採用 X-Forwarded-For 第一個合法 IP
	t.Setenv("FLY_APP_NAME", "")
	t.Setenv("TRUST_PROXY", "true")
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/auth/register", nil)
	req3.RemoteAddr = "172.16.0.2:12345"
	req3.Header.Set("X-Forwarded-For", "203.0.113.77, 10.0.0.1")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)

	if rec3.Body.String() != "203.0.113.77" {
		t.Errorf("TRUST_PROXY=true 時應採用 X-Forwarded-For 合法 IP，實際: %q", rec3.Body.String())
	}
}

func TestRateLimitMiddleware_Returns429WithRetryAfter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 設定固定時間源以確保測試 100% 確定性（測試中以 nil ctx 避免無意義 ticker，並顯式呼叫 evictIdle 驗證清理機制）
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	limiter := newIPRateLimiterWithClock(nil, 60, 3, func() time.Time { return now })

	r := chi.NewRouter()
	r.Use(trustedRealIPMiddleware)
	r.With(rateLimitMiddleware(limiter)).Post("/api/v1/auth/register", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Setenv("TRUST_PROXY", "")
	t.Setenv("FLY_APP_NAME", "")

	// 前 3 次請求（burst=3）應全部成功
	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", nil)
		req.RemoteAddr = "203.0.113.50:1000"
		// 嘗試偽造不同 X-Forwarded-For 應無法繞過限流
		req.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('0'+i)))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次合法請求預期 200，實際 %d", i, rec.Code)
		}
	}

	// 第 4 次請求超額，必須回傳 429 + Retry-After + JSON error
	req4 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", nil)
	req4.RemoteAddr = "203.0.113.50:1001"
	req4.Header.Set("X-Forwarded-For", "1.1.1.1")
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, req4)

	if rec4.Code != http.StatusTooManyRequests {
		t.Fatalf("超額請求預期 429，實際 %d", rec4.Code)
	}
	if rec4.Header().Get("Retry-After") == "" {
		t.Errorf("429 回應缺少 Retry-After 標頭")
	}
	if !strings.Contains(rec4.Header().Get("Content-Type"), "application/json") || !strings.Contains(rec4.Body.String(), `"error"`) {
		t.Errorf("429 回應應為 JSON 錯誤格式，實際 ct=%q body=%q", rec4.Header().Get("Content-Type"), rec4.Body.String())
	}

	// 不同 IP 擁有獨立配額，不受影響
	otherReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", nil)
	otherReq.RemoteAddr = "203.0.113.99:2000"
	otherRec := httptest.NewRecorder()
	r.ServeHTTP(otherRec, otherReq)
	if otherRec.Code != http.StatusOK {
		t.Errorf("不同 IP 應享有獨立配額，實際狀態碼 %d", otherRec.Code)
	}

	// 時間前進 2 秒後（60/min = 1 token/sec），原本受限 IP 應恢復放行
	now = now.Add(2 * time.Second)
	recoverReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", nil)
	recoverReq.RemoteAddr = "203.0.113.50:1002"
	recoverRec := httptest.NewRecorder()
	r.ServeHTTP(recoverRec, recoverReq)
	if recoverRec.Code != http.StatusOK {
		t.Errorf("令牌補充後應恢復放行，實際狀態碼 %d", recoverRec.Code)
	}

	// 驗證過期 bucket 回收不會洩漏記憶體
	limiter.evictIdle(now.Add(rateLimitIdleTTL + time.Minute))
	limiter.mu.Lock()
	remaining := len(limiter.buckets)
	limiter.mu.Unlock()
	if remaining != 0 {
		t.Errorf("超過閒置 TTL 後預期清理所有 bucket，實際殘留 %d 筆", remaining)
	}

	// 驗證帶背景清理 goroutine 的實例在 ctx cancel 後可正常啟動與結束（-race 檢測）
	bgLimiter := newIPRateLimiter(ctx, 30, 10)
	if ok, _ := bgLimiter.Allow("203.0.113.1"); !ok {
		t.Errorf("新建背景清理限流器首次請求應放行")
	}
}
