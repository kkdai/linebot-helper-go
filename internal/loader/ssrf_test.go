package loader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestValidateURL(t *testing.T) {
	tests := []struct {
		name    string
		rawURL  string
		wantErr bool
	}{
		{name: "file scheme", rawURL: "file:///etc/passwd", wantErr: true},
		{name: "ftp scheme", rawURL: "ftp://example.com/file", wantErr: true},
		{name: "javascript scheme", rawURL: "javascript:alert(1)", wantErr: true},
		{name: "userinfo", rawURL: "http://user:pw@host/", wantErr: true},
		{name: "empty host", rawURL: "http:///path", wantErr: true},
		{name: "loopback ipv4", rawURL: "http://127.0.0.1", wantErr: true},
		{name: "localhost", rawURL: "http://localhost", wantErr: true},
		{name: "localhost with port", rawURL: "http://localhost:8080/", wantErr: true},
		{name: "localhost uppercase trailing dot", rawURL: "http://LOCALHOST./", wantErr: true},
		{name: "subdomain localhost", rawURL: "http://app.localhost/", wantErr: true},
		{name: "subdomain localhost uppercase trailing dot", rawURL: "http://sub.LOCALHOST.:8080/", wantErr: true},
		{name: "metadata ip", rawURL: "http://169.254.169.254/", wantErr: true},
		{name: "metadata hostname", rawURL: "http://metadata.google.internal/", wantErr: true},
		{name: "loopback ipv6", rawURL: "http://[::1]/", wantErr: true},
		{name: "private 10/8", rawURL: "http://10.0.0.1", wantErr: true},
		{name: "private 192.168/16", rawURL: "http://192.168.1.1", wantErr: true},
		{name: "ipv4-mapped ipv6 loopback", rawURL: "http://[::ffff:127.0.0.1]/", wantErr: true},
		{name: "decimal loopback", rawURL: "http://2130706433/", wantErr: true},
		{name: "octal loopback", rawURL: "http://0177.0.0.1/", wantErr: true},
		{name: "hex loopback", rawURL: "http://0x7f000001/", wantErr: true},
		{name: "public https", rawURL: "https://example.com/", wantErr: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateURL(tc.rawURL)
			if tc.wantErr && err == nil {
				t.Errorf("ValidateURL(%q) = nil, want error", tc.rawURL)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("ValidateURL(%q) = %v, want nil", tc.rawURL, err)
			}
		})
	}
}

func TestIsBlockedIP(t *testing.T) {
	tests := []struct {
		ip      string
		blocked bool
	}{
		{"100.64.0.1", true},
		{"172.16.0.1", true},
		{"127.0.0.1", true},
		{"169.254.169.254", true},
		{"10.0.0.1", true},
		{"192.168.1.1", true},
		{"0.0.0.0", true},
		{"224.0.0.1", true},
		{"::1", true},
		{"fc00::1", true},
		{"fe80::1", true},
		{"::ffff:127.0.0.1", true},
		{"::ffff:169.254.169.254", true},
		{"8.8.8.8", false},
		{"2001:4860:4860::8888", false},
	}

	for _, tc := range tests {
		t.Run(tc.ip, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.ip)
			if got := isBlockedIP(addr); got != tc.blocked {
				t.Errorf("isBlockedIP(%s) = %v, want %v", tc.ip, got, tc.blocked)
			}
		})
	}
}

func TestNewSafeHTTPClientBlocksLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	client := NewSafeHTTPClient(5 * time.Second)
	_, err := client.Get(srv.URL)
	if err == nil {
		t.Fatal("expected error connecting to 127.0.0.1, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "blocked address") {
		t.Errorf("expected error mentioning 'blocked address', got: %v", err)
	}
}

func TestNewSafeHTTPClientIgnoresEnvProxy(t *testing.T) {
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("proxied"))
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)

	client := NewSafeHTTPClient(5 * time.Second)
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", client.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("expected transport.Proxy to be nil to prevent proxy bypass")
	}

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer targetSrv.Close()

	if _, err := client.Get(targetSrv.URL); err == nil || !strings.Contains(strings.ToLower(err.Error()), "blocked address") {
		t.Fatalf("expected blocked address error even with HTTP_PROXY set, got: %v", err)
	}
}

func TestNewSafeHTTPClientCheckRedirect(t *testing.T) {
	client := NewSafeHTTPClient(5 * time.Second)
	if client.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect to be configured")
	}

	t.Run("blocks metadata redirect target", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
		if err != nil {
			t.Fatal(err)
		}
		prev, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
		if err := client.CheckRedirect(req, []*http.Request{prev}); err == nil {
			t.Error("expected redirect to metadata IP to be rejected")
		}
	})

	t.Run("rejects 6 hops", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://example.com/final", nil)
		if err != nil {
			t.Fatal(err)
		}
		via := make([]*http.Request, 6)
		for i := range via {
			via[i], _ = http.NewRequest(http.MethodGet, "https://example.com/hop", nil)
		}
		if err := client.CheckRedirect(req, via); err == nil {
			t.Error("expected 6 redirect hops to be rejected")
		}
	})

	t.Run("allows public redirect within cap", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "https://example.com/next", nil)
		if err != nil {
			t.Fatal(err)
		}
		prev, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
		if err := client.CheckRedirect(req, []*http.Request{prev}); err != nil {
			t.Errorf("expected public redirect to be allowed, got: %v", err)
		}
	})
}

func TestBodySizeLimit(t *testing.T) {
	origLimit := bodyReadLimit
	bodyReadLimit = 1024
	t.Cleanup(func() {
		bodyReadLimit = origLimit
	})

	oversized := strings.Repeat("a", 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><body>" + oversized + "</body></html>"))
	}))
	defer srv.Close()

	plainClient := srv.Client()

	if _, err := LoadHTMLWithHTTP(context.Background(), srv.URL, false, plainClient); err == nil {
		t.Error("LoadHTMLWithHTTP: expected error for oversized body, got nil")
	}

	if _, err := LoadDocument(context.Background(), srv.URL, "csv", plainClient); err == nil {
		t.Error("LoadDocument: expected error for oversized body, got nil")
	}
}

func TestLoadURLContentRejectsBlockedURLBeforeSingleFile(t *testing.T) {
	l := NewLoader("", "single-file")
	called := false
	l.SingleFileRunner = func(ctx context.Context, rawURL, singleFilePath string) (string, error) {
		called = true
		return "should not run", nil
	}

	res := l.LoadURLContent(context.Background(), "http://169.254.169.254/latest/meta-data/", "normal")
	if res.Status != "error" || res.ErrorMessage == "" {
		t.Errorf("expected error ContentResult, got %+v", res)
	}
	if called {
		t.Error("SingleFileRunner should not have been called for blocked URL")
	}
}
