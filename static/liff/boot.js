// Pure, dependency-injectable LIFF boot sequence and pre-WS HTTP error reporter.
// No direct DOM access; all side effects go through injected callbacks.

export const BOOT_STATUS = Object.freeze({
  INIT_LIFF: '初始化 LIFF…',
  GET_PROFILE: '取得使用者資料…',
  GET_LOCATION: '取得位置（最多 5 秒）…',
  CONNECTING: '連線中…',
  FAILED: '初始化失敗',
});

export const LIFF_TIMEOUT_MS = 15000;
export const GEO_TIMEOUT_MS = 5000;
export const GEO_GUARD_TIMEOUT_MS = 5500;
export const BOOT_ERROR_ENDPOINT = '/liff/client-error';

export const GEO_OPTIONS = Object.freeze({
  timeout: GEO_TIMEOUT_MS,
  maximumAge: 600000,
  enableHighAccuracy: false,
});

function sanitizeField(val, maxLen) {
  return String(val || '').replace(/[\r\n]+/g, ' ').slice(0, maxLen);
}

/**
 * Build the JSON payload for POST /liff/client-error.
 * Contract: { where: 'boot', stage, name, message, ua } with message clipped to 300 chars.
 */
export function buildBootErrorPayload(stage, err, ua) {
  const name = err && err.name ? err.name : 'Error';
  const message = err && err.message ? err.message : String(err || '');
  const resolvedUa =
    typeof ua === 'string'
      ? ua
      : typeof navigator !== 'undefined' && navigator.userAgent
        ? navigator.userAgent
        : '';
  return {
    where: 'boot',
    stage: sanitizeField(stage, 64),
    name: sanitizeField(name, 64),
    message: sanitizeField(message, 300),
    ua: sanitizeField(resolvedUa, 256),
  };
}

/**
 * Report a pre-WebSocket (boot / global) error via HTTP POST /liff/client-error.
 * Prefers navigator.sendBeacon, falling back to fetch(..., { keepalive: true }).
 */
export function reportBootError(stage, err, deps = {}) {
  const endpoint = deps.endpoint || BOOT_ERROR_ENDPOINT;
  const payload = buildBootErrorPayload(stage, err, deps.ua);
  const body = JSON.stringify(payload);

  const sendBeaconFn =
    'sendBeacon' in deps
      ? deps.sendBeacon
      : typeof navigator !== 'undefined' && typeof navigator.sendBeacon === 'function'
        ? navigator.sendBeacon.bind(navigator)
        : null;

  if (typeof sendBeaconFn === 'function') {
    try {
      const blob = new Blob([body], { type: 'application/json' });
      if (sendBeaconFn(endpoint, blob)) {
        return;
      }
    } catch {
      // Fall through to fetch keepalive.
    }
  }

  const fetchFn =
    'fetch' in deps
      ? deps.fetch
      : typeof fetch === 'function'
        ? fetch
        : null;

  if (typeof fetchFn === 'function') {
    try {
      const p = fetchFn(endpoint, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body,
        keepalive: true,
      });
      if (p && typeof p.catch === 'function') {
        p.catch(() => {});
      }
    } catch {
      // Ignore reporting errors.
    }
  }
}

/**
 * Wrap a promise with a timeout that rejects with a TimeoutError after timeoutMs.
 */
export function withTimeout(promise, timeoutMs, label, timers = {}) {
  const setTimeoutFn = timers.setTimeout || globalThis.setTimeout;
  const clearTimeoutFn = timers.clearTimeout || globalThis.clearTimeout;

  return new Promise((resolve, reject) => {
    let settled = false;
    const timer = setTimeoutFn(() => {
      if (settled) return;
      settled = true;
      const err = new Error(`${label} timeout after ${timeoutMs}ms`);
      err.name = 'TimeoutError';
      reject(err);
    }, timeoutMs);

    Promise.resolve(promise).then(
      (val) => {
        if (settled) return;
        settled = true;
        clearTimeoutFn(timer);
        resolve(val);
      },
      (err) => {
        if (settled) return;
        settled = true;
        clearTimeoutFn(timer);
        reject(err);
      }
    );
  });
}

/**
 * Request optional user geolocation with a 5s Geolocation timeout and a 5.5s
 * outer guard timer. Always resolves ({ lat, lng } or {}); never rejects.
 */
export function getLocationWithTimeout(geolocation, timers = {}) {
  const setTimeoutFn = timers.setTimeout || globalThis.setTimeout;
  const clearTimeoutFn = timers.clearTimeout || globalThis.clearTimeout;

  return new Promise((resolve) => {
    if (!geolocation || typeof geolocation.getCurrentPosition !== 'function') {
      resolve({});
      return;
    }

    let settled = false;
    const finish = (result) => {
      if (settled) return;
      settled = true;
      clearTimeoutFn(guardTimer);
      resolve(result);
    };

    const guardTimer = setTimeoutFn(() => {
      finish({});
    }, GEO_GUARD_TIMEOUT_MS);

    try {
      geolocation.getCurrentPosition(
        (pos) => {
          if (pos && pos.coords) {
            finish({ lat: pos.coords.latitude, lng: pos.coords.longitude });
          } else {
            finish({});
          }
        },
        () => finish({}),
        GEO_OPTIONS
      );
    } catch {
      finish({});
    }
  });
}

/**
 * Run the LIFF boot sequence with step-by-step status updates and bounded timeouts.
 */
export async function runBoot({
  liff,
  liffId,
  geolocation = null,
  setStatus = () => {},
  showError = () => {},
  reportError = (stage, err) => reportBootError(stage, err),
  onConnect = () => {},
  setTimeout: setTimeoutFn = globalThis.setTimeout,
  clearTimeout: clearTimeoutFn = globalThis.clearTimeout,
}) {
  const timers = { setTimeout: setTimeoutFn, clearTimeout: clearTimeoutFn };
  let stage = 'liff.init';

  try {
    setStatus(BOOT_STATUS.INIT_LIFF);
    if (!liff || typeof liff.init !== 'function') {
      throw new Error('LIFF SDK unavailable');
    }
    await withTimeout(liff.init({ liffId }), LIFF_TIMEOUT_MS, 'liff.init', timers);

    if (!liff.isLoggedIn()) {
      liff.login();
      return;
    }

    stage = 'liff.getProfile';
    setStatus(BOOT_STATUS.GET_PROFILE);
    const profile = await withTimeout(liff.getProfile(), LIFF_TIMEOUT_MS, 'liff.getProfile', timers);
    const userId = profile && profile.userId ? profile.userId : '';

    stage = 'geolocation';
    setStatus(BOOT_STATUS.GET_LOCATION);
    const loc = await getLocationWithTimeout(geolocation, timers);
    const lat = typeof loc.lat === 'number' ? loc.lat : null;
    const lng = typeof loc.lng === 'number' ? loc.lng : null;

    stage = 'connect';
    setStatus(BOOT_STATUS.CONNECTING);
    onConnect({ userId, lat, lng });
  } catch (err) {
    setStatus(BOOT_STATUS.FAILED);
    reportError(stage, err);
    const msg = err && err.message ? err.message : String(err || 'unknown error');
    showError('初始化失敗：' + msg);
  }
}
