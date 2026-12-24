package netutil

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIsNonPublicIP_ComprehensiveRanges(t *testing.T) {
	blockedIPs := []struct {
		name string
		ip   string
	}{
		{"IPv4 unspecified", "0.0.0.0"},
		{"IPv4 zero network", "0.1.2.3"},
		{"IPv4 loopback", "127.0.0.1"},
		{"IPv4 loopback alt", "127.255.255.254"},
		{"RFC1918 10/8", "10.0.0.1"},
		{"RFC1918 172.16/12 start", "172.16.0.1"},
		{"RFC1918 172.16/12 end", "172.31.255.254"},
		{"RFC1918 192.168/16", "192.168.1.1"},
		{"Link-local AWS/GCP metadata", "169.254.169.254"},
		{"Link-local general", "169.254.0.1"},
		{"CGNAT start", "100.64.0.1"},
		{"CGNAT end", "100.127.255.254"},
		{"Benchmark 198.18/15", "198.18.0.1"},
		{"Benchmark 198.19", "198.19.255.254"},
		{"Documentation TEST-NET-1", "192.0.2.1"},
		{"Documentation TEST-NET-2", "198.51.100.1"},
		{"Documentation TEST-NET-3", "203.0.113.1"},
		{"Multicast IPv4", "224.0.0.1"},
		{"Reserved 240/4", "240.0.0.1"},
		{"Broadcast", "255.255.255.255"},
		{"IPv6 unspecified", "::"},
		{"IPv6 loopback", "::1"},
		{"IPv6 ULA fc00", "fc00::1"},
		{"IPv6 ULA fd00", "fd12:3456:789a::1"},
		{"IPv6 link-local", "fe80::1"},
		{"IPv6 multicast", "ff02::1"},
		{"IPv6 documentation", "2001:db8::1"},
		{"IPv6 NAT64 well-known", "64:ff9b::127.0.0.1"},
		{"IPv6 6to4 loopback", "2002:7f00:0001::1"},
		{"IPv4-mapped IPv6 loopback", "::ffff:127.0.0.1"},
		{"IPv4-mapped IPv6 private", "::ffff:10.0.0.1"},
		{"IPv4-mapped IPv6 metadata", "::ffff:169.254.169.254"},
		{"IPv4-mapped IPv6 CGNAT", "::ffff:100.64.0.1"},
	}

	for _, tc := range blockedIPs {
		t.Run("block_"+tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			if ip == nil {
				t.Fatalf("無法解析測試 IP: %s", tc.ip)
			}
			if !IsNonPublicIP(ip) {
				t.Errorf("預期封鎖非公網 IP %s (%s)，但 IsNonPublicIP 回傳 false", tc.ip, tc.name)
			}
		})
	}

	if !IsNonPublicIP(nil) {
		t.Errorf("預期 nil IP 回傳 true")
	}

	publicIPs := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"100.63.255.255", // CGNAT 前一個位址
		"100.128.0.1",    // CGNAT 後一個位址
		"172.32.0.1",     // RFC1918 後一個位址
		"198.20.0.1",     // Benchmark 後一個位址
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}
	for _, raw := range publicIPs {
		t.Run("allow_"+raw, func(t *testing.T) {
			ip := net.ParseIP(raw)
			if ip == nil {
				t.Fatalf("無法解析測試 IP: %s", raw)
			}
			if IsNonPublicIP(ip) {
				t.Errorf("預期允許公網 IP %s，但 IsNonPublicIP 回傳 true", raw)
			}
		})
	}
}

func TestValidateExternalURL_BlocksSSRFAndDoesNotLeakInternalIP(t *testing.T) {
	blockedCases := []struct {
		name     string
		rawURL   string
		opts     ValidateOptions
		leakedIP string
	}{
		{"localhost", "http://localhost/admin", DefaultValidateOptions(), "localhost"},
		{"localhost trailing dot", "http://localhost./admin", DefaultValidateOptions(), "localhost"},
		{"subdomain localhost", "https://api.localhost/v1", DefaultValidateOptions(), "localhost"},
		{"dot local", "http://printer.local/status", DefaultValidateOptions(), "printer.local"},
		{"dot internal", "https://db.service.internal/query", DefaultValidateOptions(), "db.service.internal"},
		{"gcp metadata", "http://metadata.google.internal/computeMetadata/v1/", DefaultValidateOptions(), "metadata"},
		{"gcp metadata trailing dot", "http://metadata.google.internal./computeMetadata/v1/", DefaultValidateOptions(), "metadata"},
		{"short metadata", "http://metadata/latest", DefaultValidateOptions(), "metadata"},
		{"ipv4 loopback", "http://127.0.0.1:8080/secret", DefaultValidateOptions(), "127.0.0.1"},
		{"ipv4 private", "http://10.0.0.5/internal", DefaultValidateOptions(), "10.0.0.5"},
		{"ipv4 metadata ip", "http://169.254.169.254/latest/meta-data/", DefaultValidateOptions(), "169.254.169.254"},
		{"ipv4 cgnat", "http://100.64.10.20/api", DefaultValidateOptions(), "100.64.10.20"},
		{"ipv6 loopback", "http://[::1]:8080/", DefaultValidateOptions(), "::1"},
		{"ipv6 ula", "http://[fd00::1]/", DefaultValidateOptions(), "fd00"},
		{"ipv4-mapped ipv6 loopback", "http://[::ffff:127.0.0.1]/", DefaultValidateOptions(), "127.0.0.1"},
		{"ipv4-mapped ipv6 metadata", "http://[::ffff:169.254.169.254]/", DefaultValidateOptions(), "169.254"},
		{"non-http scheme file", "file:///etc/passwd", DefaultValidateOptions(), "/etc/passwd"},
		{"non-http scheme gopher", "gopher://127.0.0.1:6379/_INFO", DefaultValidateOptions(), "127.0.0.1"},
		{"zero opts still fail-closed", "http://169.254.169.254/", ValidateOptions{}, "169.254.169.254"},
		{"https only rejects http", "http://example.com/api", ValidateOptions{AllowHTTP: false, BlockPrivateHosts: true}, ""},
		{"require https rejects http", "http://example.com/api", ValidateOptions{RequireHTTPS: true}, ""},
		{"allow localhost still blocks private ip", "http://10.0.0.8/admin", ValidateOptions{AllowHTTP: true, AllowLocalhost: true, BlockPrivateHosts: true}, "10.0.0.8"},
		{"allow localhost still blocks metadata", "http://metadata.google.internal/", ValidateOptions{AllowHTTP: true, AllowLocalhost: true, BlockPrivateHosts: true}, "metadata"},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := ValidateExternalURL(tc.rawURL, tc.opts)
			if err == nil {
				t.Fatalf("預期封鎖 URL %q，但驗證通過: %v", tc.rawURL, u)
			}
			if !errors.Is(err, ErrBlockedAddress) {
				t.Errorf("預期錯誤為 ErrBlockedAddress，實際為: %v", err)
			}
			if tc.leakedIP != "" && strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.leakedIP)) {
				t.Errorf("錯誤訊息不應洩漏內部主機或 IP (%q)，實際訊息: %q", tc.leakedIP, err.Error())
			}
		})
	}
}

func TestValidateExternalURL_AllowsValidExternalAndOptInLocalhost(t *testing.T) {
	validCases := []struct {
		rawURL string
		opts   ValidateOptions
	}{
		{"https://openrouter.ai/api/v1/chat/completions", DefaultValidateOptions()},
		{"http://example.com/page", DefaultValidateOptions()},
		{"https://1.1.1.1/dns-query", ValidateOptions{RequireHTTPS: true}},
		{"http://example.com/zero-opts", ValidateOptions{}},
		{"http://127.0.0.1:8080/health", ValidateOptions{AllowHTTP: true, AllowLocalhost: true, BlockPrivateHosts: true}},
		{"http://localhost:3000/test", ValidateOptions{AllowLocalhost: true}},
		{"http://[::1]:8080/test", ValidateOptions{AllowLocalhost: true}},
	}

	for _, tc := range validCases {
		u, err := ValidateExternalURL(tc.rawURL, tc.opts)
		if err != nil {
			t.Errorf("預期允許 URL %q (opts=%+v)，但回傳錯誤: %v", tc.rawURL, tc.opts, err)
		}
		if u == nil {
			t.Errorf("預期回傳非 nil *url.URL: %q", tc.rawURL)
		}
	}
}

func TestSafeDialControl_BlocksDNSRebindingAndDoesNotLeakIP(t *testing.T) {
	blockedAddrs := []string{
		"127.0.0.1:80",
		"10.20.30.40:443",
		"169.254.169.254:80",
		"100.64.1.1:8080",
		"192.168.0.1:80",
		"198.18.0.5:443",
		"[::1]:443",
		"[fc00::1]:80",
		"[fe80::1]:80",
		"[::ffff:127.0.0.1]:80",
		"[::ffff:169.254.169.254]:80",
		"invalid-address-no-port",
		"not-an-ip:80",
	}

	for _, addr := range blockedAddrs {
		err := SafeDialControl("tcp4", addr, nil)
		if !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("SafeDialControl(%q) 預期回傳 ErrBlockedAddress，實際: %v", addr, err)
		}
		if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "169.254") || strings.Contains(err.Error(), "10.20") || strings.Contains(err.Error(), "fc00") {
			t.Errorf("SafeDialControl 錯誤訊息絕不可洩漏目標內網 IP，實際: %q", err.Error())
		}
	}

	if err := SafeDialControl("tcp4", "1.1.1.1:443", nil); err != nil {
		t.Errorf("SafeDialControl 應放行公網位址 1.1.1.1:443，實際錯誤: %v", err)
	}
	if err := SafeDialControl("tcp6", "[2606:4700:4700::1111]:443", nil); err != nil {
		t.Errorf("SafeDialControl 應放行公網 IPv6 位址，實際錯誤: %v", err)
	}

	// 驗證 Opt-in allowLocalhost 僅放行 loopback，依舊封鎖其他內網 IP
	localCtrl := NewSafeDialControl(true)
	if err := localCtrl("tcp4", "127.0.0.1:8080", nil); err != nil {
		t.Errorf("allowLocalhost=true 時應放行 127.0.0.1，實際: %v", err)
	}
	if err := localCtrl("tcp4", "169.254.169.254:80", nil); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("allowLocalhost=true 時仍必須封鎖 Metadata IP，實際: %v", err)
	}
}

func TestSafeTransport_SharedPoolConfiguration(t *testing.T) {
	tr1 := SafeTransport()
	tr2 := SafeTransport()
	if tr1 != tr2 {
		t.Fatalf("SafeTransport() 應回傳進程級共享單例")
	}
	if tr1.MaxIdleConns != 100 || tr1.MaxIdleConnsPerHost != 20 || tr1.IdleConnTimeout != 90*time.Second {
		t.Errorf("SafeTransport 連線池參數不符: MaxIdleConns=%d, MaxIdleConnsPerHost=%d, IdleConnTimeout=%v",
			tr1.MaxIdleConns, tr1.MaxIdleConnsPerHost, tr1.IdleConnTimeout)
	}
}

func TestNewSafeClient_BlocksLoopbackConnectionAndRedirectSSRF(t *testing.T) {
	// 1. 驗證預設 SafeClient 在 TCP Dial 階段即封鎖對本機 httptest 伺服器的直接連線（模擬 DNS Rebinding 到 127.0.0.1）
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("internal secret"))
	}))
	defer internalSrv.Close()

	strictClient := NewSafeClient(5*time.Second, nil)
	resp, err := strictClient.Get(internalSrv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("預期 SafeClient 阻斷對本機位址 %s 的連線，但卻成功取得回應", internalSrv.URL)
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("預期錯誤鏈包含 ErrBlockedAddress，實際: %v", err)
	}

	// 2. 驗證 Redirect SSRF 防護：允許連上起始測試伺服器，但跳轉至 169.254.169.254 / metadata.google.internal 時立即阻斷
	redirectToMetadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirectToMetadata.Close()

	localOpts := ValidateOptions{AllowHTTP: true, AllowLocalhost: true, BlockPrivateHosts: true}
	localClient := NewSafeClientWithOptions(5*time.Second, 3*time.Second, 0, localOpts, nil)
	resp, err = localClient.Get(redirectToMetadata.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("預期重導向至 169.254.169.254 被阻斷，但卻成功")
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("預期重導向 SSRF 回傳 ErrBlockedAddress，實際: %v", err)
	}
	if strings.Contains(err.Error(), "169.254.169.254") && !strings.Contains(err.Error(), "Get \"http://169.254.169.254") {
		// net/http 的 url.Error 會包裝請求 URL，但我們底層 errors.Unwrap(err) 絕不能含 IP
		t.Errorf("底層錯誤不應包含內網 IP 細節: %v", err)
	}
	if uw := errors.Unwrap(err); uw != nil && strings.Contains(uw.Error(), "169.254") {
		t.Errorf("底層錯誤訊息洩漏內網 IP: %q", uw.Error())
	}

	// 3. 驗證重導向超過 5 跳時自動阻斷，且跨跳自動剝除敏感標頭
	var seenAuthOnHop2 string
	hopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/strip-target" {
			seenAuthOnHop2 = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/strip-start" {
			http.Redirect(w, r, "/strip-target", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/loop", http.StatusFound)
	}))
	defer hopSrv.Close()

	req, _ := http.NewRequest(http.MethodGet, hopSrv.URL+"/strip-start", nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	resp, err = localClient.Do(req)
	if err != nil {
		t.Fatalf("合法重導向應成功，實際失敗: %v", err)
	}
	_ = resp.Body.Close()
	if seenAuthOnHop2 != "" {
		t.Errorf("重導向時應剝除 Authorization 標頭，但目標收到: %q", seenAuthOnHop2)
	}

	resp, err = localClient.Get(hopSrv.URL + "/loop")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("預期超過 5 跳重導向應回傳錯誤")
	}
	if !errors.Is(err, ErrTooManyRedirects) {
		t.Errorf("預期錯誤為 ErrTooManyRedirects，實際: %v", err)
	}
}

func TestNewSafeClientWithCustomTransport(t *testing.T) {
	c := NewSafeClientWithCustomTransport(5*time.Minute, 8*time.Second, 60*time.Second)
	if c.Timeout != 5*time.Minute {
		t.Errorf("預期 Timeout=5m，實際 %v", c.Timeout)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("預期獨立 *http.Transport")
	}
	if tr == SafeTransport() {
		t.Errorf("自訂 Transport 不應直接覆用全域 SafeTransport 單例")
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Errorf("預期 ResponseHeaderTimeout=60s，實際 %v", tr.ResponseHeaderTimeout)
	}
}
