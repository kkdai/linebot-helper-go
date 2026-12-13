package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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

type fakeGeminiServer struct {
	srv      *httptest.Server
	wsURL    string
	mu       sync.Mutex
	connCnt  int
	setups   []map[string]any
	upgrader websocket.Upgrader
}

func newFakeGeminiServer(t *testing.T, handler func(connNum int, conn *websocket.Conn, setupMsg map[string]any)) *fakeGeminiServer {
	t.Helper()
	f := &fakeGeminiServer{
		upgrader: websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }},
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

		handler(num, conn, setupMsg)
	}))
	f.wsURL = "ws" + strings.TrimPrefix(f.srv.URL, "http")
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGeminiServer) setupHandle(idx int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if idx >= len(f.setups) {
		return ""
	}
	setup, _ := f.setups[idx]["setup"].(map[string]any)
	resump, _ := setup["sessionResumption"].(map[string]any)
	h, _ := resump["handle"].(string)
	return h
}

func newBrowserPair(t *testing.T) (clientConn, serverConn *websocket.Conn) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	serverCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			serverCh <- c
		}
	}))
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial browser pair: %v", err)
	}
	server := <-serverCh
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

func readJSON(t *testing.T, conn *websocket.Conn, timeout time.Duration) (map[string]any, error) {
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

func TestSession_ThreeQuickFailuresThenFatalError(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		time.Sleep(10 * time.Millisecond)
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "internal error"))
	})

	browserClient, browserServer := newBrowserPair(t)
	store := NewMemoryResumeHandleStore(time.Minute)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:          "s-3fail",
		UserID:             "U-3fail",
		LiveURL:            fg.wsURL,
		HandleStore:        store,
		Handsfree:          true,
		RecoveryBackoff:    20 * time.Millisecond,
		LongLivedThreshold: 5 * time.Second,
		MaxQuickRecoveries: 3,
	})

	done := make(chan struct{})
	go func() {
		_ = sess.Run(context.Background())
		close(done)
	}()

	resets := 0
	var fatalMsg map[string]any
	for i := 0; i < 20; i++ {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("unexpected read err before fatal: %v", err)
		}
		if msg["type"] == "session_reset" {
			resets++
		}
		if msg["type"] == "error" {
			fatalMsg = msg
			break
		}
	}

	if resets != 3 {
		t.Fatalf("expected 3 session_reset recoveries before fatal error, got %d", resets)
	}
	if fatalMsg == nil || fatalMsg["fatal"] != true {
		t.Fatalf("expected fatal:true error, got %+v", fatalMsg)
	}

	// Read server close frame so RFC 6455 closing handshake completes immediately.
	_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, closeErr := browserClient.ReadMessage()
	if !websocket.IsCloseError(closeErr, websocket.CloseInternalServerErr) {
		t.Fatalf("expected close 1011 after fatal error, got %v", closeErr)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit after fatal error")
	}
}

func TestSession_LongLivedResetsFailureCounter(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		switch connNum {
		case 1, 2:
			// Two quick failures
			time.Sleep(5 * time.Millisecond)
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "quick fail"))
		case 3:
			// Long-lived session (> LongLivedThreshold=80ms) then fails -> resets counter!
			time.Sleep(110 * time.Millisecond)
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "late fail"))
		case 4, 5:
			// Two more quick failures should still recover because counter was reset!
			time.Sleep(5 * time.Millisecond)
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "quick fail after reset"))
		default:
			// Connection 6 stays up
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:          "s-longlived",
		UserID:             "U-longlived",
		LiveURL:            fg.wsURL,
		Handsfree:          true,
		RecoveryBackoff:    15 * time.Millisecond,
		LongLivedThreshold: 80 * time.Millisecond,
		MaxQuickRecoveries: 3,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	readyCount := 0
	for readyCount < 6 {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("read err at readyCount=%d: %v", readyCount, err)
		}
		if msg["type"] == "error" {
			t.Fatalf("unexpected fatal error before 6th connection (counter should have reset): %+v", msg)
		}
		if msg["type"] == "ready" {
			readyCount++
		}
	}

	_ = browserClient.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit on cancel")
	}
}

func TestSession_LiveCloseDuringSlowToolResetsPromptly(t *testing.T) {
	toolCancelled := make(chan struct{}, 1)
	toolHandler := func(ctx context.Context, name string, args map[string]any) map[string]any {
		select {
		case <-ctx.Done():
			select {
			case toolCancelled <- struct{}{}:
			default:
			}
			return map[string]any{"status": "cancelled"}
		case <-time.After(3 * time.Second):
			return map[string]any{"status": "slow_done"}
		}
	}

	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		if connNum == 1 {
			_ = conn.WriteJSON(map[string]any{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{"id": "fc-slow", "name": "slow_tool", "args": map[string]any{}},
					},
				},
			})
			time.Sleep(20 * time.Millisecond)
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "upstream died during tool"))
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:       "s-tool-close",
		UserID:          "U-tool-close",
		LiveURL:         fg.wsURL,
		Handsfree:       true,
		ToolHandler:     toolHandler,
		RecoveryBackoff: 50 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	msg1, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg1["type"] != "ready" {
		t.Fatalf("expected initial ready, got %+v err=%v", msg1, err)
	}

	start := time.Now()
	msg2, err := readJSON(t, browserClient, 500*time.Millisecond)
	elapsed := time.Since(start)
	if err != nil || msg2["type"] != "session_reset" {
		t.Fatalf("expected prompt session_reset during slow tool (<500ms), got msg=%+v err=%v elapsed=%v", msg2, err, elapsed)
	}

	select {
	case <-toolCancelled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected in-flight tool ctx to be cancelled when Live closed")
	}

	msg3, err := readJSON(t, browserClient, 1*time.Second)
	if err != nil || msg3["type"] != "ready" {
		t.Fatalf("expected second ready after recovery, got %+v err=%v", msg3, err)
	}

	_ = browserClient.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit on cancel")
	}
}

func TestSession_HugeBrowserFrameRejectedWith1009(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID: "s-huge-frame",
		UserID:    "U-huge-frame",
		LiveURL:   fg.wsURL,
		Handsfree: true,
	})

	done := make(chan struct{})
	go func() {
		_ = sess.Run(context.Background())
		close(done)
	}()

	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected ready, got %+v err=%v", msg, err)
	}

	// Send > 1MiB binary frame (1.5MiB)
	hugePayload := bytes.Repeat([]byte{0x55}, 1536*1024)
	_ = browserClient.WriteMessage(websocket.BinaryMessage, hugePayload)

	_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, readErr := browserClient.ReadMessage()
	if !websocket.IsCloseError(readErr, websocket.CloseMessageTooBig) {
		t.Fatalf("expected WebSocket close 1009 (MessageTooBig), got %v", readErr)
	}

	_ = browserClient.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit after oversized browser frame")
	}

	leakDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after huge browser frame: baseline=%d after=%d", baseline, runtime.NumGoroutine())
}

func TestSession_ConnectWithHandleRetriesOnceWithoutHandle(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		if connNum == 1 {
			// Reject stale handle before setupComplete
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1008, "invalid resume handle"))
			return
		}
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	store := NewMemoryResumeHandleStore(time.Minute)
	store.Set("U-stale", "stale-handle-999")

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:       "s-stale",
		UserID:          "U-stale",
		LiveURL:         fg.wsURL,
		HandleStore:     store,
		Handsfree:       true,
		RecoveryBackoff: 500 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected immediate ready after handle fallback, got msg=%+v err=%v", msg, err)
	}
	if h0 := fg.setupHandle(0); h0 != "stale-handle-999" {
		t.Errorf("conn 1 expected stale-handle-999, got %q", h0)
	}
	if h1 := fg.setupHandle(1); h1 != "" {
		t.Errorf("conn 2 expected empty handle after retry, got %q", h1)
	}
	if stored := store.Get("U-stale"); stored != "" {
		t.Errorf("expected stale handle deleted from store, got %q", stored)
	}

	_ = browserClient.Close()
	cancel()
	<-done
}

func TestSession_HandsfreeNoActivitySignals(t *testing.T) {
	var receivedMu sync.Mutex
	var received []map[string]any
	gotAudio := make(chan struct{}, 1)

	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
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
				receivedMu.Unlock()
				if ri, ok := m["realtimeInput"].(map[string]any); ok {
					if _, hasAudio := ri["audio"]; hasAudio {
						select {
						case gotAudio <- struct{}{}:
						default:
						}
					}
				}
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID: "s-hf",
		UserID:    "U-hf",
		LiveURL:   fg.wsURL,
		Handsfree: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected ready, got %+v err=%v", msg, err)
	}

	_ = browserClient.WriteJSON(map[string]any{"type": "start_of_speech"})
	_ = browserClient.WriteMessage(websocket.BinaryMessage, []byte{0x01, 0x02})
	_ = browserClient.WriteJSON(map[string]any{"type": "end_of_speech"})

	select {
	case <-gotAudio:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for handsfree audio")
	}
	time.Sleep(50 * time.Millisecond)

	receivedMu.Lock()
	for _, m := range received {
		if ri, ok := m["realtimeInput"].(map[string]any); ok {
			if _, hasStart := ri["activityStart"]; hasStart {
				t.Errorf("handsfree must not send activityStart: %+v", m)
			}
			if _, hasEnd := ri["activityEnd"]; hasEnd {
				t.Errorf("handsfree must not send activityEnd: %+v", m)
			}
		}
	}
	receivedMu.Unlock()

	_ = browserClient.Close()
	cancel()
	<-done
}

func TestSession_SlowConsumer(t *testing.T) {
	// Fake Gemini blasts hundreds of audio chunks while browserClient never reads.
	// Session must not deadlock and must exit cleanly on disconnect/timeout.
	var chunksSent atomic.Int32
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		audioB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 1024))
		for i := 0; i < 300; i++ {
			err := conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"modelTurn": map[string]any{
						"parts": []map[string]any{
							{"inlineData": map[string]any{"data": audioB64}},
						},
					},
				},
			})
			if err != nil {
				return
			}
			chunksSent.Add(1)
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:         "s-slow",
		UserID:            "U-slow",
		LiveURL:           fg.wsURL,
		Handsfree:         true,
		BrowserSendBuffer: 4,
		WriteTimeout:      200 * time.Millisecond,
	})

	runtime.GC()
	baseline := runtime.NumGoroutine()

	done := make(chan struct{})
	go func() {
		_ = sess.Run(context.Background())
		close(done)
	}()

	// Wait until Gemini has blasted audio into the small buffer without browser reading.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && chunksSent.Load() < 50 {
		time.Sleep(10 * time.Millisecond)
	}
	if chunksSent.Load() < 50 {
		t.Fatalf("expected Gemini reader to stay unblocked despite slow consumer, only sent %d chunks", chunksSent.Load())
	}

	// Now disconnect slow consumer; session must exit cleanly within 2s.
	_ = browserClient.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not terminate promptly after slow consumer disconnect")
	}

	leakDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after slow consumer: baseline=%d after=%d", baseline, runtime.NumGoroutine())
}

func TestSession_PingPongLiveness(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	// Disable pong response on client so PongWait expires.
	browserClient.SetPingHandler(func(string) error { return nil })

	sess := NewSession(browserServer, SessionConfig{
		SessionID:    "s-liveness",
		UserID:       "U-liveness",
		LiveURL:      fg.wsURL,
		Handsfree:    true,
		PingInterval: 30 * time.Millisecond,
		PongWait:     100 * time.Millisecond,
	})

	done := make(chan struct{})
	go func() {
		_ = sess.Run(context.Background())
		close(done)
	}()

	// Session should close itself because client never responds with pong.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected session to close when browser fails to reply to ping within PongWait")
	}
}

func TestNoAPIKeyInLogsOrErrors(t *testing.T) {
	const secretKey = "AIzaSySUPER_SECRET_KEY_DO_NOT_LOG_987654"

	// Capture slog output.
	var logBuf bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	// 1. Direct sanitizer checks
	badURL := "wss://generativelanguage.googleapis.com/ws/foo?key=" + secretKey + "&alt=json"
	if got := SanitizeURL(badURL); strings.Contains(got, secretKey) {
		t.Fatalf("SanitizeURL leaked secret key: %q", got)
	}
	rawErr := errors.New("dial tcp 127.0.0.1:1: connect refused for " + badURL)
	if got := SanitizeError(rawErr, secretKey).Error(); strings.Contains(got, secretKey) {
		t.Fatalf("SanitizeError leaked secret key: %q", got)
	}

	// 2. Real session dial failure with API key in LiveURL must never log the key,
	// raw user ID, or raw session_id (URL path may carry a LINE user ID).
	const rawSessionPathID = "U9876543210rawsessionpathid"
	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:          rawSessionPathID,
		UserID:             "U-secret-user-1234567890",
		LiveURL:            "ws://127.0.0.1:1/ws/live?key=" + secretKey,
		APIKey:             secretKey,
		Handsfree:          true,
		RecoveryBackoff:    10 * time.Millisecond,
		MaxQuickRecoveries: 1,
	})

	done := make(chan struct{})
	go func() {
		_ = sess.Run(context.Background())
		close(done)
	}()

	// Drain until fatal error or close.
	for i := 0; i < 5; i++ {
		if _, err := readJSON(t, browserClient, 2*time.Second); err != nil {
			break
		}
	}
	_ = browserClient.Close()
	<-done

	logs := logBuf.String()
	if strings.Contains(logs, secretKey) {
		t.Fatalf("logs leaked API key! logs:\n%s", logs)
	}
	if strings.Contains(logs, "U-secret-user-1234567890") {
		t.Fatalf("logs leaked raw user ID! logs:\n%s", logs)
	}
	if strings.Contains(logs, rawSessionPathID) {
		t.Fatalf("logs leaked raw session_id path value! logs:\n%s", logs)
	}
}

func TestRedactAndVerifyLineIDToken(t *testing.T) {
	r1 := RedactUserID("U1234567890abcdef")
	r2 := RedactUserID("U1234567890abcdef")
	if r1 != r2 || strings.Contains(r1, "1234567890") {
		t.Fatalf("RedactUserID should be stable and hide raw ID, got %q", r1)
	}

	sanitized := SanitizeClientErrorField("line1\nline2\r\nline3", 10)
	if strings.ContainsAny(sanitized, "\r\n") || len([]rune(sanitized)) > 10 {
		t.Fatalf("SanitizeClientErrorField failed: %q", sanitized)
	}

	// Mock LINE verify server
	verifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.FormValue("client_id") == "chan-123" && r.FormValue("id_token") == "valid-tok" {
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "U-verified-sub"})
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
	}))
	defer verifySrv.Close()

	sub, err := VerifyLineIDToken(context.Background(), verifySrv.Client(), verifySrv.URL, "valid-tok", "chan-123")
	if err != nil || sub != "U-verified-sub" {
		t.Fatalf("expected U-verified-sub, got sub=%q err=%v", sub, err)
	}

	_, err = VerifyLineIDToken(context.Background(), verifySrv.Client(), verifySrv.URL, "bad-secret-tok", "chan-123")
	if err == nil {
		t.Fatal("expected error for invalid token")
	}
	if strings.Contains(err.Error(), "bad-secret-tok") {
		t.Fatalf("error leaked id_token: %v", err)
	}
}

func TestSession_RapidGoAwayBoundedThenFatalAndNoLeak(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		_ = conn.WriteJSON(map[string]any{
			"sessionResumptionUpdate": map[string]any{
				"resumable": true,
				"newHandle": "rapid-goaway-handle",
			},
		})
		_ = conn.WriteJSON(map[string]any{"goAway": map[string]any{"timeLeft": "0s"}})
	})

	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:          "s-rapid-goaway",
		UserID:             "U-rapid-goaway",
		LiveURL:            fg.wsURL,
		Handsfree:          true,
		RecoveryBackoff:    20 * time.Millisecond,
		LongLivedThreshold: 5 * time.Second,
		MaxQuickRecoveries: 3,
	})

	done := make(chan struct{})
	go func() {
		_ = sess.Run(context.Background())
		close(done)
	}()

	resets := 0
	var fatalMsg map[string]any
	for i := 0; i < 20; i++ {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("unexpected read err before fatal (resets=%d): %v", resets, err)
		}
		if msg["type"] == "session_reset" {
			if msg["reason"] != "goaway" {
				t.Fatalf("expected reason=goaway, got %+v", msg)
			}
			resets++
		}
		if msg["type"] == "error" {
			fatalMsg = msg
			break
		}
	}

	if resets != 3 {
		t.Fatalf("expected 3 bounded goaway session_reset recoveries, got %d", resets)
	}
	if fatalMsg == nil || fatalMsg["fatal"] != true {
		t.Fatalf("expected fatal:true error after repeated rapid GoAway, got %+v", fatalMsg)
	}

	_ = browserClient.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit after fatal rapid GoAway")
	}

	leakDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after rapid GoAway: baseline=%d after=%d", baseline, runtime.NumGoroutine())
}

func TestSession_LongLivedGoAwayDoesNotCountAsFailure(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		if connNum <= 4 {
			_ = conn.WriteJSON(map[string]any{
				"sessionResumptionUpdate": map[string]any{
					"resumable": true,
					"newHandle": "long-handle-" + string(rune('0'+connNum)),
				},
			})
			// Stay alive longer than LongLivedThreshold (40ms) before GoAway.
			time.Sleep(60 * time.Millisecond)
			_ = conn.WriteJSON(map[string]any{"goAway": map[string]any{"timeLeft": "5s"}})
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:          "s-long-goaway",
		UserID:             "U-long-goaway",
		LiveURL:            fg.wsURL,
		Handsfree:          true,
		RecoveryBackoff:    5 * time.Second, // Long-lived GoAway must NOT wait for this backoff
		LongLivedThreshold: 40 * time.Millisecond,
		MaxQuickRecoveries: 2, // 4 consecutive long-lived GoAways must exceed this without fatal error
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	readyCount := 0
	for readyCount < 5 {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("read err at readyCount=%d: %v", readyCount, err)
		}
		if msg["type"] == "error" {
			t.Fatalf("long-lived GoAway must not trigger fatal error: %+v", msg)
		}
		if msg["type"] == "ready" {
			readyCount++
		}
	}

	if h := fg.setupHandle(4); h != "long-handle-4" {
		t.Fatalf("expected latest handle long-handle-4 preserved on 5th connection, got %q", h)
	}

	_ = browserClient.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit on cancel")
	}
}

func TestWriteFatalErrorAndClose_GracefulHandshake(t *testing.T) {
	browserClient, browserServer := newBrowserPair(t)

	serverDone := make(chan time.Time, 1)
	go func() {
		WriteFatalErrorAndClose(browserServer, "身份驗證失敗")
		_ = browserServer.Close()
		serverDone <- time.Now()
	}()

	// Delay 300ms before reading; server must NOT close TCP before peer receives close frame and replies.
	start := time.Now()
	time.Sleep(300 * time.Millisecond)

	select {
	case closedAt := <-serverDone:
		t.Fatalf("server closed TCP prematurely after %v before client read error/close frame", closedAt.Sub(start))
	default:
	}

	// 1. Client must still read the fatal error JSON frame.
	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil {
		t.Fatalf("expected error JSON frame after 300ms delay, got err: %v", err)
	}
	if msg["type"] != "error" || msg["fatal"] != true || msg["message"] != "身份驗證失敗" {
		t.Fatalf("unexpected error JSON frame: %+v", msg)
	}

	// 2. Client reads the 1008 close frame (gorilla's default CloseHandler replies with close frame).
	_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, closeErr := browserClient.ReadMessage()
	if !websocket.IsCloseError(closeErr, websocket.ClosePolicyViolation) {
		t.Fatalf("expected close 1008 (PolicyViolation), got %v", closeErr)
	}

	// 3. Server should finish closing promptly once peer replied.
	select {
	case closedAt := <-serverDone:
		if closedAt.Sub(start) < 280*time.Millisecond {
			t.Fatalf("server closed too early: %v", closedAt.Sub(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not finish closing after peer close reply")
	}
}

func TestSession_FatalErrorGracefulClose(t *testing.T) {
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		time.Sleep(5 * time.Millisecond)
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "upstream boom"))
	})

	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:          "s-fatal-graceful",
		UserID:             "U-fatal-graceful",
		LiveURL:            fg.wsURL,
		Handsfree:          true,
		RecoveryBackoff:    10 * time.Millisecond,
		LongLivedThreshold: 5 * time.Second,
		MaxQuickRecoveries: 1,
	})

	runDone := make(chan time.Time, 1)
	go func() {
		_ = sess.Run(context.Background())
		_ = browserServer.Close()
		runDone <- time.Now()
	}()

	// Drain initial ready + 1 session_reset + 2nd ready; after 2nd ready, next failure is fatal.
	readySeen := 0
	for readySeen < 2 {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("read err before 2nd ready: %v", err)
		}
		if msg["type"] == "ready" {
			readySeen++
		}
	}

	// Delay 300ms before reading the fatal error and close frame.
	start := time.Now()
	time.Sleep(300 * time.Millisecond)

	select {
	case doneAt := <-runDone:
		t.Fatalf("session.Run exited prematurely after %v before client read fatal error/close frame", doneAt.Sub(start))
	default:
	}

	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil {
		t.Fatalf("expected fatal error JSON after 300ms delay, got err: %v", err)
	}
	if msg["type"] != "error" || msg["fatal"] != true {
		t.Fatalf("expected fatal:true error, got %+v", msg)
	}

	// Read server close frame (triggers gorilla's close reply).
	_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, closeErr := browserClient.ReadMessage()
	if !websocket.IsCloseError(closeErr, websocket.CloseInternalServerErr, websocket.ClosePolicyViolation, websocket.CloseNormalClosure) {
		t.Fatalf("expected clean WebSocket close frame after fatal error, got %v", closeErr)
	}

	select {
	case doneAt := <-runDone:
		if doneAt.Sub(start) < 280*time.Millisecond {
			t.Fatalf("session.Run exited too early: %v", doneAt.Sub(start))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session.Run did not exit after peer close reply")
	}

	_ = browserClient.Close()
	leakDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(leakDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("goroutine leak after fatal graceful close: baseline=%d after=%d", baseline, runtime.NumGoroutine())
}

func TestWriteFatalErrorAndClose_TimeoutWhenPeerSilent(t *testing.T) {
	oldTimeout := GracefulCloseTimeout
	GracefulCloseTimeout = 150 * time.Millisecond
	t.Cleanup(func() { GracefulCloseTimeout = oldTimeout })

	_, browserServer := newBrowserPair(t)

	start := time.Now()
	WriteFatalErrorAndClose(browserServer, "無效的初始化訊息")
	_ = browserServer.Close()
	elapsed := time.Since(start)

	if elapsed < 120*time.Millisecond {
		t.Fatalf("expected server to wait for GracefulCloseTimeout (~150ms), returned in %v", elapsed)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("server hung past GracefulCloseTimeout: %v", elapsed)
	}
}

func TestSession_PTTShortPressDroppedAndSendsTooShort(t *testing.T) {
	var receivedMu sync.Mutex
	var received []map[string]any

	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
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
				receivedMu.Unlock()
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID: "s-ptt-short",
		UserID:    "U-ptt-short",
		LiveURL:   fg.wsURL,
		Handsfree: false,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected ready, got %+v err=%v", msg, err)
	}

	// Short press: start -> 2000 bytes (< 9600 bytes / 300ms) -> end
	_ = browserClient.WriteJSON(map[string]any{"type": "start_of_speech"})
	_ = browserClient.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte{0x01}, 2000))
	_ = browserClient.WriteJSON(map[string]any{"type": "end_of_speech"})

	tooShortMsg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil {
		t.Fatalf("expected {type:too_short}, got err: %v", err)
	}
	if tooShortMsg["type"] != "too_short" {
		t.Fatalf("expected type=too_short, got %+v", tooShortMsg)
	}

	// Give a small window to ensure nothing was sent to Gemini Live.
	time.Sleep(50 * time.Millisecond)
	receivedMu.Lock()
	gotCount := len(received)
	gotCopy := append([]map[string]any(nil), received...)
	receivedMu.Unlock()
	if gotCount != 0 {
		t.Fatalf("short PTT press must NOT send anything to Gemini Live, got %d messages: %+v", gotCount, gotCopy)
	}

	_ = browserClient.Close()
	cancel()
	<-done
}

func TestSession_PTTLongPressFlushesBufferedThenStreamsAndEnds(t *testing.T) {
	var receivedMu sync.Mutex
	var received []map[string]any
	gotAll := make(chan struct{}, 1)

	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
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
				if n >= 5 {
					select {
					case gotAll <- struct{}{}:
					default:
					}
				}
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID: "s-ptt-long",
		UserID:    "U-ptt-long",
		LiveURL:   fg.wsURL,
		Handsfree: false,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected ready, got %+v err=%v", msg, err)
	}

	chunk1 := bytes.Repeat([]byte{0x11}, 5000) // buffered (< 9600)
	chunk2 := bytes.Repeat([]byte{0x22}, 5000) // crosses 9600 -> flushes activityStart + chunk1 + chunk2
	chunk3 := bytes.Repeat([]byte{0x33}, 1000) // streamed directly after threshold

	_ = browserClient.WriteJSON(map[string]any{"type": "start_of_speech"})
	_ = browserClient.WriteMessage(websocket.BinaryMessage, chunk1)
	time.Sleep(30 * time.Millisecond)

	// Before reaching 9600 bytes, Gemini must NOT have received activityStart yet.
	receivedMu.Lock()
	preCount := len(received)
	receivedMu.Unlock()
	if preCount != 0 {
		t.Fatalf("expected 0 messages before 9600-byte threshold, got %d", preCount)
	}

	_ = browserClient.WriteMessage(websocket.BinaryMessage, chunk2)
	_ = browserClient.WriteMessage(websocket.BinaryMessage, chunk3)
	_ = browserClient.WriteJSON(map[string]any{"type": "end_of_speech"})

	select {
	case <-gotAll:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for long PTT sequence on fake Gemini")
	}

	receivedMu.Lock()
	defer receivedMu.Unlock()
	if len(received) != 5 {
		t.Fatalf("expected 5 messages (activityStart, chunk1, chunk2, chunk3, activityEnd), got %d", len(received))
	}
	if _, ok := received[0]["realtimeInput"].(map[string]any)["activityStart"]; !ok {
		t.Fatalf("msg[0] expected activityStart, got %+v", received[0])
	}
	for idx, wantBytes := range [][]byte{chunk1, chunk2, chunk3} {
		audioObj, _ := received[idx+1]["realtimeInput"].(map[string]any)["audio"].(map[string]any)
		if audioObj["data"] != base64.StdEncoding.EncodeToString(wantBytes) {
			t.Fatalf("msg[%d] audio data mismatch", idx+1)
		}
	}
	if _, ok := received[4]["realtimeInput"].(map[string]any)["activityEnd"]; !ok {
		t.Fatalf("msg[4] expected activityEnd, got %+v", received[4])
	}

	_ = browserClient.Close()
	cancel()
	<-done
}

func TestSession_PTTBufferClearedOnSessionReset(t *testing.T) {
	var conn2ReceivedMu sync.Mutex
	var conn2Received []map[string]any

	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		if connNum == 1 {
			time.Sleep(60 * time.Millisecond)
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1007, "reset mid-buffer"))
			return
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				conn2ReceivedMu.Lock()
				conn2Received = append(conn2Received, m)
				conn2ReceivedMu.Unlock()
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:       "s-ptt-reset",
		UserID:          "U-ptt-reset",
		LiveURL:         fg.wsURL,
		Handsfree:       false,
		RecoveryBackoff: 20 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	msg1, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg1["type"] != "ready" {
		t.Fatalf("expected ready 1, got %+v err=%v", msg1, err)
	}

	// Start press and buffer 6000 bytes (< 9600) before session_reset hits.
	_ = browserClient.WriteJSON(map[string]any{"type": "start_of_speech"})
	_ = browserClient.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte{0x44}, 6000))

	msg2, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg2["type"] != "session_reset" {
		t.Fatalf("expected session_reset, got %+v err=%v", msg2, err)
	}
	msg3, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg3["type"] != "ready" {
		t.Fatalf("expected ready 2, got %+v err=%v", msg3, err)
	}

	// After reset, a new short press with 5000 bytes must NOT combine with the old 6000 bytes!
	_ = browserClient.WriteJSON(map[string]any{"type": "start_of_speech"})
	_ = browserClient.WriteMessage(websocket.BinaryMessage, bytes.Repeat([]byte{0x55}, 5000))
	_ = browserClient.WriteJSON(map[string]any{"type": "end_of_speech"})

	tsMsg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || tsMsg["type"] != "too_short" {
		t.Fatalf("expected too_short after reset (old buffer must be cleared), got %+v err=%v", tsMsg, err)
	}

	time.Sleep(50 * time.Millisecond)
	conn2ReceivedMu.Lock()
	n2 := len(conn2Received)
	conn2ReceivedMu.Unlock()
	if n2 != 0 {
		t.Fatalf("conn2 must not receive buffered audio from before reset, got %d messages", n2)
	}

	_ = browserClient.Close()
	cancel()
	<-done
}

func TestSession_InterruptAfterTurnCompleteDoesNotSwallowNextTurn(t *testing.T) {
	triggerTurn2 := make(chan struct{}, 1)

	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		// Turn 1 completes immediately (while browser might still be playing audio).
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"inputTranscription":  map[string]any{"text": "第一輪問題"},
				"outputTranscription": map[string]any{"text": "第一輪回答"},
				"turnComplete":        true,
			},
		})
		// Wait for test signal after client sends stale interrupt, then send Turn 2.
		select {
		case <-triggerTurn2:
		case <-time.After(2 * time.Second):
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"serverContent": map[string]any{
				"inputTranscription":  map[string]any{"text": "第二輪問題"},
				"outputTranscription": map[string]any{"text": "第二輪回答"},
				"turnComplete":        true,
			},
		})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID: "s-stale-interrupt",
		UserID:    "U-stale-interrupt",
		LiveURL:   fg.wsURL,
		Handsfree: true,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	// Drain until Turn 1 turn_complete.
	sawTC1 := false
	for i := 0; i < 6; i++ {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("read err before turn 1 complete: %v", err)
		}
		if msg["type"] == "turn_complete" {
			sawTC1 = true
			break
		}
	}
	if !sawTC1 {
		t.Fatal("did not receive turn 1 turn_complete")
	}

	// Browser sends interrupt AFTER turn 1 already completed (no active model turn).
	_ = browserClient.WriteJSON(map[string]any{"type": "interrupt"})
	time.Sleep(30 * time.Millisecond)

	// Trigger Turn 2 from Gemini Live.
	triggerTurn2 <- struct{}{}

	sawTC2 := false
	for i := 0; i < 6; i++ {
		msg, err := readJSON(t, browserClient, 2*time.Second)
		if err != nil {
			t.Fatalf("read err waiting for turn 2 turn_complete: %v", err)
		}
		if msg["type"] == "turn_complete" {
			sawTC2 = true
			break
		}
	}
	if !sawTC2 {
		t.Fatal("turn 2 turn_complete was swallowed by stale interrupt from after turn 1")
	}

	_ = browserClient.Close()
	cancel()
	<-done

	turns := sess.Turns()
	if len(turns) != 2 {
		t.Fatalf("expected 2 recorded turns, got %d: %+v", len(turns), turns)
	}
	if turns[1].UserSpeech != "第二輪問題" || turns[1].AIResponse != "第二輪回答" {
		t.Fatalf("unexpected turn 2 recorded: %+v", turns[1])
	}
}

func makePCM16Chunk(samples ...int16) []byte {
	buf := make([]byte, len(samples)*2)
	for i, s := range samples {
		u := uint16(s)
		buf[2*i] = byte(u)
		buf[2*i+1] = byte(u >> 8)
	}
	return buf
}

func TestSession_DiagnosticLogStatsAndSanitizedCloseReason(t *testing.T) {
	const fakeAPIKey = "AIzaSyDIAG_SECRET_KEY_999999"

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&syncBuffer{mu: &logMu, b: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	gotAudioChunks := make(chan struct{}, 2)
	fg := newFakeGeminiServer(t, func(connNum int, conn *websocket.Conn, setupMsg map[string]any) {
		_ = conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}})
		if connNum == 1 {
			// Wait for 2 audio chunks from browser (one silent, one peak 1000)
			for i := 0; i < 2; i++ {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				gotAudioChunks <- struct{}{}
			}
			// Send model responses: inputTranscription, modelTurn audio, outputTranscription, generationComplete, turnComplete
			_ = conn.WriteJSON(map[string]any{
				"serverContent": map[string]any{
					"inputTranscription":  map[string]any{"text": "測試輸入"},
					"outputTranscription": map[string]any{"text": "測試輸出"},
					"modelTurn": map[string]any{
						"parts": []map[string]any{
							{"inlineData": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte{0x01, 0x02})}},
						},
					},
					"generationComplete": true,
					"turnComplete":       true,
				},
			})
			time.Sleep(20 * time.Millisecond)
			// Close with 1008 reason containing fake API key and newline
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1008, "policy fail key="+fakeAPIKey+"\nline2"))
			return
		}
		// Conn 2 stays up until client disconnects
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})

	browserClient, browserServer := newBrowserPair(t)
	sess := NewSession(browserServer, SessionConfig{
		SessionID:       "s-diag",
		UserID:          "U-diag-secret-user",
		LiveURL:         fg.wsURL,
		APIKey:          fakeAPIKey,
		Handsfree:       true,
		VADSensitivity:  "",
		RecoveryBackoff: 15 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(done)
	}()

	// Wait for initial ready
	msg, err := readJSON(t, browserClient, 2*time.Second)
	if err != nil || msg["type"] != "ready" {
		t.Fatalf("expected ready 1, got %+v err=%v", msg, err)
	}

	// Send 1 silent PCM16 chunk (all 0s, 4 bytes) and 1 non-silent chunk (peak 1000, 4 bytes)
	_ = browserClient.WriteMessage(websocket.BinaryMessage, makePCM16Chunk(0, 0))
	_ = browserClient.WriteMessage(websocket.BinaryMessage, makePCM16Chunk(200, -1000))

	// Wait until session recovers and sends 2nd ready
	sawReset := false
	sawReady2 := false
	for i := 0; i < 15 && !sawReady2; i++ {
		_ = browserClient.SetReadDeadline(time.Now().Add(2 * time.Second))
		mt, data, err := browserClient.ReadMessage()
		if err != nil {
			t.Fatalf("read err waiting for ready 2: %v", err)
		}
		if mt == websocket.BinaryMessage {
			continue
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil {
			if m["type"] == "session_reset" {
				sawReset = true
			}
			if m["type"] == "ready" && sawReset {
				sawReady2 = true
			}
		}
	}
	if !sawReady2 {
		t.Fatal("did not receive 2nd ready after 1008 recovery")
	}

	_ = browserClient.Close()
	cancel()
	<-done

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()

	if strings.Contains(logs, fakeAPIKey) {
		t.Fatalf("logs leaked fake API key!\nlogs:\n%s", logs)
	}
	if strings.Contains(logs, "U-diag-secret-user") {
		t.Fatalf("logs leaked raw user ID!\nlogs:\n%s", logs)
	}

	// Find first "Voice Live session ended" line (close_code=1008)
	var endedLine, reconnectedLine string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "Voice Live session ended") && strings.Contains(line, "close_code=1008") {
			endedLine = line
		}
		if strings.Contains(line, "Voice Live reconnected") {
			reconnectedLine = line
		}
	}
	if endedLine == "" {
		t.Fatalf("missing 'Voice Live session ended' with close_code=1008 in logs:\n%s", logs)
	}
	for _, want := range []string{
		"handsfree=true",
		"vad_sensitivity=default",
		"silence_duration_ms=800",
		"audio_peak=1000",
		"audio_nonsilent_chunks=1",
		"audio_bytes_sent=8",
		"input_transcripts=1",
		"model_audio_chunks=1",
		"model_text_chunks=1",
		"turn_completes=1",
		"generation_completes=1",
		"interrupteds=0",
		"tool_calls=0",
		"close_reason=\"policy fail key=REDACTED line2\"",
	} {
		if !strings.Contains(endedLine, want) {
			t.Errorf("endedLine missing %q:\n%s", want, endedLine)
		}
	}

	if reconnectedLine == "" {
		t.Fatalf("missing 'Voice Live reconnected' log line in logs:\n%s", logs)
	}
	if !strings.Contains(reconnectedLine, "attempt=2") || !strings.Contains(reconnectedLine, "reason=error") {
		t.Errorf("unexpected reconnectedLine: %s", reconnectedLine)
	}
	if strings.Contains(reconnectedLine, "user=") {
		t.Errorf("reconnectedLine must not contain user id: %s", reconnectedLine)
	}
}

type syncBuffer struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
