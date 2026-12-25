// Target-directory access, exercised without a real browser.
//
// The grant itself needs a click and a real File System Access handle; what
// can be pinned here is the filtering/listing contract, permission checks and
// the IndexedDB handle store. app.js supplies the browser surface.

import test from 'node:test';
import assert from 'node:assert/strict';

import {
  createHandleStore,
  filterImageEntries,
  isImageFileName,
  listDirectoryImages,
  queryDirectoryPermission,
  requestDirectoryPermission,
  supportsDirectoryAccess,
  TARGET_DIR_KEY,
} from '../dir-access.js';

function fileEntry(name, { size = 1024, getFileFails = false } = {}) {
  return {
    kind: 'file',
    name,
    async getFile() {
      if (getFileFails) throw new Error('NotReadableError');
      return { name, size, lastModified: 1700000000000 };
    },
  };
}

test('supportsDirectoryAccess only accepts a real picker function', () => {
  assert.equal(supportsDirectoryAccess({ showDirectoryPicker() {} }), true);
  assert.equal(supportsDirectoryAccess({}), false);
  assert.equal(supportsDirectoryAccess(null), false);
});

test('isImageFileName keeps .img / .bin / .zip and drops everything else', () => {
  for (const name of ['update.img', 'UPDATE.IMG', 'loader.bin', 'FydeOS_FydeTab_Duo_v23.1-com.img.zip']) {
    assert.equal(isImageFileName(name), true, name);
  }
  for (const name of ['notes.txt', 'update.img.xz', '.hidden.img', 'update.img.part', '', null]) {
    assert.equal(isImageFileName(name), false, String(name));
  }
});

test('filterImageEntries filters directories, sorts by name and honours the limit', () => {
  const entries = [
    fileEntry('zeta.zip'),
    { kind: 'directory', name: 'nested.img' },
    fileEntry('alpha.IMG'),
    fileEntry('readme.md'),
    fileEntry('beta.bin'),
  ];
  const limited = filterImageEntries(entries, { limit: 2 });
  assert.deepEqual(limited.files.map((file) => file.name), ['alpha.IMG', 'beta.bin']);
  assert.equal(limited.truncated, true);

  const all = filterImageEntries(entries, { limit: 10 });
  assert.deepEqual(all.files.map((file) => file.name), ['alpha.IMG', 'beta.bin', 'zeta.zip']);
  assert.equal(all.truncated, false);
});

test('permission helpers read and request without throwing', async () => {
  const calls = [];
  const handle = {
    async queryPermission(options) {
      calls.push(['query', options.mode]);
      return 'prompt';
    },
    async requestPermission(options) {
      calls.push(['request', options.mode]);
      return 'granted';
    },
  };
  assert.equal(await queryDirectoryPermission(handle), 'prompt');
  assert.equal(await requestDirectoryPermission(handle), 'granted');
  assert.deepEqual(calls, [
    ['query', 'readwrite'],
    ['request', 'readwrite'],
  ]);

  const broken = {
    async queryPermission() {
      throw new Error('revoked');
    },
    async requestPermission() {
      throw new Error('revoked');
    },
  };
  assert.equal(await queryDirectoryPermission(broken), 'denied');
  assert.equal(await requestDirectoryPermission(broken), 'denied');
  assert.equal(await queryDirectoryPermission(null), 'denied');
  assert.equal(await requestDirectoryPermission(null), 'denied');
});

test('listDirectoryImages lists only direct image files and tolerates unreadable metadata', async () => {
  const entries = [
    fileEntry('b.img', { size: 2048 }),
    { kind: 'directory', name: 'sub' },
    fileEntry('a.zip', { size: 4096, getFileFails: true }),
    fileEntry('notes.txt'),
  ];
  const handle = {
    async *values() {
      for (const entry of entries) yield entry;
    },
  };
  const result = await listDirectoryImages(handle);
  assert.equal(result.ok, true);
  assert.equal(result.truncated, false);
  assert.deepEqual(result.files.map((file) => file.name), ['a.zip', 'b.img']);
  assert.equal(result.files[0].size, null);
  assert.equal(result.files[1].size, 2048);

  const limited = await listDirectoryImages(handle, { limit: 1 });
  assert.equal(limited.files.length, 1);
  assert.equal(limited.truncated, true);

  const broken = await listDirectoryImages({
    async *values() {
      throw new Error('NotAllowedError');
    },
  });
  assert.equal(broken.ok, false);
  assert.match(broken.error, /NotAllowedError/);

  const unsupported = await listDirectoryImages(null);
  assert.equal(unsupported.ok, false);
  assert.deepEqual(unsupported.files, []);
});

function fakeIndexedDB() {
  const data = new Map();
  return {
    open() {
      const request = {};
      queueMicrotask(() => {
        request.result = {
          objectStoreNames: { contains: () => true },
          transaction() {
            const transaction = {};
            const store = {
              get(key) {
                const getRequest = {};
                queueMicrotask(() => {
                  getRequest.result = data.get(key);
                  getRequest.onsuccess?.();
                });
                return getRequest;
              },
              put(value, key) {
                data.set(key, value);
                queueMicrotask(() => transaction.oncomplete?.());
              },
              delete(key) {
                data.delete(key);
                queueMicrotask(() => transaction.oncomplete?.());
              },
            };
            transaction.objectStore = () => store;
            return transaction;
          },
        };
        request.onsuccess?.();
      });
      return request;
    },
  };
}

test('createHandleStore round-trips the directory handle in IndexedDB', async () => {
  assert.equal(createHandleStore({ indexedDB: null }), null);

  const store = createHandleStore({ indexedDB: fakeIndexedDB() });
  assert.ok(store);
  assert.equal(await store.get(), null);

  const handle = { kind: 'directory', name: 'Images' };
  await store.set(TARGET_DIR_KEY, handle);
  assert.deepEqual(await store.get(), handle);

  await store.delete();
  assert.equal(await store.get(), null);
});
