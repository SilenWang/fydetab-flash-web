// P9 module tests: the diag/dump wrapper in isolation (no wasm, no device).

import test from 'node:test';
import assert from 'node:assert/strict';

import {
  DIAG_DEFAULTS,
  DIAG_REPORT_NAME,
  FAILURE_KINDS,
  LBDUMP_DEFAULTS,
  LBDUMP_NAME,
  assembleDump,
  createP9Engine,
  failureKey,
  parseLBA,
} from '../p9.js';

test('parseLBA accepts decimal and hex, and distinguishes empty from invalid', () => {
  assert.equal(parseLBA(''), null);
  assert.equal(parseLBA('   '), null);
  assert.equal(parseLBA(undefined), null);
  assert.equal(parseLBA('34'), 34);
  assert.equal(parseLBA(' 0x22 '), 0x22);
  assert.equal(parseLBA('0X10000'), 0x10000);
  assert.equal(parseLBA('abc'), undefined);
  assert.equal(parseLBA('-1'), undefined);
  assert.equal(parseLBA('0x'), undefined); // Number.parseInt('0x', 16) is NaN
});

test('failureKey maps every known kind and falls back to internal', () => {
  for (const kind of FAILURE_KINDS) {
    assert.equal(failureKey(kind), `p9.reason.${kind}`);
  }
  assert.equal(failureKey('nonsense'), 'p9.reason.internal');
  assert.equal(failureKey(undefined), 'p9.reason.internal');
});

test('assembleDump returns null for no chunks and a Blob otherwise', () => {
  assert.equal(assembleDump([]), null);
  assert.equal(assembleDump([new Uint8Array(0)]), null);
  const blob = assembleDump([new Uint8Array([1, 2]), new Uint8Array([3])]);
  assert.equal(blob.size, 3);
  assert.equal(blob.type, 'application/gzip');
});

test('runDiag sends the defaults and returns the parsed report', async () => {
  const calls = [];
  const core = {
    async p9Diag(opts) {
      calls.push(opts);
      return JSON.stringify({ ok: true, gpt: { entries: [] } });
    },
  };
  const engine = createP9Engine({ core });
  const report = await engine.runDiag({ lengthTests: false });
  assert.equal(report.ok, true);
  assert.deepEqual(calls, [{ ...DIAG_DEFAULTS, lengthTests: false }]);
  assert.equal(engine.running, false);
});

test('a second operation is refused while one is running', async () => {
  let release;
  const gate = new Promise((resolve) => {
    release = resolve;
  });
  const core = {
    async p9Diag() {
      await gate;
      return '{"ok":true}';
    },
  };
  const engine = createP9Engine({ core });
  const first = engine.runDiag();
  assert.equal(engine.running, true);
  await assert.rejects(() => engine.runDiag(), /already running/);
  release();
  await first;
  assert.equal(engine.running, false);
});

test('a missing core is a rejection, not a fake report', async () => {
  const engine = createP9Engine({});
  await assert.rejects(() => engine.runDiag(), /not available/);
  await assert.rejects(() => engine.readDump(), /not available/);
});

test('readDump streams chunks, forwards events and assembles the payload', async () => {
  const events = [];
  const core = {
    async p9ReadDump(opts, onEvent, onChunk) {
      onEvent('event', JSON.stringify({ level: 'info', message: 'found' }));
      onEvent('progress', JSON.stringify({ phase: 'read', percent: 50, bytesDone: 2, bytesTotal: 4 }));
      onChunk(new Uint8Array([1, 2]));
      onChunk(new Uint8Array([3, 4]));
      return JSON.stringify({
        ok: true,
        report: { payloadBytes: 4, payloadSha256: 'abc' },
        location: { lba: 34 },
      });
    },
  };
  const engine = createP9Engine({ core });
  const result = await engine.readDump({}, { onEvent: (kind, payload) => events.push({ kind, payload }) });
  assert.equal(result.ok, true);
  assert.equal(result.chunkBytes, 4);
  assert.equal(result.chunkCount, 2);
  assert.equal(result.blob.size, 4);
  assert.equal(events[0].kind, 'event');
  assert.equal(events[1].payload.percent, 50);
  assert.equal(events.filter((e) => e.kind === 'chunk').length, 2);
  assert.equal(engine.running, false);
});

test('readDump reports an incomplete stream instead of a broken archive', async () => {
  const core = {
    async p9ReadDump(_opts, _onEvent, onChunk) {
      onChunk(new Uint8Array([1, 2]));
      return JSON.stringify({ ok: true, report: { payloadBytes: 10 } });
    },
  };
  const engine = createP9Engine({ core });
  const result = await engine.readDump();
  assert.equal(result.ok, false);
  assert.equal(result.blob, null);
  assert.equal(result.error.kind, 'dump-corrupt');
  assert.match(result.error.detail, /2 of 10/);
});

test('defaults and file names are what the page downloads', () => {
  assert.equal(DIAG_REPORT_NAME, 'thoriumos-diag.json');
  assert.equal(LBDUMP_NAME, 'thoriumos-lbdump.tar.gz');
  assert.equal(DIAG_DEFAULTS.windowSectors, 0x10000);
  assert.equal(LBDUMP_DEFAULTS.lba, 0);
});
