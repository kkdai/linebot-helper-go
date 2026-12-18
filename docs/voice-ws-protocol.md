# Voice WebSocket protocol v2 (`GET /ws/voice/{session_id}` upgrade)

`{session_id}` is a client-generated random opaque ID (e.g., UUID or 16 random bytes as hex) reused across reconnects within one page load for log correlation. It MUST NOT contain the LINE user ID, because HTTP/Cloud Run request logs record the full request URL.

Compatible with today's message names; additions are marked NEW. All text frames are JSON `{"type": ...}`.

## Browser -> server
1. First frame, within 15 s: `{"type":"init","user_id":string,"id_token":string,"lat":number?,"lng":number?,"handsfree":bool,"vad_sensitivity":"low"|null}`.
   - NEW `id_token`: LIFF ID token (`liff.getIDToken()`). The server verifies it with LINE and uses the verified `sub` as the user id. The client-supplied `user_id` is ignored for anything except logging a mismatch.
2. Binary frames: PCM16 mono 16 kHz audio. Only legal after `ready` (below).
3. `{"type":"start_of_speech"}` / `{"type":"end_of_speech"}`: PTT only. Ignored in handsfree.
4. `{"type":"text","text":string}`, `{"type":"interrupt"}`, `{"type":"client_error","where":string,"name":string,"message":string,"ua":string}` (log only, fields clipped, newlines stripped).

## Server -> browser
- Binary frames: PCM16 mono 24 kHz audio.
- NEW `{"type":"ready"}`: sent after init is accepted AND the Gemini Live setup completed. The client must not start streaming mic audio before it. Also sent again after every `session_reset` once the new Live session is ready.
- `{"type":"text_chunk","text":string}`, `{"type":"user_transcript","text":string}` (cumulative), `{"type":"interrupted"}`, `{"type":"turn_complete"}`, `{"type":"too_short"}` (PTT press released before reaching the 300 ms / 9600-byte minimum speech threshold; nothing was sent to Gemini Live).
- NEW `{"type":"session_reset","reason":"goaway"|"upstream_failure"}`: the Live session was replaced. The client releases the mic and clears turn state, then waits for `ready`; in handsfree mode it restarts recording after `ready`, in PTT it waits for the next press. The client never sends `end_of_speech` for an activity that began before the reset.
- `{"type":"error","message":string,"fatal":bool,"code"?:string}`: `fatal:true` means the server closes the socket after it and the client must not auto-reconnect more than the bounded policy; `fatal:false` is informational. NEW fields `fatal` and optional machine-readable `code`:
  - `code: "auth_failed"`: ID token missing, malformed, expired, audience-mismatched, or rejected by LINE verify. The client should refresh the LIFF ID token (re-login if needed) and reconnect once; if it still fails, surface the error and stop.
  - `code: "bad_init"`: invalid or malformed `init` frame.

## Liveness
- Server sends WebSocket ping every 20 s and requires a pong within 60 s, else closes. The client uses browser-native pong (nothing to implement).
- Client reconnect policy: exponential backoff 1 s, 2 s, 4 s, 8 s (cap 15 s) with jitter, reset after a connection stays up 30 s, give up after 5 consecutive failures with a visible "reconnect" button.

## Server guarantees (tested)
- One writer per Gemini socket and one writer per browser socket. One reader per socket for the whole session lifetime, across Live reconnects.
- PTT activity state machine: audio outside an open activity is dropped; duplicate start and orphan end are ignored; `start_of_speech` buffers audio until at least 300 ms (9600 bytes) of PCM16 16 kHz mono audio accumulates before emitting `activityStart` + buffered audio (preventing empty-turn 1007 errors); releasing before the threshold drops the buffer and sends `{"type":"too_short"}`; state and buffer reset on every new Live session.
- Handsfree automatic VAD (`realtimeInputConfig.automaticActivityDetection`): always sent explicitly. Default uses `START_SENSITIVITY_HIGH`, `END_SENSITIVITY_HIGH`, `prefixPaddingMs: 200`, `silenceDurationMs: 800`. `vad_sensitivity: "low"` (noisy environment) lowers only `startOfSpeechSensitivity` to `START_SENSITIVITY_LOW` with `prefixPaddingMs: 300`, keeping `END_SENSITIVITY_HIGH` and `silenceDurationMs: 800`.
- A Live session that ended with an error never has its resume handle stored; stored handles for that user are dropped. Connect-with-handle failure retries once without a handle.
- Recovery from a failed Live session: send `session_reset`, back off 0.5 s, reconnect fresh. At most 3 consecutive recoveries where each session lived < 30 s, then `error` with `fatal:true`.
- GoAway: reconnect with the latest resume handle, send `session_reset` reason `goaway`.
- Browser disconnect cancels everything within 2 s; no goroutine outlives the handler.
