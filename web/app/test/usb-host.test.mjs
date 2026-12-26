import test from 'node:test';
import assert from 'node:assert/strict';

// The checks below assert the Chinese copy, so pin the language instead of
// depending on the machine's navigator.languages.
import { setLocale } from '../i18n.js';

setLocale('zh');

import { createWebUSBHost, describeDevice, findRockusbInterface, ROCKCHIP_VENDOR_ID } from '../usb-host.js';

function fakeDevice({ vendorId = ROCKCHIP_VENDOR_ID, productId = 0x350b, subminor = 0, serialNumber = 'SN1' } = {}) {
  const device = {
    vendorId,
    productId,
    usbVersionMajor: 2,
    usbVersionMinor: 0,
    usbVersionSubminor: subminor,
    productName: 'Fake RK3588',
    serialNumber,
    configuration: null,
    opened: false,
    claimed: [],
    released: [],
    calls: [],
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
                interfaceSubclass: 0x06,
                interfaceProtocol: 0x05,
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
    async open() {
      device.calls.push(['open']);
      if (device.openError) throw new Error(device.openError);
      device.opened = true;
      device.configuration = device.configurations[0];
    },
    async selectConfiguration(value) {
      device.calls.push(['selectConfiguration', value]);
      device.configuration = device.configurations.find((c) => c.configurationValue === value) ?? null;
    },
    async claimInterface(number) {
      if (device.claimError) throw new Error(device.claimError);
      device.claimed.push(number);
    },
    async releaseInterface(number) {
      device.released.push(number);
    },
    async close() {
      device.calls.push(['close']);
      device.opened = false;
    },
    async transferOut(endpoint, data) {
      device.calls.push(['transferOut', endpoint, data.byteLength]);
      if (device.stall) throw new Error("Failed to execute 'transferOut' on 'USBDevice': A transfer error has occurred.");
      if (device.halted) throw new Error("Failed to execute 'transferOut' on 'USBDevice': A transfer error has occurred.");
      return { status: 'ok', bytesWritten: data.byteLength };
    },
    async transferIn(endpoint, length) {
      device.calls.push(['transferIn', endpoint, length]);
      return { status: 'ok', data: new DataView(new Uint8Array(length).buffer) };
    },
    async controlTransferOut(setup, data) {
      device.calls.push(['controlTransferOut', setup, data.byteLength]);
      // A stalled control transfer resolves with status 'stall' instead of
      // rejecting, exactly like the real WebUSB API.
      if (device.controlStall) return { status: 'stall', bytesWritten: 0 };
      return { status: 'ok', bytesWritten: data.byteLength };
    },
    async selectAlternateInterface(number, setting) {
      device.calls.push(['selectAlternateInterface', number, setting]);
    },
    async clearHalt(direction, endpoint) {
      device.calls.push(['clearHalt', direction, endpoint]);
      if (device.clearHaltError) throw new Error('clearHalt refused');
      if (direction === 'out' && endpoint === 2) device.halted = false;
    },
    async reset() {
      device.calls.push(['reset']);
    },
  };
  return device;
}

function fakeUsb(devices) {
  return {
    async getDevices() {
      return devices;
    },
  };
}

test('findRockusbInterface prefers the vendor-specific bulk pair', () => {
  const device = fakeDevice();
  const iface = findRockusbInterface(device);
  assert.equal(iface.interfaceNumber, 0);
  assert.equal(iface.bulkIn, 1);
  assert.equal(iface.bulkOut, 2);
  assert.equal(iface.interfaceClass, 0xff);
  assert.equal(iface.configurationValue, 1);
});

test('findRockusbInterface returns null without a bulk pair', () => {
  const device = fakeDevice();
  device.configurations[0].interfaces[0].alternates[0].endpoints = [
    { endpointNumber: 1, direction: 'in', type: 'interrupt', packetSize: 8 },
  ];
  assert.equal(findRockusbInterface(device), null);
});

test('describeDevice produces the RawInfo the Go core expects', () => {
  const raw = describeDevice(fakeDevice({ subminor: 1 }), 'handle-1');
  assert.equal(raw.vendorId, 0x2207);
  assert.equal(raw.productId, 0x350b);
  assert.equal(raw.usbVersionSubminor, 1);
  assert.equal(raw.interfaceClass, 0xff);
  assert.equal(raw.bulkIn, 1);
  assert.equal(raw.bulkOut, 2);
  assert.equal(raw.handle, 'handle-1');
});

test('host lists only Rockchip devices with stable handles', async () => {
  const usb = fakeUsb([fakeDevice(), fakeDevice({ serialNumber: 'SN2' }), fakeDevice({ vendorId: 0x1234 })]);
  const host = createWebUSBHost(usb);
  const devices = await host.list();
  assert.equal(devices.length, 2);
  assert.deepEqual(
    devices.map((d) => d.handle),
    ['8711:13579:SN1#0', '8711:13579:SN2#0'],
  );
});

test('open claims the rockusb interface and transfers use the claimed endpoints', async () => {
  const device = fakeDevice();
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);

  assert.equal(device.opened, true);
  assert.deepEqual(device.claimed, [0]);

  const out = await host.bulkOut(1, raw.bulkOut, new Uint8Array(31));
  assert.equal(out.bytesWritten, 31);

  const input = await host.bulkIn(1, raw.bulkIn, 16);
  assert.equal(input.data.byteLength, 16);
  assert.ok(input.data instanceof ArrayBuffer);

  await host.close(1);
  assert.deepEqual(device.released, [0]);
  assert.equal(device.opened, false);
});

test('a stalled bulk OUT rejects, which the core maps to ERR_DEVICE_WRITE_FAILED', async () => {
  const device = fakeDevice();
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);
  device.stall = true;
  await assert.rejects(host.bulkOut(1, raw.bulkOut, new Uint8Array(31)), /transfer error/);
});

test('vendor control OUT uses the WebUSB setup object through controlTransferOut', async () => {
  const device = fakeDevice();
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);

  const result = await host.controlOut(1, 0x40, 0x0c, 0, 0x0471, new Uint8Array(2050));
  assert.equal(result.bytesWritten, 2050);
  const [, setup, length] = device.calls.find((c) => c[0] === 'controlTransferOut');
  assert.deepEqual(setup, { requestType: 'vendor', recipient: 'device', request: 0x0c, value: 0, index: 0x0471 });
  assert.equal(length, 2050);

  await assert.rejects(host.controlOut(1, 0x80, 0x0c, 0, 0x0471, new Uint8Array(1)), /unsupported bmRequestType/);
});

test('the fake USBDevice mirrors the real WebUSB surface, not a controlOut of its own', () => {
  // This is the guard that was missing when the page called device.controlOut:
  // USBDevice has controlTransferOut(setup, data), never controlOut. A fake
  // that invents the wrong method hides the bug from every test.
  const device = fakeDevice();
  for (const name of [
    'open',
    'close',
    'selectConfiguration',
    'claimInterface',
    'releaseInterface',
    'selectAlternateInterface',
    'transferOut',
    'transferIn',
    'controlTransferOut',
    'reset',
  ]) {
    assert.equal(typeof device[name], 'function', `fake USBDevice is missing ${name}()`);
  }
  assert.equal(device.controlOut, undefined, 'a fake USBDevice must not define controlOut');
});

test('a stalled control transfer rejects instead of reporting bytes written', async () => {
  const device = fakeDevice();
  device.controlStall = true;
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);
  await assert.rejects(host.controlOut(1, 0x40, 0x0c, 0, 0x0471, new Uint8Array(2050)), /stall/);
});

test('opening an unknown handle explains the re-authorization step', async () => {
  const host = createWebUSBHost(fakeUsb([fakeDevice()]));
  await host.list();
  await assert.rejects(host.open(1, 'stale-handle'), /连接设备/);
});

test('opening a DevNo releases a stale session before claiming the new device', async () => {
  // A cancelled run can end while the old instance still owns the DevNo slot.
  // Reusing the slot must release that session first, or the next device is
  // opened on top of a claimed interface.
  const oldDevice = fakeDevice({ serialNumber: 'OLD' });
  const newDevice = fakeDevice({ serialNumber: 'NEW' });
  let devices = [oldDevice];
  const usb = {
    async getDevices() {
      return devices;
    },
  };
  const host = createWebUSBHost(usb);
  const [oldRaw] = await host.list();
  await host.open(1, oldRaw.handle);
  assert.deepEqual(oldDevice.claimed, [0]);

  devices = [newDevice];
  const [newRaw] = await host.list();
  await host.open(1, newRaw.handle); // same DevNo, no explicit close in between
  assert.deepEqual(oldDevice.released, [0], 'the stale session must be released');
  assert.equal(oldDevice.opened, false, 'the stale device must be closed');
  assert.deepEqual(newDevice.claimed, [0]);

  await host.bulkOut(1, newRaw.bulkOut, new Uint8Array(31));
  assert.ok(newDevice.calls.some((c) => c[0] === 'transferOut'), 'transfers must go to the new device');
  assert.ok(!oldDevice.calls.some((c) => c[0] === 'transferOut'), 'the old device must not be used again');
});

test('a device left open by an earlier failed close is closed before reopening', async () => {
  const device = fakeDevice();
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  device.opened = true; // as if a previous close() never completed
  await host.open(1, raw.handle);
  const names = device.calls.map((c) => c[0]);
  const closeAt = names.indexOf('close');
  const openAt = names.indexOf('open');
  assert.ok(closeAt >= 0, 'the already-open device must be closed first');
  assert.ok(openAt > closeAt, `expected close before open, got ${names.join(',')}`);
  assert.equal(device.opened, true);
});

test('open clears both bulk endpoints and tolerates a refusing device', async () => {
  const device = fakeDevice();
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);
  const halts = device.calls
    .filter((c) => c[0] === 'clearHalt')
    .map((c) => `${c[1]}:${c[2]}`)
    .sort();
  assert.deepEqual(halts, ['in:1', 'out:2'], 'both bulk endpoints are cleared after claiming');

  // A device whose CLEAR_FEATURE request fails must still open: the transfer
  // path reports a real failure with its own message.
  const refusing = fakeDevice();
  refusing.clearHaltError = true;
  const host2 = createWebUSBHost(fakeUsb([refusing]));
  const [raw2] = await host2.list();
  await host2.open(1, raw2.handle);
  assert.equal(refusing.opened, true);

  // Older browsers have no clearHalt at all.
  const bare = fakeDevice();
  delete bare.clearHalt;
  const host3 = createWebUSBHost(fakeUsb([bare]));
  const [raw3] = await host3.list();
  await host3.open(1, raw3.handle);
  assert.equal(bare.opened, true);
});

test('a loader whose OUT endpoint was left halted transfers again after open clears the halt', async () => {
  // The SIL-1383 field failure: after a cancelled re-enumeration and a failed
  // transfer, open/claim succeed but the very first CBW fails with
  // "A transfer error has occurred" because the endpoint is still halted.
  const device = fakeDevice({ serialNumber: 'rockchip', productName: 'USB-MSC' });
  device.halted = true;
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await host.open(1, raw.handle);
  assert.equal(device.halted, false, 'open must clear the halted OUT endpoint');
  const out = await host.bulkOut(1, raw.bulkOut, new Uint8Array(31));
  assert.equal(out.bytesWritten, 31);
});

test('a failed claim releases the device it half-opened', async () => {
  const device = fakeDevice();
  device.claimError = 'claimInterface failed';
  const host = createWebUSBHost(fakeUsb([device]));
  const [raw] = await host.list();
  await assert.rejects(host.open(1, raw.handle), /claimInterface failed/);
  assert.equal(device.opened, false, 'a failed open must not leave the device open');
  assert.ok(device.calls.some((c) => c[0] === 'close'));
});

test('transfers on a DevNo without an open session fail loudly', async () => {
  const host = createWebUSBHost(fakeUsb([fakeDevice()]));
  await assert.rejects(host.bulkIn(7, 1, 16), /没有打开的会话/);
});
