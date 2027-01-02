// Main-thread controller: one column, four questions.
//
//   1 下载镜像  可选：两个官方品牌 → 版本弹窗，点一行就把 URL 交给浏览器
//   2 选择镜像  选一个已经下载好的 .img / .zip；和 ① 没有先后关系
//   3 连接设备  已授权的 0x2207 设备、重连向导、写入条件
//   4 开始刷写  只差什么就说一句；写入与校验的细节都在日志里
//
// ① and ② are deliberately independent: ① only hands a URL to the browser's
// downloader and then forgets about it, so a user who already has the file can
// start at ② and never touch ①.
//
// The protocol decisions all live elsewhere: WebUSB in usb-host.js, the write
// state machine in the Go/WASM core, the gates in preflight.js. This file owns
// the page's state and the conversation with the worker.
//
// Nothing here is a demo path. The worker still knows how to run a mock device
// (its own tests use it), but the page never asks for it: what you see is the
// real WebUSB device or nothing at all.
//
// Every string that reaches a person is looked up through ./i18n.js; the page
// picks its language from navigator.languages (zh* → zh, en* → en, anything
// else → en) once, at startup, before the first render.

import { createWebUSBHost } from './usb-host.js';
import { CHECK_FIRST_COMMAND, CHECK_IMAGE, CHECK_LOADER, CHECK_PLAN, evaluatePreflight } from './preflight.js';
import { triggerDownload, matchCatalogEntry, loadCatalog, formatBytes, formatDuration, formatSpeed } from './images.js';
import {
  createHandleStore,
  listDirectoryImages,
  queryDirectoryPermission,
  requestDirectoryPermission,
  supportsDirectoryAccess,
  TARGET_DIR_KEY,
} from './dir-access.js';
import {
  deviceCardMeta,
  deviceDescriptor,
  listUsbDevices,
  matchAfterReenumeration,
  mergeShellState,
  ROCKCHIP_VENDOR_ID,
  selectedDevice,
} from './devices.js';
import { createLogStore } from './logs.js';
import { failureKey, LOG_ZIP_NAME } from './log-export.js';
import { DIAG_REPORT_NAME, LBDUMP_NAME, failureKey as p9FailureKey, parseLBA } from './p9.js';
import { createWakeLock, WAKE_STATUS } from './wake-lock.js';
import { applyDocument, hasMessage, resolveLocale, setLocale, t } from './i18n.js';
import { LOGOS } from './brand.js';
import {
  estimateFullVerifySeconds,
  evaluateVerification,
  shouldDefaultToFull,
  verificationLines,
  VERIFY_NONE,
} from './verify.js';

const $ = (id) => document.getElementById(id);

// Displayed in the first log line so a stale browser cache is easy to spot.
// Must match the service worker cache version in sw.js (checked by pwa.test).
const APP_VERSION = 'p9-1';

// `pixi run dev` serves on a loopback host. A service worker there would keep
// serving cached static files (cache-first) after the local source changed, so
// dev never registers one unless explicitly opted in with ?sw=1.
const LOCAL_DEV = (() => {
  const loc = globalThis.location;
  if (!loc || loc.protocol !== 'http:') return false;
  return loc.hostname === 'localhost' || loc.hostname === '127.0.0.1' || loc.hostname === '[::1]' || loc.hostname === '::1';
})();
const QUERY = new URLSearchParams(globalThis.location?.search ?? '');
const FORCE_SW = QUERY.has('sw');

// WRITE_LBA uses the upstream 128-sector (64 KiB) default. The core's size
// probe is opt-in only (Options.ProbeTransferLimit / UF_PROBE_TRANSFER_LIMIT,
// CLI); the page no longer enables it, because official upgrade_tool does not
// probe with extra scratch writes and the probe's 1024-sector write can be
// risky on the loader that is being replaced.

const ui = {
  banner: $('banner'),

  // download folder grant
  dirBar: $('dir-bar'),
  dirStatus: $('dir-status'),
  dirButton: $('btn-authorize-dir'),

  // 1 · download (optional)
  downloadButton: $('btn-download'),
  downloadTitle: $('tile-download-title'),
  downloadSub: $('tile-download-sub'),
  downloadDialog: $('download-dialog'),
  closeDownload: $('btn-close-download'),
  choices: $('image-choices'),
  versionList: $('version-list'),

  // 2 · local image
  imageDirButton: $('btn-image-dir'),
  imageDirSub: $('tile-image-dir-sub'),
  dirDialog: $('dir-dialog'),
  closeDir: $('btn-close-dir'),
  dirDialogPath: $('dir-dialog-path'),
  dirFiles: $('dir-files'),
  dirListNote: $('dir-list-note'),
  refreshDir: $('btn-refresh-dir'),
  imageButton: $('btn-image'),
  imageTitle: $('tile-image-title'),
  imageSub: $('tile-image-sub'),
  fileImage: $('file-image'),
  verifyProgress: $('verify-progress'),
  verifyBar: $('verify-bar'),
  verifyProgressText: $('verify-progress-text'),

  // 3 · device
  deviceButton: $('btn-device'),
  deviceTitle: $('tile-device-title'),
  deviceSub: $('tile-device-sub'),
  deviceDialog: $('device-dialog'),
  closeDevice: $('btn-close-device'),
  devices: $('devices'),
  authorize: $('btn-authorize'),
  refresh: $('btn-refresh'),
  reconnect: $('reconnect'),
  reconnectSteps: $('reconnect-steps'),
  reconnectAuth: $('btn-reconnect-auth'),
  reconnectDismiss: $('btn-reconnect-dismiss'),

  // 4 · write
  checklist: $('checklist'),
  eraseRow: $('erase-row'),
  eraseTitle: $('erase-title'),
  eraseMode: $('erase-mode'),
  eraseConfirm: $('chk-erase-confirm'),
  writeButton: $('btn-write'),
  writeTitle: $('tile-write-title'),
  writeChip: $('write-image-chip'),
  cancelWrite: $('btn-cancel-write'),
  writeProgress: $('write-progress'),
  writeBar: $('write-bar'),
  writeProgressText: $('write-progress-text'),
  writeFailure: $('write-failure'),
  writeFailureTitle: $('write-failure-title'),
  writeFailureDetail: $('write-failure-detail'),
  writeFailureSteps: $('write-failure-steps'),
  ctaHint: $('cta-hint'),
  wakeRow: $('wake-row'),
  wakeToggle: $('chk-keep-awake'),
  wakeStatus: $('wake-status'),
  wakeStatusText: $('wake-status-text'),

  // 4 · debug log export (P8: read-only STATE export)
  logExportRow: $('log-export'),
  logExportButton: $('btn-export-device-logs'),
  logExportStatus: $('log-export-status'),
  logExportProgress: $('log-export-progress'),
  logExportBar: $('log-export-bar'),
  logExportText: $('log-export-text'),
  logExportCancel: $('btn-cancel-log-export'),

  // 4 · P9 read-window diagnostics and low-LBA dump (read-only)
  p9Row: $('p9-diag'),
  p9DiagButton: $('btn-p9-diag'),
  p9Status: $('p9-status'),
  p9Lba: $('p9-lba'),
  p9Sectors: $('p9-sectors'),
  p9ReadDumpButton: $('btn-p9-read-dump'),
  p9Progress: $('p9-progress'),
  p9Bar: $('p9-bar'),
  p9Text: $('p9-text'),
  p9Cancel: $('btn-cancel-p9'),

  // 4 · P16 BootROM IDB recovery (recovery plan A, writes LBA 64 only)
  idbRow: $('idb-recovery'),
  idbButton: $('btn-idb-repair'),
  idbStatus: $('idb-recovery-status'),

  // 4 · log
  logLines: $('log-lines'),
  logCount: $('log-count'),
  logBody: $('log-body'),
  logEmpty: $('log-empty'),
  exportLog: $('btn-export-log'),
  toggleLog: $('btn-toggle-log'),

  // 5 · install / offline
  install: $('btn-install'),
  installNote: $('install-note'),
  reloadApp: $('btn-reload-app'),
  swNote: $('sw-note'),
};

const state = {
  ready: false,
  busy: false,
  coreVersion: '',
  deviceState: null,
  usbDevices: [],
  deviceRows: [],
  loggedDeviceDescriptors: new Set(),
  selectedKey: null,
  lastSelectedDevice: null,
  // Loader used by the core's `db`.
  loaderBytes: null,
  loaderName: '',
  loaderSource: 'none',
  loaderOverride: null,
  // Image + plan.
  image: null,
  imageKind: null, // file | zip
  imageName: '',
  imageLabel: '',
  imageMeta: { source: 'none', catalogId: null, catalogSize: null, sha256: null },
  imageSize: 0,
  plan: null,
  catalog: null,
  pickedBrand: null,
  // The target directory grant. `authorized` is session-only on purpose:
  // a reload starts false even if the handle is still in IndexedDB.
  dir: {
    supported: supportsDirectoryAccess(),
    handle: null,
    name: '',
    authorized: false,
    busy: false,
    forcePicker: false,
    listing: false,
  },
  verification: {
    status: 'none',
    level: VERIFY_NONE,
    summary: '',
    checks: [],
    allowsWrite: false,
    full: false,
    result: null,
  },
  verifying: false,
  verifyPhase: null,
  // The last release handed to the browser's downloader. Purely informational:
  // it only feeds ①'s subtitle, and ② works with or without it.
  lastDownload: '',
  eraseMode: 'none',
  eraseConfirmed: false,
  eraseChoiceNeeded: false,
  dbDone: false,
  ufRunning: false,
  ufProgress: 0,
  // P8: one read-only export at a time; the numbers are what the progress line
  // renders (bytes read from the device, not bytes in the zip).
  // P16: recovery plan A — write the image's raw RKNS IDB back to LBA 64.
  idbRepair: {
    running: false,
  },
  // P9: loader read-window diagnostics + low-LBA debug dump.
  p9: {
    diagRunning: false,
    dumpRunning: false,
    phase: '',
    percent: 0,
    bytesDone: 0,
    bytesTotal: 0,
    current: 0,
  },
  logExport: {
    running: false,
    phase: '',
    percent: 0,
    bytesDone: 0,
    bytesTotal: 0,
    filesDone: 0,
    filesTotal: 0,
    readBytes: 0,
    readBlocks: 0,
    cacheHits: 0,
  },
  writeDone: false,
  // The WRITE_LBA probe outcome of the last run (Report.TransferLimit); nil
  // before the first run or when the run stopped before probing, so the
  // exported NDJSON still shows what the probe adopted.
  transferLimit: null,
  // Item a failed run stopped at (RunError.nextItem): the next "start" resumes
  // there instead of rewriting every completed item.
  resumeItem: '',
  write: { startedAt: 0, phase: '', speed: 0, lastPercent: 0 },
  wake: { status: WAKE_STATUS.IDLE, enabled: true, supported: true, active: false, reason: '' },
  wakeLogged: null,
  errors: [],
  reconnect: { needed: false, cause: '', attempts: 0, since: null, waitingLoader: false },
  install: { event: null, installed: false },
  sw: { registration: null, updateReady: false, hadController: false, reloading: false },
};

const log = createLogStore({ limit: 5000 });
const MAX_LOG_NODES = 800;
const handleStore = createHandleStore();

let worker = null;
let rpcId = 0;
const pending = new Map();
let verifyToken = 0;

const usbHost = createWebUSBHost(globalThis.navigator?.usb);

// Screen Wake Lock: keeps the display on while a write runs, but never gates
// the write. Every state change lands in state.wake and is rendered below.
const wakeLock = createWakeLock({
  onChange: (snapshot) => {
    state.wake = snapshot;
    renderWakeLock();
  },
});

/** phaseLabel translates one phase id; an unknown id is shown as it came. */
const phaseLabel = (phase) => {
  if (!phase) return t('phase.write');
  const key = `phase.${phase}`;
  return hasMessage(key) ? t(key) : phase;
};

/** modeText translates a device mode; a consumer does not care what the
 *  BootROM calls it, only whether the board is ready to take the image. */
const modeText = (mode) => t(`mode.${String(mode ?? 'unknown').toLowerCase()}`);

const BRAND_ORDER = ['fydeos', 'openfyde'];
const BRAND_NAME = { fydeos: 'FydeOS', openfyde: 'openFyde' };

// ---------------------------------------------------------------------------
// Log panel
// ---------------------------------------------------------------------------

function appendLogLine(entry) {
  const li = document.createElement('li');
  li.className = 'log-line';
  li.dataset.level = entry.level;

  const ts = document.createElement('span');
  ts.className = 'log-ts';
  ts.textContent = entry.ts.slice(11, 19);

  const level = document.createElement('span');
  level.className = 'log-level';
  level.textContent = entry.level;

  const source = document.createElement('span');
  source.className = 'log-source';
  source.textContent = `[${entry.source}]`;

  const text = document.createElement('span');
  text.className = 'log-text';
  text.textContent = entry.text;

  li.append(ts, level, source, text);
  ui.logLines.appendChild(li);
  // Something went wrong: the log is where the detail lives, so open it.
  if (entry.level === 'error') setLogOpen(true);
  while (ui.logLines.children.length > MAX_LOG_NODES) ui.logLines.removeChild(ui.logLines.firstChild);
  ui.logBody.scrollTop = ui.logBody.scrollHeight;
  renderLogCount();
}

function setLogOpen(open) {
  ui.logBody.hidden = !open;
  ui.toggleLog.setAttribute('aria-expanded', String(open));
  ui.toggleLog.setAttribute('aria-label', open ? t('log.collapse') : t('log.expand'));
  renderLogCount();
}

function renderLogCount() {
  const counts = log.countByLevel();
  // Collapsed: only problems are worth a glance. The raw count is for people
  // who opened the log, not decoration next to the word "日志".
  const parts = [];
  if (counts.warn) parts.push(t('log.warnings', { count: counts.warn }));
  if (counts.error) parts.push(t('log.errors', { count: counts.error }));
  if (!ui.logBody.hidden && log.size > 0) parts.unshift(t('log.entries', { count: log.size }));
  ui.logCount.textContent = parts.join(' · ');
  ui.logEmpty.hidden = log.size > 0;
  // Export belongs to reading the log: collapsed or empty, there is nothing to
  // act on, so the button stays out of the way.
  ui.exportLog.hidden = ui.logBody.hidden || log.size === 0;
}

function initLogPanel() {
  log.subscribe((entry) => {
    if (!entry) {
      ui.logLines.replaceChildren();
      renderLogCount();
      return;
    }
    appendLogLine(entry);
  });
  renderLogCount();
}

/** downloadBinary is the one place a Blob becomes a file on disk. */
function downloadBinary(name, blob) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = name;
  document.body.appendChild(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 30000);
}

/** downloadBlob hands text (the NDJSON log) to the same downloader. */
function downloadBlob(name, text, type) {
  downloadBinary(name, new Blob([text], { type }));
}

function stamp() {
  return new Date().toISOString().replace(/[:.]/g, '-');
}

function exportLog() {
  const text = log.toNdjson({
    page: location.href,
    userAgent: navigator.userAgent,
    coreVersion: state.coreVersion || null,
    image: state.imageName || null,
    imageSource: state.imageMeta.source,
    verification: { status: state.verification.status, level: state.verification.level, summary: state.verification.summary },
    plan: state.plan ? { ok: state.plan.ok, facts: state.plan.facts ?? null, error: state.plan.error ?? null } : null,
    probe: { enabled: false, lba: null },
    transferLimit: state.transferLimit ?? null,
    // Descriptor evidence (SIL-1471): bcdUSB / productName / serialNumber of
    // every listed device, so the next round does not need the user to read
    // the device row or run another tool.
    devices: (state.deviceRows ?? []).map(deviceDescriptor),
    selectedDevice: deviceDescriptor(selectedDevice(state.deviceRows ?? [], state.selectedKey)),
    device: state.deviceState
      ? {
          mode: state.deviceState.mode,
          current: state.deviceState.current,
          selected: state.selectedKey,
          bcdUSB: selectedDevice(state.deviceRows ?? [], state.selectedKey)?.bcdUSB ?? null,
          productName: selectedDevice(state.deviceRows ?? [], state.selectedKey)?.productName ?? null,
          serialNumber: selectedDevice(state.deviceRows ?? [], state.selectedKey)?.serialNumber ?? null,
          officialMode: selectedDevice(state.deviceRows ?? [], state.selectedKey)?.officialMode ?? null,
        }
      : null,
  });
  downloadBlob(`fydetab-flash-${stamp()}.ndjson`, text, 'application/x-ndjson');
  log.info('log', t('log.exported', { count: log.size }));
}

// One USB transfer line in the log panel and its machine-readable twin in the
// exported NDJSON. `stage` (cbw/data/csw), `length` and `durationMs` are the
// three fields the write-path diagnosis reads: they separate a slow payload
// from slow per-exchange latency.
function transferLine(t) {
  return `${t.kind ?? ''} ${t.opName || ''}${t.stage ? `/${t.stage}` : ''} ${t.length ?? 0} B ${t.durationMs ?? 0} ms`;
}

function transferMeta(t) {
  const meta = {
    seq: t.seq,
    kind: t.kind ?? null,
    opName: t.opName || null,
    stage: t.stage ?? null,
    length: t.length ?? 0,
    durationMs: t.durationMs ?? 0,
    status: t.status ?? 'ok',
  };
  if (t.attempt > 1) meta.attempt = t.attempt;
  if (t.note) meta.note = t.note;
  return meta;
}

function logTransfer(t) {
  log.debug('usb', transferLine(t), transferMeta(t));
}

// ---------------------------------------------------------------------------
// Worker plumbing
// ---------------------------------------------------------------------------

function startWorker() {
  if (worker) worker.terminate();
  pending.clear();
  state.ready = false;
  worker = new Worker(new URL('./worker.js', import.meta.url), { type: 'module' });
  worker.onmessage = onWorkerMessage;
  worker.onerror = (event) => fatal(t('app.workerError', { message: event.message }));
}

function onWorkerMessage(event) {
  const msg = event.data;
  switch (msg.type) {
    case 'ready':
      state.ready = true;
      state.coreVersion = msg.version;
      log.info('core', t('core.ready', { version: msg.version }));
      updateButtons();
      // A reload used to show an empty list until the user pressed refresh:
      // list already-authorised devices and let the core run `ld` by itself.
      rediscoverDevices();
      break;
    case 'result':
      settle(msg);
      renderResult(msg.result);
      break;
    case 'uf-result':
      settle(msg);
      renderUfResult(msg.result);
      break;
    case 'uf-repair-result':
      settle(msg);
      applyIDBRepairResult(msg.result);
      break;
    case 'uf-plan-result':
      // Plan replies must not go through the write panel: doing that showed
      // every successful plan as a failed write (SIL-515).
      settle(msg);
      break;
    case 'uf-cancel':
      // The cancel acknowledgement has no panel to render. Settle the pending
      // request so it does not sit until its 15 s timeout and log a fake
      // "core did not answer" error over a cancel that did work.
      settle(msg);
      break;
    case 'log-export-event':
      renderLogExportEvent(msg);
      break;
    case 'log-export-result':
      settle(msg);
      applyLogExportResult(msg.result);
      break;
    case 'log-export-cancel':
      // Acknowledgement only: the running export reports its own end through
      // log-export-result (ok:false, kind 'cancelled').
      settle(msg);
      break;
    case 'p9-event':
      renderP9Event(msg);
      break;
    case 'p9-diag-result':
      settle(msg);
      applyP9DiagResult(msg.result);
      break;
    case 'p9-lbdump-result':
      settle(msg);
      applyP9DumpResult(msg.result);
      break;
    case 'p9-lbdump-cancel':
      // Acknowledgement only: the running read reports its own end through
      // p9-lbdump-result (ok:false, kind 'cancelled').
      settle(msg);
      break;
    case 'uf-event':
      renderUfEvent(msg);
      break;
    case 'verify-result':
      settle(msg);
      break;
    case 'verify-event':
      renderVerifyProgress(msg.payload);
      break;
    case 'image-loader': {
      const entry = pending.get(msg.id);
      if (entry) {
        pending.delete(msg.id);
        entry.resolve(msg);
      }
      break;
    }
    case 'zip':
      renderZip(msg);
      break;
    case 'zip-stats':
      log.debug(
        'image',
        t('image.zipStats', {
          size: formatBytes(msg.stats?.decodedBytes ?? 0),
          reads: msg.stats?.reads ?? 0,
        }),
      );
      break;
    case 'host':
      handleHostCall(msg);
      break;
    case 'error': {
      const entry = pending.get(msg.id);
      if (entry) {
        pending.delete(msg.id);
        entry.reject(new Error(msg.error));
      }
      reportError(msg.error);
      if (state.ufRunning) {
        state.ufRunning = false;
        wakeLock.release();
        updateButtons();
      }
      if (state.verifying) {
        state.verifying = false;
        state.verification = {
          ...state.verification,
          status: 'failed',
          allowsWrite: false,
          summary: t('verify.failed', { error: msg.error }),
        };
      }
      break;
    }
    case 'fatal':
      fatal(msg.error);
      break;
    case 'log':
      log.debug('worker', msg.message);
      break;
    default:
      log.debug('worker', t('worker.ignored', { type: msg.type }));
  }
}

function settle(msg) {
  const entry = pending.get(msg.id);
  if (!entry) return;
  pending.delete(msg.id);
  entry.resolve(msg.result);
}

async function handleHostCall(msg) {
  try {
    const fn = usbHost[msg.method];
    if (typeof fn !== 'function') throw new Error(`unknown host method ${msg.method}`);
    const value = await fn(...msg.args);
    const transfer = [];
    if (value && value.data instanceof ArrayBuffer) transfer.push(value.data);
    if (value && value.csw instanceof ArrayBuffer) transfer.push(value.csw);
    worker.postMessage({ type: 'host-reply', id: msg.id, ok: true, value }, transfer);
  } catch (err) {
    log.error('usb', `${msg.method}: ${err?.message ?? err}`);
    worker.postMessage({ type: 'host-reply', id: msg.id, ok: false, error: err?.message ?? String(err) });
  }
}

function fatal(message) {
  wakeLock.release();
  const text = t('app.bootFailed', { message });
  setBanner(text, 'error');
  log.error('core', text);
}

/** request posts one worker message and resolves when its reply arrives. */
function request(message, { timeoutMs = 600000 } = {}) {
  if (!worker) return Promise.reject(new Error(t('app.workerStopped')));
  const id = ++rpcId;
  const promise = new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    setTimeout(() => {
      if (pending.delete(id)) reject(new Error(t('app.timeout', { type: message.type })));
    }, timeoutMs);
  });
  worker.postMessage({ ...message, id });
  return promise;
}

function execCommand(line, { loader, loaderName } = {}) {
  if (!worker) return Promise.reject(new Error(t('app.workerStopped')));
  const id = ++rpcId;
  const promise = new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    setTimeout(() => {
      if (pending.delete(id)) reject(new Error(t('app.lineTimeout', { line })));
    }, 120000);
  });
  const transfer = [];
  let buffer = null;
  if (loader) {
    buffer = loader.buffer.slice(loader.byteOffset, loader.byteOffset + loader.byteLength);
    transfer.push(buffer);
  }
  worker.postMessage({ type: 'exec', id, line, loader: buffer, loaderName: loaderName ?? '' }, transfer);
  return promise;
}

function runLine(line, options) {
  if (!state.ready) {
    reportError(t('app.coreNotReady'));
    return Promise.resolve(null);
  }
  setBusy(true);
  return execCommand(line, options)
    .catch((err) => {
      reportError(err.message);
      return null;
    })
    .finally(() => setBusy(false));
}

// ---------------------------------------------------------------------------
// 1 · Image: brands, versions, local file
// ---------------------------------------------------------------------------

const sourceLabel = () => (state.imageMeta.source === 'directory' ? t('source.directory') : t('source.local'));

// ---------------------------------------------------------------------------
// Download folder authorisation
// ---------------------------------------------------------------------------

function dirLabel() {
  return state.dir.name || t('dir.unknownName');
}

/** renderDownloadTile says why ① is disabled or what it last handed off. */
function renderDownloadTile() {
  ui.downloadSub.textContent = !state.dir.authorized
    ? t('tile.downloadNeedsDir')
    : state.lastDownload
      ? t('tile.downloadSubDone', { label: state.lastDownload })
      : t('tile.downloadSub');
}

function renderDirDialogPath() {
  ui.dirDialogPath.textContent = state.dir.authorized ? t('dir.listPath', { name: dirLabel() }) : '';
}

/** renderDirectoryState keeps the grant row, the two gated tiles and the
 *  folder picker's path label in sync with state.dir. */
function renderDirectoryState() {
  const { supported, authorized, busy, name } = state.dir;
  ui.dirBar.dataset.state = authorized ? 'on' : 'off';
  ui.dirButton.textContent = authorized ? t('dir.change') : t('dir.authorize');
  ui.dirButton.disabled = busy || !supported;
  if (!supported) {
    ui.dirStatus.textContent = t('dir.unsupported');
  } else if (authorized) {
    ui.dirStatus.textContent = t('dir.on', { name: dirLabel() });
  } else if (name) {
    ui.dirStatus.textContent = t('dir.offSaved', { name });
  } else {
    ui.dirStatus.textContent = t('dir.off');
  }
  ui.imageDirSub.textContent = authorized ? t('tile.imageDirSub', { name: dirLabel() }) : t('tile.imageDirNeedsDir');
  renderDownloadTile();
  renderDirDialogPath();
}

/**
 * restoreDirectory reads the saved handle so the row can name it, but never
 * treats it as authorised: every reload starts locked until a click.
 */
async function restoreDirectory() {
  state.dir.supported = supportsDirectoryAccess();
  state.dir.authorized = false;
  if (!state.dir.supported || !handleStore) {
    renderDirectoryState();
    updateButtons();
    return;
  }
  try {
    const handle = await handleStore.get(TARGET_DIR_KEY);
    if (handle?.kind === 'directory') {
      state.dir.handle = handle;
      state.dir.name = handle.name || '';
      const permission = await queryDirectoryPermission(handle);
      log.info('dir', t('dir.restoredLog', { name: dirLabel() }));
      log.debug('dir', `saved folder permission: ${permission}`);
    }
  } catch (err) {
    log.warn('dir', t('dir.listFailed', { error: err?.message ?? err }));
  }
  state.dir.authorized = false;
  renderDirectoryState();
  updateButtons();
}

/** ensureDirectoryAccess re-checks the grant before opening ① or the folder
 *  picker; a permission revoked behind the page's back locks them again. */
async function ensureDirectoryAccess() {
  if (!state.dir.authorized || !state.dir.handle) return false;
  const permission = await queryDirectoryPermission(state.dir.handle);
  if (permission === 'granted') return true;
  state.dir.authorized = false;
  state.dir.forcePicker = true;
  renderDirectoryState();
  updateButtons();
  setBanner(t('dir.lost'), 'warn');
  log.warn('dir', t('dir.lost'));
  return false;
}

/** authorizeDirectory is the only place the download/folder-pick gate opens. */
async function authorizeDirectory() {
  if (!state.dir.supported) {
    setBanner(t('dir.unsupported'), 'error');
    log.warn('dir', t('dir.unsupported'));
    return;
  }
  if (state.dir.busy) return;
  state.dir.busy = true;
  renderDirectoryState();
  updateButtons();
  try {
    let handle = null;
    if (!state.dir.authorized && state.dir.handle && !state.dir.forcePicker) {
      // The handle survived the reload; ask for its permission again first.
      const permission = await requestDirectoryPermission(state.dir.handle);
      if (permission === 'granted') {
        handle = state.dir.handle;
      } else {
        state.dir.forcePicker = true;
        setBanner(t('dir.requestAgain'), 'warn');
        log.warn('dir', t('dir.requestAgain'));
        return;
      }
    } else {
      handle = await globalThis.showDirectoryPicker({
        id: 'fydetab-flash-images',
        mode: 'readwrite',
        startIn: 'downloads',
      });
      const permission = await requestDirectoryPermission(handle);
      if (permission !== 'granted') throw new Error(t('dir.lost'));
    }
    state.dir.handle = handle;
    state.dir.name = handle.name || '';
    state.dir.authorized = true;
    state.dir.forcePicker = false;
    if (handleStore) {
      try {
        await handleStore.set(TARGET_DIR_KEY, handle);
      } catch (err) {
        log.warn('dir', t('dir.saveFailed', { error: err?.message ?? err }));
      }
    }
    setBanner('');
    log.info('dir', t('dir.authorizedLog', { name: dirLabel() }));
  } catch (err) {
    if (err?.name === 'AbortError') {
      log.info('dir', t('dir.cancelled'));
      return;
    }
    state.dir.authorized = false;
    const message = err?.message ?? String(err);
    setBanner(t('dir.failed', { error: message }), 'error');
    log.error('dir', t('dir.failed', { error: message }));
  } finally {
    state.dir.busy = false;
    renderDirectoryState();
    updateButtons();
  }
}

/** openDirectoryDialog lists only the authorised folder's own image files. */
async function openDirectoryDialog() {
  if (!(await ensureDirectoryAccess())) {
    setBanner(t('tile.imageDirNeedsDir'), 'warn');
    return;
  }
  renderDirDialogPath();
  openDialog(ui.dirDialog);
  await refreshDirectoryList();
}

async function refreshDirectoryList() {
  if (state.dir.listing) return;
  if (!(await ensureDirectoryAccess())) {
    closeDialog(ui.dirDialog);
    return;
  }
  state.dir.listing = true;
  ui.refreshDir.disabled = true;
  ui.dirFiles.replaceChildren();
  ui.dirListNote.hidden = false;
  ui.dirListNote.textContent = t('dir.listReading');
  try {
    const result = await listDirectoryImages(state.dir.handle);
    if (!result.ok) {
      ui.dirListNote.textContent = t('dir.listFailed', { error: result.error });
      return;
    }
    if (result.files.length === 0) {
      ui.dirListNote.textContent = t('dir.listEmpty');
      return;
    }
    ui.dirListNote.hidden = true;
    ui.dirListNote.textContent = '';
    ui.dirFiles.replaceChildren(...result.files.map(renderDirectoryFile));
    if (result.truncated) {
      ui.dirListNote.hidden = false;
      ui.dirListNote.textContent = t('dir.listLimit', { count: result.files.length });
    }
  } catch (err) {
    const message = err?.message ?? String(err);
    ui.dirListNote.hidden = false;
    ui.dirListNote.textContent = t('dir.listFailed', { error: message });
    log.warn('dir', t('dir.listFailed', { error: message }));
  } finally {
    state.dir.listing = false;
    ui.refreshDir.disabled = false;
  }
}

function renderDirectoryFile(file) {
  const item = document.createElement('li');
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'version';

  const body = document.createElement('span');
  body.className = 'version-body';
  const name = document.createElement('span');
  name.className = 'version-name';
  name.textContent = file.name;
  const meta = document.createElement('span');
  meta.className = 'version-meta';
  meta.textContent = file.size != null ? formatBytes(file.size) : '';
  body.append(name, meta);
  button.appendChild(body);

  button.addEventListener('click', () => selectDirectoryImage(file));
  item.appendChild(button);
  return item;
}

async function selectDirectoryImage(file) {
  try {
    const blob = await file.handle.getFile();
    closeDialog(ui.dirDialog);
    await chooseImage(blob, { source: 'directory' });
  } catch (err) {
    if (err?.name === 'AbortError') return;
    const message = err?.message ?? String(err);
    setBanner(t('dir.openFailed', { error: message }), 'error');
    log.error('dir', t('dir.openFailed', { error: message }));
  }
}

async function loadCatalogIntoUI() {
  const catalog = await loadCatalog();
  if (!catalog.ok) {
    ui.choices.innerHTML = `<p class="muted">${t('image.catalogFailed')}</p>`;
    log.warn('image', catalog.error);
    return;
  }
  state.catalog = catalog;
  renderChoices();
  const versions = catalog.entries.filter((entry) => BRAND_NAME[entry.brand]).length;
  log.info(
    'image',
    t('image.catalogLog', { count: versions }) +
      (catalog.updated ? t('image.catalogUpdated', { date: catalog.updated }) : ''),
  );
  if (catalog.dropped.length > 0) log.warn('image', t('image.catalogDropped', { count: catalog.dropped.length }));
}

/** brandGroups returns the catalogue split by brand, newest first. */
function brandGroups() {
  const groups = new Map();
  for (const entry of state.catalog?.entries ?? []) {
    if (!BRAND_NAME[entry.brand]) continue;
    if (!groups.has(entry.brand)) groups.set(entry.brand, []);
    groups.get(entry.brand).push(entry);
  }
  return BRAND_ORDER.filter((brand) => groups.has(brand)).map((brand) => ({ brand, entries: groups.get(brand) }));
}

function renderChoices() {
  const groups = brandGroups();
  if (groups.length === 0) {
    ui.choices.innerHTML = `<p class="muted">${t('image.noVersions')}</p>`;
    ui.versionList.replaceChildren();
    return;
  }
  ui.choices.replaceChildren(
    ...groups.map(({ brand, entries }) => {
      const button = document.createElement('button');
      button.type = 'button';
      button.className = 'brand-button';
      button.dataset.brand = brand;
      button.setAttribute('aria-pressed', String(state.pickedBrand === brand));

      const logo = document.createElement('span');
      logo.className = 'brand-logo-wrap';
      logo.innerHTML = LOGOS[brand];
      const sub = document.createElement('span');
      sub.className = 'brand-sub';
      sub.textContent = entries[0].version;

      button.append(logo, sub);
      button.setAttribute('aria-label', t('image.brandAria', { brand: BRAND_NAME[brand], version: entries[0].version }));
      button.addEventListener('click', () => selectBrand(brand));
      return button;
    }),
  );
  renderVersions();
}

/** selectBrand shows that brand's versions below the two brand tiles. */
function selectBrand(brand) {
  state.pickedBrand = state.pickedBrand === brand ? null : brand;
  if (state.pickedBrand) log.info('image', t('image.viewBrand', { brand: BRAND_NAME[brand] }));
  renderChoices();
}

function renderVersions() {
  const group = brandGroups().find((item) => item.brand === state.pickedBrand);
  if (!group) {
    ui.versionList.replaceChildren();
    return;
  }
  ui.versionList.replaceChildren(
    ...group.entries.map((entry, index) => {
      const item = document.createElement('li');
      const button = document.createElement('button');
      button.type = 'button';
      button.className = 'version';

      const body = document.createElement('span');
      body.className = 'version-body';
      const name = document.createElement('span');
      name.className = 'version-name';
      name.textContent = entry.label;
      const meta = document.createElement('span');
      meta.className = 'version-meta';
      meta.textContent = [entry.size ? formatBytes(entry.size) : null, entry.released, entry.notes ? t('image.needsUnzip') : null]
        .filter(Boolean)
        .join(' · ');
      body.append(name, meta);
      button.appendChild(body);

      if (index === 0) {
        const tag = document.createElement('span');
        tag.className = 'version-tag';
        tag.textContent = t('image.latest');
        button.appendChild(tag);
      }

      button.addEventListener('click', () => {
        closeDialog(ui.downloadDialog);
        if (entry.url) startPlainDownload(entry);
        else if (entry.page) window.open(entry.page, '_blank', 'noreferrer');
      });
      item.appendChild(button);
      return item;
    }),
  );
}

async function openDownloadDialog() {
  if (!(await ensureDirectoryAccess())) {
    setBanner(t('download.needsDir'), 'warn');
    return;
  }
  if (!state.pickedBrand) state.pickedBrand = BRAND_ORDER[0] ?? null;
  renderChoices();
  openDialog(ui.downloadDialog);
}

/** openDialog works with or without <dialog>.showModal (old Safari). */
function openDialog(dialog) {
  if (typeof dialog?.showModal === 'function') dialog.showModal();
  else dialog?.setAttribute('open', '');
}

function closeDialog(dialog) {
  if (!dialog) return;
  if (typeof dialog.close === 'function') dialog.close();
  else dialog.removeAttribute('open');
}

/**
 * startPlainDownload hands one catalogue row to the browser's downloader and
 * forgets about it.
 *
 * This has to be a navigation (`<a download>`), not a `fetch`: the vendor
 * origins send no `Access-Control-Allow-Origin`, so script cannot read those
 * bytes at all (SIL-890). The browser's own downloader can, because it never
 * hands the body to the page.
 *
 * Nothing is remembered here on purpose: no "waiting for the download" state,
 * no hint, no link to ②. The file lands in the download folder and ② picks it
 * up whenever the user gets to it — possibly in another session.
 */
function startPlainDownload(entry) {
  const target = triggerDownload(entry);
  if (!target) {
    setBanner(t('download.noUrl'), 'warn');
    log.warn('download', t('download.noUrlLog', { label: entry.label }));
    return;
  }
  setBanner('');
  log.info('download', t('download.handedOff', { label: entry.label, url: target.url }));
  renderDownloadSummary(entry);
}

/** renderDownloadSummary records, factually, what was handed to the browser. */
function renderDownloadSummary(entry) {
  state.lastDownload = entry?.label ?? '';
  renderDownloadTile();
}

/** pickLocalImage is ② — a plain local file picker, independent of ①. */
async function pickLocalImage() {
  if (typeof globalThis.showOpenFilePicker === 'function') {
    try {
      const [handle] = await globalThis.showOpenFilePicker({
        types: [
          {
            description: t('image.pickerDescription'),
            accept: { 'application/octet-stream': ['.img', '.bin'], 'application/zip': ['.zip'] },
          },
        ],
        multiple: false,
      });
      const file = await handle.getFile();
      await chooseImage(file, { source: 'local' });
      return;
    } catch (err) {
      if (err?.name === 'AbortError') return;
      log.warn('image', t('image.pickerUnavailable', { error: err?.message ?? err }));
    }
  }
  ui.fileImage.click();
}

/** isZipPackage recognises the vendor package by name or MIME type. */
function isZipPackage(file) {
  if (!file) return false;
  const name = (file.name ?? '').toLowerCase();
  const type = (file.type ?? '').toLowerCase();
  return name.endsWith('.zip') || type === 'application/zip' || type === 'application/x-zip-compressed' || type === 'multipart/x-zip';
}

async function chooseImage(file, meta = {}) {
  if (!file) return;
  // ② is a local file, full stop. The catalogue is still consulted so the page
  // can show which official version this is (and warn when the size disagrees),
  // but the source stays "local image": ① may never have been used at all.
  const source = meta.source ?? 'local';
  const matched = meta.catalog ?? matchCatalogEntry(state.catalog?.entries ?? [], file);
  state.image = file;
  state.imageKind = isZipPackage(file) ? 'zip' : 'file';
  state.imageName = file.name;
  state.imageLabel = matched?.label ?? file.name;
  state.imageMeta = {
    source,
    catalogId: matched?.id ?? null,
    catalogSize: matched?.size ?? null,
    sha256: matched?.sha256 ?? null,
  };
  state.imageSize = file.size ?? 0;
  state.plan = null;
  state.writeDone = false;
  state.resumeItem = '';
  state.eraseChoiceNeeded = false;
  verifyToken += 1; // any verification still running belongs to the old image
  state.verifying = false;
  resetVerification();
  clearWriteFailure();
  setBanner('');
  renderImageSummary();
  // Nothing left to ask once a file is in: the drop target, the picker dialogs
  // and a file input all end here.
  closeDialog(ui.downloadDialog);
  closeDialog(ui.dirDialog);
  log.info(
    'image',
    t('image.selected', {
      name: file.name,
      size: formatBytes(file.size),
      source: sourceLabel(),
    }),
  );
  if (state.imageMeta.catalogSize && file.size && state.imageMeta.catalogSize !== file.size) {
    log.warn('image', t('image.sizeMismatch', { official: formatBytes(state.imageMeta.catalogSize) }));
  }
  resetEraseChoice();
  await planImage();
  await startVerification({});
}

/** renderImageSummary shows ②'s pick, independent of whether ① was used. */
function renderImageSummary() {
  const hasImage = Boolean(state.image);
  if (!hasImage) {
    ui.imageTitle.textContent = t('tile.image');
    ui.imageSub.textContent = t('tile.imageSub');
    ui.eraseRow.hidden = true;
    ui.writeChip.hidden = true;
    return;
  }
  ui.imageTitle.textContent = state.imageLabel || state.imageName;
  // One short line: how big it is, and whether it passed. Everything else the
  // page knows about the file belongs in the log.
  const verdict =
    state.verification.status === 'running'
      ? t('image.verdict.running')
      : state.verification.status === 'failed' || state.plan?.ok === false
        ? t('image.verdict.failed')
        : state.verification.status === 'none'
          ? t('image.verdict.preparing')
          : state.verification.full
            ? t('image.verdict.full')
            : t('image.verdict.quick');
  ui.imageSub.textContent = t('image.summary', {
    size: formatBytes(state.image?.size ?? state.imageSize ?? 0),
    verdict,
  });
  ui.imageButton.dataset.tone = state.verification.status === 'failed' || state.plan?.ok === false ? 'error' : '';
  // ③ carries the pick too: the system dialog is closed by now, and "what am I
  // about to overwrite" must stay answerable without reopening it.
  ui.writeChip.textContent = state.imageLabel || state.imageName;
  ui.writeChip.title = state.imageName && state.imageName !== state.imageLabel ? state.imageName : '';
  ui.writeChip.hidden = false;
  renderEraseChoice();
}

function renderZip(msg) {
  if (!msg) return;
  const entry = msg.entry ?? {};
  log.info('image', t('image.zipEntry', { name: entry.name ?? '?', size: formatBytes(entry.uncompressedSize ?? 0) }));
}

/** resetEraseChoice makes the tail decision an explicit act per image. */
function resetEraseChoice() {
  state.eraseConfirmed = false;
  ui.eraseConfirm.checked = false;
}

// ---------------------------------------------------------------------------
// Plan + loader (automatic; no buttons)
// ---------------------------------------------------------------------------

function planOptions() {
  const opts = { eraseTail: state.eraseMode, verify: false };
  if (state.loaderOverride) {
    opts.loaderBytes = state.loaderOverride.bytes;
    opts.loaderName = state.loaderOverride.name;
  }
  return opts;
}

function imagePayload(extra = {}) {
  if (!state.image) return null;
  if (state.imageKind === 'zip') return { zip: state.image, ...extra };
  return { file: state.image, ...extra };
}

async function planImage() {
  if (!state.ready) {
    log.warn('plan', t('plan.coreNotReady'));
    return;
  }
  const payload = imagePayload();
  if (!payload) return;
  setBusy(true);
  try {
    const result = await request({ type: 'uf-plan', ...payload, opts: planOptions() });
    renderPlan(result);
    if (result.ok) await fetchImageLoader();
  } catch (err) {
    reportError(t('plan.readFailed', { error: err.message }));
  } finally {
    setBusy(false);
  }
}

async function fetchImageLoader() {
  if (state.loaderOverride) return;
  const payload = imagePayload();
  if (!payload) return;
  try {
    const reply = await request({ type: 'image-loader', ...payload }, { timeoutMs: 60000 });
    if (reply.bytes && reply.bytes.byteLength > 0) {
      state.loaderBytes = reply.bytes;
      state.loaderSource = 'image';
      state.loaderName = reply.payload?.name ?? 'image loader';
      log.info('loader', t('loader.fromImage', { size: formatBytes(reply.bytes.byteLength) }));
    }
  } catch (err) {
    log.warn('loader', t('loader.readFailed', { error: err.message }));
  }
  updateButtons();
}

function renderPlan(result) {
  if (!result) return;
  state.plan = result;
  renderImageSummary();
  if (!result.ok) {
    log.error('plan', t('plan.cannotWrite', { error: result.error }));
    renderChecklist();
    updateButtons();
    return;
  }
  const facts = result.facts ?? {};
  log.info(
    'plan',
    t('plan.facts', {
      items: facts.items ?? 0,
      total: formatBytes(facts.totalBytes ?? 0),
      uncovered: formatBytes(facts.uncoveredBytes ?? 0),
      parts: facts.uncoveredPartitions || t('plan.noParts'),
    }),
  );
  if (result.loader?.chipCheck === 'mismatch') {
    log.error('plan', t('plan.loaderMismatch'));
  }
  state.dbDone = false;
  renderChecklist();
  updateButtons();
}

// ---------------------------------------------------------------------------
// 2 · Verification (log only; the gates in preflight.js decide)
// ---------------------------------------------------------------------------

const VERIFY_BUDGET_SECONDS = 120;

function resetVerification() {
  state.verification = {
    status: 'none',
    level: VERIFY_NONE,
    summary: t('verify.none'),
    checks: [],
    allowsWrite: false,
    full: false,
    result: null,
  };
  state.verifyPhase = null;
  ui.verifyProgress.hidden = true;
  ui.verifyBar.style.width = '0%';
  ui.verifyProgressText.textContent = '';
  renderImageSummary();
}

async function startVerification({ full = null, reason = '' } = {}) {
  const payload = imagePayload();
  if (!payload) return;
  if (!state.ready) {
    log.warn('verify', t('verify.coreNotReady'));
    return;
  }
  if (state.verifying || state.ufRunning) return;

  const token = ++verifyToken;
  state.verifying = true;
  state.verifyPhase = null;
  ui.verifyProgress.hidden = false;
  ui.verifyBar.style.width = '0%';
  ui.verifyProgressText.textContent = t('verify.started');
  state.verification = { ...state.verification, status: 'running', summary: t('verify.running'), allowsWrite: false };
  renderImageSummary();
  updateButtons();
  const started = performance.now();
  log.info('verify', reason ? t('verify.startLogReason', { reason }) : t('verify.startLog'));

  try {
    // 1. Quick verdict + a throughput sample: cheap, and it tells us whether a
    //    full scan fits the time budget.
    const quick = await request({ type: 'verify', ...payload, opts: { full: false, sampleMiB: 64 } });
    if (token !== verifyToken) return;

    const estimate = estimateFullVerifySeconds(quick);
    const preferred = full ?? shouldDefaultToFull(estimate);
    if (Number.isFinite(estimate)) {
      log.info(
        'verify',
        t('verify.speed', { speed: (quick.sample?.mibPerSec ?? 0).toFixed(0), estimate: formatDuration(estimate) }),
      );
    }

    if (!preferred) {
      applyVerification(evaluateVerification(quick, { formatBytes }), {
        estimate,
        elapsedMs: performance.now() - started,
        quick,
      });
      if (Number.isFinite(estimate) && estimate > VERIFY_BUDGET_SECONDS) {
        log.warn('verify', t('verify.quickOnly', { estimate: formatDuration(estimate) }));
      }
      return;
    }

    state.verifyPhase = { phase: '', startedAt: performance.now(), done: 0 };
    const fullResult = await request({ type: 'verify', ...payload, opts: { full: true } });
    if (token !== verifyToken) return;
    applyVerification(evaluateVerification(fullResult, { formatBytes }), {
      estimate,
      elapsedMs: performance.now() - started,
      quick,
      fullResult,
    });
  } catch (err) {
    if (token !== verifyToken) return;
    log.error('verify', t('verify.failed', { error: err.message }));
    state.verification = {
      ...state.verification,
      status: 'failed',
      allowsWrite: false,
      summary: t('verify.failed', { error: err.message }),
    };
    // No banner: the red line under the file name and the checklist row
    // already say it, and the parser's own words are in the log.
  } finally {
    if (token === verifyToken) {
      state.verifying = false;
      ui.verifyProgress.hidden = true;
      renderImageSummary();
      updateButtons();
    }
  }
}

function applyVerification(verdict, extra = {}) {
  state.verification = {
    ...verdict,
    result: extra.fullResult ?? extra.quick ?? null,
  };
  for (const line of verificationLines(verdict)) log.add(verdict.status === 'failed' ? 'error' : 'info', 'verify', line);
  const timing = (verdict.phases ?? [])
    .map((phase) => `${phaseLabel(phase.phase) || phase.phase} ${(phase.ms / 1000).toFixed(1)}s`)
    .join(' · ');
  if (timing) log.info('verify', t('verify.timing', { timing }));
  setBanner('');
  renderImageSummary();
  renderChecklist();
  updateButtons();
}

function renderVerifyProgress(payload) {
  if (!payload) return;
  const phase = payload.phase ?? '';
  if (!state.verifyPhase || state.verifyPhase.phase !== phase) {
    state.verifyPhase = { phase, startedAt: performance.now(), done: 0 };
  }
  state.verifyPhase.done = payload.doneBytes ?? 0;
  const elapsed = (performance.now() - state.verifyPhase.startedAt) / 1000;
  const speed = elapsed > 0 ? state.verifyPhase.done / elapsed : 0;
  const total = payload.totalBytes ?? 0;
  const remaining = speed > 0 && total > 0 ? Math.max(0, total - state.verifyPhase.done) / speed : null;
  const percent = total > 0 ? Math.min(100, payload.percent ?? 0) : 0;
  ui.verifyBar.style.width = `${percent}%`;
  const pieces = [phaseLabel(phase)];
  if (total > 0) {
    pieces.push(t('verify.ratio', { done: formatBytes(state.verifyPhase.done), total: formatBytes(total) }));
  }
  if (speed > 0) pieces.push(formatSpeed(speed));
  if (remaining !== null) pieces.push(t('time.remaining', { time: formatDuration(remaining) }));
  ui.verifyProgressText.textContent = pieces.join(' · ');
}

// ---------------------------------------------------------------------------
// 3 · Devices
// ---------------------------------------------------------------------------

async function refreshDeviceList() {
  const listed = await listUsbDevices(globalThis.navigator?.usb);
  state.usbDevices = listed.devices;
  if (!listed.ok) log.warn('device', listed.reason);
  renderDevices();
}

/** rediscoverDevices re-lists the WebUSB view and asks the core for `ld`, so
 *  the DevNo, mode and selection stay in one place. Safe to call on load: it
 *  only reads already-authorised devices and never opens the picker. */
async function rediscoverDevices() {
  await refreshDeviceList();
  if (state.ready) await runLine('ld');
}

function logDeviceDescriptors(rows) {
  for (const row of rows) {
    const descriptor = deviceDescriptor(row);
    if (!descriptor) continue;
    const signature = JSON.stringify([
      descriptor.key,
      descriptor.bcdUSB,
      descriptor.productName,
      descriptor.serialNumber,
      descriptor.mode,
      descriptor.officialMode,
    ]);
    if (state.loggedDeviceDescriptors.has(signature)) continue;
    state.loggedDeviceDescriptors.add(signature);
    log.info('device', t('device.descriptorLog', {
      vid: `0x${(descriptor.vendorId ?? 0).toString(16).padStart(4, '0')}`,
      pid: `0x${(descriptor.productId ?? 0).toString(16).padStart(4, '0')}`,
      mode: descriptor.modeLabel,
      bcdUSB: typeof descriptor.bcdUSB === 'number' ? `0x${descriptor.bcdUSB.toString(16).padStart(4, '0')}` : '?',
      productName: descriptor.productName || t('devices.unknown'),
      serialNumber: descriptor.serialNumber || t('devices.noSerial'),
      officialEmUsbType: descriptor.officialEmUsbType ?? '?',
      officialMode: descriptor.officialMode || 'UNKNOWN',
    }));
  }
}

function renderDevices() {
  const rows = mergeShellState(state.usbDevices, state.deviceState);
  state.deviceRows = rows;
  logDeviceDescriptors(rows);

  let current = selectedDevice(rows, state.selectedKey);
  if (!current && rows.length > 0) {
    const matched = matchAfterReenumeration(rows, state.lastSelectedDevice);
    if (matched.device) current = matched.device;
  }
  // `ld` already picks a device — its DevNo is what `db`/`uf` act on — so the
  // row it reports becomes the selection even when WebUSB has not been clicked.
  state.selectedKey = current ? current.key : null;
  state.lastSelectedDevice = current ?? state.lastSelectedDevice;

  ui.devices.replaceChildren(
    ...rows.map((row) => {
      const card = document.createElement('button');
      card.type = 'button';
      card.className = `device-card${row.key === state.selectedKey ? ' selected' : ''}`;
      card.dataset.selected = String(row.key === state.selectedKey);

      const icon = document.createElement('span');
      icon.className = 'device-icon';
      icon.setAttribute('aria-hidden', 'true');
      icon.innerHTML =
        '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"><rect x="8" y="2.5" width="8" height="19" rx="2" /><path d="M11 5.5h2" /></svg>';

      const body = document.createElement('span');
      body.className = 'device-body';
      const title = document.createElement('span');
      title.className = 'device-title';
      title.textContent = row.productName || t('device.rockchip');
      const meta = document.createElement('span');
      meta.className = 'device-meta';
      // Always show the descriptor values the official branch depends on:
      // mode, serial and bcdUSB (SIL-1471). productName is the card title.
      meta.textContent = deviceCardMeta(row);
      body.append(title, meta);

      const check = document.createElement('span');
      check.className = 'device-check';
      check.setAttribute('aria-hidden', 'true');
      check.innerHTML =
        '<svg viewBox="0 0 16 16" width="11" height="11" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 8.5 6.3 12 13 4.5" /></svg>';

      card.append(icon, body, check);
      card.addEventListener('click', () => selectDevice(row));
      return card;
    }),
  );

  ui.refresh.hidden = rows.length === 0 && !state.reconnect.needed;

  // The tile says only what a person needs: which board, and whether the
  // browser can already act on it.
  if (current) {
    ui.deviceTitle.textContent = current.productName || 'Fydetab Duo';
    ui.deviceSub.textContent = modeText(current.mode);
  } else if (rows.length > 1) {
    ui.deviceTitle.textContent = t('device.count', { count: rows.length });
    ui.deviceSub.textContent = t('device.pickOne');
  } else {
    ui.deviceTitle.textContent = t('tile.device');
    ui.deviceSub.textContent = t('tile.deviceSub');
  }

  renderChecklist();
  updateButtons();
}

async function selectDevice(row) {
  state.selectedKey = row.key;
  state.lastSelectedDevice = row;
  log.info(
    'device',
    t('device.selected', { mode: row.modeLabel, serial: row.serialNumber ? ` · ${row.serialNumber}` : '' }),
  );
  renderDevices();
  closeDialog(ui.deviceDialog);
  if (row.devNo != null && !state.ufRunning) await runLine(`cd ${row.devNo}`);
}

async function authorize() {
  if (!globalThis.navigator?.usb) {
    setBanner(t('device.noWebusb'), 'error');
    return;
  }
  try {
    const device = await navigator.usb.requestDevice({ filters: [{ vendorId: ROCKCHIP_VENDOR_ID }] });
    log.info('device', t('device.authorized', { name: device.productName || t('device.rockchip') }));
    await rediscoverDevices();
  } catch (err) {
    if (err.name === 'NotFoundError') {
      log.warn('device', t('device.authCancelled'));
      return;
    }
    log.error('device', t('device.authFailed', { error: err.message }));
    setBanner(t('device.connectFailed', { error: err.message }), 'error');
  }
}

function markReconnect(cause) {
  const wasNeeded = state.reconnect.needed;
  state.reconnect.needed = true;
  state.reconnect.cause = cause;
  state.reconnect.since = new Date().toISOString();
  if (!wasNeeded) {
    state.reconnect.attempts += 1;
    log.warn('device', t('device.reconnectNeeded', { cause }));
  }
  renderReconnect();
}

function clearReconnect(reason) {
  state.reconnect.waitingLoader = false;
  if (!state.reconnect.needed) return;
  state.reconnect.needed = false;
  state.reconnect.cause = '';
  log.info('device', t('device.reconnectCleared', { reason }));
  renderReconnect();
}

function renderReconnect() {
  const r = state.reconnect;
  ui.reconnect.hidden = !r.needed;
  if (!r.needed) {
    ui.reconnectSteps.replaceChildren();
    return;
  }
  const cause =
    r.cause === 'db'
      ? t('reconnect.cause.db')
      : r.cause === 'unplug'
        ? t('reconnect.cause.unplug')
        : r.cause === 'error'
          ? t('reconnect.cause.error')
          : t('reconnect.cause.unknown');
  const steps = [cause, t('reconnect.step.check'), t('reconnect.step.auto')];
  if (r.attempts >= 3) steps.push(t('reconnect.step.cable'));
  ui.reconnectSteps.replaceChildren(
    ...steps.map((text, index) => {
      const li = document.createElement('li');
      li.textContent = text;
      if (index === 0) li.className = 'reconnect-cause';
      return li;
    }),
  );
  ui.reconnectAuth.disabled = !globalThis.navigator?.usb;
}

// ---------------------------------------------------------------------------
// P8 · Debug log export (read-only, from the STATE partition over the loader)
// ---------------------------------------------------------------------------

function renderLogExport() {
  const le = state.logExport;
  const hasDevice = state.deviceRows.length > 0;
  const busy = state.busy || state.ufRunning || le.running;
  ui.logExportRow.hidden = !hasDevice;
  ui.logExportButton.disabled = busy || !hasDevice || !state.ready;
  ui.logExportProgress.hidden = !le.running;
  ui.logExportCancel.hidden = !le.running;
  ui.logExportCancel.disabled = !le.running;
  if (!le.running) return;
  const percent = Math.max(0, Math.min(100, le.percent ?? 0));
  ui.logExportBar.style.width = `${percent.toFixed(1)}%`;
  ui.logExportText.textContent = logExportProgressText(le);
}

function logExportProgressText(le) {
  if (le.phase === 'read') {
    return t('logexport.readProgress', {
      read: formatBytes(le.readBytes ?? 0),
      blocks: le.readBlocks ?? 0,
      hits: le.cacheHits ?? 0,
    });
  }
  const phase = le.phase === 'done' ? t('logexport.phase.done') : t('logexport.phase.write');
  const body = t('logexport.progress', {
    percent: (le.percent ?? 0).toFixed(1),
    done: formatBytes(le.bytesDone ?? 0),
    total: formatBytes(le.bytesTotal ?? 0),
    files: `${le.filesDone ?? 0}/${le.filesTotal ?? 0}`,
  });
  return `${phase} · ${body}`;
}

function renderLogExportEvent(msg) {
  const payload = msg.payload ?? {};
  if (msg.kind === 'event') {
    const level = payload.level === 'warn' ? 'warn' : payload.level === 'error' ? 'error' : 'info';
    log.add(level, 'logs', payload.message);
    return;
  }
  if (msg.kind !== 'progress') return;
  const le = state.logExport;
  le.phase = payload.phase ?? le.phase;
  if (typeof payload.percent === 'number') le.percent = payload.percent;
  if (typeof payload.bytesDone === 'number') le.bytesDone = payload.bytesDone;
  if (typeof payload.bytesTotal === 'number') le.bytesTotal = payload.bytesTotal;
  if (typeof payload.filesDone === 'number') le.filesDone = payload.filesDone;
  if (typeof payload.filesTotal === 'number') le.filesTotal = payload.filesTotal;
  const stats = payload.readStats ?? {};
  if (typeof stats.bytesRead === 'number') le.readBytes = stats.bytesRead;
  if (typeof stats.blocksRead === 'number') le.readBlocks = stats.blocksRead;
  if (typeof stats.cacheHits === 'number') le.cacheHits = stats.cacheHits;
  renderLogExport();
}

async function startLogExport() {
  if (state.logExport.running || !state.ready) return;
  if (state.deviceRows.length === 0) {
    setBanner(t('logexport.noDevice'), 'warn');
    return;
  }
  state.logExport = {
    running: true,
    phase: 'read',
    percent: 0,
    bytesDone: 0,
    bytesTotal: 0,
    filesDone: 0,
    filesTotal: 0,
    readBytes: 0,
    readBlocks: 0,
    cacheHits: 0,
  };
  renderLogExport();
  updateButtons();
  log.info('logs', t('logexport.started'));
  try {
    // A 20 MiB file is a single READ_LBA chunk per 64 KiB over USB; a large
    // tree legitimately takes minutes, so the RPC deadline is an hour rather
    // than the 10 minutes a flash run uses.
    // The result is rendered by onWorkerMessage ('log-export-result'); only a
    // transport-level rejection is handled here, so a finished export is
    // downloaded exactly once.
    await request({ type: 'log-export', opts: {} }, { timeoutMs: 3600000 });
  } catch (err) {
    state.logExport.running = false;
    log.error('logs', t('logexport.failedBanner', { reason: err.message }));
    setBanner(t('logexport.failedBanner', { reason: err.message }), 'error');
    renderLogExport();
    updateButtons();
  }
}

function applyLogExportResult(result) {
  state.logExport.running = false;
  renderLogExport();
  updateButtons();
  if (result?.ok) {
    if (result.blob) downloadBinary(LOG_ZIP_NAME, result.blob);
    const exportReport = result.export ?? {};
    log.info(
      'logs',
      t('logexport.done', {
        size: formatBytes(result.zipBytes ?? result.chunkBytes ?? 0),
        files: exportReport.files ?? 0,
        duration: formatDuration((result.durationMs ?? 0) / 1000),
      }),
    );
    setBanner(t('logexport.doneBanner'), 'info');
    return;
  }
  const error = result?.error ?? { kind: 'internal' };
  const reason = t(failureKey(error.kind));
  log.error('logs', `${t('logexport.failedBanner', { reason })}${error.detail ? ` — ${error.detail}` : ''}`);
  setBanner(t('logexport.failedBanner', { reason }), 'error');
}

function cancelLogExport() {
  if (!state.logExport.running) return;
  log.warn('logs', t('logexport.cancelSent'));
  request({ type: 'log-export-cancel' }, { timeoutMs: 15000 }).catch((err) => reportError(err.message));
}

// ---------------------------------------------------------------------------
// P9 · Loader read-window diagnostics and the low-LBA debug dump (read-only)
// ---------------------------------------------------------------------------

function renderP9() {
  const p9 = state.p9;
  const hasDevice = state.deviceRows.length > 0;
  const running = p9.diagRunning || p9.dumpRunning;
  const busy = state.busy || state.ufRunning || running || state.logExport.running || state.idbRepair.running;
  ui.p9Row.hidden = !hasDevice;
  ui.p9DiagButton.disabled = busy || !hasDevice || !state.ready;
  ui.p9ReadDumpButton.disabled = busy || !hasDevice || !state.ready;
  ui.p9Lba.disabled = busy || !state.ready;
  ui.p9Sectors.disabled = busy || !state.ready;
  ui.p9Progress.hidden = !running;
  ui.p9Cancel.hidden = !p9.dumpRunning;
  ui.p9Cancel.disabled = !p9.dumpRunning;
  if (!running) return;
  const percent = Math.max(0, Math.min(100, p9.percent ?? 0));
  ui.p9Bar.style.width = `${percent.toFixed(1)}%`;
  ui.p9Text.textContent = p9ProgressText(p9);
}

function p9ProgressText(p9) {
  if (p9.phase === 'scan') {
    return t('p9.scanProgress', {
      percent: (p9.percent ?? 0).toFixed(1),
      lba: `0x${(p9.current ?? 0).toString(16)}`,
      read: formatBytes(p9.bytesDone ?? 0),
    });
  }
  return t('p9.readProgress', {
    percent: (p9.percent ?? 0).toFixed(1),
    done: formatBytes(p9.bytesDone ?? 0),
    total: formatBytes(p9.bytesTotal ?? 0),
  });
}

function renderP9Event(msg) {
  const payload = msg.payload ?? {};
  if (msg.kind === 'event') {
    const level = payload.level === 'warn' ? 'warn' : payload.level === 'error' ? 'error' : 'info';
    log.add(level, 'logs', payload.message);
    return;
  }
  if (msg.kind !== 'progress') return;
  const p9 = state.p9;
  p9.phase = payload.phase ?? p9.phase;
  if (typeof payload.percent === 'number') p9.percent = payload.percent;
  if (typeof payload.bytesDone === 'number') p9.bytesDone = payload.bytesDone;
  if (typeof payload.bytesTotal === 'number') p9.bytesTotal = payload.bytesTotal;
  if (typeof payload.current === 'number') p9.current = payload.current;
  renderP9();
}

function readP9RegionInputs() {
  const lba = parseLBA(ui.p9Lba.value);
  if (lba === undefined) {
    setBanner(t('p9.invalidLba'), 'warn');
    return null;
  }
  const sectors = parseLBA(ui.p9Sectors.value);
  if (sectors === undefined) {
    setBanner(t('p9.invalidSectors'), 'warn');
    return null;
  }
  return { lba: lba ?? 0, sectors: sectors ?? 0 };
}

async function startP9Diag() {
  if (state.p9.diagRunning || state.p9.dumpRunning || !state.ready) return;
  if (state.deviceRows.length === 0) {
    setBanner(t('p9.noDevice'), 'warn');
    return;
  }
  state.p9 = { diagRunning: true, dumpRunning: false, phase: 'probe', percent: 0, bytesDone: 0, bytesTotal: 0, current: 0 };
  renderP9();
  updateButtons();
  log.info('logs', t('p9.diagStarted'));
  try {
    // The sweep probes ~40 LBAs plus the GPT; a minute is already generous,
    // but a board with a slow link can take longer, so allow ten.
    await request({ type: 'p9-diag', opts: {} }, { timeoutMs: 600000 });
  } catch (err) {
    state.p9.diagRunning = false;
    log.error('logs', t('p9.failedBanner', { reason: err.message }));
    setBanner(t('p9.failedBanner', { reason: err.message }), 'error');
    renderP9();
    updateButtons();
  }
}

async function startP9Dump() {
  if (state.p9.diagRunning || state.p9.dumpRunning || !state.ready) return;
  if (state.deviceRows.length === 0) {
    setBanner(t('p9.noDevice'), 'warn');
    return;
  }
  const region = readP9RegionInputs();
  if (!region) return;
  state.p9 = { diagRunning: false, dumpRunning: true, phase: 'scan', percent: 0, bytesDone: 0, bytesTotal: 0, current: 0 };
  renderP9();
  updateButtons();
  log.info('logs', t('p9.dumpStarted', { lba: region.lba > 0 ? `0x${region.lba.toString(16)}` : t('p9.auto') }));
  try {
    await request({ type: 'p9-lbdump', opts: region }, { timeoutMs: 1800000 });
  } catch (err) {
    state.p9.dumpRunning = false;
    log.error('logs', t('p9.failedBanner', { reason: err.message }));
    setBanner(t('p9.failedBanner', { reason: err.message }), 'error');
    renderP9();
    updateButtons();
  }
}

// ---------------------------------------------------------------------------
// P16 · BootROM IDB recovery (recovery plan A, SIL-1749)
// ---------------------------------------------------------------------------

function renderIDBRecovery() {
  const hasDevice = state.deviceRows.length > 0;
  const running = state.idbRepair.running;
  const busy =
    state.busy ||
    state.ufRunning ||
    state.p9.diagRunning ||
    state.p9.dumpRunning ||
    state.logExport.running ||
    running;
  ui.idbRow.hidden = !hasDevice;
  ui.idbButton.disabled = busy || !hasDevice || !state.ready;
  ui.idbButton.textContent = running ? t('idbrecover.running') : t('idbrecover.action');
}

function bytesToBase64(bytes) {
  const chunk = 0x8000;
  let bin = '';
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk));
  }
  return btoa(bin);
}

async function startIDBRepair() {
  if (state.idbRepair.running || !state.ready) return;
  if (state.deviceRows.length === 0) {
    setBanner(t('p9.noDevice'), 'warn');
    return;
  }
  const confirmed = globalThis.confirm ? globalThis.confirm(t('idbrecover.confirm')) : true;
  if (!confirmed) return;
  state.idbRepair.running = true;
  renderIDBRecovery();
  updateButtons();
  log.info('device', t('idbrecover.started'));
  try {
    // The known-good RKNS block is shipped next to the page; the core checks
    // its sha256 before sending any WRITE_LBA (recovery plan A).
    const resp = await fetch('./idb-rkns-lba64.bin');
    if (!resp.ok) throw new Error(`idb-rkns-lba64.bin: ${resp.status}`);
    const bytes = new Uint8Array(await resp.arrayBuffer());
    await request(
      {
        type: 'uf-repair-idb',
        idbBase64: bytesToBase64(bytes),
        opts: { deviceHandle: currentHandle(), timeoutMs: 600000 },
      },
      { timeoutMs: 600000 },
    );
  } catch (err) {
    state.idbRepair.running = false;
    log.error('device', t('idbrecover.failed', { reason: err.message }));
    setBanner(t('idbrecover.failed', { reason: err.message }), 'error');
    renderIDBRecovery();
    updateButtons();
  }
}

function applyIDBRepairResult(result) {
  state.idbRepair.running = false;
  renderIDBRecovery();
  updateButtons();
  if (result?.ok) {
    const idb = result.run?.idb ?? {};
    log.info(
      'device',
      t('idbrecover.done', {
        bytes: idb.bytes ?? 0,
        lba: idb.lba ?? 64,
        model: idb.model ?? '',
        verified: String(result.run?.idb?.verified ?? ''),
      }),
    );
    setBanner(t('idbrecover.doneBanner'), 'info');
    return;
  }
  const reason = result?.error || result?.kind || 'unknown';
  log.error('device', t('idbrecover.failed', { reason }));
  setBanner(t('idbrecover.failed', { reason }), 'error');
}

function applyP9DiagResult(result) {
  state.p9.diagRunning = false;
  renderP9();
  updateButtons();
  if (result?.ok) {
    const blob = new Blob([JSON.stringify(result, null, 2)], { type: 'application/json' });
    downloadBinary(DIAG_REPORT_NAME, blob);
    log.info(
      'logs',
      t('p9.diagDone', {
        partitions: result.gpt?.entries?.length ?? 0,
        free: formatBytes(result.gpt?.freeBytesInWindow ?? 0),
        window: formatBytes(result.scan?.boundary?.windowBytes ?? 0),
      }),
    );
    setBanner(t('p9.diagDoneBanner'), 'info');
    return;
  }
  const error = result?.error ?? { kind: 'internal' };
  const reason = t(p9FailureKey(error.kind));
  log.error('logs', `${t('p9.failedBanner', { reason })}${error.detail ? ` — ${error.detail}` : ''}`);
  setBanner(t('p9.failedBanner', { reason }), 'error');
}

function applyP9DumpResult(result) {
  state.p9.dumpRunning = false;
  renderP9();
  updateButtons();
  if (result?.ok && result.blob) {
    downloadBinary(LBDUMP_NAME, result.blob);
    log.info(
      'logs',
      t('p9.dumpDone', {
        size: formatBytes(result.report?.payloadBytes ?? result.chunkBytes ?? 0),
        lba: result.location?.lba ?? 0,
        sha: result.report?.payloadSha256 ?? '',
      }),
    );
    setBanner(t('p9.dumpDoneBanner'), 'info');
    return;
  }
  const error = result?.error ?? { kind: 'internal' };
  const reason = t(p9FailureKey(error.kind));
  log.error('logs', `${t('p9.failedBanner', { reason })}${error.detail ? ` — ${error.detail}` : ''}`);
  setBanner(t('p9.failedBanner', { reason }), 'error');
  if (error.kind === 'no-dump') {
    log.warn('logs', t('p9.noDumpHint'));
  }
}

function cancelP9() {
  if (!state.p9.dumpRunning) return;
  log.warn('logs', t('p9.cancelSent'));
  request({ type: 'p9-lbdump-cancel' }, { timeoutMs: 15000 }).catch((err) => reportError(err.message));
}

// ---------------------------------------------------------------------------
// 4 · Write
// ---------------------------------------------------------------------------

function evaluation() {
  const ds = state.deviceState;
  const verification = state.verification.status === 'none' ? null : state.verification;
  return evaluatePreflight({
    devices: ds?.devices ?? [],
    current: ds?.current ?? null,
    loader: state.plan?.loader ?? null,
    facts: state.plan?.facts ?? null,
    eraseMode: state.eraseMode,
    eraseConfirmed: state.eraseConfirmed,
    dbDone: state.dbDone,
    runInProgress: state.ufRunning || state.verifying,
    hasImage: Boolean(state.image),
    verification,
  });
}

function renderChecklist() {
  const result = evaluation();
  renderEraseChoice();
  // Nothing picked yet: the empty states already say what to do, so the
  // checklist stays away. Once there is something to check, it lists only the
  // conditions that do not hold — the enabled write button says the rest. The
  // tail decision has its own row right below, so it is not repeated here.
  const started = Boolean(state.image) || Boolean(state.deviceState) || state.reconnect.needed;
  const hasDevice = Boolean(state.deviceState?.devices?.length);
  // A broken image is the whole story; the plan and loader lines would only
  // restate it in more technical words.
  const imageBroken = result.items.some((item) => item.id === CHECK_IMAGE && item.status === 'fail');
  const blocking = started
    ? result.items.filter((item) => {
        // Only blocking conditions. Pending items ("选好镜像就会…") repeat what
        // the empty state already says, and a pass needs no announcement.
        if (item.status !== 'fail') return false;
        if (imageBroken && (item.id === CHECK_PLAN || item.id === CHECK_LOADER)) return false;
        // The tail decision and the download-boot step each have their own
        // moment; repeating them here would say the same thing twice. The tail
        // question waits for a device, so its row stays hidden until then too.
        if (item.id === CHECK_PLAN && state.plan?.facts?.uncoveredTails > 0) return false;
        if (item.id === CHECK_FIRST_COMMAND && !hasDevice) return false;
        return true;
      })
    : [];
  renderChecks(ui.checklist, blocking);
  ui.checklist.hidden = blocking.length === 0;
  updateButtons(result);
}

/** renderEraseChoice asks about the one thing the image leaves undecided. */
function renderEraseChoice() {
  const facts = state.plan?.facts;
  // Asked when it can be acted on: with a device present, right before the
  // write button would otherwise light up.
  const hasDevice = Boolean(state.deviceState?.devices?.length);
  state.eraseChoiceNeeded = Boolean(facts?.uncoveredTails > 0) && !state.eraseConfirmed && hasDevice;
  ui.eraseRow.hidden = !state.eraseChoiceNeeded;
  if (!state.eraseChoiceNeeded) return;
  ui.eraseTitle.textContent = t('erase.title', { size: formatBytes(facts.uncoveredBytes ?? 0) });
}

function renderChecks(container, checks) {
  container.replaceChildren(
    ...checks.map((item) => {
      const li = document.createElement('li');
      li.className = `check ${item.status}`;
      li.title = item.detail;
      const mark = document.createElement('span');
      mark.className = 'check-mark';
      mark.textContent = item.status === 'pass' ? '✓' : item.status === 'fail' ? '✗' : item.status === 'warn' ? '!' : '…';
      const body = document.createElement('span');
      body.className = 'check-body';
      const label = document.createElement('span');
      label.className = 'check-label';
      label.textContent = item.label;
      const detail = document.createElement('span');
      detail.className = 'check-detail';
      detail.textContent = item.detail;
      body.append(label, detail);
      li.append(mark, body);
      return li;
    }),
  );
}

async function startWrite() {
  const result = evaluation();
  if (!result.canWrite) {
    const missing = result.items.filter((item) => item.status !== 'pass').map((item) => `${item.label}：${item.detail}`);
    log.error('write', t('write.blocked', { missing: missing.join(t('verify.listSeparator')) }));
    renderChecklist();
    return;
  }
  const payload = imagePayload();
  if (!payload) return;
  const opts = { ...planOptions(), deviceHandle: currentHandle() };
  if (state.resumeItem) opts.startItem = state.resumeItem;
  // Ask for the screen wake lock before the write starts. It never throws and
  // never gates the write: refusal or a missing API only updates the status
  // line under the progress panel.
  wakeLock.acquire();
  state.ufRunning = true;
  state.ufProgress = 0;
  state.writeDone = false;
  state.transferLimit = null;
  state.reconnect.waitingLoader = false;
  state.write = { startedAt: performance.now(), phase: '', speed: 0, lastPercent: 0 };
  clearWriteFailure();
  ui.writeProgress.hidden = false;
  ui.writeBar.style.width = '0%';
  ui.writeProgressText.hidden = false;
  ui.writeProgressText.textContent = t('write.preparing');
  updateButtons();
  log.info(
    'write',
    t('write.started', {
      image: state.imageLabel || state.imageName,
      mode: state.eraseMode,
      verification: state.verification.summary,
    }),
  );
  if (state.resumeItem) log.info('write', t('write.resuming', { item: state.resumeItem }));
  try {
    await request({ type: 'uf-run', ...payload, opts });
  } catch (err) {
    log.error('write', t('write.failedLog', { error: err.message }));
    state.ufRunning = false;
    wakeLock.release();
    updateButtons();
  }
}

function cancelWrite() {
  if (!state.ufRunning) return;
  log.warn('write', t('write.cancelSent'));
  request({ type: 'uf-cancel' }, { timeoutMs: 15000 }).catch((err) => reportError(err.message));
}

function currentHandle() {
  const ds = state.deviceState;
  const list = ds?.devices ?? [];
  const current = list.find((d) => d.devNo === ds?.current) ?? (list.length === 1 ? list[0] : null);
  return current?.handle ?? '';
}

function renderUfEvent(msg) {
  const payload = msg.payload ?? {};
  if (msg.kind === 'event') {
    const level = payload.level === 'warn' ? 'warn' : payload.level === 'error' ? 'error' : 'info';
    log.add(level, 'write', payload.message);
    // The core is waiting for the board to come back as LOADER: show the
    // re-authorize prompt now, not when the wait times out (SIL-1383).
    if (payload.tag === 'reenum-wait') {
      state.reconnect.waitingLoader = true;
      markReconnect('db');
    } else if (payload.tag === 'reenum-done') {
      state.reconnect.waitingLoader = false;
      clearReconnect('db-complete');
    }
  } else if (msg.kind === 'progress') {
    state.ufProgress = payload.percent ?? 0;
    renderWriteProgress(payload);
  } else if (msg.kind === 'trace') {
    logTransfer(payload);
  }
}

function renderWriteProgress(payload) {
  const percent = Math.max(0, Math.min(100, payload.percent ?? 0));
  state.write.lastPercent = percent;
  const total = payload.totalBytes ?? 0;
  const done = total > 0 ? (percent / 100) * total : payload.itemDoneBytes ?? 0;
  const elapsed = (performance.now() - (state.write.startedAt || performance.now())) / 1000;
  const speed = elapsed > 0 ? done / elapsed : 0;
  state.write.speed = speed;
  const remaining = speed > 0 && total > done ? (total - done) / speed : null;
  ui.writeBar.style.width = `${percent}%`;
  const phase = phaseLabel(payload.phase);
  const pieces = [`${phase}${payload.item ? ` · ${payload.item}` : ''}`, `${percent.toFixed(1)}%`];
  if (speed > 0) pieces.push(formatSpeed(speed));
  pieces.push(t('write.elapsed', { time: formatDuration(elapsed) }));
  if (remaining !== null) pieces.push(t('time.remaining', { time: formatDuration(remaining) }));
  ui.writeProgressText.textContent = pieces.join(' · ');
  document.querySelector('#write-progress')?.classList.toggle('complete', percent >= 100);
  renderCtaHint(evaluation());
}

function renderUfResult(result) {
  state.ufRunning = false;
  // The write is over, however it ended (done, failed or cancelled): let the
  // screen sleep again.
  wakeLock.release();
  const run = result.run;
  state.reconnect.waitingLoader = false;
  // Both are worth having even on a failed run: the probe outcome says which
  // WRITE_LBA size was adopted, and the trace summary says how much of the
  // transfer trace the log actually holds.
  state.transferLimit = run?.transferLimit ?? null;
  if (result.trace) {
    log.info(
      'write',
      t('write.traceSampled', {
        kept: result.trace.exchangesKept ?? 0,
        seen: result.trace.exchangesSeen ?? 0,
        transfers: result.trace.transfersKept ?? 0,
      }),
    );
  }
  if (run?.transferLimit) logTransferLimit(run.transferLimit);
  // A failed write remembers where it stopped: reconnecting and pressing
  // "start" again continues from that item (the runner's StartItem), so a
  // 7.8 GiB image does not have to be rewritten from the beginning.
  state.resumeItem = run?.error?.nextItem ?? '';
  if (state.resumeItem) log.warn('write', t('write.resumeNext', { item: state.resumeItem }));
  if (!result.ok || !run) {
    const message = result.error || t('write.failed');
    log.error('write', message);
    renderWriteFailure(run?.error ?? { codeName: result.kind ?? 'WRITE_FAILED', detail: message });
    updateButtons();
    renderChecklist();
    return;
  }
  log.info(
    'write',
    t('write.result', {
      result: run.ok ? t('write.result.ok') : t('write.result.fail'),
      written: formatBytes(run.bytesWritten),
      erased: formatBytes(run.bytesErased),
      duration: (run.durationMs / 1000).toFixed(1),
    }),
  );
  for (const phase of run.phases ?? []) {
    log.debug('write', `${phase.phase} ${phase.name} — ${phase.status}${phase.note ? ` (${phase.note})` : ''}`);
  }
  if (run.error) renderRunFailure(run.error);
  if (run.ok) {
    clearReconnect('write-complete');
    state.resumeItem = '';
    state.dbDone = true;
    state.writeDone = true;
    ui.writeBar.style.width = '100%';
    document.querySelector('#write-progress')?.classList.add('complete');
    ui.writeProgressText.textContent = t('write.complete', {
      written: formatBytes(run.bytesWritten),
      time: formatDuration((run.durationMs ?? 0) / 1000),
    });
    setBanner(t('write.doneBanner'), 'info');
  } else {
    renderWriteFailure(run.error ?? { codeName: 'WRITE_FAILED', detail: t('write.notFinished') });
  }
  updateButtons();
  renderChecklist();
  runLine('ld');
}

// logTransferLimit records how the WRITE_LBA size was chosen when 方案 2 ran:
// the adopted sectors, the scratch LBA, and every probe attempt (✓/✗).
function logTransferLimit(tl) {
  const fallback = tl.fallback ? t('write.transferLimitFallback') : '';
  log.info(
    'write',
    `${t('write.transferLimit', {
      selected: tl.selectedSectors,
      initial: tl.initialSectors,
      lba: Number(tl.lba ?? 0).toString(16),
    })}${fallback}`,
  );
  if (tl.attempts?.length) {
    log.debug(
      'write',
      t('write.probeAttempts', {
        attempts: tl.attempts
          .map((a) => `${a.sectors} ${a.ok ? '✓' : '✗'}${a.detail ? `（${a.detail}）` : ''}`)
          .join(' · '),
      }),
    );
  }
}

function renderRunFailure(error) {
  const category = error.category ? ` [${error.category}]` : '';
  state.errors.push(`${error.codeName}${category}: ${error.detail || ''}`);
  log.error('write', `${error.codeName}${category} (${error.code}) ${error.phase}${error.item ? `/${error.item}` : ''}: ${error.detail ?? ''}`);
  renderWriteFailure(error);
}

/** renderWriteFailure always ends with a next step the user can actually take. */
function renderWriteFailure(error = {}) {
  ui.writeFailure.hidden = false;
  ui.writeFailureTitle.textContent = t('write.failureTitle', {
    code: error.codeName ?? t('write.unknownError'),
    number: error.code ? t('write.codeSuffix', { code: error.code }) : '',
  });
  ui.writeFailureDetail.textContent = [error.detail, error.hint].filter(Boolean).join(' ');
  // P14: a transient USB drop is not a fatal image/write error. Give the
  // user the matching next step instead of the generic retry/power/cable list.
  const stepKeys =
    error.category === 'write-device-changed'
      ? ['write.step.deviceChanged', 'write.step.power', 'write.step.cable']
      : error.category === 'write-device-lost'
        ? ['write.step.transient', 'write.step.power', 'write.step.cable']
        : ['write.step.retry', 'write.step.power', 'write.step.cable'];
  const steps = stepKeys.map((key) => t(key));
  ui.writeFailureSteps.replaceChildren(
    ...steps.map((text) => {
      const li = document.createElement('li');
      li.textContent = text;
      return li;
    }),
  );
}

function clearWriteFailure() {
  ui.writeFailure.hidden = true;
  ui.writeFailureTitle.textContent = t('write.failed');
  ui.writeFailureDetail.textContent = '';
  ui.writeFailureSteps.replaceChildren();
}

const WAKE_COPY = {
  [WAKE_STATUS.IDLE]: 'wake.idle',
  [WAKE_STATUS.REQUESTING]: 'wake.requesting',
  [WAKE_STATUS.HELD]: 'wake.held',
  [WAKE_STATUS.RELEASED]: 'wake.released',
  [WAKE_STATUS.DENIED]: 'wake.denied',
  [WAKE_STATUS.UNSUPPORTED]: 'wake.unsupported',
  [WAKE_STATUS.DISABLED]: 'wake.disabled',
};

/** renderWakeLock shows whether the page currently holds the no-sleep lock. */
function renderWakeLock() {
  const w = state.wake;
  ui.wakeToggle.checked = w.enabled;
  ui.wakeRow.dataset.state = w.status;
  ui.wakeRow.dataset.held = w.status === WAKE_STATUS.HELD ? 'true' : 'false';
  ui.wakeStatusText.textContent = t(WAKE_COPY[w.status] ?? 'wake.idle');
  ui.wakeStatus.title = w.status === WAKE_STATUS.DENIED && w.reason ? w.reason : '';
  if (state.wakeLogged === w.status) return;
  state.wakeLogged = w.status;
  if (w.status === WAKE_STATUS.HELD) log.info('wake', t('wake.log.held'));
  else if (w.status === WAKE_STATUS.DENIED) log.warn('wake', t('wake.log.denied', { error: w.reason || 'unknown' }));
  else if (w.status === WAKE_STATUS.RELEASED) log.warn('wake', t('wake.log.released'));
  else if (w.status === WAKE_STATUS.DISABLED) log.info('wake', t('wake.log.disabled'));
}

// ---------------------------------------------------------------------------
// Rendering helpers
// ---------------------------------------------------------------------------

function reportError(message) {
  const text = String(message);
  state.errors.push(text);
  log.error('app', text);
}

function setBusy(busy) {
  state.busy = busy;
  updateButtons();
}

function updateButtons(precomputed) {
  const supported = Boolean(globalThis.navigator?.usb);
  const busy = state.busy || state.ufRunning;
  const result = precomputed ?? evaluation();

  // With a board already on the bench the connect target would only repeat
  // what the device row says, so it steps aside.
  ui.authorize.hidden = state.deviceRows.length > 0;
  ui.authorize.disabled = busy || !supported;
  ui.refresh.disabled = busy || !state.ready;
  ui.dirButton.disabled = state.dir.busy || !state.dir.supported;
  // The folder grant is the only prerequisite for ① and the folder picker;
  // the manual picker and drop target remain available without it.
  ui.downloadButton.disabled = busy || !state.dir.authorized;
  ui.imageDirButton.disabled = busy || !state.dir.authorized;
  ui.imageButton.disabled = busy;
  ui.fileImage.disabled = state.ufRunning;
  ui.writeButton.disabled = !result.canWrite;
  ui.writeButton.dataset.state = state.ufRunning ? 'running' : state.writeDone ? 'done' : '';
  ui.writeTitle.textContent = state.ufRunning
    ? t('write.title.running')
    : state.writeDone
      ? t('write.title.done')
      : t('action.start');
  ui.cancelWrite.disabled = !state.ufRunning;
  ui.cancelWrite.hidden = !state.ufRunning;
  ui.eraseMode.disabled = state.ufRunning;
  ui.eraseConfirm.disabled = state.ufRunning;
  renderLogExport();
  renderP9();
  renderIDBRecovery();

  renderCtaHint(result);
}

/** renderCtaHint says the one thing that is still missing. */
function renderCtaHint(result) {
  if (state.ufRunning) {
    const percent = Math.round(state.write.lastPercent ?? 0);
    ui.ctaHint.textContent = percent > 0 ? t('cta.running', { percent }) : t('cta.preparing');
    return;
  }
  if (!state.image) {
    ui.ctaHint.textContent = t('cta.pickImage');
    return;
  }
  if (state.deviceRows.length === 0) {
    ui.ctaHint.textContent = t('cta.connect');
    return;
  }
  if (state.writeDone) {
    ui.ctaHint.textContent = t('cta.autoReboot');
    return;
  }
  if (state.eraseChoiceNeeded) {
    ui.ctaHint.textContent = t('cta.confirmErase');
    return;
  }
  if (result.canWrite) {
    ui.ctaHint.textContent = t('cta.overwrite');
    return;
  }
  // Anything else that blocks is already spelled out in the list above.
  ui.ctaHint.textContent = t('cta.almost');
}

function setBanner(text, tone = 'warn') {
  if (!text) {
    ui.banner.hidden = true;
    ui.banner.textContent = '';
    return;
  }
  if (ui.banner.textContent === text && !ui.banner.hidden) return;
  ui.banner.hidden = false;
  ui.banner.dataset.tone = tone;
  ui.banner.textContent = text;
  log.add(tone === 'error' ? 'error' : tone === 'warn' ? 'warn' : 'info', 'banner', text);
}

function renderResult(result) {
  if (!result) return;
  for (const line of result.lines ?? []) log.info('core', line);
  if (result.error) {
    log.error('core', `✗ ${result.error.codeName} (${result.error.code})${result.error.hint ? ` — ${result.error.hint}` : ''}`);
  }
  if (result.state) {
    const previousMode = state.deviceState?.mode;
    state.deviceState = result.state;
    if (result.state.mode === 'LOADER') state.dbDone = true;
    if (previousMode === 'MASKROM' && result.state.mode === 'LOADER') {
      log.info('device', t('device.enteredLoader'));
      clearReconnect('db-complete');
    }
    renderDevices();
    if (result.state.awaitingReenumeration) markReconnect('db');
  }
  if (result.transfers?.length) {
    for (const t of result.transfers) logTransfer(t);
  }
  state.errors = [];
  renderChecklist();
  updateButtons();
}

// ---------------------------------------------------------------------------
// Install prompt (PWA) and service worker
// ---------------------------------------------------------------------------

function renderInstall() {
  // One button, no sentence: the browser's own install prompt explains itself.
  ui.install.hidden = !(state.install.event && !state.install.installed);
  ui.installNote.textContent = state.install.installed ? t('pwa.installed') : '';
}

async function promptInstall() {
  const event = state.install.event;
  if (!event) return;
  try {
    event.prompt();
    const choice = await event.userChoice;
    log.info('pwa', t('pwa.installChoice', { outcome: choice?.outcome ?? 'unknown' }));
  } catch (err) {
    log.error('pwa', t('pwa.installFailed', { error: err.message }));
  } finally {
    state.install.event = null;
    renderInstall();
  }
}

async function registerServiceWorker() {
  if (!('serviceWorker' in navigator)) {
    ui.swNote.textContent = t('pwa.noServiceWorker');
    return;
  }
  if (LOCAL_DEV && !FORCE_SW) {
    // Local dev: always take files from the network. Unregister any worker left
    // behind by an older dev session and drop its caches so it cannot shadow
    // the current source. ?sw=1 opts in when testing the offline path.
    ui.swNote.textContent = t('pwa.devNoCache');
    const clearCaches = async () => {
      if (!globalThis.caches?.keys) return;
      const names = await caches.keys();
      await Promise.all(names.filter((name) => name.startsWith('fydetab-flash-web-')).map((name) => caches.delete(name)));
    };
    try {
      const registrations = (await navigator.serviceWorker.getRegistrations?.()) ?? [];
      await Promise.all(registrations.map((registration) => registration.unregister()));
      await clearCaches();
      // An already-controlling worker can still finish its current navigation
      // after unregister (cache-first) and re-create its cache once; sweep again.
      if (navigator.serviceWorker.controller) {
        navigator.serviceWorker.addEventListener('controllerchange', () => { clearCaches().catch(() => {}); }, { once: true });
        setTimeout(() => { clearCaches().catch(() => {}); }, 500);
      }
    } catch (err) {
      log.error('pwa', t('pwa.swRegisterFailed', { error: err.message }));
    }
    return;
  }
  try {
    state.sw.hadController = Boolean(navigator.serviceWorker.controller);
    const registration = await navigator.serviceWorker.register('./sw.js', {
      scope: './',
      updateViaCache: 'none',
    });
    state.sw.registration = registration;
    registration.addEventListener('updatefound', () => {
      const installing = registration.installing;
      if (!installing) return;
      installing.addEventListener('statechange', () => {
        if (installing.state === 'installed' && navigator.serviceWorker.controller) {
          state.sw.updateReady = true;
          renderSwNote();
          setBanner(t('pwa.updateReady'), 'info');
        }
      });
    });
    navigator.serviceWorker.addEventListener('controllerchange', () => {
      renderSwNote();
      // A new worker claimed a previously controlled page: reload once so the
      // page actually runs the new code. Never interrupt an operation or a
      // flash in progress; leave the update banner for the user to apply.
      if (!state.sw.hadController || state.sw.reloading) return;
      if (state.busy || state.ufRunning || state.verifying) {
        state.sw.updateReady = true;
        renderSwNote();
        setBanner(t('pwa.updateReady'), 'info');
        return;
      }
      state.sw.reloading = true;
      globalThis.location?.reload?.();
    });
    // Ask for a fresh worker on every launch and whenever a backgrounded tab
    // comes back to the foreground; old installed PWAs otherwise sit on their
    // cached shell for a long time.
    const checkForUpdate = () => registration.update?.().catch(() => {});
    checkForUpdate();
    globalThis.document?.addEventListener?.('visibilitychange', () => {
      if (globalThis.document.visibilityState === 'visible') checkForUpdate();
    });
    renderSwNote();
  } catch (err) {
    ui.swNote.textContent = t('pwa.registerFailed', { error: err.message });
    log.error('pwa', t('pwa.swRegisterFailed', { error: err.message }));
  }
}

function renderSwNote() {
  const controlled = Boolean(navigator.serviceWorker?.controller);
  ui.swNote.textContent = t('pwa.cache', {
    state:
      (controlled ? t('pwa.cacheControlled') : t('pwa.cacheRegistering')) +
      (state.sw.updateReady ? t('pwa.newVersion') : ''),
  });
  ui.reloadApp.hidden = !state.sw.updateReady;
}

function checkSupport() {
  if (!globalThis.navigator?.usb) {
    setBanner(t('support.noWebusb'), 'error');
    return false;
  }
  if (!globalThis.isSecureContext) {
    setBanner(t('support.insecure'), 'error');
    return false;
  }
  return true;
}

// ---------------------------------------------------------------------------
// Wiring
// ---------------------------------------------------------------------------

function initDropTarget() {
  const stop = (event) => event.preventDefault();
  document.addEventListener('dragover', (event) => {
    if (!event.dataTransfer?.types?.includes('Files')) return;
    stop(event);
    document.body.classList.add('dragging');
  });
  document.addEventListener('dragleave', (event) => {
    if (event.relatedTarget === null) document.body.classList.remove('dragging');
  });
  document.addEventListener('drop', (event) => {
    if (!event.dataTransfer?.files?.length) return;
    stop(event);
    document.body.classList.remove('dragging');
    chooseImage(event.dataTransfer.files[0], { source: 'local' });
  });
}

function wireEvents() {
  ui.dirButton.addEventListener('click', authorizeDirectory);
  ui.downloadButton.addEventListener('click', openDownloadDialog);
  ui.deviceButton.addEventListener('click', () => {
    renderDevices();
    openDialog(ui.deviceDialog);
  });
  ui.closeDownload.addEventListener('click', () => closeDialog(ui.downloadDialog));
  ui.closeDir.addEventListener('click', () => closeDialog(ui.dirDialog));
  ui.closeDevice.addEventListener('click', () => closeDialog(ui.deviceDialog));
  for (const dialog of [ui.downloadDialog, ui.dirDialog, ui.deviceDialog]) {
    dialog?.addEventListener('click', (event) => {
      if (event.target === dialog) closeDialog(dialog);
    });
  }

  ui.imageDirButton.addEventListener('click', openDirectoryDialog);
  ui.imageButton.addEventListener('click', pickLocalImage);
  ui.refreshDir.addEventListener('click', refreshDirectoryList);
  ui.fileImage.addEventListener('change', (event) => {
    const file = event.target.files?.[0] ?? null;
    if (file) chooseImage(file, { source: 'local' });
    event.target.value = '';
  });
  ui.authorize.addEventListener('click', authorize);
  ui.reconnectAuth.addEventListener('click', async () => {
    await authorize();
    renderReconnect();
  });
  ui.reconnectDismiss.addEventListener('click', () => clearReconnect('dismissed'));
  ui.refresh.addEventListener('click', rediscoverDevices);

  ui.writeButton.addEventListener('click', startWrite);
  ui.cancelWrite.addEventListener('click', cancelWrite);
  ui.wakeToggle.addEventListener('change', () => wakeLock.setEnabled(ui.wakeToggle.checked));
  ui.eraseMode.addEventListener('change', () => {
    state.eraseMode = ui.eraseMode.value;
    state.eraseConfirmed = false;
    ui.eraseConfirm.checked = false;
    log.info('write', t('erase.mode', { mode: state.eraseMode }));
    renderChecklist();
    if (state.plan) planImage();
  });
  ui.eraseConfirm.addEventListener('change', () => {
    state.eraseConfirmed = ui.eraseConfirm.checked;
    renderChecklist();
  });

  ui.logExportButton.addEventListener('click', startLogExport);
  ui.logExportCancel.addEventListener('click', cancelLogExport);
  ui.p9DiagButton.addEventListener('click', startP9Diag);
  ui.p9ReadDumpButton.addEventListener('click', startP9Dump);
  ui.p9Cancel.addEventListener('click', cancelP9);
  ui.idbButton.addEventListener('click', startIDBRepair);
  ui.exportLog.addEventListener('click', exportLog);
  ui.toggleLog.addEventListener('click', () => setLogOpen(ui.logBody.hidden));

  ui.install.addEventListener('click', promptInstall);
  ui.reloadApp.addEventListener('click', () => location.reload());

  const usb = globalThis.navigator?.usb;
  usb?.addEventListener('connect', async () => {
    // A db re-enumeration reconnects the board as LOADER, but the new USB
    // instance is not authorised yet: keep the re-authorize prompt up while
    // the core is still waiting for it.
    if (!(state.ufRunning && state.reconnect.waitingLoader)) clearReconnect('device-connected');
    await rediscoverDevices();
  });
  usb?.addEventListener('disconnect', async () => {
    log.warn('device', t('device.disconnected'));
    state.dbDone = false;
    // A disconnect while the core is waiting for the LOADER is the expected
    // mode switch, not a failed write.
    markReconnect(state.ufRunning ? (state.reconnect.waitingLoader ? 'db' : 'error') : 'unplug');
    await rediscoverDevices();
  });

  globalThis.addEventListener?.('beforeinstallprompt', (event) => {
    event.preventDefault();
    state.install.event = event;
    renderInstall();
    log.info('pwa', t('pwa.canInstall'));
  });
  globalThis.addEventListener?.('appinstalled', () => {
    state.install.installed = true;
    state.install.event = null;
    renderInstall();
    log.info('pwa', t('pwa.installedLog'));
  });
  globalThis.addEventListener?.('online', () => log.info('net', t('net.online')));
  globalThis.addEventListener?.('offline', () => log.warn('net', t('net.offline')));
}

async function main() {
  // Language first: every render below reads copy through t().
  setLocale(resolveLocale({ query: globalThis.location?.search ?? '' }));
  applyDocument();
  // Start from the real wake-lock snapshot (saved preference + API support);
  // renderWakeLock runs here before any state change is logged.
  state.wake = wakeLock.snapshot();
  state.wakeLogged = state.wake.status;
  renderWakeLock();
  initLogPanel();
  log.info('app', `${t('app.started')} · ${APP_VERSION}`);

  checkSupport();
  initDropTarget();
  renderInstall();
  renderReconnect();
  registerServiceWorker();
  wireEvents();
  renderChoices();
  renderDirectoryState();
  renderImageSummary();
  renderDevices();
  renderChecklist();
  updateButtons();
  // Show already-authorised devices right away; the core's `ld` follows when
  // the worker reports ready.
  refreshDeviceList();
  startWorker();
  loadCatalogIntoUI();
  restoreDirectory();
}

main();
