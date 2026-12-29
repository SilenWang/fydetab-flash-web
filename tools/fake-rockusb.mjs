// A writable WebUSB-shaped rockusb device for local tests and the write
// benchmark. It implements the USBDevice surface usb-host.js uses, and enough
// of the rockusb LOADER protocol (TestUnitReady, the info reads, READ_LBA,
// WRITE_LBA, ERASE_LBA, DEVICE_RESET) to drive internal/uf's real state
// machine through the real worker.js / wasm.
//
// It is not a mock of the write path: every CBW is parsed, every WRITE_LBA data
// stage is applied to an in-memory flash, and CSWs echo the CBW tag. Bytes the
// writer sends are kept in the flash so READ_LBA and the runner's readback
// check see exactly what was transferred.

const SECTOR = 512;
const CBW_LENGTH = 31;
const CSW_LENGTH = 13;
const CBW_SIGNATURE = 0x43425355;
const CSW_SIGNATURE = 0x53425355;

const OP_TEST_UNIT_READY = 0x00;
const OP_READ_LBA = 0x14;
const OP_WRITE_LBA = 0x15;
const OP_ERASE_LBA = 0x25;
const OP_CHIP_INFO = 0x1b;
const OP_FLASH_INFO = 0x1a;
const OP_CAPABILITY = 0xaa;
const OP_STORAGE = 0x2b;
const OP_DEVICE_RESET = 0xff;

function bytesOf(data) {
  if (data instanceof Uint8Array) return data;
  if (data instanceof ArrayBuffer) return new Uint8Array(data);
  if (ArrayBuffer.isView(data)) return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  return new Uint8Array(0);
}

function padTo(bytes, length) {
  if (bytes.length >= length) return bytes.subarray(0, length);
  const out = new Uint8Array(length);
  out.set(bytes);
  return out;
}

function cswBytes(tag, status = 0) {
  const out = new Uint8Array(CSW_LENGTH);
  const view = new DataView(out.buffer);
  view.setUint32(0, CSW_SIGNATURE, true);
  view.setUint32(4, tag >>> 0, true);
  view.setUint32(8, 0, true);
  out[12] = status;
  return out;
}

/**
 * createFakeRockusbDevice builds one LOADER-mode board. It starts in LOADER
 * (bcdUSB bit0 = 1). A DEVICE_RESET with subcode 3 (RST_RESETMASKROM_SUBCODE,
 * sent by uf.Run for a LOADER start) flips the same object into the bare
 * MASKROM shape (bcdUSB bit0 = 0, no name strings); control transfers on that
 * shape model Download Boot, and closing it flips it back to LOADER. This is
 * what lets the real worker/wasm write path exercise the SIL-1445 flow.
 */
export function createFakeRockusbDevice({
  flashSectors = 0x18000, // 48 MiB by default; enough for a 32 MiB state write
  chip = '3588',
  serialNumber = 'FAKE-RK3588',
  seedIdb = true,
} = {}) {
  const flash = new Uint8Array(flashSectors * SECTOR);
  // A real LOADER board already carries a valid New IDB at LBA 64 (that is how
  // it was booted), and uf.Run keeps an existing RKNS block by default. Seeding
  // it exercises that path instead of rewriting the IDB.
  if (seedIdb) {
    const off = 64 * SECTOR;
    flash.set(new TextEncoder().encode('RKNS'), off);
    for (let i = 4; i < 0x400; i += 1) flash[off + i] = (i * 3) & 0xff;
  }

  const device = {
    vendorId: 0x2207,
    productId: 0x350b,
    usbVersionMajor: 2,
    usbVersionMinor: 0,
    usbVersionSubminor: 1, // bit0 = LOADER
    productName: `RK3588 fake (${chip})`,
    serialNumber,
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
    opened: false,
    claimed: [],
    stats: {
      controlTransferOut: 0,
      cbw: 0,
      writeBlocks: 0,
      writeBytes: 0,
      writeSectorsMax: 0,
      readLba: 0,
      erase: 0,
      dataOut: 0,
      dataOutBytes: 0,
      bulkInData: 0,
      bulkInCsw: 0,
      reset: 0,
      controlTransfersMaskrom: 0,
    },
    writes: [],
    resetSubcode: null,

    async open() {
      device.opened = true;
    },
    async selectConfiguration(value) {
      device.configuration = device.configurations.find((c) => c.configurationValue === value) ?? null;
    },
    async claimInterface(number) {
      device.claimed.push(number);
    },
    async releaseInterface(number) {
      device.claimed = device.claimed.filter((n) => n !== number);
    },
    async selectAlternateInterface() {},
    async close() {
      device.opened = false;
      pending = null;
      if (boardMode === 'maskrom' && maskromControls > 0) {
        setShape('loader');
        maskromControls = 0;
      }
    },
    async reset() {
      device.stats.reset += 1;
      pending = null;
    },

    async controlTransferOut(setup, data) {
      device.stats.controlTransferOut += 1;
      const bytes = bytesOf(data).byteLength;
      if (boardMode === 'maskrom') {
        // Download Boot's 0x0471/0x0472 vendor transfers land here.
        maskromControls += 1;
        device.stats.controlTransfersMaskrom += 1;
        return { status: 'ok', bytesWritten: bytes };
      }
      return { status: 'ok', bytesWritten: bytes };
    },

    async transferOut(endpoint, data) {
      if (!device.opened) throw new Error('fake: transferOut on a closed device');
      if (endpoint !== 2) throw new Error(`fake: bulk OUT on endpoint ${endpoint}, want 2`);
      const bytes = bytesOf(data);
      if (resetAfterCsw) throw new Error('fake: device reset and gone');
      if (boardMode === 'maskrom') {
        // A bare BootROM does not accept bulk CBWs (SIL-515).
        throw new Error('fake: maskrom stalls bulk CBWs');
      }
      if (bytes.byteLength === CBW_LENGTH) {
        const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
        if (view.getUint32(0, true) !== CBW_SIGNATURE) throw new Error('fake: bad CBW signature');
        const tag = view.getUint32(4, true);
        const dataLength = view.getUint32(8, true);
        const op = bytes[15];
        const subcode = bytes[16];
        const lba = view.getUint32(17, false);
        const sectors = view.getUint16(22, false);
        device.stats.cbw += 1;
        if (op === OP_DEVICE_RESET) device.resetSubcode = subcode;
        pending = { tag, op, subcode, lba, sectors, dataLength, needCsw: false };
        switch (op) {
          case OP_WRITE_LBA:
            if (dataLength !== sectors * SECTOR) {
              throw new Error(`fake: WRITE_LBA length ${dataLength} does not match ${sectors} sectors`);
            }
            break;
          case OP_ERASE_LBA: {
            const off = lba * SECTOR;
            const len = sectors * SECTOR;
            if (off + len > flash.length) throw new Error('fake: erase out of range');
            flash.fill(0xff, off, off + len);
            device.stats.erase += 1;
            pending.needCsw = true;
            break;
          }
          case OP_DEVICE_RESET:
          case OP_TEST_UNIT_READY:
            pending.needCsw = true;
            break;
          case OP_CHIP_INFO:
          case OP_FLASH_INFO:
          case OP_CAPABILITY:
          case OP_STORAGE:
          case OP_READ_LBA:
            pending.needCsw = false;
            break;
          default:
            throw new Error(`fake: unsupported opcode 0x${op.toString(16)}`);
        }
        return { status: 'ok', bytesWritten: bytes.byteLength };
      }

      if (!pending || pending.op !== OP_WRITE_LBA) {
        throw new Error(`fake: unexpected ${bytes.byteLength}-byte bulk OUT`);
      }
      if (bytes.byteLength !== pending.dataLength) {
        throw new Error(`fake: WRITE_LBA data ${bytes.byteLength} bytes, want ${pending.dataLength}`);
      }
      const off = pending.lba * SECTOR;
      if (off + bytes.byteLength > flash.length) {
        throw new Error(`fake: WRITE_LBA at LBA 0x${pending.lba.toString(16)} runs past flash`);
      }
      flash.set(bytes, off);
      device.stats.writeBlocks += 1;
      device.stats.writeBytes += bytes.byteLength;
      device.stats.writeSectorsMax = Math.max(device.stats.writeSectorsMax, pending.sectors);
      device.writes.push({ lba: pending.lba, bytes: bytes.byteLength });
      pending.needCsw = true;
      return { status: 'ok', bytesWritten: bytes.byteLength };
    },

    async transferIn(endpoint, length) {
      if (!device.opened) throw new Error('fake: transferIn on a closed device');
      if (endpoint !== 1) throw new Error(`fake: bulk IN on endpoint ${endpoint}, want 1`);
      if (resetAfterCsw) throw new Error('fake: device reset and gone');
      if (!pending) throw new Error('fake: bulk IN without a pending CBW');
      if (!pending.needCsw && length !== CSW_LENGTH) {
        const data = readData(pending.op, pending.lba, length);
        pending.needCsw = true;
        device.stats.bulkInData += 1;
        return { status: 'ok', data: new DataView(data.buffer, data.byteOffset, data.byteLength) };
      }
      if (length !== CSW_LENGTH) {
        throw new Error(`fake: op 0x${pending.op.toString(16)} has no ${length}-byte data stage`);
      }
      const csw = cswBytes(pending.tag, 0);
      const wasReset = pending.op === OP_DEVICE_RESET;
      const toMaskrom = wasReset && pending.subcode === 3;
      pending = null;
      device.stats.bulkInCsw += 1;
      if (toMaskrom) {
        // The loader reboots into the bare BootROM; the next getDevices()
        // lists a MASKROM-shaped device (same object, shared flash).
        setShape('maskrom');
        maskromControls = 0;
      } else if (wasReset) {
        resetAfterCsw = true;
      }
      return { status: 'ok', data: new DataView(csw.buffer) };
    },

    // --- test / benchmark helpers ----------------------------------------
    readFlash(lba, length) {
      const off = lba * SECTOR;
      return flash.slice(off, off + length);
    },
    writeFlash(lba, bytes) {
      flash.set(bytes, lba * SECTOR);
    },
    resetStats() {
      for (const key of Object.keys(device.stats)) device.stats[key] = 0;
      device.writes.length = 0;
    },
  };

  let pending = null;
  let resetAfterCsw = false;
  let boardMode = 'loader';
  let maskromControls = 0;

  function setShape(shape) {
    boardMode = shape;
    if (shape === 'maskrom') {
      device.usbVersionSubminor = 0;
      device.productName = '';
      device.serialNumber = '';
    } else {
      device.usbVersionSubminor = 1;
      device.productName = `RK3588 fake (${chip})`;
      device.serialNumber = serialNumber;
    }
  }

  function readData(op, lba, length) {
    switch (op) {
      case OP_CHIP_INFO:
        return padTo(Uint8Array.from(chip, (c) => c.charCodeAt(0)), length);
      case OP_FLASH_INFO: {
        const out = new Uint8Array(11);
        const view = new DataView(out.buffer);
        view.setUint32(0, flashSectors, true);
        view.setUint16(4, 128, true); // block size in sectors
        out[6] = 8;
        out[7] = 4;
        out[8] = 0;
        out[9] = 1; // TOSHIBA
        out[10] = 0x01; // CS0
        return padTo(out, length);
      }
      case OP_CAPABILITY:
        return padTo(new Uint8Array([0x0f, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00]), length);
      case OP_STORAGE:
        return padTo(new Uint8Array([0x01, 0x00, 0x00, 0x00]), length);
      case OP_READ_LBA: {
        const off = lba * SECTOR;
        if (off + length > flash.length) throw new Error('fake: READ_LBA out of range');
        device.stats.readLba += 1;
        return flash.slice(off, off + length);
      }
      default:
        throw new Error(`fake: opcode 0x${op.toString(16)} has no data stage`);
    }
  }

  return device;
}

export function createFakeUsb(devices) {
  return {
    async getDevices() {
      return devices;
    },
  };
}
