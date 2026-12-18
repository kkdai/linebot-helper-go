import test from 'node:test';
import assert from 'node:assert/strict';

import {
  PHASE,
  MAX_RECONNECT_FAILURES,
  STABILITY_RESET_MS,
  ECHO_TAIL_MS,
  computeBackoffMs,
  createInitialState,
  canStreamAudio,
  micConstraints,
  transition,
} from './state.js';

const fixedRng = () => 0.5;

function step(state, event, deps = { rng: fixedRng }) {
  return transition(state, event, deps);
}

function hasEffect(effects, type, predicate = () => true) {
  return effects.some((e) => e.type === type && predicate(e));
}

function getEffect(effects, type) {
  return effects.find((e) => e.type === type);
}

function connectToReady(initial = createInitialState(), now = 1000) {
  let res = step(initial, { type: 'CONNECT', now });
  const connId = res.state.connectionId;
  res = step(res.state, { type: 'WS_OPEN', connectionId: connId, now });
  res = step(res.state, { type: 'SERVER_READY', connectionId: connId, now });
  return { state: res.state, effects: res.effects, connectionId: connId };
}

test('initial state and CONNECT -> WS_OPEN -> SERVER_READY (PTT)', () => {
  const s0 = createInitialState();
  assert.equal(s0.phase, PHASE.IDLE);
  assert.equal(canStreamAudio(s0), false);

  const r1 = step(s0, { type: 'CONNECT', now: 1000 });
  assert.equal(r1.state.phase, PHASE.CONNECTING);
  assert.ok(hasEffect(r1.effects, 'open_ws'));
  assert.equal(canStreamAudio(r1.state), false);

  const connId = r1.state.connectionId;
  const r2 = step(r1.state, { type: 'WS_OPEN', connectionId: connId, now: 1050 });
  assert.equal(r2.state.phase, PHASE.CONNECTING);
  assert.ok(hasEffect(r2.effects, 'send_init', (e) => e.handsfree === false && e.vadSensitivity === null));
  // Must NOT acquire mic or stream before SERVER_READY
  assert.equal(hasEffect(r2.effects, 'acquire_mic'), false);
  assert.equal(canStreamAudio(r2.state), false);

  const r3 = step(r2.state, { type: 'SERVER_READY', connectionId: connId, now: 1100 });
  assert.equal(r3.state.phase, PHASE.READY);
  assert.equal(r3.state.connectedAt, 1100);
  assert.equal(hasEffect(r3.effects, 'acquire_mic'), false);
  assert.ok(hasEffect(r3.effects, 'schedule_stability_reset', (e) => e.delayMs === STABILITY_RESET_MS));
  assert.equal(canStreamAudio(r3.state), false);
});

test('CONNECT -> WS_OPEN -> SERVER_READY (handsfree) acquires mic and wake lock only after ready', () => {
  const s0 = createInitialState({ handsfree: true, vadSensitivity: 'low' });
  const r1 = step(s0, { type: 'CONNECT', now: 1000 });
  const connId = r1.state.connectionId;

  const r2 = step(r1.state, { type: 'WS_OPEN', connectionId: connId, now: 1050 });
  assert.ok(hasEffect(r2.effects, 'send_init', (e) => e.handsfree === true && e.vadSensitivity === 'low'));
  assert.equal(hasEffect(r2.effects, 'acquire_mic'), false);
  assert.equal(canStreamAudio(r2.state), false);

  const r3 = step(r2.state, { type: 'SERVER_READY', connectionId: connId, now: 1100 });
  assert.equal(r3.state.phase, PHASE.RECORDING);
  assert.equal(r3.state.micPending, true);
  assert.equal(r3.state.micActive, false);
  assert.ok(hasEffect(r3.effects, 'acquire_mic', (e) => e.micToken === r3.state.micToken));
  assert.ok(hasEffect(r3.effects, 'acquire_wake_lock'));
  // Still cannot stream until MIC_ACQUIRED
  assert.equal(canStreamAudio(r3.state), false);

  const r4 = step(r3.state, { type: 'MIC_ACQUIRED', micToken: r3.state.micToken });
  assert.equal(r4.state.micPending, false);
  assert.equal(r4.state.micActive, true);
  assert.equal(canStreamAudio(r4.state), true);
});

test('PTT happy path: press -> acquire -> release -> AI audio/text -> turn_complete -> ready', () => {
  const { state: readyState, connectionId } = connectToReady();

  const rStart = step(readyState, { type: 'PTT_START' });
  assert.equal(rStart.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rStart.effects, 'send_json', (e) => e.payload.type === 'start_of_speech'));
  assert.ok(hasEffect(rStart.effects, 'acquire_mic'));
  assert.ok(hasEffect(rStart.effects, 'start_user_bubble'));

  const rMic = step(rStart.state, { type: 'MIC_ACQUIRED', micToken: rStart.state.micToken });
  assert.equal(canStreamAudio(rMic.state), true);

  const rEnd = step(rMic.state, { type: 'PTT_END' });
  assert.equal(rEnd.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rEnd.effects, 'release_mic'));
  assert.ok(hasEffect(rEnd.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'));
  assert.ok(hasEffect(rEnd.effects, 'finalize_user_bubble_pending'));
  assert.equal(canStreamAudio(rEnd.state), false);

  const rAudio = step(rEnd.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(8) });
  assert.equal(rAudio.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rAudio.effects, 'play_audio'));

  const rText = step(rAudio.state, { type: 'SERVER_TEXT_CHUNK', connectionId, text: '你好' });
  assert.equal(rText.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rText.effects, 'append_ai_text', (e) => e.text === '你好'));

  const rDone = step(rText.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(rDone.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rDone.effects, 'schedule_speaking_watchdog'));
  assert.ok(hasEffect(rDone.effects, 'clear_user_bubble'));
  assert.equal(hasEffect(rDone.effects, 'reset_turn_bubbles'), false);

  const rDrained = step(rDone.state, { type: 'PLAYBACK_DRAINED', turnId: rDone.state.turnId });
  assert.equal(rDrained.state.phase, PHASE.READY);
  assert.ok(hasEffect(rDrained.effects, 'cancel_speaking_watchdog'));
});

test('PTT barge-in: pressing mic during AI_SPEAKING interrupts and returns to READY', () => {
  const { state: readyState, connectionId } = connectToReady();
  const rAudio = step(readyState, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(4) });
  assert.equal(rAudio.state.phase, PHASE.AI_SPEAKING);

  const rInt = step(rAudio.state, { type: 'PTT_START' });
  assert.equal(rInt.state.phase, PHASE.READY);
  assert.ok(hasEffect(rInt.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rInt.effects, 'reset_turn_bubbles'));
  assert.ok(hasEffect(rInt.effects, 'send_json', (e) => e.payload.type === 'interrupt'));
});

test('handsfree half-duplex: mic stays open but muted during AI_SPEAKING and applies echo tail on SERVER_INTERRUPTED', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  const rMic = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });
  assert.equal(canStreamAudio(rMic.state), true);

  const rAudio = step(rMic.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(8) });
  assert.equal(rAudio.state.phase, PHASE.AI_SPEAKING);
  assert.equal(rAudio.state.micActive, true);
  assert.equal(hasEffect(rAudio.effects, 'release_mic'), false);
  assert.equal(hasEffect(rAudio.effects, 'release_wake_lock'), false);
  assert.equal(canStreamAudio(rAudio.state), false);

  const rInt = step(rAudio.state, { type: 'SERVER_INTERRUPTED', connectionId });
  assert.equal(rInt.state.phase, PHASE.RECORDING);
  assert.equal(rInt.state.echoTailActive, true);
  assert.equal(canStreamAudio(rInt.state), false);
  assert.ok(hasEffect(rInt.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rInt.effects, 'clear_ai_bubble'));
  assert.ok(hasEffect(rInt.effects, 'schedule_echo_tail', (e) => e.delayMs === ECHO_TAIL_MS));

  const rTailDone = step(rInt.state, {
    type: 'ECHO_TAIL_DONE',
    turnId: rInt.state.turnId,
    connectionId,
  });
  assert.equal(rTailDone.state.echoTailActive, false);
  assert.equal(canStreamAudio(rTailDone.state), true);
});

test('1007 -> session_reset -> ready in PTT: releases mic, never sends end_of_speech for pre-reset activity, waits for next press', () => {
  const { state: readyState, connectionId } = connectToReady();
  let r = step(readyState, { type: 'PTT_START' });
  r = step(r.state, { type: 'MIC_ACQUIRED', micToken: r.state.micToken });
  assert.equal(r.state.phase, PHASE.RECORDING);

  // Server hits 1007 upstream failure and sends session_reset
  const rReset = step(r.state, {
    type: 'SERVER_SESSION_RESET',
    connectionId,
    reason: 'upstream_failure',
  });
  assert.equal(rReset.state.phase, PHASE.RESETTING);
  assert.equal(rReset.state.micActive, false);
  assert.equal(canStreamAudio(rReset.state), false);
  assert.ok(hasEffect(rReset.effects, 'release_mic'));
  assert.ok(hasEffect(rReset.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rReset.effects, 'reset_turn_bubbles'));

  // User releases button during resetting -> MUST NOT send end_of_speech
  const rEndDuringReset = step(rReset.state, { type: 'PTT_END' });
  assert.equal(rEndDuringReset.state.phase, PHASE.RESETTING);
  assert.equal(hasEffect(rEndDuringReset.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'), false);

  // Server finishes recreating Live session and sends ready
  const rReady = step(rEndDuringReset.state, { type: 'SERVER_READY', connectionId, now: 2000 });
  assert.equal(rReady.state.phase, PHASE.READY);
  assert.equal(hasEffect(rReady.effects, 'acquire_mic'), false);

  // Even a delayed PTT_END after ready MUST NOT send end_of_speech
  const rLateEnd = step(rReady.state, { type: 'PTT_END' });
  assert.equal(hasEffect(rLateEnd.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'), false);

  // Next press works normally
  const rNext = step(rLateEnd.state, { type: 'PTT_START' });
  assert.equal(rNext.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rNext.effects, 'send_json', (e) => e.payload.type === 'start_of_speech'));
});

test('1007 -> session_reset -> ready in handsfree: releases mic on reset, auto-restarts recording on ready', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  const rMic = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });
  assert.equal(rMic.state.phase, PHASE.RECORDING);

  const rReset = step(rMic.state, {
    type: 'SERVER_SESSION_RESET',
    connectionId,
    reason: 'goaway',
  });
  assert.equal(rReset.state.phase, PHASE.RESETTING);
  assert.ok(hasEffect(rReset.effects, 'release_mic'));
  assert.ok(hasEffect(rReset.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rReset.effects, 'reset_turn_bubbles'));
  assert.equal(canStreamAudio(rReset.state), false);

  const rReady = step(rReset.state, { type: 'SERVER_READY', connectionId, now: 2000 });
  assert.equal(rReady.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rReady.effects, 'acquire_mic', (e) => e.micToken === rReady.state.micToken));
  assert.ok(hasEffect(rReady.effects, 'acquire_wake_lock'));
});

test('rapid press/release race: getUserMedia resolving after PTT_END is immediately released', () => {
  const { state: readyState } = connectToReady();

  const rStart = step(readyState, { type: 'PTT_START' });
  const firstToken = rStart.state.micToken;
  assert.equal(rStart.state.micPending, true);

  // User releases before MIC_ACQUIRED arrives
  const rEnd = step(rStart.state, { type: 'PTT_END' });
  assert.equal(rEnd.state.phase, PHASE.AI_SPEAKING);
  assert.equal(rEnd.state.micPending, false);
  assert.ok(hasEffect(rEnd.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'));

  // Stale MIC_ACQUIRED resolves later -> must immediately release mic, never leak!
  const rStaleMic = step(rEnd.state, { type: 'MIC_ACQUIRED', micToken: firstToken });
  assert.equal(rStaleMic.state.micActive, false);
  assert.equal(canStreamAudio(rStaleMic.state), false);
  assert.ok(hasEffect(rStaleMic.effects, 'release_mic', (e) => e.micToken === firstToken));
});

test('rapid press/release/press race: stale token rejected, fresh token accepted', () => {
  const { state: readyState } = connectToReady();

  const r1 = step(readyState, { type: 'PTT_START' });
  const tok1 = r1.state.micToken;
  const r2 = step(r1.state, { type: 'PTT_END' });
  // Interrupt AI_SPEAKING -> READY
  const r3 = step(r2.state, { type: 'PTT_START' });
  assert.equal(r3.state.phase, PHASE.READY);
  // Second press
  const r4 = step(r3.state, { type: 'PTT_START' });
  const tok2 = r4.state.micToken;
  assert.notEqual(tok1, tok2);

  // Stale tok1 arrives -> released, does not disturb tok2
  const rStale = step(r4.state, { type: 'MIC_ACQUIRED', micToken: tok1 });
  assert.ok(hasEffect(rStale.effects, 'release_mic', (e) => e.micToken === tok1));
  assert.equal(rStale.state.micPending, true);
  assert.equal(rStale.state.micActive, false);

  // Fresh tok2 arrives -> accepted
  const rFresh = step(rStale.state, { type: 'MIC_ACQUIRED', micToken: tok2 });
  assert.equal(rFresh.state.micPending, false);
  assert.equal(rFresh.state.micActive, true);
  assert.equal(canStreamAudio(rFresh.state), true);
});

test('MIC_ERROR in PTT sends end_of_speech and returns to READY; in handsfree disables handsfree', () => {
  const { state: readyPtt } = connectToReady();
  const rStart = step(readyPtt, { type: 'PTT_START' });
  const rErr = step(rStart.state, {
    type: 'MIC_ERROR',
    micToken: rStart.state.micToken,
    error: { name: 'NotAllowedError', message: 'denied' },
  });
  assert.equal(rErr.state.phase, PHASE.READY);
  assert.ok(hasEffect(rErr.effects, 'show_error'));
  assert.ok(hasEffect(rErr.effects, 'report_client_error', (e) => e.where === 'mic'));
  assert.ok(hasEffect(rErr.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'));

  const { state: recHf } = connectToReady(createInitialState({ handsfree: true }));
  const rHfErr = step(recHf, {
    type: 'MIC_ERROR',
    micToken: recHf.micToken,
    error: { name: 'NotAllowedError', message: 'denied' },
  });
  assert.equal(rHfErr.state.phase, PHASE.READY);
  assert.equal(rHfErr.state.handsfree, false);
  assert.ok(hasEffect(rHfErr.effects, 'release_wake_lock'));
  assert.equal(hasEffect(rHfErr.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'), false);
});

test('SERVER_ERROR fatal=false vs fatal=true', () => {
  const { state: readyState, connectionId } = connectToReady();
  const rRec = step(readyState, { type: 'PTT_START' });

  // Non-fatal error stops mic, clears bubbles, returns to READY, no orphan end_of_speech
  const rNonFatal = step(rRec.state, {
    type: 'SERVER_ERROR',
    connectionId,
    message: 'temporary issue',
    fatal: false,
  });
  assert.equal(rNonFatal.state.phase, PHASE.READY);
  assert.ok(hasEffect(rNonFatal.effects, 'release_mic'));
  assert.ok(hasEffect(rNonFatal.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rNonFatal.effects, 'reset_turn_bubbles'));
  assert.ok(hasEffect(rNonFatal.effects, 'show_error', (e) => e.message === 'temporary issue'));

  // Fatal error stops mic, releases wake lock, closes WS, and enters FAILED directly (no auto-reconnect)
  const rFatal = step(rNonFatal.state, {
    type: 'SERVER_ERROR',
    connectionId,
    message: 'fatal upstream',
    fatal: true,
  });
  assert.equal(rFatal.state.phase, PHASE.FAILED);
  assert.ok(hasEffect(rFatal.effects, 'release_wake_lock'));
  assert.ok(hasEffect(rFatal.effects, 'close_ws', (e) => e.connectionId === connectionId));
  assert.ok(hasEffect(rFatal.effects, 'show_error', (e) => e.message === 'fatal upstream'));
});

test('reconnect backoff schedule (1s, 2s, 4s, 8s, cap 15s + jitter) and give-up after 5 failures', () => {
  // Verify computeBackoffMs schedule and cap
  assert.equal(computeBackoffMs(1, () => 0.5), 1000);
  assert.equal(computeBackoffMs(2, () => 0.5), 2000);
  assert.equal(computeBackoffMs(3, () => 0.5), 4000);
  assert.equal(computeBackoffMs(4, () => 0.5), 8000);
  assert.equal(computeBackoffMs(5, () => 0.5), 15000);
  assert.equal(computeBackoffMs(8, () => 0.5), 15000);

  // Jitter bounds: +-20% around base (capped at 15s)
  assert.equal(computeBackoffMs(1, () => 0), 800);
  assert.equal(computeBackoffMs(1, () => 1), 1200);
  assert.equal(computeBackoffMs(5, () => 1), 15000);

  // Full 5-failure sequence
  let s = createInitialState();
  let r = step(s, { type: 'CONNECT', now: 1000 });
  const expectedDelays = [1000, 2000, 4000, 8000];

  for (let i = 0; i < MAX_RECONNECT_FAILURES - 1; i++) {
    const connId = r.state.connectionId;
    r = step(r.state, { type: 'WS_CLOSE', connectionId: connId, now: 1100 + i * 100 });
    assert.equal(r.state.phase, PHASE.CONNECTING);
    assert.equal(r.state.reconnectAttempt, i + 1);
    const sched = getEffect(r.effects, 'schedule_reconnect');
    assert.ok(sched, `attempt ${i + 1} should schedule reconnect`);
    assert.equal(sched.delayMs, expectedDelays[i]);

    // Timer fires
    r = step(r.state, { type: 'RECONNECT_TIMER', now: 2000 + i * 1000 });
    assert.equal(r.state.phase, PHASE.CONNECTING);
    assert.ok(hasEffect(r.effects, 'open_ws'));
  }

  // 5th consecutive failure -> give up, enter FAILED, no reconnect scheduled
  const finalClose = step(r.state, {
    type: 'WS_CLOSE',
    connectionId: r.state.connectionId,
    now: 9000,
  });
  assert.equal(finalClose.state.phase, PHASE.FAILED);
  assert.equal(finalClose.state.reconnectAttempt, MAX_RECONNECT_FAILURES);
  assert.equal(hasEffect(finalClose.effects, 'schedule_reconnect'), false);

  // Manual reconnect resets attempts and connects
  const manual = step(finalClose.state, { type: 'MANUAL_RECONNECT', now: 10000 });
  assert.equal(manual.state.phase, PHASE.CONNECTING);
  assert.equal(manual.state.reconnectAttempt, 0);
  assert.ok(hasEffect(manual.effects, 'open_ws'));
});

test('reconnect backoff resets after connection stays up 30s', () => {
  // Simulate 3 prior failures
  let r = step(createInitialState(), { type: 'CONNECT', now: 1000 });
  for (let i = 0; i < 3; i++) {
    r = step(r.state, { type: 'WS_CLOSE', connectionId: r.state.connectionId, now: 1050 + i * 100 });
    r = step(r.state, { type: 'RECONNECT_TIMER', now: 2000 + i * 1000 });
  }
  assert.equal(r.state.reconnectAttempt, 3);

  // Now connection succeeds and stays up >= 30s
  const connId = r.state.connectionId;
  r = step(r.state, { type: 'WS_OPEN', connectionId: connId, now: 5000 });
  r = step(r.state, { type: 'SERVER_READY', connectionId: connId, now: 5100 });
  assert.equal(r.state.reconnectAttempt, 3);

  // 30s stability timer fires
  r = step(r.state, { type: 'STABILITY_REACHED', connectionId: connId, now: 35100 });
  assert.equal(r.state.reconnectAttempt, 0);

  // Next close starts back at attempt 1 (1000ms)
  const rClose = step(r.state, { type: 'WS_CLOSE', connectionId: connId, now: 40000 });
  assert.equal(rClose.state.reconnectAttempt, 1);
  assert.equal(getEffect(rClose.effects, 'schedule_reconnect').delayMs, 1000);
});

test('offline and online transitions', () => {
  const { state: readyState, connectionId } = connectToReady(createInitialState({ handsfree: true }));

  const rOff = step(readyState, { type: 'OFFLINE', now: 5000 });
  assert.equal(rOff.state.phase, PHASE.OFFLINE);
  assert.equal(rOff.state.online, false);
  assert.ok(hasEffect(rOff.effects, 'release_mic'));
  assert.ok(hasEffect(rOff.effects, 'release_wake_lock'));
  assert.ok(hasEffect(rOff.effects, 'close_ws', (e) => e.connectionId === connectionId));

  // Stale WS_CLOSE from old connection while offline is ignored
  const rStaleClose = step(rOff.state, { type: 'WS_CLOSE', connectionId, now: 5010 });
  assert.equal(rStaleClose.state.phase, PHASE.OFFLINE);
  assert.equal(hasEffect(rStaleClose.effects, 'schedule_reconnect'), false);

  // Back online -> reconnects with attempt 0
  const rOn = step(rStaleClose.state, { type: 'ONLINE', now: 6000 });
  assert.equal(rOn.state.phase, PHASE.CONNECTING);
  assert.equal(rOn.state.online, true);
  assert.equal(rOn.state.reconnectAttempt, 0);
  assert.ok(hasEffect(rOn.effects, 'open_ws'));
});

test('visibilitychange stops mic and wake lock on hide, resumes handsfree on return', () => {
  const { state: recState } = connectToReady(createInitialState({ handsfree: true }));
  const rMic = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });

  const rHide = step(rMic.state, { type: 'VISIBILITY_CHANGE', hidden: true });
  assert.equal(rHide.state.hidden, true);
  assert.equal(rHide.state.phase, PHASE.READY);
  assert.equal(rHide.state.micActive, false);
  assert.ok(hasEffect(rHide.effects, 'release_mic'));
  assert.ok(hasEffect(rHide.effects, 'release_wake_lock'));

  const rShow = step(rHide.state, { type: 'VISIBILITY_CHANGE', hidden: false });
  assert.equal(rShow.state.hidden, false);
  assert.equal(rShow.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rShow.effects, 'acquire_mic'));
  assert.ok(hasEffect(rShow.effects, 'acquire_wake_lock'));
});

test('mode switch (TOGGLE_HANDSFREE / TOGGLE_VAD) uses new connectionId and ignores old WS_CLOSE', () => {
  const { state: readyState, connectionId: oldConnId } = connectToReady();

  const rToggle = step(readyState, { type: 'TOGGLE_HANDSFREE', now: 2000 });
  assert.equal(rToggle.state.handsfree, true);
  assert.equal(rToggle.state.phase, PHASE.CONNECTING);
  assert.notEqual(rToggle.state.connectionId, oldConnId);
  assert.ok(hasEffect(rToggle.effects, 'close_ws', (e) => e.connectionId === oldConnId));
  assert.ok(hasEffect(rToggle.effects, 'open_ws', (e) => e.connectionId === rToggle.state.connectionId));

  // Old socket closing must NOT trigger reconnect or increment reconnectAttempt
  const rOldClose = step(rToggle.state, { type: 'WS_CLOSE', connectionId: oldConnId, now: 2010 });
  assert.equal(rOldClose.state.reconnectAttempt, 0);
  assert.equal(rOldClose.state.phase, PHASE.CONNECTING);
  assert.equal(hasEffect(rOldClose.effects, 'schedule_reconnect'), false);
});

test('SEND_TEXT allowed in READY and handsfree RECORDING, rejected when disconnected or PTT RECORDING', () => {
  const sIdle = createInitialState();
  const rIdle = step(sIdle, { type: 'SEND_TEXT', text: 'hi' });
  assert.ok(hasEffect(rIdle.effects, 'show_error'));
  assert.equal(hasEffect(rIdle.effects, 'send_json'), false);

  const { state: readyPtt } = connectToReady();
  const rOk = step(readyPtt, { type: 'SEND_TEXT', text: 'hello' });
  assert.equal(rOk.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rOk.effects, 'send_json', (e) => e.payload.type === 'text' && e.payload.text === 'hello'));
  assert.ok(hasEffect(rOk.effects, 'add_user_bubble', (e) => e.text === 'hello'));

  const rRec = step(readyPtt, { type: 'PTT_START' });
  const rBlocked = step(rRec.state, { type: 'SEND_TEXT', text: 'nope' });
  assert.equal(hasEffect(rBlocked.effects, 'send_json'), false);

  const { state: recHf } = connectToReady(createInitialState({ handsfree: true }));
  const rHfText = step(recHf, { type: 'SEND_TEXT', text: 'handsfree text' });
  assert.equal(rHfText.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rHfText.effects, 'send_json', (e) => e.payload.type === 'text'));
});

test('PTT holding while receiving SERVER_AUDIO keeps activity open and PTT_END releases mic + sends end_of_speech', () => {
  const { state: readyState, connectionId } = connectToReady();
  let r = step(readyState, { type: 'PTT_START' });
  r = step(r.state, { type: 'MIC_ACQUIRED', micToken: r.state.micToken });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.equal(r.state.micActive, true);

  // Server sends audio & text while user is still holding PTT
  r = step(r.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(8) });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(r.effects, 'play_audio'));

  r = step(r.state, { type: 'SERVER_TEXT_CHUNK', connectionId, text: '嗯' });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(r.effects, 'append_ai_text'));

  // Releasing PTT MUST release mic and send end_of_speech
  const rEnd = step(r.state, { type: 'PTT_END' });
  assert.equal(rEnd.state.phase, PHASE.AI_SPEAKING);
  assert.equal(rEnd.state.micActive, false);
  assert.ok(hasEffect(rEnd.effects, 'release_mic'));
  assert.ok(hasEffect(rEnd.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'));
});

test('PTT holding while receiving SERVER_TURN_COMPLETE or SERVER_INTERRUPTED still closes activity on PTT_END', () => {
  const { state: readyState, connectionId } = connectToReady();
  let r = step(readyState, { type: 'PTT_START' });
  r = step(r.state, { type: 'MIC_ACQUIRED', micToken: r.state.micToken });

  r = step(r.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.equal(r.state.micActive, true);

  r = step(r.state, { type: 'SERVER_INTERRUPTED', connectionId });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.equal(r.state.micActive, true);

  const rEnd = step(r.state, { type: 'PTT_END' });
  assert.equal(rEnd.state.phase, PHASE.AI_SPEAKING);
  assert.equal(rEnd.state.micActive, false);
  assert.ok(hasEffect(rEnd.effects, 'release_mic'));
  assert.ok(hasEffect(rEnd.effects, 'send_json', (e) => e.payload.type === 'end_of_speech'));
});

test('fatal error enters FAILED immediately and ignores subsequent WS_CLOSE (no infinite reconnect loop)', () => {
  const { state: readyState, connectionId } = connectToReady(createInitialState({ handsfree: true }), 1000);
  let r = step(readyState, { type: 'MIC_ACQUIRED', micToken: readyState.micToken });

  // Server sends fatal:true error
  r = step(r.state, {
    type: 'SERVER_ERROR',
    connectionId,
    message: 'upstream exhausted',
    fatal: true,
    now: 40000,
  });
  assert.equal(r.state.phase, PHASE.FAILED);
  assert.ok(hasEffect(r.effects, 'cancel_reconnect_timer'));
  assert.ok(hasEffect(r.effects, 'cancel_stability_timer'));
  assert.ok(hasEffect(r.effects, 'release_mic'));
  assert.ok(hasEffect(r.effects, 'release_wake_lock'));
  assert.ok(hasEffect(r.effects, 'close_ws', (e) => e.connectionId === connectionId));
  assert.equal(hasEffect(r.effects, 'schedule_reconnect'), false);

  // Server closes socket right after -> must be ignored, stay FAILED, no reconnect!
  const rClose = step(r.state, { type: 'WS_CLOSE', connectionId, now: 40050 });
  assert.equal(rClose.state.phase, PHASE.FAILED);
  assert.equal(hasEffect(rClose.effects, 'schedule_reconnect'), false);

  // Only manual reconnect resumes connecting
  const rManual = step(rClose.state, { type: 'MANUAL_RECONNECT', now: 41000 });
  assert.equal(rManual.state.phase, PHASE.CONNECTING);
  assert.equal(rManual.state.reconnectAttempt, 0);
  assert.ok(hasEffect(rManual.effects, 'open_ws'));
});

test('session_reset resets 30s stability timer so repeated resets never zero reconnectAttempt', () => {
  // Start with 3 prior failures
  let r = step(createInitialState(), { type: 'CONNECT', now: 1000 });
  for (let i = 0; i < 3; i++) {
    r = step(r.state, { type: 'WS_CLOSE', connectionId: r.state.connectionId, now: 1050 + i * 100 });
    r = step(r.state, { type: 'RECONNECT_TIMER', now: 2000 + i * 1000 });
  }
  assert.equal(r.state.reconnectAttempt, 3);

  const connId = r.state.connectionId;
  r = step(r.state, { type: 'WS_OPEN', connectionId: connId, now: 5000 });
  r = step(r.state, { type: 'SERVER_READY', connectionId: connId, now: 5100 });
  assert.equal(r.state.connectedAt, 5100);

  // At t=25000 (before 30s), server sends session_reset -> must cancel stability timer and clear connectedAt
  r = step(r.state, { type: 'SERVER_SESSION_RESET', connectionId: connId, reason: 'upstream_failure', now: 25000 });
  assert.equal(r.state.connectedAt, null);
  assert.ok(hasEffect(r.effects, 'cancel_stability_timer'));

  // At t=26000, server sends ready again -> fresh connectedAt = 26000 and fresh stability timer
  r = step(r.state, { type: 'SERVER_READY', connectionId: connId, now: 26000 });
  assert.equal(r.state.connectedAt, 26000);
  assert.ok(hasEffect(r.effects, 'schedule_stability_reset', (e) => e.delayMs === STABILITY_RESET_MS));

  // At t=40000 (35s since first ready, but only 14s since post-reset ready), WS closes -> NOT stable!
  const rClose = step(r.state, { type: 'WS_CLOSE', connectionId: connId, now: 40000 });
  assert.equal(rClose.state.reconnectAttempt, 4);
  assert.equal(getEffect(rClose.effects, 'schedule_reconnect').delayMs, 8000);
});

test('handsfree non-fatal error keeps listening by re-acquiring mic and SERVER_TURN_COMPLETE ensures mic is acquired', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  let r = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });
  assert.equal(r.state.phase, PHASE.RECORDING);

  // Non-fatal error in handsfree: releases old mic and re-acquires so UI & mic stay in sync
  r = step(r.state, {
    type: 'SERVER_ERROR',
    connectionId,
    message: 'transient warning',
    fatal: false,
    now: 3000,
  });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(r.effects, 'show_error', (e) => e.message === 'transient warning'));
  assert.ok(hasEffect(r.effects, 'acquire_mic', (e) => e.micToken === r.state.micToken));
  assert.ok(hasEffect(r.effects, 'acquire_wake_lock'));
  assert.equal(r.state.micPending, true);

  // Even if handsfree somehow enters AI_SPEAKING without mic (e.g. after visibility hide/show race),
  // SERVER_TURN_COMPLETE entering RECORDING must ensure acquire_mic is emitted.
  const withoutMic = {
    ...r.state,
    phase: PHASE.AI_SPEAKING,
    micPending: false,
    micActive: false,
  };
  const rDone = step(withoutMic, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(rDone.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rDone.effects, 'acquire_mic', (e) => e.micToken === rDone.state.micToken));
  assert.ok(hasEffect(rDone.effects, 'acquire_wake_lock'));
});

test('wake lock is released on session_reset, hidden ready, and non-fatal error when leaving handsfree recording', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  let r = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });

  // session_reset -> RESETTING must release wake lock
  const rReset = step(r.state, { type: 'SERVER_SESSION_RESET', connectionId, reason: 'goaway' });
  assert.equal(rReset.state.phase, PHASE.RESETTING);
  assert.ok(hasEffect(rReset.effects, 'release_wake_lock'));

  // If page is hidden when SERVER_READY arrives in handsfree -> READY must release wake lock
  const hiddenResetting = { ...rReset.state, hidden: true };
  const rHiddenReady = step(hiddenResetting, { type: 'SERVER_READY', connectionId, now: 5000 });
  assert.equal(rHiddenReady.state.phase, PHASE.READY);
  assert.ok(hasEffect(rHiddenReady.effects, 'release_wake_lock'));

  // Non-fatal error while handsfree & hidden -> READY must release wake lock
  const rHiddenErr = step(rHiddenReady.state, {
    type: 'SERVER_ERROR',
    connectionId,
    message: 'warn',
    fatal: false,
  });
  assert.equal(rHiddenErr.state.phase, PHASE.READY);
  assert.ok(hasEffect(rHiddenErr.effects, 'release_wake_lock'));
});

test('fuzz: 300 fixed seeds preserve mic, streaming, fatal, wake lock, and end_of_speech invariants', () => {
  function mulberry32(seed) {
    let a = seed >>> 0;
    return () => {
      a = (a + 0x6d2b79f5) >>> 0;
      let t = Math.imul(a ^ (a >>> 15), 1 | a);
      t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
      return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
    };
  }

  for (let seed = 1; seed <= 300; seed++) {
    const rand = mulberry32(seed);
    let now = 1000;
    let state = createInitialState({ handsfree: rand() < 0.5 });

    // Simulated runtime resource model
    let heldMicTokens = new Set();
    let pendingMicTokens = [];
    let wakeLockHeld = false;
    let reconnectScheduled = false;
    let speakingWatchdogScheduled = false;
    let openPttEpoch = null;

    for (let stepIdx = 0; stepIdx < 120; stepIdx++) {
      now += Math.floor(rand() * 12000);

      // Build candidate event pool
      const roll = rand();
      let event;
      if (roll < 0.06) {
        event = { type: 'CONNECT', now };
      } else if (roll < 0.12) {
        event = { type: 'WS_OPEN', connectionId: state.connectionId, now };
      } else if (roll < 0.20) {
        event = { type: 'SERVER_READY', connectionId: state.connectionId, now };
      } else if (roll < 0.27) {
        event = { type: 'PTT_START', now };
      } else if (roll < 0.34) {
        event = { type: 'PTT_END', now };
      } else if (roll < 0.42 && pendingMicTokens.length > 0) {
        const idx = Math.floor(rand() * pendingMicTokens.length);
        const tok = pendingMicTokens.splice(idx, 1)[0];
        if (rand() < 0.85) {
          heldMicTokens.add(tok);
          event = { type: 'MIC_ACQUIRED', micToken: tok, now };
        } else {
          event = { type: 'MIC_ERROR', micToken: tok, error: { name: 'NotAllowedError', message: 'denied' }, now };
        }
      } else if (roll < 0.48) {
        event = {
          type: rand() < 0.5 ? 'SERVER_AUDIO' : 'SERVER_AUDIO_CHUNK',
          connectionId: state.connectionId,
          data: new ArrayBuffer(4),
          now,
        };
      } else if (roll < 0.54) {
        event = { type: 'SERVER_TEXT_CHUNK', connectionId: state.connectionId, text: 'hi', now };
      } else if (roll < 0.60) {
        event = { type: 'SERVER_TURN_COMPLETE', connectionId: state.connectionId, now };
      } else if (roll < 0.65) {
        event = { type: 'PLAYBACK_DRAINED', turnId: state.turnId, now };
      } else if (roll < 0.69) {
        event = { type: 'SPEAKING_WATCHDOG', turnId: state.turnId, now };
      } else if (roll < 0.73) {
        event = { type: 'SERVER_INTERRUPTED', connectionId: state.connectionId, now };
      } else if (roll < 0.78) {
        event = { type: 'SERVER_SESSION_RESET', connectionId: state.connectionId, reason: rand() < 0.5 ? 'goaway' : 'upstream_failure', now };
      } else if (roll < 0.82) {
        event = { type: 'SERVER_ERROR', connectionId: state.connectionId, message: 'err', fatal: rand() < 0.35, now };
      } else if (roll < 0.86) {
        event = { type: 'WS_CLOSE', connectionId: state.connectionId, now };
      } else if (roll < 0.89) {
        event = { type: 'RECONNECT_TIMER', now };
      } else if (roll < 0.91) {
        event = { type: 'MANUAL_RECONNECT', now };
      } else if (roll < 0.93) {
        event = { type: 'OFFLINE', now };
      } else if (roll < 0.95) {
        event = { type: 'ONLINE', now };
      } else if (roll < 0.97) {
        event = { type: 'VISIBILITY_CHANGE', hidden: !state.hidden, now };
      } else if (roll < 0.985) {
        event = { type: 'TOGGLE_HANDSFREE', now };
      } else {
        event = { type: 'TOGGLE_VAD', now };
      }

      const prevEpoch = state.sessionEpoch;
      const res = transition(state, event, { rng: rand });
      state = res.state;

      if (state.sessionEpoch !== prevEpoch) {
        openPttEpoch = null;
      }

      for (const eff of res.effects) {
        if (eff.type === 'acquire_mic') {
          pendingMicTokens.push(eff.micToken);
        } else if (eff.type === 'release_mic') {
          if (typeof eff.micToken === 'number') {
            heldMicTokens.delete(eff.micToken);
            pendingMicTokens = pendingMicTokens.filter((t) => t !== eff.micToken);
          } else {
            heldMicTokens.clear();
            pendingMicTokens = [];
          }
        } else if (eff.type === 'acquire_wake_lock') {
          wakeLockHeld = true;
        } else if (eff.type === 'release_wake_lock') {
          wakeLockHeld = false;
        } else if (eff.type === 'schedule_reconnect') {
          reconnectScheduled = true;
        } else if (eff.type === 'cancel_reconnect_timer' || eff.type === 'open_ws') {
          reconnectScheduled = false;
        } else if (eff.type === 'schedule_speaking_watchdog') {
          speakingWatchdogScheduled = true;
        } else if (eff.type === 'cancel_speaking_watchdog') {
          speakingWatchdogScheduled = false;
        } else if (eff.type === 'send_json') {
          if (eff.payload.type === 'start_of_speech') {
            openPttEpoch = state.sessionEpoch;
          } else if (eff.payload.type === 'end_of_speech') {
            assert.equal(
              openPttEpoch,
              state.sessionEpoch,
              `seed=${seed} step=${stepIdx}: orphan end_of_speech emitted`
            );
            openPttEpoch = null;
          }
        }
      }

      // Invariant 1: Mic only held in allowed phases
      const micAllowedPhase =
        state.phase === PHASE.RECORDING ||
        (state.handsfree && state.phase === PHASE.AI_SPEAKING && !state.hidden);
      if (state.micActive || state.micPending || heldMicTokens.size > 0) {
        assert.ok(
          micAllowedPhase,
          `seed=${seed} step=${stepIdx}: mic held in disallowed phase=${state.phase} handsfree=${state.handsfree} hidden=${state.hidden}`
        );
      }
      if (state.phase === PHASE.RECORDING) {
        assert.ok(
          state.micActive || state.micPending,
          `seed=${seed} step=${stepIdx}: in RECORDING without active or pending mic`
        );
      }

      // Invariant 2: Never two active mic tokens at once
      assert.ok(
        heldMicTokens.size <= 1,
        `seed=${seed} step=${stepIdx}: multiple mic tokens held simultaneously (${heldMicTokens.size})`
      );

      // Invariant 3: Never stream before ready or outside live phases
      if (
        state.phase === PHASE.IDLE ||
        state.phase === PHASE.CONNECTING ||
        state.phase === PHASE.READY ||
        state.phase === PHASE.RESETTING ||
        state.phase === PHASE.OFFLINE ||
        state.phase === PHASE.FAILED
      ) {
        assert.equal(
          canStreamAudio(state),
          false,
          `seed=${seed} step=${stepIdx}: canStreamAudio true in phase=${state.phase}`
        );
      }

      // Invariant 4: Fatal error always exits to FAILED without scheduled reconnect
      if (event.type === 'SERVER_ERROR' && event.fatal && event.connectionId === state.connectionId - 1) {
        assert.equal(state.phase, PHASE.FAILED, `seed=${seed} step=${stepIdx}: fatal error did not enter FAILED`);
        assert.equal(reconnectScheduled, false, `seed=${seed} step=${stepIdx}: reconnect scheduled after fatal`);
      }

      // Invariant 5: Wake lock only held in handsfree live phase
      if (wakeLockHeld) {
        assert.ok(
          state.handsfree && !state.hidden && (state.phase === PHASE.RECORDING || state.phase === PHASE.AI_SPEAKING),
          `seed=${seed} step=${stepIdx}: wake lock held outside handsfree live phase (phase=${state.phase}, handsfree=${state.handsfree}, hidden=${state.hidden})`
        );
      }

      // Invariant 6: Never permanently stuck in AI_SPEAKING
      if (state.phase === PHASE.AI_SPEAKING && state.turnCompletePending) {
        assert.equal(
          speakingWatchdogScheduled,
          true,
          `seed=${seed} step=${stepIdx}: AI_SPEAKING with turnCompletePending must have speaking watchdog scheduled`
        );
      }
      if (state.phase === PHASE.AI_SPEAKING) {
        const probe = transition(state, { type: 'SPEAKING_WATCHDOG', turnId: state.turnId, now: now + 5000 }, { rng: rand });
        assert.notEqual(
          probe.state.phase,
          PHASE.AI_SPEAKING,
          `seed=${seed} step=${stepIdx}: SPEAKING_WATCHDOG failed to exit AI_SPEAKING`
        );
      }
    }
  }
});

test('stuck-repro: late SERVER_TEXT_CHUNK after SERVER_TURN_COMPLETE stays in READY and appends to same AI bubble', () => {
  const { state: readyState, connectionId } = connectToReady();

  // SERVER_TEXT_CHUNK directly in READY must NOT enter AI_SPEAKING
  const rEarlyText = step(readyState, { type: 'SERVER_TEXT_CHUNK', connectionId, text: '字幕' });
  assert.equal(rEarlyText.state.phase, PHASE.READY);
  assert.ok(hasEffect(rEarlyText.effects, 'append_ai_text', (e) => e.text === '字幕'));

  // Exact stuck-repro sequence using SERVER_AUDIO_CHUNK
  let r = step(readyState, { type: 'SERVER_AUDIO_CHUNK', connectionId, data: new ArrayBuffer(4) });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);

  r = step(r.state, { type: 'SERVER_TEXT_CHUNK', connectionId, text: '收到！' });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);

  r = step(r.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);
  assert.equal(hasEffect(r.effects, 'clear_ai_bubble'), false);
  assert.equal(hasEffect(r.effects, 'reset_turn_bubbles'), false);

  r = step(r.state, { type: 'PLAYBACK_DRAINED', turnId: r.state.turnId });
  assert.equal(r.state.phase, PHASE.READY);
  assert.equal(hasEffect(r.effects, 'clear_ai_bubble'), false);

  // Late text chunk arrives after turn_complete + drained -> MUST stay READY and append to SAME bubble
  const rLate = step(r.state, { type: 'SERVER_TEXT_CHUNK', connectionId, text: '測試正常' });
  assert.equal(rLate.state.phase, PHASE.READY);
  assert.ok(hasEffect(rLate.effects, 'append_ai_text', (e) => e.text === '測試正常'));
  assert.equal(hasEffect(rLate.effects, 'clear_ai_bubble'), false);

  // Starting a brand new AI audio turn clears the previous completed AI bubble
  const rNextTurn = step(rLate.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(4) });
  assert.equal(rNextTurn.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(rNextTurn.effects, 'clear_ai_bubble'));
});

test('turn_complete while audio is playing stays in AI_SPEAKING until PLAYBACK_DRAINED returns to READY', () => {
  const { state: readyState, connectionId } = connectToReady();
  let r = step(readyState, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);

  r = step(r.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);
  assert.equal(r.state.turnCompletePending, true);
  assert.ok(hasEffect(r.effects, 'schedule_speaking_watchdog', (e) => e.graceMs === 1500 && e.turnId === r.state.turnId));

  // Stale PLAYBACK_DRAINED from wrong turnId is ignored
  const rStale = step(r.state, { type: 'PLAYBACK_DRAINED', turnId: r.state.turnId - 1 });
  assert.equal(rStale.state.phase, PHASE.AI_SPEAKING);

  // Matching PLAYBACK_DRAINED returns to READY and cancels watchdog
  const rDrained = step(r.state, { type: 'PLAYBACK_DRAINED', turnId: r.state.turnId });
  assert.equal(rDrained.state.phase, PHASE.READY);
  assert.equal(rDrained.state.turnCompletePending, false);
  assert.ok(hasEffect(rDrained.effects, 'cancel_speaking_watchdog'));
});

test('SPEAKING_WATCHDOG forces exit from AI_SPEAKING to READY if PLAYBACK_DRAINED never fires', () => {
  const { state: readyState, connectionId } = connectToReady();
  let r = step(readyState, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  r = step(r.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);

  // Stale watchdog ignored
  const rStale = step(r.state, { type: 'SPEAKING_WATCHDOG', turnId: r.state.turnId + 99 });
  assert.equal(rStale.state.phase, PHASE.AI_SPEAKING);

  // Matching watchdog exits AI_SPEAKING to READY
  const rWatch = step(r.state, { type: 'SPEAKING_WATCHDOG', turnId: r.state.turnId });
  assert.equal(rWatch.state.phase, PHASE.READY);
  assert.equal(rWatch.state.turnCompletePending, false);
  assert.ok(hasEffect(rWatch.effects, 'cancel_speaking_watchdog'));
});

test('handsfree: turn_complete waits for PLAYBACK_DRAINED or SPEAKING_WATCHDOG then returns to RECORDING, late text stays RECORDING', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  let r = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });
  assert.equal(r.state.phase, PHASE.RECORDING);

  // Audio starts AI_SPEAKING (mic remains active for barge-in)
  r = step(r.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);

  r = step(r.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);
  assert.ok(hasEffect(r.effects, 'schedule_speaking_watchdog'));

  // PLAYBACK_DRAINED returns to RECORDING with echo tail active
  r = step(r.state, { type: 'PLAYBACK_DRAINED', turnId: r.state.turnId });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.equal(r.state.echoTailActive, true);
  assert.equal(canStreamAudio(r.state), false);
  assert.ok(hasEffect(r.effects, 'schedule_echo_tail', (e) => e.delayMs === ECHO_TAIL_MS));

  // After ECHO_TAIL_DONE, audio streaming resumes
  r = step(r.state, { type: 'ECHO_TAIL_DONE', turnId: r.state.turnId, connectionId });
  assert.equal(r.state.echoTailActive, false);
  assert.equal(canStreamAudio(r.state), true);

  // Late text chunk in RECORDING stays in RECORDING
  const rLate = step(r.state, { type: 'SERVER_TEXT_CHUNK', connectionId, text: '補充' });
  assert.equal(rLate.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rLate.effects, 'append_ai_text', (e) => e.text === '補充'));

  // Second turn exiting via SPEAKING_WATCHDOG also returns to RECORDING
  let r2 = step(rLate.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  r2 = step(r2.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  r2 = step(r2.state, { type: 'SPEAKING_WATCHDOG', turnId: r2.state.turnId });
  assert.equal(r2.state.phase, PHASE.RECORDING);
});

test('micConstraints disables autoGainControl in handsfree and keeps it enabled in PTT', () => {
  const hf = micConstraints(true);
  assert.deepEqual(hf, {
    audio: {
      sampleRate: 16000,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: false,
    },
    video: false,
  });

  const ptt = micConstraints(false);
  assert.deepEqual(ptt, {
    audio: {
      sampleRate: 16000,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: true,
    },
    video: false,
  });
});

test('TOGGLE_HANDSFREE releases previous mic and acquires fresh mic with updated handsfree flag', () => {
  const { state: readyPtt } = connectToReady(createInitialState({ handsfree: false }));
  let r = step(readyPtt, { type: 'PTT_START' });
  assert.ok(hasEffect(r.effects, 'acquire_mic', (e) => e.handsfree === false));

  // Switch to handsfree: must release old mic, reconnect, then acquire fresh mic with handsfree=true
  r = step(r.state, { type: 'TOGGLE_HANDSFREE', now: 2000 });
  assert.ok(hasEffect(r.effects, 'release_mic'));
  const newConnId = r.state.connectionId;

  r = step(r.state, { type: 'WS_OPEN', connectionId: newConnId, now: 2050 });
  r = step(r.state, { type: 'SERVER_READY', connectionId: newConnId, now: 2100 });
  assert.ok(hasEffect(r.effects, 'acquire_mic', (e) => e.handsfree === true));
});

test('auth_failed fatal error triggers auth_relogin on first attempt and enters FAILED on second within 60s', () => {
  const { state: readyState, connectionId } = connectToReady(createInitialState(), 1000);

  // First auth_failed (no prior relogin) -> triggers auth_relogin, does NOT stay in FAILED
  const r1 = step(readyState, {
    type: 'SERVER_ERROR',
    connectionId,
    fatal: true,
    code: 'auth_failed',
    message: '身份驗證失敗',
    lastReloginAtMs: null,
    now: 100_000,
  });
  assert.notEqual(r1.state.phase, PHASE.FAILED);
  assert.ok(hasEffect(r1.effects, 'auth_relogin'));
  assert.ok(hasEffect(r1.effects, 'close_ws', (e) => e.connectionId === connectionId));
  assert.equal(hasEffect(r1.effects, 'schedule_reconnect'), false);

  // Second auth_failed within 60s -> enters FAILED with expired message, no auth_relogin
  const { state: readyState2, connectionId: connId2 } = connectToReady(createInitialState(), 110_000);
  const r2 = step(readyState2, {
    type: 'SERVER_ERROR',
    connectionId: connId2,
    fatal: true,
    code: 'auth_failed',
    message: '身份驗證失敗',
    lastReloginAtMs: 100_000,
    now: 120_000,
  });
  assert.equal(r2.state.phase, PHASE.FAILED);
  assert.equal(hasEffect(r2.effects, 'auth_relogin'), false);
  assert.ok(hasEffect(r2.effects, 'show_error', (e) => e.message === '登入已過期，請關閉後重新開啟'));
});

test('AUTH_EXPIRED enters FAILED and displays expired message', () => {
  const { state: readyState, connectionId } = connectToReady();
  const r = step(readyState, {
    type: 'AUTH_EXPIRED',
    message: '登入已過期，請關閉後重新開啟',
  });
  assert.equal(r.state.phase, PHASE.FAILED);
  assert.ok(hasEffect(r.effects, 'close_ws', (e) => e.connectionId === connectionId));
  assert.ok(hasEffect(r.effects, 'show_error', (e) => e.message === '登入已過期，請關閉後重新開啟'));
  assert.equal(hasEffect(r.effects, 'schedule_reconnect'), false);
});

test('handsfree echo gate: stale ECHO_TAIL_DONE is ignored, tap-to-interrupt resumes immediately without echo tail, PTT unaffected', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  let r = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });
  r = step(r.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  assert.equal(canStreamAudio(r.state), false);

  r = step(r.state, { type: 'SERVER_TURN_COMPLETE', connectionId });
  r = step(r.state, { type: 'SPEAKING_WATCHDOG', turnId: r.state.turnId });
  assert.equal(r.state.phase, PHASE.RECORDING);
  assert.equal(r.state.echoTailActive, true);
  assert.equal(canStreamAudio(r.state), false);

  // Stale turnId ignored
  const rStaleTurn = step(r.state, {
    type: 'ECHO_TAIL_DONE',
    turnId: r.state.turnId - 1,
    connectionId,
  });
  assert.equal(rStaleTurn.state.echoTailActive, true);
  assert.equal(canStreamAudio(rStaleTurn.state), false);

  // Stale connectionId ignored
  const rStaleConn = step(r.state, {
    type: 'ECHO_TAIL_DONE',
    turnId: r.state.turnId,
    connectionId: connectionId + 1,
  });
  assert.equal(rStaleConn.state.echoTailActive, true);
  assert.equal(canStreamAudio(rStaleConn.state), false);

  // Matching ECHO_TAIL_DONE lifts the gate
  r = step(r.state, { type: 'ECHO_TAIL_DONE', turnId: r.state.turnId, connectionId });
  assert.equal(r.state.echoTailActive, false);
  assert.equal(canStreamAudio(r.state), true);

  // Tap-to-interrupt during AI_SPEAKING in handsfree resumes immediately WITHOUT echo tail
  r = step(r.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  assert.equal(r.state.phase, PHASE.AI_SPEAKING);
  assert.equal(canStreamAudio(r.state), false);

  const rTapInt = step(r.state, { type: 'PTT_START' });
  assert.equal(rTapInt.state.phase, PHASE.RECORDING);
  assert.equal(rTapInt.state.echoTailActive, false);
  assert.equal(canStreamAudio(rTapInt.state), true);
  assert.ok(hasEffect(rTapInt.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rTapInt.effects, 'send_json', (e) => e.payload.type === 'interrupt'));
  assert.equal(hasEffect(rTapInt.effects, 'schedule_echo_tail'), false);

  // Session reset clears echoTailActive
  let rTail = step(rTapInt.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(16) });
  rTail = step(rTail.state, { type: 'SERVER_INTERRUPTED', connectionId });
  assert.equal(rTail.state.echoTailActive, true);
  const rReset = step(rTail.state, { type: 'SERVER_SESSION_RESET', connectionId, reason: 'goaway' });
  assert.equal(rReset.state.echoTailActive, false);
  assert.ok(hasEffect(rReset.effects, 'cancel_echo_tail_timer'));

  // PTT RECORDING is unaffected
  const { state: readyPtt } = connectToReady(createInitialState({ handsfree: false }));
  let p = step(readyPtt, { type: 'PTT_START' });
  p = step(p.state, { type: 'MIC_ACQUIRED', micToken: p.state.micToken });
  assert.equal(p.state.phase, PHASE.RECORDING);
  assert.equal(canStreamAudio(p.state), true);
});
