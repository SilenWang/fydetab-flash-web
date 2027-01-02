// The M3b write path through the real Go/WASM core.
//
// Planning and the state machine are the same code the CLI runs, so the only
// thing these tests stand in for is the camera-facing part: the page's image
// object and the (in-wasm) simulator instead of WebUSB.
//
// What they pin:
//   - ufPlan extracts the loader the image carries and reports its sha256,
//     length, LDR build date and chip match;
//   - the plan is the parameter-derived one (items + uncovered tail);
//   - ufRun drives db → gpt → wl → rd through the same state machine and
//     streams progress;
//   - bad input fails as a plan error instead of touching a device.

import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

import '../wasm/wasm_exec.js'; // sets globalThis.Go (version-matched to the wasm)

const WASM_URL = new URL('../wasm/rk3588.wasm', import.meta.url);

async function bootCore() {
  const go = new globalThis.Go();
  const bytes = await readFile(WASM_URL);
  const { instance } = await WebAssembly.instantiate(bytes, go.importObject);
  go.run(instance); // the Go program parks forever; this promise never settles

  const started = Date.now();
  while (!globalThis.rk3588) {
    if (Date.now() - started > 5000) throw new Error('rk3588 wasm API never appeared');
    await new Promise((resolve) => setTimeout(resolve, 10));
  }
  return globalThis.rk3588;
}

function bytesSource(name, bytes) {
  return {
    name,
    size: bytes.byteLength,
    read: async (offset, length) => bytes.subarray(offset, offset + length),
  };
}

async function demoImage(api) {
  const payload = JSON.parse(await api.demoImage());
  const bytes = new Uint8Array(Buffer.from(payload.bytes, 'base64'));
  return { name: payload.name, bytes, source: bytesSource(payload.name, bytes) };
}

test('the wasm core plans and executes a write with the image-embedded loader', async (t) => {
  const api = await bootCore();
  const demo = await demoImage(api);

  await t.test('the demo image is a real RKFW the planner accepts', async () => {
    const res = JSON.parse(await api.ufPlan(demo.source, { eraseTail: 'none' }));
    assert.equal(res.ok, true, res.error);
    assert.equal(res.image.name, demo.name);
    assert.equal(res.facts.chip, 'RK3588');
    assert.equal(res.facts.hasLoader, true);
    assert.equal(res.facts.loaderSource, 'image');
    assert.equal(res.facts.loaderChipCheck, 'ok');
    assert.equal(res.facts.loaderChip, 'RK3588');
    assert.equal(res.facts.loaderSha256.length, 64);
    assert.ok(res.facts.loaderLength > 0);
    assert.match(res.facts.loaderBuildTime, /^\d{4}-\d{2}-\d{2} /);
    assert.equal(res.facts.items, 3);
    assert.ok(res.facts.uncoveredBytes > 0, 'the demo must leave a tail to decide about');
    assert.equal(res.facts.uncoveredTails > 0, true);
    assert.match(res.facts.uncoveredPartitions, /state/);
  });

  await t.test('the plan comes from the parameter table, not from the caller', async () => {
    const res = JSON.parse(await api.ufPlan(demo.source, { eraseTail: 'none' }));
    const report = res.report;
    assert.ok(report.gpt, 'the report should carry the GPT projection');
    assert.equal(report.partitions.length, res.facts.partitions);
    const writeable = report.items.filter((it) => it.action === 'write');
    assert.equal(writeable.length, res.facts.items);
    for (const it of writeable) {
      assert.ok(it.targetLba >= 0x40, `${it.name} has no target LBA`);
      assert.equal(it.targetKnown, true);
    }
    // The explicit tail decision is recorded, with the same sentence the CLI
    // prints, so "the 4 GiB STATE tail" is never an implicit side effect.
    const fill = JSON.parse(await api.ufPlan(demo.source, { eraseTail: 'fill' }));
    assert.equal(fill.facts.eraseMode, 'fill');
    assert.match(fill.report.erase.detail, /0xFF/);
    assert.equal(fill.report.erase.tails, res.facts.uncoveredTails);
  });

  await t.test('ufRun drives db → gpt → wl → rd and streams progress', async () => {
    const events = [];
    const res = JSON.parse(
      await api.ufRun(
        // The page's defaults: probe on (no URL switch any more), retries 1.
        demo.source,
        { mock: true, eraseTail: 'none', noReset: false, chunkSize: 1 << 20, retries: 1, probeTransferLimit: true },
        (kind, payload) => events.push({ kind, payload: JSON.parse(payload) }),
      ),
    );
    assert.equal(res.ok, true, res.error);
    assert.ok(res.run, 'no run report');
    assert.equal(res.run.ok, true);
    assert.equal(res.run.loader.chipCheck, 'ok');
    assert.equal(res.run.loader.source, 'image');
    assert.equal(res.run.loader.sha256, res.facts.loaderSha256);
    assert.equal(res.run.device.mode, 'LOADER');
    assert.equal(res.run.reset, true);
    assert.equal(res.run.items.length, 3);
    for (const item of res.run.items) {
      assert.equal(item.status, 'ok', `${item.name}: ${item.status}`);
    }
    const phases = res.run.phases.map((p) => p.phase);
    for (const phase of ['ul', 'gpt', 'wl', 'rd']) {
      assert.ok(phases.includes(phase), `phases ${phases.join(',')} missing ${phase}`);
    }
    assert.ok(events.some((e) => e.kind === 'event'), 'no log events reached the page');
    assert.ok(events.some((e) => e.kind === 'progress'), 'no progress reached the page');
    const last = events.filter((e) => e.kind === 'progress').at(-1);
    assert.ok(last.payload.percent > 0);

    // Every kept USB transfer reaches the page with the three diagnostic
    // fields, and a WRITE_LBA exchange arrives as a whole cbw/data/csw triple.
    const traces = events.filter((e) => e.kind === 'trace').map((e) => e.payload);
    assert.ok(traces.length > 0, 'no transfer trace reached the page');
    assert.equal(res.trace.transfersKept, traces.length, 'trace stats disagree with the events sent');
    assert.ok(res.trace.exchangesSeen >= res.trace.exchangesKept);
    for (const t of traces) {
      assert.ok(['cbw', 'data', 'csw', ''].includes(t.stage ?? ''), `unexpected stage ${t.stage}`);
      assert.equal(typeof t.length, 'number');
      assert.equal(typeof t.durationMs, 'number');
      assert.ok(t.durationMs >= 0);
    }
    const stages = traces.map((t) => t.stage);
    const cbw = stages.filter((s) => s === 'cbw').length;
    const csw = stages.filter((s) => s === 'csw').length;
    assert.ok(cbw > 0, 'no cbw stage in the trace');
    assert.equal(cbw, csw, 'a sampled exchange lost its csw');
    assert.ok(stages.includes('data'), 'no data stage in the trace');
    const writeData = traces.filter((t) => t.opName === 'RKU_WriteLBA' && t.stage === 'data');
    assert.ok(writeData.length > 0, 'no WRITE_LBA data stage in the trace');
    // The page default is the probe: the mock device accepts 1024 sectors and
    // the run adopts it (with the 128 fallback still available when refused).
    const limit = res.run.transferLimit;
    assert.ok(limit, 'the page-default probe must record its outcome');
    assert.equal(limit.initialSectors, 128);
    assert.equal(limit.selectedSectors, 1024);
    assert.equal(limit.fallback, false);
    assert.equal(limit.attempts[0].sectors, 1024);
    assert.equal(limit.attempts[0].ok, true);
    // The automatic scratch LBA is inside the loader's 32 MiB READ_LBA window
    // (the demo plan's STATE start, 0x6800), never the window's far side.
    assert.equal(limit.lba, 0x6800);
    assert.ok(limit.lba + 1024 <= 0x10000, `probe LBA 0x${limit.lba.toString(16)} is outside the read window`);
    assert.ok(
      writeData.every((t) => t.length <= 1024 * 512),
      'the adopted 1024-sector (512 KiB) ceiling must bound every WRITE_LBA data stage',
    );
    assert.ok(
      writeData.some((t) => t.length === 1024 * 512),
      'the 1024-sector probe write must appear in the trace',
    );
    // The page's default retry budget matches the CLI's --retries=1, so a
    // timed-out or transiently interrupted transfer gets one extra attempt.
    assert.equal(res.run.retries, 1);
  });

  await t.test('the core default without the page probe option stays at 128 sectors', async () => {
    // internal/uf and the CLI keep their opt-in default: no probe option means
    // the 128-sector ceiling and no TransferLimit report.
    const api = await bootCore();
    const demo = await demoImage(api);
    const events = [];
    const res = JSON.parse(
      await api.ufRun(
        demo.source,
        { mock: true, eraseTail: 'none', chunkSize: 1 << 20 },
        (kind, payload) => events.push({ kind, payload: JSON.parse(payload) }),
      ),
    );
    assert.equal(res.ok, true, res.error);
    assert.equal(res.run.transferLimit, undefined, 'the core default must stay off until asked');
    const writeData = events
      .filter((e) => e.kind === 'trace')
      .map((e) => e.payload)
      .filter((t) => t.opName === 'RKU_WriteLBA' && t.stage === 'data');
    assert.ok(writeData.length > 0);
    assert.ok(
      writeData.every((t) => t.length <= 128 * 512),
      'without the probe option the 128-sector (64 KiB) ceiling applies',
    );
  });

  await t.test('startItem resumes at that item and skips the ones before it', async () => {
    const api = await bootCore();
    const demo = await demoImage(api);
    const res = JSON.parse(
      await api.ufRun(demo.source, { mock: true, eraseTail: 'none', chunkSize: 1 << 20, startItem: 'state' }),
    );
    assert.equal(res.ok, true, res.error);
    assert.equal(res.run.resumed, true);
    assert.deepEqual([...(res.run.skippedItems ?? [])].sort(), ['boot', 'uboot']);
    assert.deepEqual(
      res.run.items.map((it) => [it.name, it.status]),
      [
        ['uboot', 'skipped'],
        ['boot', 'skipped'],
        ['state', 'ok'],
      ],
    );

    const bad = JSON.parse(await api.ufRun(demo.source, { mock: true, eraseTail: 'none', startItem: 'no-such-item' }));
    assert.equal(bad.ok, false);
    assert.match(bad.error, /no-such-item|not in the plan/);
  });

  await t.test('the WRITE_LBA limit probe reports what it adopted and is visible in the trace', async () => {
    const api = await bootCore();
    const demo = await demoImage(api);
    const events = [];
    const res = JSON.parse(
      await api.ufRun(
        demo.source,
        { mock: true, eraseTail: 'none', chunkSize: 1 << 20, probeTransferLimit: true },
        (kind, payload) => events.push({ kind, payload: JSON.parse(payload) }),
      ),
    );
    assert.equal(res.ok, true, res.error);
    const limit = res.run.transferLimit;
    assert.ok(limit, 'an enabled probe must record its outcome');
    assert.equal(limit.initialSectors, 128);
    assert.equal(limit.fallback, false);
    assert.ok(limit.attempts.length > 0, 'the probe recorded no attempt');
    assert.equal(limit.attempts[0].sectors, 1024);
    assert.equal(limit.attempts[0].ok, true);
    assert.equal(limit.selectedSectors, 1024);

    // The adopted limit shows up on the wire: a 1024-sector (512 KiB)
    // WRITE_LBA data stage is in the trace.
    const adopted = events
      .filter((e) => e.kind === 'trace')
      .map((e) => e.payload)
      .find((t) => t.opName === 'RKU_WriteLBA' && t.stage === 'data' && t.length === 1024 * 512);
    assert.ok(adopted, 'no 1024-sector WRITE_LBA data stage reached the page');
    assert.ok(adopted.durationMs >= 0);
  });

  await t.test('an explicit probeLba option is honoured and an out-of-range one is refused', async () => {
    const api = await bootCore();
    const demo = await demoImage(api);
    const ok = JSON.parse(
      await api.ufRun(demo.source, { mock: true, eraseTail: 'none', chunkSize: 1 << 20, probeTransferLimit: true, probeLba: 0x4000 }),
    );
    assert.equal(ok.ok, true, ok.error);
    assert.equal(ok.run.transferLimit.lba, 0x4000);

    await assert.rejects(
      () => api.ufRun(demo.source, { mock: true, eraseTail: 'none', probeTransferLimit: true, probeLba: 0x100000000 }),
      /probeLba/,
    );
  });

  await t.test('without a bound bridge a real run refuses before opening anything', async () => {
    const res = JSON.parse(await api.ufRun(demo.source, { mock: false, eraseTail: 'none' }));
    assert.equal(res.ok, false);
    assert.equal(res.kind, 'device');
    assert.match(res.error, /USB 桥接/);
  });

  await t.test('a corrupt image loader fails as loader-invalid instead of panicking the worker', async () => {
    const plan = JSON.parse(await api.ufPlan(demo.source, { eraseTail: 'none' }));
    assert.equal(plan.ok, true, plan.error);
    assert.ok(plan.loader && plan.loader.fileOffset >= 0 && plan.loader.length > 0, 'plan has no loader offset');

    const corrupt = demo.bytes.slice();
    corrupt.fill(0x41, plan.loader.fileOffset, plan.loader.fileOffset + plan.loader.length);
    const badSource = bytesSource('corrupt-loader.img', corrupt);

    // The plan still succeeds (the blob is present), but its loader is
    // unparsable, so ufRun stops in checkLoaderPlan with out.Loader == nil.
    const planned = JSON.parse(await api.ufPlan(badSource, { eraseTail: 'none' }));
    assert.equal(planned.ok, true, planned.error);
    assert.ok(planned.loader.parseError, 'the corrupted loader should be flagged unparsable');

    const res = JSON.parse(await api.ufRun(badSource, { mock: true, eraseTail: 'none' }));
    assert.equal(res.ok, false);
    assert.equal(res.kind, 'run');
    assert.ok(res.run, 'the run report must come back to the page even when the loader is invalid');
    assert.equal(res.run.loader, undefined, 'an invalid loader has no loader identity in the report');
    assert.equal(res.run.error?.category, 'loader-invalid');
    assert.match(res.error, /loader 无法解析/);
  });

  await t.test('a non-image fails as a plan error, not as a device error', async () => {
    const junk = new Uint8Array(4096).fill(0x41);
    const res = JSON.parse(await api.ufPlan(bytesSource('junk.bin', junk), {}));
    assert.equal(res.ok, false);
    assert.equal(res.kind, 'plan');
    assert.match(res.error, /解析镜像/);
  });

  await t.test('IDB recovery (plan A) writes the shipped RKNS block to LBA 64 only', async () => {
    const api = await bootCore();
    const idb = await readFile(new URL('../idb-rkns-lba64.bin', import.meta.url));
    const res = JSON.parse(await api.ufRepairIDB(idb.toString('base64'), { mock: true }));
    assert.equal(res.ok, true, res.error);
    assert.equal(res.run.idb.model, 'image-lba64-rkns');
    assert.equal(res.run.idb.bytes, idb.length);
    assert.equal(res.run.idb.lba, 64);
    assert.equal(res.run.idb.overwritten, true);
    assert.equal(res.run.idb.existing, 'unknown');
    assert.equal(res.run.idb.existingMagic, 'b709b81d');
    assert.equal(res.run.bytesWritten, idb.length);
    assert.equal(res.run.phases.some((ph) => ph.phase === 'wl'), false, 'IDB-only must not run the write phase');
  });

  await t.test('IDB recovery refuses a block that is not the known-good image block', async () => {
    const api = await bootCore();
    const bad = Buffer.alloc(270336);
    bad.write('RKNS', 0, 'ascii');
    await assert.rejects(() => api.ufRepairIDB(bad.toString('base64'), { mock: true }), /does not match/);
  });

  await t.test('IDB recovery refuses before opening a device when no bridge is bound', async () => {
    const api = await bootCore();
    const idb = await readFile(new URL('../idb-rkns-lba64.bin', import.meta.url));
    const res = JSON.parse(await api.ufRepairIDB(idb.toString('base64'), { mock: false }));
    assert.equal(res.ok, false);
    assert.equal(res.kind, 'device');
    assert.match(res.error, /USB 桥接/);
  });
});
