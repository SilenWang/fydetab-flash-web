// P8 log export: run the core's read-only STATE export and collect the zip.
//
// Kept out of worker.js/app.js so the flow is testable in node without a
// browser, a device or wasm: the core is injected, and the only interface used
// is the one cmd/wasm/logexport.go declares —
//
//   core.logExport(opts, onEvent, onChunk) -> Promise<JSON report>
//   core.logExportCancel()                 -> Promise<ack>
//
// onChunk receives the zip byte stream in order. The archive is assembled in
// JS rather than returned from Go as one buffer, so a large log tree only
// costs the page the Blob parts it would download anyway.

/** LOG_ZIP_NAME is the file the browser saves. */
export const LOG_ZIP_NAME = 'thoriumos-logs.zip';

/** LOG_EXPORT_DEFAULTS mirrors the Go defaults; the page sends no limit that
 *  would silently drop logs the hook itself wrote (20 MiB per file). */
export const LOG_EXPORT_DEFAULTS = Object.freeze({
  root: '/thoriumos-debug-logs',
  maxFileBytes: 256 * 1024 * 1024,
  maxTotalBytes: 1024 * 1024 * 1024,
});

/** FAILURE_KINDS is the closed set of error kinds the core classifies. */
export const FAILURE_KINDS = Object.freeze([
  'no-device',
  'not-loader',
  'no-partition',
  'ext4-invalid',
  'no-logs',
  'device-read',
  'unsupported',
  'cancelled',
  'internal',
]);

/**
 * failureKey maps a classified error kind to the locale key that explains it.
 * An unknown kind still gets a sentence instead of a raw identifier.
 */
export function failureKey(kind) {
  return FAILURE_KINDS.includes(kind) ? `logexport.reason.${kind}` : 'logexport.reason.internal';
}

/** assembleLogZip builds the downloadable archive from the received chunks. */
export function assembleLogZip(chunks) {
  const parts = (chunks ?? []).filter((chunk) => chunk && chunk.byteLength > 0);
  if (parts.length === 0) return null;
  return new Blob(parts, { type: 'application/zip' });
}

/**
 * createLogExporter wraps one core session.
 *
 * run() resolves to the report plus { blob, chunkBytes, chunkCount }. A
 * classified failure is a resolved report with ok:false, not a rejection: the
 * page always has a readable reason to show. A missing core or a broken
 * bridge rejects, because that is a page bug rather than a device condition.
 */
export function createLogExporter({ core } = {}) {
  let chunks = [];
  let running = false;

  function reset() {
    chunks = [];
  }

  async function run(opts = {}, { onEvent = () => {} } = {}) {
    if (!core || typeof core.logExport !== 'function') {
      throw new Error('log export is not available in this core');
    }
    if (running) throw new Error('a log export is already running');
    running = true;
    reset();

    const onChunk = (bytes) => {
      if (!bytes || bytes.byteLength === 0) return;
      // Copy: the core may reuse the Uint8Array it handed over.
      const copy = new Uint8Array(bytes.byteLength);
      copy.set(bytes);
      chunks.push(copy);
      onEvent('chunk', { bytes: copy.byteLength, chunks: chunks.length });
    };
    const onCoreEvent = (kind, payload) => {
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

    try {
      const text = await core.logExport({ ...LOG_EXPORT_DEFAULTS, ...opts }, onCoreEvent, onChunk);
      const report = typeof text === 'string' ? JSON.parse(text) : text;
      const chunkBytes = chunks.reduce((sum, chunk) => sum + chunk.byteLength, 0);
      const blob = report?.ok ? assembleLogZip(chunks) : null;
      const result = {
        ...report,
        blob,
        chunkBytes,
        chunkCount: chunks.length,
        zipBytes: report?.export?.zipBytes ?? chunkBytes,
      };
      if (report?.ok && (!result.blob || result.chunkBytes !== result.zipBytes)) {
        return {
          ...result,
          ok: false,
          blob: null,
          error: {
            kind: 'internal',
            message: 'zip stream is incomplete',
            detail: `received ${result.chunkBytes} of ${result.zipBytes} bytes`,
          },
        };
      }
      return result;
    } finally {
      running = false;
    }
  }

  function cancel() {
    if (!core || typeof core.logExportCancel !== 'function') return;
    core.logExportCancel().catch?.(() => {});
  }

  return {
    run,
    cancel,
    reset,
    get running() {
      return running;
    },
  };
}
