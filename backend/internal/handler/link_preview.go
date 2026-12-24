package handler

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"nraft.do/backend/internal/netutil"
)

// LinkPreviewHandler 負責安全抓取外部網頁的 Open Graph / HTML Metadata 預覽資訊
// 嚴格執行 SSRF 防護（阻斷非 http/https、內網 IP、Link-Local、Loopback 與 DNS Rebinding），並支援安全重導向驗證
type LinkPreviewHandler struct {
	AllowLoopbackForTest bool
}

// LinkPreviewResult 回傳給前端連結卡片的結構化網頁預覽資訊
type LinkPreviewResult struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Image       string `json:"image,omitempty"`
	Favicon     string `json:"favicon,omitempty"`
	SiteName    string `json:"siteName,omitempty"`
	Fetched     bool   `json:"fetched"`
	Error       string `json:"error,omitempty"`
}

const (
	linkPreviewMaxBodyBytes = 512 * 1024 // 僅讀取前 512KB，足以覆蓋所有 <head> Metadata 並避免記憶體耗盡
	linkPreviewTimeout      = 6 * time.Second
	linkPreviewMaxRedirects = 5
)

var (
	reHeadCloseTag = regexp.MustCompile(`(?is)</head\s*>`)
	reTitleTag     = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	reMetaTag      = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	reLinkTag      = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	reHTMLAttr     = regexp.MustCompile(`(?is)([a-zA-Z0-9:_-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	reWhitespace   = regexp.MustCompile(`\s+`)
)

func (h *LinkPreviewHandler) previewValidateOptions() netutil.ValidateOptions {
	return netutil.ValidateOptions{
		AllowHTTP:         true,
		RequireHTTPS:      false,
		AllowLocalhost:    h.AllowLoopbackForTest,
		BlockPrivateHosts: true,
	}
}

// ValidatePreviewURL 委託 netutil.ValidateExternalURL 執行嚴格 SSRF 檢核，絕不洩漏內網 IP 細節
func (h *LinkPreviewHandler) ValidatePreviewURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("連結網址不得為空")
	}
	parsed, err := netutil.ValidateExternalURL(trimmed, h.previewValidateOptions())
	if err != nil {
		if errors.Is(err, netutil.ErrInvalidURL) {
			return nil, fmt.Errorf("無效的網址格式")
		}
		return nil, fmt.Errorf("SSRF 防護：%w", netutil.ErrBlockedAddress)
	}
	return parsed, nil
}

func (h *LinkPreviewHandler) newSafePreviewClient() *http.Client {
	opts := h.previewValidateOptions()
	checkRedirect := func(redirectReq *http.Request, via []*http.Request) error {
		if len(via) >= linkPreviewMaxRedirects {
			return netutil.ErrTooManyRedirects
		}
		redirectReq.Header.Del("Authorization")
		redirectReq.Header.Del("Cookie")
		redirectReq.Header.Del("Proxy-Authorization")
		if redirectReq.URL == nil {
			return netutil.ErrInvalidURL
		}
		if _, vErr := h.ValidatePreviewURL(redirectReq.URL.String()); vErr != nil {
			return vErr
		}
		return nil
	}
	// 生產模式直接複用進程級 netutil.SafeTransport() Keep-Alive 連線池；測試模式才啟用獨立 allowLocalhost Transport
	return netutil.NewSafeClientWithOptions(linkPreviewTimeout, 0, 0, opts, checkRedirect)
}

// FetchSafePublicPage 執行嚴格 SSRF 防護並安全抓取公開網頁內容（防 DNS Rebinding、6 秒逾時、最多 5 次逐跳重導向驗證與位元組上限）
func (h *LinkPreviewHandler) FetchSafePublicPage(ctx context.Context, rawURL string, maxBytes int64) (body []byte, finalURL string, statusCode int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		maxBytes = linkPreviewMaxBodyBytes
	}

	validatedURL, err := h.ValidatePreviewURL(rawURL)
	if err != nil {
		return nil, "", 0, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, linkPreviewTimeout)
	defer cancel()

	client := h.newSafePreviewClient()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, validatedURL.String(), nil)
	if err != nil {
		return nil, "", 0, err
	}
	httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 NraftLinkPreview/1.0")
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	httpReq.Header.Set("Accept-Language", "zh-TW,zh;q=0.9,en-US;q=0.8,en;q=0.7")

	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, netutil.ErrBlockedAddress) {
			return nil, "", 0, fmt.Errorf("SSRF 防護：%w", netutil.ErrBlockedAddress)
		}
		return nil, "", 0, err
	}
	defer resp.Body.Close()

	resolvedURL := validatedURL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		resolvedURL = resp.Request.URL.String()
	}

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if readErr != nil && len(bodyBytes) == 0 {
		return nil, resolvedURL, resp.StatusCode, readErr
	}
	return bodyBytes, resolvedURL, resp.StatusCode, nil
}

// FetchPreview 抓取指定網頁的標題、摘要、封面圖與 Favicon (POST /api/v1/link-preview)
func (h *LinkPreviewHandler) FetchPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := decodeJSON(w, r, 16*1024, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "無效的請求格式")
		return
	}

	validatedURL, err := h.ValidatePreviewURL(req.URL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	fallback := buildFallbackLinkPreview(validatedURL)

	ctx, cancel := context.WithTimeout(r.Context(), linkPreviewTimeout)
	defer cancel()

	client := h.newSafePreviewClient()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, validatedURL.String(), nil)
	if err != nil {
		writeOK(w, fallback)
		return
	}
	httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 NraftLinkPreview/1.0")
	httpReq.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	httpReq.Header.Set("Accept-Language", "zh-TW,zh;q=0.9,en-US;q=0.8,en;q=0.7")

	resp, err := client.Do(httpReq)
	if err != nil {
		// 若重導向或連線命中 SSRF 防護，以 400 明確拒絕且絕不洩漏內網 IP
		if errors.Is(err, netutil.ErrBlockedAddress) || strings.Contains(err.Error(), "SSRF 防護") {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("SSRF 防護：%s", netutil.ErrBlockedAddress.Error()))
			return
		}
		log.Printf("[LinkPreview Warning] fetch %s failed: %v", validatedURL.Host, err)
		fallback.Error = "無法連線至目標網頁，已使用網址預設顯示"
		writeOK(w, fallback)
		return
	}
	defer resp.Body.Close()

	finalURL := validatedURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}

	if resp.StatusCode >= 400 {
		fallback.Error = fmt.Sprintf("目標網站回傳狀態碼 %d，已使用網址預設顯示", resp.StatusCode)
		writeOK(w, fallback)
		return
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "image/") {
		res := buildFallbackLinkPreview(validatedURL)
		res.Image = validatedURL.String()
		res.Fetched = true
		writeOK(w, res)
		return
	}
	if ct != "" && !strings.Contains(ct, "text/html") && !strings.Contains(ct, "application/xhtml") && !strings.Contains(ct, "text/plain") {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		res := buildFallbackLinkPreview(validatedURL)
		res.Fetched = true
		writeOK(w, res)
		return
	}

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, linkPreviewMaxBodyBytes))
	if readErr != nil && len(bodyBytes) == 0 {
		fallback.Error = "讀取目標網頁內容失敗"
		writeOK(w, fallback)
		return
	}

	parsedMeta := parseHTMLMetadata(string(bodyBytes), finalURL)
	result := LinkPreviewResult{
		URL:         validatedURL.String(),
		Title:       parsedMeta.Title,
		Description: parsedMeta.Description,
		Image:       parsedMeta.Image,
		Favicon:     parsedMeta.Favicon,
		SiteName:    parsedMeta.SiteName,
		Fetched:     true,
	}
	if result.Title == "" {
		result.Title = fallback.Title
	}
	if result.Favicon == "" {
		result.Favicon = fallback.Favicon
	}
	if result.SiteName == "" {
		result.SiteName = fallback.SiteName
	}

	writeOK(w, result)
}

func buildFallbackLinkPreview(u *url.URL) LinkPreviewResult {
	host := u.Hostname()
	displayHost := strings.TrimPrefix(host, "www.")
	title := displayHost
	if trimmedPath := strings.Trim(u.Path, "/"); trimmedPath != "" {
		lastSeg := path.Base(trimmedPath)
		if decoded, err := url.PathUnescape(lastSeg); err == nil && strings.TrimSpace(decoded) != "" {
			lastSeg = decoded
		}
		if len([]rune(lastSeg)) > 2 && len([]rune(lastSeg)) <= 80 && lastSeg != "index.html" {
			title = displayHost + " — " + lastSeg
		}
	}
	favicon := ""
	if u.Scheme != "" && u.Host != "" {
		favicon = fmt.Sprintf("%s://%s/favicon.ico", u.Scheme, u.Host)
	}
	return LinkPreviewResult{
		URL:      u.String(),
		Title:    title,
		SiteName: displayHost,
		Favicon:  favicon,
		Fetched:  false,
	}
}

type parsedHTMLMeta struct {
	Title       string
	Description string
	Image       string
	Favicon     string
	SiteName    string
}

func parseHTMLMetadata(rawHTML string, baseURL *url.URL) parsedHTMLMeta {
	// 優先聚焦於 </head> 之前以提升效能與避免抓到正文雜訊；若無 </head> 則掃描全文（上限已由 MaxBody 保護）
	scope := rawHTML
	if loc := reHeadCloseTag.FindStringIndex(rawHTML); loc != nil && loc[1] > 0 {
		scope = rawHTML[:loc[1]]
	}

	var (
		ogTitle, twTitle, htmlTitle string
		ogDesc, twDesc, metaDesc    string
		ogImage, ogImageSec, twImg  string
		ogSiteName                  string
		appleIcon, iconHref         string
	)

	if m := reTitleTag.FindStringSubmatch(scope); len(m) >= 2 {
		htmlTitle = sanitizePreviewText(m[1], 240)
	}

	for _, tag := range reMetaTag.FindAllString(scope, -1) {
		attrs := parseTagAttrs(tag)
		content := attrs["content"]
		if content == "" {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(attrs["property"]))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(attrs["name"]))
		}
		switch key {
		case "og:title":
			if ogTitle == "" {
				ogTitle = sanitizePreviewText(content, 240)
			}
		case "twitter:title":
			if twTitle == "" {
				twTitle = sanitizePreviewText(content, 240)
			}
		case "og:description":
			if ogDesc == "" {
				ogDesc = sanitizePreviewText(content, 500)
			}
		case "twitter:description":
			if twDesc == "" {
				twDesc = sanitizePreviewText(content, 500)
			}
		case "description":
			if metaDesc == "" {
				metaDesc = sanitizePreviewText(content, 500)
			}
		case "og:image:secure_url":
			if ogImageSec == "" {
				ogImageSec = resolveSafeAbsoluteHTTPURL(baseURL, content)
			}
		case "og:image", "og:image:url":
			if ogImage == "" {
				ogImage = resolveSafeAbsoluteHTTPURL(baseURL, content)
			}
		case "twitter:image", "twitter:image:src":
			if twImg == "" {
				twImg = resolveSafeAbsoluteHTTPURL(baseURL, content)
			}
		case "og:site_name":
			if ogSiteName == "" {
				ogSiteName = sanitizePreviewText(content, 120)
			}
		}
	}

	for _, tag := range reLinkTag.FindAllString(scope, -1) {
		attrs := parseTagAttrs(tag)
		rel := strings.ToLower(strings.TrimSpace(attrs["rel"]))
		href := strings.TrimSpace(attrs["href"])
		if rel == "" || href == "" {
			continue
		}
		tokens := strings.Fields(rel)
		isApple := false
		isIcon := false
		for _, tok := range tokens {
			if tok == "apple-touch-icon" || tok == "apple-touch-icon-precomposed" {
				isApple = true
			} else if tok == "icon" {
				isIcon = true
			}
		}
		if isApple && appleIcon == "" {
			appleIcon = resolveSafeAbsoluteHTTPURL(baseURL, href)
		} else if isIcon && iconHref == "" {
			iconHref = resolveSafeAbsoluteHTTPURL(baseURL, href)
		}
	}

	title := firstNonEmpty(ogTitle, twTitle, htmlTitle)
	desc := firstNonEmpty(ogDesc, twDesc, metaDesc)
	img := firstNonEmpty(ogImageSec, ogImage, twImg)
	fav := firstNonEmpty(iconHref, appleIcon)
	if fav == "" && baseURL != nil && baseURL.Scheme != "" && baseURL.Host != "" {
		fav = fmt.Sprintf("%s://%s/favicon.ico", baseURL.Scheme, baseURL.Host)
	}

	return parsedHTMLMeta{
		Title:       title,
		Description: desc,
		Image:       img,
		Favicon:     fav,
		SiteName:    ogSiteName,
	}
}

func parseTagAttrs(tag string) map[string]string {
	attrs := make(map[string]string)
	matches := reHTMLAttr.FindAllStringSubmatch(tag, -1)
	for _, m := range matches {
		name := strings.ToLower(strings.TrimSpace(m[1]))
		val := m[2]
		if val == "" && m[3] != "" {
			val = m[3]
		} else if val == "" && m[4] != "" {
			val = m[4]
		}
		if name != "" {
			attrs[name] = html.UnescapeString(strings.TrimSpace(val))
		}
	}
	return attrs
}

func sanitizePreviewText(raw string, maxRunes int) string {
	unescaped := html.UnescapeString(raw)
	collapsed := strings.TrimSpace(reWhitespace.ReplaceAllString(unescaped, " "))
	runes := []rune(collapsed)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return collapsed
}

func resolveSafeAbsoluteHTTPURL(baseURL *url.URL, rawRef string) string {
	trimmed := strings.TrimSpace(html.UnescapeString(rawRef))
	if trimmed == "" || len(trimmed) > 4096 {
		return ""
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	var resolved *url.URL
	if baseURL != nil {
		resolved = baseURL.ResolveReference(ref)
	} else {
		resolved = ref
	}
	if resolved == nil {
		return ""
	}
	scheme := strings.ToLower(resolved.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if strings.TrimSpace(resolved.Host) == "" {
		return ""
	}
	return resolved.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
