import test from 'node:test';
import assert from 'node:assert/strict';

import {
  PHASE,
  MAX_RECONNECT_FAILURES,
  STABILITY_RESET_MS,
  computeBackoffMs,
  createInitialState,
  canStreamAudio,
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
  assert.equal(rDone.state.phase, PHASE.READY);
  assert.ok(hasEffect(rDone.effects, 'reset_turn_bubbles'));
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

test('handsfree barge-in: mic stays streamable during AI_SPEAKING and returns to RECORDING on interrupted', () => {
  const { state: recState, connectionId } = connectToReady(createInitialState({ handsfree: true }));
  const rMic = step(recState, { type: 'MIC_ACQUIRED', micToken: recState.micToken });
  assert.equal(canStreamAudio(rMic.state), true);

  const rAudio = step(rMic.state, { type: 'SERVER_AUDIO', connectionId, data: new ArrayBuffer(8) });
  assert.equal(rAudio.state.phase, PHASE.AI_SPEAKING);
  assert.equal(canStreamAudio(rAudio.state), true);

  const rInt = step(rAudio.state, { type: 'SERVER_INTERRUPTED', connectionId });
  assert.equal(rInt.state.phase, PHASE.RECORDING);
  assert.ok(hasEffect(rInt.effects, 'interrupt_playback'));
  assert.ok(hasEffect(rInt.effects, 'clear_ai_bubble'));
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

  // Fatal error stops mic, releases wake lock, waits for close -> bounded reconnect
  const rFatal = step(rNonFatal.state, {
    type: 'SERVER_ERROR',
    connectionId,
    message: 'fatal upstream',
    fatal: true,
  });
  assert.equal(rFatal.state.phase, PHASE.RESETTING);
  assert.ok(hasEffect(rFatal.effects, 'release_wake_lock'));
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
