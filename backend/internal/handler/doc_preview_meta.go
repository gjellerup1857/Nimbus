package handler

import (
	"html"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/storage"
)

const (
	defaultDocPreviewTitle       = "未命名頁面"
	defaultDocPreviewDescription = "透過 Nraft.do 分享的文件"
	maxDocPreviewTitleRunes      = 120
	maxDocPreviewDescRunes       = 160
)

// PublicDocPreviewMeta 描述公開／連結分享文件供社群預覽卡片（LINE / Open Graph / Twitter Card）渲染的摘要資料。
type PublicDocPreviewMeta struct {
	DocID        string
	Title        string
	Description  string
	CanonicalURL string
	ImageURL     string
	UpdatedAt    int64
}

var (
	reMDImage          = regexp.MustCompile(`!\[([^\[\]\n]*)\]\([^\s\)\n]+\)`)
	reMDLink           = regexp.MustCompile(`\[([^\[\]\n]+)\]\([^\s\)\n]+\)`)
	reMDHeadingPrefix  = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
	reMDBlockquote     = regexp.MustCompile(`(?m)^\s*>\s+`)
	reMDListPrefix     = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+\.)\s+`)
	reMDBoldAsterisk   = regexp.MustCompile(`(?s)\*\*(.+?)\*\*`)
	reMDBoldUnderscore = regexp.MustCompile(`(?s)__(.+?)__`)
	reMDItalicAsterisk = regexp.MustCompile(`\*([^\s*\n](?:[^*\n]*[^\s*\n])?)\*`)
	reMDStrike         = regexp.MustCompile(`(?s)~~(.+?)~~`)
	reMDInlineCode     = regexp.MustCompile("`([^`\\n]+)`")

	reHTMLTitle              = regexp.MustCompile(`(?is)<title\b[^>]*>.*?</title>`)
	reMetaDescription        = regexp.MustCompile(`(?is)<meta\b[^>]*\bname\s*=\s*["']description["'][^>]*>`)
	reMetaOGTitle            = regexp.MustCompile(`(?is)<meta\b[^>]*\bproperty\s*=\s*["']og:title["'][^>]*>`)
	reMetaOGDescription      = regexp.MustCompile(`(?is)<meta\b[^>]*\bproperty\s*=\s*["']og:description["'][^>]*>`)
	reMetaOGType             = regexp.MustCompile(`(?is)<meta\b[^>]*\bproperty\s*=\s*["']og:type["'][^>]*>`)
	reMetaOGSiteName         = regexp.MustCompile(`(?is)<meta\b[^>]*\bproperty\s*=\s*["']og:site_name["'][^>]*>`)
	reMetaOGURL              = regexp.MustCompile(`(?is)<meta\b[^>]*\bproperty\s*=\s*["']og:url["'][^>]*>`)
	reMetaOGImage            = regexp.MustCompile(`(?is)<meta\b[^>]*\bproperty\s*=\s*["']og:image["'][^>]*>`)
	reMetaTwitterTitle       = regexp.MustCompile(`(?is)<meta\b[^>]*\bname\s*=\s*["']twitter:title["'][^>]*>`)
	reMetaTwitterDescription = regexp.MustCompile(`(?is)<meta\b[^>]*\bname\s*=\s*["']twitter:description["'][^>]*>`)
	reSafeFlyAppName         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,62}$`)
)

// ExtractDocIDFromPublicRoute 自公開文件連結路由解析出安全的文件 ID。
// 支援 /doc/{id}、/share/{id}（各允許最多一個結尾 '/'）以及 /?doc={id}（含 /index.html?doc={id}）。
// 任何路徑穿越、額外子路徑或未通過 isSafeDocID 的輸入一律回傳空字串。
func ExtractDocIDFromPublicRoute(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	rawPath := r.URL.Path
	if strings.ContainsAny(rawPath, "\\\x00") {
		return ""
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == ".." {
			return ""
		}
	}

	for _, prefix := range []string{"/doc/", "/share/"} {
		if strings.HasPrefix(rawPath, prefix) {
			rest := strings.TrimPrefix(rawPath, prefix)
			rest = strings.TrimSuffix(rest, "/")
			if rest == "" || strings.Contains(rest, "/") {
				return ""
			}
			if isSafeDocID(rest) {
				return rest
			}
			return ""
		}
	}

	cleanPath := path.Clean("/" + rawPath)
	if cleanPath == "/" || cleanPath == "/index.html" {
		qDoc := strings.TrimSpace(r.URL.Query().Get("doc"))
		if isSafeDocID(qDoc) {
			return qDoc
		}
	}
	return ""
}

// ResolvePublicDocPreviewMeta 解析公開／連結分享文件的預覽 Metadata，供 SPA index.html 動態注入使用。
// 嚴格比照未認證訪客權限檢查（GetDocUserRole("", "", doc) 與公開祖先鏈）；私有文件與已軟刪除文件一律回傳 nil。
func (h *DocHandler) ResolvePublicDocPreviewMeta(r *http.Request) *PublicDocPreviewMeta {
	if h == nil || r == nil {
		return nil
	}
	docID := ExtractDocIDFromPublicRoute(r)
	if docID == "" {
		return nil
	}

	wsID, doc, _, err := h.findDocLocationForRequest(r, docID)
	if err != nil || doc.DeletedAt > 0 {
		return nil
	}

	rUnlock := h.rLockWorkspace(wsID)
	defer rUnlock()

	var freshDoc model.Document
	if err := storage.ReadJSON(h.getDocPath(wsID, docID), &freshDoc); err != nil {
		return nil
	}
	doc = freshDoc
	if doc.DeletedAt > 0 {
		return nil
	}

	// 嚴格隱私守門：僅允許未認證訪客可檢視之公開／連結分享文件或公開祖先下的子文件
	effectiveRole := GetDocUserRole("", "", doc)
	if effectiveRole == "" {
		hasPublicAncestor, _ := h.resolvePublicAncestorChain(wsID, doc, "", "")
		if !hasPublicAncestor {
			return nil
		}
	}

	origin := resolvePublicPreviewOrigin(r)
	canonicalURL := ""
	if origin != "" {
		canonicalURL = origin + "/doc/" + docID
	}

	imageURL := resolvePublicPreviewImageURL(doc, origin)

	return &PublicDocPreviewMeta{
		DocID:        docID,
		Title:        sanitizeDocPreviewTitle(doc.Title),
		Description:  extractDocPreviewDescription(doc.Blocks),
		CanonicalURL: canonicalURL,
		ImageURL:     imageURL,
		UpdatedAt:    doc.UpdatedAt,
	}
}

// InjectPublicDocPreviewMeta 將公開文件的標題、摘要與 Open Graph / Twitter 標籤安全注入 SPA index.html。
// 支援跨行 <meta> 屬性比對，所有插入內容均經 html.EscapeString 逃逸，並使用函式替換徹底避免 $1/$100 反向引用破壞。
func InjectPublicDocPreviewMeta(indexHTML []byte, meta *PublicDocPreviewMeta) []byte {
	if meta == nil || len(indexHTML) == 0 {
		return indexHTML
	}

	title := sanitizeDocPreviewTitle(meta.Title)
	desc := sanitizeDocPreviewDescription(meta.Description)
	canonicalURL := sanitizeSingleLineURL(meta.CanonicalURL)
	imageURL := sanitizeSingleLineURL(meta.ImageURL)

	escTitle := html.EscapeString(title)
	escDesc := html.EscapeString(desc)
	escCanonical := html.EscapeString(canonicalURL)
	escImage := html.EscapeString(imageURL)

	fullHTML := string(indexHTML)
	headIdx := reHeadCloseTag.FindStringIndex(fullHTML)

	var target string
	var suffix string
	if headIdx != nil {
		target = fullHTML[:headIdx[0]]
		suffix = fullHTML[headIdx[0]:]
	} else {
		target = fullHTML
	}

	var toAppend []string
	applyTag := func(re *regexp.Regexp, replacement string) {
		if re.MatchString(target) {
			replaced := false
			target = re.ReplaceAllStringFunc(target, func(string) string {
				if replaced {
					return ""
				}
				replaced = true
				return replacement
			})
			return
		}
		if headIdx != nil {
			toAppend = append(toAppend, replacement)
		}
	}

	applyTag(reHTMLTitle, `<title>`+escTitle+` - Nraft.do</title>`)
	applyTag(reMetaDescription, `<meta name="description" content="`+escDesc+`" />`)
	applyTag(reMetaOGTitle, `<meta property="og:title" content="`+escTitle+`" />`)
	applyTag(reMetaOGDescription, `<meta property="og:description" content="`+escDesc+`" />`)
	applyTag(reMetaOGType, `<meta property="og:type" content="article" />`)
	applyTag(reMetaTwitterTitle, `<meta name="twitter:title" content="`+escTitle+`" />`)
	applyTag(reMetaTwitterDescription, `<meta name="twitter:description" content="`+escDesc+`" />`)
	applyTag(reMetaOGSiteName, `<meta property="og:site_name" content="Nraft.do" />`)

	if escCanonical != "" {
		applyTag(reMetaOGURL, `<meta property="og:url" content="`+escCanonical+`" />`)
	}
	if escImage != "" {
		applyTag(reMetaOGImage, `<meta property="og:image" content="`+escImage+`" />`)
	}

	if len(toAppend) > 0 && headIdx != nil {
		var sb strings.Builder
		sb.Grow(len(target) + len(suffix) + len(toAppend)*96)
		sb.WriteString(target)
		if !strings.HasSuffix(target, "\n") {
			sb.WriteByte('\n')
		}
		for _, tag := range toAppend {
			sb.WriteString("    ")
			sb.WriteString(tag)
			sb.WriteByte('\n')
		}
		sb.WriteString("  ")
		sb.WriteString(suffix)
		return []byte(sb.String())
	}

	if headIdx != nil {
		return []byte(target + suffix)
	}
	return []byte(target)
}

func cleanSingleLineText(raw string) string {
	if raw == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			sb.WriteByte(' ')
			continue
		}
		sb.WriteRune(r)
	}
	fields := strings.Fields(sb.String())
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

func sanitizeDocPreviewTitle(raw string) string {
	cleaned := cleanSingleLineText(raw)
	if cleaned == "" {
		return defaultDocPreviewTitle
	}
	return truncateRunesWithEllipsis(cleaned, maxDocPreviewTitleRunes)
}

func sanitizeDocPreviewDescription(raw string) string {
	cleaned := cleanSingleLineText(raw)
	if cleaned == "" {
		return defaultDocPreviewDescription
	}
	return truncateRunesWithEllipsis(cleaned, maxDocPreviewDescRunes)
}

func sanitizeSingleLineURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasControlOrUnsafeURLChar(trimmed) || strings.ContainsAny(trimmed, " \t\r\n") {
		return ""
	}
	return trimmed
}

func isPlaceholderPreviewText(s string) bool {
	trimmed := strings.TrimSpace(s)
	if isPlaceholderCardExcerpt(trimmed) {
		return true
	}
	switch trimmed {
	case "輸入內容...", "開始輸入...", "輸入 / 以插入區塊", "輸入 '/' 呼叫指令", "在此輸入內容...":
		return true
	}
	return false
}

func stripMarkdownForPreview(raw string) string {
	if raw == "" {
		return ""
	}
	s := raw

	// 1. 先處理圖片 ![alt](url) -> alt，避免殘留 '!'
	if strings.Contains(s, "![") {
		s = reMDImage.ReplaceAllString(s, "$1")
	}

	// 2. 清理 Nraft 行內雙向連結、日期／成員／評論晶片與自訂標記
	if strings.Contains(s, "@[") {
		s = reInlineMentionDoc.ReplaceAllString(s, "$1")
	}
	if strings.Contains(s, "[[") {
		s = reInlineBracketDoc.ReplaceAllString(s, "$1")
	}
	if strings.Contains(s, "@{") {
		s = reInlineDateChip.ReplaceAllStringFunc(s, func(match string) string {
			sub := reInlineDateChip.FindStringSubmatch(match)
			if len(sub) >= 3 && strings.TrimSpace(sub[2]) != "" {
				return sub[2]
			}
			if len(sub) >= 2 {
				return sub[1]
			}
			return ""
		})
		s = reInlineMemberChip.ReplaceAllStringFunc(s, func(match string) string {
			sub := reInlineMemberChip.FindStringSubmatch(match)
			if len(sub) >= 3 && strings.TrimSpace(sub[2]) != "" {
				return sub[2]
			}
			if len(sub) >= 2 {
				return sub[1]
			}
			return ""
		})
		s = reInlineCommentChip.ReplaceAllString(s, "$1")
	}

	// 3. 清理標準 Markdown 連結 [text](url) -> text
	if strings.Contains(s, "](") {
		s = reMDLink.ReplaceAllString(s, "$1")
	}

	// 4. 清理 Nraft 螢光標記、色彩與底線語法
	if strings.Contains(s, "==") {
		s = reInlineHighlightTyped.ReplaceAllString(s, "$2")
		s = reInlineHighlightDefault.ReplaceAllString(s, "$1")
	}
	for i := 0; i < 4 && strings.Contains(s, "[c:#"); i++ {
		next := reInlineTextColor.ReplaceAllString(s, "$2")
		if next == s {
			break
		}
		s = next
	}
	for i := 0; i < 4 && strings.Contains(s, "[u]"); i++ {
		next := reInlineUnderline.ReplaceAllString(s, "$1")
		if next == s {
			break
		}
		s = next
	}

	// 5. 移除標題、引用與清單前綴
	s = reMDHeadingPrefix.ReplaceAllString(s, "")
	s = reMDBlockquote.ReplaceAllString(s, "")
	s = reMDListPrefix.ReplaceAllString(s, "")

	// 6. 移除行內反引號、粗體、刪除線與斜體語法
	if strings.IndexByte(s, '`') >= 0 {
		s = reMDInlineCode.ReplaceAllString(s, "$1")
		s = strings.ReplaceAll(s, "`", "")
	}
	if strings.Contains(s, "**") {
		s = reMDBoldAsterisk.ReplaceAllString(s, "$1")
	}
	if strings.Contains(s, "__") {
		s = reMDBoldUnderscore.ReplaceAllString(s, "$1")
	}
	if strings.Contains(s, "~~") {
		s = reMDStrike.ReplaceAllString(s, "$1")
	}
	if strings.IndexByte(s, '*') >= 0 {
		s = reMDItalicAsterisk.ReplaceAllString(s, "$1")
	}

	return cleanSingleLineText(s)
}

func extractDocPreviewDescription(blocks []model.Block) string {
	var parts []string
	totalRunes := 0

	for _, blk := range blocks {
		switch blk.Type {
		case "divider", "page_break", "image", "whiteboard", "attachment", "math", "mermaid":
			continue
		}

		var rawText string
		switch blk.Type {
		case "link":
			rawText = extractLinkBlockExcerpt(blk)
		case "card", "page":
			if blk.Meta != nil {
				if ct, ok := blk.Meta["cardTitle"].(string); ok {
					rawText = strings.TrimSpace(ct)
				}
			}
			if rawText == "" {
				rawText = strings.TrimSpace(blk.Content)
			}
			if isPlaceholderCardTitle(rawText) {
				rawText = ""
			}
		default:
			rawText = blk.Content
		}

		cleaned := stripMarkdownForPreview(rawText)
		if cleaned == "" || isPlaceholderPreviewText(cleaned) {
			continue
		}

		parts = append(parts, cleaned)
		totalRunes += utf8.RuneCountInString(cleaned) + 1
		if totalRunes > maxDocPreviewDescRunes {
			break
		}
	}

	if len(parts) == 0 {
		return defaultDocPreviewDescription
	}
	return truncateRunesWithEllipsis(strings.Join(parts, " "), maxDocPreviewDescRunes)
}

func isSafePublicPreviewImageURL(raw string) bool {
	trimmed := sanitizeSingleLineURL(raw)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || strings.TrimSpace(u.Host) == "" {
		return false
	}
	if u.User != nil {
		return false
	}
	lowerPath := strings.ToLower(u.Path)
	if strings.HasPrefix(lowerPath, "/api/") || strings.Contains(lowerPath, "/api/") {
		return false
	}
	return true
}

func resolvePublicPreviewImageURL(doc model.Document, origin string) string {
	for _, candidate := range []string{doc.CoverImage, doc.CoverURL} {
		if isSafePublicPreviewImageURL(candidate) {
			return strings.TrimSpace(candidate)
		}
	}
	if origin != "" {
		return origin + "/logo.png"
	}
	return ""
}

func isSafeOriginHost(rawHost string) bool {
	if rawHost == "" || len(rawHost) > 255 {
		return false
	}
	if hasControlOrUnsafeURLChar(rawHost) || strings.ContainsAny(rawHost, " \t\r\n/\\@?#") {
		return false
	}
	u, err := url.Parse("https://" + rawHost)
	if err != nil || u == nil || u.Host != rawHost {
		return false
	}
	hostname := u.Hostname()
	if hostname == "" {
		return false
	}
	for i := 0; i < len(rawHost); i++ {
		c := rawHost[i]
		isValid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '-' || c == ':' || c == '[' || c == ']'
		if !isValid {
			return false
		}
	}
	return true
}

func isLocalhostName(hostname string) bool {
	h := strings.ToLower(strings.TrimSpace(hostname))
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "0.0.0.0"
}

func resolvePublicPreviewOrigin(r *http.Request) string {
	if r != nil {
		host := strings.TrimSpace(r.Host)
		if isSafeOriginHost(host) {
			scheme := ""
			if xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); xfp != "" {
				first := strings.TrimSpace(strings.Split(xfp, ",")[0])
				if strings.EqualFold(first, "https") {
					scheme = "https"
				} else if strings.EqualFold(first, "http") {
					scheme = "http"
				}
			}
			if scheme == "" {
				if r.TLS != nil {
					scheme = "https"
				} else {
					u, _ := url.Parse("https://" + host)
					if u != nil && isLocalhostName(u.Hostname()) {
						scheme = "http"
					} else {
						scheme = "https"
					}
				}
			}
			return scheme + "://" + host
		}
	}

	if baseURL := strings.TrimSpace(os.Getenv("APP_BASE_URL")); baseURL != "" {
		if sanitized := sanitizeSingleLineURL(baseURL); sanitized != "" {
			if u, err := url.Parse(sanitized); err == nil && u != nil && isSafeOriginHost(u.Host) {
				scheme := strings.ToLower(u.Scheme)
				if scheme == "https" || scheme == "http" {
					return scheme + "://" + u.Host
				}
			}
		}
	}

	if flyApp := strings.TrimSpace(os.Getenv("FLY_APP_NAME")); reSafeFlyAppName.MatchString(flyApp) {
		return "https://" + flyApp + ".fly.dev"
	}

	return ""
}

// renderPublishSocialMetaTags 產生靜態公開頁與微站 HTML 共用的 Open Graph 與 Twitter Card 標籤。
func renderPublishSocialMetaTags(doc model.Document) string {
	escTitle := html.EscapeString(sanitizeDocPreviewTitle(doc.Title))
	escDesc := html.EscapeString(extractDocPreviewDescription(doc.Blocks))

	var sb strings.Builder
	sb.WriteString(`  <meta name="description" content="` + escDesc + `">` + "\n")
	sb.WriteString(`  <meta property="og:title" content="` + escTitle + `">` + "\n")
	sb.WriteString(`  <meta property="og:description" content="` + escDesc + `">` + "\n")
	sb.WriteString(`  <meta property="og:type" content="article">` + "\n")
	sb.WriteString(`  <meta property="og:site_name" content="Nraft.do">` + "\n")
	sb.WriteString(`  <meta name="twitter:card" content="summary">` + "\n")
	sb.WriteString(`  <meta name="twitter:title" content="` + escTitle + `">` + "\n")
	sb.WriteString(`  <meta name="twitter:description" content="` + escDesc + `">`)
	return sb.String()
}
