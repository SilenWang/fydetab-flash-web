// Static checks for the installable app: the manifest, the icons it names, the
// service worker's precache list, and the element ids app.js reaches for.
//
// These are the failures a browser only shows at the worst moment — on a bench
// without network, with a page that installed fine but cannot boot — so they
// are pinned here instead. Nothing in this file needs a browser.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, existsSync, statSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join, resolve } from 'node:path';

const APP_DIR = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const read = (name) => readFileSync(join(APP_DIR, name), 'utf8');

function readPngSize(path) {
  const bytes = readFileSync(path);
  assert.equal(bytes.subarray(0, 8).toString('hex'), '89504e470d0a1a0a', `${path} is not a PNG`);
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  return { width: view.getUint32(16), height: view.getUint32(20) };
}

function precacheList() {
  const source = read('sw.js');
  const match = source.match(/const PRECACHE = \[([\s\S]*?)\];/);
  assert.ok(match, 'sw.js must declare a PRECACHE array');
  return [...match[1].matchAll(/'([^']+)'/g)].map((m) => m[1]);
}

test('manifest is a valid installable web app manifest', () => {
  const manifest = JSON.parse(read('manifest.webmanifest'));
  assert.equal(manifest.name, 'Fydetab WebFlasher');
  assert.ok(manifest.short_name.length <= 12, 'short_name must fit under a launcher icon');
  assert.equal(manifest.start_url, './');
  assert.equal(manifest.scope, './');
  assert.equal(manifest.display, 'standalone');
  assert.match(manifest.theme_color, /^#[0-9a-f]{6}$/i);
  assert.ok(Array.isArray(manifest.icons) && manifest.icons.length >= 3);

  for (const icon of manifest.icons) {
    const path = join(APP_DIR, icon.src.replace(/^\.\//, ''));
    assert.ok(existsSync(path), `manifest icon ${icon.src} does not exist`);
    assert.equal(icon.type, 'image/png');
    const { width, height } = readPngSize(path);
    assert.equal(`${width}x${height}`, icon.sizes, `${icon.src} dimensions disagree with the manifest`);
  }

  const maskable = manifest.icons.filter((icon) => icon.purpose === 'maskable');
  assert.equal(maskable.length, 1, 'a maskable icon is required for Android launchers');
  const any = manifest.icons.filter((icon) => (icon.purpose ?? 'any') === 'any');
  assert.ok(any.some((icon) => icon.sizes === '192x192'), 'Chrome requires a 192px icon');
  assert.ok(any.some((icon) => icon.sizes === '512x512'), 'Chrome requires a 512px icon');
});

test('the page declares the manifest and the install surface', () => {
  const html = read('index.html');
  assert.match(html, /<link rel="manifest" href="\.\/manifest\.webmanifest"/);
  assert.match(html, /<link rel="icon"/);
  assert.match(html, /name="theme-color"/);
  assert.match(html, /id="file-image"[^>]*accept="[^"]*\.zip/, 'the image picker must accept .zip');
  assert.match(html, /id="download-dialog"/, 'the download picker must be a dialog');
  assert.match(html, /id="device-dialog"/, 'the device picker must be a dialog');
  assert.match(html, /id="btn-write"/, 'the flash tile must own the write action');
  assert.match(html, /id="log-body"/, 'the log panel must live on the page, not behind a drawer');

  for (const id of ['btn-download', 'btn-image', 'btn-install', 'btn-reload-app', 'install-note', 'sw-note', 'reconnect', 'reconnect-steps', 'btn-reconnect-auth', 'btn-export-log', 'btn-toggle-log', 'image-choices', 'btn-device', 'chk-keep-awake', 'wake-status', 'wake-status-text']) {
    assert.ok(html.includes(`id="${id}"`), `index.html is missing #${id}`);
  }
});

test('the download folder starts unauthorised and gates only ① and the folder picker', () => {
  const app = read('app.js');
  const html = read('index.html');
  for (const id of ['btn-authorize-dir', 'dir-status', 'btn-image-dir', 'dir-dialog', 'dir-files']) {
    assert.ok(html.includes(`id="${id}"`), `index.html is missing #${id}`);
  }
  assert.match(html, /id="btn-download"[^>]*disabled/, '① must start disabled before the folder grant');
  assert.match(html, /id="btn-image-dir"[^>]*disabled/, 'the folder picker must start disabled');
  assert.match(app, /state\.dir\.authorized = false;/, 'restoreDirectory must never grant on boot');
  assert.match(app, /ui\.downloadButton\.disabled = busy \|\| !state\.dir\.authorized/, '① is gated by the grant');
  assert.match(app, /ui\.imageDirButton\.disabled = busy \|\| !state\.dir\.authorized/, 'the folder picker is gated by the grant');
  assert.match(app, /ui\.imageButton\.addEventListener\('click', pickLocalImage\)/, 'the manual picker stays ungated');
  assert.match(app, /showDirectoryPicker\(\{/, 'authorising must use the File System Access API');
});

test('downloading and choosing an image are two separate moves', () => {
  // ① only hands a URL to the browser; ② is the only way a file gets in. They
  // must not be wired together: a user who already has the image never has to
  // touch ①, and ① must not leave a "waiting" state that gates ②.
  const app = read('app.js');
  const html = read('index.html');
  assert.ok(!/pendingDownload/.test(app), 'app.js still threads a pending download through chooseImage');
  assert.ok(!/download-hint|btn-hint-pick/.test(html), 'index.html still carries the download hint bar');
  assert.match(app, /ui\.imageButton\.addEventListener\('click', pickLocalImage\)/, '② must open the local picker directly');
  assert.match(app, /ui\.downloadButton\.addEventListener\('click', openDownloadDialog\)/, '① must open the release picker');
  assert.match(app, /triggerDownload\(entry\)/, '① must stay a plain navigation download');
});

test('the page offers no demo or mock surface', () => {
  // The flasher is a consumer tool: a "演示模式" switch or a demo image entry
  // would be a button that does nothing on a real bench, so the ids stay gone.
  const html = read('index.html');
  for (const id of ['chk-mock', 'btn-demo-image', 'btn-demo-loader', 'drawer', 'tab-diag']) {
    assert.ok(!html.includes(`id="${id}"`), `index.html still exposes #${id}`);
  }
  const catalog = JSON.parse(read('images.json'));
  assert.ok(Array.isArray(catalog.images) && catalog.images.length > 0);
  assert.deepEqual(
    [...new Set(catalog.images.map((entry) => entry.brand))].sort(),
    ['fydeos', 'openfyde'],
    'the catalogue is exactly the two official brands',
  );
  for (const entry of catalog.images) {
    assert.ok(entry.version && entry.url, `${entry.id} needs a version and a direct url`);
  }
});

test('every element id app.js looks up exists in index.html', () => {
  const app = read('app.js');
  const html = read('index.html');
  const htmlIds = new Set([...html.matchAll(/\bid="([^"]+)"/g)].map((m) => m[1]));

  const lookups = new Set();
  for (const match of app.matchAll(/\$\('([^']+)'\)/g)) lookups.add(match[1]);
  for (const match of app.matchAll(/getElementById\('([^']+)'\)/g)) lookups.add(match[1]);

  assert.ok(lookups.size > 20, 'app.js should look up the page elements');
  const missing = [...lookups].filter((id) => !htmlIds.has(id));
  assert.deepEqual(missing, [], `index.html has no element with these ids: ${missing.join(', ')}`);
});

test('the service worker precaches everything the app imports', () => {
  const precached = new Set(precacheList().map((entry) => entry.replace(/^\.\//, '')));
  assert.ok(precached.size >= 15, 'the precache list looks truncated');

  for (const entry of precached) {
    if (entry === '' || entry === '') continue;
    const path = entry === '' ? join(APP_DIR, 'index.html') : join(APP_DIR, entry);
    assert.ok(existsSync(path), `precached ${entry} does not exist (wasm must be built: pixi run wasm)`);
    assert.ok(statSync(path).isFile(), `precached ${entry} is not a file`);
  }

  // Every local module the page or the worker imports must be in the list,
  // otherwise the offline boot fails at the first import.
  const imports = new Set();
  for (const file of ['app.js', 'brand.js', 'worker.js', 'zip-source.js', 'bridge.js', 'preflight.js', 'usb-host.js', 'images.js', 'devices.js', 'logs.js', 'log-export.js', 'verify.js', 'wake-lock.js']) {
    for (const match of read(file).matchAll(/from '\.\/([\w./-]+\.js)'/g)) imports.add(match[1]);
  }
  imports.add('worker.js');
  imports.add('app.js');

  const missing = [...imports].filter((name) => !precached.has(name));
  assert.deepEqual(missing, [], `not precached: ${missing.join(', ')}`);
});

test('app.js registers the service worker and exports NDJSON logs', () => {
  const app = read('app.js');
  assert.match(app, /navigator\.serviceWorker\.register\('\.\/sw\.js'/);
  assert.match(app, /application\/x-ndjson/);
  assert.match(app, /beforeinstallprompt/);
  assert.match(app, /DecompressionStream|zip/);

  const worker = read('worker.js');
  assert.match(worker, /from '\.\/zip-source\.js'/, 'the worker must read zips through zip-source.js');
  assert.match(worker, /msg\.zip/, 'the worker must accept a zip payload');
});

test('an installed app picks up a new service worker instead of staying on its cached shell', () => {
  const app = read('app.js');
  const sw = read('sw.js');
  const swVersion = sw.match(/const VERSION = '([^']+)'/)?.[1];
  const appVersion = app.match(/const APP_VERSION = '([^']+)'/)?.[1];
  assert.ok(swVersion, 'sw.js must declare a cache version');
  assert.equal(appVersion, swVersion, 'the log version must match the precache version');
  assert.match(app, /updateViaCache: 'none'/, 'the worker script must not come from the HTTP cache');
  assert.match(app, /registration\.update\?\.\(\)/, 'each launch must ask for a fresh worker');
  assert.match(app, /visibilitychange/, 'a backgrounded tab must re-check when it returns');
  assert.match(app, /if \(!state\.sw\.hadController \|\| state\.sw\.reloading\) return;/, 'only an already-controlled page reloads');
  assert.match(app, /state\.busy \|\| state\.ufRunning/, 'a flash in progress must never be reloaded');
});

test('local dev serves the latest files without a stale service worker', () => {
  const app = read('app.js');
  const serve = readFileSync(join(APP_DIR, '..', '..', 'tools', 'serve.mjs'), 'utf8');
  const pixi = readFileSync(join(APP_DIR, '..', '..', 'pixi.toml'), 'utf8');
  assert.match(app, /const LOCAL_DEV = /, 'app.js must detect loopback dev hosts');
  assert.match(app, /if \(LOCAL_DEV && !FORCE_SW\)/, 'loopback must skip registration unless ?sw=1 opts in');
  assert.match(app, /navigator\.serviceWorker\.getRegistrations\?\./, 'dev must unregister stale workers');
  assert.match(app, /pwa\.devNoCache/, 'dev must say the service worker is disabled');
  assert.match(app, /const QUERY = new URLSearchParams\(globalThis\.location\?\.search \?\? ''\)/, '?sw=1 must remain an explicit opt-in');
  assert.match(app, /const FORCE_SW = QUERY\.has\('sw'\)/, '?sw=1 must remain an explicit opt-in');
  assert.match(serve, /5174/, 'dev server default port must differ from the old cached 5173 origin');
  assert.match(serve, /cache-control': 'no-store'/, 'dev responses must not be cached');
  assert.match(pixi, /serve\.mjs web 5174/, 'pixi run dev must bind the fresh 5174 origin');
});

test('an online navigation takes the fresh shell before the cached one', () => {
  // The first load after a deploy must not stay on yesterday's index.html just
  // because the old worker is still active.
  const sw = read('sw.js');
  assert.match(sw, /request\.mode === 'navigate'/, 'navigations need their own path');
  assert.match(sw, /cache\.put\('\.\/index\.html'/, 'the fresh shell must replace the cached one');
});

test('app.js declares each top-level name once', () => {
  // `node --check` parses these files as CommonJS, where a duplicate function
  // declaration is legal — in a module it is a SyntaxError that only shows up
  // as a blank page in the browser. A stale copy of a function is exactly how
  // that happened once.
  const source = read('app.js');
  const names = new Map();
  for (const match of source.matchAll(/^(?:async\s+)?(?:function|const|let|class)\s+([A-Za-z_$][\w$]*)/gm)) {
    const name = match[1];
    names.set(name, (names.get(name) ?? 0) + 1);
  }
  const duplicated = [...names].filter(([, count]) => count > 1).map(([name]) => name);
  assert.deepEqual(duplicated, [], `app.js declares these names more than once: ${duplicated.join(', ')}`);
});

test('the page logs per-transfer traces and does not enable the WRITE_LBA probe by default', () => {
  const app = read('app.js');
  // The write path posts one uf-event per sampled transfer; it must become a
  // log line whose NDJSON meta carries stage + length + durationMs.
  assert.match(app, /msg\.kind === 'trace'/, 'trace events from the core must reach the page log');
  assert.match(app, /function transferMeta\(t\)/, 'a transfer needs its machine-readable meta');
  assert.match(app, /stage: t\.stage \?\? null/);
  assert.match(app, /length: t\.length \?\? 0/);
  assert.match(app, /durationMs: t\.durationMs \?\? 0/);
  assert.match(app, /log\.debug\('usb', transferLine\(t\), transferMeta\(t\)\)/);

  // Official upgrade_tool does not probe with scratch writes: the page keeps
  // the upstream 128-sector default and never sends probeTransferLimit.
  assert.ok(!/probeTransferLimit/.test(app), 'the page must not enable the WRITE_LBA probe');
  assert.match(app, /const opts = \{ \.\.\.planOptions\(\), deviceHandle: currentHandle\(\) \}/);
  assert.ok(!/write\.probeDefault/.test(app), 'the page must not claim the probe is on by default');
  assert.match(app, /probe: \{ enabled: false, lba: null \}/);
  assert.match(app, /transferLimit: state\.transferLimit \?\? null/);
});

test('the page lists granted devices on load and prompts re-auth when db re-enumerates', () => {
  const app = read('app.js');
  // A reload must show already-authorised devices without a manual refresh.
  assert.match(app, /async function rediscoverDevices\(\)/);
  assert.match(app, /case 'ready':[\s\S]*?rediscoverDevices\(\)/, 'worker ready must run the device discovery');
  assert.match(app, /refreshDeviceList\(\);/, 'main must list granted devices on load');
  assert.match(app, /ui\.refresh\.addEventListener\('click', rediscoverDevices\)/);
  // db re-enumeration is a tagged core event, not a 20 s wait or a guessed
  // disconnect cause: show the prompt on reenum-wait, clear it on reenum-done.
  assert.match(app, /if \(payload\.tag === 'reenum-wait'\)[\s\S]*?markReconnect\('db'\)/);
  assert.match(app, /payload\.tag === 'reenum-done'[\s\S]*?clearReconnect\('db-complete'\)/);
  assert.match(app, /state\.reconnect\.waitingLoader \? 'db' : 'error'/, 'a disconnect during the wait keeps the db cause');
  assert.match(app, /state\.ufRunning && state\.reconnect\.waitingLoader/, 'a connect during the wait must not clear the prompt');
});

test('the uf-cancel acknowledgement is consumed instead of timing out', () => {
  const app = read('app.js');
  // worker.js replies to uf-cancel with { type: 'uf-cancel', result }; without
  // a case here the pending request sat until its 15 s timeout and logged a
  // fake "core did not answer" over a cancel that had worked (SIL-1383).
  assert.match(app, /case 'uf-cancel':[\s\S]*?settle\(msg\)/);
});

test('a failed write remembers its next item so the next start resumes there', () => {
  const app = read('app.js');
  assert.match(app, /resumeItem: ''/, 'state must carry the resume item');
  assert.match(app, /if \(state\.resumeItem\) opts\.startItem = state\.resumeItem;/, 'startWrite must pass startItem');
  assert.match(app, /state\.resumeItem = run\?\.error\?\.nextItem \?\? ''/, 'a failed run must record nextItem');
  assert.match(app, /state\.resumeItem = '';\s*\n\s*state\.dbDone = true/, 'a successful run must clear the resume item');
  // Probe attempt details (first mismatch offset + sha, CSW-only note) reach
  // the page log instead of a bare ✓/✗.
  assert.match(app, /a\.detail \? `（\$\{a\.detail\}）` : ''/);
});

test('write failure distinguishes a transient disconnect from a fatal error', () => {
  const app = read('app.js');
  assert.match(app, /error\.category === 'write-device-lost'/, 'transient loss gets its own steps');
  assert.match(app, /error\.category === 'write-device-changed'/, 'changed descriptor/mode gets its own steps');
  assert.match(app, /'write\.step\.transient'/, 'uses the transient disconnect copy');
  assert.match(app, /'write\.step\.deviceChanged'/, 'uses the changed descriptor copy');
});

test('styles keep [hidden] authoritative', () => {
  const css = read('styles.css');
  assert.match(css, /\[hidden\]\s*\{[^}]*display:\s*none\s*!important/);
});
