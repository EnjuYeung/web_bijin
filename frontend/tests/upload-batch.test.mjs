import { test } from "node:test";
import assert from "node:assert/strict";
import { createUploadBatch, UploadExpired, UploadRejected } from "../lib/upload-batch.ts";

const photo = (name = "a.jpg", size = 8) => ({ path: name, file: new File([new Uint8Array(size)], name, { type: "image/jpeg" }) });
const selection = (...items) => ({ items, skippedFiles: 0, skippedFolders: 0 });
const later = () => { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; };
const ticks = async () => { for (let n = 0; n < 12; n++) await new Promise(resolve => setImmediate(resolve)); };
const idle = async batch => { for (let n = 0; n < 100 && batch.getSnapshot().running; n++) await ticks(); assert.equal(batch.getSnapshot().running, false, "batch did not settle"); };
const task = (id, extra = {}) => ({ id, target: "local", path: "a.jpg", phase: "waiting", saved: false, retryable: true, transferRetryable: true, ...extra });
const done = id => task(id, { phase: "done", saved: true, transferRetryable: false });
function rig(overrides = {}, target = "local") {
  let clock = 0, next = 0, row = 0;
  const calls = { prepare: [], transfer: [], status: [], confirm: [], verify: [], retryProcessing: [] };
  const base = {
    prepare: async input => ({ task: task("task-" + ++next, { target: input.target, path: input.path }), url: "/put", method: "PUT", headers: {} }),
    transfer: async plan => done(plan.task.id),
    status: async id => done(id), confirm: async id => done(id),
    verify: async id => ({ state: "saved", task: done(id) }), retryProcessing: async id => done(id),
    now: () => clock, wait: async (_signal, ms) => { clock += ms; }, ...overrides,
  };
  const adapter = Object.fromEntries(Object.entries(base).map(([name, fn]) => [name, (...args) => { calls[name]?.push(args); return fn(...args); }]));
  const batch = createUploadBatch({ adapter, limits: { maxBytes: 50_000_000, maxFiles: 10_000 }, initialTarget: target, newID: () => "row-" + ++row });
  return { batch, calls, advance: ms => { clock += ms; } };
}
async function add(batch, ...names) { await batch.select(() => selection(...names.map(name => photo(name)))); }

test("leaving holds recovery until staying releases it, without repeating transmission", async () => {
  const transfer = later();
  const { batch, calls } = rig({ transfer: () => transfer.promise });
  await add(batch, "a.jpg"); batch.start(); await ticks();
  const stay = batch.hold(); transfer.reject(new Error("browser cancelled transport")); await ticks();
  assert.equal(calls.verify.length, 0); assert.equal(batch.getSnapshot().running, true);
  stay(); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 1); assert.equal(calls.verify.length, 1);
  assert.equal(calls.prepare.length, 1); assert.equal(calls.transfer.length, 1);
});
test("accepted leaving cancels held recovery and never schedules the fifth image", async () => {
  const transfers = [];
  const { batch, calls } = rig({ transfer: () => { const gate = later(); transfers.push(gate); return gate.promise; } });
  await add(batch, "1.jpg", "2.jpg", "3.jpg", "4.jpg", "5.jpg");
  const first = batch.hold(); batch.start(); await ticks(); assert.equal(calls.prepare.length, 0);
  first(); await ticks(); assert.equal(calls.transfer.length, 4);
  const leave = batch.hold(); transfers.forEach(gate => gate.reject(new Error("leaving"))); await ticks();
  batch.stop(); leave(); await ticks();
  assert.equal(batch.getSnapshot().running, false); assert.equal(calls.verify.length, 0);
  assert.equal(calls.prepare.length, 4); assert.equal(batch.getSnapshot().rows[4].phase, "pending");
});

test("local saved receipt completes without a redundant confirmation or upload", async () => {
  const { batch, calls } = rig(); await add(batch, "a.jpg");
  assert.equal(batch.getSnapshot().hasPending, true);
  batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().rows[0].phase, "done");
  assert.equal(batch.getSnapshot().hasPending, false);
  assert.equal(calls.transfer.length, 1); assert.equal(calls.confirm.length, 0);
  batch.setTarget("other");
  assert.equal(batch.getSnapshot().target, "local");
  batch.remove("row-1"); assert.equal(batch.getSnapshot().configurationLocked, false);
});
test("S3 transmission confirms the same task before showing completion", async () => {
  const { batch, calls } = rig({ transfer: async () => undefined }, "s3-1");
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(calls.confirm[0][0], "task-1"); assert.equal(batch.getSnapshot().ready, 1);
});
test("lost PUT response recovers the saved original with no new preparation", async () => {
  const { batch, calls } = rig({ transfer: async () => { throw new Error("response lost"); } });
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 1); assert.equal(calls.prepare.length, 1);
  assert.equal(calls.transfer.length, 1); assert.equal(calls.verify.length, 1);
});
test("lost S3 confirmation recovers storage facts without another PUT", async () => {
  const { batch, calls } = rig({ transfer: async () => undefined, confirm: async () => { throw new Error("confirmation lost"); } }, "s3-1");
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 1); assert.equal(calls.confirm.length, 1);
  assert.equal(calls.verify.length, 1); assert.equal(calls.transfer.length, 1);
});
test("an uncertain item verifies once while independent files finish, then resumes confirmation", async () => {
  let verifies = 0;
  const { batch, calls } = rig({
    transfer: async plan => { if (plan.task.path === "a.jpg") throw new Error("offline"); return done(plan.task.id); },
    verify: async id => { if (++verifies === 1) throw new Error("still offline"); return { state: "saved", task: done(id) }; },
  });
  await add(batch, "a.jpg", "b.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().rows[0].phase, "uncertain"); assert.equal(batch.getSnapshot().ready, 1);
  assert.equal(verifies, 1); assert.equal(batch.getSnapshot().hasPending, true);
  batch.start("row-1"); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 2); assert.equal(verifies, 2); assert.equal(calls.transfer.length, 2);
});
test("failed manual confirmation stays uncertain after one request until the next action", async () => {
  const { batch, calls } = rig({ transfer: async () => { throw new Error("offline"); }, verify: async () => { throw new Error("still offline"); } });
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(calls.verify.length, 1);
  batch.start("row-1"); await idle(batch);
  assert.equal(calls.verify.length, 2); assert.equal(batch.getSnapshot().rows[0].phase, "uncertain");
  assert.equal(calls.prepare.length, 1); assert.equal(calls.transfer.length, 1);
});
test("a failed consumed local PUT can prepare anew despite processing retryable=false", async () => {
  let puts = 0;
  const { batch, calls } = rig({
    transfer: async plan => { if (++puts === 1) throw new Error("incomplete"); return done(plan.task.id); },
    verify: async id => ({ state: "absent", task: task(id, { phase: "error", retryable: false, transferRetryable: true, code: "transfer_failed" }) }),
  });
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().rows[0].canResume, true);
  batch.start("row-1"); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 1); assert.equal(calls.prepare.length, 2);
  assert.deepEqual(calls.prepare.map(call => call[0]), [{ target: "local", path: "a.jpg", size: 8 }, { target: "local", path: "a.jpg", size: 8 }]);
});
test("an unconsumed local task retries its original PUT after verified absence", async () => {
  let puts = 0;
  const { batch, calls } = rig({ transfer: async plan => { if (++puts === 1) throw new Error("never arrived"); return done(plan.task.id); }, verify: async id => ({ state: "absent", task: task(id) }) });
  await add(batch, "a.jpg"); batch.start(); await idle(batch); batch.start(); await idle(batch);
  assert.equal(calls.prepare.length, 1); assert.equal(calls.transfer[1][0].task.id, "task-1");
  assert.equal(batch.getSnapshot().ready, 1);
});
test("saved processing failures retry processing once on explicit action, never transfer", async () => {
  let recovered = false;
  const failed = id => task(id, { phase: "error", saved: true, retryable: true, transferRetryable: false, message: "wallpaper failed" });
  const { batch, calls } = rig({ transfer: async plan => failed(plan.task.id), status: async id => recovered ? done(id) : failed(id), retryProcessing: async id => { recovered = true; return done(id); } });
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().rows[0].saved, true); assert.equal(calls.retryProcessing.length, 0);
  batch.start("row-1"); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 1); assert.equal(calls.retryProcessing.length, 1); assert.equal(calls.transfer.length, 1);
});
test("invalid saved originals show the reason and reject pointless processing retries", async () => {
  const { batch, calls } = rig({ transfer: async plan => task(plan.task.id, { phase: "error", saved: true, retryable: false, transferRetryable: false, message: "invalid image" }) });
  await add(batch, "a.jpg"); batch.start(); await idle(batch); batch.start(); await ticks();
  assert.equal(batch.getSnapshot().rows[0].message, "invalid image"); assert.equal(batch.getSnapshot().rows[0].canResume, false);
  assert.equal(calls.transfer.length, 1); assert.equal(calls.retryProcessing.length, 0);
});
test("processing wait ends at two minutes with no idle polling and continues on demand", async () => {
  let ready = false;
  const processing = id => task(id, { phase: "processing", saved: true, transferRetryable: false });
  const { batch, calls } = rig({ transfer: async plan => processing(plan.task.id), status: async id => ready ? done(id) : processing(id) });
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().rows[0].phase, "waiting"); assert.equal(batch.getSnapshot().rows[0].saved, true);
  const reads = calls.status.length; await ticks(); assert.equal(calls.status.length, reads);
  ready = true; batch.start("row-1"); await idle(batch);
  assert.equal(batch.getSnapshot().ready, 1); assert.equal(calls.transfer.length, 1);
});
test("stop cancels four active items, starts no fifth, and ignores late progress and completions", async () => {
  const transfers = [];
  const { batch, calls } = rig({ transfer: (plan, _file, signal, progress) => { const gate = later(); transfers.push({ gate, signal, progress, id: plan.task.id }); return gate.promise; } });
  await add(batch, "a.jpg", "b.jpg", "c.jpg", "d.jpg", "e.jpg"); batch.start(); batch.start(); await ticks();
  assert.equal(transfers.length, 4); assert.equal(calls.prepare.length, 4);
  batch.stop(); assert.equal(batch.getSnapshot().running, false);
  assert.equal(batch.getSnapshot().rows.filter(row => row.phase === "uncertain").length, 4);
  assert.equal(batch.getSnapshot().rows[4].phase, "pending");
  for (const transfer of transfers) { assert.equal(transfer.signal.aborted, true); transfer.progress(100); transfer.gate.resolve(done(transfer.id)); }
  await ticks(); assert.equal(calls.prepare.length, 4); assert.equal(calls.verify.length, 0);
  assert.equal(batch.getSnapshot().ready, 0); assert.equal(batch.getSnapshot().rows[0].percent, 0);
});
test("stopping saved processing preserves the original and resumes only its status", async () => {
  const gate = later();
  const { batch, calls } = rig({ transfer: async plan => task(plan.task.id, { saved: true, phase: "processing", transferRetryable: false }), wait: signal => { signal.addEventListener("abort", () => gate.reject(new Error("stopped")), { once: true }); return gate.promise; } });
  await add(batch, "a.jpg"); batch.start(); await ticks(); batch.stop(); await ticks();
  assert.equal(batch.getSnapshot().rows[0].phase, "waiting"); assert.equal(batch.getSnapshot().rows[0].saved, true);
  batch.start(); await idle(batch); assert.equal(batch.getSnapshot().ready, 1);
  assert.equal(calls.transfer.length, 1); assert.equal(calls.verify.length, 0);
});
test("clear cancels pending directory reads and stale results cannot repopulate a new batch", async () => {
  const { batch } = rig(); await add(batch, "a.jpg");
  const gate = later(); let signal;
  const reading = batch.select(value => { signal = value; return gate.promise; });
  assert.equal(batch.getSnapshot().reading, true); batch.clear(); assert.equal(signal.aborted, true);
  batch.setTarget("other"); await add(batch, "fresh.jpg");
  gate.resolve(selection(photo("old.jpg"))); await reading;
  assert.deepEqual(batch.getSnapshot().rows.map(row => row.path), ["fresh.jpg"]);
  assert.equal(batch.getSnapshot().target, "other");
});
test("running freezes selection, removal, clearing and the target", async () => {
  const gate = later(); const { batch } = rig({ transfer: () => gate.promise });
  await add(batch, "a.jpg"); batch.start(); await ticks();
  await add(batch, "b.jpg"); batch.remove("row-1"); batch.clear(); batch.setTarget("other");
  assert.equal(batch.getSnapshot().rows.length, 1); assert.equal(batch.getSnapshot().target, "local");
  batch.stop(); gate.resolve(done("task-1")); await ticks();
});
for (const saved of [false, true]) test(`expired tasks preserve saved=${saved} without automatic recreation`, async () => {
  const { batch, calls } = rig({
    transfer: async plan => { if (!saved) throw new Error("lost"); return task(plan.task.id, { saved: true, phase: "processing", transferRetryable: false }); },
    status: async () => { throw new UploadExpired(); }, verify: async () => { throw new UploadExpired(); },
  });
  await add(batch, "a.jpg"); batch.start(); await idle(batch); batch.start(); await ticks();
  assert.equal(batch.getSnapshot().rows[0].phase, "expired"); assert.equal(batch.getSnapshot().rows[0].saved, saved);
  assert.equal(batch.getSnapshot().hasPending, !saved); assert.equal(calls.prepare.length, 1); assert.equal(calls.transfer.length, 1);
});
test("explicit preparation rejection reports its reason and remains protected before leaving", async () => {
  const { batch, calls } = rig({ prepare: async () => { throw new UploadRejected("invalid path"); } });
  await add(batch, "a.jpg"); batch.start(); await idle(batch);
  assert.equal(batch.getSnapshot().rows[0].message, "invalid path"); assert.equal(batch.getSnapshot().rows[0].canResume, false);
  assert.equal(batch.getSnapshot().hasPending, true); assert.equal(calls.transfer.length, 0);
});
test("selection validates size and duplicates, and an overfull addition preserves the list", async () => {
  const { batch } = rig();
  await batch.select(() => selection(photo("a.jpg"), photo("a.jpg"), photo("empty.jpg", 0), photo("huge.jpg", 50_000_001)));
  assert.equal(batch.getSnapshot().rows.length, 1); assert.match(batch.getSnapshot().note, /重复选择/);
  const small = createUploadBatch({ adapter: {}, limits: { maxBytes: 8, maxFiles: 1 }, initialTarget: "local", newID: () => "only" });
  await add(small, "first.jpg"); await add(small, "second.jpg");
  assert.equal(small.getSnapshot().rows.length, 1); assert.match(small.getSnapshot().error, /最多添加 1/);
});

// The totals as they were computed from every row before the view became
// incremental; the incremental view must always agree with them.
function recount(view) {
  const moving = view.rows.filter(row => row.phase !== "skipped");
  const transferBytes = moving.reduce((sum, row) => sum + row.size, 0), sentBytes = moving.reduce((sum, row) => sum + row.size * row.percent / 100, 0);
  return {
    totalBytes: view.rows.reduce((sum, row) => sum + row.size, 0), transferBytes, percent: transferBytes ? Math.round(sentBytes / transferBytes * 100) : 100,
    ready: view.rows.filter(row => row.phase === "done").length, skipped: view.rows.filter(row => row.phase === "skipped").length, failed: view.rows.filter(row => row.phase === "error").length,
    canStart: !view.reading && view.rows.some(row => row.canResume),
    hasPending: view.running || view.reading || view.rows.some(row => !row.saved && row.phase !== "done" && row.phase !== "skipped"),
  };
}
const shown = view => ({ totalBytes: view.totalBytes, transferBytes: view.transferBytes, percent: view.percent, ready: view.ready, skipped: view.skipped, failed: view.failed, canStart: view.canStart, hasPending: view.hasPending });
const numbered = n => Array.from({ length: n }, (_, i) => photo(i + ".jpg", 10 + i));
test("a large batch rebuilds only changed rows and keeps every total exact", async () => {
  const index = path => Number(path.split(".")[0]);
  const { batch } = rig({
    prepare: async input => index(input.path) % 5 === 0
      ? { task: task("t" + input.path, { phase: "skipped", path: input.path }) }
      : { task: task("t" + input.path, { path: input.path }), url: "/put", method: "PUT", headers: {} },
    transfer: async (plan, _file, _signal, progress) => {
      progress(30); progress(70);
      return index(plan.task.path) % 7 === 0 ? task(plan.task.id, { phase: "error", transferRetryable: true }) : done(plan.task.id);
    },
  });
  await batch.select(() => selection(...numbered(300)));
  let notices = 0;
  const rowViews = new Set();
  batch.subscribe(() => {
    notices++;
    const view = batch.getSnapshot();
    assert.deepEqual(shown(view), recount(view));
    view.rows.forEach(row => rowViews.add(row));
  });
  batch.start(); await idle(batch); await ticks();
  const view = batch.getSnapshot();
  assert.deepEqual(shown(view), recount(view));
  assert.equal(view.skipped, 60); assert.equal(view.failed, 34); assert.equal(view.ready, 206);
  // Before, every notice rebuilt all 300 rows (hundreds of thousands of row
  // views here); now each row is rebuilt only when it changes.
  assert.ok(rowViews.size < 300 * 8, "row views built: " + rowViews.size);
  assert.ok(notices < 300 * 4, "notices: " + notices);
  assert.equal(batch.getSnapshot(), view, "an unchanged batch keeps its view");
});
test("stopping a large batch keeps totals exact and every row resumable or settled", async () => {
  const gates = [];
  const { batch } = rig({ transfer: (_plan, _file, _signal, progress) => { progress(50); const gate = later(); gates.push(gate); return gate.promise; } });
  await batch.select(() => selection(...numbered(40)));
  batch.start(); await ticks();
  gates[0].resolve(done("task-1")); await ticks();
  batch.stop(); await ticks();
  const view = batch.getSnapshot();
  assert.deepEqual(shown(view), recount(view));
  assert.equal(view.running, false); assert.equal(view.ready, 1); assert.equal(view.canStart, true);
  assert.ok(view.rows.every(row => row.phase === "done" || row.canResume), "rows: " + view.rows.map(row => row.phase).join(","));
});
