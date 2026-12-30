# 🚀 Nimbus 雲端部署指南

**Nimbus**（智慧筆記雲 —— 隨想、協作、AI 輔助，任何想法，都在雲裡。）採用 **Go 輕量後端 + Preact 10 極速前端 + Cloudflare R2 持久化儲存** 架構，後端二進位檔體積約 15MB 左右，記憶體佔用低，適合部署在各大容器與雲端平台。

> ⚠️ **資安重要提醒（交付與公開前必讀）**
> 1. 本文件中的所有存取金鑰、帳號 ID 與 Webhook／郵件金鑰均應使用**環境變數或平台 Secrets** 注入，**嚴禁**在任何 Markdown 文件、程式碼或 Docker 映像檔中寫入真實憑證。
> 2. 本地開發如需環境變數，請複製 [backend/.env.example](backend/.env.example) 為 `backend/.env`（已納入 `.gitignore` 與 `.dockerignore`，不會被 Git 追蹤或打包）。
> 3. 對外提供給客戶或公開儲存庫前，請務必先輪換測試期間使用過的金鑰並透過平台 Secrets 重新注入。

---

## 🏆 推薦平台對比

| 平台 | 免費額度參考 | 常駐 / 休眠特性 | 適合情境 |
| :--- | :--- | :---: | :--- |
| **Google Cloud Run** | 每月固定免費請求與計費額度 | 按請求秒級喚醒（支援 min-instances） | 彈性流量與無伺服器容器 |
| **Zeabur** | 視方案額度 | 常駐不休眠 | 快速 Git 連結部署 |
| **Fly.io** | 依方案配置 VM 與 Persistent Volume | 支援常駐不休眠 + `/app/data` 磁碟掛載 | 本專案預設搭配 `fly.toml` 方案 |
| **Render** | 免費方案資源有限 | 閒置會休眠 | 輕量測試環境 |

---

## 🔒 必要環境變數清單

無論部署至哪一個平台，皆應透過 **平台 Secrets / Environment Variables** 注入以下設定（切勿明文寫入 `fly.toml`、`Dockerfile` 或版控檔案）：

### 1. 基礎服務與認證（強烈建議於正式環境設定）
- `PORT`：`8080`
- `DATA_DIR`：`/app/data`（建議掛載持久化磁碟）
- `STATIC_DIR`：`/app/dist`
- `JWT_SECRET`：`<請產生至少 32 位以上的高強度隨機字串，例如 openssl rand -hex 32>`

### 2. Cloudflare R2 物件儲存與發布
支援以下任一常見命名（後端會依序讀取環境變數）：
- `CF_R2_ACCOUNT_ID`（或 `R2_ACCOUNT_ID`）：`<你的 Cloudflare Account ID>`
- `CF_R2_ACCESS_KEY_ID`（或 `R2_ACCESS_KEY_ID`）：`<你的 R2 Access Key ID>`
- `CF_R2_SECRET_ACCESS_KEY`（或 `R2_SECRET_ACCESS_KEY`）：`<你的 R2 Secret Access Key>`
- `CF_R2_BUCKET_NAME`（或 `R2_BUCKET_NAME`）：`<你的 R2 Bucket 名稱>`
- `CF_R2_PUBLIC_URL`（或 `R2_PUBLIC_URL`）：`https://<你的 R2 Public Bucket 或自訂公開網域>`

### 3. 郵件寄送服務（選配，供邀請／通知使用）

後端支援以下兩種正式寄信模式，可透過 `MAIL_PROVIDER`（`smtp` / `resend` / 留空自動）控制路由，並支援 `MAIL_FROM` 全域覆寫寄件人：

#### 模式 1：Gmail / 通用 SMTP（免自有網域推薦，方案 B）
適合尚無自有發信網域的團隊，可直接使用 Gmail 搭配 Google 應用程式密碼（需先開啟 Google 帳號兩步驟驗證）或其他標準 SMTP 伺服器：
- `MAIL_PROVIDER=smtp`（明確指定走 SMTP，避免殘留未驗證的 `RESEND_API_KEY` 造成多餘請求）
- `SMTP_HOST=smtp.gmail.com`
- `SMTP_PORT=587`（支援 STARTTLS `587` 或 Implicit TLS `465`）
- `SMTP_USER=<你的 Gmail 信箱>`
- `SMTP_PASS=<16 位 Google 應用程式密碼（不含空格）>`
- `SMTP_FROM`（選填，例如 `Nimbus 團隊 <你的 Gmail 信箱>`；若未設定且 `SMTP_USER` 為合法信箱，後端將自動以 `Nimbus 團隊 <SMTP_USER>` 作為寄件人）
- `MAIL_FROM`（選填，全域寄件人覆寫，優先於 `SMTP_FROM`）

#### 模式 2：Resend API（適合自有已驗證網域）
適合已擁有自有網域並完成 DNS 驗證的正式環境：
- `MAIL_PROVIDER=resend`（選填；留空時後端會依已設定的憑證自動判斷）
- `RESEND_API_KEY=<你的 Resend API Key>`
- `RESEND_FROM="Nimbus 團隊 <invitations@你的已驗證網域>"`（或使用 `MAIL_FROM` / `SMTP_FROM`）

> ⚠️ **Resend 發信網域提醒**：使用 Resend 寄信給外部收件人前，必須先在 https://resend.com/domains 完成發信網域 DNS（SPF/DKIM）驗證；未驗證網域時 Resend 會回傳 `403 validation_error`，而預設沙盒寄件人 `onboarding@resend.dev` 僅允許寄送到 Resend 帳號本人信箱。

---

## ☁️ 方案 A：使用 Fly.io 部署（搭配專案內 `fly.toml`）

1. 安裝並登入 [Fly.io CLI (`flyctl`)](https://fly.io/docs/hands-on/install-flyctl/)。
2. 透過 `flyctl secrets set` 注入基礎與 R2 敏感憑證（不留存於檔案中）：
   ```bash
   flyctl secrets set \
     JWT_SECRET="$(openssl rand -hex 32)" \
     CF_R2_ACCOUNT_ID="<你的 Account ID>" \
     CF_R2_ACCESS_KEY_ID="<你的 R2 Access Key ID>" \
     CF_R2_SECRET_ACCESS_KEY="<你的 R2 Secret Access Key>" \
     CF_R2_BUCKET_NAME="<你的 Bucket 名稱>" \
     CF_R2_PUBLIC_URL="https://<你的公開網域>"
   ```
3. 依所選寄信模式設定郵件 Secrets（二選一）：
   - **模式 1：切換或啟用 Gmail / 通用 SMTP（免自有網域推薦）**
     ```bash
     flyctl secrets set \
       MAIL_PROVIDER="smtp" \
       SMTP_HOST="smtp.gmail.com" \
       SMTP_PORT="587" \
       SMTP_USER="<你的 Gmail 信箱>" \
       SMTP_PASS="<16 位 Google 應用程式密碼（不含空格）>" \
       SMTP_FROM="Nimbus 團隊 <你的 Gmail 信箱>"
     ```
     若先前曾設定過未驗證的 `RESEND_API_KEY`，建議一併移除以避免殘留憑證：
     ```bash
     flyctl secrets unset RESEND_API_KEY
     ```
   - **模式 2：使用 Resend API（自有已驗證網域）**
     ```bash
     flyctl secrets set \
       MAIL_PROVIDER="resend" \
       RESEND_API_KEY="<你的 Resend API Key>" \
       RESEND_FROM="Nimbus 團隊 <invitations@你的已驗證網域>"
     ```
4. 部署應用程式：
   ```bash
   flyctl deploy --remote-only
   ```

---

## 🥇 方案 B：Google Cloud Run 部署步驟

### 步驟 1：建立私有儲存庫並推送程式碼
1. 在 GitHub 建立 **Private（私有）** Repository。
2. 推送不包含 `.env` 與真實金鑰的程式碼。

### 步驟 2：在 Google Cloud Run 建立服務
1. 前往 [Google Cloud Console (Cloud Run)](https://console.cloud.google.com/run) ➔ **建立服務 (Create Service)**。
2. 連結儲存庫或使用原始碼構建，構建類型選擇 **Dockerfile**（`/Dockerfile`）。

### 步驟 3：設定服務參數
- **區域 (Region)**：依主要使用者位置選擇（如 `asia-east1` 或 `asia-northeast1`）。
- **驗證**：對外網頁服務需允許未驗證叫用（應用層由系統 JWT 控制權限）。
- **縮放設定**：建議設定 `Max instances` 上限以控制成本。

### 步驟 4：透過「變數與密碼 (Variables & Secrets)」注入環境變數
建議使用 **Google Secret Manager** 掛載敏感欄位（`JWT_SECRET`、`CF_R2_ACCESS_KEY_ID`、`CF_R2_SECRET_ACCESS_KEY`、`RESEND_API_KEY`、`SMTP_PASS`），一般設定如 `PORT=8080` 可置於一般環境變數。

### 步驟 5：部署完成
建置完成後即可取得 Cloud Run HTTPS 服務網址；日後建議透過平台 Secrets 管理進行金鑰輪換。
