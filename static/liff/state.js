// Pure voice client state machine (no DOM, no WebSocket/Audio side effects).
// All side effects are returned as plain effect objects from transition().

export const PHASE = Object.freeze({
  IDLE: 'idle',
  CONNECTING: 'connecting',
  READY: 'ready',
  RECORDING: 'recording',
  AI_SPEAKING: 'ai-speaking',
  RESETTING: 'resetting',
  OFFLINE: 'offline',
  FAILED: 'failed',
});

export const MAX_RECONNECT_FAILURES = 5;
export const BACKOFF_BASE_MS = 1000;
export const BACKOFF_CAP_MS = 15000;
export const STABILITY_RESET_MS = 30000;
export const SPEAKING_WATCHDOG_GRACE_MS = 1500;
export const ECHO_TAIL_MS = 300;
export const RELOGIN_COOLDOWN_MS = 60000;
export const AUTH_EXPIRED_MESSAGE = '登入已過期，請關閉後重新開啟';

/**
 * Exponential backoff: 1s, 2s, 4s, 8s, cap 15s, with +-20% jitter.
 * @param {number} attempt 1-based consecutive failure count
 * @param {() => number} [rng=Math.random]
 * @returns {number} delay in ms
 */
export function computeBackoffMs(attempt, rng = Math.random) {
  const n = Math.max(1, attempt);
  const base = Math.min(BACKOFF_BASE_MS * (2 ** (n - 1)), BACKOFF_CAP_MS);
  const jitterFactor = 0.8 + 0.4 * rng();
  return Math.min(BACKOFF_CAP_MS, Math.round(base * jitterFactor));
}

/**
 * Create the initial immutable state for the voice client.
 * @param {Partial<ReturnType<typeof createInitialState>>} [overrides]
 */
export function createInitialState(overrides = {}) {
  return {
    phase: PHASE.IDLE,
    handsfree: false,
    vadSensitivity: null,
    connectionId: 0,
    sessionEpoch: 0,
    turnId: 0,
    audioPlaying: false,
    turnCompletePending: false,
    aiTurnCompleted: false,
    echoTailActive: false,
    pttHeld: false,
    pttActivityEpoch: null,
    micToken: 0,
    micPending: false,
    micActive: false,
    reconnectAttempt: 0,
    connectedAt: null,
    hidden: false,
    online: true,
    ...overrides,
  };
}

/**
 * Build getUserMedia constraints for microphone capture.
 * Handsfree disables autoGainControl so ambient noise is not amplified during silence
 * (which prevents Gemini VAD from detecting end-of-speech). PTT keeps AGC enabled.
 * @param {boolean} handsfree
 */
export function micConstraints(handsfree) {
  return {
    audio: {
      sampleRate: 16000,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: !handsfree,
    },
    video: false,
  };
}

/**
 * Whether captured mic PCM frames are legal to stream right now.
 * Never legal before `ready`, during `resetting`/`connecting`/`offline`/`failed`,
 * or before mic acquisition completes.
 * Uses half-duplex in handsfree mode: mic stays open during `ai-speaking`, but
 * PCM upload is muted while AI speaks and during the post-playback echo tail
 * (`ECHO_TAIL_MS`), so speaker echo on mobile WebViews does not false-trigger
 * Gemini VAD and interrupt the AI.
 */
export function canStreamAudio(state) {
  if (!state.micActive) return false;
  if (state.phase !== PHASE.RECORDING) return false;
  if (state.handsfree && state.echoTailActive) return false;
  return true;
}

function isLiveSessionPhase(phase) {
  return (
    phase === PHASE.READY ||
    phase === PHASE.RECORDING ||
    phase === PHASE.AI_SPEAKING
  );
}

function isConnectedOrConnecting(phase) {
  return (
    phase === PHASE.CONNECTING ||
    phase === PHASE.READY ||
    phase === PHASE.RECORDING ||
    phase === PHASE.AI_SPEAKING ||
    phase === PHASE.RESETTING
  );
}

/**
 * Ensure handsfree mode has an active or pending mic and wake lock when entering RECORDING.
 */
function ensureHandsfreeMic(state, effects) {
  effects.push({ type: 'acquire_wake_lock' });
  if (state.micActive || state.micPending) {
    return {
      micToken: state.micToken,
      micPending: state.micPending,
      micActive: state.micActive,
    };
  }
  const nextMicToken = state.micToken + 1;
  effects.push({ type: 'acquire_mic', micToken: nextMicToken, handsfree: true });
  return {
    micToken: nextMicToken,
    micPending: true,
    micActive: false,
  };
}

/**
 * Transition out of AI_SPEAKING back to READY (PTT) or RECORDING (handsfree).
 * When applyEchoTail is true in handsfree mode, keeps mic upload muted for ECHO_TAIL_MS
 * until ECHO_TAIL_DONE fires so speaker reverb does not false-trigger VAD.
 */
function exitAiSpeaking(state, effects, { applyEchoTail = false } = {}) {
  effects.push({ type: 'cancel_speaking_watchdog' });
  const base = {
    ...state,
    audioPlaying: false,
    turnCompletePending: false,
  };
  if (state.handsfree && !state.hidden) {
    const mic = ensureHandsfreeMic(base, effects);
    if (applyEchoTail) {
      effects.push({
        type: 'schedule_echo_tail',
        turnId: base.turnId,
        connectionId: base.connectionId,
        delayMs: ECHO_TAIL_MS,
      });
      return { ...base, phase: PHASE.RECORDING, echoTailActive: true, ...mic };
    }
    effects.push({ type: 'cancel_echo_tail_timer' });
    return { ...base, phase: PHASE.RECORDING, echoTailActive: false, ...mic };
  }
  effects.push({ type: 'cancel_echo_tail_timer' });
  effects.push({ type: 'release_wake_lock' });
  return { ...base, phase: PHASE.READY, echoTailActive: false };
}

/**
 * Single pure state transition function.
 * @param {ReturnType<typeof createInitialState>} state
 * @param {{ type: string, [key: string]: any }} event
 * @param {{ rng?: () => number }} [deps]
 * @returns {{ state: ReturnType<typeof createInitialState>, effects: Array<object> }}
 */
export function transition(state, event, deps = {}) {
  const rng = deps.rng || Math.random;
  const now = typeof event.now === 'number' ? event.now : Date.now();

  switch (event.type) {
    case 'CONNECT': {
      const oldConnId = state.connectionId;
      const cleanupEffects = [
        { type: 'cancel_reconnect_timer' },
        { type: 'cancel_stability_timer' },
        { type: 'cancel_speaking_watchdog' },
        { type: 'release_mic' },
        { type: 'interrupt_playback' },
        { type: 'reset_turn_bubbles' },
        { type: 'release_wake_lock' },
      ];
      if (isConnectedOrConnecting(state.phase)) {
        cleanupEffects.push({ type: 'close_ws', connectionId: oldConnId });
      }
      const resetFields = {
        connectionId: oldConnId + 1,
        sessionEpoch: state.sessionEpoch + 1,
        turnId: state.turnId + 1,
        audioPlaying: false,
        turnCompletePending: false,
        aiTurnCompleted: false,
        echoTailActive: false,
        pttHeld: false,
        pttActivityEpoch: null,
        micToken: state.micToken + 1,
        micPending: false,
        micActive: false,
        connectedAt: null,
      };
      if (!state.online) {
        return {
          state: { ...state, ...resetFields, phase: PHASE.OFFLINE },
          effects: cleanupEffects,
        };
      }
      cleanupEffects.push({ type: 'open_ws', connectionId: resetFields.connectionId });
      return {
        state: { ...state, ...resetFields, phase: PHASE.CONNECTING },
        effects: cleanupEffects,
      };
    }

    case 'WS_OPEN': {
      if (event.connectionId !== state.connectionId) {
        return { state, effects: [] };
      }
      if (state.phase !== PHASE.CONNECTING) {
        return { state, effects: [] };
      }
      // Stay in CONNECTING until SERVER_READY arrives.
      return {
        state,
        effects: [
          {
            type: 'send_init',
            connectionId: state.connectionId,
            handsfree: state.handsfree,
            vadSensitivity: state.vadSensitivity,
          },
        ],
      };
    }

    case 'SERVER_READY': {
      if (event.connectionId !== state.connectionId) {
        return { state, effects: [] };
      }
      if (
        state.phase !== PHASE.CONNECTING &&
        state.phase !== PHASE.RESETTING &&
        state.phase !== PHASE.READY
      ) {
        return { state, effects: [] };
      }

      const effects = [];
      let connectedAt = state.connectedAt;
      if (connectedAt === null) {
        connectedAt = now;
        effects.push({
          type: 'schedule_stability_reset',
          connectionId: state.connectionId,
          delayMs: STABILITY_RESET_MS,
        });
      }

      if (state.handsfree && !state.hidden) {
        const mic = ensureHandsfreeMic(state, effects);
        return {
          state: {
            ...state,
            phase: PHASE.RECORDING,
            connectedAt,
            pttHeld: false,
            pttActivityEpoch: null,
            ...mic,
          },
          effects,
        };
      }

      // Not entering handsfree recording (either PTT or tab hidden): ensure no wake lock or stray mic.
      effects.push({ type: 'release_wake_lock' });
      if (state.micActive || state.micPending) {
        effects.push({ type: 'release_mic' });
      }
      return {
        state: {
          ...state,
          phase: PHASE.READY,
          connectedAt,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micActive || state.micPending ? state.micToken + 1 : state.micToken,
          micPending: false,
          micActive: false,
        },
        effects,
      };
    }

    case 'STABILITY_REACHED': {
      if (event.connectionId !== state.connectionId) {
        return { state, effects: [] };
      }
      if (!isLiveSessionPhase(state.phase) || state.connectedAt === null) {
        return { state, effects: [] };
      }
      return {
        state: { ...state, reconnectAttempt: 0 },
        effects: [],
      };
    }

    case 'PTT_START': {
      // Tapping mic while AI is speaking interrupts playback in BOTH PTT and handsfree.
      // In handsfree, resumes recording immediately without an echo tail because the user
      // intentionally tapped to speak.
      if (state.phase === PHASE.AI_SPEAKING) {
        const effects = [
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'send_json', payload: { type: 'interrupt' } },
        ];
        if (state.handsfree && !state.hidden) {
          const mic = ensureHandsfreeMic(state, effects);
          return {
            state: {
              ...state,
              phase: PHASE.RECORDING,
              turnId: state.turnId + 1,
              audioPlaying: false,
              turnCompletePending: false,
              aiTurnCompleted: false,
              echoTailActive: false,
              ...mic,
            },
            effects,
          };
        }
        return {
          state: {
            ...state,
            phase: PHASE.READY,
            turnId: state.turnId + 1,
            audioPlaying: false,
            turnCompletePending: false,
            aiTurnCompleted: false,
            echoTailActive: false,
          },
          effects,
        };
      }

      if (state.handsfree) return { state, effects: [] };

      if (state.phase !== PHASE.READY) return { state, effects: [] };

      const nextMicToken = state.micToken + 1;
      return {
        state: {
          ...state,
          phase: PHASE.RECORDING,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          pttHeld: true,
          pttActivityEpoch: state.sessionEpoch,
          micToken: nextMicToken,
          micPending: true,
          micActive: false,
        },
        effects: [
          { type: 'clear_ai_bubble' },
          { type: 'start_user_bubble', text: '🎤 說話中...' },
          { type: 'send_json', payload: { type: 'start_of_speech' } },
          { type: 'acquire_mic', micToken: nextMicToken, handsfree: false },
        ],
      };
    }

    case 'PTT_END': {
      if (state.handsfree) return { state, effects: [] };
      if (!state.pttHeld && state.phase !== PHASE.RECORDING) {
        return { state, effects: [] };
      }

      const effects = [{ type: 'release_mic' }];
      if (state.pttActivityEpoch === state.sessionEpoch) {
        effects.push({ type: 'send_json', payload: { type: 'end_of_speech' } });
      }
      effects.push({ type: 'finalize_user_bubble_pending' });

      const nextPhase = isLiveSessionPhase(state.phase) ? PHASE.AI_SPEAKING : state.phase;
      return {
        state: {
          ...state,
          phase: nextPhase,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
        },
        effects,
      };
    }

    case 'MIC_ACQUIRED': {
      const stillWantsMic =
        event.micToken === state.micToken &&
        (state.phase === PHASE.RECORDING ||
          (state.handsfree && state.phase === PHASE.AI_SPEAKING && !state.hidden));

      if (!stillWantsMic) {
        // Stale getUserMedia resolution (rapid press/release, reset, hide, close).
        return {
          state,
          effects: [{ type: 'release_mic', micToken: event.micToken }],
        };
      }

      return {
        state: {
          ...state,
          micPending: false,
          micActive: true,
        },
        effects: [],
      };
    }

    case 'MIC_ERROR': {
      if (event.micToken !== state.micToken) {
        return { state, effects: [] };
      }

      const effects = [
        { type: 'show_error', message: '請允許麥克風權限才能使用語音功能' },
        { type: 'report_client_error', where: 'mic', error: event.error },
      ];

      if (!state.handsfree && state.pttActivityEpoch === state.sessionEpoch) {
        effects.push({ type: 'send_json', payload: { type: 'end_of_speech' } });
      }

      if (state.handsfree) {
        effects.push({ type: 'release_wake_lock' });
      }

      const nextPhase = isLiveSessionPhase(state.phase) ? PHASE.READY : state.phase;
      return {
        state: {
          ...state,
          phase: nextPhase,
          handsfree: state.handsfree ? false : state.handsfree,
          pttHeld: false,
          pttActivityEpoch: null,
          micPending: false,
          micActive: false,
        },
        effects,
      };
    }

    case 'SERVER_AUDIO':
    case 'SERVER_AUDIO_CHUNK': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isLiveSessionPhase(state.phase)) return { state, effects: [] };

      // While user is holding PTT, stay in RECORDING so the open activity and mic lifecycle
      // remain intact until PTT_END.
      if (!state.handsfree && state.pttHeld) {
        return {
          state,
          effects: [{ type: 'play_audio', data: event.data }],
        };
      }

      const effects = [];
      const startingFreshTurn =
        state.phase !== PHASE.AI_SPEAKING || state.turnCompletePending;
      if (state.aiTurnCompleted) {
        effects.push({ type: 'clear_ai_bubble' });
      }
      if (state.turnCompletePending) {
        effects.push({ type: 'cancel_speaking_watchdog' });
      }
      if (state.echoTailActive) {
        effects.push({ type: 'cancel_echo_tail_timer' });
      }
      effects.push({ type: 'play_audio', data: event.data });
      if (state.handsfree && !state.hidden) {
        effects.push({ type: 'acquire_wake_lock' });
      }

      return {
        state: {
          ...state,
          phase: PHASE.AI_SPEAKING,
          turnId: startingFreshTurn ? state.turnId + 1 : state.turnId,
          audioPlaying: true,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
        },
        effects,
      };
    }

    case 'SERVER_TEXT_CHUNK': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isLiveSessionPhase(state.phase)) return { state, effects: [] };

      // Text/transcription chunks NEVER enter AI_SPEAKING; late chunks arriving
      // after turn_complete simply append to the same AI bubble without changing phase.
      return {
        state,
        effects: [{ type: 'append_ai_text', text: event.text }],
      };
    }

    case 'SERVER_USER_TRANSCRIPT': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isLiveSessionPhase(state.phase)) return { state, effects: [] };

      return {
        state,
        effects: [{ type: 'set_user_transcript', text: event.text }],
      };
    }

    case 'SERVER_INTERRUPTED': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isLiveSessionPhase(state.phase)) return { state, effects: [] };

      const effects = [
        { type: 'cancel_speaking_watchdog' },
        { type: 'interrupt_playback' },
        { type: 'clear_ai_bubble' },
      ];

      if (!state.handsfree && state.pttHeld) {
        return {
          state: {
            ...state,
            turnId: state.turnId + 1,
            audioPlaying: false,
            turnCompletePending: false,
            aiTurnCompleted: false,
          },
          effects,
        };
      }

      const next = exitAiSpeaking(
        { ...state, turnId: state.turnId + 1, aiTurnCompleted: false },
        effects,
        { applyEchoTail: true }
      );
      return { state: next, effects };
    }

    case 'SERVER_TURN_COMPLETE': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isLiveSessionPhase(state.phase)) return { state, effects: [] };

      // Clear only the user bubble reference; keep currentAiBubble so late
      // SERVER_TEXT_CHUNK appends to the same AI bubble instead of opening a new one.
      const effects = [{ type: 'clear_user_bubble' }];

      if (!state.handsfree && state.pttHeld) {
        return {
          state: { ...state, aiTurnCompleted: true },
          effects,
        };
      }

      if (state.phase === PHASE.AI_SPEAKING && state.audioPlaying) {
        effects.push({
          type: 'schedule_speaking_watchdog',
          turnId: state.turnId,
          graceMs: SPEAKING_WATCHDOG_GRACE_MS,
        });
        return {
          state: {
            ...state,
            turnCompletePending: true,
            aiTurnCompleted: true,
          },
          effects,
        };
      }

      const next = exitAiSpeaking({ ...state, aiTurnCompleted: true }, effects, {
        applyEchoTail: state.phase === PHASE.AI_SPEAKING,
      });
      return { state: next, effects };
    }

    case 'PLAYBACK_DRAINED': {
      if (typeof event.turnId === 'number' && event.turnId !== state.turnId) {
        return { state, effects: [] };
      }
      if (state.phase !== PHASE.AI_SPEAKING) {
        return {
          state: { ...state, audioPlaying: false, turnCompletePending: false },
          effects: [{ type: 'cancel_speaking_watchdog' }],
        };
      }
      if (state.turnCompletePending) {
        const effects = [];
        const next = exitAiSpeaking(state, effects, { applyEchoTail: true });
        return { state: next, effects };
      }
      // Audio drained between server chunks before turn_complete arrived.
      return {
        state: { ...state, audioPlaying: false },
        effects: [],
      };
    }

    case 'SPEAKING_WATCHDOG': {
      if (typeof event.turnId === 'number' && event.turnId !== state.turnId) {
        return { state, effects: [] };
      }
      if (state.phase !== PHASE.AI_SPEAKING) {
        return { state, effects: [] };
      }
      const effects = [];
      const next = exitAiSpeaking({ ...state, aiTurnCompleted: true }, effects, {
        applyEchoTail: true,
      });
      return { state: next, effects };
    }

    case 'ECHO_TAIL_DONE': {
      if (typeof event.connectionId === 'number' && event.connectionId !== state.connectionId) {
        return { state, effects: [] };
      }
      if (typeof event.turnId === 'number' && event.turnId !== state.turnId) {
        return { state, effects: [] };
      }
      if (!state.echoTailActive) {
        return { state, effects: [] };
      }
      return {
        state: { ...state, echoTailActive: false },
        effects: [],
      };
    }

    case 'SERVER_SESSION_RESET': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isConnectedOrConnecting(state.phase)) return { state, effects: [] };

      return {
        state: {
          ...state,
          phase: PHASE.RESETTING,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        },
        effects: [
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
        ],
      };
    }

    case 'SERVER_ERROR': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isConnectedOrConnecting(state.phase)) return { state, effects: [] };

      if (event.fatal) {
        const oldConnId = state.connectionId;
        const baseCleanState = {
          ...state,
          connectionId: oldConnId + 1,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        };
        const baseCleanEffects = [
          { type: 'cancel_reconnect_timer' },
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
          { type: 'close_ws', connectionId: oldConnId },
        ];

        if (event.code === 'auth_failed') {
          const lastReloginAtMs = event.lastReloginAtMs;
          const cooldownActive =
            typeof lastReloginAtMs === 'number' &&
            Number.isFinite(lastReloginAtMs) &&
            now - lastReloginAtMs < RELOGIN_COOLDOWN_MS;
          if (!cooldownActive) {
            return {
              state: { ...baseCleanState, phase: PHASE.IDLE },
              effects: [...baseCleanEffects, { type: 'auth_relogin' }],
            };
          }
          return {
            state: { ...baseCleanState, phase: PHASE.FAILED },
            effects: [
              ...baseCleanEffects,
              { type: 'show_error', message: AUTH_EXPIRED_MESSAGE },
            ],
          };
        }

        // Fatal error: stop auto-reconnecting and enter FAILED directly so the user
        // must click the reconnect button to start a new session.
        return {
          state: { ...baseCleanState, phase: PHASE.FAILED },
          effects: [
            ...baseCleanEffects,
            { type: 'show_error', message: event.message || '語音服務發生錯誤' },
          ],
        };
      }

      // Non-fatal (informational) error: socket stays open, reset stability timer.
      const effects = [
        { type: 'cancel_stability_timer' },
        { type: 'cancel_speaking_watchdog' },
        { type: 'cancel_echo_tail_timer' },
        { type: 'show_error', message: event.message || '語音服務發生錯誤' },
        { type: 'release_mic' },
        { type: 'interrupt_playback' },
        { type: 'reset_turn_bubbles' },
      ];

      if (state.handsfree && !state.hidden && isLiveSessionPhase(state.phase)) {
        // Handsfree stays listening: release & immediately re-acquire mic so UI and mic match.
        const nextMicToken = state.micToken + 1;
        effects.push({ type: 'acquire_mic', micToken: nextMicToken, handsfree: true });
        effects.push({ type: 'acquire_wake_lock' });
        return {
          state: {
            ...state,
            phase: PHASE.RECORDING,
            turnId: state.turnId + 1,
            audioPlaying: false,
            turnCompletePending: false,
            aiTurnCompleted: false,
            pttHeld: false,
            pttActivityEpoch: null,
            micToken: nextMicToken,
            micPending: true,
            micActive: false,
            connectedAt: null,
          },
          effects,
        };
      }

      effects.push({ type: 'release_wake_lock' });
      const nextPhase = isLiveSessionPhase(state.phase) ? PHASE.READY : state.phase;
      return {
        state: {
          ...state,
          phase: nextPhase,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        },
        effects,
      };
    }

    case 'AUTH_EXPIRED': {
      const oldConnId = state.connectionId;
      return {
        state: {
          ...state,
          phase: PHASE.FAILED,
          connectionId: oldConnId + 1,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        },
        effects: [
          { type: 'cancel_reconnect_timer' },
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
          { type: 'close_ws', connectionId: oldConnId },
          { type: 'show_error', message: event.message || AUTH_EXPIRED_MESSAGE },
        ],
      };
    }

    case 'WS_CLOSE': {
      if (event.connectionId !== state.connectionId) return { state, effects: [] };
      if (!isConnectedOrConnecting(state.phase)) return { state, effects: [] };

      const baseEffects = [
        { type: 'release_mic' },
        { type: 'interrupt_playback' },
        { type: 'reset_turn_bubbles' },
        { type: 'release_wake_lock' },
        { type: 'cancel_stability_timer' },
        { type: 'cancel_speaking_watchdog' },
        { type: 'cancel_echo_tail_timer' },
      ];

      const cleaned = {
        ...state,
        connectionId: state.connectionId + 1,
        sessionEpoch: state.sessionEpoch + 1,
        turnId: state.turnId + 1,
        audioPlaying: false,
        turnCompletePending: false,
        aiTurnCompleted: false,
        echoTailActive: false,
        pttHeld: false,
        pttActivityEpoch: null,
        micToken: state.micToken + 1,
        micPending: false,
        micActive: false,
        connectedAt: null,
      };

      if (!state.online) {
        return {
          state: { ...cleaned, phase: PHASE.OFFLINE },
          effects: baseEffects,
        };
      }

      const wasStable =
        state.connectedAt !== null && now - state.connectedAt >= STABILITY_RESET_MS;
      const nextAttempt = (wasStable ? 0 : state.reconnectAttempt) + 1;

      if (nextAttempt >= MAX_RECONNECT_FAILURES) {
        return {
          state: {
            ...cleaned,
            phase: PHASE.FAILED,
            reconnectAttempt: nextAttempt,
          },
          effects: [
            ...baseEffects,
            { type: 'show_error', message: '連線已中斷，請點擊重新連線' },
          ],
        };
      }

      const delayMs = computeBackoffMs(nextAttempt, rng);
      return {
        state: {
          ...cleaned,
          phase: PHASE.CONNECTING,
          reconnectAttempt: nextAttempt,
        },
        effects: [
          ...baseEffects,
          { type: 'schedule_reconnect', delayMs, attempt: nextAttempt },
        ],
      };
    }

    case 'RECONNECT_TIMER': {
      if (state.phase !== PHASE.CONNECTING) return { state, effects: [] };
      if (!state.online) {
        return { state: { ...state, phase: PHASE.OFFLINE }, effects: [] };
      }
      const nextConnId = state.connectionId + 1;
      return {
        state: {
          ...state,
          connectionId: nextConnId,
          sessionEpoch: state.sessionEpoch + 1,
          pttHeld: false,
          pttActivityEpoch: null,
          connectedAt: null,
        },
        effects: [{ type: 'open_ws', connectionId: nextConnId }],
      };
    }

    case 'MANUAL_RECONNECT': {
      const oldConnId = state.connectionId;
      const nextConnId = oldConnId + 1;
      return {
        state: {
          ...state,
          phase: PHASE.CONNECTING,
          connectionId: nextConnId,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          reconnectAttempt: 0,
          connectedAt: null,
        },
        effects: [
          { type: 'cancel_reconnect_timer' },
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
          { type: 'close_ws', connectionId: oldConnId },
          { type: 'open_ws', connectionId: nextConnId },
        ],
      };
    }

    case 'OFFLINE': {
      const oldConnId = state.connectionId;
      return {
        state: {
          ...state,
          online: false,
          phase: PHASE.OFFLINE,
          connectionId: oldConnId + 1,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        },
        effects: [
          { type: 'cancel_reconnect_timer' },
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
          { type: 'close_ws', connectionId: oldConnId },
        ],
      };
    }

    case 'ONLINE': {
      if (state.phase === PHASE.OFFLINE) {
        const nextConnId = state.connectionId + 1;
        return {
          state: {
            ...state,
            online: true,
            phase: PHASE.CONNECTING,
            connectionId: nextConnId,
            sessionEpoch: state.sessionEpoch + 1,
            pttHeld: false,
            pttActivityEpoch: null,
            reconnectAttempt: 0,
            connectedAt: null,
          },
          effects: [
            { type: 'cancel_reconnect_timer' },
            { type: 'open_ws', connectionId: nextConnId },
          ],
        };
      }
      return { state: { ...state, online: true }, effects: [] };
    }

    case 'VISIBILITY_CHANGE': {
      const hidden = Boolean(event.hidden);
      if (hidden === state.hidden) return { state, effects: [] };

      if (hidden) {
        const effects = [
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'release_wake_lock' },
        ];
        if (
          !state.handsfree &&
          (state.pttHeld || state.phase === PHASE.RECORDING) &&
          state.pttActivityEpoch === state.sessionEpoch
        ) {
          effects.push({ type: 'send_json', payload: { type: 'end_of_speech' } });
        }
        const nextPhase = state.phase === PHASE.RECORDING ? PHASE.READY : state.phase;
        return {
          state: {
            ...state,
            hidden: true,
            phase: nextPhase,
            echoTailActive: false,
            pttHeld: false,
            pttActivityEpoch: null,
            micToken: state.micToken + 1,
            micPending: false,
            micActive: false,
          },
          effects,
        };
      }

      // Returned to foreground.
      if (state.handsfree && (state.phase === PHASE.READY || state.phase === PHASE.AI_SPEAKING)) {
        const effects = [];
        const mic = ensureHandsfreeMic(state, effects);
        const nextPhase = state.phase === PHASE.READY ? PHASE.RECORDING : PHASE.AI_SPEAKING;
        return {
          state: {
            ...state,
            hidden: false,
            phase: nextPhase,
            ...mic,
          },
          effects,
        };
      }

      return { state: { ...state, hidden: false }, effects: [] };
    }

    case 'TOGGLE_HANDSFREE': {
      const nextHandsfree = !state.handsfree;
      if (!isConnectedOrConnecting(state.phase)) {
        return {
          state: { ...state, handsfree: nextHandsfree },
          effects: nextHandsfree ? [] : [{ type: 'release_wake_lock' }],
        };
      }

      const oldConnId = state.connectionId;
      const nextConnId = oldConnId + 1;
      return {
        state: {
          ...state,
          handsfree: nextHandsfree,
          phase: PHASE.CONNECTING,
          connectionId: nextConnId,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        },
        effects: [
          { type: 'cancel_reconnect_timer' },
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
          { type: 'close_ws', connectionId: oldConnId },
          { type: 'open_ws', connectionId: nextConnId },
        ],
      };
    }

    case 'TOGGLE_VAD': {
      const nextVad = state.vadSensitivity === 'low' ? null : 'low';
      if (!state.handsfree || !isConnectedOrConnecting(state.phase)) {
        return {
          state: { ...state, vadSensitivity: nextVad },
          effects: [],
        };
      }

      const oldConnId = state.connectionId;
      const nextConnId = oldConnId + 1;
      return {
        state: {
          ...state,
          vadSensitivity: nextVad,
          phase: PHASE.CONNECTING,
          connectionId: nextConnId,
          sessionEpoch: state.sessionEpoch + 1,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
          pttHeld: false,
          pttActivityEpoch: null,
          micToken: state.micToken + 1,
          micPending: false,
          micActive: false,
          connectedAt: null,
        },
        effects: [
          { type: 'cancel_reconnect_timer' },
          { type: 'cancel_stability_timer' },
          { type: 'cancel_speaking_watchdog' },
          { type: 'cancel_echo_tail_timer' },
          { type: 'release_mic' },
          { type: 'interrupt_playback' },
          { type: 'reset_turn_bubbles' },
          { type: 'release_wake_lock' },
          { type: 'close_ws', connectionId: oldConnId },
          { type: 'open_ws', connectionId: nextConnId },
        ],
      };
    }

    case 'SEND_TEXT': {
      const text = (event.text || '').trim();
      if (!text) return { state, effects: [] };

      if (!isLiveSessionPhase(state.phase)) {
        return {
          state,
          effects: [{ type: 'show_error', message: '尚未連線，請稍候再試' }],
        };
      }

      // Disallow sending text while actively holding PTT mic.
      if (!state.handsfree && (state.pttHeld || state.phase === PHASE.RECORDING)) {
        return { state, effects: [] };
      }

      const effects = [
        { type: 'cancel_speaking_watchdog' },
        { type: 'cancel_echo_tail_timer' },
        { type: 'clear_ai_bubble' },
        { type: 'send_json', payload: { type: 'text', text } },
        { type: 'add_user_bubble', text },
        { type: 'clear_text_input' },
      ];
      if (state.handsfree && !state.hidden) {
        effects.push({ type: 'acquire_wake_lock' });
      }
      return {
        state: {
          ...state,
          phase: PHASE.AI_SPEAKING,
          turnId: state.turnId + 1,
          audioPlaying: false,
          turnCompletePending: false,
          aiTurnCompleted: false,
          echoTailActive: false,
        },
        effects,
      };
    }

    default:
      return { state, effects: [] };
  }
}
