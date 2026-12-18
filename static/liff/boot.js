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
export const TOKEN_REFRESH_MARGIN_MS = 60000;
export const RELOGIN_COOLDOWN_MS = 60000;
export const RELOGIN_STORAGE_KEY = 'liff_relogin_at';
export const AUTH_EXPIRED_MESSAGE = '登入已過期，請關閉後重新開啟';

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
 * Return true if the decoded LIFF ID token is missing, invalid, expired,
 * or expiring within TOKEN_REFRESH_MARGIN_MS (60 seconds).
 */
export function tokenNeedsRefresh(decoded, nowMs = Date.now()) {
  if (!decoded || typeof decoded.exp !== 'number' || !Number.isFinite(decoded.exp)) {
    return true;
  }
  return decoded.exp * 1000 <= nowMs + TOKEN_REFRESH_MARGIN_MS;
}

/**
 * Decide whether to attempt an automatic LIFF logout+login or fail with a user-facing message.
 * Allows at most one relogin per RELOGIN_COOLDOWN_MS (60 seconds) to prevent redirect loops.
 */
export function decideAuthRecovery(lastReloginAtMs, nowMs = Date.now()) {
  if (
    typeof lastReloginAtMs === 'number' &&
    Number.isFinite(lastReloginAtMs) &&
    nowMs - lastReloginAtMs < RELOGIN_COOLDOWN_MS
  ) {
    return { action: 'fail', message: AUTH_EXPIRED_MESSAGE };
  }
  return { action: 'relogin' };
}

/**
 * Safely read the last relogin timestamp (ms) from sessionStorage.
 */
export function readLastReloginAtMs(storage) {
  try {
    const store = storage || (typeof sessionStorage !== 'undefined' ? sessionStorage : null);
    if (!store || typeof store.getItem !== 'function') return null;
    const raw = store.getItem(RELOGIN_STORAGE_KEY);
    if (!raw) return null;
    const n = Number(raw);
    return Number.isFinite(n) ? n : null;
  } catch {
    return null;
  }
}

/**
 * Execute the auth recovery flow: if allowed by cooldown, record timestamp in sessionStorage,
 * call liff.logout(), and either:
 * - reload the page when inside LINE's LIFF browser (isInClient=true, where liff.login() is unsupported
 *   and liff.init() automatically fetches a fresh ID token), or
 * - call liff.login({ redirectUri }) in external browsers (isInClient=false).
 * Otherwise invoke onFail(message).
 * @returns {'relogin' | 'fail'}
 */
export function executeAuthRecovery({
  liff,
  storage = typeof sessionStorage !== 'undefined' ? sessionStorage : null,
  href = typeof location !== 'undefined' ? location.href : '',
  isInClient = null,
  reload = typeof location !== 'undefined' && typeof location.reload === 'function'
    ? () => location.reload()
    : null,
  nowMs = Date.now(),
  onFail = () => {},
} = {}) {
  const lastReloginAtMs = readLastReloginAtMs(storage);
  const decision = decideAuthRecovery(lastReloginAtMs, nowMs);
  if (decision.action !== 'relogin') {
    onFail(decision.message);
    return 'fail';
  }

  try {
    if (storage && typeof storage.setItem === 'function') {
      storage.setItem(RELOGIN_STORAGE_KEY, String(nowMs));
    }
  } catch {
    // Ignore storage quota/privacy mode errors; still attempt recovery once.
  }

  try {
    if (liff && typeof liff.logout === 'function') {
      liff.logout();
    }
  } catch {
    // Ignore logout errors and proceed to reload/login.
  }

  let inClient = false;
  if (typeof isInClient === 'boolean') {
    inClient = isInClient;
  } else if (typeof isInClient === 'function') {
    try { inClient = Boolean(isInClient()); } catch { inClient = false; }
  } else if (liff && typeof liff.isInClient === 'function') {
    try { inClient = Boolean(liff.isInClient()); } catch { inClient = false; }
  }

  if (inClient) {
    if (typeof reload === 'function') {
      reload();
      return 'relogin';
    }
    onFail(AUTH_EXPIRED_MESSAGE);
    return 'fail';
  }

  if (liff && typeof liff.login === 'function') {
    liff.login({ redirectUri: href });
    return 'relogin';
  }

  onFail(AUTH_EXPIRED_MESSAGE);
  return 'fail';
}

/**
 * Generate a random opaque session ID for the WebSocket URL path (/ws/voice/{session_id}).
 * Prefers crypto.randomUUID(), falling back to 16 random bytes (32 lowercase hex chars)
 * from crypto.getRandomValues(). Never uses Math.random() and never embeds LINE user IDs.
 */
export function newVoiceSessionId(cryptoObj = globalThis.crypto) {
  if (cryptoObj && typeof cryptoObj.randomUUID === 'function') {
    return cryptoObj.randomUUID().toLowerCase();
  }
  if (cryptoObj && typeof cryptoObj.getRandomValues === 'function') {
    const bytes = new Uint8Array(16);
    cryptoObj.getRandomValues(bytes);
    let hex = '';
    for (let i = 0; i < bytes.length; i++) {
      hex += bytes[i].toString(16).padStart(2, '0');
    }
    return hex;
  }
  throw new Error('Secure crypto RNG unavailable');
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
