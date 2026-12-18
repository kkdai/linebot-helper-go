import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

import {
  BOOT_STATUS,
  GEO_OPTIONS,
  GEO_GUARD_TIMEOUT_MS,
  LIFF_TIMEOUT_MS,
  TOKEN_REFRESH_MARGIN_MS,
  RELOGIN_COOLDOWN_MS,
  AUTH_EXPIRED_MESSAGE,
  buildBootErrorPayload,
  reportBootError,
  getLocationWithTimeout,
  tokenNeedsRefresh,
  decideAuthRecovery,
  executeAuthRecovery,
  newVoiceSessionId,
  runBoot,
} from './boot.js';

function createFakeTimers() {
  let now = 0;
  let nextId = 1;
  const tasks = new Map();

  const setTimeoutFn = (fn, delay) => {
    const id = nextId++;
    tasks.set(id, { id, fn, runAt: now + delay });
    return id;
  };
  const clearTimeoutFn = (id) => {
    tasks.delete(id);
  };
  const flushMicrotasks = async () => {
    for (let i = 0; i < 6; i++) {
      await Promise.resolve();
    }
  };
  const advanceBy = async (ms) => {
    await flushMicrotasks();
    const target = now + ms;
    while (true) {
      let next = null;
      for (const task of tasks.values()) {
        if (task.runAt <= target && (!next || task.runAt < next.runAt)) {
          next = task;
        }
      }
      if (!next) break;
      tasks.delete(next.id);
      now = next.runAt;
      next.fn();
      await flushMicrotasks();
    }
    now = target;
  };

  return {
    setTimeout: setTimeoutFn,
    clearTimeout: clearTimeoutFn,
    advanceBy,
    pendingCount: () => tasks.size,
  };
}

test('runBoot updates status text at every step and calls onConnect on happy path', async () => {
  const timers = createFakeTimers();
  const statuses = [];
  const errors = [];
  const reported = [];
  let connected = null;
  let capturedGeoOpts = null;

  const liff = {
    init: async () => {},
    isLoggedIn: () => true,
    getProfile: async () => ({ userId: 'U123' }),
  };
  const geolocation = {
    getCurrentPosition: (ok, _err, opts) => {
      capturedGeoOpts = opts;
      ok({ coords: { latitude: 25.033, longitude: 121.565 } });
    },
  };

  await runBoot({
    liff,
    liffId: 'test-liff',
    geolocation,
    setStatus: (s) => statuses.push(s),
    showError: (m) => errors.push(m),
    reportError: (stage, err) => reported.push({ stage, err }),
    onConnect: (info) => { connected = info; },
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
  });

  assert.deepEqual(statuses, [
    BOOT_STATUS.INIT_LIFF,
    BOOT_STATUS.GET_PROFILE,
    BOOT_STATUS.GET_LOCATION,
    BOOT_STATUS.CONNECTING,
  ]);
  assert.deepEqual(capturedGeoOpts, GEO_OPTIONS);
  assert.deepEqual(connected, { userId: 'U123', lat: 25.033, lng: 121.565 });
  assert.equal(errors.length, 0);
  assert.equal(reported.length, 0);
  assert.equal(timers.pendingCount(), 0);
});

test('runBoot still connects after 5.5s guard timeout when geolocation never responds', async () => {
  const timers = createFakeTimers();
  const statuses = [];
  const errors = [];
  let connected = null;
  let capturedGeoOpts = null;

  const liff = {
    init: async () => {},
    isLoggedIn: () => true,
    getProfile: async () => ({ userId: 'U456' }),
  };
  // Never calls success or error callback
  const geolocation = {
    getCurrentPosition: (_ok, _err, opts) => {
      capturedGeoOpts = opts;
    },
  };

  const bootPromise = runBoot({
    liff,
    liffId: 'test-liff',
    geolocation,
    setStatus: (s) => statuses.push(s),
    showError: (m) => errors.push(m),
    reportError: () => {},
    onConnect: (info) => { connected = info; },
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
  });

  // Flush microtasks through init and getProfile into getLocation
  await timers.advanceBy(0);
  assert.equal(connected, null);
  assert.deepEqual(capturedGeoOpts, {
    timeout: 5000,
    maximumAge: 600000,
    enableHighAccuracy: false,
  });
  assert.equal(statuses[statuses.length - 1], BOOT_STATUS.GET_LOCATION);

  // Advance to 5.4s: still waiting
  await timers.advanceBy(5400);
  assert.equal(connected, null);

  // Advance past 5.5s guard timeout: resolves {} and proceeds to CONNECT
  await timers.advanceBy(GEO_GUARD_TIMEOUT_MS - 5400);
  await bootPromise;

  assert.deepEqual(connected, { userId: 'U456', lat: null, lng: null });
  assert.equal(statuses[statuses.length - 1], BOOT_STATUS.CONNECTING);
  assert.equal(errors.length, 0);
  assert.equal(timers.pendingCount(), 0);
});

test('runBoot reports error and calls showError when liff.init times out after 15s', async () => {
  const timers = createFakeTimers();
  const statuses = [];
  const errors = [];
  const reported = [];
  let connectCalled = false;

  const liff = {
    init: () => new Promise(() => {}), // hangs forever
    isLoggedIn: () => true,
    getProfile: async () => ({ userId: 'U789' }),
  };

  const bootPromise = runBoot({
    liff,
    liffId: 'test-liff',
    geolocation: null,
    setStatus: (s) => statuses.push(s),
    showError: (m) => errors.push(m),
    reportError: (stage, err) => reported.push({ stage, err }),
    onConnect: () => { connectCalled = true; },
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
  });

  await timers.advanceBy(0);
  assert.equal(statuses[0], BOOT_STATUS.INIT_LIFF);

  await timers.advanceBy(LIFF_TIMEOUT_MS);
  await bootPromise;

  assert.equal(connectCalled, false);
  assert.equal(reported.length, 1);
  assert.equal(reported[0].stage, 'liff.init');
  assert.match(reported[0].err.message, /timeout|逾時/i);
  assert.equal(errors.length, 1);
  assert.match(errors[0], /初始化失敗/);
});

test('runBoot reports error and calls showError when liff.getProfile times out after 15s', async () => {
  const timers = createFakeTimers();
  const errors = [];
  const reported = [];
  let connectCalled = false;

  const liff = {
    init: async () => {},
    isLoggedIn: () => true,
    getProfile: () => new Promise(() => {}), // hangs forever
  };

  const bootPromise = runBoot({
    liff,
    liffId: 'test-liff',
    geolocation: null,
    setStatus: () => {},
    showError: (m) => errors.push(m),
    reportError: (stage, err) => reported.push({ stage, err }),
    onConnect: () => { connectCalled = true; },
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
  });

  await timers.advanceBy(LIFF_TIMEOUT_MS);
  await bootPromise;

  assert.equal(connectCalled, false);
  assert.equal(reported.length, 1);
  assert.equal(reported[0].stage, 'liff.getProfile');
  assert.equal(errors.length, 1);
});

test('runBoot redirects to liff.login when not logged in', async () => {
  const timers = createFakeTimers();
  let loginCalled = false;
  let profileCalled = false;
  let connectCalled = false;

  const liff = {
    init: async () => {},
    isLoggedIn: () => false,
    login: () => { loginCalled = true; },
    getProfile: async () => { profileCalled = true; return { userId: 'U0' }; },
  };

  await runBoot({
    liff,
    liffId: 'test-liff',
    geolocation: null,
    setStatus: () => {},
    showError: () => {},
    reportError: () => {},
    onConnect: () => { connectCalled = true; },
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
  });

  assert.equal(loginCalled, true);
  assert.equal(profileCalled, false);
  assert.equal(connectCalled, false);
});

test('getLocationWithTimeout resolves {} immediately when geolocation missing or errors', async () => {
  const timers = createFakeTimers();
  const res1 = await getLocationWithTimeout(null, timers);
  assert.deepEqual(res1, {});

  const res2 = await getLocationWithTimeout(
    { getCurrentPosition: (_ok, err) => err(new Error('denied')) },
    timers
  );
  assert.deepEqual(res2, {});
  assert.equal(timers.pendingCount(), 0);
});

test('buildBootErrorPayload clips message to 300 chars and strips newlines', () => {
  const longMsg = 'line1\nline2\r\n' + 'x'.repeat(400);
  const payload = buildBootErrorPayload('liff.init', { name: 'TimeoutError', message: longMsg }, 'TestUA/1.0\nExtra');
  assert.equal(payload.where, 'boot');
  assert.equal(payload.stage, 'liff.init');
  assert.equal(payload.name, 'TimeoutError');
  assert.equal(payload.message.length, 300);
  assert.equal(/[\r\n]/.test(payload.message), false);
  assert.equal(/[\r\n]/.test(payload.ua), false);
});

test('reportBootError uses sendBeacon when available and falls back to fetch keepalive', async () => {
  let beaconCall = null;
  let fetchCalled = false;

  reportBootError('liff.init', new Error('boom'), {
    ua: 'UA/1',
    sendBeacon: (url, data) => {
      beaconCall = { url, data };
      return true;
    },
    fetch: () => {
      fetchCalled = true;
      return Promise.resolve();
    },
  });

  assert.ok(beaconCall);
  assert.equal(beaconCall.url, '/liff/client-error');
  assert.equal(fetchCalled, false);
  const beaconText = await beaconCall.data.text();
  const parsedBeacon = JSON.parse(beaconText);
  assert.equal(parsedBeacon.where, 'boot');
  assert.equal(parsedBeacon.stage, 'liff.init');
  assert.equal(parsedBeacon.message, 'boom');
  assert.equal(parsedBeacon.ua, 'UA/1');

  // Fallback to fetch keepalive when sendBeacon is unavailable
  let fetchCall = null;
  reportBootError('window.error', { name: 'TypeError', message: 'bad' }, {
    ua: 'UA/2',
    sendBeacon: null,
    fetch: (url, opts) => {
      fetchCall = { url, opts };
      return Promise.resolve();
    },
  });

  assert.ok(fetchCall);
  assert.equal(fetchCall.url, '/liff/client-error');
  assert.equal(fetchCall.opts.method, 'POST');
  assert.equal(fetchCall.opts.keepalive, true);
  assert.equal(fetchCall.opts.headers['Content-Type'], 'application/json');
  const parsedFetch = JSON.parse(fetchCall.opts.body);
  assert.equal(parsedFetch.where, 'boot');
  assert.equal(parsedFetch.stage, 'window.error');
  assert.equal(parsedFetch.name, 'TypeError');
  assert.equal(parsedFetch.message, 'bad');
});

test('tokenNeedsRefresh detects expired, expiring within 60s, valid, and null decoded token', () => {
  const nowMs = 1_700_000_000_000;
  const nowSec = Math.floor(nowMs / 1000);

  // Already expired
  assert.equal(tokenNeedsRefresh({ exp: nowSec - 10 }, nowMs), true);
  // Expiring within 60s (30s left and exact 60s boundary)
  assert.equal(tokenNeedsRefresh({ exp: nowSec + 30 }, nowMs), true);
  assert.equal(tokenNeedsRefresh({ exp: nowSec + Math.floor(TOKEN_REFRESH_MARGIN_MS / 1000) }, nowMs), true);
  // Still valid (> 60s left)
  assert.equal(tokenNeedsRefresh({ exp: nowSec + 61 }, nowMs), false);
  assert.equal(tokenNeedsRefresh({ exp: nowSec + 600 }, nowMs), false);
  // getDecodedIDToken() returns null or missing exp
  assert.equal(tokenNeedsRefresh(null, nowMs), true);
  assert.equal(tokenNeedsRefresh(undefined, nowMs), true);
  assert.equal(tokenNeedsRefresh({}, nowMs), true);
});

test('decideAuthRecovery allows relogin once per 60s and fails on second attempt within 60s', () => {
  const nowMs = 1_700_000_000_000;

  assert.deepEqual(decideAuthRecovery(null, nowMs), { action: 'relogin' });
  assert.deepEqual(decideAuthRecovery(nowMs - RELOGIN_COOLDOWN_MS - 1, nowMs), { action: 'relogin' });
  assert.deepEqual(decideAuthRecovery(nowMs - RELOGIN_COOLDOWN_MS, nowMs), { action: 'relogin' });

  const blocked = decideAuthRecovery(nowMs - 30_000, nowMs);
  assert.deepEqual(blocked, { action: 'fail', message: AUTH_EXPIRED_MESSAGE });
});

test('executeAuthRecovery in LIFF client (isInClient=true) calls logout + reload without login, fails on second within 60s', () => {
  const store = new Map();
  const storage = {
    getItem: (k) => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => store.set(k, String(v)),
  };
  const calls = [];
  const liff = {
    isInClient: () => true,
    logout: () => calls.push('logout'),
    login: (opts) => calls.push({ login: opts }),
  };
  const failedMessages = [];

  const t1 = 1_700_000_000_000;
  const r1 = executeAuthRecovery({
    liff,
    storage,
    href: 'https://example.com/liff/',
    reload: () => calls.push('reload'),
    nowMs: t1,
    onFail: (m) => failedMessages.push(m),
  });
  assert.equal(r1, 'relogin');
  assert.deepEqual(calls, ['logout', 'reload']);
  assert.equal(failedMessages.length, 0);

  // Second attempt 20s later -> blocked, calls onFail, does not logout/reload/login
  const r2 = executeAuthRecovery({
    liff,
    storage,
    href: 'https://example.com/liff/',
    reload: () => calls.push('reload'),
    nowMs: t1 + 20_000,
    onFail: (m) => failedMessages.push(m),
  });
  assert.equal(r2, 'fail');
  assert.equal(calls.length, 2);
  assert.deepEqual(failedMessages, [AUTH_EXPIRED_MESSAGE]);
});

test('executeAuthRecovery in external browser (isInClient=false) calls logout + login without reload, fails on second within 60s', () => {
  const store = new Map();
  const storage = {
    getItem: (k) => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => store.set(k, String(v)),
  };
  const calls = [];
  const liff = {
    isInClient: () => false,
    logout: () => calls.push('logout'),
    login: (opts) => calls.push({ login: opts }),
  };
  const failedMessages = [];

  const t1 = 1_700_000_000_000;
  const r1 = executeAuthRecovery({
    liff,
    storage,
    href: 'https://example.com/liff/',
    reload: () => calls.push('reload'),
    nowMs: t1,
    onFail: (m) => failedMessages.push(m),
  });
  assert.equal(r1, 'relogin');
  assert.deepEqual(calls, ['logout', { login: { redirectUri: 'https://example.com/liff/' } }]);
  assert.equal(failedMessages.length, 0);

  // Second attempt 20s later -> blocked, calls onFail, does not call logout/login again
  const r2 = executeAuthRecovery({
    liff,
    storage,
    href: 'https://example.com/liff/',
    reload: () => calls.push('reload'),
    nowMs: t1 + 20_000,
    onFail: (m) => failedMessages.push(m),
  });
  assert.equal(r2, 'fail');
  assert.equal(calls.length, 2);
  assert.deepEqual(failedMessages, [AUTH_EXPIRED_MESSAGE]);
});

test('newVoiceSessionId generates unique random IDs matching [0-9a-f-]+ and never LINE user ID format', () => {
  const seen = new Set();
  for (let i = 0; i < 20; i++) {
    const id = newVoiceSessionId();
    assert.equal(typeof id, 'string');
    assert.match(id, /^[0-9a-f-]+$/);
    assert.ok(id.length >= 32, `expected length >= 32, got ${id.length}`);
    assert.doesNotMatch(id, /^U[0-9a-f]{32}$/);
    assert.equal(seen.has(id), false, `duplicate session id: ${id}`);
    seen.add(id);
  }
});

test('newVoiceSessionId falls back to crypto.getRandomValues when randomUUID is absent', () => {
  let calledWithLen = 0;
  const fakeCrypto = {
    getRandomValues(buf) {
      calledWithLen = buf.length;
      for (let i = 0; i < buf.length; i++) {
        buf[i] = i;
      }
      return buf;
    },
  };
  const id = newVoiceSessionId(fakeCrypto);
  assert.equal(calledWithLen, 16);
  assert.equal(id, '000102030405060708090a0b0c0d0e0f');
  assert.match(id, /^[0-9a-f-]+$/);
  assert.doesNotMatch(id, /^U[0-9a-f]{32}$/);
});

test('static guardrail: voice.js WebSocket /ws/voice/ URL must not contain userId', () => {
  const voiceSrc = readFileSync(new URL('./voice.js', import.meta.url), 'utf8');
  const wsLines = voiceSrc
    .split(/\r?\n/)
    .filter((line) => line.includes('/ws/voice/'));
  assert.ok(wsLines.length > 0, 'expected voice.js to construct a /ws/voice/ URL');
  for (const line of wsLines) {
    assert.doesNotMatch(
      line,
      /user[_-]?id/i,
      `WebSocket URL must not include userId (leaks into request logs): ${line.trim()}`
    );
  }
});
