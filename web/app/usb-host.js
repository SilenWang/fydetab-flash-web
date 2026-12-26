// Main-thread WebUSB host.
//
// WebUSB is Window-only and requestDevice() must run inside a user gesture, so
// the device itself lives here and the worker's Go core drives it through RPC.
// This module only moves bytes; every protocol decision is in Go. Its three
// error messages are the ones a user has to act on, so they come from i18n.js.

import { t as translate } from './i18n.js';

export const ROCKCHIP_VENDOR_ID = 0x2207;

/**
 * findRockusbInterface picks the interface a rockusb device exposes: a bulk IN
 * + bulk OUT pair, preferring the vendor-specific alt setting the real
 * 2207:350b maskrom describes (class 0xff / 0x06 / 0x05).
 */
export function findRockusbInterface(device) {
  const configs = device.configuration ? [device.configuration] : device.configurations;
  for (const config of configs) {
    const candidates = [];
    for (const iface of config.interfaces) {
      for (const alt of iface.alternates) {
        let bulkIn = null;
        let bulkOut = null;
        for (const ep of alt.endpoints) {
          if (ep.type !== 'bulk') continue;
          if (ep.direction === 'in' && (!bulkIn || ep.packetSize > bulkIn.packetSize)) bulkIn = ep;
          if (ep.direction === 'out' && (!bulkOut || ep.packetSize > bulkOut.packetSize)) bulkOut = ep;
        }
        if (bulkIn && bulkOut) {
          candidates.push({
            interfaceNumber: iface.interfaceNumber,
            alternateSetting: alt.alternateSetting,
            interfaceClass: alt.interfaceClass,
            bulkIn: bulkIn.endpointNumber,
            bulkOut: bulkOut.endpointNumber,
            vendorSpecific: alt.interfaceClass === 0xff,
          });
        }
      }
    }
    const preferred = candidates.find((c) => c.vendorSpecific) ?? candidates[0];
    if (preferred) return { ...preferred, configurationValue: config.configurationValue };
  }
  return null;
}

/** describeDevice turns a USBDevice into the RawInfo the Go core expects. */
export function describeDevice(device, handle) {
  const iface = findRockusbInterface(device);
  return {
    vendorId: device.vendorId,
    productId: device.productId,
    usbVersionMajor: device.usbVersionMajor,
    usbVersionMinor: device.usbVersionMinor,
    usbVersionSubminor: device.usbVersionSubminor,
    productName: device.productName ?? '',
    serialNumber: device.serialNumber ?? '',
    interfaceNumber: iface ? iface.interfaceNumber : -1,
    interfaceClass: iface ? iface.interfaceClass : 0,
    bulkIn: iface ? iface.bulkIn : 0,
    bulkOut: iface ? iface.bulkOut : 0,
    handle,
  };
}

const CONTROL_SETUP = {
  0x40: { requestType: 'vendor', recipient: 'device' }, // vendor, host-to-device
};

/**
 * createWebUSBHost returns the host surface bridge.js expects. `sessions` keeps
 * the opened device per DevNo; the handle (not the DevNo) decides which
 * physical device is opened, so a reordered device list cannot open the wrong
 * board.
 */
export function createWebUSBHost(usb = globalThis.navigator?.usb, { t = translate } = {}) {
  const handles = new Map();
  const sessions = new Map();

  function requireUsb() {
    if (!usb) throw new Error('WebUSB is not available in this browser');
  }

  async function list() {
    requireUsb();
    const devices = (await usb.getDevices()).filter((d) => d.vendorId === ROCKCHIP_VENDOR_ID);
    handles.clear();
    const seen = new Map();
    const out = [];
    for (const device of devices) {
      const base = `${device.vendorId}:${device.productId}:${device.serialNumber ?? ''}`;
      const index = seen.get(base) ?? 0;
      seen.set(base, index + 1);
      const handle = `${base}#${index}`;
      handles.set(handle, device);
      out.push(describeDevice(device, handle));
    }
    return out;
  }

  async function open(devNo, handle) {
    requireUsb();
    // A DevNo is a slot, not a device. If a previous session is still there
    // (a run that ended without closing, or a cancel before the old device
    // disappeared), release it before the slot is reused: leaving the old
    // instance open can keep the interface claimed and poison the next open.
    if (sessions.has(devNo)) await close(devNo);

    let device = handles.get(handle);
    if (!device) {
      await list();
      device = handles.get(handle);
    }
    if (!device) {
      throw new Error(t('usb-host.unknownHandle', { handle }));
    }
    const iface = findRockusbInterface(device);
    if (!iface) throw new Error(t('usb-host.noBulk'));

    // open() on a device Chrome still considers open rejects: a close that
    // raced a disconnect can leave it that way, so close it first.
    if (device.opened) await device.close().catch(() => {});
    try {
      await device.open();
      if (!device.configuration) {
        await device.selectConfiguration(iface.configurationValue);
      }
      await device.claimInterface(iface.interfaceNumber);
      if (iface.alternateSetting) {
        await device.selectAlternateInterface(iface.interfaceNumber, iface.alternateSetting);
      }
      // A failed transfer or an aborted session can leave a bulk endpoint
      // halted on the host side, after which every transferOut/transferIn
      // fails with "A transfer error has occurred" even though open and claim
      // succeed (SIL-1383). Clear both endpoints before any transfer; a device
      // whose endpoint is not halted accepts the request, and a browser or
      // driver that refuses it must not break the open.
      await clearHalt(device, 'out', iface.bulkOut);
      await clearHalt(device, 'in', iface.bulkIn);
    } catch (err) {
      // Do not leave a half-opened device behind when a step fails.
      await device.close().catch(() => {});
      throw err;
    }
    sessions.set(devNo, { device, iface });
  }

  async function clearHalt(device, direction, endpoint) {
    if (typeof device.clearHalt !== 'function') return;
    try {
      await device.clearHalt(direction, endpoint);
    } catch {
      // The endpoint may not be halted, or the device refuses CLEAR_FEATURE;
      // the transfer path will report a real failure with its own message.
    }
  }

  function session(devNo) {
    const entry = sessions.get(devNo);
    if (!entry) throw new Error(t('usb-host.noSession', { devNo }));
    return entry;
  }

  async function close(devNo) {
    const entry = sessions.get(devNo);
    if (!entry) return;
    sessions.delete(devNo);
    await entry.device.releaseInterface(entry.iface.interfaceNumber).catch(() => {});
    await entry.device.close().catch(() => {});
  }

  async function controlOut(devNo, requestType, request, value, index, data) {
    const setup = CONTROL_SETUP[requestType];
    if (!setup) throw new Error(`unsupported bmRequestType 0x${requestType.toString(16)}`);
    const { device } = session(devNo);
    // USBDevice's method is controlTransferOut(setup, data); there is no
    // controlOut on the WebUSB interface.
    const result = await device.controlTransferOut({ ...setup, request, value, index }, data);
    if (result.status !== 'ok') {
      throw new Error(`control OUT request 0x${request.toString(16)} index 0x${index.toString(16)}: ${result.status}`);
    }
    return { bytesWritten: result.bytesWritten };
  }

  async function bulkOut(devNo, endpoint, data) {
    const { device } = session(devNo);
    const result = await device.transferOut(endpoint, data);
    if (result.status !== 'ok') throw new Error(`bulk OUT endpoint ${endpoint}: ${result.status}`);
    return { bytesWritten: result.bytesWritten };
  }

  async function bulkIn(devNo, endpoint, length) {
    const { device } = session(devNo);
    const result = await device.transferIn(endpoint, length);
    if (result.status !== 'ok') throw new Error(`bulk IN endpoint ${endpoint}: ${result.status}`);
    if (!result.data || result.data.byteLength === 0) {
      return { data: new ArrayBuffer(0) };
    }
    const view = new Uint8Array(result.data.buffer, result.data.byteOffset, result.data.byteLength);
    return { data: view.slice().buffer };
  }

  /**
   * writeExchange runs one whole WRITE_LBA exchange — CBW bulk OUT, data bulk
   * OUT, CSW bulk IN — as a single host call. It is the same three WebUSB
   * transfers, in the same order and with the same bytes, as three bulkOut /
   * bulkOut / bulkIn calls; only the Worker↔main RPC round trips are merged.
   */
  async function writeExchange(devNo, cbwEndpoint, cbw, dataEndpoint, data, cswLength) {
    if (!Number.isInteger(cswLength) || cswLength <= 0) {
      throw new Error(`writeExchange: invalid CSW length ${cswLength}`);
    }
    const { iface } = session(devNo);
    const cbwResult = await bulkOut(devNo, cbwEndpoint, cbw);
    const dataResult = await bulkOut(devNo, dataEndpoint, data);
    const csw = await bulkIn(devNo, iface.bulkIn, cswLength);
    return { bytesWritten: dataResult.bytesWritten, cbwBytesWritten: cbwResult.bytesWritten, csw: csw.data };
  }

  async function reset(devNo) {
    const entry = sessions.get(devNo);
    if (!entry) return;
    await entry.device.reset().catch(() => {});
  }

  return { list, open, close, controlOut, bulkOut, bulkIn, writeExchange, reset };
}
