package handlers

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeGeminiConnHandler func(connNum int, conn *websocket.Conn, setupMsg map[string]any)

type fakeGeminiLiveServer struct {
	srv      *httptest.Server
	wsURL    string
	mu       sync.Mutex
	connCnt  int
	setups   []map[string]any
	handler  fakeGeminiConnHandler
	upgrader websocket.Upgrader
}

func newFakeGeminiLiveServer(t *testing.T, handler fakeGeminiConnHandler) *fakeGeminiLiveServer {
	t.Helper()
	f := &fakeGeminiLiveServer{
		handler: handler,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := f.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		_, setupBytes, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var setupMsg map[string]any
		_ = json.Unmarshal(setupBytes, &setupMsg)

		f.mu.Lock()
		f.connCnt++
		num := f.connCnt
		f.setups = append(f.setups, setupMsg)
		f.mu.Unlock()

		f.handler(num, conn, setupMsg)
	}))
	f.wsURL = "ws" + strings.TrimPrefix(f.srv.URL, "http")
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGeminiLiveServer) connCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connCnt
}

func (f *fakeGeminiLiveServer) setupAt(idx int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if idx >= len(f.setups) {
		return nil
	}
	return f.setups[idx]
}

func extractSetupHandle(setupMsg map[string]any) string {
	setup, _ := setupMsg["setup"].(map[string]any)
	resump, _ := setup["sessionResumption"].(map[string]any)
	h, _ := resump["handle"].(string)
	return h
}

func readJSONWithTimeout(t *testing.T, conn *websocket.Conn, timeout time.Duration) (map[string]any, error) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	_, data, err := conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func TestVoiceWS_UnauthenticatedAndOriginRejected(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.WebhookDomain = "app.example.com"

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	// 1. Wrong Origin must be rejected at upgrade (HTTP 403).
	badOriginHeader := http.Header{"Origin": []string{"https://evil.example.com"}}
	conn, resp, err := websocket.DefaultDialer.Dial(wsBase+"/ws/voice/s1", badOriginHeader)
	if err == nil {
		conn.Close()
		t.Fatal("expected upgrade failure for wrong Origin, but dial succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for wrong Origin, got resp=%v err=%v", resp, err)
	}

	// 2. Allowed Origin, but LINE_LOGIN_CHANNEL_ID unset -> fail closed with fatal:true error.
	goodOriginHeader := http.Header{"Origin": []string{"https://app.example.com"}}
	conn, _, err = websocket.DefaultDialer.Dial(wsBase+"/ws/voice/s2", goodOriginHeader)
	if err != nil {
		t.Fatalf("expected upgrade to succeed for allowed Origin, got %v", err)
	}
	defer conn.Close()

	_ = conn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-spoofed",
		"id_token":  "fake-token",
		"handsfree": false,
	})
	msg, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil {
		t.Fatalf("expected fatal error JSON frame, got read err: %v", err)
	}
	if msg["type"] != "error" || msg["fatal"] != true {
		t.Fatalf("expected {type:error, fatal:true}, got %+v", msg)
	}
	if fakeGemini.connCount() != 0 {
		t.Fatalf("expected Gemini never dialed when auth fails, got %d connections", fakeGemini.connCount())
	}
}

func TestVoiceWS_ReadyAndPTTActivityStateMachine(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	var receivedMu sync.Mutex
	var received []map[string]any
	gotAll := make(chan struct{}, 1)

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				receivedMu.Lock()
				received = append(received, m)
				n := len(received)
				receivedMu.Unlock()
				if n >= 3 {
					select {
					case gotAll <- struct{}{}:
					default:
					}
				}
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.VoiceAllowUnauthenticated = true

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/ptt-1"

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	_ = conn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-ptt",
		"handsfree": false,
	})

	readyMsg, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil {
		t.Fatalf("expected ready message, got err: %v", err)
	}
	if readyMsg["type"] != "ready" {
		t.Fatalf("expected type=ready, got %+v", readyMsg)
	}

	// Audio outside activity -> must be dropped
	_ = conn.WriteMessage(websocket.BinaryMessage, []byte{0xAA, 0xBB})
	// Orphan end_of_speech -> must be ignored
	_ = conn.WriteJSON(map[string]any{"type": "end_of_speech"})
	// Start activity
	_ = conn.WriteJSON(map[string]any{"type": "start_of_speech"})
	// Duplicate start_of_speech -> must be ignored
	_ = conn.WriteJSON(map[string]any{"type": "start_of_speech"})
	// Audio inside activity (>= 300ms / 9600 bytes) -> must trigger activityStart and be forwarded
	_ = conn.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte{0x01, 0x02}, 4800))
	// End activity -> must be forwarded
	_ = conn.WriteJSON(map[string]any{"type": "end_of_speech"})
	// Audio after end -> must be dropped
	_ = conn.WriteMessage(websocket.BinaryMessage, []byte{0xCC, 0xDD})

	select {
	case <-gotAll:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PTT events on fake Gemini")
	}
	// Give a small moment for any unwanted extra frames to arrive
	time.Sleep(100 * time.Millisecond)

	receivedMu.Lock()
	defer receivedMu.Unlock()
	if len(received) != 3 {
		t.Fatalf("expected exactly 3 messages (activityStart, audio, activityEnd), got %d: %+v", len(received), received)
	}
	if _, ok := received[0]["realtimeInput"].(map[string]any)["activityStart"]; !ok {
		t.Errorf("msg[0] expected activityStart, got %+v", received[0])
	}
	if _, ok := received[1]["realtimeInput"].(map[string]any)["audio"]; !ok {
		t.Errorf("msg[1] expected audio, got %+v", received[1])
	}
	if _, ok := received[2]["realtimeInput"].(map[string]any)["activityEnd"]; !ok {
		t.Errorf("msg[2] expected activityEnd, got %+v", received[2])
	}
}

func TestVoiceWS_1007CloseMidTurnDropsHandleAndRecovers(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		if connNum == 1 {
			_ = conn.WriteJSON(map[string]any{
				"sessionResumptionUpdate": map[string]any{
					"resumable": true,
					"newHandle": "handle-from-failed-session",
				},
			})
			time.Sleep(30 * time.Millisecond)
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1007, "invalid argument"))
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.VoiceAllowUnauthenticated = true

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/recover-1007"

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	_ = conn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-1007",
		"handsfree": true,
	})

	msg1, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg1["type"] != "ready" {
		t.Fatalf("expected initial ready, got msg=%+v err=%v", msg1, err)
	}

	msg2, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg2["type"] != "session_reset" || msg2["reason"] != "upstream_failure" {
		t.Fatalf("expected session_reset(upstream_failure), got msg=%+v err=%v", msg2, err)
	}

	msg3, err := readJSONWithTimeout(t, conn, 3*time.Second)
	if err != nil || msg3["type"] != "ready" {
		t.Fatalf("expected second ready after recovery, got msg=%+v err=%v", msg3, err)
	}

	if h := extractSetupHandle(fakeGemini.setupAt(1)); h != "" {
		t.Fatalf("expected empty resume handle on recovery after error, got %q", h)
	}
}

func TestVoiceWS_GoAwayWithHandle(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	conn2Audio := make(chan struct{}, 1)
	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		if connNum == 1 {
			_ = conn.WriteJSON(map[string]any{
				"sessionResumptionUpdate": map[string]any{
					"resumable": true,
					"newHandle": "handle-goaway-ok",
				},
			})
			_ = conn.WriteJSON(map[string]any{"goAway": map[string]any{"timeLeft": "5s"}})
			return
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				if ri, ok := m["realtimeInput"].(map[string]any); ok {
					if _, hasAudio := ri["audio"]; hasAudio {
						select {
						case conn2Audio <- struct{}{}:
						default:
						}
					}
				}
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.VoiceAllowUnauthenticated = true

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/goaway-1"

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	_ = conn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-goaway",
		"handsfree": true,
	})

	msg1, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg1["type"] != "ready" {
		t.Fatalf("expected initial ready, got msg=%+v err=%v", msg1, err)
	}

	msg2, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg2["type"] != "session_reset" || msg2["reason"] != "goaway" {
		t.Fatalf("expected session_reset(goaway), got msg=%+v err=%v", msg2, err)
	}

	msg3, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg3["type"] != "ready" {
		t.Fatalf("expected second ready after goaway, got msg=%+v err=%v", msg3, err)
	}

	if h := extractSetupHandle(fakeGemini.setupAt(1)); h != "handle-goaway-ok" {
		t.Fatalf("expected handle-goaway-ok on GoAway reconnect, got %q", h)
	}

	// Audio after GoAway must reliably reach connection 2 (no duplicate browser reader stealing frames).
	for i := 0; i < 5; i++ {
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte{0x10, 0x20})
	}
	select {
	case <-conn2Audio:
	case <-time.After(2 * time.Second):
		t.Fatal("audio after GoAway did not reach the new Gemini Live connection")
	}
}

func TestVoiceWS_ToolCallWhileAudioStreams(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	var toolResponses atomic.Int32
	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		// Send multiple tool calls while browser is streaming audio
		go func() {
			for i := 0; i < 5; i++ {
				_ = conn.WriteJSON(map[string]any{
					"toolCall": map[string]any{
						"functionCalls": []map[string]any{
							{
								"id":   "fc-1",
								"name": "unknown_tool_fast",
								"args": map[string]any{},
							},
						},
					},
				})
				time.Sleep(10 * time.Millisecond)
			}
		}()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				if _, ok := m["toolResponse"]; ok {
					toolResponses.Add(1)
				}
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.VoiceAllowUnauthenticated = true

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/tool-audio"

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	_ = conn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-tool",
		"handsfree": true,
	})

	msg, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected ready, got msg=%+v err=%v", msg, err)
	}

	// Stream audio rapidly while tool calls are being answered
	for i := 0; i < 50; i++ {
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte{0x01, 0x02, 0x03, 0x04}); err != nil {
			t.Fatalf("write audio failed: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if toolResponses.Load() >= 5 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if toolResponses.Load() < 5 {
		t.Fatalf("expected >=5 tool responses, got %d", toolResponses.Load())
	}
}

func TestVoiceWS_BrowserDisconnectNoGoroutineLeak(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.VoiceAllowUnauthenticated = true

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/leak-check"

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial %d failed: %v", i, err)
		}
		_ = conn.WriteJSON(map[string]any{
			"type":      "init",
			"user_id":   "U-leak",
			"handsfree": true,
		})
		msg, err := readJSONWithTimeout(t, conn, 2*time.Second)
		if err != nil || msg["type"] != "ready" {
			conn.Close()
			t.Fatalf("iter %d: expected ready, got msg=%+v err=%v", i, msg, err)
		}
		_ = conn.Close()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d, after=%d", baseline, runtime.NumGoroutine())
}

func TestVoiceWS_VerifiedIDTokenUsesSubAndRejectsInvalidToken(t *testing.T) {
	srv, lineCalls, lineMu, cleanup := setupTestServer(t)
	defer cleanup()

	verifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("client_id") == "login-chan-42" && r.FormValue("id_token") == "good-liff-token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "U-real-verified"})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer verifySrv.Close()

	oldVerifyURL := lineIDTokenVerifyURL
	lineIDTokenVerifyURL = verifySrv.URL
	t.Cleanup(func() { lineIDTokenVerifyURL = oldVerifyURL })

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"inputTranscription":  map[string]any{"text": "測試"},
				"outputTranscription": map[string]any{"text": "收到"},
				"turnComplete":        true,
			},
		})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.LineLoginChannelID = "login-chan-42"
	srv.Config.WebhookDomain = "app.example.com"

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	goodOrigin := http.Header{"Origin": []string{"https://app.example.com"}}

	// 1. Invalid token -> rejected with fatal:true
	badConn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/voice/auth-bad", goodOrigin)
	if err != nil {
		t.Fatalf("dial bad token: %v", err)
	}
	_ = badConn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-spoofed",
		"id_token":  "invalid-token",
		"handsfree": true,
	})
	errMsg, err := readJSONWithTimeout(t, badConn, 2*time.Second)
	badConn.Close()
	if err != nil || errMsg["type"] != "error" || errMsg["fatal"] != true {
		t.Fatalf("expected fatal error on invalid token, got msg=%+v err=%v", errMsg, err)
	}

	// 2. Valid token with spoofed client user_id -> succeeds and pushes summary to verified sub!
	goodConn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/voice/auth-good", goodOrigin)
	if err != nil {
		t.Fatalf("dial good token: %v", err)
	}
	_ = goodConn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-spoofed-ignored",
		"id_token":  "good-liff-token",
		"handsfree": true,
	})

	sawTurnComplete := false
	for i := 0; i < 6; i++ {
		m, err := readJSONWithTimeout(t, goodConn, 2*time.Second)
		if err != nil {
			t.Fatalf("read from goodConn failed: %v", err)
		}
		if m["type"] == "turn_complete" {
			sawTurnComplete = true
			break
		}
	}
	if !sawTurnComplete {
		t.Fatal("did not receive turn_complete")
	}
	_ = goodConn.Close()

	// Verify summary was pushed to U-real-verified, NOT U-spoofed-ignored
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		lineMu.Lock()
		for _, c := range *lineCalls {
			if c.Path == "/v2/bot/message/push" {
				if to, _ := c.Body["to"].(string); to == "U-real-verified" {
					lineMu.Unlock()
					return
				}
				t.Fatalf("summary pushed to wrong user: %+v", c.Body)
			}
		}
		lineMu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected LINE summary push to verified sub U-real-verified")
}

func TestVoiceWS_OriginNotPoisonedViaWebhook(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	// Ensure no configured origins and unauthenticated mode is off.
	srv.Config.VoiceAllowUnauthenticated = false
	srv.Config.WebhookDomain = ""
	srv.Config.AppBaseURL = ""

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Unsigned webhook with spoofed X-Forwarded-Host must NOT populate appBaseURL.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/", strings.NewReader(`{"events":[]}`))
	req.Header.Set("X-Line-Signature", "invalid-sig")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("webhook request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid signature, got %d", resp.StatusCode)
	}
	if got := srv.getAppBaseURL(); got != "" {
		t.Fatalf("unsigned webhook poisoned appBaseURL to %q", got)
	}

	// 2. Even if appBaseURL is auto-detected from a valid webhook, checkVoiceOrigin must NOT trust it.
	validBody := []byte(`{"events":[]}`)
	validReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/", strings.NewReader(string(validBody)))
	validReq.Header.Set("X-Line-Signature", signBody(srv.Config.ChannelSecret, validBody))
	validReq.Header.Set("X-Forwarded-Proto", "https")
	validReq.Header.Set("X-Forwarded-Host", "canary.example.com")
	validResp, err := http.DefaultClient.Do(validReq)
	if err != nil {
		t.Fatalf("valid webhook failed: %v", err)
	}
	validResp.Body.Close()

	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	conn, wsResp, err := websocket.DefaultDialer.Dial(wsBase+"/ws/voice/origin-poison", http.Header{
		"Origin": []string{"https://canary.example.com"},
	})
	if err == nil {
		conn.Close()
		t.Fatal("expected 403 when only auto-detected appBaseURL matches (no configured origin)")
	}
	if wsResp == nil || wsResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden, got resp=%v err=%v", wsResp, err)
	}
}

func TestVoiceWS_HugeInitFrameRejectedWith1009(t *testing.T) {
	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.VoiceAllowUnauthenticated = true

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/huge-init"

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	// Send > 64KiB init frame (128KiB)
	hugeInit := `{"type":"init","user_id":"` + strings.Repeat("A", 128*1024) + `"}`
	_ = conn.WriteMessage(websocket.TextMessage, []byte(hugeInit))

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, readErr := conn.ReadMessage()
	if !websocket.IsCloseError(readErr, websocket.CloseMessageTooBig) {
		t.Fatalf("expected WebSocket close 1009 (MessageTooBig), got %v", readErr)
	}
	if fakeGemini.connCount() != 0 {
		t.Fatalf("expected Gemini never dialed on oversized init, got %d", fakeGemini.connCount())
	}
}

func TestVoiceWS_DelegateLogsNoRawUserID(t *testing.T) {
	const rawUserID = "U-verified-secret-987654321"

	var logBuf strings.Builder
	var logMu sync.Mutex
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, b: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	srv, lineCalls, lineMu, cleanup := setupTestServer(t)
	defer cleanup()

	verifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": rawUserID})
	}))
	defer verifySrv.Close()

	oldVerifyURL := lineIDTokenVerifyURL
	lineIDTokenVerifyURL = verifySrv.URL
	t.Cleanup(func() { lineIDTokenVerifyURL = oldVerifyURL })

	fakeGemini := newFakeGeminiLiveServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		_ = conn.WriteJSON(map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []map[string]any{
					{
						"id":   "fc-del-1",
						"name": "delegate_to_assistant",
						"args": map[string]any{"request": "幫我回答今天天氣"},
					},
				},
			},
		})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	srv.GeminiLiveURL = fakeGemini.wsURL
	srv.Config.LineLoginChannelID = "chan-1"
	srv.Config.WebhookDomain = "app.example.com"

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	const rawSessionPathID = "U-raw-path-session-id-7777"
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/voice/" + rawSessionPathID

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": []string{"https://app.example.com"}})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	_ = conn.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-client-ignored",
		"id_token":  "tok-1",
		"handsfree": true,
	})
	msg, err := readJSONWithTimeout(t, conn, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		conn.Close()
		t.Fatalf("expected ready, got %+v err=%v", msg, err)
	}

	// Wait for delegate task to finish and push to LINE.
	deadline := time.Now().Add(3 * time.Second)
	pushed := false
	for time.Now().Before(deadline) {
		lineMu.Lock()
		for _, c := range *lineCalls {
			if c.Path == "/v2/bot/message/push" {
				pushed = true
				break
			}
		}
		lineMu.Unlock()
		if pushed {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = conn.Close()
	if !pushed {
		t.Fatal("timed out waiting for delegated task push to LINE")
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if strings.Contains(logs, rawUserID) {
		t.Fatalf("logs leaked raw verified user ID %q!\nlogs:\n%s", rawUserID, logs)
	}
	if strings.Contains(logs, rawSessionPathID) {
		t.Fatalf("logs leaked raw session_id path value %q!\nlogs:\n%s", rawSessionPathID, logs)
	}
}

func TestVoiceWS_AuthFailedCodeExpiredAndMissingToken(t *testing.T) {
	const expiredToken = "eyJ.EXPIRED_SECRET_TOKEN_12345.sig"

	var logBuf strings.Builder
	var logMu sync.Mutex
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, b: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	srv, _, _, cleanup := setupTestServer(t)
	defer cleanup()

	verifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"IdToken expired."}`))
	}))
	defer verifySrv.Close()

	oldVerifyURL := lineIDTokenVerifyURL
	lineIDTokenVerifyURL = verifySrv.URL
	t.Cleanup(func() { lineIDTokenVerifyURL = oldVerifyURL })

	srv.Config.LineLoginChannelID = "chan-exp-1"
	srv.Config.VoiceAllowedOrigins = []string{"https://app.example.com"}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
	goodOrigin := http.Header{"Origin": []string{"https://app.example.com"}}

	// 1. Expired ID token -> {type:error, fatal:true, code:auth_failed, message:身份驗證失敗} + 1008 close
	conn1, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/voice/auth-exp-1", goodOrigin)
	if err != nil {
		t.Fatalf("dial 1 failed: %v", err)
	}
	_ = conn1.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-ignored-1",
		"id_token":  expiredToken,
		"handsfree": false,
	})
	msg1, err := readJSONWithTimeout(t, conn1, 2*time.Second)
	if err != nil {
		conn1.Close()
		t.Fatalf("read error JSON 1 failed: %v", err)
	}
	if msg1["type"] != "error" || msg1["fatal"] != true || msg1["code"] != "auth_failed" || msg1["message"] != "身份驗證失敗" {
		conn1.Close()
		t.Fatalf("unexpected error JSON for expired token: %+v", msg1)
	}
	_ = conn1.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, closeErr1 := conn1.ReadMessage()
	conn1.Close()
	if !websocket.IsCloseError(closeErr1, websocket.ClosePolicyViolation) {
		t.Fatalf("expected 1008 close for expired token, got %v", closeErr1)
	}

	// 2. Missing ID token -> also code:auth_failed + 1008 close
	conn2, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/voice/auth-missing-2", goodOrigin)
	if err != nil {
		t.Fatalf("dial 2 failed: %v", err)
	}
	_ = conn2.WriteJSON(map[string]any{
		"type":      "init",
		"user_id":   "U-ignored-2",
		"id_token":  "",
		"handsfree": false,
	})
	msg2, err := readJSONWithTimeout(t, conn2, 2*time.Second)
	if err != nil {
		conn2.Close()
		t.Fatalf("read error JSON 2 failed: %v", err)
	}
	if msg2["type"] != "error" || msg2["fatal"] != true || msg2["code"] != "auth_failed" || msg2["message"] != "身份驗證失敗" {
		conn2.Close()
		t.Fatalf("unexpected error JSON for missing token: %+v", msg2)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, closeErr2 := conn2.ReadMessage()
	conn2.Close()
	if !websocket.IsCloseError(closeErr2, websocket.ClosePolicyViolation) {
		t.Fatalf("expected 1008 close for missing token, got %v", closeErr2)
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	if !strings.Contains(logs, "reason=expired") {
		t.Errorf("expected logs to contain reason=expired, got:\n%s", logs)
	}
	if !strings.Contains(logs, "reason=invalid") {
		t.Errorf("expected logs to contain reason=invalid for missing token, got:\n%s", logs)
	}
	if strings.Contains(logs, expiredToken) {
		t.Errorf("logs leaked id_token!\nlogs:\n%s", logs)
	}
	if strings.Contains(logs, "U-ignored-1") || strings.Contains(logs, "U-ignored-2") {
		t.Errorf("logs leaked user_id!\nlogs:\n%s", logs)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
