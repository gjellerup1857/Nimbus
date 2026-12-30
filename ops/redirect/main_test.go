package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestHealthz(t *testing.T) {
	handler := newRedirectHandler("https://new.nraft.do")

	t.Run("GET /healthz returns 200 ok", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://legacy.example.com/healthz", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		res := rec.Result()
		defer res.Body.Close()

		if res.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d", res.StatusCode)
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("failed reading body: %v", err)
		}
		if string(body) != "ok" {
			t.Fatalf("expected body %q, got %q", "ok", string(body))
		}
		if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("expected X-Content-Type-Options nosniff, got %q", got)
		}
	})

	t.Run("HEAD /healthz returns 200 with empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "http://legacy.example.com/healthz", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		res := rec.Result()
		defer res.Body.Close()

		if res.StatusCode != http.StatusOK {
			t.Fatalf("expected status 200, got %d", res.StatusCode)
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("failed reading body: %v", err)
		}
		if len(body) != 0 {
			t.Fatalf("expected empty body for HEAD, got %q", string(body))
		}
	})
}

func TestPermanentRedirects(t *testing.T) {
	const targetOrigin = "https://new.nraft.do"
	handler := newRedirectHandler(targetOrigin)

	cases := []struct {
		name     string
		method   string
		reqURL   string
		expected string
	}{
		{
			name:     "root path",
			method:   http.MethodGet,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/",
			expected: targetOrigin + "/",
		},
		{
			name:     "document route",
			method:   http.MethodGet,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/doc/doc-540bd645",
			expected: targetOrigin + "/doc/doc-540bd645",
		},
		{
			name:     "invite route with multiple query params",
			method:   http.MethodGet,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/invite?token=abc-123&role=viewer",
			expected: targetOrigin + "/invite?token=abc-123&role=viewer",
		},
		{
			name:     "public static html path",
			method:   http.MethodGet,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/public/ws-1/guide.html",
			expected: targetOrigin + "/public/ws-1/guide.html",
		},
		{
			name:     "doc route with workspace query param",
			method:   http.MethodGet,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/doc/doc-540bd645?ws=ws-42&view=split",
			expected: targetOrigin + "/doc/doc-540bd645?ws=ws-42&view=split",
		},
		{
			name:     "percent-encoded path and query preserved",
			method:   http.MethodGet,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/doc/hello%20world?q=%E6%B8%AC%E8%A9%A6&k=v",
			expected: targetOrigin + "/doc/hello%20world?q=%E6%B8%AC%E8%A9%A6&k=v",
		},
		{
			name:     "HEAD request redirects with 301",
			method:   http.MethodHead,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/doc/doc-540bd645",
			expected: targetOrigin + "/doc/doc-540bd645",
		},
		{
			name:     "POST request redirects with 301",
			method:   http.MethodPost,
			reqURL:   "http://nraft-docs-rebecca.fly.dev/api/v1/docs?ws=1",
			expected: targetOrigin + "/api/v1/docs?ws=1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.reqURL, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			res := rec.Result()
			defer res.Body.Close()

			if res.StatusCode != http.StatusMovedPermanently {
				t.Fatalf("expected status 301, got %d", res.StatusCode)
			}
			if got := res.Header.Get("Location"); got != tc.expected {
				t.Fatalf("expected Location %q, got %q", tc.expected, got)
			}
			if got := res.Header.Get("Strict-Transport-Security"); got != hstsHeaderValue {
				t.Fatalf("expected HSTS %q, got %q", hstsHeaderValue, got)
			}
			if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("expected X-Content-Type-Options nosniff, got %q", got)
			}
			if got := res.Header.Get("Cache-Control"); got != redirectCacheValue {
				t.Fatalf("expected Cache-Control %q, got %q", redirectCacheValue, got)
			}
		})
	}
}

func TestOpenRedirectDefense(t *testing.T) {
	const targetOrigin = "https://new.nraft.do"
	handler := newRedirectHandler(targetOrigin)

	cases := []struct {
		name         string
		path         string
		rawQuery     string
		spoofHost    string
		fwdHost      string
		expectedLoc  string
		expectedPath string
	}{
		{
			name:         "double leading slash protocol-relative attack",
			path:         "//evil.com/phish",
			spoofHost:    "evil.com",
			fwdHost:      "evil.com",
			expectedLoc:  targetOrigin + "/evil.com/phish",
			expectedPath: "/evil.com/phish",
		},
		{
			name:         "triple leading slash with spoofed headers and query",
			path:         "///evil.com/phish",
			rawQuery:     "token=steal",
			spoofHost:    "evil.com:443",
			fwdHost:      "evil.com",
			expectedLoc:  targetOrigin + "/evil.com/phish?token=steal",
			expectedPath: "/evil.com/phish",
		},
		{
			name:         "normal path with spoofed Host and X-Forwarded-Host",
			path:         "/doc/doc-540bd645",
			spoofHost:    "evil.com",
			fwdHost:      "evil.com",
			expectedLoc:  targetOrigin + "/doc/doc-540bd645",
			expectedPath: "/doc/doc-540bd645",
		},
		{
			name:         "backslash smuggling attempt",
			path:         `/\evil.com/phish`,
			spoofHost:    "evil.com",
			fwdHost:      "evil.com",
			expectedLoc:  targetOrigin + "/%5Cevil.com/phish",
			expectedPath: `/\evil.com/phish`,
		},
		{
			name:         "only slashes collapse to single root slash",
			path:         "////",
			spoofHost:    "evil.com",
			fwdHost:      "evil.com",
			expectedLoc:  targetOrigin + "/",
			expectedPath: "/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{
				Method: http.MethodGet,
				Host:   tc.spoofHost,
				URL: &url.URL{
					Scheme:   "https",
					Host:     tc.spoofHost,
					Path:     tc.path,
					RawQuery: tc.rawQuery,
				},
				Header: make(http.Header),
			}
			req.Header.Set("Host", tc.spoofHost)
			req.Header.Set("X-Forwarded-Host", tc.fwdHost)
			req.Header.Set("X-Forwarded-Proto", "http")
			req.Header.Set("Forwarded", "host=evil.com;proto=http")

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			res := rec.Result()
			defer res.Body.Close()

			if res.StatusCode != http.StatusMovedPermanently {
				t.Fatalf("expected status 301, got %d", res.StatusCode)
			}

			loc := res.Header.Get("Location")
			if loc != tc.expectedLoc {
				t.Fatalf("expected Location %q, got %q", tc.expectedLoc, loc)
			}

			parsed, err := url.Parse(loc)
			if err != nil {
				t.Fatalf("Location %q is not a valid URL: %v", loc, err)
			}
			if parsed.Scheme != "https" || parsed.Host != "new.nraft.do" {
				t.Fatalf("redirect escaped target origin: scheme=%q host=%q", parsed.Scheme, parsed.Host)
			}
			if strings.HasPrefix(parsed.EscapedPath(), "//") {
				t.Fatalf("redirect path must not start with double slash: %q", parsed.EscapedPath())
			}
			if parsed.Path != tc.expectedPath {
				t.Fatalf("expected parsed path %q, got %q", tc.expectedPath, parsed.Path)
			}
		})
	}
}

func TestOpenRedirectOverRealHTTPServer(t *testing.T) {
	const targetOrigin = "https://new.nraft.do"
	ts := httptest.NewServer(newRedirectHandler(targetOrigin))
	defer ts.Close()

	serverURL, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}

	conn, err := net.Dial("tcp", serverURL.Host)
	if err != nil {
		t.Fatalf("dial test server: %v", err)
	}
	defer conn.Close()

	rawReq := fmt.Sprintf(
		"GET //evil.com/phish?x=1 HTTP/1.1\r\nHost: evil.com\r\nX-Forwarded-Host: evil.com\r\nConnection: close\r\n\r\n",
	)
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw request: %v", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read raw response: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("expected 301 over real TCP, got %d", resp.StatusCode)
	}
	want := targetOrigin + "/evil.com/phish?x=1"
	if got := resp.Header.Get("Location"); got != want {
		t.Fatalf("expected Location %q over real TCP, got %q", want, got)
	}
}

func TestParseTargetBaseURL(t *testing.T) {
	validCases := []struct {
		input string
		want  string
	}{
		{"https://new.nraft.do", "https://new.nraft.do"},
		{"http://localhost:8080", "http://localhost:8080"},
		{"https://sub.domain.example.com:8443", "https://sub.domain.example.com:8443"},
		{"HTTPS://App.Nraft.DO", "https://app.nraft.do"},
		{"http://[::1]:3000", "http://[::1]:3000"},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.input, func(t *testing.T) {
			got, err := parseTargetBaseURL(tc.input)
			if err != nil {
				t.Fatalf("expected valid origin for %q, got error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, got)
			}
		})
	}

	invalidCases := []struct {
		name  string
		input string
	}{
		{"empty string", ""},
		{"whitespace only", "   "},
		{"leading space", " https://new.nraft.do"},
		{"trailing space", "https://new.nraft.do "},
		{"javascript scheme", "javascript:alert(1)"},
		{"data scheme", "data:text/html,<script>alert(1)</script>"},
		{"ftp scheme", "ftp://new.nraft.do"},
		{"scheme-relative", "//new.nraft.do"},
		{"relative path", "/docs"},
		{"opaque url without slashes", "https:new.nraft.do"},
		{"trailing slash path", "https://new.nraft.do/"},
		{"non-empty path", "https://new.nraft.do/app"},
		{"query string", "https://new.nraft.do?foo=bar"},
		{"empty query marker", "https://new.nraft.do?"},
		{"fragment", "https://new.nraft.do#section"},
		{"empty fragment marker", "https://new.nraft.do#"},
		{"newline LF injection", "https://new.nraft.do\nX-Evil: 1"},
		{"CRLF injection", "https://new.nraft.do\r\nSet-Cookie: a=b"},
		{"trailing newline", "https://new.nraft.do\n"},
		{"null byte control char", "https://new.nraft.do\x00"},
		{"tab character", "https://new.nraft.do\t"},
		{"userinfo credential", "https://user:pass@new.nraft.do"},
		{"userinfo spoof", "https://evil.com@new.nraft.do"},
		{"missing host", "https://"},
		{"missing hostname with port", "https://:443"},
		{"invalid port out of range", "https://new.nraft.do:70000"},
		{"invalid port zero", "https://new.nraft.do:0"},
		{"invalid port non-numeric", "https://new.nraft.do:abc"},
		{"trailing colon empty port", "https://new.nraft.do:"},
		{"ipv6 trailing colon empty port", "http://[::1]:"},
		{"backslash", `https://new.nraft.do\evil`},
		{"empty host label", "https://..nraft.do"},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if got, err := parseTargetBaseURL(tc.input); err == nil {
				t.Fatalf("expected error for %q, but accepted as %q", tc.input, got)
			}
		})
	}
}

func TestParsePort(t *testing.T) {
	if got, err := parsePort(""); err != nil || got != "8080" {
		t.Fatalf("expected default 8080, got %q (err=%v)", got, err)
	}
	if got, err := parsePort("9090"); err != nil || got != "9090" {
		t.Fatalf("expected 9090, got %q (err=%v)", got, err)
	}
	for _, bad := range []string{"0", "65536", "-1", "abc", "+8080"} {
		if got, err := parsePort(bad); err == nil {
			t.Fatalf("expected error for invalid port %q, got %q", bad, got)
		}
	}
}
