// P8 log export: the JS half that turns the core's zip stream into a file.
//
// The Go side owns ext4, GPT and the zip container; this module owns the
// browser contract (chunks, Blob, failure kinds). The tests inject a fake core
// that emits a real stored zip, so the assembled Blob can be read back with
// the page's own zip reader instead of a mock of it.

import test from 'node:test';
import assert from 'node:assert/strict';

import { hasMessage, setLocale } from '../i18n.js';
import { readZipDirectory, entryDataRange } from '../zip.js';
import {
  assembleLogZip,
  createLogExporter,
  failureKey,
  FAILURE_KINDS,
  LOG_EXPORT_DEFAULTS,
  LOG_ZIP_NAME,
} from '../log-export.js';

setLocale('zh');

// --- a minimal stored zip writer (test fixture only) ------------------------

const CRC_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let n = 0; n < 256; n += 1) {
    let c = n;
    for (let k = 0; k < 8; k += 1) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    table[n] = c >>> 0;
  }
  return table;
})();

function crc32(bytes) {
  let c = 0xffffffff;
  for (const b of bytes) c = CRC_TABLE[(c ^ b) & 0xff] ^ (c >>> 8);
  return (c ^ 0xffffffff) >>> 0;
}

function makeZip(entries) {
  const encoder = new TextEncoder();
  const fileParts = [];
  const central = [];
  let offset = 0;
  for (const entry of entries) {
    const name = encoder.encode(entry.name);
    const data = entry.data ?? new Uint8Array(0);
    const sum = crc32(data);

    const local = new Uint8Array(30 + name.length);
    const lv = new DataView(local.buffer);
    lv.setUint32(0, 0x04034b50, true);
    lv.setUint16(4, 20, true);
    lv.setUint16(6, 0x0800, true); // UTF-8 names
    lv.setUint32(14, sum, true);
    lv.setUint32(18, data.length, true);
    lv.setUint32(22, data.length, true);
    lv.setUint16(26, name.length, true);
    local.set(name, 30);
    fileParts.push(local, data);

    const cd = new Uint8Array(46 + name.length);
    const cv = new DataView(cd.buffer);
    cv.setUint32(0, 0x02014b50, true);
    cv.setUint16(4, 20, true);
    cv.setUint16(6, 20, true);
    cv.setUint16(8, 0x0800, true);
    cv.setUint32(16, sum, true);
    cv.setUint32(20, data.length, true);
    cv.setUint32(24, data.length, true);
    cv.setUint16(28, name.length, true);
    cv.setUint32(42, offset, true);
    cd.set(name, 46);
    central.push(cd);

    offset += local.length + data.length;
  }
  const cdSize = central.reduce((sum, c) => sum + c.length, 0);
  const eocd = new Uint8Array(22);
  const ev = new DataView(eocd.buffer);
  ev.setUint32(0, 0x06054b50, true);
  ev.setUint16(8, entries.length, true);
  ev.setUint16(10, entries.length, true);
  ev.setUint32(12, cdSize, true);
  ev.setUint32(16, offset, true);

  const out = new Uint8Array(offset + cdSize + eocd.length);
  let at = 0;
  for (const chunk of [...fileParts, ...central, eocd]) {
    out.set(chunk, at);
    at += chunk.length;
  }
  return out;
}

async function zipEntries(blob) {
  const directory = await readZipDirectory(blob);
  const out = new Map();
  for (const entry of directory.entries) {
    if (entry.dir) {
      out.set(entry.name, { dir: true });
      continue;
    }
    const range = await entryDataRange(blob, entry);
    const bytes = new Uint8Array(await blob.slice(range.dataOffset, range.dataOffset + range.dataLength).arrayBuffer());
    out.set(entry.name, { dir: false, data: new TextDecoder().decode(bytes) });
  }
  return out;
}

function sampleZip() {
  const encoder = new TextEncoder();
  return makeZip([
    { name: 'thoriumos-debug-logs/', data: new Uint8Array(0) },
    { name: 'thoriumos-debug-logs/logs/chrome/chrome', data: encoder.encode('chrome log line\n') },
    { name: 'thoriumos-debug-logs/logs/system/messages', data: encoder.encode('kernel message\n') },
    { name: 'thoriumos-debug-logs/empty-dir/', data: new Uint8Array(0) },
  ]);
}

function fakeCore(zip, { report = {}, chunkSize = 7, beforeResolve } = {}) {
  const calls = { opts: null, cancelled: false };
  return {
    calls,
    async logExport(opts, onEvent, onChunk) {
      calls.opts = opts;
      onEvent('event', JSON.stringify({ level: 'info', message: 'reading STATE' }));
      onEvent('progress', JSON.stringify({ phase: 'write', percent: 50, bytesDone: 1, bytesTotal: 2 }));
      for (let i = 0; i < zip.byteLength; i += chunkSize) {
        onChunk(zip.subarray(i, Math.min(zip.byteLength, i + chunkSize)));
      }
      if (beforeResolve) await beforeResolve(calls);
      return JSON.stringify({
        ok: true,
        export: { zipBytes: zip.byteLength, files: 2, dirs: 2, totalBytes: 28 },
        durationMs: 12,
        ...report,
      });
    },
    async logExportCancel() {
      calls.cancelled = true;
      return JSON.stringify({ ok: true });
    },
  };
}

// --- tests ------------------------------------------------------------------

test('the core stream is assembled into a readable zip', async () => {
  const zip = sampleZip();
  const events = [];
  const exporter = createLogExporter({ core: fakeCore(zip) });
  const result = await exporter.run({}, { onEvent: (kind, payload) => events.push({ kind, payload }) });

  assert.equal(result.ok, true);
  assert.ok(result.blob instanceof Blob);
  assert.equal(result.chunkBytes, zip.byteLength);
  assert.equal(result.zipBytes, zip.byteLength);
  assert.equal(result.blob.size, zip.byteLength);
  assert.equal(result.chunkCount > 5, true, 'the stream must be chunked, not one buffer');

  // The default root and limits were sent to the core.
  assert.equal(result.blob.type, 'application/zip');
  assert.equal(exporter.running, false);

  const entries = await zipEntries(result.blob);
  assert.deepEqual([...entries.keys()].sort(), [
    'thoriumos-debug-logs/',
    'thoriumos-debug-logs/empty-dir/',
    'thoriumos-debug-logs/logs/chrome/chrome',
    'thoriumos-debug-logs/logs/system/messages',
  ]);
  assert.equal(entries.get('thoriumos-debug-logs/logs/chrome/chrome').data, 'chrome log line\n');
  assert.equal(entries.get('thoriumos-debug-logs/logs/system/messages').data, 'kernel message\n');
  assert.equal(entries.get('thoriumos-debug-logs/empty-dir/').dir, true);

  // Progress and event messages reach the page in order, chunk notices last.
  assert.deepEqual(events.slice(0, 2).map((e) => e.kind), ['event', 'progress']);
  assert.equal(events.at(-1).kind, 'chunk');
  assert.equal(events.some((e) => e.kind === 'chunk' && e.payload.bytes > 0), true);
});

test('the defaults are what the Go side documents', () => {
  assert.equal(LOG_EXPORT_DEFAULTS.root, '/thoriumos-debug-logs');
  assert.equal(LOG_ZIP_NAME, 'thoriumos-logs.zip');
  assert.equal(LOG_EXPORT_DEFAULTS.maxFileBytes, 256 * 1024 * 1024);
  assert.equal(LOG_EXPORT_DEFAULTS.maxTotalBytes, 1024 * 1024 * 1024);
});

test('run() passes the defaults through to the core', async () => {
  const core = fakeCore(sampleZip());
  const exporter = createLogExporter({ core });
  await exporter.run({});
  assert.equal(core.calls.opts.root, LOG_EXPORT_DEFAULTS.root);
  assert.equal(core.calls.opts.maxFileBytes, LOG_EXPORT_DEFAULTS.maxFileBytes);
});

test('a classified failure has no blob and a translatable reason', async () => {
  const core = {
    async logExport() {
      return JSON.stringify({
        ok: false,
        error: { kind: 'no-logs', message: '/thoriumos-debug-logs is missing', detail: '/thoriumos-debug-logs: not found' },
      });
    },
    async logExportCancel() {},
  };
  const exporter = createLogExporter({ core });
  const result = await exporter.run();
  assert.equal(result.ok, false);
  assert.equal(result.blob, null);
  assert.equal(failureKey(result.error.kind), 'logexport.reason.no-logs');
  assert.equal(hasMessage(failureKey(result.error.kind)), true);
});

test('every failure kind has copy in both languages', () => {
  setLocale('zh');
  for (const kind of FAILURE_KINDS) {
    assert.equal(hasMessage(failureKey(kind)), true, `zh has no message for ${kind}`);
  }
  setLocale('en');
  for (const kind of FAILURE_KINDS) {
    assert.equal(hasMessage(failureKey(kind)), true, `en has no message for ${kind}`);
  }
  setLocale('zh');
  assert.equal(failureKey('not-a-kind'), 'logexport.reason.internal');
});

test('an incomplete zip stream is reported instead of downloaded', async () => {
  const zip = sampleZip();
  // The core claims more bytes than it streamed.
  const core = fakeCore(zip, { report: { export: { zipBytes: zip.byteLength + 10, files: 1 } } });
  const exporter = createLogExporter({ core });
  const result = await exporter.run();
  assert.equal(result.ok, false);
  assert.equal(result.blob, null);
  assert.equal(result.error.kind, 'internal');
  assert.match(result.error.detail, /received \d+ of \d+ bytes/);
});

test('cancel reaches the core and the cancelled report is surfaced', async () => {
  let release;
  const blocked = new Promise((resolve) => {
    release = resolve;
  });
  const core = {
    calls: { cancelled: false },
    async logExport(opts, onEvent, onChunk) {
      onChunk(new Uint8Array([1, 2, 3]));
      await blocked;
      return JSON.stringify({ ok: false, error: { kind: 'cancelled', message: 'cancelled' } });
    },
    async logExportCancel() {
      this.calls.cancelled = true;
      release();
      return JSON.stringify({ ok: true });
    },
  };
  const exporter = createLogExporter({ core });
  const running = exporter.run();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(exporter.running, true);
  exporter.cancel();
  const result = await running;
  assert.equal(core.calls.cancelled, true);
  assert.equal(result.ok, false);
  assert.equal(result.blob, null);
  assert.equal(failureKey(result.error.kind), 'logexport.reason.cancelled');
  assert.equal(exporter.running, false);
});

test('a core rejection propagates and clears the running flag', async () => {
  const core = {
    async logExport() {
      throw new Error('core is not ready');
    },
    async logExportCancel() {},
  };
  const exporter = createLogExporter({ core });
  await assert.rejects(() => exporter.run(), /core is not ready/);
  assert.equal(exporter.running, false);
});

test('a second run while one is in flight is refused', async () => {
  let release;
  const core = {
    async logExport() {
      await new Promise((resolve) => {
        release = resolve;
      });
      return JSON.stringify({ ok: true, export: { zipBytes: 0 } });
    },
    async logExportCancel() {},
  };
  const exporter = createLogExporter({ core });
  const first = exporter.run();
  await assert.rejects(() => exporter.run(), /already running/);
  release();
  await first;
});

test('a missing or broken core is a page error, not a device error', async () => {
  await assert.rejects(() => createLogExporter({ core: null }).run(), /not available in this core/);
  await assert.rejects(() => createLogExporter({ core: {} }).run(), /not available in this core/);
  // cancel() on a core without the method is a no-op, not a crash.
  assert.doesNotThrow(() => createLogExporter({ core: {} }).cancel());
});

test('assembleLogZip drops empty chunks and returns null for nothing', () => {
  assert.equal(assembleLogZip([]), null);
  assert.equal(assembleLogZip(null), null);
  assert.equal(assembleLogZip([new Uint8Array(0)]), null);
  const blob = assembleLogZip([new Uint8Array([1, 2]), new Uint8Array([3])]);
  assert.equal(blob.size, 3);
});
