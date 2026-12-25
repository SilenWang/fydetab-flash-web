// Screen Wake Lock controller for the flasher page.
//
// A write can take minutes; if the screen sleeps, the write can be cut off. The
// page asks the browser for a screen wake lock before a write starts and lets
// it go when the write ends, fails or is cancelled. Everything here degrades
// to "keep going, tell the UI" — a refused request, a missing API or a lock
// the browser drops when the tab goes to the background must never block the
// write itself.
//
// The browser releases a screen wake lock whenever the document becomes hidden,
// so `visibilitychange` returning to the foreground asks again while a write
// is still active. The preference (on by default) is persisted so a user who
// turned it off does not have to turn it off on every visit.
//
// No copy lives here: the caller renders the snapshot through i18n.js.

/** WAKE_STATUS is every state the UI has to be able to show. */
export const WAKE_STATUS = Object.freeze({
  // Turned off by the user; no lock is requested or re-requested.
  DISABLED: 'disabled',
  // navigator.wakeLock is missing (old browser, insecure context, iframe…).
  UNSUPPORTED: 'unsupported',
  // Enabled and supported, but no write is running.
  IDLE: 'idle',
  // A request is in flight.
  REQUESTING: 'requesting',
  // The page currently holds the screen wake lock.
  HELD: 'held',
  // A write is active but the browser took the lock back (usually background).
  RELEASED: 'released',
  // The browser refused the request; the write continues without a lock.
  DENIED: 'denied',
});

/** WAKE_STORAGE_KEY is the localStorage entry for the manual on/off switch. */
export const WAKE_STORAGE_KEY = 'fydetab-flash-web.keepAwake';

// A wake-lock request normally settles in a few milliseconds. If a browser
// leaves it hanging, the write starts anyway and a late resolution is adopted
// (or released when it has become stale).
const REQUEST_TIMEOUT_MS = 1500;

function readEnabled(storage) {
  try {
    const raw = storage?.getItem?.(WAKE_STORAGE_KEY);
    // Only an explicit "off" disables it; absent, garbage or storage errors
    // mean the safe default (on).
    return raw !== '0';
  } catch {
    return true;
  }
}

function writeEnabled(storage, enabled) {
  try {
    storage?.setItem?.(WAKE_STORAGE_KEY, enabled ? '1' : '0');
  } catch {
    // Private mode / blocked storage: the preference just does not persist.
  }
}

function swallowRelease(lock) {
  try {
    const result = lock?.release?.();
    if (result && typeof result.catch === 'function') result.catch(() => {});
  } catch {
    // Releasing an already-released sentinel is harmless.
  }
}

/**
 * createWakeLock wires one page's wake-lock lifecycle.
 *
 * Dependencies are injectable (wakeLock, doc, storage, timeoutMs, onChange) so
 * the state machine can be tested off-DOM. `onChange` receives a snapshot after
 * every state change; `acquire`/`release` are called by the write flow.
 */
export function createWakeLock({
  wakeLock = globalThis.navigator?.wakeLock,
  doc = globalThis.document,
  storage = globalThis.localStorage,
  timeoutMs = REQUEST_TIMEOUT_MS,
  onChange = () => {},
} = {}) {
  const supported = Boolean(wakeLock && typeof wakeLock.request === 'function');

  let enabled = readEnabled(storage);
  let active = false;
  let sentinel = null;
  let pending = null;
  // Bumped by release()/disable() so a request that settles afterwards knows
  // it is stale and hands its lock straight back.
  let generation = 0;
  let status = !enabled ? WAKE_STATUS.DISABLED : supported ? WAKE_STATUS.IDLE : WAKE_STATUS.UNSUPPORTED;
  let reason = '';

  const visible = () => doc?.visibilityState !== 'hidden';

  function snapshot() {
    return { status, enabled, supported, active, reason };
  }

  function emit() {
    try {
      onChange(snapshot());
    } catch {
      // A broken listener must not stop the lock lifecycle.
    }
  }

  function setStatus(next, detail = '') {
    if (status === next && reason === detail) return;
    status = next;
    reason = detail;
    emit();
  }

  function baseStatus() {
    if (!enabled) return WAKE_STATUS.DISABLED;
    if (!supported) return WAKE_STATUS.UNSUPPORTED;
    return active ? WAKE_STATUS.RELEASED : WAKE_STATUS.IDLE;
  }

  function detach(lock) {
    try {
      lock?.removeEventListener?.('release', onSentinelRelease);
    } catch {
      // Some sentinels are not EventTargets; nothing to detach then.
    }
  }

  function dropSentinel() {
    const lock = sentinel;
    sentinel = null;
    if (!lock) return;
    detach(lock);
    swallowRelease(lock);
  }

  function onSentinelRelease(event) {
    const lock = event?.target ?? null;
    if (lock && lock !== sentinel) return;
    const released = sentinel;
    sentinel = null;
    detach(released);
    // The browser takes the lock away when the page goes to the background.
    // Record that while a write is running; the visibility handler asks again
    // when the page comes back.
    if (status === WAKE_STATUS.HELD) setStatus(baseStatus());
  }

  function requestLock() {
    if (pending) return pending;
    if (!supported) {
      setStatus(WAKE_STATUS.UNSUPPORTED);
      return Promise.resolve(false);
    }
    if (!enabled) {
      setStatus(WAKE_STATUS.DISABLED);
      return Promise.resolve(false);
    }

    const myGeneration = ++generation;
    let settled = false;
    let resolveOuter;
    const outer = new Promise((resolve) => {
      resolveOuter = resolve;
    });
    pending = outer;
    setStatus(WAKE_STATUS.REQUESTING);

    let timer = null;

    const finish = (lock, error) => {
      if (settled) {
        if (lock) swallowRelease(lock);
        return;
      }
      settled = true;
      if (timer !== null) clearTimeout(timer);
      if (pending === outer) pending = null;

      const stale = myGeneration !== generation || !active || !enabled || !supported;
      if (stale) {
        if (lock) swallowRelease(lock);
        // Only undo our own "requesting" state; a newer request may be waiting.
        if (status === WAKE_STATUS.REQUESTING && !pending) setStatus(baseStatus());
        resolveOuter(false);
        return;
      }
      if (error || !lock) {
        const name = error?.name || error?.message || 'request-failed';
        setStatus(WAKE_STATUS.DENIED, String(name));
        resolveOuter(false);
        return;
      }
      sentinel = lock;
      try {
        lock.addEventListener?.('release', onSentinelRelease);
      } catch {
        // Without an event target the lock still counts as held; a visibility
        // round-trip will simply ask again if it notices.
      }
      setStatus(WAKE_STATUS.HELD);
      resolveOuter(true);
    };

    // Do not let a hanging request stall the write: the caller may await this,
    // so resolve it and let a late resolution pass through finish() later.
    timer = setTimeout(() => {
      timer = null;
      if (pending === outer) pending = null;
      // Tell the UI the request is not answered rather than leaving it on
      // "requesting"; a late lock still gets adopted by finish() below.
      if (
        myGeneration === generation &&
        active &&
        enabled &&
        supported &&
        !sentinel &&
        status === WAKE_STATUS.REQUESTING
      ) {
        setStatus(WAKE_STATUS.DENIED, 'timeout');
      }
      resolveOuter(false);
    }, timeoutMs);

    let raw;
    try {
      raw = wakeLock.request('screen');
    } catch (err) {
      raw = Promise.reject(err);
    }
    Promise.resolve(raw).then(
      (lock) => finish(lock, null),
      (err) => finish(null, err),
    );
    return outer;
  }

  function acquire() {
    active = true;
    if (!enabled) {
      setStatus(WAKE_STATUS.DISABLED);
      return Promise.resolve(false);
    }
    if (!supported) {
      setStatus(WAKE_STATUS.UNSUPPORTED);
      return Promise.resolve(false);
    }
    if (sentinel) {
      setStatus(WAKE_STATUS.HELD);
      return Promise.resolve(true);
    }
    // A background tab cannot hold a lock. Wait for visibilitychange to ask.
    if (!visible()) {
      setStatus(WAKE_STATUS.RELEASED);
      return Promise.resolve(false);
    }
    return requestLock();
  }

  function release() {
    active = false;
    generation += 1;
    pending = null;
    dropSentinel();
    setStatus(baseStatus());
  }

  function setEnabled(next) {
    const value = Boolean(next);
    if (enabled === value) return snapshot();
    enabled = value;
    writeEnabled(storage, enabled);

    if (!enabled) {
      generation += 1;
      pending = null;
      dropSentinel();
      setStatus(WAKE_STATUS.DISABLED);
      return snapshot();
    }
    if (!supported) {
      setStatus(WAKE_STATUS.UNSUPPORTED);
      return snapshot();
    }
    if (active) {
      if (!visible()) setStatus(WAKE_STATUS.RELEASED);
      else if (sentinel) setStatus(WAKE_STATUS.HELD);
      else {
        pending = null;
        requestLock();
      }
    } else {
      setStatus(WAKE_STATUS.IDLE);
    }
    return snapshot();
  }

  function onVisibilityChange() {
    if (!visible()) return;
    if (!active || !enabled || !supported) return;
    if (sentinel || pending) return;
    requestLock();
  }

  doc?.addEventListener?.('visibilitychange', onVisibilityChange);

  function destroy() {
    try {
      doc?.removeEventListener?.('visibilitychange', onVisibilityChange);
    } catch {
      // Nothing to remove.
    }
    active = false;
    generation += 1;
    pending = null;
    dropSentinel();
  }

  return {
    acquire,
    release,
    setEnabled,
    destroy,
    snapshot,
  };
}
