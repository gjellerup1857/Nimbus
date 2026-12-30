package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const (
	defaultPort        = "8080"
	readHeaderTimeout  = 10 * time.Second
	readTimeout        = 15 * time.Second
	writeTimeout       = 15 * time.Second
	idleTimeout        = 60 * time.Second
	shutdownTimeout    = 10 * time.Second
	hstsHeaderValue    = "max-age=31536000; includeSubDomains"
	redirectCacheValue = "public, max-age=3600"
)

// parsePort validates PORT (defaults to 8080 when unset/blank).
func parsePort(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultPort, nil
	}
	port, err := strconv.Atoi(trimmed)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != trimmed {
		return "", fmt.Errorf("invalid PORT %q: must be an integer between 1 and 65535", raw)
	}
	return trimmed, nil
}

// parseTargetBaseURL strictly validates TARGET_BASE_URL as a single http/https
// origin (scheme://host[:port]) with no path, query, fragment, userinfo,
// whitespace, backslash, or control characters.
func parseTargetBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("TARGET_BASE_URL is required and cannot be empty")
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b < 0x20 || b == 0x7f {
			return "", errors.New("TARGET_BASE_URL must not contain control characters")
		}
	}
	for _, r := range raw {
		if unicode.IsSpace(r) {
			return "", errors.New("TARGET_BASE_URL must not contain whitespace")
		}
	}
	if strings.ContainsAny(raw, "?#\\") {
		return "", errors.New("TARGET_BASE_URL must not contain query, fragment, or backslash")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid TARGET_BASE_URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("TARGET_BASE_URL scheme must be http or https, got %q", u.Scheme)
	}
	if u.Opaque != "" {
		return "", errors.New("TARGET_BASE_URL must use hierarchical scheme://host format")
	}
	if u.User != nil {
		return "", errors.New("TARGET_BASE_URL must not contain userinfo")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("TARGET_BASE_URL must include a non-empty host")
	}
	host := u.Hostname()
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return "", fmt.Errorf("TARGET_BASE_URL contains invalid hostname %q", host)
	}
	if p := u.Port(); p != "" {
		portNum, err := strconv.Atoi(p)
		if err != nil || portNum < 1 || portNum > 65535 || strconv.Itoa(portNum) != p {
			return "", fmt.Errorf("TARGET_BASE_URL contains invalid port %q", p)
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("TARGET_BASE_URL contains empty port in host %q", u.Host)
	}
	if u.Path != "" || u.RawPath != "" {
		return "", errors.New("TARGET_BASE_URL must be a bare origin without path")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", errors.New("TARGET_BASE_URL must not contain query or fragment")
	}

	return scheme + "://" + strings.ToLower(u.Host), nil
}

// stripControlChars removes ASCII control characters to defend against header injection.
func stripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// normalizeRedirectPath collapses any leading slashes to a single "/" and
// neutralizes stray backslashes or control characters to prevent protocol-relative
// open redirects such as "//evil.com/phish".
func normalizeRedirectPath(escapedPath string) string {
	clean := stripControlChars(escapedPath)
	clean = strings.ReplaceAll(clean, "\\", "%5C")
	trimmed := strings.TrimLeft(clean, "/")
	return "/" + trimmed
}

// buildRedirectTarget constructs the final absolute redirect URL strictly anchored
// to the server-validated targetBaseURL.
func buildRedirectTarget(targetBaseURL string, reqURL *url.URL) string {
	if reqURL == nil {
		return targetBaseURL + "/"
	}
	path := normalizeRedirectPath(reqURL.EscapedPath())
	target := targetBaseURL + path
	if q := stripControlChars(reqURL.RawQuery); q != "" {
		target += "?" + q
	}
	return target
}

func newRedirectHandler(targetBaseURL string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("ok"))
			}
			return
		}

		// Never trust r.Host, X-Forwarded-Host, or r.URL.Host/Scheme.
		target := buildRedirectTarget(targetBaseURL, r.URL)
		h := w.Header()
		h.Set("Strict-Transport-Security", hstsHeaderValue)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", redirectCacheValue)
		h.Set("Location", target)
		w.WriteHeader(http.StatusMovedPermanently)
	})
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
}

func main() {
	targetBaseURL, err := parseTargetBaseURL(os.Getenv("TARGET_BASE_URL"))
	if err != nil {
		log.Fatalf("startup configuration error: %v", err)
	}

	port, err := parsePort(os.Getenv("PORT"))
	if err != nil {
		log.Fatalf("startup configuration error: %v", err)
	}

	srv := newServer(":"+port, newRedirectHandler(targetBaseURL))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("legacy 301 redirector listening on :%s -> %s", port, targetBaseURL)
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			log.Fatalf("server error: %v", serveErr)
		}
	case <-ctx.Done():
		log.Printf("shutdown signal received, draining connections...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Fatalf("graceful shutdown failed: %v", err)
		}
		log.Printf("server stopped cleanly")
	}
}
