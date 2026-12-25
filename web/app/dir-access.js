// Target-directory access for ① (download) and the folder-scoped image picker.
//
// The browser's File System Access API is the only way a page can enumerate a
// user's folder: showDirectoryPicker() returns a FileSystemDirectoryHandle, the
// user grants read/write on it, and the handle can be kept in IndexedDB. The
// grant itself is not durable across reloads — the handle survives, but its
// permission comes back as "prompt" — so app.js starts every page load
// unauthorised and only enables download/folder-pick after an explicit click.
//
// The actual download remains a browser navigation (`<a download>`): the
// vendor origins send no CORS headers (SIL-890), so the page can neither read
// nor stream those bytes into the chosen folder. The authorised folder is the
// folder the user keeps/downloads images in; this module lists it and hands
// back File objects from it.
//
// Everything takes its browser surface as an argument so the logic is
// testable in node without a DOM.

export const HANDLE_DB = 'fydetab-flash-web';
export const HANDLE_STORE = 'handles';
export const TARGET_DIR_KEY = 'target-directory';
export const IMAGE_EXTENSIONS = ['.img', '.bin', '.zip'];
export const DIRECTORY_LIMIT = 200;

/** supportsDirectoryAccess says whether this browser has the picker API. */
export function supportsDirectoryAccess(env = globalThis) {
  return typeof env?.showDirectoryPicker === 'function';
}

/** isImageFileName matches the same extensions the manual picker accepts. */
export function isImageFileName(name) {
  const lower = String(name ?? '').toLowerCase();
  if (!lower || lower.startsWith('.')) return false;
  return IMAGE_EXTENSIONS.some((extension) => lower.endsWith(extension));
}

/**
 * normaliseDirectoryEntry keeps just the fields the page needs from a
 * FileSystemHandle. A directory or an unrelated file becomes null.
 */
export function normaliseDirectoryEntry(entry) {
  if (!entry || entry.kind !== 'file' || !isImageFileName(entry.name)) return null;
  return { name: entry.name, handle: entry };
}

/**
 * filterImageEntries takes an iterable of handles and returns the usable image
 * files, sorted by name. `truncated` says the limit stopped the walk early.
 */
export function filterImageEntries(entries, { limit = DIRECTORY_LIMIT } = {}) {
  const files = [];
  for (const entry of entries ?? []) {
    const normalised = normaliseDirectoryEntry(entry);
    if (normalised) files.push(normalised);
  }
  files.sort((a, b) => a.name.localeCompare(b.name));
  const truncated = files.length > limit;
  return { files: truncated ? files.slice(0, limit) : files, truncated };
}

/** queryDirectoryPermission reads the handle's current state without asking. */
export async function queryDirectoryPermission(handle, { mode = 'readwrite' } = {}) {
  if (typeof handle?.queryPermission !== 'function') return 'denied';
  try {
    return await handle.queryPermission({ mode });
  } catch {
    return 'denied';
  }
}

/**
 * requestDirectoryPermission asks for the grant. It must be called from a
 * click handler: browsers reject permission prompts without user activation.
 */
export async function requestDirectoryPermission(handle, { mode = 'readwrite' } = {}) {
  if (typeof handle?.requestPermission !== 'function') return 'denied';
  try {
    return await handle.requestPermission({ mode });
  } catch {
    return 'denied';
  }
}

/**
 * listDirectoryImages walks one level of the authorised directory and returns
 * image file handles with size metadata when the browser can provide it.
 * Subdirectories are deliberately not descended into.
 */
export async function listDirectoryImages(handle, { limit = DIRECTORY_LIMIT } = {}) {
  if (!handle || typeof handle.values !== 'function') {
    return { ok: false, error: 'unsupported', files: [], truncated: false };
  }
  const raw = [];
  let truncated = false;
  try {
    for await (const entry of handle.values()) {
      if (entry?.kind !== 'file' || !isImageFileName(entry.name)) continue;
      if (raw.length >= limit) {
        truncated = true;
        break;
      }
      raw.push(entry);
    }
  } catch (err) {
    return { ok: false, error: err?.message ?? String(err), files: [], truncated: false };
  }
  const { files } = filterImageEntries(raw, { limit });
  const withMeta = await Promise.all(
    files.map(async (file) => {
      try {
        const blob = await file.handle.getFile();
        return { ...file, size: Number.isFinite(blob?.size) ? blob.size : null, lastModified: blob?.lastModified ?? null };
      } catch {
        return { ...file, size: null, lastModified: null };
      }
    }),
  );
  return { ok: true, error: '', files: withMeta, truncated };
}

function requestResult(request) {
  return new Promise((resolve, reject) => {
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error ?? new Error('IndexedDB request failed'));
  });
}

function transactionDone(transaction) {
  return new Promise((resolve, reject) => {
    transaction.oncomplete = () => resolve();
    transaction.onerror = () => reject(transaction.error ?? new Error('IndexedDB transaction failed'));
    transaction.onabort = () => reject(transaction.error ?? new Error('IndexedDB transaction aborted'));
  });
}

/**
 * createHandleStore persists one directory handle in IndexedDB. The API is a
 * tiny get/set/delete surface so app.js can degrade to "no saved folder" when
 * the browser blocks IndexedDB (private windows do).
 */
export function createHandleStore({ indexedDB = globalThis.indexedDB, dbName = HANDLE_DB, storeName = HANDLE_STORE } = {}) {
  if (!indexedDB || typeof indexedDB.open !== 'function') return null;
  let dbPromise = null;

  function open() {
    if (!dbPromise) {
      dbPromise = new Promise((resolve, reject) => {
        let request;
        try {
          request = indexedDB.open(dbName, 1);
        } catch (err) {
          reject(err);
          return;
        }
        request.onupgradeneeded = () => {
          const db = request.result;
          if (!db.objectStoreNames.contains(storeName)) db.createObjectStore(storeName);
        };
        request.onsuccess = () => resolve(request.result);
        request.onerror = () => reject(request.error ?? new Error('IndexedDB open failed'));
        request.onblocked = () => reject(new Error('IndexedDB open blocked'));
      });
    }
    return dbPromise;
  }

  return {
    async get(key = TARGET_DIR_KEY) {
      const db = await open();
      const transaction = db.transaction(storeName, 'readonly');
      const result = await requestResult(transaction.objectStore(storeName).get(key));
      return result ?? null;
    },
    async set(key, value) {
      const db = await open();
      const transaction = db.transaction(storeName, 'readwrite');
      transaction.objectStore(storeName).put(value, key);
      await transactionDone(transaction);
    },
    async delete(key = TARGET_DIR_KEY) {
      const db = await open();
      const transaction = db.transaction(storeName, 'readwrite');
      transaction.objectStore(storeName).delete(key);
      await transactionDone(transaction);
    },
  };
}
