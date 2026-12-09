package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/kkdai/linebot-helper-go/internal/agents"
	"github.com/kkdai/linebot-helper-go/internal/voice"
)

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func (s *Server) handleVoiceWS(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	browserWS, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer browserWS.Close()
	slog.Info("Voice WS connected", "session_id", sessionID)

	_ = browserWS.SetReadDeadline(time.Now().Add(15 * time.Second))
	_, initBytes, err := browserWS.ReadMessage()
	if err != nil {
		_ = browserWS.WriteJSON(map[string]string{"type": "error", "message": "初始化逾時"})
		return
	}
	_ = browserWS.SetReadDeadline(time.Time{})

	var initData struct {
		UserID         string   `json:"user_id"`
		Lat            *float64 `json:"lat"`
		Lng            *float64 `json:"lng"`
		Handsfree      bool     `json:"handsfree"`
		VADSensitivity string   `json:"vad_sensitivity"`
	}
	if err := json.Unmarshal(initBytes, &initData); err != nil {
		_ = browserWS.WriteJSON(map[string]string{"type": "error", "message": "語音服務暫時無法使用"})
		return
	}
	userID := initData.UserID
	if userID == "" {
		userID = sessionID
	}

	systemInst := voice.BuildSystemInstruction(initData.Lat, initData.Lng)
	state := &voice.SessionState{Handsfree: initData.Handsfree}

	s.mu.RLock()
	if re, ok := s.voiceResumeHandles[userID]; ok && time.Since(re.CreatedAt) < VoiceResumeTTL {
		state.SetResumeHandle(re.Handle)
	}
	s.mu.RUnlock()

	delegateFn := func(request string) {
		ctx := context.Background()
		result := s.Orchestrator.ProcessText(ctx, userID, request, "normal")
		respText := agents.FormatOrchestratorResponse(result)
		if utf8.RuneCountInString(respText) > 4500 {
			runes := []rune(respText)
			respText = string(runes[:4400]) + "\n\n... (訊息過長，已截斷)"
		}
		if err := s.LineClient.PushText(ctx, userID, fmt.Sprintf("🎤 語音助手轉交的任務完成：\n\n%s", respText), nil); err != nil {
			_ = s.LineClient.PushText(ctx, userID, "⚠️ 語音助手轉交的任務處理失敗，請稍後再試。", nil)
		}
	}

	toolHandler := voice.MakeToolHandler(initData.Lat, initData.Lng, s.GeminiClient, delegateFn, nil)
	pushFn := func(userSpeech, aiResponse string) {
		state.AddTurn(userSpeech, aiResponse)
	}

	liveURL := s.GeminiLiveURL
	if liveURL == "" {
		liveURL = fmt.Sprintf("wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent?key=%s", s.Config.GoogleAIAPIKey)
	}

	for {
		geminiWS, _, err := websocket.DefaultDialer.DialContext(r.Context(), liveURL, nil)
		if err != nil {
			slog.Error("Voice WS failed to connect to Gemini Live", "error", err)
			_ = browserWS.WriteJSON(map[string]string{"type": "error", "message": "語音服務暫時無法使用"})
			break
		}

		setupMsg := voice.BuildLiveSetupMessage(
			s.Config.VoiceModel,
			systemInst,
			initData.Handsfree,
			voice.BuildVoiceTools(),
			state.GetResumeHandle(),
			initData.VADSensitivity,
		)
		if err := geminiWS.WriteJSON(setupMsg); err != nil {
			_ = geminiWS.Close()
			break
		}

		doneCh := make(chan struct{})
		var once sync.Once
		signalDone := func() {
			once.Do(func() { close(doneCh) })
		}

		go func() {
			voice.BrowserToGemini(browserWS, geminiWS, state)
			signalDone()
		}()
		go func() {
			voice.GeminiToBrowser(r.Context(), browserWS, geminiWS, state, pushFn, toolHandler)
			signalDone()
		}()

		<-doneCh
		_ = geminiWS.Close()

		if h := state.GetResumeHandle(); h != "" {
			s.mu.Lock()
			s.voiceResumeHandles[userID] = resumeEntry{Handle: h, CreatedAt: time.Now()}
			s.mu.Unlock()
		}

		if state.PopGoAway() {
			slog.Info("Voice Live GoAway — reconnecting Gemini", "user_id", userID)
			continue
		}
		break
	}

	summary := voice.FormatSessionSummary(state.Turns)
	if summary != "" {
		_ = s.LineClient.PushText(context.Background(), userID, summary, nil)
	}
}
