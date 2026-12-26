// Builds a large synthetic RKFW image for the write benchmark and tests.
//
// It is the same shape as internal/imageplan.DemoImage (real header + the
// image's own loader + RKAF + trailing MD5), but the STATE payload is sized for
// a steady-state write run and every written item carries the magic the
// signature gate checks:
//   - uboot:  FIT/DTB magic
//   - KERN-A: CHROMEOS
//   - state:  ext4 superblock magic at 0x438
//
// Node-only (uses node:crypto for the trailing MD5).

import { createHash } from 'node:crypto';

const HEADER_SIZE = 0x66;
const RKAF_HEADER_SIZE = 2048;
const RKAF_ITEM_SIZE = 112;
const SECTOR = 512;
const PAGE = 2048;

const CRC_POLY = 0x04c10db7;
const CRC_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let i = 0; i < 256; i += 1) {
    let c = (i << 24) >>> 0;
    for (let bit = 0; bit < 8; bit += 1) {
      c = c & 0x80000000 ? (((c << 1) >>> 0) ^ CRC_POLY) >>> 0 : (c << 1) >>> 0;
    }
    table[i] = c >>> 0;
  }
  return table;
})();

function rockchipCrc(bytes) {
  let crc = 0;
  for (let i = 0; i < bytes.length; i += 1) {
    crc = (((crc << 8) >>> 0) ^ CRC_TABLE[((crc >>> 24) ^ bytes[i]) & 0xff]) >>> 0;
  }
  return crc >>> 0;
}

function putU32LE(buf, off, value) {
  new DataView(buf.buffer, buf.byteOffset, buf.byteLength).setUint32(off, value >>> 0, true);
}

/**
 * buildWriteBenchImage builds the synthetic image. `loader` is the RKBOOT blob
 * from the core's demo image (or any valid loader whose chip matches RK3588).
 */
export function buildWriteBenchImage({
  loader,
  stateBytes = 32 * 1024 * 1024,
  name = 'bench-update.img',
} = {}) {
  if (!(loader instanceof Uint8Array) || loader.byteLength === 0) {
    throw new Error('buildWriteBenchImage: loader bytes are required');
  }
  if (stateBytes % SECTOR !== 0) throw new Error('stateBytes must be sector aligned');
  const stateSectors = stateBytes / SECTOR;

  const cmdline =
    'CMDLINE: mtdparts=rk29xxnand:' +
    '0x00000800@0x00004000(uboot),' +
    '0x00002000@0x00004800(KERN-A),' +
    `0x${stateSectors.toString(16).padStart(8, '0')}@0x00006800(state)`;
  const paramText = new TextEncoder().encode(cmdline);
  const param = new Uint8Array(8 + paramText.length + 4);
  param.set(new TextEncoder().encode('PARM'), 0);
  putU32LE(param, 4, paramText.length);
  param.set(paramText, 8);
  putU32LE(param, 8 + paramText.length, rockchipCrc(paramText));

  const uboot = new Uint8Array(2048);
  for (let i = 0; i < uboot.length; i += 1) uboot[i] = (i * 5) & 0xff;
  uboot.set([0xd0, 0x0d, 0xfe, 0xed], 0);

  const kern = new Uint8Array(16 * 1024);
  for (let i = 0; i < kern.length; i += 1) kern[i] = (i * 11) & 0xff;
  kern.set(new TextEncoder().encode('CHROMEOS'), 0);

  const state = new Uint8Array(stateBytes);
  for (let i = 0; i < state.length; i += 1) state[i] = (i * 13) & 0xff;
  state[0x438] = 0x53;
  state[0x439] = 0xef;

  const items = [
    { name: 'parameter', lba: 0, partSize: 0x4000, data: param },
    { name: 'uboot', lba: 0x4000, partSize: 0x800, data: uboot },
    { name: 'KERN-A', lba: 0x4800, partSize: 0x2000, data: kern },
    { name: 'state', lba: 0x6800, partSize: stateSectors, data: state },
  ];

  const rkafChunks = [];
  const rkafHeader = new Uint8Array(RKAF_HEADER_SIZE);
  rkafHeader.set(new TextEncoder().encode('RKAF'), 0);
  rkafHeader.set(new TextEncoder().encode('Demo Duo'), 8);
  rkafHeader.set(new TextEncoder().encode('rockchip'), 42);
  rkafHeader.set(new TextEncoder().encode('Synthetic'), 72);
  putU32LE(rkafHeader, 132, 0x01000000);
  putU32LE(rkafHeader, 136, items.length);
  const rkafView = new DataView(rkafHeader.buffer);
  const ascii = new TextEncoder();

  let pos = RKAF_HEADER_SIZE;
  let payloadOffset = 0;
  let stateFileOffset = 0;
  for (let i = 0; i < items.length; i += 1) {
    const it = items[i];
    const slot = rkafHeader.subarray(140 + i * RKAF_ITEM_SIZE, 140 + (i + 1) * RKAF_ITEM_SIZE);
    const nameBytes = ascii.encode(it.name);
    slot.set(nameBytes, 0);
    const pathBytes = ascii.encode(`Image/${it.name}`);
    slot.set(pathBytes, 32);
    const padded = Math.ceil(it.data.length / SECTOR) * SECTOR;
    const partSize = it.partSize;
    const slotView = new DataView(slot.buffer, slot.byteOffset, slot.byteLength);
    slotView.setUint32(92, partSize, true);
    slotView.setUint32(96, pos, true);
    slotView.setUint32(100, it.lba, true);
    slotView.setUint32(104, Math.ceil(padded / PAGE), true);
    slotView.setUint32(108, it.data.length, true);
    if (it.name === 'state') stateFileOffset = HEADER_SIZE + loader.byteLength + RKAF_HEADER_SIZE + payloadOffset;
    const buf = new Uint8Array(padded);
    buf.set(it.data);
    rkafChunks.push(buf);
    pos += padded;
    payloadOffset += padded;
  }
  const rkafLen = pos;
  rkafView.setUint32(4, rkafLen, true);
  rkafChunks.unshift(rkafHeader);
  const rkafBody = new Uint8Array(rkafLen);
  let off = 0;
  for (const chunk of rkafChunks) {
    rkafBody.set(chunk, off);
    off += chunk.length;
  }
  const rkaf = new Uint8Array(rkafLen + 4);
  rkaf.set(rkafBody, 0);
  putU32LE(rkaf, rkafLen, rockchipCrc(rkafBody));

  const head = new Uint8Array(HEADER_SIZE);
  head.set(ascii.encode('RKFW'), 0);
  new DataView(head.buffer).setUint16(4, HEADER_SIZE, true);
  putU32LE(head, 6, 0x17000001);
  putU32LE(head, 10, 0x01030000);
  head[16] = 1;
  head[17] = 2;
  // Match demo.go's chip field byte-for-byte.
  head.set(ascii.encode('8853'), 21);
  putU32LE(head, 25, HEADER_SIZE);
  putU32LE(head, 29, loader.byteLength);
  putU32LE(head, 33, HEADER_SIZE + loader.byteLength);
  putU32LE(head, 37, rkaf.byteLength);

  const body = new Uint8Array(HEADER_SIZE + loader.byteLength + rkaf.byteLength);
  body.set(head, 0);
  body.set(loader, HEADER_SIZE);
  body.set(rkaf, HEADER_SIZE + loader.byteLength);
  const digest = createHash('md5').update(body).digest('hex');
  const out = new Uint8Array(body.length + digest.length);
  out.set(body, 0);
  out.set(ascii.encode(digest), body.length);
  return { bytes: out, name, state: { lba: 0x6800, bytes: stateBytes, fileOffset: stateFileOffset } };
}
