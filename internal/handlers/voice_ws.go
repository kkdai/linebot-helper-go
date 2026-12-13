package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/kkdai/linebot-helper-go/internal/agents"
	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/voice"
)

var (
	lineIDTokenVerifyURL = voice.DefaultLineVerifyURL
	voiceInitTimeout     = 15 * time.Second
)

type serverResumeHandleStore struct {
	s *Server
}

func (st *serverResumeHandleStore) Get(userID string) string {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	if re, ok := st.s.voiceResumeHandles[userID]; ok && time.Since(re.CreatedAt) < VoiceResumeTTL {
		return re.Handle
	}
	return ""
}

func (st *serverResumeHandleStore) Set(userID, handle string) {
	if userID == "" || handle == "" {
		return
	}
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	st.s.voiceResumeHandles[userID] = resumeEntry{Handle: handle, CreatedAt: time.Now()}
}

func (st *serverResumeHandleStore) Delete(userID string) {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	delete(st.s.voiceResumeHandles, userID)
}

func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func configuredVoiceOrigins(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	var raw []string
	raw = append(raw, cfg.VoiceAllowedOrigins...)
	if cfg.AppBaseURL != "" {
		raw = append(raw, cfg.AppBaseURL)
	}
	if cfg.WebhookDomain != "" {
		raw = append(raw, cfg.WebhookDomain)
	}
	var out []string
	for _, c := range raw {
		if normalized := normalizeOrigin(c); normalized != "" {
			out = append(out, normalized)
		}
	}
	return out
}

func (s *Server) checkVoiceOrigin(r *http.Request) bool {
	if s.Config != nil && s.Config.VoiceAllowUnauthenticated {
		return true
	}
	origin := normalizeOrigin(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}

	for _, allowed := range configuredVoiceOrigins(s.Config) {
		if allowed == origin {
			return true
		}
	}
	return false
}

func (s *Server) handleVoiceWS(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	redactedSession := voice.RedactUserID(sessionID)
	upgrader := websocket.Upgrader{
		CheckOrigin: s.checkVoiceOrigin,
	}
	browserWS, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer browserWS.Close()
	slog.Info("Voice WS connected", "session_id", redactedSession)

	browserWS.SetReadLimit(voice.InitReadLimit)
	_ = browserWS.SetReadDeadline(time.Now().Add(voiceInitTimeout))
	_, initBytes, err := browserWS.ReadMessage()
	if err != nil {
		if errors.Is(err, websocket.ErrReadLimit) {
			slog.Warn("Voice WS init frame exceeded read limit", "session_id", redactedSession)
			return
		}
		voice.WriteFatalErrorAndClose(browserWS, "初始化逾時")
		return
	}
	_ = browserWS.SetReadDeadline(time.Time{})

	var initData struct {
		Type           string   `json:"type"`
		UserID         string   `json:"user_id"`
		IDToken        string   `json:"id_token"`
		Lat            *float64 `json:"lat"`
		Lng            *float64 `json:"lng"`
		Handsfree      bool     `json:"handsfree"`
		VADSensitivity string   `json:"vad_sensitivity"`
	}
	if err := json.Unmarshal(initBytes, &initData); err != nil || initData.Type != "init" {
		voice.WriteFatalErrorWithCodeAndClose(browserWS, "bad_init", "無效的初始化訊息")
		return
	}

	var userID string
	if s.Config != nil && s.Config.VoiceAllowUnauthenticated {
		userID = initData.UserID
		if userID == "" {
			userID = sessionID
		}
	} else {
		channelID := ""
		if s.Config != nil {
			channelID = s.Config.LineLoginChannelID
		}
		if channelID == "" {
			slog.Warn("Voice WS rejected: LINE_LOGIN_CHANNEL_ID not configured", "session_id", redactedSession)
			voice.WriteFatalErrorAndClose(browserWS, "語音服務未啟用驗證")
			return
		}
		verifiedSub, err := voice.VerifyLineIDToken(r.Context(), nil, lineIDTokenVerifyURL, initData.IDToken, channelID)
		if err != nil {
			slog.Warn("Voice WS auth failed", "session_id", redactedSession, "reason", voice.AuthFailureReason(err), "error", err)
			voice.WriteFatalErrorWithCodeAndClose(browserWS, "auth_failed", "身份驗證失敗")
			return
		}
		userID = verifiedSub
		if initData.UserID != "" && initData.UserID != verifiedSub {
			slog.Warn("Voice WS user_id mismatch with verified token",
				"session_id", redactedSession,
				"claimed_user", voice.RedactUserID(initData.UserID),
				"verified_user", voice.RedactUserID(verifiedSub),
			)
		}
	}

	sessionCtx, sessionCancel := context.WithCancel(r.Context())
	defer sessionCancel()

	var delegateWG sync.WaitGroup
	delegateFn := func(_ context.Context, request string) {
		delegateWG.Add(1)
		go func() {
			defer delegateWG.Done()
			ctx, cancel := context.WithTimeout(sessionCtx, voice.DelegateTimeout)
			defer cancel()
			result := s.Orchestrator.ProcessText(ctx, userID, request, "normal")
			if ctx.Err() != nil {
				return
			}
			respText := agents.FormatOrchestratorResponse(result)
			if utf8.RuneCountInString(respText) > 4500 {
				runes := []rune(respText)
				respText = string(runes[:4400]) + "\n\n... (訊息過長，已截斷)"
			}
			if err := s.LineClient.PushText(ctx, userID, fmt.Sprintf("🎤 語音助手轉交的任務完成：\n\n%s", respText), nil); err != nil {
				if ctx.Err() == nil {
					_ = s.LineClient.PushText(ctx, userID, "⚠️ 語音助手轉交的任務處理失敗，請稍後再試。", nil)
				}
			}
		}()
	}

	toolHandler := voice.MakeToolHandler(initData.Lat, initData.Lng, s.GeminiClient, delegateFn, nil)
	systemInst := voice.BuildSystemInstruction(initData.Lat, initData.Lng)

	apiKey := ""
	voiceModel := ""
	if s.Config != nil {
		apiKey = s.Config.GoogleAIAPIKey
		voiceModel = s.Config.VoiceModel
	}
	liveURL := s.GeminiLiveURL
	if liveURL == "" {
		liveURL = fmt.Sprintf("wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=%s", apiKey)
	}

	session := voice.NewSession(browserWS, voice.SessionConfig{
		SessionID:         sessionID,
		UserID:            userID,
		Model:             voiceModel,
		SystemInstruction: systemInst,
		Tools:             voice.BuildVoiceTools(),
		Handsfree:         initData.Handsfree,
		VADSensitivity:    initData.VADSensitivity,
		LiveURL:           liveURL,
		APIKey:            apiKey,
		HandleStore:       &serverResumeHandleStore{s: s},
		ToolHandler:       toolHandler,
	})

	_ = session.Run(sessionCtx)
	sessionCancel()
	delegateWG.Wait()

	summary := voice.FormatSessionSummary(session.Turns())
	if summary != "" && s.LineClient != nil {
		pushCtx, pushCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer pushCancel()
		_ = s.LineClient.PushText(pushCtx, userID, summary, nil)
	}
}
