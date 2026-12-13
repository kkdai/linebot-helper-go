package handlers

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/kkdai/linebot-helper-go/internal/agents"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"github.com/kkdai/linebot-helper-go/internal/line"
	"github.com/kkdai/linebot-helper-go/internal/loader"
	"github.com/kkdai/linebot-helper-go/internal/services"
)

const (
	AnnotatedImageTTL     = 300 * time.Second
	SummaryTTL            = 600 * time.Second
	AudioTTL              = 300 * time.Second
	VoiceResumeTTL        = 900 * time.Second
	MaxTTSChars           = 250
	ReportCacheTTLSeconds = 7 * 86400
)

// Server holds all dependencies and state for the LINE Bot HTTP server.
type Server struct {
	Config          *config.Config
	GeminiClient    *gemini.Client
	LineClient      *line.Client
	Loader          *loader.Loader
	SessionManager  *services.SessionManager
	BookmarkService *services.BookmarkService
	ReportStore     *services.ReportStore
	BatchService    *services.BatchService
	Orchestrator    *agents.Orchestrator

	StaticDir     string
	JWKSURI       string
	GeminiLiveURL string // Optional override for testing WebSocket relay

	mu                   sync.RWMutex
	appBaseURL           string
	imageTempStore       map[string][]byte
	pendingAgenticVision map[string]bool
	annotatedImageStore  map[string]binaryEntry
	summaryStore         map[string]textEntry
	audioStore           map[string]binaryEntry
	voiceResumeHandles   map[string]resumeEntry
	liffErrorLimiter     *ipRateLimiter
}

// NewServer creates and initializes a new Server.
func NewServer(
	cfg *config.Config,
	geminiClient *gemini.Client,
	lineClient *line.Client,
	l *loader.Loader,
	sm *services.SessionManager,
	bs *services.BookmarkService,
	rs *services.ReportStore,
	batchSvc *services.BatchService,
	orch *agents.Orchestrator,
) *Server {
	srv := &Server{
		Config:               cfg,
		GeminiClient:         geminiClient,
		LineClient:           lineClient,
		Loader:               l,
		SessionManager:       sm,
		BookmarkService:      bs,
		ReportStore:          rs,
		BatchService:         batchSvc,
		Orchestrator:         orch,
		StaticDir:            "static",
		JWKSURI:              services.DefaultJWKSURI,
		imageTempStore:       make(map[string][]byte),
		pendingAgenticVision: make(map[string]bool),
		annotatedImageStore:  make(map[string]binaryEntry),
		summaryStore:         make(map[string]textEntry),
		audioStore:           make(map[string]binaryEntry),
		voiceResumeHandles:   make(map[string]resumeEntry),
		liffErrorLimiter:     newIPRateLimiter(liffClientErrorRateLimit, liffClientErrorRateWindow, liffClientErrorMaxTrackedIPs),
	}
	if cfg != nil && !cfg.VoiceAllowUnauthenticated && len(configuredVoiceOrigins(cfg)) == 0 {
		slog.Warn("Voice WS has no configured allowed origins (VOICE_ALLOWED_ORIGINS, APP_BASE_URL, or WEBHOOK_DOMAIN); browser upgrades will fail closed")
	}
	return srv
}

// Handler returns an http.Handler with all routes registered.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", s.handleHealthCheck)
	mux.HandleFunc("POST /{$}", s.handleWebhookCallback)

	mux.HandleFunc("GET /reports/{report_id}", s.handleServeReport)
	mux.HandleFunc("GET /images/{image_id}", s.handleServeImage)
	mux.HandleFunc("GET /audio/{audio_id}", s.handleServeAudio)

	mux.HandleFunc("GET /liff/{$}", s.handleServeLIFF)
	mux.HandleFunc("GET /liff", s.handleServeLIFF)
	mux.HandleFunc("POST /liff/client-error", s.handleLiffClientError)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.Dir(s.StaticDir))))

	mux.HandleFunc("GET /ws/voice/{session_id}", s.handleVoiceWS)

	mux.HandleFunc("POST /api/gemini-callback/static", s.handleGeminiStaticWebhook)
	mux.HandleFunc("POST /api/gemini-callback/dynamic", s.handleGeminiDynamicWebhook)

	return mux
}

func (s *Server) getAppBaseURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.appBaseURL
}

func (s *Server) setAppBaseURLIfEmpty(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appBaseURL != "" {
		return
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if host != "" {
		s.appBaseURL = fmt.Sprintf("%s://%s", proto, host)
		slog.Info("App base URL detected", "url", s.appBaseURL)
	}
}

func (s *Server) handleHealthCheck(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func (s *Server) handleWebhookCallback(w http.ResponseWriter, r *http.Request) {
	sig := r.Header.Get("X-Line-Signature")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	events, err := line.ParseWebhookEvents(s.Config.ChannelSecret, body, sig)
	if err != nil {
		http.Error(w, `{"detail":"Invalid signature"}`, http.StatusBadRequest)
		return
	}

	s.setAppBaseURLIfEmpty(r)

	for _, ev := range events {
		eventCopy := ev
		switch eventCopy.Type {
		case "message":
			go s.handleMessageEvent(context.Background(), eventCopy)
		case "postback":
			go s.handlePostbackEvent(context.Background(), eventCopy)
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}
