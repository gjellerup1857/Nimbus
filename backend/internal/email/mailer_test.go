package email

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildInviteEmailHTML(t *testing.T) {
	data := InviteEmailData{
		InviterName:   "耘子",
		InviterEmail:  "rebeccajessica1989@gmail.com",
		WorkspaceName: "💻 研發小組",
		Role:          "editor",
		MagicLink:     "https://nraft-docs-rebecca.fly.dev/invite?token=mock-token-xyz-123",
	}

	subject, htmlBody := BuildInviteEmailHTML(data)

	// 1. 驗證標題
	expectedSubject := "耘子 邀請你加入 Nimbus 工作區「💻 研發小組」"
	if subject != expectedSubject {
		t.Errorf("標題不正確，預期: %s，實際為: %s", expectedSubject, subject)
	}

	// 2. 驗證信件關鍵元素與 Nimbus 品牌視覺
	if !strings.Contains(htmlBody, "💻 研發小組") {
		t.Errorf("信件內容缺少工作區名稱")
	}
	if !strings.Contains(htmlBody, "可編輯修改 (Editor)") {
		t.Errorf("信件內容缺少權限角色說明")
	}
	if !strings.Contains(htmlBody, "https://nraft-docs-rebecca.fly.dev/invite?token=mock-token-xyz-123") {
		t.Errorf("信件內容缺少 Magic Link 網址")
	}
	if !strings.Contains(htmlBody, "立即進入工作區 ➔") {
		t.Errorf("信件內容缺少 Magic Link 按鈕")
	}
	if !strings.Contains(htmlBody, "7 天") {
		t.Errorf("信件內容缺少有效期說明")
	}
	for _, want := range []string{
		"Nimbus",
		"邀請你一起在 Nimbus 共同編輯、組織筆記並協同規劃。",
		"本邀請信由 Nimbus 系統自動寄發",
		"© 2026 Nimbus · 任何想法，都在雲裡。智慧筆記雲 —— 隨想、協作、AI 輔助",
		"linear-gradient(135deg, #68B8F8 0%, #9389F6 52%, #C084FC 100%)",
	} {
		if !strings.Contains(htmlBody, want) {
			t.Errorf("信件內容缺少預期 Nimbus 品牌元素: %q", want)
		}
	}
}

func TestMailer_RejectsCRLFInjectionAndUsesBareMailFromWithContextTimeout(t *testing.T) {
	data := InviteEmailData{
		InviterName:   "Owner",
		InviterEmail:  "owner@example.com",
		WorkspaceName: "研發小組",
		Role:          "editor",
		MagicLink:     "https://nraft.do/invite?token=abc",
	}

	// 1. 拒絕含 CRLF 標頭注入之收件人 Email
	m := &Mailer{
		SMTPHost: "127.0.0.1",
		SMTPPort: 2525,
		SMTPFrom: "Nimbus 團隊 <invitations@nraft.do>",
	}
	if err := m.SendInviteEmail(context.Background(), data, "victim@example.com\r\nBcc: attacker@evil.com"); err == nil {
		t.Fatalf("預期拒絕含 CRLF 注入的收件人信箱")
	}

	// 2. 本地 Mock SMTP 驗證 MAIL FROM 使用純信箱地址（不含顯示名稱）
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("監聽本地 mock SMTP 失敗: %v", err)
	}
	defer ln.Close()

	capturedMailFrom := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("220 mock.smtp ESMTP\r\n"))
		reader := bufio.NewReader(conn)
		inData := false
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil {
				return
			}
			trim := strings.TrimSpace(line)
			if inData {
				if trim == "." {
					inData = false
					_, _ = conn.Write([]byte("250 OK queued\r\n"))
				}
				continue
			}
			upper := strings.ToUpper(trim)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				_, _ = conn.Write([]byte("250-mock.smtp\r\n250 SIZE 10485760\r\n"))
			case strings.HasPrefix(upper, "MAIL FROM:"):
				capturedMailFrom <- trim
				_, _ = conn.Write([]byte("250 OK\r\n"))
			case strings.HasPrefix(upper, "RCPT TO:"):
				_, _ = conn.Write([]byte("250 OK\r\n"))
			case upper == "DATA":
				inData = true
				_, _ = conn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
			case upper == "QUIT":
				_, _ = conn.Write([]byte("221 Bye\r\n"))
				return
			default:
				_, _ = conn.Write([]byte("250 OK\r\n"))
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	mMock := &Mailer{
		SMTPHost: host,
		SMTPPort: port,
		SMTPFrom: "Nimbus 團隊 <invitations@nraft.do>",
	}
	if err := mMock.SendInviteEmail(context.Background(), data, "member@example.com"); err != nil {
		t.Fatalf("本地 Mock SMTP 發信失敗: %v", err)
	}
	gotMailFrom := <-capturedMailFrom
	if gotMailFrom != "MAIL FROM:<invitations@nraft.do>" {
		t.Fatalf("MAIL FROM 必須為純信箱地址 <invitations@nraft.do>，實際: %q", gotMailFrom)
	}

	// 3. 驗證 SMTP 遵循 ctx 逾時，不會無限期阻塞
	hangLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("監聽卡死 mock SMTP 失敗: %v", err)
	}
	defer hangLn.Close()
	go func() {
		conn, acceptErr := hangLn.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		time.Sleep(2 * time.Second)
	}()

	hHost, hPortStr, _ := net.SplitHostPort(hangLn.Addr().String())
	hPort, _ := strconv.Atoi(hPortStr)
	mHang := &Mailer{
		SMTPHost: hHost,
		SMTPPort: hPort,
		SMTPFrom: "Nimbus 團隊 <invitations@nraft.do>",
	}
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := mHang.SendInviteEmail(timeoutCtx, data, "member@example.com"); err == nil {
		t.Fatalf("預期逾時 SMTP 連線回傳錯誤")
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("SMTP 逾時未遵循 ctx deadline，耗時過長: %v", time.Since(start))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newResendInterceptClient(t *testing.T, server *httptest.Server, callCount *atomic.Int32) *http.Client {
	t.Helper()
	targetURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("解析 mock Resend URL 失敗: %v", err)
	}
	baseTransport := server.Client().Transport
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "api.resend.com" || req.URL.Path != "/emails" {
				return nil, fmt.Errorf("未預期的外部 HTTP 請求: %s", req.URL.String())
			}
			if callCount != nil {
				callCount.Add(1)
			}
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = targetURL.Scheme
			cloned.URL.Host = targetURL.Host
			cloned.Host = targetURL.Host
			return baseTransport.RoundTrip(cloned)
		}),
	}
}

type capturedSMTPMessage struct {
	MailFrom string
	RcptTo   string
	RawData  string
}

func startMockSMTPServer(t *testing.T) (host string, port int, captured <-chan capturedSMTPMessage) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("監聽本地 mock SMTP 失敗: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	ch := make(chan capturedSMTPMessage, 2)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("220 mock.smtp ESMTP\r\n"))
				reader := bufio.NewReader(c)
				var msg capturedSMTPMessage
				var dataBuf strings.Builder
				inData := false
				for {
					line, readErr := reader.ReadString('\n')
					if readErr != nil {
						return
					}
					trim := strings.TrimRight(line, "\r\n")
					if inData {
						if trim == "." {
							inData = false
							msg.RawData = dataBuf.String()
							ch <- msg
							_, _ = c.Write([]byte("250 OK queued\r\n"))
						} else {
							dataBuf.WriteString(line)
						}
						continue
					}
					upper := strings.ToUpper(strings.TrimSpace(trim))
					switch {
					case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
						_, _ = c.Write([]byte("250-mock.smtp\r\n250 SIZE 10485760\r\n"))
					case strings.HasPrefix(upper, "MAIL FROM:"):
						msg.MailFrom = strings.TrimSpace(trim)
						_, _ = c.Write([]byte("250 OK\r\n"))
					case strings.HasPrefix(upper, "RCPT TO:"):
						msg.RcptTo = strings.TrimSpace(trim)
						_, _ = c.Write([]byte("250 OK\r\n"))
					case upper == "DATA":
						inData = true
						_, _ = c.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
					case upper == "QUIT":
						_, _ = c.Write([]byte("221 Bye\r\n"))
						return
					default:
						_, _ = c.Write([]byte("250 OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("解析 mock SMTP 位址失敗: %v", err)
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatalf("解析 mock SMTP Port 失敗: %v", err)
	}
	return h, p, ch
}

func TestMailer_ResendNon2xxReturnsRealErrorWithoutMisleadingUnconfiguredMsg(t *testing.T) {
	mockResend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"statusCode":403,"message":"The nraft.do domain is not verified.","name":"validation_error"}`))
	}))
	defer mockResend.Close()

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	var calls atomic.Int32
	apiKey := "re_test_secret_key_never_leak"
	m := &Mailer{
		ResendAPIKey: apiKey,
		HTTPClient:   newResendInterceptClient(t, mockResend, &calls),
	}

	err := m.SendInviteEmail(context.Background(), InviteEmailData{
		InviterName:   "Owner",
		InviterEmail:  "owner@example.com",
		WorkspaceName: "核心團隊",
		Role:          "editor",
		MagicLink:     "https://nraft.do/invite?token=xyz",
	}, "member@example.com")

	if err == nil {
		t.Fatalf("Resend 回傳 403 時預期 SendInviteEmail 回傳錯誤")
	}
	if calls.Load() != 1 {
		t.Fatalf("預期呼叫 Resend API 1 次，實際: %d", calls.Load())
	}
	errMsg := err.Error()
	if !strings.Contains(errMsg, "403") || !strings.Contains(errMsg, "domain is not verified") {
		t.Fatalf("錯誤訊息應包含真實狀態碼 403 與原因 domain is not verified，實際: %q", errMsg)
	}
	if strings.Contains(errMsg, "未檢測到") || strings.Contains(errMsg, "尚未配置") {
		t.Fatalf("Resend 失敗時絕不得回傳誤導性未配置訊息，實際: %q", errMsg)
	}
	if strings.Contains(logBuf.String(), "未檢測到") {
		t.Fatalf("Resend 失敗時絕不得誤印未檢測到配置日誌，實際: %q", logBuf.String())
	}
	if strings.Contains(errMsg, apiKey) || strings.Contains(logBuf.String(), apiKey) {
		t.Fatalf("錯誤訊息與日誌絕不得洩漏 RESEND_API_KEY")
	}
}

func TestMailer_ResendFailureFallsBackToSMTPAndUsesSMTPUserAsDefaultFrom(t *testing.T) {
	mockResend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"statusCode":403,"message":"domain is not verified"}`))
	}))
	defer mockResend.Close()

	smtpHost, smtpPort, capturedCh := startMockSMTPServer(t)

	var resendCalls atomic.Int32
	m := &Mailer{
		ResendAPIKey: "re_test_fallback_key",
		SMTPHost:     smtpHost,
		SMTPPort:     smtpPort,
		SMTPUser:     "sender@gmail.com",
		SMTPFrom:     "",
		HTTPClient:   newResendInterceptClient(t, mockResend, &resendCalls),
	}

	err := m.SendInviteEmail(context.Background(), InviteEmailData{
		InviterName:   "耘子",
		InviterEmail:  "owner@example.com",
		WorkspaceName: "研發小組",
		Role:          "editor",
		MagicLink:     "https://nraft.do/invite?token=fallback-tok",
	}, "member@example.com")
	if err != nil {
		t.Fatalf("Resend 失敗後應自動切換至 SMTP 備援並成功寄出，實際錯誤: %v", err)
	}
	if resendCalls.Load() != 1 {
		t.Fatalf("auto 模式下應先嘗試 Resend 1 次，實際: %d", resendCalls.Load())
	}

	select {
	case got := <-capturedCh:
		if got.MailFrom != "MAIL FROM:<sender@gmail.com>" {
			t.Fatalf("SMTPFrom 留空時 MAIL FROM 應預設使用 SMTPUser (<sender@gmail.com>)，實際: %q", got.MailFrom)
		}
		if got.RcptTo != "RCPT TO:<member@example.com>" {
			t.Fatalf("RCPT TO 不符預期，實際: %q", got.RcptTo)
		}

		// 驗證原始郵件包含標準 RFC 5322 Date 標頭與 RFC 2047 編碼 From 標頭
		var rawFromHeader, rawDateHeader string
		for _, line := range strings.Split(got.RawData, "\r\n") {
			if line == "" {
				break
			}
			if strings.HasPrefix(line, "From: ") {
				rawFromHeader = strings.TrimPrefix(line, "From: ")
			}
			if strings.HasPrefix(line, "Date: ") {
				rawDateHeader = strings.TrimPrefix(line, "Date: ")
			}
		}
		if rawDateHeader == "" {
			t.Fatalf("SMTP 郵件缺少標準 Date: 標頭，原始資料: %s", got.RawData)
		}
		if _, parseDateErr := mail.ParseDate(rawDateHeader); parseDateErr != nil {
			t.Fatalf("SMTP Date 標頭不符合 RFC 5322 格式 (%q): %v", rawDateHeader, parseDateErr)
		}
		if !strings.Contains(strings.ToLower(rawFromHeader), "=?utf-8?") || !strings.Contains(rawFromHeader, "<sender@gmail.com>") {
			t.Fatalf("SMTP From 標頭應以 RFC 2047 編碼中文顯示名稱並包含 <sender@gmail.com>，實際: %q", rawFromHeader)
		}
		if strings.Contains(rawFromHeader, "團隊") {
			t.Fatalf("SMTP From 標頭不得含未編碼的原始非 ASCII 中文，實際: %q", rawFromHeader)
		}
		dec := new(mime.WordDecoder)
		decodedFrom, decErr := dec.DecodeHeader(rawFromHeader)
		if decErr != nil || !strings.Contains(decodedFrom, "Nimbus 團隊") {
			t.Fatalf("解碼後的 From 標頭應包含 Nimbus 團隊，實際: %q (err=%v)", decodedFrom, decErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("逾時未收到本地 Mock SMTP 捕獲訊息")
	}

	// 驗證 Resend 失敗且 SMTP 備援亦失敗時，回傳同時包含兩者原因的複合錯誤（絕不誤報未配置）
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("取得空閒本地 Port 失敗: %v", err)
	}
	closedHost, closedPortStr, _ := net.SplitHostPort(closedLn.Addr().String())
	closedPort, _ := strconv.Atoi(closedPortStr)
	_ = closedLn.Close()

	mBothFail := &Mailer{
		ResendAPIKey: "re_test_both_fail",
		SMTPHost:     closedHost,
		SMTPPort:     closedPort,
		SMTPUser:     "sender@gmail.com",
		HTTPClient:   newResendInterceptClient(t, mockResend, nil),
	}
	bothErr := mBothFail.SendInviteEmail(context.Background(), InviteEmailData{
		InviterName:   "Owner",
		WorkspaceName: "測試空間",
		Role:          "editor",
		MagicLink:     "https://nraft.do/invite?token=both-fail",
	}, "member@example.com")
	if bothErr == nil {
		t.Fatalf("Resend 與 SMTP 皆失敗時預期回傳錯誤")
	}
	bothErrMsg := bothErr.Error()
	if !strings.Contains(bothErrMsg, "Resend 發送失敗") || !strings.Contains(bothErrMsg, "SMTP 備援亦失敗") || !strings.Contains(bothErrMsg, "403") {
		t.Fatalf("雙通道皆失敗時應同時包含 Resend 與 SMTP 錯誤原因，實際: %q", bothErrMsg)
	}
	if strings.Contains(bothErrMsg, "未檢測到") || strings.Contains(bothErrMsg, "尚未配置") {
		t.Fatalf("雙通道失敗不得出現未配置誤導文案，實際: %q", bothErrMsg)
	}
}

func TestMailer_ProviderSMTPBypassesResend(t *testing.T) {
	var resendCalls atomic.Int32
	mockResend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"should-never-be-called"}`))
	}))
	defer mockResend.Close()

	smtpHost, smtpPort, capturedCh := startMockSMTPServer(t)

	m := &Mailer{
		Provider:     "smtp",
		ResendAPIKey: "re_dummy",
		SMTPHost:     smtpHost,
		SMTPPort:     smtpPort,
		SMTPUser:     "direct@gmail.com",
		HTTPClient:   newResendInterceptClient(t, mockResend, &resendCalls),
	}

	err := m.SendInviteEmail(context.Background(), InviteEmailData{
		InviterName:   "Owner",
		InviterEmail:  "owner@example.com",
		WorkspaceName: "直連 SMTP 空間",
		Role:          "viewer",
		MagicLink:     "https://nraft.do/invite?token=smtp-only",
	}, "member@example.com")
	if err != nil {
		t.Fatalf("Provider=smtp 發信預期成功，實際錯誤: %v", err)
	}
	if resendCalls.Load() != 0 {
		t.Fatalf("Provider=smtp 絕不得發起任何 Resend HTTP 請求，實際呼叫次數: %d", resendCalls.Load())
	}

	select {
	case got := <-capturedCh:
		if got.MailFrom != "MAIL FROM:<direct@gmail.com>" {
			t.Fatalf("預期 MAIL FROM:<direct@gmail.com>，實際: %q", got.MailFrom)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("逾時未收到 Mock SMTP 訊息")
	}

	// 驗證強制模式缺少必要配置時回傳明確錯誤，且不嘗試其他通道
	mMissingSMTP := &Mailer{
		Provider:     "smtp",
		ResendAPIKey: "re_dummy",
		HTTPClient:   newResendInterceptClient(t, mockResend, &resendCalls),
	}
	if err := mMissingSMTP.SendInviteEmail(context.Background(), InviteEmailData{MagicLink: "https://nraft.do/invite?token=1"}, "member@example.com"); err == nil || !strings.Contains(err.Error(), "MAIL_PROVIDER=smtp 但尚未配置 SMTP_HOST") {
		t.Fatalf("Provider=smtp 缺 SMTP_HOST 應回傳明確錯誤，實際: %v", err)
	}
	if resendCalls.Load() != 0 {
		t.Fatalf("Provider=smtp 缺 SMTP_HOST 時亦不可誤觸 Resend，實際呼叫次數: %d", resendCalls.Load())
	}

	mMissingResend := &Mailer{
		Provider: "resend",
		SMTPHost: smtpHost,
		SMTPPort: smtpPort,
	}
	if err := mMissingResend.SendInviteEmail(context.Background(), InviteEmailData{MagicLink: "https://nraft.do/invite?token=2"}, "member@example.com"); err == nil || !strings.Contains(err.Error(), "MAIL_PROVIDER=resend 但尚未配置 RESEND_API_KEY") {
		t.Fatalf("Provider=resend 缺 RESEND_API_KEY 應回傳明確錯誤，實際: %v", err)
	}
}

func TestMailer_NewMailerFromEnvAndDescribeConfigNoSecrets(t *testing.T) {
	secretResendKey := "re_top_secret_api_key_987654321"
	secretSMTPPass := "gmail_app_secret_pass_123456789"

	t.Run("解析完整環境變數與 DescribeConfig 零密鑰外洩", func(t *testing.T) {
		t.Setenv("MAIL_PROVIDER", "  SMTP ")
		t.Setenv("RESEND_API_KEY", "  "+secretResendKey+"  ")
		t.Setenv("RESEND_FROM", "Nraft Resend <noreply@resend.example.com>")
		t.Setenv("MAIL_FROM", "Nraft Primary <primary@example.com>")
		t.Setenv("SMTP_FROM", "Legacy SMTP <legacy@example.com>")
		t.Setenv("SMTP_HOST", "smtp.gmail.com")
		t.Setenv("SMTP_PORT", "465")
		t.Setenv("SMTP_USER", "sender@gmail.com")
		t.Setenv("SMTP_PASS", secretSMTPPass)
		t.Setenv("APP_BASE_URL", "https://app.nraft.do/")

		m := NewMailerFromEnv()
		if m.Provider != "smtp" {
			t.Fatalf("Provider 預期正規化為 smtp，實際: %q", m.Provider)
		}
		if m.ResendAPIKey != secretResendKey {
			t.Fatalf("ResendAPIKey 解析不正確")
		}
		if m.ResendFrom != "Nraft Resend <noreply@resend.example.com>" {
			t.Fatalf("ResendFrom 解析不正確: %q", m.ResendFrom)
		}
		if m.SMTPFrom != "Nraft Primary <primary@example.com>" {
			t.Fatalf("SMTPFrom 應優先取 MAIL_FROM，實際: %q", m.SMTPFrom)
		}
		if m.SMTPHost != "smtp.gmail.com" || m.SMTPPort != 465 || m.SMTPUser != "sender@gmail.com" || m.SMTPPass != secretSMTPPass {
			t.Fatalf("SMTP 設定解析不符預期: host=%q port=%d user=%q", m.SMTPHost, m.SMTPPort, m.SMTPUser)
		}
		if m.AppBaseURL != "https://app.nraft.do" {
			t.Fatalf("AppBaseURL 應去除尾端斜線，實際: %q", m.AppBaseURL)
		}

		summary := m.DescribeConfig()
		if strings.Contains(summary, secretResendKey) {
			t.Fatalf("DescribeConfig 嚴禁輸出 RESEND_API_KEY 原文: %s", summary)
		}
		if strings.Contains(summary, secretSMTPPass) {
			t.Fatalf("DescribeConfig 嚴禁輸出 SMTP_PASS 原文: %s", summary)
		}
		for _, want := range []string{"mode=smtp", "channels=smtp", "smtp=smtp.gmail.com:465", "primary@example.com"} {
			if !strings.Contains(summary, want) {
				t.Fatalf("DescribeConfig 缺少必要診斷資訊 %q，實際: %s", want, summary)
			}
		}
	})

	t.Run("MAIL_FROM 與 SMTP_FROM 皆空時保留空字串並由 SMTPUser 動態推導", func(t *testing.T) {
		t.Setenv("MAIL_PROVIDER", "")
		t.Setenv("RESEND_API_KEY", secretResendKey)
		t.Setenv("RESEND_FROM", "")
		t.Setenv("MAIL_FROM", "")
		t.Setenv("SMTP_FROM", "")
		t.Setenv("SMTP_HOST", "smtp.gmail.com")
		t.Setenv("SMTP_PORT", "587")
		t.Setenv("SMTP_USER", "team.sender@gmail.com")
		t.Setenv("SMTP_PASS", secretSMTPPass)

		m := NewMailerFromEnv()
		if m.SMTPFrom != "" {
			t.Fatalf("MAIL_FROM 與 SMTP_FROM 皆空時 SMTPFrom 必須保留空字串，實際: %q", m.SMTPFrom)
		}
		if got := m.resolveSMTPFrom(); got != "Nimbus 團隊 <team.sender@gmail.com>" {
			t.Fatalf("resolveSMTPFrom 應動態使用 SMTPUser，實際: %q", got)
		}
		if got := m.resolveResendFrom(); got != defaultFromAddress {
			t.Fatalf("resolveResendFrom 未設自訂 From 時應回預設值，實際: %q", got)
		}

		summary := m.DescribeConfig()
		if strings.Contains(summary, secretResendKey) || strings.Contains(summary, secretSMTPPass) {
			t.Fatalf("DescribeConfig 洩漏了密鑰: %s", summary)
		}
		if !strings.Contains(summary, "mode=auto") || !strings.Contains(summary, "channels=resend,smtp") || !strings.Contains(summary, "team.sender@gmail.com") {
			t.Fatalf("DescribeConfig 內容不符預期: %s", summary)
		}
	})

	t.Run("MAIL_FROM 為空時退回 SMTP_FROM", func(t *testing.T) {
		t.Setenv("MAIL_FROM", "")
		t.Setenv("SMTP_FROM", "Nraft SMTP <smtp-only@example.com>")
		t.Setenv("RESEND_API_KEY", "")
		t.Setenv("SMTP_HOST", "")

		m := NewMailerFromEnv()
		if m.SMTPFrom != "Nraft SMTP <smtp-only@example.com>" {
			t.Fatalf("MAIL_FROM 為空時應回退讀取 SMTP_FROM，實際: %q", m.SMTPFrom)
		}
	})
}
