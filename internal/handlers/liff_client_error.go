package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kkdai/linebot-helper-go/internal/voice"
)

const (
	liffClientErrorMaxBytes      = 2048
	liffClientErrorRateLimit     = 20
	liffClientErrorRateWindow    = time.Minute
	liffClientErrorMaxTrackedIPs = 4096
)

type ipRateBucket struct {
	windowStart time.Time
	count       int
}

type ipRateLimiter struct {
	mu         sync.Mutex
	limit      int
	window     time.Duration
	maxEntries int
	buckets    map[string]*ipRateBucket
}

func newIPRateLimiter(limit int, window time.Duration, maxEntries int) *ipRateLimiter {
	return &ipRateLimiter{
		limit:      limit,
		window:     window,
		maxEntries: maxEntries,
		buckets:    make(map[string]*ipRateBucket),
	}
}

func (l *ipRateLimiter) Allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if b, ok := l.buckets[ip]; ok {
		if now.Sub(b.windowStart) >= l.window {
			b.windowStart = now
			b.count = 1
			return true
		}
		if b.count >= l.limit {
			return false
		}
		b.count++
		return true
	}

	if len(l.buckets) >= l.maxEntries {
		for k, b := range l.buckets {
			if now.Sub(b.windowStart) >= l.window {
				delete(l.buckets, k)
			}
		}
	}
	if len(l.buckets) >= l.maxEntries {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, b := range l.buckets {
			if first || b.windowStart.Before(oldestTime) {
				oldestKey = k
				oldestTime = b.windowStart
				first = false
			}
		}
		if !first {
			delete(l.buckets, oldestKey)
		}
	}

	l.buckets[ip] = &ipRateBucket{windowStart: now, count: 1}
	return true
}

func (s *Server) getLiffErrorLimiter() *ipRateLimiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.liffErrorLimiter == nil {
		s.liffErrorLimiter = newIPRateLimiter(liffClientErrorRateLimit, liffClientErrorRateWindow, liffClientErrorMaxTrackedIPs)
	}
	return s.liffErrorLimiter
}

// extractClientIP returns the client IP for rate limiting.
// On Cloud Run (without an external load balancer in front), Google Front End
// appends the real client IP as the LAST entry of X-Forwarded-For, while any
// leading entries can be spoofed by the caller. Therefore we take the last
// non-empty X-Forwarded-For entry and fall back to RemoteAddr when absent.
func extractClientIP(r *http.Request) string {
	xffHeaders := r.Header.Values("X-Forwarded-For")
	for i := len(xffHeaders) - 1; i >= 0; i-- {
		parts := strings.Split(xffHeaders[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			if ip := strings.TrimSpace(parts[j]); ip != "" {
				return ip
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func stringifyJSONField(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (s *Server) handleLiffClientError(w http.ResponseWriter, r *http.Request) {
	if !s.checkVoiceOrigin(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if !s.getLiffErrorLimiter().Allow(extractClientIP(r), time.Now()) {
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}

	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || (mediaType != "application/json" && mediaType != "text/plain") {
			http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, liffClientErrorMaxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	where := voice.SanitizeClientErrorField(stringifyJSONField(raw["where"]), 20)
	stage := voice.SanitizeClientErrorField(stringifyJSONField(raw["stage"]), 20)
	name := voice.SanitizeClientErrorField(stringifyJSONField(raw["name"]), 60)
	message := voice.SanitizeClientErrorField(stringifyJSONField(raw["message"]), 300)
	ua := voice.SanitizeClientErrorField(stringifyJSONField(raw["ua"]), 200)

	slog.Warn("LIFF boot error",
		"where", where,
		"stage", stage,
		"name", name,
		"message", message,
		"ua", ua,
	)

	w.WriteHeader(http.StatusNoContent)
}
