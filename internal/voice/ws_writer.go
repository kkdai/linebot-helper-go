package voice

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const DefaultGracefulCloseTimeout = 3 * time.Second

// GracefulCloseTimeout controls how long WriteFatalErrorAndClose waits for the
// peer's RFC 6455 close response frame before closing the underlying TCP connection.
var GracefulCloseTimeout = DefaultGracefulCloseTimeout

type wsFrame struct {
	msgType int
	data    []byte
	done    chan error
}

// wsWriter owns all writes to a single *websocket.Conn from one dedicated goroutine.
// This is the ONLY file in internal/voice (and voice_ws.go) permitted to call
// gorilla/websocket write methods, enforced by TestSingleWriterGuard.
type wsWriter struct {
	conn          *websocket.Conn
	ch            chan wsFrame
	stopCh        chan struct{}
	doneCh        chan struct{}
	writeTimeout  time.Duration
	pingInterval  time.Duration
	onError       func(error)
	stopOnce      sync.Once
	closeSentOnce sync.Once
}

func newWSWriter(conn *websocket.Conn, bufSize int, writeTimeout, pingInterval time.Duration, onError func(error)) *wsWriter {
	if bufSize <= 0 {
		bufSize = 64
	}
	if writeTimeout <= 0 {
		writeTimeout = 10 * time.Second
	}
	w := &wsWriter{
		conn:         conn,
		ch:           make(chan wsFrame, bufSize),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
		writeTimeout: writeTimeout,
		pingInterval: pingInterval,
		onError:      onError,
	}
	go w.loop()
	return w
}

func (w *wsWriter) loop() {
	defer close(w.doneCh)

	var pingTicker *time.Ticker
	var pingC <-chan time.Time
	if w.pingInterval > 0 {
		pingTicker = time.NewTicker(w.pingInterval)
		defer pingTicker.Stop()
		pingC = pingTicker.C
	}

	for {
		select {
		case <-w.stopCh:
			return
		case f := <-w.ch:
			err := w.writeFrame(f.msgType, f.data)
			if f.done != nil {
				f.done <- err
			}
			if err != nil {
				if w.onError != nil {
					w.onError(err)
				}
				return
			}
		case <-pingC:
			if err := w.writeFrame(websocket.PingMessage, nil); err != nil {
				if w.onError != nil {
					w.onError(err)
				}
				return
			}
		}
	}
}

func (w *wsWriter) writeFrame(msgType int, data []byte) error {
	_ = w.conn.SetWriteDeadline(time.Now().Add(w.writeTimeout))
	return w.conn.WriteMessage(msgType, data)
}

func (w *wsWriter) SendJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	select {
	case <-w.stopCh:
		return errors.New("websocket writer closed")
	case <-w.doneCh:
		return errors.New("websocket writer exited")
	case <-ctx.Done():
		return ctx.Err()
	case w.ch <- wsFrame{msgType: websocket.TextMessage, data: data}:
		return nil
	}
}

// SendJSONSync enqueues a JSON message and waits until the owner goroutine finishes writing it.
func (w *wsWriter) SendJSONSync(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	select {
	case <-w.stopCh:
		return errors.New("websocket writer closed")
	case <-w.doneCh:
		return errors.New("websocket writer exited")
	case <-ctx.Done():
		return ctx.Err()
	case w.ch <- wsFrame{msgType: websocket.TextMessage, data: data, done: done}:
	}
	select {
	case err := <-done:
		return err
	case <-w.doneCh:
		return errors.New("websocket writer exited")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TrySendBinary enqueues a binary frame without blocking, returning false if the buffer is full.
func (w *wsWriter) TrySendBinary(data []byte) bool {
	select {
	case <-w.stopCh:
		return false
	case <-w.doneCh:
		return false
	default:
	}
	select {
	case w.ch <- wsFrame{msgType: websocket.BinaryMessage, data: data}:
		return true
	default:
		return false
	}
}

// SendCloseOnce sends a WebSocket close control frame at most once through the single
// writer goroutine and waits for the write to finish (bounded by writeTimeout).
func (w *wsWriter) SendCloseOnce(code int, text string) error {
	var sendErr error
	w.closeSentOnce.Do(func() {
		done := make(chan error, 1)
		timer := time.NewTimer(w.writeTimeout)
		defer timer.Stop()
		frame := wsFrame{
			msgType: websocket.CloseMessage,
			data:    websocket.FormatCloseMessage(code, text),
			done:    done,
		}
		select {
		case <-w.stopCh:
			sendErr = errors.New("websocket writer closed")
			return
		case <-w.doneCh:
			sendErr = errors.New("websocket writer exited")
			return
		case <-timer.C:
			sendErr = errors.New("websocket close enqueue timed out")
			return
		case w.ch <- frame:
		}
		select {
		case sendErr = <-done:
		case <-w.doneCh:
			sendErr = errors.New("websocket writer exited")
		case <-timer.C:
			sendErr = errors.New("websocket close write timed out")
		}
	})
	return sendErr
}

func (w *wsWriter) CloseAndWait() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	<-w.doneCh
}

// WriteFatalErrorAndClose sends a fatal protocol error JSON frame and a 1008 close frame
// on a newly upgraded WebSocket before a Session has started, then drains incoming frames
// up to GracefulCloseTimeout until the peer completes the RFC 6455 closing handshake.
func WriteFatalErrorAndClose(conn *websocket.Conn, message string) {
	WriteFatalErrorWithCodeAndClose(conn, "", message)
}

// WriteFatalErrorWithCodeAndClose sends a fatal protocol error JSON frame with an optional
// machine-readable code and a 1008 close frame, then drains incoming frames up to
// GracefulCloseTimeout until the peer completes the RFC 6455 closing handshake.
func WriteFatalErrorWithCodeAndClose(conn *websocket.Conn, code, message string) {
	if conn == nil {
		return
	}
	body := map[string]any{
		"type":    "error",
		"message": message,
		"fatal":   true,
	}
	if code != "" {
		body["code"] = code
	}
	payload, err := json.Marshal(body)
	if err == nil {
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_ = conn.WriteMessage(websocket.TextMessage, payload)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, message))

	timeout := GracefulCloseTimeout
	if timeout <= 0 {
		timeout = DefaultGracefulCloseTimeout
	}
	deadline := time.Now().Add(timeout)
	_ = conn.SetReadDeadline(deadline)
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
		if time.Now().After(deadline) {
			break
		}
	}
}
