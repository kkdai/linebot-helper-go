package voice

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	DefaultPingInterval       = 20 * time.Second
	DefaultPongWait           = 60 * time.Second
	DefaultWriteTimeout       = 10 * time.Second
	DefaultSetupTimeout       = 15 * time.Second
	DefaultRecoveryBackoff    = 500 * time.Millisecond
	DefaultLongLivedThreshold = 30 * time.Second
	DefaultMaxQuickRecoveries = 3
	DefaultSendBuffer         = 64

	InitReadLimit    int64 = 64 * 1024        // 64 KiB before init/auth
	BrowserReadLimit int64 = 1 * 1024 * 1024  // 1 MiB after init
	LiveReadLimit    int64 = 16 * 1024 * 1024 // 16 MiB from Gemini Live

	// DefaultMinPTTAudioBytes is 300 ms of 16 kHz 16-bit mono PCM (16000 * 2 * 0.3).
	DefaultMinPTTAudioBytes  = 9600
	DefaultMaxPTTBufferBytes = 64 * 1024
)

// ResumeHandleStore persists Gemini Live session resumption handles per user.
type ResumeHandleStore interface {
	Get(userID string) string
	Set(userID, handle string)
	Delete(userID string)
}

type memoryHandleEntry struct {
	handle    string
	createdAt time.Time
}

// MemoryResumeHandleStore is an in-memory ResumeHandleStore with TTL expiration.
type MemoryResumeHandleStore struct {
	mu      sync.RWMutex
	ttl     time.Duration
	entries map[string]memoryHandleEntry
}

func NewMemoryResumeHandleStore(ttl time.Duration) *MemoryResumeHandleStore {
	if ttl <= 0 {
		ttl = VoiceResumeTTL
	}
	return &MemoryResumeHandleStore{
		ttl:     ttl,
		entries: make(map[string]memoryHandleEntry),
	}
}

func (m *MemoryResumeHandleStore) Get(userID string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.entries[userID]
	if !ok || time.Since(e.createdAt) >= m.ttl {
		return ""
	}
	return e.handle
}

func (m *MemoryResumeHandleStore) Set(userID, handle string) {
	if userID == "" || handle == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[userID] = memoryHandleEntry{handle: handle, createdAt: time.Now()}
}

func (m *MemoryResumeHandleStore) Delete(userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, userID)
}

// SessionConfig configures a single voice WebSocket Session.
type SessionConfig struct {
	SessionID         string
	UserID            string
	Model             string
	SystemInstruction string
	Tools             []map[string]any
	Handsfree         bool
	VADSensitivity    string
	LiveURL           string
	APIKey            string // Used only for redacting secrets from logs/errors
	HandleStore       ResumeHandleStore
	ToolHandler       ToolHandler
	Dialer            *websocket.Dialer

	PingInterval         time.Duration
	PongWait             time.Duration
	WriteTimeout         time.Duration
	SetupTimeout         time.Duration
	RecoveryBackoff      time.Duration
	LongLivedThreshold   time.Duration
	GracefulCloseTimeout time.Duration
	MaxQuickRecoveries   int
	BrowserSendBuffer    int
	GeminiSendBuffer     int
	MinPTTAudioBytes     int
	MaxPTTBufferBytes    int
}

func (c *SessionConfig) withDefaults() SessionConfig {
	out := *c
	if out.Dialer == nil {
		out.Dialer = websocket.DefaultDialer
	}
	if out.PingInterval <= 0 {
		out.PingInterval = DefaultPingInterval
	}
	if out.PongWait <= 0 {
		out.PongWait = DefaultPongWait
	}
	if out.WriteTimeout <= 0 {
		out.WriteTimeout = DefaultWriteTimeout
	}
	if out.SetupTimeout <= 0 {
		out.SetupTimeout = DefaultSetupTimeout
	}
	if out.RecoveryBackoff <= 0 {
		out.RecoveryBackoff = DefaultRecoveryBackoff
	}
	if out.LongLivedThreshold <= 0 {
		out.LongLivedThreshold = DefaultLongLivedThreshold
	}
	if out.GracefulCloseTimeout <= 0 {
		out.GracefulCloseTimeout = DefaultGracefulCloseTimeout
	}
	if out.MaxQuickRecoveries <= 0 {
		out.MaxQuickRecoveries = DefaultMaxQuickRecoveries
	}
	if out.BrowserSendBuffer <= 0 {
		out.BrowserSendBuffer = DefaultSendBuffer
	}
	if out.GeminiSendBuffer <= 0 {
		out.GeminiSendBuffer = DefaultSendBuffer
	}
	if out.MinPTTAudioBytes <= 0 {
		out.MinPTTAudioBytes = DefaultMinPTTAudioBytes
	}
	if out.MaxPTTBufferBytes <= 0 {
		out.MaxPTTBufferBytes = DefaultMaxPTTBufferBytes
	}
	return out
}

type attemptStats struct {
	audioChunksSent      int
	audioBytesSent       int64
	audioPeak            int
	audioNonsilentChunks int
	activityStarts       int
	activityEnds         int
	textsSent            int
	tooShortDrops        int
	lastClientEvent      string
	lastClientAt         time.Time

	inputTranscripts    int
	modelAudioChunks    int
	modelTextChunks     int
	turnCompletes       int
	interrupteds        int
	toolCalls           int
	generationCompletes int
}

const pcm16NonsilentThreshold = 500

func pcm16Peak(data []byte) int {
	peak := 0
	for i := 0; i+1 < len(data); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(data[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	return peak
}

func (st *attemptStats) recordAudioSent(data []byte) {
	st.audioChunksSent++
	st.audioBytesSent += int64(len(data))
	p := pcm16Peak(data)
	if p > st.audioPeak {
		st.audioPeak = p
	}
	if p > pcm16NonsilentThreshold {
		st.audioNonsilentChunks++
	}
}

type liveConn struct {
	conn   *websocket.Conn
	writer *wsWriter
	ctx    context.Context
	cancel context.CancelFunc
	stats  attemptStats
}

// Session manages one browser WebSocket connection across one or more Gemini Live sessions.
// It guarantees:
//   - one writer goroutine per socket (browser and Gemini)
//   - one browser reader goroutine for the entire session lifetime
//   - PTT activity state machine reset on every Live reconnect
//   - bounded recovery, handle drop on error, and GoAway reconnection
//   - complete goroutine cleanup before Run returns
type Session struct {
	browserWS *websocket.Conn
	cfg       SessionConfig
	toolWG    sync.WaitGroup

	mu               sync.Mutex
	activeLive       *liveConn
	pttPressing      bool
	activityStarted  bool
	pttAudioBuf      [][]byte
	pttAudioBufBytes int
	modelTurnActive  bool
	interrupted      bool
	turns            []Turn
}

// NewSession creates a Session for an already-upgraded and authenticated browser WebSocket.
func NewSession(browserWS *websocket.Conn, cfg SessionConfig) *Session {
	return &Session{
		browserWS: browserWS,
		cfg:       cfg.withDefaults(),
	}
}

// Turns returns a thread-safe snapshot of completed voice turns.
func (s *Session) Turns() []Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Turn, len(s.turns))
	copy(out, s.turns)
	return out
}

func (s *Session) addTurn(userSpeech, aiResponse string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, Turn{UserSpeech: userSpeech, AIResponse: aiResponse})
}

func (s *Session) setActiveLive(lc *liveConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeLive = lc
	s.pttPressing = false
	s.activityStarted = false
	s.pttAudioBuf = nil
	s.pttAudioBufBytes = 0
	s.modelTurnActive = false
	s.interrupted = false
}

func (s *Session) setModelTurnActive(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelTurnActive = v
}

func (s *Session) consumeInterrupted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.interrupted
	s.interrupted = false
	return v
}

// Run executes the voice session until browser disconnect, fatal error, or context cancellation.
// All goroutines spawned by Run are joined before Run returns.
func (s *Session) Run(ctx context.Context) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	redactedUser := RedactUserID(s.cfg.UserID)
	redactedSession := RedactUserID(s.cfg.SessionID)

	browserWriter := newWSWriter(
		s.browserWS,
		s.cfg.BrowserSendBuffer,
		s.cfg.WriteTimeout,
		s.cfg.PingInterval,
		func(err error) {
			slog.Warn("Voice browser write error", "session_id", redactedSession, "user", redactedUser, "error", SanitizeError(err, s.cfg.APIKey))
			cancel()
		},
	)

	// Configure read limit and liveness pong deadline for browserWS.
	s.browserWS.SetReadLimit(BrowserReadLimit)
	_ = s.browserWS.SetReadDeadline(time.Now().Add(s.cfg.PongWait))
	s.browserWS.SetPongHandler(func(string) error {
		return s.browserWS.SetReadDeadline(time.Now().Add(s.cfg.PongWait))
	})

	// On sessionCtx cancellation, perform RFC 6455 graceful close when the server initiated
	// shutdown (browserReaderLoop still active): send close frame via browserWriter and let
	// browserReaderLoop (the single reader) wait for the peer's close reply or timeout before
	// closing the underlying TCP connection.
	browserReaderDone := make(chan struct{})
	var closeWatcherWG sync.WaitGroup
	closeWatcherWG.Add(1)
	go func() {
		defer closeWatcherWG.Done()
		<-sessionCtx.Done()
		select {
		case <-browserReaderDone:
			// Peer already closed or errored; close immediately.
		default:
			_ = browserWriter.SendCloseOnce(websocket.CloseNormalClosure, "")
			deadline := time.Now().Add(s.cfg.GracefulCloseTimeout)
			_ = s.browserWS.SetReadDeadline(deadline)
			timer := time.NewTimer(s.cfg.GracefulCloseTimeout)
			select {
			case <-browserReaderDone:
				timer.Stop()
			case <-timer.C:
			}
		}
		_ = s.browserWS.Close()
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	// Single browser reader goroutine surviving all Gemini Live reconnects.
	go func() {
		defer wg.Done()
		defer close(browserReaderDone)
		defer cancel()
		s.browserReaderLoop(sessionCtx, browserWriter)
	}()

	// Gemini Live lifecycle manager goroutine.
	go func() {
		defer wg.Done()
		defer cancel()
		s.liveLoop(sessionCtx, browserWriter)
	}()

	wg.Wait()
	cancel()
	closeWatcherWG.Wait()
	s.toolWG.Wait()
	browserWriter.CloseAndWait()
	return nil
}

func makeAudioPayload(data []byte) map[string]any {
	return map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]any{
				"data":     base64.StdEncoding.EncodeToString(data),
				"mimeType": "audio/pcm;rate=16000",
			},
		},
	}
}

func (s *Session) browserReaderLoop(ctx context.Context, browserWriter *wsWriter) {
	redactedUser := RedactUserID(s.cfg.UserID)
	redactedSession := RedactUserID(s.cfg.SessionID)
	for {
		msgType, data, err := s.browserWS.ReadMessage()
		if err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				slog.Warn("Voice browser frame exceeded read limit", "session_id", redactedSession, "user", redactedUser, "close_code", websocket.CloseMessageTooBig)
				return
			}
			if ctx.Err() == nil {
				slog.Info("Voice browser disconnected", "session_id", redactedSession, "user", redactedUser, "close_code", extractCloseCode(err))
			}
			return
		}
		// During graceful close (sessionCtx already cancelled), drain until peer close frame or deadline.
		if ctx.Err() != nil {
			continue
		}

		if msgType == websocket.BinaryMessage {
			if len(data) == 0 {
				continue
			}
			now := time.Now()
			if s.cfg.Handsfree {
				s.mu.Lock()
				lc := s.activeLive
				if lc != nil {
					lc.stats.recordAudioSent(data)
					lc.stats.lastClientEvent = "audio"
					lc.stats.lastClientAt = now
				}
				s.mu.Unlock()
				if lc != nil {
					_ = lc.writer.SendJSON(lc.ctx, makeAudioPayload(data))
				}
				continue
			}

			// PTT mode: drop audio outside an active press; buffer until MinPTTAudioBytes
			// before sending activityStart + buffered chunks to avoid empty-turn 1007 closes.
			var (
				lc            *liveConn
				flushStart    bool
				bufferedChunk [][]byte
				streamDirect  bool
			)
			s.mu.Lock()
			lc = s.activeLive
			if lc != nil && s.pttPressing {
				lc.stats.lastClientEvent = "audio"
				lc.stats.lastClientAt = now
				if s.activityStarted {
					lc.stats.recordAudioSent(data)
					streamDirect = true
				} else {
					if s.pttAudioBufBytes+len(data) <= s.cfg.MaxPTTBufferBytes || s.pttAudioBufBytes == 0 {
						chunkCopy := make([]byte, len(data))
						copy(chunkCopy, data)
						s.pttAudioBuf = append(s.pttAudioBuf, chunkCopy)
						s.pttAudioBufBytes += len(chunkCopy)
					}
					if s.pttAudioBufBytes >= s.cfg.MinPTTAudioBytes {
						s.activityStarted = true
						s.interrupted = false
						flushStart = true
						bufferedChunk = s.pttAudioBuf
						s.pttAudioBuf = nil
						s.pttAudioBufBytes = 0
						lc.stats.activityStarts++
						for _, chunk := range bufferedChunk {
							lc.stats.recordAudioSent(chunk)
						}
					}
				}
			}
			s.mu.Unlock()

			if flushStart && lc != nil {
				_ = lc.writer.SendJSON(lc.ctx, map[string]any{
					"realtimeInput": map[string]any{
						"activityStart": map[string]any{},
					},
				})
				for _, chunk := range bufferedChunk {
					_ = lc.writer.SendJSON(lc.ctx, makeAudioPayload(chunk))
				}
			} else if streamDirect && lc != nil {
				_ = lc.writer.SendJSON(lc.ctx, makeAudioPayload(data))
			}
			continue
		}

		if msgType != websocket.TextMessage {
			continue
		}

		var event map[string]any
		if err := json.Unmarshal(data, &event); err != nil {
			continue
		}
		etype, _ := event["type"].(string)
		now := time.Now()
		switch etype {
		case "start_of_speech":
			if s.cfg.Handsfree {
				continue
			}
			s.mu.Lock()
			lc := s.activeLive
			if lc == nil || s.pttPressing {
				s.mu.Unlock()
				continue
			}
			s.pttPressing = true
			s.activityStarted = false
			s.pttAudioBuf = nil
			s.pttAudioBufBytes = 0
			lc.stats.lastClientEvent = "start_of_speech"
			lc.stats.lastClientAt = now
			s.mu.Unlock()

		case "end_of_speech":
			if s.cfg.Handsfree {
				continue
			}
			s.mu.Lock()
			lc := s.activeLive
			if lc == nil || !s.pttPressing {
				s.mu.Unlock()
				continue
			}
			wasStarted := s.activityStarted
			s.pttPressing = false
			s.activityStarted = false
			s.pttAudioBuf = nil
			s.pttAudioBufBytes = 0
			lc.stats.lastClientEvent = "end_of_speech"
			lc.stats.lastClientAt = now
			if wasStarted {
				lc.stats.activityEnds++
			} else {
				lc.stats.tooShortDrops++
			}
			s.mu.Unlock()

			if wasStarted {
				_ = lc.writer.SendJSON(lc.ctx, map[string]any{
					"realtimeInput": map[string]any{
						"activityEnd": map[string]any{},
					},
				})
			} else {
				_ = browserWriter.SendJSON(ctx, map[string]string{
					"type": "too_short",
				})
			}

		case "text":
			text, _ := event["text"].(string)
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			s.mu.Lock()
			lc := s.activeLive
			if lc != nil {
				s.interrupted = false
				lc.stats.textsSent++
				lc.stats.lastClientEvent = "text"
				lc.stats.lastClientAt = now
			}
			s.mu.Unlock()
			if lc != nil {
				_ = lc.writer.SendJSON(lc.ctx, map[string]any{
					"realtimeInput": map[string]any{
						"text": text,
					},
				})
			}

		case "interrupt":
			s.mu.Lock()
			if s.modelTurnActive {
				s.interrupted = true
			}
			if s.activeLive != nil {
				s.activeLive.stats.lastClientEvent = "interrupt"
				s.activeLive.stats.lastClientAt = now
			}
			s.mu.Unlock()

		case "client_error":
			s.mu.Lock()
			if s.activeLive != nil {
				s.activeLive.stats.lastClientEvent = "client_error"
				s.activeLive.stats.lastClientAt = now
			}
			s.mu.Unlock()
			where, _ := event["where"].(string)
			name, _ := event["name"].(string)
			message, _ := event["message"].(string)
			ua, _ := event["ua"].(string)
			slog.Warn("Voice client error",
				"session_id", redactedSession,
				"user", redactedUser,
				"where", SanitizeClientErrorField(where, 100),
				"name", SanitizeClientErrorField(name, 100),
				"message", SanitizeClientErrorField(message, 200),
				"ua", SanitizeClientErrorField(ua, 200),
			)
		}
	}
}

type liveAttemptResult struct {
	setupComplete bool
	goAway        bool
	latestHandle  string
	readyAt       time.Time
	stats         attemptStats
	err           error
}

func (s *Session) liveLoop(ctx context.Context, browserWriter *wsWriter) {
	redactedUser := RedactUserID(s.cfg.UserID)
	redactedSession := RedactUserID(s.cfg.SessionID)

	var resumeHandle string
	if s.cfg.HandleStore != nil {
		resumeHandle = s.cfg.HandleStore.Get(s.cfg.UserID)
	}

	consecutiveQuickFailures := 0
	retriedWithoutHandle := false
	attempt := 0
	reconnectReason := ""
	vadSens := s.cfg.VADSensitivity
	if vadSens == "" {
		vadSens = "default"
	}
	silenceDurationMs := 0
	if s.cfg.Handsfree {
		silenceDurationMs = HandsfreeSilenceDurationMs
	}

	for {
		if ctx.Err() != nil {
			return
		}

		attempt++
		attemptStart := time.Now()
		usedHandle := resumeHandle
		res := s.runLiveAttempt(ctx, browserWriter, usedHandle, attempt, reconnectReason)
		lifetime := time.Since(attemptStart)
		if !res.readyAt.IsZero() {
			lifetime = time.Since(res.readyAt)
		}

		closeCode := extractCloseCode(res.err)
		closeReason := extractCloseReason(res.err, s.cfg.APIKey)
		msSinceLast := int64(-1)
		if !res.stats.lastClientAt.IsZero() {
			msSinceLast = time.Since(res.stats.lastClientAt).Milliseconds()
		}
		slog.Info("Voice Live session ended",
			"session_id", redactedSession,
			"user", redactedUser,
			"handsfree", s.cfg.Handsfree,
			"vad_sensitivity", vadSens,
			"silence_duration_ms", silenceDurationMs,
			"setup_complete", res.setupComplete,
			"goaway", res.goAway,
			"close_code", closeCode,
			"close_reason", closeReason,
			"lifetime", lifetime.Round(time.Millisecond).String(),
			"audio_chunks_sent", res.stats.audioChunksSent,
			"audio_bytes_sent", res.stats.audioBytesSent,
			"audio_peak", res.stats.audioPeak,
			"audio_nonsilent_chunks", res.stats.audioNonsilentChunks,
			"activity_starts", res.stats.activityStarts,
			"activity_ends", res.stats.activityEnds,
			"texts_sent", res.stats.textsSent,
			"too_short_drops", res.stats.tooShortDrops,
			"input_transcripts", res.stats.inputTranscripts,
			"model_audio_chunks", res.stats.modelAudioChunks,
			"model_text_chunks", res.stats.modelTextChunks,
			"turn_completes", res.stats.turnCompletes,
			"interrupteds", res.stats.interrupteds,
			"tool_calls", res.stats.toolCalls,
			"generation_completes", res.stats.generationCompletes,
			"last_client_event", res.stats.lastClientEvent,
			"ms_since_last_client_event", msSinceLast,
		)

		// If the session context was cancelled (e.g., browser disconnected), shut down cleanly.
		if ctx.Err() != nil {
			if res.setupComplete && res.err == nil && res.latestHandle != "" && s.cfg.HandleStore != nil {
				s.cfg.HandleStore.Set(s.cfg.UserID, res.latestHandle)
			}
			return
		}

		// GoAway: preserve latest handle, notify browser, and reconnect.
		// Short-lived GoAway (< LongLivedThreshold) counts toward consecutiveQuickFailures
		// and waits RecoveryBackoff before reconnecting; long-lived GoAway resets the
		// counter and reconnects immediately.
		if res.goAway {
			retriedWithoutHandle = false
			shortLived := lifetime < s.cfg.LongLivedThreshold
			if shortLived {
				consecutiveQuickFailures++
				if consecutiveQuickFailures > s.cfg.MaxQuickRecoveries {
					slog.Error("Voice Live exceeded max quick recoveries after rapid GoAway; closing with fatal error",
						"session_id", redactedSession,
						"user", redactedUser,
						"failures", consecutiveQuickFailures,
					)
					_ = browserWriter.SendJSONSync(ctx, map[string]any{
						"type":    "error",
						"message": "語音服務暫時無法使用，請重新連線",
						"fatal":   true,
					})
					_ = browserWriter.SendCloseOnce(websocket.CloseInternalServerErr, "語音服務暫時無法使用，請重新連線")
					return
				}
			} else {
				consecutiveQuickFailures = 0
			}
			if res.latestHandle != "" {
				resumeHandle = res.latestHandle
				if s.cfg.HandleStore != nil {
					s.cfg.HandleStore.Set(s.cfg.UserID, res.latestHandle)
				}
			}
			if err := browserWriter.SendJSON(ctx, map[string]any{
				"type":   "session_reset",
				"reason": "goaway",
			}); err != nil {
				return
			}
			if shortLived {
				timer := time.NewTimer(s.cfg.RecoveryBackoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			reconnectReason = "goaway"
			continue
		}

		// Session ended with an error: never store handle, drop any stored handle for this user.
		resumeHandle = ""
		if s.cfg.HandleStore != nil {
			s.cfg.HandleStore.Delete(s.cfg.UserID)
		}

		// Connect-with-handle failure retries once without a handle.
		if !res.setupComplete && usedHandle != "" && !retriedWithoutHandle {
			retriedWithoutHandle = true
			reconnectReason = "error"
			slog.Warn("Voice Live connect-with-handle failed; retrying once without handle",
				"session_id", redactedSession,
				"user", redactedUser,
				"error", SanitizeError(res.err, s.cfg.APIKey),
			)
			continue
		}
		retriedWithoutHandle = false

		if res.setupComplete && lifetime >= s.cfg.LongLivedThreshold {
			consecutiveQuickFailures = 0
		} else {
			consecutiveQuickFailures++
		}

		if consecutiveQuickFailures > s.cfg.MaxQuickRecoveries {
			slog.Error("Voice Live exceeded max quick recoveries; closing with fatal error",
				"session_id", redactedSession,
				"user", redactedUser,
				"failures", consecutiveQuickFailures,
				"error", SanitizeError(res.err, s.cfg.APIKey),
			)
			_ = browserWriter.SendJSONSync(ctx, map[string]any{
				"type":    "error",
				"message": "語音服務暫時無法使用，請重新連線",
				"fatal":   true,
			})
			_ = browserWriter.SendCloseOnce(websocket.CloseInternalServerErr, "語音服務暫時無法使用，請重新連線")
			return
		}

		if err := browserWriter.SendJSON(ctx, map[string]any{
			"type":   "session_reset",
			"reason": "upstream_failure",
		}); err != nil {
			return
		}

		timer := time.NewTimer(s.cfg.RecoveryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		reconnectReason = "error"
	}
}

func (s *Session) runLiveAttempt(ctx context.Context, browserWriter *wsWriter, resumeHandle string, attempt int, reconnectReason string) (res liveAttemptResult) {
	liveCtx, liveCancel := context.WithCancel(ctx)
	defer liveCancel()

	geminiWS, _, err := s.cfg.Dialer.DialContext(liveCtx, s.cfg.LiveURL, nil)
	if err != nil {
		safeErr := SanitizeError(err, s.cfg.APIKey)
		slog.Error("Voice WS failed to connect to Gemini Live",
			"session_id", RedactUserID(s.cfg.SessionID),
			"user", RedactUserID(s.cfg.UserID),
			"url", SanitizeURL(s.cfg.LiveURL),
			"error", safeErr,
		)
		return liveAttemptResult{err: safeErr}
	}
	geminiWS.SetReadLimit(LiveReadLimit)

	geminiWriter := newWSWriter(
		geminiWS,
		s.cfg.GeminiSendBuffer,
		s.cfg.WriteTimeout,
		0, // no client pings to Gemini
		func(writeErr error) {
			liveCancel()
		},
	)

	lc := &liveConn{
		conn:   geminiWS,
		writer: geminiWriter,
		ctx:    liveCtx,
		cancel: liveCancel,
	}

	// Ensure geminiWS closes immediately when liveCtx is cancelled so ReadMessage unblocks.
	var closeWG sync.WaitGroup
	closeWG.Add(1)
	go func() {
		defer closeWG.Done()
		<-liveCtx.Done()
		_ = geminiWS.Close()
	}()

	defer func() {
		s.mu.Lock()
		res.stats = lc.stats
		s.activeLive = nil
		s.pttPressing = false
		s.activityStarted = false
		s.pttAudioBuf = nil
		s.pttAudioBufBytes = 0
		s.modelTurnActive = false
		s.interrupted = false
		s.mu.Unlock()
		liveCancel()
		geminiWriter.CloseAndWait()
		closeWG.Wait()
	}()

	setupMsg := BuildLiveSetupMessage(
		s.cfg.Model,
		s.cfg.SystemInstruction,
		s.cfg.Handsfree,
		s.cfg.Tools,
		resumeHandle,
		s.cfg.VADSensitivity,
	)
	if err := geminiWriter.SendJSON(liveCtx, setupMsg); err != nil {
		return liveAttemptResult{err: SanitizeError(err, s.cfg.APIKey)}
	}

	// Enforce setup timeout until setupComplete arrives.
	_ = geminiWS.SetReadDeadline(time.Now().Add(s.cfg.SetupTimeout))

	var (
		aiTextAccum     []string
		userTextAccum   []string
		turnInterrupted bool
	)

	for {
		_, msgBytes, err := geminiWS.ReadMessage()
		if err != nil {
			if ctx.Err() == nil {
				res.err = err
			}
			return res
		}

		var raw map[string]any
		if err := json.Unmarshal(msgBytes, &raw); err != nil {
			continue
		}

		if _, ok := raw["setupComplete"]; ok {
			if !res.setupComplete {
				res.setupComplete = true
				res.readyAt = time.Now()
				_ = geminiWS.SetReadDeadline(time.Time{})
				s.setActiveLive(lc)
				if attempt > 1 {
					slog.Info("Voice Live reconnected",
						"session_id", RedactUserID(s.cfg.SessionID),
						"attempt", attempt,
						"reason", reconnectReason,
					)
				}
				if err := browserWriter.SendJSON(ctx, map[string]any{"type": "ready"}); err != nil {
					res.err = err
					return res
				}
			}
			continue
		}

		// 1. SessionResumptionUpdate
		if sru, ok := raw["sessionResumptionUpdate"].(map[string]any); ok {
			resumable, _ := sru["resumable"].(bool)
			newHandle, _ := sru["newHandle"].(string)
			if newHandle == "" {
				newHandle, _ = sru["new_handle"].(string)
			}
			if resumable && newHandle != "" {
				res.latestHandle = newHandle
			}
		}

		// 2. GoAway
		if _, hasGoAway := raw["goAway"]; hasGoAway {
			res.goAway = true
			return res
		}
		if _, hasGoAway := raw["go_away"]; hasGoAway {
			res.goAway = true
			return res
		}

		// 3. ServerContent
		if sc, ok := raw["serverContent"].(map[string]any); ok {
			if modelTurn, ok := sc["modelTurn"].(map[string]any); ok {
				if parts, ok := modelTurn["parts"].([]any); ok {
					if len(parts) > 0 {
						s.setModelTurnActive(true)
					}
					for _, p := range parts {
						pm, ok := p.(map[string]any)
						if !ok {
							continue
						}
						if inline, ok := pm["inlineData"].(map[string]any); ok {
							b64, _ := inline["data"].(string)
							if b64 != "" {
								if audioBytes, err := base64.StdEncoding.DecodeString(b64); err == nil && len(audioBytes) > 0 {
									s.mu.Lock()
									lc.stats.modelAudioChunks++
									s.mu.Unlock()
									// Non-blocking binary send so a slow consumer never deadlocks Gemini reader.
									browserWriter.TrySendBinary(audioBytes)
								}
							}
						}
					}
				}
			}

			if outTrans, ok := sc["outputTranscription"].(map[string]any); ok {
				t, _ := outTrans["text"].(string)
				if t != "" {
					s.mu.Lock()
					s.modelTurnActive = true
					lc.stats.modelTextChunks++
					s.mu.Unlock()
					aiTextAccum = append(aiTextAccum, t)
					_ = browserWriter.SendJSON(ctx, map[string]string{
						"type": "text_chunk",
						"text": t,
					})
				}
			}

			if inTrans, ok := sc["inputTranscription"].(map[string]any); ok {
				t, _ := inTrans["text"].(string)
				if t != "" {
					s.mu.Lock()
					lc.stats.inputTranscripts++
					s.mu.Unlock()
					userTextAccum = append(userTextAccum, t)
					_ = browserWriter.SendJSON(ctx, map[string]string{
						"type": "user_transcript",
						"text": strings.Join(userTextAccum, ""),
					})
				}
			}

			if gc, _ := sc["generationComplete"].(bool); gc {
				s.mu.Lock()
				lc.stats.generationCompletes++
				s.mu.Unlock()
			}

			if inter, _ := sc["interrupted"].(bool); inter {
				turnInterrupted = true
				s.mu.Lock()
				s.modelTurnActive = false
				lc.stats.interrupteds++
				s.mu.Unlock()
				_ = browserWriter.SendJSON(ctx, map[string]string{
					"type": "interrupted",
				})
			}

			if tc, _ := sc["turnComplete"].(bool); tc {
				s.mu.Lock()
				s.modelTurnActive = false
				lc.stats.turnCompletes++
				s.mu.Unlock()
				if turnInterrupted || s.consumeInterrupted() {
					turnInterrupted = false
					aiTextAccum = nil
					userTextAccum = nil
				} else {
					_ = browserWriter.SendJSON(ctx, map[string]string{
						"type": "turn_complete",
					})
					userSpeech := strings.TrimSpace(strings.Join(userTextAccum, ""))
					if userSpeech == "" {
						userSpeech = "（語音輸入）"
					}
					aiResponse := strings.TrimSpace(strings.Join(aiTextAccum, ""))
					if aiResponse != "" {
						s.addTurn(userSpeech, aiResponse)
					}
					aiTextAccum = nil
					userTextAccum = nil
				}
			}
		}

		// 4. ToolCall — executed asynchronously in a tracked goroutine so Live close/GoAway
		// is observed immediately without waiting for slow tools; responses sent through geminiWriter.
		if tc, ok := raw["toolCall"].(map[string]any); ok && s.cfg.ToolHandler != nil {
			if fcs, ok := tc["functionCalls"].([]any); ok && len(fcs) > 0 {
				s.mu.Lock()
				lc.stats.toolCalls++
				s.mu.Unlock()
				callsCopy := make([]any, len(fcs))
				copy(callsCopy, fcs)
				s.toolWG.Add(1)
				go func(calls []any) {
					defer s.toolWG.Done()
					var funcResponses []map[string]any
					for _, item := range calls {
						if liveCtx.Err() != nil {
							return
						}
						fc, ok := item.(map[string]any)
						if !ok {
							continue
						}
						id, _ := fc["id"].(string)
						name, _ := fc["name"].(string)
						args, _ := fc["args"].(map[string]any)
						if args == nil {
							args = map[string]any{}
						}
						toolRes := s.cfg.ToolHandler(liveCtx, name, args)
						funcResponses = append(funcResponses, map[string]any{
							"id":       id,
							"name":     name,
							"response": toolRes,
						})
					}
					if liveCtx.Err() != nil || len(funcResponses) == 0 {
						return
					}
					_ = geminiWriter.SendJSON(liveCtx, map[string]any{
						"toolResponse": map[string]any{
							"functionResponses": funcResponses,
						},
					})
				}(callsCopy)
			}
		}
	}
}

func extractCloseCode(err error) int {
	if err == nil {
		return 0
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return 0
}

func extractCloseReason(err error, apiKey string) string {
	if err == nil {
		return ""
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		if ce.Text == "" {
			return ""
		}
		return SanitizeClientErrorField(SanitizeErrorString(ce.Text, apiKey), 120)
	}
	return SanitizeClientErrorField(SanitizeErrorString(err.Error(), apiKey), 120)
}
