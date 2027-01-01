// The device list rules: mode comes from bcdUSB bit 0, the WebUSB view is
// merged with the core's `ld` view, and a re-enumerated board must not stay
// selected as if it were the old one.
//
// These are the failures that look like "the page forgot my device": after
// `db` the browser drops the per-instance authorisation, the key changes, and a
// list that matched by object identity or by index silently points at nothing.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

// The checks below assert the Chinese copy, so pin the language instead of
// depending on the machine's navigator.languages.
import { setLocale } from '../i18n.js';

setLocale('zh');

import {
  ROCKCHIP_VENDOR_ID,
  describeUsbDevice,
  deviceCardMeta,
  deviceDescriptor,
  deviceSummaryLines,
  listUsbDevices,
  matchAfterReenumeration,
  mergeShellState,
  modeFromBcdUsb,
  officialEmUsbType,
  officialModeLabel,
  officialNeedsDownloadBoot,
  selectedDevice,
} from '../devices.js';

function usbDevice({
  serialNumber = 'SN1',
  productName = 'Fydetab Duo',
  productId = 0x350b,
  vendorId = ROCKCHIP_VENDOR_ID,
  bcdUSB,
  usbVersionMajor,
  usbVersionMinor,
  usbVersionSubminor,
} = {}) {
  return { vendorId, productId, serialNumber, productName, bcdUSB, usbVersionMajor, usbVersionMinor, usbVersionSubminor };
}

// A bare BootROM exposes no name strings at all (real MASKROM sample).
function maskromDevice(extra = {}) {
  return usbDevice({ bcdUSB: 0x0200, productName: '', serialNumber: '', ...extra });
}

// The RK3588 LOADER re-enumerates with bcdUSB 0x0200 and only its names tell
// it apart (real post-Download-Boot sample: USB-MSC / rockchip).
function loaderDevice(extra = {}) {
  return usbDevice({ bcdUSB: 0x0200, productName: 'USB-MSC', serialNumber: 'rockchip', ...extra });
}

// realUsbDevice turns one probe-export device fixture into the object shape a
// real USBDevice exposes (usbVersion triple, no bcdUSB field).
function realUsbDevice(name) {
  const raw = JSON.parse(readFileSync(new URL(`../../../internal/rockusb/testdata/${name}`, import.meta.url), 'utf8'));
  const descriptor = raw.usbDescriptor;
  const [usbVersionMajor, usbVersionMinor, usbVersionSubminor] = descriptor.usbVersion.split('.').map(Number);
  return {
    vendorId: Number.parseInt(descriptor.vendorId, 16),
    productId: Number.parseInt(descriptor.productId, 16),
    usbVersionMajor,
    usbVersionMinor,
    usbVersionSubminor,
    productName: descriptor.productName,
    serialNumber: descriptor.serialNumber,
  };
}

test('mode follows bcdUSB bit 0 plus the RK3588 name-string fallback', () => {
  // bit 0 clear and no name strings: the bare BootROM.
  assert.equal(modeFromBcdUsb(0x0200), 'MASKROM');
  assert.equal(modeFromBcdUsb(0x0200, '', ''), 'MASKROM');
  assert.equal(modeFromBcdUsb(0x0200, '  ', '\t'), 'MASKROM');
  assert.equal(modeFromBcdUsb(0x0110), 'MASKROM');
  // bit 0 set: LOADER, names or not.
  assert.equal(modeFromBcdUsb(0x0201), 'LOADER');
  assert.equal(modeFromBcdUsb(0x0201, 'USB-MSC', 'rockchip'), 'LOADER');
  // The real post-Download-Boot sample: bcdUSB 0x0200, USB-MSC / rockchip.
  assert.equal(modeFromBcdUsb(0x0200, 'USB-MSC', 'rockchip'), 'LOADER');
  assert.equal(modeFromBcdUsb(0x0200, 'USB-MSC', ''), 'LOADER');
  assert.equal(modeFromBcdUsb(0x0200, '', 'rockchip'), 'LOADER');
  // Without a bcdUSB the mode stays unknown rather than guessing.
  assert.equal(modeFromBcdUsb(undefined), 'UNKNOWN');
  assert.equal(modeFromBcdUsb(null), 'UNKNOWN');
  // 2207:0006 is the normal system's ADB gadget, never LOADER/MASKROM.
  assert.equal(modeFromBcdUsb(0x0200, 'rk3xxx', '16EM84955F', 0x0006), 'ADB');
  assert.equal(modeFromBcdUsb(0x0200, '', '', 0x0006), 'ADB');
  assert.equal(modeFromBcdUsb(0x0201, 'USB-MSC', 'rockchip', 0x0006), 'ADB');
});

test('the ADB gadget 2207:0006 is listed but never flashable', () => {
  const adb = describeUsbDevice(usbDevice({ productId: 0x0006, productName: 'rk3xxx', serialNumber: '16EM84955F', bcdUSB: 0x0200 }), 0);
  assert.equal(adb.mode, 'ADB');
  assert.equal(adb.modeLabel, 'ADB');
  assert.equal(adb.flashable, false);
  assert.equal(adb.needsDownloadBoot, false);
  const lines = deviceSummaryLines(adb).join('\n');
  assert.match(lines, /ADB/);
  assert.match(lines, /不是刷写模式/);
});

test('the two real descriptors from the hardware report decide mode by name strings', () => {
  const maskrom = describeUsbDevice(realUsbDevice('maskrom.device.json'), 0);
  assert.equal(maskrom.bcdUSB, 0x0200);
  assert.equal(maskrom.mode, 'MASKROM');
  assert.equal(maskrom.modeLabel, 'Maskrom');
  assert.equal(maskrom.needsDownloadBoot, true);

  const loader = describeUsbDevice(realUsbDevice('loader.device.json'), 0);
  assert.equal(loader.bcdUSB, 0x0200, 'the RK3588 LOADER still reports bcdUSB 0x0200');
  assert.equal(loader.mode, 'LOADER');
  assert.equal(loader.modeLabel, 'Loader');
  // Official emUsbType is still 1 for 0x0200, so Download Boot runs first even
  // though the page's name-string mode is LOADER (SIL-1471).
  assert.equal(loader.needsDownloadBoot, true);
  assert.equal(loader.productName, 'USB-MSC');
  assert.equal(loader.serialNumber, 'rockchip');
});

test('a described device carries every field the list shows', () => {
  const maskrom = describeUsbDevice(maskromDevice(), 0);
  assert.equal(maskrom.key, '0x2207:0x350b:noserial#0');
  assert.equal(maskrom.mode, 'MASKROM');
  assert.equal(maskrom.modeLabel, 'Maskrom');
  assert.equal(maskrom.serialNumber, '');
  assert.equal(maskrom.bcdUSB, 0x0200);
  assert.equal(maskrom.flashable, true);
  assert.equal(maskrom.needsDownloadBoot, true);
  assert.equal(maskrom.devNo, null);

  const loader = describeUsbDevice(usbDevice({ bcdUSB: 0x0201, serialNumber: 'SN2' }), 1);
  assert.equal(loader.mode, 'LOADER');
  assert.equal(loader.needsDownloadBoot, false);
  assert.equal(loader.key, '0x2207:0x350b:SN2#1');

  // bcdUSB is packed from the usbVersion triple when WebUSB does not carry a
  // bcdUSB field (the real USBDevice shape).
  const packed = describeUsbDevice(usbDevice({ usbVersionMajor: 2, usbVersionMinor: 0, usbVersionSubminor: 1 }), 2);
  assert.equal(packed.bcdUSB, 0x0201);
  assert.equal(packed.mode, 'LOADER');

  const unnamedPacked = describeUsbDevice(
    usbDevice({ usbVersionMajor: 2, usbVersionMinor: 0, usbVersionSubminor: 0, productName: '', serialNumber: '' }),
    3,
  );
  assert.equal(unnamedPacked.bcdUSB, 0x0200);
  assert.equal(unnamedPacked.mode, 'MASKROM');

  const unknown = describeUsbDevice(usbDevice({}), 4);
  assert.equal(unknown.mode, 'UNKNOWN');
  assert.equal(unknown.flashable, false);
});

test('official emUsbType follows bcdUSB bit0 only (not name strings)', () => {
  assert.equal(officialEmUsbType(0x0200), 1);
  assert.equal(officialEmUsbType(0x0201), 2);
  assert.equal(officialEmUsbType(0x0210), 1);
  assert.equal(officialEmUsbType(undefined), null);
  assert.equal(officialModeLabel(0x0200), 'MASKROM');
  assert.equal(officialModeLabel(0x0201), 'LOADER');
  assert.equal(officialModeLabel(undefined), 'UNKNOWN');
  assert.equal(officialNeedsDownloadBoot(0x0200), true);
  assert.equal(officialNeedsDownloadBoot(0x0201), false);
  assert.equal(officialNeedsDownloadBoot(0x0200, 'ADB'), false);

  // The real post-DB LOADER is named but still bcdUSB 0x0200: official
  // emUsbType stays 1 while the page mode label remains LOADER.
  const loader = describeUsbDevice(realUsbDevice('loader.device.json'), 0);
  assert.equal(loader.mode, 'LOADER');
  assert.equal(loader.officialEmUsbType, 1);
  assert.equal(loader.officialMode, 'MASKROM');

  const bitOne = describeUsbDevice(usbDevice({ bcdUSB: 0x0201, productName: 'USB-MSC', serialNumber: '87a72dac1d78fc10' }), 0);
  assert.equal(bitOne.mode, 'LOADER');
  assert.equal(bitOne.officialEmUsbType, 2);
  assert.equal(bitOne.officialMode, 'LOADER');
});

test('device card and NDJSON descriptor keep bcdUSB, productName and serialNumber', () => {
  const loader = describeUsbDevice(usbDevice({ bcdUSB: 0x0200, productName: 'USB-MSC', serialNumber: '87a72dac1d78fc10' }), 0);
  const meta = deviceCardMeta(loader);
  assert.match(meta, /bcdUSB 0x0200/);
  assert.match(meta, /87a72dac1d78fc10/);
  assert.match(meta, /Loader/);

  const descriptor = deviceDescriptor(loader);
  assert.equal(descriptor.bcdUSB, 0x0200);
  assert.equal(descriptor.productName, 'USB-MSC');
  assert.equal(descriptor.serialNumber, '87a72dac1d78fc10');
  assert.equal(descriptor.officialEmUsbType, 1);
  assert.equal(descriptor.officialMode, 'MASKROM');
  assert.equal(descriptor.flashable, true);
});

test('listUsbDevices lists every Rockchip device and explains an empty or missing browser', async () => {
  const usb = {
    async getDevices() {
      return [
        usbDevice({ serialNumber: 'A', bcdUSB: 0x0200 }),
        usbDevice({ serialNumber: 'B', bcdUSB: 0x0201 }),
        { vendorId: 0x1234, productId: 1, serialNumber: 'other' },
      ];
    },
  };
  const listed = await listUsbDevices(usb);
  assert.equal(listed.ok, true);
  assert.deepEqual(listed.devices.map((device) => device.serialNumber), ['A', 'B']);
  assert.equal(listed.reason, '');

  const empty = await listUsbDevices({ getDevices: async () => [] });
  assert.equal(empty.ok, true);
  assert.match(empty.reason, /还没有已授权的 0x2207 设备/);

  const noUsb = await listUsbDevices(null);
  assert.equal(noUsb.ok, false);
  assert.match(noUsb.reason, /Chrome|Edge/);

  const throwing = await listUsbDevices({
    getDevices: async () => {
      throw new Error('permission store unavailable');
    },
  });
  assert.equal(throwing.ok, false);
  assert.match(throwing.reason, /permission store unavailable/);

  // WebUSB reports bcdUSB as the usbVersion triple; the page packs it itself.
  const versioned = await listUsbDevices({
    getDevices: async () => [usbDevice({ usbVersionMajor: 2, usbVersionMinor: 0, usbVersionSubminor: 1 })],
  });
  assert.equal(versioned.devices[0].mode, 'LOADER');

  // And a post-db LOADER (0x0200 + USB-MSC/rockchip) is listed as LOADER, not
  // as a second MASKROM board.
  const relisted = await listUsbDevices({ getDevices: async () => [loaderDevice()] });
  assert.equal(relisted.devices[0].mode, 'LOADER');
});

test('the WebUSB rows and the core ld rows merge on serial and VID:PID', () => {
  const usbRows = [
    describeUsbDevice(maskromDevice({ productId: 0x350a }), 0),
    describeUsbDevice(loaderDevice(), 1),
  ];
  const shellState = {
    devices: [
      { devNo: 1, vendorId: ROCKCHIP_VENDOR_ID, productId: 0x350b, serialNumber: 'rockchip', bcdUSB: 0x0200, mode: 2, modeLabel: 'Loader' },
    ],
    current: 1,
  };
  const merged = mergeShellState(usbRows, shellState);
  assert.equal(merged.length, 2);
  const matched = merged.find((row) => row.serialNumber === 'rockchip');
  assert.equal(matched.devNo, 1, 'the shell DevNo is what cd/db act on');
  assert.equal(matched.mode, 'LOADER', 'the core read the mode through the device; it wins');
  // loaderDevice() reports bcdUSB 0x0200 -> official emUsbType=1 -> Download Boot.
  assert.equal(matched.needsDownloadBoot, true);
  assert.equal(matched.selected, true);
  assert.equal(matched.source, 'usb+shell');

  const unmatched = merged.find((row) => row.serialNumber === '');
  assert.equal(unmatched.devNo, null);
  assert.equal(unmatched.mode, 'MASKROM');
});

test('a device only the core can see is still listed', () => {
  const merged = mergeShellState([], {
    devices: [{ devNo: 2, vendorId: ROCKCHIP_VENDOR_ID, productId: 0x350b, bcdUSB: 0x0201, mode: 'LOADER', modeLabel: 'Loader' }],
    current: 2,
  });
  assert.equal(merged.length, 1);
  assert.equal(merged[0].source, 'shell');
  assert.equal(merged[0].devNo, 2);
  assert.equal(merged[0].mode, 'LOADER');
  assert.equal(merged[0].selected, true);
});

test('selectedDevice prefers the explicit key, then the shell selection, then a sole device', () => {
  const rows = [
    { key: 'a', selected: false },
    { key: 'b', selected: true },
  ];
  assert.equal(selectedDevice(rows, 'a').key, 'a');
  assert.equal(selectedDevice(rows, null).key, 'b');
  assert.equal(selectedDevice([{ key: 'only', selected: false }], null).key, 'only');
  assert.equal(selectedDevice([{ key: 'a', selected: false }, { key: 'b', selected: false }], null), null);
  assert.equal(selectedDevice([], 'a'), null);
});

test('after db the board re-enumerates: match by serial, never by stale key', () => {
  const previous = { key: 'old-instance', serialNumber: 'SN1', vendorId: 0x2207, productId: 0x350b };
  const renumerated = [
    { key: 'new-instance', serialNumber: 'SN1', vendorId: 0x2207, productId: 0x350b },
    { key: 'other', serialNumber: 'SN2', vendorId: 0x2207, productId: 0x350b },
  ];
  assert.equal(matchAfterReenumeration(renumerated, previous).device.key, 'new-instance');

  const soleCandidate = matchAfterReenumeration([{ key: 'new', serialNumber: '' }], previous);
  assert.equal(soleCandidate.device.key, 'new');
  assert.match(soleCandidate.reason, /只剩一个候选/);

  const ambiguous = matchAfterReenumeration(
    [
      { key: 'x', serialNumber: '' },
      { key: 'y', serialNumber: '' },
    ],
    previous,
  );
  assert.equal(ambiguous.device, null);
  assert.match(ambiguous.reason, /重新选择/);

  const gone = matchAfterReenumeration([], previous);
  assert.equal(gone.device, null);
  assert.match(gone.reason, /离开总线/);
});

test('a device row shows VID:PID, serial, bcdUSB and what it needs next', () => {
  const maskrom = describeUsbDevice(maskromDevice(), 0);
  const lines = deviceSummaryLines({ ...maskrom, devNo: 1 });
  assert.match(lines[0], /0x2207:0x350b/);
  assert.match(lines[0], /Maskrom/);
  assert.match(lines[0], /DevNo=1/);
  assert.match(lines[1], /未提供/);
  assert.match(lines[1], /0x0200/);
  assert.match(lines[1], /Download Boot/);

  const loader = describeUsbDevice(loaderDevice(), 0);
  const loaderLines = deviceSummaryLines(loader);
  assert.match(loaderLines[0], /Loader/);
  assert.match(loaderLines[1], /rockchip/);
  assert.match(loaderLines[1], /Download Boot/);

  // A bit0=1 LOADER is the official emUsbType=2 branch: no Download Boot.
  const bitOne = describeUsbDevice(loaderDevice({ bcdUSB: 0x0201 }), 0);
  const bitOneLines = deviceSummaryLines(bitOne);
  assert.match(bitOneLines[1], /0x0201/);
  assert.doesNotMatch(bitOneLines[1], /Download Boot/);

  const unknown = deviceSummaryLines(describeUsbDevice(usbDevice({}), 0));
  assert.match(unknown.at(-1), /不能写入/);
  assert.deepEqual(deviceSummaryLines(null), []);
});
