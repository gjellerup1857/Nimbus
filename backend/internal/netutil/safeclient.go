package netutil

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultMaxRedirects 為安全 HTTP Client 的預設最大重新導向跳數
	DefaultMaxRedirects = 5
	// DefaultDialTimeout 為安全連線池的預設撥號逾時時間
	DefaultDialTimeout = 10 * time.Second
	// maxExternalURLLength 限制外部 URL 最大長度以防範異常輸入攻擊
	maxExternalURLLength = 4096
)

var (
	// ErrBlockedAddress 表示目標網址或解析後位址命中 SSRF 防護規則。
	// 故意不暴露實際解析出的內網 IP 或內部錯誤細節，以徹底消除內網探測 Oracle。
	ErrBlockedAddress = errors.New("連線目標位址不受允許")

	// ErrInvalidURL 表示傳入的 URL 格式不合法或包含非法字元
	ErrInvalidURL = errors.New("無效的外部網址格式")

	// ErrTooManyRedirects 表示外部請求重導向跳數超過安全上限
	ErrTooManyRedirects = errors.New("重新導向次數過多")
)

// ValidateOptions 控制 ValidateExternalURL 的驗證行為。
// 建議以 DefaultValidateOptions() 為基準覆寫所需欄位；
// 若傳入全零值 ValidateOptions{}，則採安全預設（允許 http/https、拒絕 localhost 與所有非公網/內部主機）。
// 若要強制僅允許 HTTPS，請設定 RequireHTTPS: true（或 AllowHTTP: false 且 BlockPrivateHosts: true）。
type ValidateOptions struct {
	// AllowHTTP 是否允許 http 協定（DefaultValidateOptions() 預設為 true）。
	AllowHTTP bool
	// RequireHTTPS 若為 true，嚴格僅允許 https 協定（優先於 AllowHTTP）。
	RequireHTTPS bool
	// AllowLocalhost 是否允許 localhost、*.localhost 與 loopback 位址（預設 false，僅供測試或顯式開啟本機開發）。
	AllowLocalhost bool
	// BlockPrivateHosts 是否封鎖內部主機名稱（localhost, *.localhost, *.local, *.internal, metadata.google.internal, metadata）
	// 與非公網 IP（DefaultValidateOptions() 預設為 true；實作上對非公網位址一律採 Fail-Closed 防禦）。
	BlockPrivateHosts bool
}

// DefaultValidateOptions 回傳標準外部連線驗證選項（允許 http/https、封鎖 localhost 與所有私有/保留位址）。
func DefaultValidateOptions() ValidateOptions {
	return ValidateOptions{
		AllowHTTP:         true,
		RequireHTTPS:      false,
		AllowLocalhost:    false,
		BlockPrivateHosts: true,
	}
}

var nonPublicPrefixes = func() []netip.Prefix {
	cidrs := []string{
		"0.0.0.0/8",          // RFC 1122 "This" network
		"10.0.0.0/8",         // RFC 1918 Private
		"100.64.0.0/10",      // RFC 6598 CGNAT / Shared Address Space
		"127.0.0.0/8",        // RFC 1122 Loopback
		"169.254.0.0/16",     // RFC 3927 Link-Local / Cloud Metadata
		"172.16.0.0/12",      // RFC 1918 Private
		"192.0.0.0/24",       // RFC 6890 IETF Protocol Assignments
		"192.0.2.0/24",       // RFC 5737 TEST-NET-1 Documentation
		"192.88.99.0/24",     // RFC 7526 Deprecated 6to4 Relay Anycast
		"192.168.0.0/16",     // RFC 1918 Private
		"198.18.0.0/15",      // RFC 2544 Benchmarking
		"198.51.100.0/24",    // RFC 5737 TEST-NET-2 Documentation
		"203.0.113.0/24",     // RFC 5737 TEST-NET-3 Documentation
		"224.0.0.0/4",        // RFC 5771 Multicast
		"240.0.0.0/4",        // RFC 1112 Reserved
		"255.255.255.255/32", // Limited Broadcast
		"::/128",             // IPv6 Unspecified
		"::1/128",            // IPv6 Loopback
		"::ffff:0:0/96",      // IPv4-mapped IPv6
		"64:ff9b::/96",       // RFC 6052 NAT64 Well-Known Prefix
		"64:ff9b:1::/48",     // RFC 8215 NAT64 Local-Use
		"100::/64",           // RFC 6666 Discard-Only
		"2001::/32",          // RFC 4380 Teredo Tunneling
		"2001:2::/48",        // RFC 5180 IPv6 Benchmarking
		"2001:db8::/32",      // RFC 3849 IPv6 Documentation
		"2002::/16",          // RFC 3056 6to4
		"fc00::/7",           // RFC 4193 IPv6 Unique Local Address (ULA)
		"fe80::/10",          // RFC 4291 IPv6 Link-Local
		"ff00::/8",           // RFC 4291 IPv6 Multicast
	}
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		prefixes = append(prefixes, netip.MustParsePrefix(cidr))
	}
	return prefixes
}()

func isNonPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	// 解除 zone 並將 IPv4-mapped IPv6 (如 ::ffff:127.0.0.1) 還原為純 IPv4 檢查
	addr = addr.WithZone("").Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, pfx := range nonPublicPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func isLoopbackAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	return addr.WithZone("").Unmap().IsLoopback()
}

// IsNonPublicIP 判斷指定 IP 是否屬於非公網或保留位址。
// 完整封鎖 loopback、RFC1918 private、link-local (169.254/16, fe80::/10)、unspecified、
// multicast、CGNAT (100.64.0.0/10)、benchmark (198.18.0.0/15)、documentation、
// IPv6 ULA (fc00::/7)、NAT64/6to4/Teredo 以及 IPv4-mapped IPv6 (如 ::ffff:127.0.0.1)。
func IsNonPublicIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return isNonPublicAddr(addr)
}

// IsLoopbackIP 判斷指定 IP（含 IPv4-mapped IPv6）是否為本機 Loopback 位址。
func IsLoopbackIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return isLoopbackAddr(addr)
}

func shouldAllowHTTP(opts ValidateOptions) bool {
	if opts.RequireHTTPS {
		return false
	}
	if opts.AllowHTTP {
		return true
	}
	// 若顯式設定 BlockPrivateHosts: true 且 AllowHTTP: false，代表呼叫方要求僅 HTTPS
	if opts.BlockPrivateHosts {
		return false
	}
	// 零值 ValidateOptions{} 或僅設定 AllowLocalhost 時，預設允許 http/https
	return true
}

func isBlockedInternalHostname(host string, allowLocalhost bool) bool {
	if host == "" {
		return true
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return !allowLocalhost
	}
	if host == "metadata.google.internal" ||
		host == "metadata" ||
		host == "metadata.goog" ||
		host == "instance-data" ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") {
		return true
	}
	return false
}

func parseHostAddr(host string) (netip.Addr, bool) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr, true
	}
	if ip := net.ParseIP(host); ip != nil {
		if addr, ok := netip.AddrFromSlice(ip); ok {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

// ValidateExternalURL 驗證外部請求 URL 的合法性與 SSRF 安全性。
// 命中任何封鎖主機名或非公網 IP 時一律回傳 ErrBlockedAddress，不洩漏內部網路細節。
func ValidateExternalURL(rawURL string, opts ValidateOptions) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || len(trimmed) > maxExternalURLLength {
		return nil, ErrInvalidURL
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return nil, ErrInvalidURL
		}
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return nil, ErrInvalidURL
	}

	scheme := strings.ToLower(parsed.Scheme)
	switch scheme {
	case "https":
		// 永遠允許 https
	case "http":
		if !shouldAllowHTTP(opts) {
			return nil, ErrBlockedAddress
		}
	case "":
		return nil, ErrInvalidURL
	default:
		// 非 http/https 協定（如 file://、gopher://、javascript:）一律視為受封鎖位址
		return nil, ErrBlockedAddress
	}

	if parsed.Opaque != "" || parsed.Host == "" {
		return nil, ErrInvalidURL
	}

	// 去除 FQDN 尾部句點，防止 localhost. 或 metadata.google.internal. 繞過
	host := strings.ToLower(strings.TrimRight(strings.TrimSpace(parsed.Hostname()), "."))
	if host == "" {
		return nil, ErrInvalidURL
	}

	if isBlockedInternalHostname(host, opts.AllowLocalhost) {
		return nil, ErrBlockedAddress
	}

	if addr, ok := parseHostAddr(host); ok {
		if isNonPublicAddr(addr) && !(opts.AllowLocalhost && isLoopbackAddr(addr)) {
			return nil, ErrBlockedAddress
		}
	}

	return parsed, nil
}

// NewSafeDialControl 建立用於 net.Dialer.Control 的連線前 IP 驗證函式。
// 在 TCP connect 系統呼叫之前檢核實際連線目標 IP，徹底阻斷 DNS Rebinding 攻擊。
// 命中封鎖位址時一律回傳 ErrBlockedAddress，不回傳任何解析後的 IP 位址。
func NewSafeDialControl(allowLocalhost bool) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return ErrBlockedAddress
		}
		addr, ok := parseHostAddr(host)
		if !ok {
			return ErrBlockedAddress
		}
		if isNonPublicAddr(addr) && !(allowLocalhost && isLoopbackAddr(addr)) {
			return ErrBlockedAddress
		}
		return nil
	}
}

// SafeDialControl 為預設嚴格模式的 TCP connect 前二次 IP 驗證 Control 函式（封鎖包含 loopback 在內的所有非公網 IP）。
func SafeDialControl(network, address string, c syscall.RawConn) error {
	return defaultSafeDialControl(network, address, c)
}

var (
	defaultSafeDialControl = NewSafeDialControl(false)

	sharedSafeTransportOnce sync.Once
	sharedSafeTransport     *http.Transport
)

// SafeTransport 回傳進程級共享的 Keep-Alive 安全 HTTP Transport 連線池。
// 內建 net.Dialer.Control 實作 TCP 連線前二次 IP 驗證，徹底封死 DNS Rebinding。
// 注意：呼叫端不得修改回傳的 *http.Transport 欄位；若需自訂 ResponseHeaderTimeout，請使用 NewSafeClientWithCustomTransport 或 NewSafeTransport。
func SafeTransport() *http.Transport {
	sharedSafeTransportOnce.Do(func() {
		sharedSafeTransport = NewSafeTransport(DefaultDialTimeout, 0, false)
	})
	return sharedSafeTransport
}

// NewSafeTransport 建立獨立的安全 *http.Transport，支援自訂撥號逾時、回應標頭逾時與本機測試放行開關。
func NewSafeTransport(dialTimeout, responseHeaderTimeout time.Duration, allowLocalhost bool) *http.Transport {
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
		Control:   NewSafeDialControl(allowLocalhost),
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if responseHeaderTimeout > 0 {
		tr.ResponseHeaderTimeout = responseHeaderTimeout
	}
	return tr
}

// DefaultCheckRedirect 建立預設的逐跳重新導向安全驗證函式：
// 限制最大跳數（預設 5 跳）、自動剝除敏感認證標頭，並以 ValidateExternalURL 驗證每一跳目標 URL。
func DefaultCheckRedirect(opts ValidateOptions, maxRedirects int) func(*http.Request, []*http.Request) error {
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("%w", ErrTooManyRedirects)
		}
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("X-Nraft-Webhook-Secret")
		if req.URL == nil {
			return ErrInvalidURL
		}
		if _, err := ValidateExternalURL(req.URL.String(), opts); err != nil {
			return err
		}
		return nil
	}
}

// NewSafeClient 建立複用進程級 SafeTransport() 的安全 *http.Client。
// 若 checkRedirect 為 nil，預設驗證每一跳 redirect 目標 URL 通過 ValidateExternalURL 且最多 5 跳。
func NewSafeClient(timeout time.Duration, checkRedirect func(*http.Request, []*http.Request) error) *http.Client {
	if checkRedirect == nil {
		checkRedirect = DefaultCheckRedirect(DefaultValidateOptions(), DefaultMaxRedirects)
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     SafeTransport(),
		CheckRedirect: checkRedirect,
	}
}

// NewSafeClientWithCustomTransport 建立具備獨立安全 Transport 的 *http.Client，
// 專供需要自訂 ResponseHeaderTimeout（例如 SSE 長串流）的請求使用，同時完整保留 SafeDialControl 與重導向 SSRF 防護。
func NewSafeClientWithCustomTransport(timeout time.Duration, dialTimeout time.Duration, responseHeaderTimeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     NewSafeTransport(dialTimeout, responseHeaderTimeout, false),
		CheckRedirect: DefaultCheckRedirect(DefaultValidateOptions(), DefaultMaxRedirects),
	}
}

// NewSafeClientWithOptions 建立可自訂驗證選項（含 AllowLocalhost 測試開關）、逾時與重導向策略的安全 *http.Client。
// 當未自訂 dialTimeout / responseHeaderTimeout 且未啟用 AllowLocalhost 時，自動複用進程級 SafeTransport()。
func NewSafeClientWithOptions(
	timeout time.Duration,
	dialTimeout time.Duration,
	responseHeaderTimeout time.Duration,
	opts ValidateOptions,
	checkRedirect func(*http.Request, []*http.Request) error,
) *http.Client {
	var tr *http.Transport
	if !opts.AllowLocalhost && dialTimeout <= 0 && responseHeaderTimeout <= 0 {
		tr = SafeTransport()
	} else {
		tr = NewSafeTransport(dialTimeout, responseHeaderTimeout, opts.AllowLocalhost)
	}
	if checkRedirect == nil {
		checkRedirect = DefaultCheckRedirect(opts, DefaultMaxRedirects)
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     tr,
		CheckRedirect: checkRedirect,
	}
}
