package handlers

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestLiffClientError_ValidOriginAndLogFields(t *testing.T) {
	var logBuf strings.Builder
	var logMu sync.Mutex
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, b: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	body := `{"where":"boot","stage":"liff_init","name":"InitError","message":"timeout waiting for liff.init","ua":"Line/14.0"}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(body))
	req.Header.Set("Origin", "https://liff.example.com")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "203.0.113.42, 10.0.0.1")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 No Content, got %d", resp.StatusCode)
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	for _, want := range []string{
		"LIFF boot error",
		"where=boot",
		"stage=liff_init",
		"name=InitError",
		"timeout waiting for liff.init",
		"Line/14.0",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected log to contain %q, got:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "203.0.113.42") {
		t.Errorf("log must not contain full client IP, got:\n%s", logs)
	}
}

func TestLiffClientError_TextPlainSendBeacon(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	body := `{"where":"ws","stage":"connect","name":"CloseError","message":"closed 1006","ua":"Mozilla/5.0"}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(body))
	req.Header.Set("Origin", "https://liff.example.com")
	req.Header.Set("Content-Type", "text/plain; charset=UTF-8")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 No Content for text/plain sendBeacon, got %d", resp.StatusCode)
	}
}

func TestLiffClientError_OriginRejectedAndFailClosed(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	// Fail closed when no origins configured
	srv.Config.VoiceAllowedOrigins = nil
	srv.Config.AppBaseURL = ""
	srv.Config.WebhookDomain = ""
	srv.Config.VoiceAllowUnauthenticated = false

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(`{"where":"boot"}`))
	req.Header.Set("Origin", "https://evil.example.com")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when no origins configured, got %d", resp.StatusCode)
	}

	// Configured origin, wrong Origin header -> 403
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(`{"where":"boot"}`))
	req2.Header.Set("Origin", "https://evil.example.com")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong Origin, got %d", resp2.StatusCode)
	}
}

func TestLiffClientError_OversizedBody413AndInvalidJSON400(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// > 2KB body -> 413
	huge := `{"where":"boot","message":"` + strings.Repeat("X", 2500) + `"}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(huge))
	req.Header.Set("Origin", "https://liff.example.com")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Request Entity Too Large, got %d", resp.StatusCode)
	}

	// Invalid JSON -> 400
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(`{not-json`))
	badReq.Header.Set("Origin", "https://liff.example.com")
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for invalid JSON, got %d", badResp.StatusCode)
	}
}

func TestLiffClientError_StripsNewlinesAndClipsFields(t *testing.T) {
	var logBuf strings.Builder
	var logMu sync.Mutex
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, b: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	longWhere := "w" + strings.Repeat("a", 40)
	longStage := "s" + strings.Repeat("b", 40)
	longName := "n" + strings.Repeat("c", 90)
	longMsg := "line1\nforged=true\r\n" + strings.Repeat("d", 350)
	longUA := "ua\nline2\r" + strings.Repeat("e", 250)

	body := `{"where":"` + longWhere + `","stage":"` + longStage + `","name":"` + longName + `","message":"` +
		strings.ReplaceAll(strings.ReplaceAll(longMsg, "\r", `\r`), "\n", `\n`) + `","ua":"` +
		strings.ReplaceAll(strings.ReplaceAll(longUA, "\r", `\r`), "\n", `\n`) + `"}`

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(body))
	req.Header.Set("Origin", "https://liff.example.com")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204, got %d", resp.StatusCode)
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	// Find the LIFF boot error log line
	var bootLine string
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if strings.Contains(line, "LIFF boot error") {
			bootLine = line
			break
		}
	}
	if bootLine == "" {
		t.Fatalf("expected LIFF boot error log line, got:\n%s", logs)
	}
	if strings.Contains(bootLine, `\n`) || strings.Contains(bootLine, `\r`) {
		t.Errorf("newlines were not stripped from log line:\n%s", bootLine)
	}
	if strings.Contains(bootLine, strings.Repeat("a", 25)) {
		t.Errorf("where field was not clipped to 20 runes:\n%s", bootLine)
	}
	if strings.Contains(bootLine, strings.Repeat("b", 25)) {
		t.Errorf("stage field was not clipped to 20 runes:\n%s", bootLine)
	}
	if strings.Contains(bootLine, strings.Repeat("c", 65)) {
		t.Errorf("name field was not clipped to 60 runes:\n%s", bootLine)
	}
	if strings.Contains(bootLine, strings.Repeat("d", 305)) {
		t.Errorf("message field was not clipped to 300 runes:\n%s", bootLine)
	}
	if strings.Contains(bootLine, strings.Repeat("e", 205)) {
		t.Errorf("ua field was not clipped to 200 runes:\n%s", bootLine)
	}
}

func TestLiffClientError_RateLimit429(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	send := func(xff string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(`{"where":"boot","stage":"init"}`))
		req.Header.Set("Origin", "https://liff.example.com")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", xff)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// First 20 requests from IP A succeed with 204
	for i := 0; i < 20; i++ {
		if code := send("10.0.0.1, 198.51.100.10"); code != http.StatusNoContent {
			t.Fatalf("request %d from IP A: expected 204, got %d", i+1, code)
		}
	}
	// 21st request from IP A is rate limited with 429
	if code := send("198.51.100.10"); code != http.StatusTooManyRequests {
		t.Fatalf("21st request from IP A: expected 429 Too Many Requests, got %d", code)
	}
	// Request from a different IP B still succeeds with 204
	if code := send("198.51.100.20"); code != http.StatusNoContent {
		t.Fatalf("request from IP B: expected 204, got %d", code)
	}
}

func TestLiffClientError_RateLimitUsesLastXFFEntry(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()
	srv.Config.VoiceAllowedOrigins = []string{"https://liff.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	send := func(xff string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/liff/client-error", strings.NewReader(`{"where":"boot","stage":"init"}`))
		req.Header.Set("Origin", "https://liff.example.com")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", xff)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Spoofing different first XFF entries while sharing the real client IP at the end
	// must NOT bypass rate limiting.
	for i := 0; i < 20; i++ {
		spoofed := "1.1.1." + string(rune('1'+i%9)) + ", 9.9.9.9"
		if i >= 10 {
			spoofed = "2.2.2." + string(rune('1'+i%9)) + ", 9.9.9.9"
		}
		if code := send(spoofed); code != http.StatusNoContent {
			t.Fatalf("request %d (%q): expected 204, got %d", i+1, spoofed, code)
		}
	}
	if code := send("3.3.3.3, 9.9.9.9"); code != http.StatusTooManyRequests {
		t.Fatalf("21st request with spoofed first XFF and same last IP 9.9.9.9: expected 429, got %d", code)
	}
}
