// P8 end to end, without a board: the real worker, the real Go/WASM core, the
// real ext4 reader and a mock rockusb device whose READ_LBA serves a synthetic
// GPT + ext4 disk.
//
// The fixtures are made by mke2fs (pixi's e2fsprogs on Linux), so the code
// under test parses a filesystem e2fsprogs made, not one this test wrote. The
// GPT is assembled here because there is no mkfs for it; its fields and CRCs
// are the ordinary UEFI ones, and the Go side validates them independently.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile, mkdtemp, mkdir, writeFile, symlink, rm } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

import { buildMockLoader } from '../mock-loader.js';
import { createMockHost } from '../mock-host.js';
import { readZipDirectory, entryDataRange } from '../zip.js';

const APP_DIR = new URL('../', import.meta.url);
const messages = [];
let mainThreadHost = null;

// --- the page main-thread shim (same contract as app.js handleHostCall) -----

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

async function waitFor(predicate, timeoutMs = 15000, what = 'message') {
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
const DISK_GUID = guidBytes('11111111-2222-3333-4444-555566667777');

function gptEntry(index, typeGUID, firstLBA, lastLBA, name) {
  const out = new Uint8Array(128);
  out.set(typeGUID, 0);
  const unique = guidBytes(`0000000${index % 10}-0000-4000-8000-00000000000${index % 10}`);
  out.set(unique, 16);
  const view = new DataView(out.buffer);
  view.setBigUint64(32, BigInt(firstLBA), true);
  view.setBigUint64(40, BigInt(lastLBA), true);
  const units = [...name].map((ch) => ch.charCodeAt(0));
  units.forEach((unit, i) => {
    if (i < 36) view.setUint16(56 + i * 2, unit, true);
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

function buildGPTDisk(ext4Bytes) {
  const firstLBA = 2048;
  const sectors = Math.ceil(ext4Bytes.byteLength / 512);
  const lastLBA = firstLBA + sectors - 1;
  const diskSectors = lastLBA + 34;
  const disk = new Uint8Array(diskSectors * 512);

  // Protective MBR: one 0xEE partition covering the disk.
  disk[446 + 4] = 0xee;
  new DataView(disk.buffer).setUint32(446 + 8, 1, true);
  new DataView(disk.buffer).setUint32(446 + 12, diskSectors - 1, true);
  new DataView(disk.buffer).setUint16(510, 0xaa55, true);

  const entries = new Uint8Array(128 * 128);
  entries.set(gptEntry(0, LINUX_GUID, 64, 127, 'KERN-A'), 0);
  entries.set(gptEntry(1, LINUX_GUID, firstLBA, lastLBA, 'STATE'), 128);
  const entriesCRC = crc32(entries);

  disk.set(
    gptHeader({
      myLBA: 1,
      altLBA: diskSectors - 1,
      firstUsable: 34,
      lastUsable: diskSectors - 34,
      entryLBA: 2,
      entriesCRC,
    }),
    512,
  );
  disk.set(entries, 2 * 512);

  const backupEntriesLBA = diskSectors - 33;
  disk.set(entries, backupEntriesLBA * 512);
  disk.set(
    gptHeader({
      myLBA: diskSectors - 1,
      altLBA: 1,
      firstUsable: 34,
      lastUsable: diskSectors - 34,
      entryLBA: backupEntriesLBA,
      entriesCRC,
    }),
    (diskSectors - 1) * 512,
  );

  disk.set(ext4Bytes, firstLBA * 512);
  return disk;
}

function diskReader(data) {
  return {
    readLBAs(lba, sectors) {
      const off = lba * 512;
      const end = off + sectors * 512;
      if (off < 0 || end > data.byteLength) {
        throw new Error(`disk read [${off},${end}) outside ${data.byteLength} bytes`);
      }
      return data.subarray(off, end);
    },
  };
}

// --- mke2fs fixtures --------------------------------------------------------

async function makeExt4({ withLogs }) {
  const dir = await mkdtemp(join(tmpdir(), 'p8-e2e-'));
  const root = join(dir, 'root');
  await mkdir(root, { recursive: true });
  const expected = new Map();
  if (withLogs) {
    await mkdir(join(root, 'thoriumos-debug-logs/logs/chrome'), { recursive: true });
    await mkdir(join(root, 'thoriumos-debug-logs/logs/ui'), { recursive: true });
    await mkdir(join(root, 'thoriumos-debug-logs/logs/system'), { recursive: true });
    await mkdir(join(root, 'thoriumos-debug-logs/empty-dir'), { recursive: true });
    const chrome = 'chrome log line\n'.repeat(2048);
    const ui = 'ui.LATEST\n';
    const messagesText = 'kernel message\n';
    await writeFile(join(root, 'thoriumos-debug-logs/logs/chrome/chrome'), chrome);
    await writeFile(join(root, 'thoriumos-debug-logs/logs/ui/ui.LATEST'), ui);
    await writeFile(join(root, 'thoriumos-debug-logs/logs/system/messages'), messagesText);
    await symlink('logs/system/messages', join(root, 'thoriumos-debug-logs/link-to-messages'));
    expected.set('thoriumos-debug-logs/logs/chrome/chrome', chrome);
    expected.set('thoriumos-debug-logs/logs/ui/ui.LATEST', ui);
    expected.set('thoriumos-debug-logs/logs/system/messages', messagesText);
  }
  const image = join(dir, 'state.img');
  try {
    execFileSync(
      'mke2fs',
      ['-q', '-F', '-t', 'ext4', '-b', '4096', '-L', 'STATE', '-I', '256', '-d', root, image, String((16 << 20) / 4096)],
      { stdio: 'pipe' },
    );
  } catch (err) {
    await rm(dir, { recursive: true, force: true });
    if (err.code === 'ENOENT') return null;
    throw err;
  }
  const bytes = new Uint8Array(await readFile(image));
  await rm(dir, { recursive: true, force: true });
  return { bytes, expected };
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

async function logExport() {
  // Clear only the messages of this call so a stale result cannot satisfy it.
  const id = 2e6 + Math.floor(Math.random() * 1e6);
  messages.length = 0;
  await globalThis.self.onmessage({ data: { type: 'log-export', id, opts: {} } });
  const result = await waitFor((m) => m.type === 'log-export-result' && m.id === id, 30000, 'log export result');
  const error = messages.find((m) => m.type === 'error' && m.id === id);
  if (error) throw new Error(error.error);
  const events = messages.filter((m) => m.type === 'log-export-event' && m.id === id);
  return { result: result.result, events };
}

async function unzip(blob) {
  const directory = await readZipDirectory(blob);
  const out = new Map();
  for (const entry of directory.entries) {
    if (entry.dir) {
      out.set(entry.name, { dir: true });
      continue;
    }
    const range = await entryDataRange(blob, entry);
    let bytes = new Uint8Array(await blob.slice(range.dataOffset, range.dataOffset + range.dataLength).arrayBuffer());
    if (entry.method === 8) {
      // archive/zip deflates every file entry; the page's zip reader exposes
      // the raw compressed range, so decompress here exactly like a reader
      // would.
      const stream = new Blob([bytes]).stream().pipeThrough(new DecompressionStream('deflate-raw'));
      bytes = new Uint8Array(await new Response(stream).arrayBuffer());
    }
    out.set(entry.name, { dir: false, text: new TextDecoder().decode(bytes) });
  }
  return out;
}

// --- the test ---------------------------------------------------------------

test('log export over a mock rockusb device, real wasm core and real ext4', async (t) => {
  const empty = await makeExt4({ withLogs: false });
  const withLogs = await makeExt4({ withLogs: true });
  if (!empty || !withLogs) {
    t.skip('mke2fs is not available (pixi provides e2fsprogs on linux-64)');
    return;
  }

  await loaded;
  await waitFor((m) => m.type === 'ready', 15000, 'worker ready');

  const emptyDisk = buildGPTDisk(empty.bytes);
  const logsDisk = buildGPTDisk(withLogs.bytes);
  let current = diskReader(emptyDisk);
  // Swapping the disk behind one loader-mode mock keeps the session valid
  // while letting the same test see "no STATE" and "logs present".
  mainThreadHost = createMockHost({ disk: { readLBAs: (lba, sectors) => current.readLBAs(lba, sectors) } });

  const listed = await exec('ld');
  assert.equal(listed.ok, true);
  assert.match(listed.lines[0], /Maskrom/);

  // Before Download Boot the device is MASKROM, where READ_LBA is not
  // available; the export must say so instead of issuing a doomed CBW.
  const beforeBoot = await logExport();
  assert.equal(beforeBoot.result.ok, false);
  assert.equal(beforeBoot.result.error.kind, 'not-loader');

  const booted = await exec('db', buildMockLoader());
  assert.equal(booted.ok, true);
  const relisted = await exec('ld');
  assert.equal(relisted.ok, true);
  assert.match(relisted.lines[0], /Loader/);

  // The first disk has a valid ext4 STATE but no /thoriumos-debug-logs, which
  // is exactly what a freshly built image looks like.
  const noLogs = await logExport();
  assert.equal(noLogs.result.ok, false);
  assert.equal(noLogs.result.error.kind, 'no-logs');
  assert.match(noLogs.result.error.detail, /thoriumos-debug-logs/);

  // Now the disk that has the hook's directory: the full read-only export.
  current = diskReader(logsDisk);
  const exported = await logExport();
  assert.equal(exported.result.ok, true, JSON.stringify(exported.result.error));
  assert.equal(exported.result.export.files, 3);
  assert.equal(exported.result.export.symlinks, 1);
  assert.equal(exported.result.export.dirs, 6);
  assert.ok(exported.result.partition);
  assert.equal(exported.result.partition.name, 'STATE');
  assert.equal(exported.result.superblock.volumeName, 'STATE');
  assert.ok(exported.result.blob instanceof Blob);
  assert.equal(exported.result.chunkBytes, exported.result.export.zipBytes);
  assert.equal(exported.result.blob.size, exported.result.export.zipBytes);

  const entries = await unzip(exported.result.blob);
  for (const [name, want] of withLogs.expected) {
    const got = entries.get(name);
    assert.ok(got, `zip is missing ${name}`);
    assert.equal(got.text, want, `${name} content differs`);
  }
  assert.equal(entries.get('thoriumos-debug-logs/link-to-messages').text, 'logs/system/messages');
  assert.equal(entries.get('thoriumos-debug-logs/empty-dir/').dir, true);
  assert.ok(entries.has('thoriumos-debug-logs/EXPORT-INFO.txt'));

  // The export reached the device only through read-only commands.
  const cbws = mainThreadHost.inspect().cbws;
  assert.ok(cbws.some((c) => c.op === 0x14), 'no READ_LBA was issued');
  assert.deepEqual(
    [...new Set(cbws.map((c) => c.op))].filter((op) => ![0x00, 0x14, 0x1a, 0x1b, 0xaa, 0x2b].includes(op)),
    [],
    'the export issued a non-read opcode',
  );
  assert.ok(mainThreadHost.inspect().readLbas > 0);
});

test('cancelling an idle export is acknowledged without a device transfer', async (t) => {
  await loaded;
  const id = 42;
  messages.length = 0;
  await globalThis.self.onmessage({ data: { type: 'log-export-cancel', id } });
  const ack = await waitFor((m) => m.type === 'log-export-cancel' && m.id === id, 5000, 'cancel ack');
  assert.equal(ack.result.ok, true);
});
