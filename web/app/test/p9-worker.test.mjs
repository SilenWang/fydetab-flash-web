// P9 end to end, without a board: the real worker, the real Go/WASM core and a
// mock rockusb device that answers READ_LBA from a synthetic disk with the
// loader's 32 MiB read window (at and above it: 0xCC erase fill).
//
// It covers both page entry points: the diagnostics sweep (window boundary,
// capability bits, full GPT dump, suggested region) and the low-LBA dump read
// (scan, explicit LBA, sha256 verification, corrupt/no-dump classification),
// and asserts every CBW the core issued was a read-only opcode.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { createHash } from 'node:crypto';
import { fileURLToPath } from 'node:url';

import { buildMockLoader } from '../mock-loader.js';
import { createMockHost } from '../mock-host.js';

const APP_DIR = new URL('../', import.meta.url);
const messages = [];
let mainThreadHost = null;

globalThis.self = {
  onmessage: null,
  postMessage(message) {
    messages.push(message);
    if (message.type !== 'host' || !mainThreadHost) return;
    const fn = mainThreadHost[message.method];
    Promise.resolve()
      .then(() => fn(...message.args))
      .then(
        (value) => globalThis.self.onmessage({ data: { type: 'host-reply', id: message.id, ok: true, value } }),
        (err) => globalThis.self.onmessage({ data: { type: 'host-reply', id: message.id, ok: false, error: err.message } }),
      );
  },
};

globalThis.fetch = async (input) => {
  const url = new URL(input, APP_DIR);
  if (url.protocol !== 'file:') throw new Error(`unexpected fetch ${url}`);
  const bytes = await readFile(fileURLToPath(url));
  return {
    ok: true,
    status: 200,
    statusText: 'OK',
    async arrayBuffer() {
      return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
    },
  };
};

const loaded = import('../worker.js');

async function waitFor(predicate, timeoutMs = 20000, what = 'message') {
  const started = Date.now();
  for (;;) {
    const found = messages.find(predicate);
    if (found) return found;
    if (Date.now() - started > timeoutMs) throw new Error(`timed out waiting for ${what}`);
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
}

function toArrayBuffer(bytes) {
  return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
}

// --- GPT + disk -------------------------------------------------------------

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

function guidBytes(text) {
  const hex = text.replace(/-/g, '');
  const raw = new Uint8Array(hex.length / 2);
  for (let i = 0; i < raw.length; i += 1) raw[i] = parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  const out = new Uint8Array(16);
  out.set([raw[3], raw[2], raw[1], raw[0], raw[5], raw[4], raw[7], raw[6]], 0);
  out.set(raw.subarray(8), 8);
  return out;
}

const LINUX_GUID = guidBytes('0fc63daf-8483-4772-8e79-3d69d8477de4');
const KERN_GUID = guidBytes('fe3a2a5d-4f32-41a7-b725-accc3285a309');
const DISK_GUID = guidBytes('aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee');

const WINDOW = 0x10000; // 32 MiB in sectors
const DISK_SECTORS = 0x20000;

function gptEntry(index, typeGUID, firstLBA, lastLBA, name) {
  const out = new Uint8Array(128);
  out.set(typeGUID, 0);
  out.set(guidBytes(`0000000${index % 10}-0000-4000-8000-00000000000${index % 10}`), 16);
  const view = new DataView(out.buffer);
  view.setBigUint64(32, BigInt(firstLBA), true);
  view.setBigUint64(40, BigInt(lastLBA), true);
  [...name].forEach((ch, i) => {
    if (i < 36) view.setUint16(56 + i * 2, ch.charCodeAt(0), true);
  });
  return out;
}

function gptHeader({ myLBA, altLBA, firstUsable, lastUsable, entryLBA, entriesCRC }) {
  const out = new Uint8Array(512);
  const view = new DataView(out.buffer);
  out.set(new TextEncoder().encode('EFI PART'), 0);
  view.setUint32(8, 0x00010000, true);
  view.setUint32(12, 92, true);
  view.setBigUint64(24, BigInt(myLBA), true);
  view.setBigUint64(32, BigInt(altLBA), true);
  view.setBigUint64(40, BigInt(firstUsable), true);
  view.setBigUint64(48, BigInt(lastUsable), true);
  out.set(DISK_GUID, 56);
  view.setBigUint64(72, BigInt(entryLBA), true);
  view.setUint32(80, 128, true);
  view.setUint32(84, 128, true);
  view.setUint32(88, entriesCRC, true);
  view.setUint32(16, crc32(out.subarray(0, 92)), true);
  return out;
}

// Device shape since P16: uboot starts at LBA 16384, so the free run inside the
// 32 MiB window is LBA 34..16383 while the BootROM IDB occupies LBA 64..639.
// The P16 collector therefore writes the dump at LBA 640..16383.
const P16_DUMP_LBA = 640;

function buildP9Disk(payload, { capacity = 0x4000 } = {}) {
  const disk = new Uint8Array(DISK_SECTORS * 512);
  const view = new DataView(disk.buffer);
  disk[446 + 4] = 0xee;
  view.setUint32(446 + 8, 1, true);
  view.setUint32(446 + 12, DISK_SECTORS - 1, true);
  view.setUint16(510, 0xaa55, true);

  const entries = new Uint8Array(128 * 128);
  entries.set(gptEntry(0, KERN_GUID, 16384, 65599, 'uboot'), 0);
  entries.set(gptEntry(1, KERN_GUID, 69632, 69632 + 299, 'KERN-A'), 128);
  entries.set(gptEntry(2, LINUX_GUID, 73728, DISK_SECTORS - 34, 'STATE'), 256);
  const entriesCRC = crc32(entries);

  disk.set(gptHeader({ myLBA: 1, altLBA: DISK_SECTORS - 1, firstUsable: 34, lastUsable: DISK_SECTORS - 34, entryLBA: 2, entriesCRC }), 512);
  disk.set(entries, 2 * 512);
  const backupEntriesLBA = DISK_SECTORS - 33;
  disk.set(entries, backupEntriesLBA * 512);
  disk.set(
    gptHeader({
      myLBA: DISK_SECTORS - 1, altLBA: 1, firstUsable: 34, lastUsable: DISK_SECTORS - 34,
      entryLBA: backupEntriesLBA, entriesCRC,
    }),
    (DISK_SECTORS - 1) * 512,
  );

  // A pre-P16 dump header at LBA 34 whose payload was overwritten by the
  // restored IDB (LBA 64..591): its header CRC is valid but its payload is not.
  const legacyPayload = new Uint8Array(600 * 512).fill(0x4f);
  disk.set(p9Container(legacyPayload, 0x800000), 34 * 512);
  const idb = new Uint8Array(528 * 512);
  idb.set(new TextEncoder().encode('RKNS'), 0);
  for (let i = 4; i < idb.length; i += 1) idb[i] = (i * 31 + 7) & 0xff;
  disk.set(idb, 64 * 512);

  // The usable P16 dump above the IDB reservation.
  disk.set(p9Container(payload, capacity), P16_DUMP_LBA * 512);
  return { disk, backups: { entriesLBA: backupEntriesLBA } };
}

// p9Container builds the same 512-byte header + payload layout the Go writer
// produces, so the reader is tested against the real format rather than a
// convenient stub.
function p9Container(payload, capacity) {
  const header = new Uint8Array(512);
  const view = new DataView(header.buffer);
  header.set(new TextEncoder().encode('THORLBD1'), 0);
  view.setUint32(8, 1, true);
  view.setUint32(12, 0, true);
  view.setBigUint64(16, BigInt(payload.byteLength), true);
  header.set(createHash('sha256').update(payload).digest(), 24);
  view.setBigUint64(56, BigInt(capacity), true);
  view.setBigUint64(64, 1700000000n, true);
  header.set(new TextEncoder().encode('p9-e2e'), 72);
  view.setUint32(104, crc32(header.subarray(0, 104)), true);
  const out = new Uint8Array(512 + payload.byteLength);
  out.set(header, 0);
  out.set(payload, 512);
  return out;
}

// diskReader reproduces the loader: reads below 32 MiB return the disk bytes,
// reads at or above it (and the tail of a crossing read) return 0xCC.
function diskReader(disk) {
  return {
    readLBAs(lba, sectors) {
      const out = new Uint8Array(sectors * 512);
      const start = lba * 512;
      const end = start + sectors * 512;
      if (lba >= WINDOW) {
        out.fill(0xcc);
        return out;
      }
      const readableEnd = Math.min(end, WINDOW * 512, disk.byteLength);
      if (readableEnd > start) out.set(disk.subarray(start, readableEnd), 0);
      if (readableEnd < end) out.fill(0xcc, readableEnd - start);
      return out;
    },
  };
}

// --- worker driving ---------------------------------------------------------

async function exec(line, loader) {
  const id = 1e6 + messages.length;
  await globalThis.self.onmessage({
    data: { type: 'exec', id, line, loader: loader ? toArrayBuffer(loader) : undefined, loaderName: 'mock loader' },
  });
  const result = messages.find((m) => m.type === 'result' && m.id === id);
  if (result) return result.result;
  const error = messages.find((m) => m.type === 'error' && m.id === id);
  throw new Error(error ? error.error : `no result for ${line}`);
}

async function callP9(type, opts, resultType) {
  messages.length = 0;
  const id = 3e6 + Math.floor(Math.random() * 1e6);
  await globalThis.self.onmessage({ data: { type, id, opts } });
  const result = await waitFor((m) => m.type === resultType && m.id === id, 60000, `${type} result`);
  const error = messages.find((m) => m.type === 'error' && m.id === id);
  if (error) throw new Error(error.error);
  const events = messages.filter((m) => m.type === 'p9-event' && m.id === id);
  return { result: result.result, events };
}

test('P9 diagnostics and low-LBA dump over a mock 32 MiB window', async (t) => {
  await loaded;
  await waitFor((m) => m.type === 'ready', 15000, 'worker ready');

  const payload = new TextEncoder().encode(
    'P9 dump payload\n'.repeat(40) + 'logs/ui/ui.LATEST content\n',
  );
  const { disk } = buildP9Disk(payload);
  mainThreadHost = createMockHost({ disk: diskReader(disk) });

  const listed = await exec('ld');
  assert.equal(listed.ok, true);
  assert.match(listed.lines[0], /Maskrom/);

  // Before Download Boot: MASKROM, so READ_LBA is refused with a clear reason.
  const before = await callP9('p9-diag', {}, 'p9-diag-result');
  assert.equal(before.result.ok, false);
  assert.equal(before.result.error.kind, 'not-loader');

  const booted = await exec('db', buildMockLoader());
  assert.equal(booted.ok, true);
  const relisted = await exec('ld');
  assert.match(relisted.lines[0], /Loader/);

  // 1) Diagnostics: boundary, capability bits and the full GPT dump.
  const diag = await callP9('p9-diag', { lengthTests: true }, 'p9-diag-result');
  assert.equal(diag.result.ok, true, JSON.stringify(diag.result.error));
  assert.equal(diag.result.device.mode, 'LOADER');
  assert.ok(diag.result.capability);
  assert.equal(diag.result.capability.readLBA, true);
  assert.equal(diag.result.capability.directLBA, true);
  assert.ok(diag.result.testUnitReady);

  const boundary = diag.result.scan.boundary;
  assert.equal(boundary.boundaryFound, true);
  assert.equal(boundary.lastReadableLba, 0xffff);
  assert.equal(boundary.firstFailingLba, 0x10000);
  assert.equal(boundary.firstFailingStatus, 'erase-fill');
  assert.equal(boundary.windowSectors, 0x10000);
  const crossing = diag.result.scan.lengthTests.find((lt) => lt.label === 'read-8-sectors-at-last-readable');
  assert.equal(crossing.prefixReadableBytes, 512);

  const probes = Object.fromEntries(diag.result.probes.map((p) => [p.label, p.status]));
  assert.equal(probes['gpt-header'], 'data');
  // Unallocated sectors are still readable; only 0xCC means "outside the window".
  assert.equal(probes['window-last-0xffff'], 'all-zero');
  assert.equal(probes['window-over-0x10000'], 'erase-fill');
  assert.equal(probes['state-board-0xb02040'], 'erase-fill');

  assert.equal(diag.result.gpt.entries.length, 3);
  assert.deepEqual(
    diag.result.gpt.freeRunsInWindow.map((r) => [r.firstLba, r.lastLba]),
    [[34, 16383]],
  );
  assert.equal(diag.result.suggestedRegion.lba, P16_DUMP_LBA);
  assert.equal(diag.result.suggestedRegion.sectors, 16384 - P16_DUMP_LBA);
  assert.equal(diag.result.preliminaryRegion.lba, 34);
  assert.ok(diag.events.some((e) => e.payload?.tag === 'window'));

  // 2) Low-LBA dump: auto-scan skips the corrupt legacy header at LBA 34 and
  // finds the usable P16 container at LBA 640.
  const scanned = await callP9('p9-lbdump', {}, 'p9-lbdump-result');
  assert.equal(scanned.result.ok, true, JSON.stringify(scanned.result.error));
  assert.equal(scanned.result.location.lba, P16_DUMP_LBA);
  assert.equal(scanned.result.location.method, 'scan');
  assert.equal(scanned.result.report.payloadBytes, payload.byteLength);
  assert.equal(scanned.result.report.payloadSha256, createHash('sha256').update(payload).digest('hex'));
  assert.equal(scanned.result.blob.size, payload.byteLength);
  assert.deepEqual(new Uint8Array(await scanned.result.blob.arrayBuffer()), payload);

  // 3) An explicit LBA skips the scan.
  const explicit = await callP9('p9-lbdump', { lba: P16_DUMP_LBA }, 'p9-lbdump-result');
  assert.equal(explicit.result.ok, true);
  assert.equal(explicit.result.location.method, 'explicit');
  assert.equal(explicit.result.blob.size, payload.byteLength);

  // 4) Only the legacy header left: the scan reports it as corrupt (the old
  // payload was overwritten by the IDB), not as a usable dump. Once both
  // headers are wiped it is classified as "no dump".
  disk.fill(0, P16_DUMP_LBA * 512, (P16_DUMP_LBA + 1) * 512);
  const legacyOnly = await callP9('p9-lbdump', {}, 'p9-lbdump-result');
  assert.equal(legacyOnly.result.ok, false);
  assert.equal(legacyOnly.result.error.kind, 'dump-corrupt');
  assert.match(legacyOnly.result.error.message, /LBA 34/);
  disk.fill(0, 34 * 512, 35 * 512);
  const empty = await callP9('p9-lbdump', {}, 'p9-lbdump-result');
  assert.equal(empty.result.ok, false);
  assert.equal(empty.result.error.kind, 'no-dump');

  // 5) A flipped payload byte fails the sha256 check.
  disk.set(p9Container(payload, 0x4000), P16_DUMP_LBA * 512);
  disk[P16_DUMP_LBA * 512 + 512 + 3] ^= 0xff;
  const corrupt = await callP9('p9-lbdump', { lba: P16_DUMP_LBA }, 'p9-lbdump-result');
  assert.equal(corrupt.result.ok, false);
  assert.equal(corrupt.result.error.kind, 'dump-corrupt');

  // Every CBW the core issued during P9 was read-only.
  const ops = [...new Set(mainThreadHost.inspect().cbws.map((c) => c.op))];
  assert.ok(ops.includes(0x14), 'no READ_LBA was issued');
  assert.deepEqual(ops.filter((op) => ![0x00, 0x14, 0x1a, 0x1b, 0xaa, 0x2b].includes(op)), []);
  t.diagnostic(`P9 read-only opcodes: ${ops.map((op) => `0x${op.toString(16)}`).join(', ')}`);
});
