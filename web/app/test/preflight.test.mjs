// The pre-flight checklist and the "no CBW before db" gate.
//
// These tests pin the two rules that cost real hardware attempts: a loader that
// is not the image's own is refused, and a read command cannot be sent from a
// bare maskrom before Download Boot.

import test from 'node:test';
import assert from 'node:assert/strict';

// The checks below assert the Chinese copy, so pin the language instead of
// depending on the machine's navigator.languages.
import { setLocale } from '../i18n.js';

setLocale('zh');

import {
  evaluatePreflight,
  readOnlyGate,
  isMaskrom,
  isLoader,
  isADB,
  deviceMode,
  currentDevice,
  formatBytes,
  CHECK_MASKROM,
  CHECK_LOADER,
  CHECK_PLAN,
  CHECK_FIRST_COMMAND,
  CHECK_IMAGE,
} from '../preflight.js';

const maskrom = {
  devNo: 1,
  vendorId: 0x2207,
  productId: 0x350b,
  bcdUSB: 0x0200,
  mode: 'MASKROM',
  modeLabel: 'Maskrom',
};

const loaderDevice = { ...maskrom, devNo: 2, bcdUSB: 0x0201, mode: 'LOADER', modeLabel: 'Loader' };

const goodLoader = {
  source: 'image',
  chip: 'RK3588',
  imageChip: 'RK3588',
  chipCheck: 'ok',
  length: 422336,
  sha256: '24c1d188aabbccddeeff00112233445566778899aabbccddeeff001122334455',
  buildTime: '2024-09-06 12:34:56 UTC',
};

const badLoader = { ...goodLoader, chip: 'RK3566', chipCheck: 'mismatch' };

const facts = {
  chip: 'RK3588',
  items: 7,
  totalBytes: 1 << 30,
  uncoveredBytes: 4 << 30,
  uncoveredTails: 1,
  uncoveredParts: 'state',
  eraseMode: 'none',
};

function byId(result, id) {
  return result.items.find((item) => item.id === id);
}

// M4b added one gate: the image must have been verified before the write
// button unlocks. Tests that are not about that rule get a full verdict
// injected; the ones that are pass `verification: null` / a failed verdict.
const verified = {
  level: 'full-ok',
  status: 'passed',
  allowsWrite: true,
  full: true,
  summary: '完整校验 · 9/9 项通过',
};

const preflight = (input) => evaluatePreflight({ verification: verified, ...input });

test('mode helpers follow the bcdUSB bit-0 convention', () => {
  assert.equal(isMaskrom(maskrom), true);
  assert.equal(isMaskrom(loaderDevice), false);
  assert.equal(isLoader(loaderDevice), true);
  assert.equal(isMaskrom({ ...maskrom, bcdUSB: 0x0201 }), false);
  assert.equal(currentDevice([maskrom], null)?.devNo, 1);
  assert.equal(currentDevice([maskrom, loaderDevice], null), null);
  assert.equal(currentDevice([maskrom, loaderDevice], 2)?.devNo, 2);
});

test('a bare maskrom may not send any CBW before db', () => {
  const gate = readOnlyGate({ device: maskrom, dbDone: false });
  assert.equal(gate.enabled, false);
  assert.match(gate.reason, /第一条命令必须是 db/);
  assert.match(gate.reason, /弄脏/);

  // The same board after Download Boot is safe to read.
  assert.equal(readOnlyGate({ device: loaderDevice, dbDone: true }).enabled, true);
  // No device at all: still closed, with a different reason.
  assert.equal(readOnlyGate({ device: null, dbDone: false }).enabled, false);
});

test('the checklist passes only when every pre-flight fact holds', () => {
  const result = preflight({
    devices: [maskrom],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
    dbDone: false,
  });
  assert.equal(result.ready, true);
  assert.equal(result.canWrite, true);
  assert.equal(result.canDb, true);
  assert.equal(result.readOnly.enabled, false, 'maskrom read-only must stay disabled');
  assert.equal(byId(result, CHECK_MASKROM).status, 'pass');
  assert.equal(byId(result, CHECK_LOADER).status, 'pass');
  assert.equal(byId(result, CHECK_PLAN).status, 'pass');
  assert.equal(byId(result, CHECK_FIRST_COMMAND).status, 'pass');
  assert.match(byId(result, CHECK_PLAN).detail, /state/);
  assert.match(byId(result, CHECK_PLAN).detail, /none/);
});

test('the Go device state (numeric mode + modeLabel) passes the same gates', () => {
  // internal/device serialises MediaMode as a number and adds modeLabel; the
  // page used to read only `mode`, so a real Loader board looked like neither
  // maskrom nor LOADER and the write button never unlocked.
  const realLoader = {
    devNo: 1,
    vendorId: 0x2207,
    productId: 0x350b,
    bcdUSB: 0x0201,
    mode: 2,
    modeLabel: 'Loader',
  };
  assert.equal(isLoader(realLoader), true);
  assert.equal(isMaskrom(realLoader), false);
  const result = preflight({
    devices: [realLoader],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
  });
  assert.equal(result.ready, true);
  assert.equal(result.canWrite, true);
  assert.equal(result.canDb, false);
  assert.equal(result.readOnly.enabled, true);
  assert.equal(byId(result, CHECK_MASKROM).status, 'pass');
  assert.equal(byId(result, CHECK_FIRST_COMMAND).status, 'pass');

  const realMaskrom = { ...realLoader, bcdUSB: 0x0200, mode: 1, modeLabel: 'Maskrom' };
  assert.equal(isMaskrom(realMaskrom), true);
  assert.equal(isLoader(realMaskrom), false);

  // 2207:0006 serialises as mode 3 + label ADB: not a flash mode, and the
  // checklist must say why rather than pretend it is LOADER (SIL-1469).
  const adb = { devNo: 1, vendorId: 0x2207, productId: 0x0006, bcdUSB: 0x0200, mode: 3, modeLabel: 'ADB' };
  assert.equal(deviceMode(adb), 'ADB');
  assert.equal(isADB(adb), true);
  assert.equal(isLoader(adb), false);
  assert.equal(isMaskrom(adb), false);
  const blocked = preflight({
    devices: [adb],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
  });
  assert.equal(blocked.ready, false);
  assert.equal(blocked.canWrite, false);
  assert.equal(blocked.canDb, false);
  assert.ok(blocked.blocking.includes(CHECK_MASKROM));
  assert.match(byId(blocked, CHECK_MASKROM).detail, /0x0006|0006/);
  assert.match(byId(blocked, CHECK_MASKROM).detail, /ADB/);
  assert.equal(blocked.readOnly.enabled, false);
  assert.match(blocked.readOnly.reason, /ADB/);
});

test('a loader built for another chip blocks the write', () => {
  const result = preflight({
    devices: [maskrom],
    current: 1,
    loader: badLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
  });
  assert.equal(result.ready, false);
  assert.equal(result.canWrite, false);
  assert.equal(result.canDb, false);
  assert.ok(result.blocking.includes(CHECK_LOADER));
  assert.ok(result.blocking.includes(CHECK_FIRST_COMMAND));
  assert.match(byId(result, CHECK_LOADER).detail, /index 0/);
});

test('an uncovered tail is not silently erased', () => {
  const unconfirmed = preflight({
    devices: [maskrom],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: false,
  });
  assert.equal(unconfirmed.ready, false);
  assert.ok(unconfirmed.blocking.includes(CHECK_PLAN));
  assert.match(byId(unconfirmed, CHECK_PLAN).detail, /显式选择/);

  // The choice itself is free; the confirmation is what makes it explicit.
  const confirmed = preflight({
    devices: [maskrom],
    current: 1,
    loader: goodLoader,
    facts: { ...facts, eraseMode: 'fill' },
    eraseMode: 'fill',
    eraseConfirmed: true,
  });
  assert.equal(confirmed.ready, true);
  assert.match(byId(confirmed, CHECK_PLAN).detail, /fill/);
});

test('without a plan or a device the checklist stays pending, not failed', () => {
  const result = preflight({ devices: [], current: null });
  assert.equal(result.ready, false);
  assert.equal(result.canWrite, false);
  assert.equal(byId(result, CHECK_MASKROM).status, 'pending');
  assert.equal(byId(result, CHECK_LOADER).status, 'pending');
  assert.equal(byId(result, CHECK_PLAN).status, 'pending');
  assert.equal(byId(result, CHECK_FIRST_COMMAND).status, 'pending');
});

test('a plan with nothing to write fails the plan check', () => {
  const result = preflight({
    devices: [maskrom],
    current: 1,
    loader: goodLoader,
    facts: { ...facts, items: 0 },
    eraseConfirmed: true,
  });
  assert.equal(result.ready, false);
  assert.equal(byId(result, CHECK_PLAN).status, 'fail');
});

test('an already-bootstrapped LOADER device allows reads and writes', () => {
  const result = preflight({
    devices: [loaderDevice],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
    dbDone: true,
  });
  assert.equal(result.readOnly.enabled, true);
  assert.equal(result.canWrite, true);
  assert.equal(byId(result, CHECK_FIRST_COMMAND).status, 'pass');
  // In LOADER the maskrom item is satisfied by the earlier db.
  assert.equal(byId(result, CHECK_MASKROM).status, 'pass');
  // SIL-1471: loaderDevice carries bcdUSB 0x0201 (bit0=1 -> official
  // emUsbType=2), so official uf skips Download Boot and writes directly.
  const first = byId(result, CHECK_FIRST_COMMAND).detail;
  assert.match(first, /跳过 Download Boot/);
  assert.match(first, /直接/);
  assert.doesNotMatch(first, /再授权/);
  const device = byId(result, CHECK_MASKROM).detail;
  assert.match(device, /跳过 Download Boot/);
  assert.match(device, /emUsbType=2/);
});

test('a LOADER with bcdUSB bit0=0 follows the official Download Boot branch', () => {
  const dbLoader = { ...loaderDevice, bcdUSB: 0x0200 };
  const result = preflight({
    devices: [dbLoader],
    current: 2,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
    dbDone: true,
  });
  assert.equal(result.canWrite, true);
  const first = byId(result, CHECK_FIRST_COMMAND).detail;
  assert.match(first, /Download Boot/);
  assert.match(first, /emUsbType=1/);
  assert.match(first, /STALL/);
  assert.match(first, /回退/);
  const device = byId(result, CHECK_MASKROM).detail;
  assert.match(device, /bcdUSB 0x0200/);
  assert.match(device, /回退/);
});

test('a run in progress keeps the write button disabled', () => {
  const result = preflight({
    devices: [loaderDevice],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
    dbDone: true,
    runInProgress: true,
  });
  assert.equal(result.canWrite, false);
});

test('formatBytes matches the CLI units', () => {
  assert.equal(formatBytes(512), '512 B');
  assert.equal(formatBytes(2 * 1024 * 1024), '2.00 MiB');
  assert.equal(formatBytes(4 * 1024 * 1024 * 1024), '4.00 GiB');
  assert.equal(formatBytes(-1), '?');
});

// The real `ld` reports a numeric media mode plus a label:
//   { mode: 2, modeLabel: 'Loader' }
// The page used to compare mode === 'LOADER', so on hardware every check failed
// and the write button stayed grey even though the board was in Loader.
test('numeric media modes from the real ld are understood', () => {
  const numericLoader = { devNo: 2, vendorId: 0x2207, productId: 0x350b, bcdUSB: 0x0201, mode: 2, modeLabel: 'Loader' };
  const numericMaskrom = { devNo: 1, vendorId: 0x2207, productId: 0x350b, bcdUSB: 0x0200, mode: 0, modeLabel: 'Maskrom' };

  assert.equal(deviceMode(numericLoader), 'LOADER');
  assert.equal(deviceMode(numericMaskrom), 'MASKROM');
  assert.equal(deviceMode({ mode: 'loader', modeLabel: 'anything' }), 'LOADER');
  assert.equal(deviceMode({ mode: 7, modeLabel: 'Loader' }), 'LOADER');
  assert.equal(deviceMode(null), 'UNKNOWN');

  assert.equal(isLoader(numericLoader), true);
  assert.equal(isMaskrom(numericMaskrom), true);
  assert.equal(readOnlyGate({ device: numericLoader, dbDone: false }).enabled, true);

  const result = preflight({
    devices: [numericLoader],
    current: 2,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
    hasImage: true,
  });
  assert.equal(byId(result, CHECK_MASKROM).status, 'pass');
  assert.equal(byId(result, CHECK_FIRST_COMMAND).status, 'pass');
  assert.equal(result.ready, true);
  assert.equal(result.canWrite, true);
  assert.equal(result.canDb, false);
});

test('the write gate requires a verified image (M4b)', () => {
  const base = {
    devices: [maskrom],
    current: 1,
    loader: goodLoader,
    facts,
    eraseMode: 'none',
    eraseConfirmed: true,
  };

  // No verification yet: pending, not failed, and the button stays off.
  const missing = preflight({ ...base, verification: null });
  assert.equal(byId(missing, CHECK_IMAGE).status, 'pending');
  assert.match(byId(missing, CHECK_IMAGE).detail, /重新选一次镜像/);
  assert.equal(missing.canWrite, false);
  assert.equal(missing.ready, false);

  // A failed verification is a blocking item.
  const failed = preflight({
    ...base,
    verification: { level: 'full-ok', status: 'failed', allowsWrite: false, full: true, summary: '整镜像 MD5 不匹配' },
  });
  assert.equal(byId(failed, CHECK_IMAGE).status, 'fail');
  assert.ok(failed.blocking.includes(CHECK_IMAGE));
  assert.match(byId(failed, CHECK_IMAGE).detail, /重新下载/);
  assert.equal(failed.canWrite, false);

  // A quick verdict may write, but the item has to say the full scan did not run.
  const quick = preflight({
    ...base,
    verification: { level: 'quick-ok', status: 'passed', allowsWrite: true, full: false, summary: '快速校验 · 7/9 项通过' },
  });
  assert.equal(byId(quick, CHECK_IMAGE).status, 'pass');
  assert.match(byId(quick, CHECK_IMAGE).detail, /未做完整校验/);
  assert.equal(quick.canWrite, true);

  // A full verdict with warnings still writes and says it was full.
  const full = preflight({ ...base, verification: { ...verified, status: 'warn', summary: '完整校验 · 1 项警告' } });
  assert.equal(byId(full, CHECK_IMAGE).status, 'pass');
  assert.match(byId(full, CHECK_IMAGE).detail, /完整校验通过/);
  assert.equal(full.canWrite, true);
});
