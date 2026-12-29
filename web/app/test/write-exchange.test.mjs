// The compound WRITE_LBA exchange: one Worker↔main RPC for CBW + data + CSW.
//
// The first half pins usb-host.writeExchange to the exact three WebUSB
// transfers. The second half runs the real worker.js/wasm core against a
// writable fake rockusb device and inspects the host messages: one
// `writeExchange` per 64 KiB block, no 64 KiB structured-clone copy, and the
// same flash bytes the image contains.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';

import { createWebUSBHost } from '../usb-host.js';
import { createFakeRockusbDevice, createFakeUsb } from '../../../tools/fake-rockusb.mjs';
import { buildWriteBenchImage } from '../../../tools/bench-image.mjs';

const APP_DIR = new URL('../', import.meta.url);

function fakeUsbDevice() {
  return {
    vendorId: 0x2207,
    productId: 0x350b,
    usbVersionMajor: 2,
    usbVersionMinor: 0,
    usbVersionSubminor: 1,
    productName: 'sequence',
    serialNumber: 'SEQ',
    configuration: null,
    configurations: [
      {
        configurationValue: 1,
        interfaces: [
          {
            interfaceNumber: 0,
            alternates: [
              {
                alternateSetting: 0,
                interfaceClass: 0xff,
                endpoints: [
                  { endpointNumber: 1, direction: 'in', type: 'bulk', packetSize: 512 },
                  { endpointNumber: 2, direction: 'out', type: 'bulk', packetSize: 512 },
                ],
              },
            ],
          },
        ],
      },
    ],
    calls: [],
    async open() {},
    async selectConfiguration(value) {
      this.configuration = this.configurations.find((c) => c.configurationValue === value);
    },
    async claimInterface() {},
    async releaseInterface() {},
    async close() {},
    async transferOut(endpoint, data) {
      this.calls.push(['out', endpoint, data.byteLength]);
      return { status: 'ok', bytesWritten: data.byteLength };
    },
    async transferIn(endpoint, length) {
      this.calls.push(['in', endpoint, length]);
      return { status: 'ok', data: new DataView(new Uint8Array(length).fill(0x5a).buffer) };
    },
  };
}

test('writeExchange performs CBW → data → CSW as the same three WebUSB transfers', async () => {
  const device = fakeUsbDevice();
  const host = createWebUSBHost(createFakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);

  const cbw = new Uint8Array(31).fill(0x11);
  const data = new Uint8Array(64 * 1024).fill(0x22);
  const result = await host.writeExchange(1, raw.bulkOut, cbw, raw.bulkOut, data, 13);

  assert.deepEqual(device.calls, [
    ['out', raw.bulkOut, 31],
    ['out', raw.bulkOut, 64 * 1024],
    ['in', raw.bulkIn, 13],
  ]);
  assert.equal(result.bytesWritten, 64 * 1024);
  assert.equal(result.csw.byteLength, 13);
  assert.deepEqual(new Uint8Array(result.csw), new Uint8Array(13).fill(0x5a));
});

test('a stalled CBW stops readback before the data stage', async () => {
  const device = fakeUsbDevice();
  const host = createWebUSBHost(createFakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);
  device.transferOut = async (endpoint, data) => {
    device.calls.push(['out', endpoint, data.byteLength]);
    return { status: 'stall', bytesWritten: 0 };
  };

  await assert.rejects(host.writeExchange(1, raw.bulkOut, new Uint8Array(31), raw.bulkOut, new Uint8Array(512), 13), /bulk OUT/);
  assert.equal(device.calls.length, 1, 'no data stage after a failed CBW');
});

// --- whole write path through the real worker ---------------------------------

const messages = [];
let mainThreadHost = null;

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

// Stand-in for app.js: every worker postMessage is one structured-clone
// boundary, and transferred buffers really detach.
globalThis.self = {
  onmessage: null,
  postMessage(message, transfer = []) {
    let transferBytes = 0;
    for (const buf of transfer) transferBytes += buf.byteLength;
    const cloned = structuredClone(message, transfer.length ? { transfer } : undefined);
    messages.push({ ...cloned, transferBytes });
    if (cloned.type === 'host' && mainThreadHost) void handleHostCall(cloned);
  },
};

async function handleHostCall(msg) {
  const fn = mainThreadHost[msg.method];
  const reply = { type: 'host-reply', id: msg.id };
  const transfer = [];
  try {
    if (typeof fn !== 'function') throw new Error(`unknown host method ${msg.method}`);
    const value = await fn(...msg.args);
    if (value && value.data instanceof ArrayBuffer) transfer.push(value.data);
    if (value && value.csw instanceof ArrayBuffer) transfer.push(value.csw);
    reply.ok = true;
    reply.value = value;
  } catch (err) {
    reply.ok = false;
    reply.error = err?.message ?? String(err);
  }
  const cloned = structuredClone(reply, transfer.length ? { transfer } : undefined);
  await globalThis.self.onmessage({ data: cloned });
}

// worker.js fetches './wasm/rk3588.wasm' relative to itself.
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

async function waitFor(predicate, timeoutMs = 30000, what = 'message') {
  const started = Date.now();
  for (;;) {
    const found = messages.find(predicate);
    if (found) return found;
    if (Date.now() - started > timeoutMs) throw new Error(`timed out waiting for ${what}`);
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
}

test('uf-run writes a 1 MiB state item over one host RPC per 64 KiB block', async () => {
  await loaded;
  await waitFor((m) => m.type === 'ready', 20000, 'worker ready');

  const letId = (() => {
    let n = 0;
    return () => (n += 1);
  })();
  const id = letId();
  messages.length = 0;
  await globalThis.self.onmessage({ data: { type: 'image-loader', id, demo: true } });
  const loaderReply = await waitFor((m) => m.type === 'image-loader' && m.id === id, 20000, 'demo loader');
  assert.ok(loaderReply.bytes?.byteLength > 0, 'demo loader bytes arrived');
  const loader = new Uint8Array(loaderReply.bytes);

  const image = buildWriteBenchImage({ loader, stateBytes: 1 * 1024 * 1024 });
  const device = createFakeRockusbDevice({ flashSectors: 0x9000 });
  mainThreadHost = createWebUSBHost(createFakeUsb([device]));

  const runId = letId();
  messages.length = 0;
  await globalThis.self.onmessage({
    data: {
      type: 'uf-run',
      id: runId,
      file: new File([image.bytes], image.name),
      opts: { eraseTail: 'none', noReset: true, chunkSize: 1 << 20, mock: false },
    },
  });
  const result = await waitFor((m) => m.type === 'uf-result' && m.id === runId, 120000, 'uf result');
  assert.equal(result.result.ok, true, JSON.stringify(result.result.error));
  assert.equal(result.result.run.ok, true);

  const hostCalls = messages.filter((m) => m.type === 'host');
  const exchanges = hostCalls.filter((m) => m.method === 'writeExchange');
  const plainWriteCbws = hostCalls.filter(
    (m) => m.method === 'bulkOut' && m.args?.[2]?.byteLength === 31 && m.args[2][15] === 0x15,
  );
  const cswReads = hostCalls.filter(
    (m) => m.method === 'bulkIn' && m.args?.[2] === 13,
  );

  // A LOADER start resets to MASKROM first (subcode 3) and only sends
  // 0x0471/0x0472 to the bare MASKROM, never to the running loader (SIL-1445).
  assert.equal(device.resetSubcode, 3, 'the LOADER start must reset to MASKROM with subcode 3');
  assert.ok(device.stats.controlTransfersMaskrom > 0, 'Download Boot control transfers land on the MASKROM shape');
  assert.equal(exchanges.length, device.stats.writeBlocks, 'one host round trip per WRITE_LBA block');
  assert.equal(plainWriteCbws.length, 0, 'a WRITE_LBA CBW must never travel as its own RPC');
  assert.equal(
    device.stats.bulkInCsw - cswReads.length,
    exchanges.length,
    'every WRITE_LBA CSW must be answered inside writeExchange, never by its own RPC',
  );
  assert.ok(device.stats.writeBlocks >= 16, `expected at least 16 write blocks, got ${device.stats.writeBlocks}`);

  const fullBlocks = device.writes.filter((w) => w.bytes === 64 * 1024);
  assert.ok(fullBlocks.length >= 16);
  const transferredFully = exchanges.filter((m) => m.args?.[4]?.byteLength === 64 * 1024 && m.transferBytes >= 64 * 1024 + 31);
  assert.equal(
    transferredFully.length,
    fullBlocks.length,
    'every full block must transfer its 64 KiB data buffer instead of cloning it',
  );

  const want = image.bytes.slice(image.state.fileOffset, image.state.fileOffset + image.state.bytes);
  const have = device.readFlash(image.state.lba, image.state.bytes);
  assert.deepEqual(Buffer.from(have), Buffer.from(want), 'flash holds the exact state payload');
});
