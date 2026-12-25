// The screen wake-lock controller: request before a write, release when it
// ends, ask again after the page returns from the background, and never let a
// refusal, a missing API or a hanging request block or fail the write.
//
// Every dependency (wakeLock, document, storage, timeout) is injected, so the
// whole state machine runs here without a browser or DOM.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join, resolve } from 'node:path';

import { createWakeLock, WAKE_STATUS, WAKE_STORAGE_KEY } from '../wake-lock.js';

const APP_DIR = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const read = (name) => readFileSync(join(APP_DIR, name), 'utf8');

const flush = () => new Promise((resolve) => setImmediate(resolve));

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeSentinel() {
  const listeners = new Map();
  return {
    releaseCalls: 0,
    release() {
      this.releaseCalls += 1;
      return Promise.resolve();
    },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, new Set());
      listeners.get(type).add(fn);
    },
    removeEventListener(type, fn) {
      listeners.get(type)?.delete(fn);
    },
    listenerCount(type) {
      return listeners.get(type)?.size ?? 0;
    },
    // Stands in for the browser firing the lock's `release` event when the
    // page goes to the background.
    fireRelease() {
      for (const fn of [...(listeners.get('release') ?? [])]) fn({ type: 'release', target: this });
    },
  };
}

function fakeWakeLock(impl) {
  const calls = [];
  let next = impl ?? (() => Promise.resolve(makeSentinel()));
  return {
    calls,
    setNext(fn) {
      next = fn;
    },
    request(type) {
      calls.push(type);
      return next(type);
    },
  };
}

function fakeDoc(initial = 'visible') {
  const listeners = new Map();
  return {
    visibilityState: initial,
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, new Set());
      listeners.get(type).add(fn);
    },
    removeEventListener(type, fn) {
      listeners.get(type)?.delete(fn);
    },
    setVisibility(state) {
      this.visibilityState = state;
      for (const fn of [...(listeners.get('visibilitychange') ?? [])]) fn({ type: 'visibilitychange' });
    },
    listenerCount(type) {
      return listeners.get(type)?.size ?? 0;
    },
  };
}

function fakeStorage(initial = {}) {
  const map = new Map(Object.entries(initial));
  return {
    getItem(key) {
      return map.has(key) ? map.get(key) : null;
    },
    setItem(key, value) {
      map.set(key, String(value));
    },
    peek(key) {
      return map.get(key);
    },
  };
}

test('acquire requests a screen lock and release hands it back', async () => {
  const sentinel = makeSentinel();
  const lock = fakeWakeLock(() => Promise.resolve(sentinel));
  const doc = fakeDoc();
  const seen = [];
  const controller = createWakeLock({
    wakeLock: lock,
    doc,
    storage: fakeStorage(),
    onChange: (snap) => seen.push(snap.status),
  });

  assert.equal(controller.snapshot().status, WAKE_STATUS.IDLE);
  assert.equal(controller.snapshot().enabled, true);

  const pending = controller.acquire();
  assert.equal(controller.snapshot().status, WAKE_STATUS.REQUESTING);
  assert.equal(controller.snapshot().active, true);
  assert.deepEqual(lock.calls, ['screen']);
  assert.equal(await pending, true);
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);
  assert.equal(sentinel.listenerCount('release'), 1);

  controller.release();
  assert.equal(sentinel.releaseCalls, 1);
  assert.equal(sentinel.listenerCount('release'), 0);
  assert.equal(controller.snapshot().status, WAKE_STATUS.IDLE);
  assert.equal(controller.snapshot().active, false);
  assert.deepEqual(seen, [WAKE_STATUS.REQUESTING, WAKE_STATUS.HELD, WAKE_STATUS.IDLE]);
});

test('a refused request degrades to a status and never blocks the write', async () => {
  const lock = fakeWakeLock(() => Promise.reject(Object.assign(new Error('denied'), { name: 'NotAllowedError' })));
  const controller = createWakeLock({ wakeLock: lock, doc: fakeDoc(), storage: fakeStorage() });

  await assert.doesNotReject(async () => {
    assert.equal(await controller.acquire(), false);
  });
  const snap = controller.snapshot();
  assert.equal(snap.status, WAKE_STATUS.DENIED);
  assert.equal(snap.reason, 'NotAllowedError');
  assert.equal(snap.active, true, 'the write keeps running after a refusal');

  controller.release();
  assert.equal(controller.snapshot().status, WAKE_STATUS.IDLE);
});

test('a synchronous throw from request is swallowed the same way', async () => {
  const lock = fakeWakeLock(() => {
    throw new Error('boom');
  });
  const controller = createWakeLock({ wakeLock: lock, doc: fakeDoc(), storage: fakeStorage() });
  assert.equal(await controller.acquire(), false);
  assert.equal(controller.snapshot().status, WAKE_STATUS.DENIED);
});

test('no Wake Lock API reports unsupported and never throws', async () => {
  for (const wakeLock of [undefined, null, {}, { request: 'not a function' }]) {
    const controller = createWakeLock({ wakeLock, doc: fakeDoc(), storage: fakeStorage() });
    assert.equal(controller.snapshot().supported, false);
    assert.equal(controller.snapshot().status, WAKE_STATUS.UNSUPPORTED);
    assert.equal(await controller.acquire(), false);
    assert.equal(controller.snapshot().status, WAKE_STATUS.UNSUPPORTED);
    controller.release();
    assert.equal(controller.snapshot().status, WAKE_STATUS.UNSUPPORTED);
  }
});

test('coming back to the foreground asks for the lock again while the write runs', async () => {
  const first = makeSentinel();
  const second = makeSentinel();
  let current = first;
  const lock = fakeWakeLock(() => Promise.resolve(current));
  const doc = fakeDoc();
  const controller = createWakeLock({ wakeLock: lock, doc, storage: fakeStorage() });

  assert.equal(await controller.acquire(), true);
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);

  // Going to the background: the browser drops the lock and fires `release`.
  doc.setVisibility('hidden');
  first.fireRelease();
  assert.equal(controller.snapshot().status, WAKE_STATUS.RELEASED);
  assert.equal(lock.calls.length, 1, 'no request while hidden');

  // Returning to the foreground: ask again automatically.
  current = second;
  doc.setVisibility('visible');
  assert.equal(lock.calls.length, 2);
  assert.equal(lock.calls[1], 'screen');
  await flush();
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);
  assert.equal(second.listenerCount('release'), 1);

  // Once the write is over, visibility changes do nothing.
  controller.release();
  assert.equal(second.releaseCalls, 1);
  doc.setVisibility('hidden');
  doc.setVisibility('visible');
  await flush();
  assert.equal(lock.calls.length, 2);
  assert.equal(controller.snapshot().status, WAKE_STATUS.IDLE);
});

test('visibility returning does not duplicate a lock that is already held', async () => {
  const lock = fakeWakeLock(() => Promise.resolve(makeSentinel()));
  const doc = fakeDoc();
  const controller = createWakeLock({ wakeLock: lock, doc, storage: fakeStorage() });
  await controller.acquire();
  doc.setVisibility('hidden');
  doc.setVisibility('visible');
  await flush();
  assert.equal(lock.calls.length, 1);
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);
  controller.release();
});

test('acquiring while hidden waits for visibility instead of requesting in the background', async () => {
  const lock = fakeWakeLock(() => Promise.resolve(makeSentinel()));
  const doc = fakeDoc('hidden');
  const controller = createWakeLock({ wakeLock: lock, doc, storage: fakeStorage() });

  assert.equal(await controller.acquire(), false);
  assert.equal(controller.snapshot().status, WAKE_STATUS.RELEASED);
  assert.equal(lock.calls.length, 0);

  doc.setVisibility('visible');
  await flush();
  assert.equal(lock.calls.length, 1);
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);
  controller.release();
});

test('the manual switch turns the behaviour off and on, and persists the choice', async () => {
  const first = makeSentinel();
  const second = makeSentinel();
  let current = first;
  const lock = fakeWakeLock(() => Promise.resolve(current));
  const doc = fakeDoc();
  const storage = fakeStorage();
  const controller = createWakeLock({ wakeLock: lock, doc, storage });

  await controller.acquire();
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);

  const off = controller.setEnabled(false);
  assert.equal(off.enabled, false);
  assert.equal(off.status, WAKE_STATUS.DISABLED);
  assert.equal(first.releaseCalls, 1, 'turning the switch off releases a held lock');
  assert.equal(storage.peek(WAKE_STORAGE_KEY), '0');

  // No re-request while disabled, even across a background round-trip.
  doc.setVisibility('hidden');
  doc.setVisibility('visible');
  await flush();
  assert.equal(lock.calls.length, 1);
  assert.equal(controller.snapshot().status, WAKE_STATUS.DISABLED);

  // Turning it back on during the same write acquires immediately.
  current = second;
  const on = controller.setEnabled(true);
  assert.equal(on.enabled, true);
  assert.equal(storage.peek(WAKE_STORAGE_KEY), '1');
  await flush();
  assert.equal(lock.calls.length, 2);
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);

  controller.release();
  assert.equal(second.releaseCalls, 1);
});

test('a saved "off" preference starts disabled and is not requested on acquire', async () => {
  const lock = fakeWakeLock(() => Promise.resolve(makeSentinel()));
  const doc = fakeDoc();
  const storage = fakeStorage({ [WAKE_STORAGE_KEY]: '0' });
  const controller = createWakeLock({ wakeLock: lock, doc, storage });

  assert.equal(controller.snapshot().enabled, false);
  assert.equal(controller.snapshot().status, WAKE_STATUS.DISABLED);
  assert.equal(await controller.acquire(), false);
  assert.equal(lock.calls.length, 0);

  controller.setEnabled(true);
  await flush();
  assert.equal(lock.calls.length, 1);
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);
  controller.release();
});

test('storage errors fall back to enabled and never throw', async () => {
  const broken = {
    getItem() {
      throw new Error('blocked');
    },
    setItem() {
      throw new Error('blocked');
    },
  };
  const lock = fakeWakeLock(() => Promise.resolve(makeSentinel()));
  const controller = createWakeLock({ wakeLock: lock, doc: fakeDoc(), storage: broken });
  assert.equal(controller.snapshot().enabled, true);
  assert.doesNotThrow(() => controller.setEnabled(false));
  assert.doesNotThrow(() => controller.setEnabled(true));
});

test('a late lock resolved after release is handed straight back', async () => {
  const req = deferred();
  const sentinel = makeSentinel();
  const lock = fakeWakeLock(() => req.promise);
  const doc = fakeDoc();
  const controller = createWakeLock({ wakeLock: lock, doc, storage: fakeStorage() });

  const pending = controller.acquire();
  assert.equal(controller.snapshot().status, WAKE_STATUS.REQUESTING);
  controller.release();
  assert.equal(controller.snapshot().status, WAKE_STATUS.IDLE);

  req.resolve(sentinel);
  assert.equal(await pending, false);
  assert.equal(sentinel.releaseCalls, 1);
  assert.equal(controller.snapshot().status, WAKE_STATUS.IDLE);
  doc.setVisibility('hidden');
  doc.setVisibility('visible');
  await flush();
  assert.equal(lock.calls.length, 1, 'stale request must not leave a lock or trigger another');
});

test('a late lock resolved after the user disabled the switch is released too', async () => {
  const req = deferred();
  const sentinel = makeSentinel();
  const controller = createWakeLock({
    wakeLock: fakeWakeLock(() => req.promise),
    doc: fakeDoc(),
    storage: fakeStorage(),
  });
  const pending = controller.acquire();
  controller.setEnabled(false);
  req.resolve(sentinel);
  assert.equal(await pending, false);
  assert.equal(sentinel.releaseCalls, 1);
  assert.equal(controller.snapshot().status, WAKE_STATUS.DISABLED);
});

test('a hanging request times out so the write can start, and a late lock is adopted', async () => {
  const req = deferred();
  const sentinel = makeSentinel();
  const lock = fakeWakeLock(() => req.promise);
  const controller = createWakeLock({ wakeLock: lock, doc: fakeDoc(), storage: fakeStorage(), timeoutMs: 5 });

  const started = Date.now();
  const result = await controller.acquire();
  assert.equal(result, false);
  assert.ok(Date.now() - started < 500, 'acquire must not hang on a stuck request');
  assert.equal(controller.snapshot().status, WAKE_STATUS.DENIED);
  assert.equal(controller.snapshot().reason, 'timeout');

  // If the browser grants it later, the lock is adopted while the write runs.
  req.resolve(sentinel);
  await flush();
  assert.equal(controller.snapshot().status, WAKE_STATUS.HELD);
  controller.release();
  assert.equal(sentinel.releaseCalls, 1);
});

test('destroy removes the visibility listener and releases the lock', async () => {
  const sentinel = makeSentinel();
  const doc = fakeDoc();
  const controller = createWakeLock({
    wakeLock: fakeWakeLock(() => Promise.resolve(sentinel)),
    doc,
    storage: fakeStorage(),
  });
  assert.equal(doc.listenerCount('visibilitychange'), 1);
  await controller.acquire();
  controller.destroy();
  assert.equal(doc.listenerCount('visibilitychange'), 0);
  assert.equal(sentinel.releaseCalls, 1);
});

// ---------------------------------------------------------------- page wiring

test('app.js asks before a write and releases when it ends, fails or cancels', () => {
  const app = read('app.js');
  assert.match(app, /import \{ createWakeLock, WAKE_STATUS \} from '\.\/wake-lock\.js'/);

  const start = app.indexOf('async function startWrite()');
  const acquire = app.indexOf('wakeLock.acquire()', start);
  const run = app.indexOf("type: 'uf-run'", start);
  assert.ok(acquire > start && acquire < run, 'acquire must run before uf-run is posted');

  const result = app.indexOf('function renderUfResult(');
  const release = app.indexOf('wakeLock.release()', result);
  assert.ok(release > result && release < app.indexOf('const run = result.run', result), 'renderUfResult must release first');

  const errorCase = app.indexOf("case 'error':");
  assert.ok(app.indexOf('wakeLock.release()', errorCase) > errorCase, 'worker errors during a write must release');
  assert.match(app, /function fatal\(message\) \{\s*wakeLock\.release\(\);/);
});

test('the page exposes the lock state and the manual switch', () => {
  const html = read('index.html');
  assert.match(html, /id="chk-keep-awake"[^>]*type="checkbox"/);
  assert.match(html, /id="wake-status"[^>]*role="status"/);
  assert.match(html, /data-i18n="wake\.toggle"/);

  const app = read('app.js');
  assert.match(app, /ui\.wakeToggle\.addEventListener\('change', \(\) => wakeLock\.setEnabled\(ui\.wakeToggle\.checked\)\)/);
  assert.match(app, /function renderWakeLock\(\)/);

  const source = read('wake-lock.js');
  assert.match(source, /addEventListener\?\.\('visibilitychange', onVisibilityChange\)/);
  assert.match(source, /wakeLock\.request\('screen'\)/);
});
