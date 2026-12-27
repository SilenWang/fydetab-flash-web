// P9: run the read-only loader diagnostics and read the low-LBA debug dump.
//
// Kept out of worker.js/app.js so both flows are testable in node without a
// browser, a device or wasm: the core is injected, and the only interface used
// is the one cmd/wasm/p9.go declares —
//
//   core.p9Diag(opts, onEvent)                    -> Promise<JSON report>
//   core.p9ReadDump(opts, onEvent, onChunk)       -> Promise<JSON report>
//   core.p9Cancel()                               -> Promise<ack>
//
// onChunk receives the gzip payload in order, so the archive is assembled in JS
// as Blob parts instead of being held in Go's heap as one buffer.

/** DIAG_REPORT_NAME is the file the browser saves after a diagnostic run. */
export const DIAG_REPORT_NAME = 'thoriumos-diag.json';

/** LBDUMP_NAME is the payload the P9 debug image left in low LBAs. */
export const LBDUMP_NAME = 'thoriumos-lbdump.tar.gz';

/** DIAG_DEFAULTS mirror the Go defaults. windowSectors 0x10000 is 32 MiB. */
export const DIAG_DEFAULTS = Object.freeze({
  windowSectors: 0x10000,
  probeSectors: 1,
  lengthTests: true,
});

/** LBDUMP_DEFAULTS: lba 0 means "scan the window". */
export const LBDUMP_DEFAULTS = Object.freeze({
  lba: 0,
  sectors: 0,
});

/** FAILURE_KINDS is the closed set of error kinds the core classifies. */
export const FAILURE_KINDS = Object.freeze([
  'no-device',
  'not-loader',
  'device-read',
  'no-gpt',
  'gpt-corrupt',
  'no-dump',
  'dump-corrupt',
  'dump-truncated',
  'dump-unsupported',
  'no-free-region',
  'cancelled',
  'internal',
]);

/** failureKey maps a classified error kind to the locale key explaining it. */
export function failureKey(kind) {
  return FAILURE_KINDS.includes(kind) ? `p9.reason.${kind}` : 'p9.reason.internal';
}

/** parseLBA accepts decimal or 0x-prefixed input; null means "not provided". */
export function parseLBA(text) {
  const raw = String(text ?? '').trim();
  if (raw === '') return null;
  const value = /^0x/i.test(raw) ? Number.parseInt(raw, 16) : Number.parseInt(raw, 10);
  if (!Number.isFinite(value) || value < 0) return undefined; // invalid
  return value;
}

/** assembleDump builds the downloadable archive from the received chunks. */
export function assembleDump(chunks) {
  const parts = (chunks ?? []).filter((chunk) => chunk && chunk.byteLength > 0);
  if (parts.length === 0) return null;
  return new Blob(parts, { type: 'application/gzip' });
}

/**
 * createP9Engine wraps one core session.
 *
 * runDiag() resolves to the report itself. readDump() resolves to the report
 * plus { blob, chunkBytes, chunkCount }. A classified failure is a resolved
 * report with ok:false, not a rejection: the page always has a readable reason.
 */
export function createP9Engine({ core } = {}) {
  let chunks = [];
  let running = false;

  function parse(text) {
    return typeof text === 'string' ? JSON.parse(text) : text;
  }

  function onCoreEvent(onEvent) {
    return (kind, payload) => {
      let parsed = payload;
      if (typeof payload === 'string') {
        try {
          parsed = JSON.parse(payload);
        } catch {
          parsed = { message: payload };
        }
      }
      onEvent(kind, parsed);
    };
  }

  async function runDiag(opts = {}, { onEvent = () => {} } = {}) {
    if (!core || typeof core.p9Diag !== 'function') {
      throw new Error('diagnostics are not available in this core');
    }
    if (running) throw new Error('a P9 operation is already running');
    running = true;
    try {
      const report = parse(await core.p9Diag({ ...DIAG_DEFAULTS, ...opts }, onCoreEvent(onEvent)));
      return report;
    } finally {
      running = false;
    }
  }

  async function readDump(opts = {}, { onEvent = () => {} } = {}) {
    if (!core || typeof core.p9ReadDump !== 'function') {
      throw new Error('low-LBA dump reading is not available in this core');
    }
    if (running) throw new Error('a P9 operation is already running');
    running = true;
    chunks = [];
    const onChunk = (bytes) => {
      if (!bytes || bytes.byteLength === 0) return;
      // Copy: the core may reuse the Uint8Array it handed over.
      const copy = new Uint8Array(bytes.byteLength);
      copy.set(bytes);
      chunks.push(copy);
      onEvent('chunk', { bytes: copy.byteLength, chunks: chunks.length });
    };
    try {
      const report = parse(await core.p9ReadDump({ ...LBDUMP_DEFAULTS, ...opts }, onCoreEvent(onEvent), onChunk));
      const chunkBytes = chunks.reduce((sum, chunk) => sum + chunk.byteLength, 0);
      const blob = report?.ok ? assembleDump(chunks) : null;
      const expected = report?.report?.payloadBytes ?? 0;
      if (report?.ok && expected > 0 && chunkBytes !== expected) {
        return {
          ...report,
          ok: false,
          blob: null,
          error: {
            kind: 'dump-corrupt',
            message: 'dump stream is incomplete',
            detail: `received ${chunkBytes} of ${expected} bytes`,
          },
        };
      }
      return { ...report, blob, chunkBytes, chunkCount: chunks.length };
    } finally {
      running = false;
    }
  }

  function cancel() {
    if (!core || typeof core.p9Cancel !== 'function') return;
    core.p9Cancel().catch?.(() => {});
  }

  return {
    runDiag,
    readDump,
    cancel,
    reset() {
      chunks = [];
    },
    get running() {
      return running;
    },
  };
}
