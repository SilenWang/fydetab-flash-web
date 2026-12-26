// Write-path benchmark on the real worker.js/wasm core in headless Chrome.
//
//   pixi run node tools/bench-write.mjs [--rpc-ms 0,1,2] [--state-mib 32] [--repeats 2]
//
// It serves the repo over HTTP, launches google-chrome headless, opens
// tools/bench-write.html (a real module Worker running web/app/worker.js) and
// drives uf-run against a writable fake rockusb WebUSB device
// (tools/fake-rockusb.mjs). Each main-thread host call sleeps `rpcMs` before it
// runs, which is the SIL-1376 latency model: 0 / 1 / 2 ms per host call.
//
// The report is the steady-state `state` item: average ms per 64 KiB block and
// its inverse in MB/s (10^6 B/s) and MiB/s (2^20 B/s).

import { createServer } from 'node:http';
import { readFile, mkdtemp, rm } from 'node:fs/promises';
import { execFileSync, spawn } from 'node:child_process';
import { tmpdir } from 'node:os';
import { extname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { buildWriteBenchImage } from './bench-image.mjs';

const ROOT = resolve(fileURLToPath(new URL('..', import.meta.url)));

function arg(name, fallback) {
  const index = process.argv.indexOf(`--${name}`);
  return index >= 0 && process.argv[index + 1] ? process.argv[index + 1] : fallback;
}

const rpcList = arg('rpc-ms', '0,1,2')
  .split(',')
  .filter((s) => s.trim() !== '')
  .map((s) => Number(s))
  .filter((n) => Number.isFinite(n) && n >= 0);
const usbList = arg('usb-ms', '4')
  .split(',')
  .filter((s) => s.trim() !== '')
  .map((s) => Number(s))
  .filter((n) => Number.isFinite(n) && n >= 0);
const stateMiB = Number(arg('state-mib', '32'));
const repeats = Number(arg('repeats', '2'));

const scenarios = [];
for (const rpc of rpcList) {
  scenarios.push({ kind: 'host-call-latency (SIL-1376 model)', hostCallMs: rpc, usbTransferMs: 0 });
}
for (const usb of usbList) {
  scenarios.push({ kind: 'device-transfer-latency', hostCallMs: 0, usbTransferMs: usb });
  scenarios.push({ kind: 'device-transfer-latency + rpc', hostCallMs: 0.25, usbTransferMs: usb });
}

// The core's own synthetic image is the single source of the RKBOOT loader.
function demoLoader() {
  const demo = execFileSync('go', ['run', './tools/demo-image'], {
    cwd: ROOT,
    maxBuffer: 32 * 1024 * 1024,
  });
  const headerLen = demo.readUInt16LE(4);
  const loaderLen = demo.readUInt32LE(29);
  if (!headerLen || !loaderLen || headerLen + loaderLen > demo.length) {
    throw new Error('bench: could not locate the loader in the demo RKFW');
  }
  return new Uint8Array(demo.subarray(headerLen, headerLen + loaderLen));
}

const image = buildWriteBenchImage({ loader: demoLoader(), stateBytes: stateMiB * 1024 * 1024 });
const meta = { stateLba: image.state.lba, stateBytes: image.state.bytes };

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.wasm': 'application/wasm',
  '.json': 'application/json; charset=utf-8',
};

const server = createServer(async (req, res) => {
  const url = new URL(req.url, 'http://127.0.0.1');
  try {
    if (url.pathname === '/bench-image') {
      res.writeHead(200, { 'content-type': 'application/octet-stream', 'content-length': image.bytes.byteLength });
      res.end(image.bytes);
      return;
    }
    if (url.pathname === '/bench-meta') {
      res.writeHead(200, { 'content-type': MIME['.json'] });
      res.end(JSON.stringify(meta));
      return;
    }
    const rel = decodeURIComponent(url.pathname).replace(/^\/+/, '');
    const file = resolve(ROOT, rel);
    if (!file.startsWith(ROOT)) {
      res.writeHead(403).end();
      return;
    }
    const body = await readFile(file);
    res.writeHead(200, { 'content-type': MIME[extname(file)] ?? 'application/octet-stream' });
    res.end(body);
  } catch {
    res.writeHead(404).end();
  }
});

function listen() {
  return new Promise((resolveListen) => {
    server.listen(0, '127.0.0.1', () => resolveListen(server.address().port));
  });
}

function getJson(url) {
  return fetch(url).then((r) => r.json());
}

async function waitFor(fn, timeoutMs, what) {
  const started = Date.now();
  for (;;) {
    try {
      const value = await fn();
      if (value) return value;
    } catch {
      // keep polling
    }
    if (Date.now() - started > timeoutMs) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 100));
  }
}

function cdpClient(wsUrl) {
  const ws = new WebSocket(wsUrl);
  let id = 0;
  const pending = new Map();
  ws.addEventListener('message', (event) => {
    const msg = JSON.parse(event.data);
    if (!msg.id || !pending.has(msg.id)) return;
    const { resolve, reject } = pending.get(msg.id);
    pending.delete(msg.id);
    if (msg.error) reject(new Error(msg.error.message));
    else resolve(msg.result);
  });
  const ready = new Promise((resolve, reject) => {
    ws.addEventListener('open', resolve, { once: true });
    ws.addEventListener('error', reject, { once: true });
  });
  return {
    async send(method, params = {}) {
      await ready;
      const msgId = ++id;
      return new Promise((resolve, reject) => {
        pending.set(msgId, { resolve, reject });
        ws.send(JSON.stringify({ id: msgId, method, params }));
      });
    },
    close() {
      ws.close();
    },
  };
}

const port = await listen();
const profileDir = await mkdtemp(join(tmpdir(), 'fydetab-bench-'));
const debugPort = 20000 + Math.floor(Math.random() * 20000);
const chrome = spawn(
  'google-chrome',
  [
    '--headless=new',
    '--disable-gpu',
    '--no-sandbox',
    '--disable-dev-shm-usage',
    '--no-first-run',
    '--no-default-browser-check',
    `--remote-debugging-port=${debugPort}`,
    `--user-data-dir=${profileDir}`,
    'about:blank',
  ],
  { stdio: 'ignore' },
);

let client = null;
try {
  const version = await waitFor(
    () => getJson(`http://127.0.0.1:${debugPort}/json/version`),
    15000,
    'Chrome DevTools',
  );
  const targets = await getJson(`http://127.0.0.1:${debugPort}/json/list`);
  const page = targets.find((t) => t.type === 'page');
  client = cdpClient(page.webSocketDebuggerUrl);
  await client.send('Page.enable');
  await client.send('Runtime.enable');
  await client.send('Page.navigate', { url: `http://127.0.0.1:${port}/tools/bench-write.html` });

  const evaluate = async (expression) => {
    const res = await client.send('Runtime.evaluate', {
      expression,
      awaitPromise: true,
      returnByValue: true,
    });
    if (res.exceptionDetails) {
      throw new Error(res.exceptionDetails.exception?.description ?? res.exceptionDetails.text);
    }
    return res.result.value;
  };

  await waitFor(
    () => evaluate('!!window.benchReady').catch(() => false),
    30000,
    'benchmark page ready',
  );

  // Warm up the wasm compile + first write path once, unmeasured.
  const warmup = await evaluate('window.runBench(0, 0, 1)');
  console.error(`warmup: ok=${warmup.ok} blocks=${warmup.blocks} wall=${warmup.wallMs.toFixed(1)} ms`);

  const results = [];
  for (const sc of scenarios) {
    const run = await evaluate(`window.runBench(${sc.hostCallMs}, ${sc.usbTransferMs}, ${repeats})`);
    const row = { ...sc, ...run, scenario: sc.kind };
    results.push(row);
    console.error(
      `${sc.kind} host=${sc.hostCallMs}ms usb=${sc.usbTransferMs}ms: ` +
        `${run.avgBlockMs.toFixed(3)} ms/block (host call ${run.avgHostCallMs.toFixed(3)} ms), rpc/block=${run.rpcPerBlock}, ` +
        `${run.speedMBps.toFixed(2)} MB/s (${run.speedMiBps.toFixed(2)} MiB/s)`,
    );
  }

  const report = {
    environment: {
      browser: version.Browser,
      node: process.version,
      platform: process.platform,
      stateMiB,
      stateBlocks: image.state.bytes / 65536,
      imageBytes: image.bytes.byteLength,
      fakeDevice: 'tools/fake-rockusb.mjs (LOADER mode, writable in-memory flash, seeded RKNS IDB)',
      method:
        'real web/app/worker.js + wasm in a Chrome Worker; steady-state state item; ' +
        'usbTransferMs delays each fake transferOut/transferIn/controlTransferOut, hostCallMs delays each main-thread host call',
    },
    results,
  };
  console.log(JSON.stringify(report, null, 2));
} finally {
  client?.close();
  chrome.kill('SIGKILL');
  server.close();
  await rm(profileDir, { recursive: true, force: true });
}
