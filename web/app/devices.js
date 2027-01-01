// The device list behind block 3.
//
// Two different views of the same boards exist on this page and they must be
// merged, not confused:
//
//   - WebUSB knows every Rockchip device the user has authorised, with its
//     VID:PID, serial, bcdUSB and re-enumeration events. It is the only source
//     that survives `connect` / `disconnect`, and mode is read the same way
//     internal/rockusb does: bcdUSB bit 0 plus the name-string fallback below.
//   - The Go core knows what `ld` saw: the DevNo the shell selects with `cd`,
//     plus the mode it read through the device. That DevNo is what `db`/`uf`
//     act on, so a row without one is listed but not selectable for writing.
//
// Everything here is pure: app.js owns the actual navigator.usb subscriptions
// and passes the arrays in. That is what makes the re-enumeration rules
// (maskrom → LOADER keeps the serial, drops the authorisation) testable.

export const ROCKCHIP_VENDOR_ID = 0x2207;
export const ROCKCHIP_ADB_PRODUCT_ID = 0x0006;

// preflight.js owns the `ld` mode normalisation (numeric media mode + label);
// reusing it is what keeps a real Loader board from looking unknown here.
import { deviceMode } from './preflight.js';
import { t as translate } from './i18n.js';

// modeFromBcdUsb follows the protocol's mode rule (internal/rockusb
// ModeFromDescriptor): bcdUSB bit 0 is 1 for LOADER; with bit 0 clear, a
// product or serial string still means LOADER, because the RK3588 LOADER
// re-enumerates as bcdUSB 0x0200 with product "USB-MSC" / serial "rockchip"
// while the bare BootROM exposes no name strings at all (SIL-1383).
export function modeFromBcdUsb(bcdUSB, productName = '', serialNumber = '', productId = undefined) {
  // 2207:0006 is the normal system's ADB gadget (pre_start_adbd.sh sets
  // PID=0x0006 on this image), not a flashing mode. Official upgrade_tool
  // rejects the PID as non-rockusb; calling it LOADER made the page wait on a
  // device that will never accept rockusb CBWs (SIL-1469).
  if (productId === ROCKCHIP_ADB_PRODUCT_ID) return 'ADB';
  if (typeof bcdUSB !== 'number' || !Number.isFinite(bcdUSB)) return 'UNKNOWN';
  if ((bcdUSB & 1) === 1) return 'LOADER';
  if (String(productName ?? '').trim() !== '' || String(serialNumber ?? '').trim() !== '') return 'LOADER';
  return 'MASKROM';
}

export function modeLabel(mode) {
  if (mode === 'LOADER') return 'Loader';
  if (mode === 'MASKROM') return 'Maskrom';
  if (mode === 'ADB') return 'ADB';
  return 'Unknown';
}

function hex4(value) {
  return typeof value === 'number' ? `0x${value.toString(16).padStart(4, '0')}` : '0x????';
}

// officialEmUsbType mirrors upgrade_tool's CRKScan::Wait:
// emUsbType = 1 + (bcdUSB & 1). 1 means MASKROM (Download Boot first), 2 means
// LOADER (write directly). Name strings never change this value (SIL-1471).
export function officialEmUsbType(bcdUSB) {
  if (typeof bcdUSB !== 'number' || !Number.isFinite(bcdUSB)) return null;
  return 1 + (bcdUSB & 1);
}

/** officialModeLabel renders the official emUsbType branch for a descriptor. */
export function officialModeLabel(bcdUSB) {
  const type = officialEmUsbType(bcdUSB);
  if (type == null) return 'UNKNOWN';
  return type === 1 ? 'MASKROM' : 'LOADER';
}

/** officialNeedsDownloadBoot is the emUsbType==1 branch, never name strings. */
export function officialNeedsDownloadBoot(bcdUSB, mode = '') {
  if (mode === 'ADB') return false;
  if (officialEmUsbType(bcdUSB) === 1) return true;
  return mode === 'MASKROM'; // unknown descriptor on a bare bootrom
}

/** deviceCardMeta is the one-line descriptor shown under a device card. */
export function deviceCardMeta(device, { t = translate } = {}) {
  if (!device) return '';
  return [
    device.modeLabel,
    t('devices.card.serial', { serial: device.serialNumber || t('devices.noSerial') }),
    t('devices.card.bcdUSB', {
      bcdUSB: typeof device.bcdUSB === 'number' ? `0x${device.bcdUSB.toString(16).padStart(4, '0')}` : t('devices.unknown'),
    }),
  ].join(' · ');
}

/** deviceDescriptor picks the fields the NDJSON header and diagnostics keep. */
export function deviceDescriptor(device) {
  if (!device) return null;
  return {
    key: device.key ?? null,
    source: device.source ?? 'usb',
    vendorId: device.vendorId ?? null,
    productId: device.productId ?? null,
    mode: device.mode ?? 'UNKNOWN',
    modeLabel: device.modeLabel ?? modeLabel(device.mode),
    bcdUSB: device.bcdUSB ?? null,
    officialEmUsbType: officialEmUsbType(device.bcdUSB),
    officialMode: officialModeLabel(device.bcdUSB),
    productName: device.productName ?? '',
    serialNumber: device.serialNumber ?? '',
    devNo: device.devNo ?? null,
    flashable: Boolean(device.flashable),
  };
}

/**
 * describeUsbDevice turns one USBDevice into a row. `key` is stable across
 * re-lists only while the device stays enumerated: WebUSB drops the
 * per-instance permission when a board re-enumerates, so after `db` the same
 * board comes back with a new key (and often a new serial-less entry).
 */
export function describeUsbDevice(device, index = 0) {
  const vendorId = device?.vendorId ?? 0;
  const productId = device?.productId ?? 0;
  const serialNumber = device?.serialNumber ?? '';
  const productName = device?.productName ?? '';
  // WebUSB exposes bcdUSB as the usbVersion triple (usbVersionMajor/Minor/
  // Subminor). The page passes `bcdUSB` directly when it already knows it (the
  // value the Go core read), and older mocks may only carry that field.
  const packed =
    typeof device?.usbVersionMajor === 'number'
      ? ((device.usbVersionMajor << 8) | ((device.usbVersionMinor ?? 0) << 4) | (device.usbVersionSubminor ?? 0)) >>> 0
      : undefined;
  const version = typeof device?.bcdUSB === 'number' ? device.bcdUSB : packed;
  const mode = modeFromBcdUsb(version, productName, serialNumber, productId);
  return {
    key: `${hex4(vendorId)}:${hex4(productId)}:${serialNumber || 'noserial'}#${index}`,
    index,
    source: 'usb',
    vendorId,
    productId,
    serialNumber,
    productName,
    bcdUSB: typeof version === 'number' ? version : null,
    officialEmUsbType: officialEmUsbType(version),
    officialMode: officialModeLabel(version),
    mode,
    modeLabel: modeLabel(mode),
    // Both flash modes can be written. Whether Download Boot runs first follows
    // official bcdUSB bit0, so a named LOADER still reporting 0x0200 also needs
    // it (SIL-1471). ADB/unknown are never flash targets.
    flashable: mode === 'LOADER' || mode === 'MASKROM',
    needsDownloadBoot: officialNeedsDownloadBoot(version, mode),
    devNo: null,
    selected: false,
  };
}

/** listUsbDevices lists every authorised 0x2207 device, never opening one. */
export async function listUsbDevices(usb = globalThis.navigator?.usb, { t = translate } = {}) {
  if (!usb || typeof usb.getDevices !== 'function') {
    return { ok: false, devices: [], reason: t('devices.noWebusb') };
  }
  try {
    const granted = await usb.getDevices();
    const devices = (granted ?? [])
      .filter((device) => device?.vendorId === ROCKCHIP_VENDOR_ID)
      .map((device, index) => describeUsbDevice(device, index));
    return { ok: true, devices, reason: devices.length === 0 ? t('devices.empty') : '' };
  } catch (err) {
    return { ok: false, devices: [], reason: t('devices.listFailed', { error: err?.message ?? err }) };
  }
}

function sameHardware(a, b) {
  if (!a || !b) return false;
  if (a.vendorId !== b.vendorId || a.productId !== b.productId) return false;
  const serialA = (a.serialNumber ?? '').toLowerCase();
  const serialB = (b.serialNumber ?? '').toLowerCase();
  if (serialA && serialB) return serialA === serialB;
  return true; // no serial to tell them apart: same VID:PID is as close as it gets
}

/**
 * mergeShellState joins the WebUSB rows with the Go core's `ld` view.
 *
 * The shell's DevNo is copied onto the matching USB row so clicking a row can
 * run `cd <devNo>`. A shell device with no USB counterpart (rare: authorisation
 * revoked while `ld` still had it) is still listed, with source 'shell'.
 */
export function mergeShellState(usbDevices = [], shellState = null) {
  const shellDevices = Array.isArray(shellState?.devices) ? shellState.devices : [];
  const used = new Set();
  const merged = usbDevices.map((row) => {
    const matchIndex = shellDevices.findIndex((shell, i) => !used.has(i) && sameHardware(row, shell));
    if (matchIndex < 0) return { ...row, selected: shellState?.current == null ? row.index === 0 && usbDevices.length === 1 : false };
    used.add(matchIndex);
    const shell = shellDevices[matchIndex];
    // `ld` serialises the media mode as a number plus a label; preflight.js
    // owns that normalisation, so a numeric 2 becomes LOADER here too.
    const coreMode = deviceMode(shell);
    const mode = coreMode === 'UNKNOWN' ? row.mode : coreMode;
    return {
      ...row,
      source: 'usb+shell',
      devNo: shell.devNo ?? null,
      mode,
      modeLabel: shell.modeLabel ?? modeLabel(mode),
      bcdUSB: typeof shell.bcdUSB === 'number' ? shell.bcdUSB : row.bcdUSB,
      officialEmUsbType: officialEmUsbType(typeof shell.bcdUSB === 'number' ? shell.bcdUSB : row.bcdUSB),
      officialMode: officialModeLabel(typeof shell.bcdUSB === 'number' ? shell.bcdUSB : row.bcdUSB),
      flashable: mode === 'LOADER' || mode === 'MASKROM',
      needsDownloadBoot: officialNeedsDownloadBoot(typeof shell.bcdUSB === 'number' ? shell.bcdUSB : row.bcdUSB, mode),
      selected: shellState?.current != null && shell.devNo === shellState.current,
    };
  });

  shellDevices.forEach((shell, i) => {
    if (used.has(i)) return;
    const coreMode = deviceMode(shell);
    const mode = coreMode === 'UNKNOWN' ? 'MASKROM' : coreMode;
    merged.push({
      key: `shell:${shell.devNo}`,
      index: merged.length,
      source: 'shell',
      vendorId: shell.vendorId ?? ROCKCHIP_VENDOR_ID,
      productId: shell.productId ?? 0,
      serialNumber: shell.serialNumber ?? '',
      productName: shell.productName ?? '',
      bcdUSB: typeof shell.bcdUSB === 'number' ? shell.bcdUSB : null,
      officialEmUsbType: officialEmUsbType(shell.bcdUSB),
      officialMode: officialModeLabel(shell.bcdUSB),
      mode,
      modeLabel: shell.modeLabel ?? modeLabel(mode),
      flashable: mode === 'LOADER' || mode === 'MASKROM',
      needsDownloadBoot: officialNeedsDownloadBoot(shell.bcdUSB, mode),
      devNo: shell.devNo ?? null,
      selected: shellState?.current != null && shell.devNo === shellState.current,
    });
  });

  return merged;
}

/** selectedDevice picks the row the page acts on, or null. */
export function selectedDevice(devices = [], key = null) {
  if (!Array.isArray(devices) || devices.length === 0) return null;
  if (key != null) {
    const found = devices.find((device) => device.key === key);
    if (found) return found;
  }
  const byShell = devices.find((device) => device.selected);
  if (byShell) return byShell;
  return devices.length === 1 ? devices[0] : null;
}

/**
 * matchAfterReenumeration is what keeps the page from staying on a device that
 * no longer exists. After `db` the board re-enumerates: the WebUSB key changes
 * and the old authorisation is gone. Matching by serial picks the new instance
 * up again; with several identical boards and no serials it refuses to guess.
 */
export function matchAfterReenumeration(devices = [], previous = null, { t = translate } = {}) {
  if (!Array.isArray(devices) || devices.length === 0) return { device: null, reason: t('devices.gone') };
  if (!previous) return { device: devices.length === 1 ? devices[0] : null, reason: '' };
  const sameSerial = previous.serialNumber
    ? devices.find((device) => (device.serialNumber ?? '').toLowerCase() === previous.serialNumber.toLowerCase())
    : null;
  if (sameSerial) return { device: sameSerial, reason: t('devices.reenumSerial') };
  if (devices.length === 1) return { device: devices[0], reason: t('devices.reenumSole') };
  return { device: null, reason: t('devices.reenumAmbiguous') };
}

/** deviceSummaryLines renders one row as the two lines the list shows. */
export function deviceSummaryLines(device, { formatBytes = () => '', t = translate } = {}) {
  if (!device) return [];
  const lines = [
    t('devices.summary.line1', {
      source: device.source === 'shell' ? t('devices.summary.shell') : '',
      vid: hex4(device.vendorId),
      pid: hex4(device.productId),
      mode: device.modeLabel,
      devNo: device.devNo != null ? t('devices.summary.devNo', { devNo: device.devNo }) : '',
    }),
    t('devices.summary.line2', {
      serial: device.serialNumber || t('devices.noSerial'),
      bcdUSB:
        device.bcdUSB == null ? t('devices.unknown') : `0x${device.bcdUSB.toString(16).padStart(4, '0')}`,
      boot: device.needsDownloadBoot ? t('devices.needsBoot') : '',
    }),
  ];
  if (!device.flashable) lines.push(device.mode === 'ADB' ? t('devices.adbHint') : t('devices.unflashable'));
  return lines;
}
