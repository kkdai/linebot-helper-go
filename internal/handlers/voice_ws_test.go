package handlers

import (
	"encoding/json"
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
	// Audio inside activity -> must be forwarded
	_ = conn.WriteMessage(websocket.BinaryMessage, []byte{0x01, 0x02})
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
