# Nimbus — 任何想法，都在雲裡。

> **智慧筆記雲 —— 隨想、協作、AI 輔助**｜免維護外部資料庫、單機 256MB RAM（13 MB Docker 映像檔）即可 24 小時穩定自託管的現代區塊知識庫與協作工作區——結合零鎖快取、SQLite FTS5 全文索引、極致拆包首屏、企業級安全防禦、**Glow AI 助理**與 Agentic Web（MCP / ARD / `llms.txt` / WebMCP）原生支援。
>
> **Nimbus — All your ideas, in the cloud. Intelligent Cloud Notes for spontaneous capture, collaboration & Glow AI assistance** — built with Go 1.26 and Preact 10 (13 MB container image): POSIX atomic file storage + lock-free `UserCache`/`MetaCache` + embedded pure-Go SQLite FTS5 self-healing index + Cloudflare R2 write-behind backup + dynamic Open Graph `/doc/{id}` link previews + SMTP/Resend Magic Link invites + D3 knowledge graph/mindmap + unified Kanban tasks & continuous multi-month calendar + resilient BYOK/OpenRouter Glow AI assistant + MCP Server (`/api/v1/mcp`), ARD v0.91, `llms.txt` & WebMCP + Lighthouse 5×100.

- **線上體驗 Live Demo**：[https://nraft-docs-rebecca.fly.dev](https://nraft-docs-rebecca.fly.dev)
- **GitHub 儲存庫 Repository**：[https://github.com/gjellerup1857/Nimbus](https://github.com/gjellerup1857/Nimbus)
- **AI Agent 探索入口**：[`/llms.txt`](https://nraft-docs-rebecca.fly.dev/llms.txt) · [`/.well-known/ard.json`](https://nraft-docs-rebecca.fly.dev/.well-known/ard.json) · [`/.well-known/mcp/server-card.json`](https://nraft-docs-rebecca.fly.dev/.well-known/mcp/server-card.json)

---

## 解決什麼問題與產品價值 What Problem It Solves & Value Delivered

- **解決什麼問題（Problem Solved）**：
  - 傳統雲端知識庫高度依賴重型外部資料庫與肥大富文本框架，自託管成本高、首屏緩慢、資料易遭平台鎖定。
  - 常見工具在中文 IME 組字、深層 Page-in-Page 子文件、跨文件任務日曆整合、OpenRouter 免費 AI 模型不穩定性，以及與外部 AI Agent（MCP / ARD / `llms.txt`）互通時常出現體驗斷層與資安缺口。
- **產生什麼價值（Value Delivered）**：
  - **極致輕量與零外部資料庫維運**：採「POSIX 原子檔案儲存（`os.Rename` + 0-alloc 分片鎖）＋ 嵌入式純 Go SQLite Schema v3（FTS5 trigram + `sub_doc_refs` + `doc_attachments_idx` + IdleTTL/LRU 連線回收與自癒）＋ Cloudflare R2 Write-Behind 雲端備援」架構，單機 **256MB RAM** 容器（實測映像檔僅 **13 MB**）即可常駐運行。
  - **實測高吞吐效能與 Lighthouse 全指標滿分**：
    - **後端實測基準加速**：零鎖 `UserCache`（`atomic.Pointer`）＋ Write-Through `MetaCache` 使 Auth/Workspace Middleware 達 **102.1x** 加速（線上實測熱回應 `~0.6 ms`）；SQLite `sub_doc_refs` 子頁反查 **558.3x**、FTS5 全文索引 **66.4x**、工作區清單 **86.3x**、垃圾桶查詢 **51.7x**。
    - **前端首屏極致瘦身與 Lighthouse 5×100**：三層動態拆包使未登入首屏入口縮減至 **18.75 kB JS / 18.05 kB CSS**（gzip 合計 **21.68 kB**），搭配條件 Gzip 與 `/assets/*` `immutable` 快取，正式環境實測 **Lighthouse Desktop 5×100**（Performance 100 / Accessibility 100 / Best Practices 100 / SEO 100 / Agentic Browsing 100，FCP/LCP `0.2s`、CLS `0`）。
  - **企業級安全防禦（已知安全缺陷清零）**：嚴格無 `script-src 'unsafe-inline'` 之 CSP、HSTS / COOP / `nosniff` / `X-Frame-Options: DENY`、Go 1.26 `os.OpenRoot` 防 symlink 逃逸、共用 `internal/netutil` SSRF + DNS Rebinding 防護（零內網 IP Oracle）、Token-Bucket 限流與 `TrustedRealIP`、JWT 單帳號 `TokenVersion` 撤銷、附件前 512B MIME 嗅探、前後端 0 依賴漏洞。

---

## 核心功能 Highlights

- **零肥大框架區塊編輯器**：原生 `contentEditable` + Preact Signals 驅動，專為中文 IME 組字提供防抖保護；支援拖曳排序、行內文字色票與多樣化文字樣式、Page-in-Page 卡片與深層子文件、折疊清單（Toggle）、Callout、程式碼區塊（50KB ReDoS 防護）、表格公式（整表共享快取求值）、Mermaid 圖表、TeX 公式、簡報模式、連結預覽卡片與 4 頁籤大綱／搜尋取代／附件／任務檢查器。
- **原子化資料夾排序與多視圖同步**：支援側邊欄資料夾上下半區幾何落點拖曳重排，前後端同構嚴格弱序演算法與序列化合併佇列確保跨分頁、檔案總管與行動端順序 100% 一致；支援內文 `#標籤` 全鏈路同步與側邊欄分區垂直拖拉調整。
- **視覺化關聯探索**：以樹搖優化後的 D3.js (`d3-force` / `d3-hierarchy`) 按需載入即時互動式**雙向連結知識圖譜**與**層級心智圖**。
- **統一任務看板與連續多月行事曆**：自動彙整跨文件待辦事項（SQL 下推篩選），提供多欄拖曳看板（TasksHub Kanban）與雙欄每日筆記時間軸（Calendar Hub），並具備連續多月月曆跨月去重與再次點擊取消選中互動，順暢瀏覽與篩選每日筆記和跨月任務。
- **Glow AI 助理與 Agentic Web 生態整合**：
  - **Glow AI 助理（BYOK 與 OpenRouter 免費模型韌性支援）**：相容 OpenRouter / Gemini（`x-goog-api-key` Header）/ OpenAI / 本地 Ollama；針對 `openrouter/free` 與 `:free` 模型內建非對話模型淨化、SSE 首包預讀攔截、同模型自癒與跨免費模型智慧備援。
  - **標準 MCP Server（`/api/v1/mcp`）**：透過 JSON-RPC 2.0 讓外部 AI 編碼代理與桌面客戶端安全檢索與讀寫知識庫。
  - **完整 Agentic Browsing 支援**：提供合規 [`/llms.txt`](frontend/public/llms.txt)、通過 ARD v0.91 零錯誤驗證的 [`/.well-known/ard.json`](frontend/public/.well-known/ard.json)（同步掛載 `/.well-known/ai-catalog.json` 與 MCP Server Card）、Schema.org JSON-LD 與漸進式 **WebMCP**（`navigator.modelContext`）。
- **插件架構與沙箱擴充**：內建 10+ 官方精選插件與獨立沙箱 **職涯資產庫（Career Asset Vault）**（獨立 `vault.sqlite` + FTS5 + 零幻覺履歷編譯與 ATS 列印，未啟用首屏 0 KB 載入）。
- **一鍵靜態站點發布與動態 Open Graph 社群預覽**：
  - 全站分享連結與瀏覽器文件網址統一採標準路徑 `/doc/{id}`（含區塊錨點 `/doc/{id}#block={blockId}`，並 100% 向後相容舊 `/#doc=` 與 `/#/share/` 連結）；後端為公開／連結分享文件即時注入 `<title>`、Open Graph（`og:title` / `og:description` / `og:url` / `og:image`）與 Twitter Card 標籤（並以 `doc.UpdatedAt` 防止改名後誤中 `304`），分享至 LINE / Slack / Discord 即刻顯示文件名稱與純文字摘要；私有與已刪除文件嚴格隱藏標題並回傳 `Cache-Control: no-store`。
  - 單篇筆記或資料夾可一鍵編譯為零外連 CDN、純內聯 CSS 且內建 OG / Twitter 標籤的獨立靜態 HTML（`nraft-render-v4`），支援本機安全公開路由（`os.OpenRoot`）與 Cloudflare R2 全球分發。
- **多租戶工作區 Magic Link 郵件邀請（SMTP / Resend 雙通道）**：支援 `MAIL_PROVIDER` 路由（Gmail / 通用 SMTP STARTTLS 587 / TLS 465 與 Resend REST API 自動備援）、RFC 2047 寄件人編碼與 `SMTP_USER` 自動推導、無吞錯真實診斷日誌，以及前端寄信失敗雙主題警告回饋與一鍵複製 Magic Link。
- **多端 RWD 與雙主題**：淺色（`only light` 鎖定防行動瀏覽器強制反黑）／深色雙主題、6 組強調色與五斷點響應式介面，外移 [`theme-init.js`](frontend/public/theme-init.js) 達成零閃爍並相容嚴格 CSP。

---

## 技術架構 Architecture

- **前端（`frontend/`）**：Preact 10 + `@preact/signals` + TypeScript 5.7 + Vite 6（`manualChunks` + 三層路由懶載入）+ SCSS（`:is()` 精簡與首屏獨立 `auth-shell.scss`）+ D3.js v7 + IndexedDB。
- **後端（`backend/`）**：Go 1.26（`os.OpenRoot`）+ `chi/v5` + `golang-jwt/jwt/v5` + `modernc.org/sqlite`（純 Go 無 CGO，Schema v3 含 FTS5 trigram 與關聯反查表）+ `aws-sdk-go-v2/service/s3`（Cloudflare R2 Write-Behind 佇列同步）+ `internal/netutil` 共用安全網路庫。
- **資料持久化**：多租戶工作區檔案隔離（`data/workspaces/{ws_id}/docs/*.json`、`meta.json`、`graph.json`、`index.sqlite`），無需任何外部資料庫伺服器。
- **自動化測試與基準防護網**：
  - 後端：9 個測試套件全數通過 `go test -race -count=1 ./...` 與 `go vet ./...`，涵蓋資安對抗（SSRF / Symlink / 路徑穿越 / 限流 / 隱私隔離 / 工作階段撤銷）、併發與前後對照效能 Benchmarks。
  - 前端：Vitest **148 個測試套件（991 項測試）** 全數通過，涵蓋 Tier 1–4 功能回歸、安全／ReDoS 對抗與效能測試，且 `npm audit` 0 漏洞。

---

## 本地快速啟動 Quick Start

### 1. 啟動 Go 後端伺服器
```bash
cd backend
# 預設監聽 http://localhost:8080，資料儲存於 backend/data
go run ./cmd/server/main.go
```

### 2. 啟動 Preact 前端開發伺服器
```bash
cd frontend
npm install
# 預設監聽 http://localhost:5173
npm run dev
```

瀏覽器造訪 `http://localhost:5173` 即可註冊工作區體驗 Nimbus 的區塊編輯、`@` 雙向連結、D3 知識圖譜／心智圖、看板任務、連續多月行事曆、一鍵靜態站發布與 **Glow** AI 助理。

---

## 生產構建與雲端部署 Production & Deployment

詳細環境變數與平台 Secrets 設定請參閱 [DEPLOYMENT_GUIDE.md](DEPLOYMENT_GUIDE.md)。

### Docker 單容器（前後端合一，映像實測 `13 MB`）
```bash
docker build -t nimbus .
docker run -p 8080:8080 -e JWT_SECRET="$(openssl rand -hex 32)" -v nimbus_data:/app/data nimbus
```

### Fly.io 一鍵部署（256MB RAM + 持久化磁碟）
專案已內附 [fly.toml](fly.toml)（設定 256MB RAM 與 `/app/data` 持久化掛載）：
```bash
flyctl deploy --remote-only
```

### 手動分別編譯與測試
```bash
# 前端建置與全套測試（148 suites / 991 tests）
cd frontend && npm test && npm run build

# 後端競態測試、靜態檢查與無 CGO 編譯
cd backend && go test -race -count=1 ./... && go vet ./...
CGO_ENABLED=0 go build -ldflags="-w -s" -o nimbus-server ./cmd/server/main.go
./nimbus-server
```

---

## 作者與授權 Author & License

- **Author**: [gjellerup1857](https://github.com/gjellerup1857)
- **Live Demo**: [https://nraft-docs-rebecca.fly.dev](https://nraft-docs-rebecca.fly.dev)
- **Repository**: [https://github.com/gjellerup1857/Nimbus](https://github.com/gjellerup1857/Nimbus)
