import {
  PHASE,
  MAX_RECONNECT_FAILURES,
  createInitialState,
  canStreamAudio,
  micConstraints,
  transition,
} from './state.js?v=11';
import {
  reportBootError,
  runBoot,
  tokenNeedsRefresh,
  readLastReloginAtMs,
  executeAuthRecovery,
  newVoiceSessionId,
} from './boot.js?v=11';

// ── State & runtime handles ───────────────────────────────────────────────
const sessionId = newVoiceSessionId();
let state = createInitialState({
  online: typeof navigator !== 'undefined' ? navigator.onLine !== false : true,
  hidden: typeof document !== 'undefined' ? Boolean(document.hidden) : false,
});

let ws = null;
let wsConnectionId = 0;
let userId = null;
let userLat = null;
let userLng = null;
let reconnectTimer = null;
let stabilityTimer = null;
let speakingWatchdogTimer = null;
let echoTailTimer = null;
let errorToastTimer = null;

let currentAiBubble = null;
let currentUserBubble = null;

// ── DOM refs ──────────────────────────────────────────────────────────────
const micBtn = document.getElementById('mic-btn');
const reconnectBtn = document.getElementById('reconnect-btn');
const statusText = document.getElementById('status-text');
const chat = document.getElementById('chat');
const emptyHint = document.getElementById('empty-hint');
const handsfreeToggle = document.getElementById('handsfree-toggle');
const handsfreeSwitch = document.getElementById('handsfree-switch');
const handsfreeWarning = document.getElementById('handsfree-warning');
const errorToast = document.getElementById('error-toast');
const textInput = document.getElementById('text-input');
const sendBtn = document.getElementById('send-btn');
const vadBtn = document.getElementById('vad-btn');

// ── AudioStreamer (16kHz PCM capture via AudioWorklet) ────────────────────
class AudioStreamer {
  constructor(onAudioChunk, handsfree = false) {
    this.onAudioChunk = onAudioChunk;
    this.handsfree = Boolean(handsfree);
    this.audioContext = null;
    this.workletNode = null;
    this.mediaStream = null;
    this.stopped = false;
  }

  async start() {
    const stream = await navigator.mediaDevices.getUserMedia(
      micConstraints(this.handsfree)
    );
    if (this.stopped) {
      stream.getTracks().forEach((t) => t.stop());
      return;
    }
    this.mediaStream = stream;

    const AudioCtx = window.AudioContext || window.webkitAudioContext;
    const ctx = new AudioCtx({ sampleRate: 16000 });
    if (this.stopped) {
      ctx.close().catch(() => {});
      this.stop();
      return;
    }
    this.audioContext = ctx;

    await ctx.audioWorklet.addModule(
      '/static/liff/audio-processors/capture.worklet.js?v=11'
    );
    if (this.stopped) {
      this.stop();
      return;
    }

    const worklet = new AudioWorkletNode(ctx, 'audio-capture-processor');
    worklet.port.onmessage = (event) => {
      if (this.stopped) return;
      if (!event.data || event.data.type !== 'audio') return;
      this.onAudioChunk(event.data.data);
    };
    this.workletNode = worklet;

    const source = ctx.createMediaStreamSource(stream);
    source.connect(worklet);
  }

  stop() {
    this.stopped = true;
    if (this.workletNode) {
      try { this.workletNode.disconnect(); } catch {}
      this.workletNode = null;
    }
    if (this.audioContext) {
      this.audioContext.close().catch(() => {});
      this.audioContext = null;
    }
    if (this.mediaStream) {
      this.mediaStream.getTracks().forEach((t) => t.stop());
      this.mediaStream = null;
    }
  }
}

// ── MicController (single place acquiring & releasing mic) ────────────────
class MicController {
  constructor() {
    this.activeStreamer = null;
    this.activeToken = null;
    this.inFlight = new Map(); // micToken -> AudioStreamer
  }

  async acquire(micToken, handsfree = false) {
    // Release any previous active mic before acquiring a new one so new constraints apply.
    this.releaseActive();

    const streamer = new AudioStreamer((float32) => {
      if (!canStreamAudio(state)) return;
      if (!ws || ws.readyState !== WebSocket.OPEN) return;
      const int16 = new Int16Array(float32.length);
      for (let i = 0; i < float32.length; i++) {
        int16[i] = Math.max(-32768, Math.min(32767, float32[i] * 32768));
      }
      ws.send(int16.buffer);
    }, handsfree);

    this.inFlight.set(micToken, streamer);
    try {
      await streamer.start();
    } catch (err) {
      streamer.stop();
      this.inFlight.delete(micToken);
      dispatch({ type: 'MIC_ERROR', micToken, error: err });
      return;
    }

    // If released while awaiting getUserMedia/addModule, clean up and exit.
    if (!this.inFlight.has(micToken) || streamer.stopped) {
      streamer.stop();
      this.inFlight.delete(micToken);
      return;
    }

    this.inFlight.delete(micToken);
    this.activeStreamer = streamer;
    this.activeToken = micToken;
    dispatch({ type: 'MIC_ACQUIRED', micToken });
  }

  release(micToken) {
    if (typeof micToken === 'number') {
      const pending = this.inFlight.get(micToken);
      if (pending) {
        pending.stop();
        this.inFlight.delete(micToken);
      }
      if (this.activeToken === micToken) {
        this.releaseActive();
      }
      return;
    }

    // Release all in-flight and active streamers.
    for (const s of this.inFlight.values()) {
      s.stop();
    }
    this.inFlight.clear();
    this.releaseActive();
  }

  releaseActive() {
    if (this.activeStreamer) {
      this.activeStreamer.stop();
      this.activeStreamer = null;
      this.activeToken = null;
    }
  }
}

// ── AudioPlayer (24kHz PCM playback via AudioWorklet) ─────────────────────
class AudioPlayer {
  constructor(onDrained) {
    this.onDrained = onDrained;
    this.audioContext = null;
    this.workletNode = null;
    this.initPromise = null;
    this.scheduledEndTimeMs = 0;
    this.playing = false;
  }

  async init() {
    if (this.workletNode) return;
    if (!this.initPromise) {
      this.initPromise = (async () => {
        const AudioCtx = window.AudioContext || window.webkitAudioContext;
        const ctx = new AudioCtx({ sampleRate: 24000 });
        await ctx.audioWorklet.addModule(
          '/static/liff/audio-processors/playback.worklet.js?v=11'
        );
        const node = new AudioWorkletNode(ctx, 'pcm-processor');
        node.port.onmessage = (evt) => {
          if (evt.data === 'drained') {
            this.playing = false;
            this.scheduledEndTimeMs = 0;
            if (typeof this.onDrained === 'function') this.onDrained();
          }
        };
        node.connect(ctx.destination);
        this.audioContext = ctx;
        this.workletNode = node;
      })().catch((err) => {
        this.initPromise = null;
        throw err;
      });
    }
    await this.initPromise;
  }

  async play24kPCM(arrayBuffer) {
    await this.init();
    if (this.audioContext.state === 'suspended') {
      await this.audioContext.resume();
    }
    const int16 = new Int16Array(arrayBuffer);
    const float32 = new Float32Array(int16.length);
    for (let i = 0; i < int16.length; i++) {
      float32[i] = int16[i] / 32768;
    }
    const now = performance.now();
    const durationMs = (int16.length / 24000) * 1000;
    this.scheduledEndTimeMs = Math.max(now, this.scheduledEndTimeMs) + durationMs;
    this.playing = true;
    this.workletNode.port.postMessage(float32);
  }

  getRemainingMs() {
    if (!this.playing) return 0;
    return Math.max(0, Math.round(this.scheduledEndTimeMs - performance.now()));
  }

  checkDrained() {
    if (!this.workletNode || !this.playing) {
      Promise.resolve().then(() => {
        if (!this.playing && typeof this.onDrained === 'function') {
          this.onDrained();
        }
      });
      return;
    }
    this.workletNode.port.postMessage('check_drained');
  }

  interrupt() {
    this.playing = false;
    this.scheduledEndTimeMs = 0;
    if (this.workletNode) {
      this.workletNode.port.postMessage('interrupt');
    }
  }
}

// ── WakeLockController (feature-detected screen wake lock) ────────────────
class WakeLockController {
  constructor() {
    this.sentinel = null;
    this.wanted = false;
    this.requestId = 0;
  }

  async acquire() {
    this.wanted = true;
    if (this.sentinel) return;
    if (!('wakeLock' in navigator) || !navigator.wakeLock || typeof navigator.wakeLock.request !== 'function') {
      return;
    }
    const reqId = ++this.requestId;
    try {
      const sentinel = await navigator.wakeLock.request('screen');
      // If release() was called (or a newer request superseded this one) while
      // request() was in flight, immediately release the late-arriving sentinel.
      if (!this.wanted || reqId !== this.requestId) {
        sentinel.release().catch(() => {});
        return;
      }
      this.sentinel = sentinel;
      sentinel.addEventListener('release', () => {
        if (this.sentinel === sentinel) this.sentinel = null;
      });
    } catch {
      // Wake Lock may be denied by battery saver or browser policy; non-fatal.
    }
  }

  release() {
    this.wanted = false;
    this.requestId++;
    if (this.sentinel) {
      const s = this.sentinel;
      this.sentinel = null;
      s.release().catch(() => {});
    }
  }
}

const micController = new MicController();
const audioPlayer = new AudioPlayer(() => {
  dispatch({ type: 'PLAYBACK_DRAINED', turnId: state.turnId });
});
const wakeLockController = new WakeLockController();

// ── State machine dispatcher & effect runner ──────────────────────────────
function dispatch(event) {
  const result = transition(state, event);
  state = result.state;
  renderUI(state);
  for (const effect of result.effects) {
    runEffect(effect);
  }
}

function runEffect(effect) {
  switch (effect.type) {
    case 'open_ws':
      openWebSocket(effect.connectionId);
      break;
    case 'close_ws':
      closeWebSocket(effect.connectionId);
      break;
    case 'send_init':
      if (tokenNeedsRefresh(getDecodedLiffIDToken())) {
        closeWebSocket();
        triggerAuthRecovery();
        break;
      }
      sendJSON({
        type: 'init',
        user_id: userId || '',
        id_token: getLiffIDToken(),
        lat: userLat,
        lng: userLng,
        handsfree: Boolean(effect.handsfree),
        vad_sensitivity: effect.vadSensitivity,
      });
      break;
    case 'auth_relogin':
      triggerAuthRecovery();
      break;
    case 'send_json':
      sendJSON(effect.payload);
      break;
    case 'acquire_mic':
      micController.acquire(effect.micToken, Boolean(effect.handsfree));
      break;
    case 'release_mic':
      micController.release(effect.micToken);
      break;
    case 'play_audio':
      audioPlayer.play24kPCM(effect.data).catch((err) => {
        reportClientError('audio_player', err);
      });
      break;
    case 'interrupt_playback':
      audioPlayer.interrupt();
      break;
    case 'acquire_wake_lock':
      wakeLockController.acquire();
      break;
    case 'release_wake_lock':
      wakeLockController.release();
      break;
    case 'schedule_reconnect':
      clearReconnectTimer();
      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        dispatch({ type: 'RECONNECT_TIMER' });
      }, effect.delayMs);
      break;
    case 'cancel_reconnect_timer':
      clearReconnectTimer();
      break;
    case 'schedule_stability_reset':
      clearStabilityTimer();
      stabilityTimer = setTimeout(() => {
        stabilityTimer = null;
        dispatch({ type: 'STABILITY_REACHED', connectionId: effect.connectionId });
      }, effect.delayMs);
      break;
    case 'cancel_stability_timer':
      clearStabilityTimer();
      break;
    case 'schedule_speaking_watchdog': {
      clearSpeakingWatchdogTimer();
      const delayMs = audioPlayer.getRemainingMs() + (effect.graceMs || 1500);
      speakingWatchdogTimer = setTimeout(() => {
        speakingWatchdogTimer = null;
        dispatch({ type: 'SPEAKING_WATCHDOG', turnId: effect.turnId });
      }, delayMs);
      audioPlayer.checkDrained();
      break;
    }
    case 'cancel_speaking_watchdog':
      clearSpeakingWatchdogTimer();
      break;
    case 'schedule_echo_tail':
      clearEchoTailTimer();
      echoTailTimer = setTimeout(() => {
        echoTailTimer = null;
        dispatch({
          type: 'ECHO_TAIL_DONE',
          turnId: effect.turnId,
          connectionId: effect.connectionId,
        });
      }, effect.delayMs);
      break;
    case 'cancel_echo_tail_timer':
      clearEchoTailTimer();
      break;
    case 'start_user_bubble':
      currentUserBubble = addBubble('user', effect.text);
      break;
    case 'finalize_user_bubble_pending':
      if (currentUserBubble && currentUserBubble.textContent === '🎤 說話中...') {
        currentUserBubble.textContent = '…';
      }
      break;
    case 'add_user_bubble':
      addBubble('user', effect.text);
      break;
    case 'set_user_transcript':
      if (!currentUserBubble) currentUserBubble = addBubble('user', '');
      currentUserBubble.textContent = effect.text;
      chat.scrollTop = chat.scrollHeight;
      break;
    case 'append_ai_text':
      if (!currentAiBubble) currentAiBubble = addBubble('ai', '');
      appendToBubble(currentAiBubble, effect.text);
      break;
    case 'clear_ai_bubble':
      currentAiBubble = null;
      break;
    case 'clear_user_bubble':
      currentUserBubble = null;
      break;
    case 'reset_turn_bubbles':
      currentAiBubble = null;
      currentUserBubble = null;
      break;
    case 'clear_text_input':
      textInput.value = '';
      break;
    case 'show_error':
      showError(effect.message);
      break;
    case 'report_client_error':
      reportClientError(effect.where, effect.error);
      break;
    default:
      break;
  }
}

function clearReconnectTimer() {
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
}

function clearStabilityTimer() {
  if (stabilityTimer !== null) {
    clearTimeout(stabilityTimer);
    stabilityTimer = null;
  }
}

function clearSpeakingWatchdogTimer() {
  if (speakingWatchdogTimer !== null) {
    clearTimeout(speakingWatchdogTimer);
    speakingWatchdogTimer = null;
  }
}

function clearEchoTailTimer() {
  if (echoTailTimer !== null) {
    clearTimeout(echoTailTimer);
    echoTailTimer = null;
  }
}

// ── WebSocket management ──────────────────────────────────────────────────
function openWebSocket(connectionId) {
  closeWebSocket();
  if (tokenNeedsRefresh(getDecodedLiffIDToken())) {
    triggerAuthRecovery();
    return;
  }
  const proto = location.protocol === 'https:' ? 'wss' : 'ws';
  const wsUrl = `${proto}://${location.host}/ws/voice/${sessionId}`;
  const socket = new WebSocket(wsUrl);
  socket.binaryType = 'arraybuffer';
  ws = socket;
  wsConnectionId = connectionId;

  socket.onopen = () => {
    dispatch({ type: 'WS_OPEN', connectionId });
  };

  socket.onmessage = (evt) => {
    if (evt.data instanceof ArrayBuffer) {
      dispatch({ type: 'SERVER_AUDIO', connectionId, data: evt.data });
      return;
    }
    let msg;
    try {
      msg = JSON.parse(evt.data);
    } catch {
      return;
    }
    switch (msg.type) {
      case 'ready':
        dispatch({ type: 'SERVER_READY', connectionId });
        break;
      case 'user_transcript':
        dispatch({ type: 'SERVER_USER_TRANSCRIPT', connectionId, text: msg.text || '' });
        break;
      case 'text_chunk':
        dispatch({ type: 'SERVER_TEXT_CHUNK', connectionId, text: msg.text || '' });
        break;
      case 'interrupted':
        dispatch({ type: 'SERVER_INTERRUPTED', connectionId });
        break;
      case 'turn_complete':
        dispatch({ type: 'SERVER_TURN_COMPLETE', connectionId });
        break;
      case 'session_reset':
        dispatch({ type: 'SERVER_SESSION_RESET', connectionId, reason: msg.reason || '' });
        break;
      case 'error':
        dispatch({
          type: 'SERVER_ERROR',
          connectionId,
          code: msg.code || '',
          message: msg.message || '語音服務發生錯誤',
          fatal: Boolean(msg.fatal),
          lastReloginAtMs: readLastReloginAtMs(),
        });
        break;
      default:
        break;
    }
  };

  socket.onerror = () => {};

  socket.onclose = () => {
    if (ws === socket) {
      ws = null;
    }
    dispatch({ type: 'WS_CLOSE', connectionId });
  };
}

function closeWebSocket(expectedConnectionId) {
  if (!ws) return;
  if (typeof expectedConnectionId === 'number' && wsConnectionId !== expectedConnectionId) {
    return;
  }
  const socket = ws;
  ws = null;
  try {
    socket.close();
  } catch {}
}

function sendJSON(payload) {
  if (!ws || ws.readyState !== WebSocket.OPEN) return;
  try {
    ws.send(JSON.stringify(payload));
  } catch {}
}

function getLiffIDToken() {
  try {
    return (typeof liff !== 'undefined' && typeof liff.getIDToken === 'function' && liff.getIDToken()) || '';
  } catch {
    return '';
  }
}

function getDecodedLiffIDToken() {
  try {
    return typeof liff !== 'undefined' && typeof liff.getDecodedIDToken === 'function'
      ? liff.getDecodedIDToken()
      : null;
  } catch {
    return null;
  }
}

function triggerAuthRecovery() {
  executeAuthRecovery({
    liff: typeof liff !== 'undefined' ? liff : null,
    onFail: (message) => {
      dispatch({ type: 'AUTH_EXPIRED', message });
    },
  });
}

// ── Client error reporting (clipped, newlines stripped) ───────────────────
function sanitizeField(val, maxLen) {
  return String(val || '').replace(/[\r\n]+/g, ' ').slice(0, maxLen);
}

function reportClientError(where, err) {
  if (!ws || ws.readyState !== WebSocket.OPEN) {
    reportBootError(where, err);
    return;
  }
  const name = err && err.name ? err.name : 'Error';
  const message = err && err.message ? err.message : String(err || '');
  const ua = typeof navigator !== 'undefined' ? navigator.userAgent : '';
  sendJSON({
    type: 'client_error',
    where: sanitizeField(where, 64),
    name: sanitizeField(name, 64),
    message: sanitizeField(message, 256),
    ua: sanitizeField(ua, 256),
  });
}

// ── UI rendering ──────────────────────────────────────────────────────────
function renderUI(s) {
  handsfreeSwitch.classList.toggle('on', s.handsfree);
  handsfreeWarning.classList.toggle('visible', s.handsfree);
  vadBtn.classList.toggle('on', s.vadSensitivity === 'low');

  const showReconnect = s.phase === PHASE.FAILED || s.phase === PHASE.OFFLINE;
  reconnectBtn.classList.toggle('visible', showReconnect);

  micBtn.className = '';
  switch (s.phase) {
    case PHASE.RECORDING:
      micBtn.classList.add('recording');
      micBtn.textContent = '🎤';
      setStatus(s.handsfree ? '🟢 免持聆聽中' : '● 錄音中，放開送出');
      break;
    case PHASE.AI_SPEAKING:
      micBtn.classList.add('speaking');
      micBtn.textContent = '🔊';
      setStatus('🔊 AI 說話中，點擊打斷');
      break;
    case PHASE.READY:
      micBtn.textContent = '🎤';
      setStatus(s.handsfree ? '🟢 免持模式' : '待機中');
      break;
    case PHASE.CONNECTING:
      micBtn.classList.add('disabled');
      micBtn.textContent = '🎤';
      setStatus(
        s.reconnectAttempt > 0
          ? `連線中斷，重連中… (${s.reconnectAttempt}/${MAX_RECONNECT_FAILURES})`
          : '連線中...'
      );
      break;
    case PHASE.RESETTING:
      micBtn.classList.add('disabled');
      micBtn.textContent = '🎤';
      setStatus('重新建立語音連線中...');
      break;
    case PHASE.OFFLINE:
      micBtn.classList.add('disabled');
      micBtn.textContent = '🎤';
      setStatus('網路已離線');
      break;
    case PHASE.FAILED:
      micBtn.classList.add('disabled');
      micBtn.textContent = '🎤';
      setStatus('連線失敗');
      break;
    default:
      micBtn.classList.add('disabled');
      micBtn.textContent = '🎤';
      setStatus('初始化中...');
      break;
  }
}

function setStatus(text) {
  statusText.textContent = text;
}

function addBubble(type, text) {
  if (emptyHint) emptyHint.style.display = 'none';
  const wrapper = document.createElement('div');
  const label = document.createElement('div');
  label.className = 'bubble-label';
  label.textContent = type === 'ai' ? '🤖 AI' : '你';
  const bubble = document.createElement('div');
  bubble.className = `bubble ${type}`;
  bubble.textContent = text;
  wrapper.appendChild(label);
  wrapper.appendChild(bubble);
  chat.appendChild(wrapper);
  chat.scrollTop = chat.scrollHeight;
  return bubble;
}

function appendToBubble(bubble, text) {
  bubble.textContent += text;
  chat.scrollTop = chat.scrollHeight;
}

function showError(msg) {
  errorToast.textContent = msg;
  errorToast.classList.add('visible');
  if (errorToastTimer !== null) clearTimeout(errorToastTimer);
  errorToastTimer = setTimeout(() => {
    errorToast.classList.remove('visible');
    errorToastTimer = null;
  }, 4000);
}

// ── Event wiring ──────────────────────────────────────────────────────────
function setupControls() {
  const onPressStart = (e) => {
    if (e.pointerType === 'mouse' && e.button !== 0) return;
    e.preventDefault();
    if (typeof micBtn.setPointerCapture === 'function' && typeof e.pointerId === 'number') {
      try { micBtn.setPointerCapture(e.pointerId); } catch {}
    }
    dispatch({ type: 'PTT_START' });
  };
  const onPressEnd = (e) => {
    e.preventDefault();
    dispatch({ type: 'PTT_END' });
  };

  micBtn.addEventListener('pointerdown', onPressStart);
  micBtn.addEventListener('pointerup', onPressEnd);
  micBtn.addEventListener('pointercancel', onPressEnd);
  micBtn.addEventListener('lostpointercapture', onPressEnd);

  handsfreeToggle.addEventListener('click', () => {
    dispatch({ type: 'TOGGLE_HANDSFREE' });
  });

  vadBtn.addEventListener('click', () => {
    dispatch({ type: 'TOGGLE_VAD' });
  });

  reconnectBtn.addEventListener('click', () => {
    dispatch({ type: 'MANUAL_RECONNECT' });
  });

  sendBtn.addEventListener('click', () => {
    dispatch({ type: 'SEND_TEXT', text: textInput.value });
  });
  textInput.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      dispatch({ type: 'SEND_TEXT', text: textInput.value });
    }
  });

  window.addEventListener('offline', () => {
    dispatch({ type: 'OFFLINE' });
  });
  window.addEventListener('online', () => {
    dispatch({ type: 'ONLINE' });
  });
  document.addEventListener('visibilitychange', () => {
    dispatch({ type: 'VISIBILITY_CHANGE', hidden: document.hidden });
  });
  window.addEventListener('error', (e) => {
    reportClientError('window.error', e.error || e);
  });
  window.addEventListener('unhandledrejection', (e) => {
    reportClientError('unhandledrejection', e.reason);
  });
}

// ── Entry point ───────────────────────────────────────────────────────────
window.addEventListener('load', async () => {
  setupControls();
  renderUI(state);
  await runBoot({
    liff: typeof liff !== 'undefined' ? liff : null,
    liffId: window.LIFF_ID,
    geolocation: typeof navigator !== 'undefined' ? navigator.geolocation : null,
    setStatus,
    showError,
    reportError: (stage, err) => reportBootError(stage, err),
    onConnect: ({ userId: uid, lat, lng }) => {
      userId = uid;
      userLat = lat;
      userLng = lng;
      dispatch({ type: 'CONNECT' });
    },
  });
});
