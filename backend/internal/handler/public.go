package handler

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// isBlockedPublicFirstSegment 精準阻擋工作區內部系統目錄與檔案名稱，同時允許合法公開檔如 docs-intro.html
func isBlockedPublicFirstSegment(seg string) bool {
	lower := strings.ToLower(strings.TrimSpace(seg))
	switch lower {
	case "", ".", "..", "docs", "attachments", "meta.json", "graph.json", "reminders.json", "index.sqlite", "index.sqlite-wal", "index.sqlite-shm":
		return true
	}
	return strings.HasSuffix(lower, ".sqlite") || strings.HasSuffix(lower, ".sqlite-wal") || strings.HasSuffix(lower, ".sqlite-shm")
}

// NewPublicHandler 建立處理 /public/* 靜態發布內容的 HTTP Handler
// 採用 Go 1.26 os.OpenRoot 徹底鎖死目錄邊界防範 Symlink 逃逸，防止目錄清單外洩並設置安全標頭
func NewPublicHandler(absDataDir string) http.Handler {
	return http.StripPrefix("/public/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := strings.ReplaceAll(r.URL.Path, "\\", "/")
		if strings.Contains(rawPath, "..") || strings.ContainsRune(rawPath, '\x00') {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		cleanPath := strings.TrimPrefix(path.Clean("/"+rawPath), "/")
		parts := strings.SplitN(cleanPath, "/", 2)
		if len(parts) < 2 {
			http.NotFound(w, r)
			return
		}
		wsID := parts[0]
		subPath := strings.TrimPrefix(parts[1], "/")

		// 1. wsID 安全校驗：不得為空且必須符合嚴格安全識別字白名單
		if !isSafeDocID(wsID) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		// 2. subPath 精準安全防護：阻擋路徑穿越與對內部私密系統目錄／檔案的未授權窺探，但不誤殺 docs-intro.html 等合法公開檔
		if subPath == "" || strings.Contains(subPath, "..") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		firstSeg := strings.SplitN(subPath, "/", 2)[0]
		if isBlockedPublicFirstSegment(firstSeg) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		basePublicDir := filepath.Clean(filepath.Join(absDataDir, "workspaces", wsID, "public"))

		// 3. 使用 Go 1.26 os.OpenRoot 嚴格鎖定目錄根邊界，於作業系統層徹底阻斷 Symlink 逃逸與路徑穿越
		root, err := os.OpenRoot(basePublicDir)
		if err != nil {
			if os.IsNotExist(err) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		defer root.Close()

		targetRel := subPath
		info, err := root.Stat(targetRel)
		if err != nil {
			if os.IsNotExist(err) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		// 4. 防禦 Directory Listing（目錄清單外洩）：僅允許顯式存在的 index.html
		if info.IsDir() {
			indexCandidate := path.Join(targetRel, "index.html")
			indexInfo, indexErr := root.Stat(indexCandidate)
			if indexErr != nil || indexInfo.IsDir() {
				http.NotFound(w, r)
				return
			}
			targetRel = indexCandidate
			info = indexInfo
		}

		f, err := root.Open(targetRel)
		if err != nil {
			if os.IsNotExist(err) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		defer f.Close()

		// 快取控制與基礎安全防禦標頭
		w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")

		// 內容型態 Content-Type 與防 XSS 安全標頭設置
		lower := strings.ToLower(targetRel)
		switch {
		case strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: data:; style-src 'self' 'unsafe-inline' https:; font-src 'self' https: data:; script-src 'none'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		case strings.HasSuffix(lower, ".css"):
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		case strings.HasSuffix(lower, ".js"):
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		case strings.HasSuffix(lower, ".json"):
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		case strings.HasSuffix(lower, ".svg"):
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", "attachment")
		}

		http.ServeContent(w, r, path.Base(targetRel), info.ModTime(), f)
	}))
}
