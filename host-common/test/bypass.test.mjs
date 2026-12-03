// The bypass list, driven by the cases in testdata/bypass-cases.json (the Pi test runs the same file).
import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, statSync, symlinkSync, utimesSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { __testHooks, addBypass, bypassPath, bypassedBy, readBypass, removeBypass } from "../bypass.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const { cases } = JSON.parse(readFileSync(join(here, "..", "testdata", "bypass-cases.json"), "utf8"));
const NOW = new Date("2026-12-03T10:00:00Z");

function sandbox() {
  const tmp = realpathSync.native(mkdtempSync(join(tmpdir(), "cg-bypass-")));
  return { tmp, file: join(tmp, "state", "bypass.json"), done: () => { try { chmodSync(join(tmp, "state", "bypass.json"), 0o600); } catch {} rmSync(tmp, { recursive: true, force: true }); } };
}
const sub = (s, tmp) => s.replaceAll("{tmp}", tmp);

for (const c of cases) {
  const skip = c.platform && c.platform !== process.platform ? `only on ${c.platform}` : false;
  test(`bypassedBy: ${c.name}`, { skip }, () => {
    const { tmp, file, done } = sandbox();
    try {
      for (const d of c.setup?.mkdir ?? []) mkdirSync(sub(d, tmp), { recursive: true });
      for (const [link, target] of c.setup?.symlink ?? []) symlinkSync(sub(target, tmp), sub(link, tmp));
      mkdirSync(join(tmp, "state"), { recursive: true });
      const entries = c.entries.map((p) => ({ path: sub(p, tmp), added: "2026-01-01T00:00:00.000Z" }));
      if (c.file === "list") writeFileSync(file, JSON.stringify(entries));
      if (c.file === "empty") writeFileSync(file, "");
      if (c.file === "corrupt") writeFileSync(file, "{not json");
      if (c.file === "unreadable") { writeFileSync(file, "{}"); chmodSync(file, 0o000); }
      if (c.file === "unreadable" && process.getuid?.() === 0) return; // root reads anything
      const got = bypassedBy(sub(c.folder, tmp), readBypass(file));
      const want = Object.fromEntries(Object.entries(c.expect).map(([k, v]) => [k, typeof v === "string" ? sub(v, tmp) : v]));
      assert.deepEqual(got, want);
    } finally { done(); }
  });
}

test("bypassPath uses XDG_STATE_HOME when set", () => {
  assert.equal(bypassPath({ XDG_STATE_HOME: "/x/state" }), "/x/state/context-guru/bypass.json");
});

test("bypassPath falls back to ~/.local/state when XDG_STATE_HOME is unset or empty", () => {
  const want = join(homedir(), ".local", "state", "context-guru", "bypass.json");
  assert.equal(bypassPath({}), want);
  assert.equal(bypassPath({ XDG_STATE_HOME: "" }), want);
});

test("addBypass adds a folder, then reports already, then covered for a child", () => {
  const { tmp, file, done } = sandbox();
  try {
    const proj = join(tmp, "proj");
    assert.deepEqual(addBypass(file, proj, NOW), { result: "added" });
    assert.deepEqual(readBypass(file), { entries: [{ path: proj, added: NOW.toISOString() }] });
    assert.deepEqual(addBypass(file, proj, NOW), { result: "already", by: proj });
    assert.deepEqual(addBypass(file, join(proj, "src"), NOW), { result: "covered", by: proj });
    assert.equal(readBypass(file).entries.length, 1);
  } finally { done(); }
});

test("addBypass refuses to overwrite an unreadable list", () => {
  const { tmp, file, done } = sandbox();
  try {
    mkdirSync(join(tmp, "state"));
    writeFileSync(file, "{not json");
    assert.throws(() => addBypass(file, join(tmp, "proj"), NOW), /unreadable|cannot read/i);
    assert.equal(readFileSync(file, "utf8"), "{not json");
  } finally { done(); }
});

test("removeBypass removes a listed folder, and says so for an unlisted one", () => {
  const { tmp, file, done } = sandbox();
  try {
    const proj = join(tmp, "proj");
    addBypass(file, proj, NOW);
    assert.deepEqual(removeBypass(file, join(tmp, "other")), { result: "not-listed" });
    assert.deepEqual(removeBypass(file, proj), { result: "removed" });
    assert.deepEqual(readBypass(file), { entries: [] });
  } finally { done(); }
});

test("removeBypass on a folder covered only by a parent returns covered-by-parent and keeps the parent", () => {
  const { tmp, file, done } = sandbox();
  try {
    const proj = join(tmp, "proj");
    addBypass(file, proj, NOW);
    assert.deepEqual(removeBypass(file, join(proj, "src")), { result: "covered-by-parent", by: proj });
    assert.equal(readBypass(file).entries.length, 1);
  } finally { done(); }
});

test("file mode is 0600", () => {
  const { tmp, file, done } = sandbox();
  try {
    addBypass(file, join(tmp, "proj"), NOW);
    assert.equal(statSync(file).mode & 0o777, 0o600);
  } finally { done(); }
});

test("a stale lock (older than 10 s) is removed and the add goes through", () => {
  const { tmp, file, done } = sandbox();
  try {
    const lock = join(tmp, "state", "bypass.lock");
    mkdirSync(lock, { recursive: true });
    const old = new Date(Date.now() - 60_000);
    utimesSync(lock, old, old);
    assert.deepEqual(addBypass(file, join(tmp, "proj"), NOW), { result: "added" });
  } finally { done(); }
});

test("a fresh lock that never clears makes the add fail after about 2 s, and the list is untouched", () => {
  const { tmp, file, done } = sandbox();
  try {
    mkdirSync(join(tmp, "state", "bypass.lock"), { recursive: true });
    const t0 = Date.now();
    assert.throws(() => addBypass(file, join(tmp, "proj"), NOW), /lock/i);
    const waited = Date.now() - t0;
    assert.ok(waited >= 1800, `waited ${waited} ms`);
    if (process.env.CG_TIMING_TESTS === "1") assert.ok(waited < 5000, `waited ${waited} ms`);
    assert.deepEqual(readBypass(file), { entries: [] });
  } finally { done(); }
});

test("concurrent adds keep both entries", async () => {
  const { tmp, file, done } = sandbox();
  try {
    const mod = pathToFileURL(join(here, "..", "bypass.mjs")).href;
    const script = `import(${JSON.stringify(mod)}).then(m => { for (const f of process.argv.slice(1)) m.addBypass(${JSON.stringify(file)}, f, new Date()); })`;
    const run = (folders) => new Promise((resolve, reject) =>
      execFile(process.execPath, ["-e", script, ...folders], (err, _o, stderr) => (err ? reject(new Error(stderr)) : resolve())));
    const a = Array.from({ length: 10 }, (_, i) => join(tmp, `a${i}`));
    const b = Array.from({ length: 10 }, (_, i) => join(tmp, `b${i}`));
    await Promise.all([run(a), run(b)]);
    assert.deepEqual(readBypass(file).entries.map((e) => e.path).sort(), [...a, ...b].sort());
  } finally { done(); }
});

test("the file on disk is a bare JSON array of { path, added }", () => {
  const { tmp, file, done } = sandbox();
  try {
    addBypass(file, join(tmp, "proj"), NOW);
    assert.deepEqual(JSON.parse(readFileSync(file, "utf8")), [{ path: join(tmp, "proj"), added: NOW.toISOString() }]);
  } finally { done(); }
});

for (const [name, text] of [
  ["an object wrapper", '{"entries":[]}'],
  ["an entry with no added", '[{"path":"/a"}]'],
  ["an entry with a non-string added", '[{"path":"/a","added":5}]'],
]) {
  test(`a list that is ${name} is unreadable, so everything is bypassed`, () => {
    const { tmp, file, done } = sandbox();
    try {
      mkdirSync(join(tmp, "state"));
      writeFileSync(file, text);
      assert.deepEqual(bypassedBy(join(tmp, "x"), readBypass(file)), { bypassed: true, unreadable: true });
    } finally { done(); }
  });
}

test("bypassedBy never throws: a bad folder or a missing read bypasses", () => {
  const read = { entries: [] };
  assert.deepEqual(bypassedBy(undefined, read), { bypassed: true, unreadable: true });
  assert.deepEqual(bypassedBy(42, read), { bypassed: true, unreadable: true });
  assert.deepEqual(bypassedBy("/a", undefined), { bypassed: true, unreadable: true });
});

test("two processes that find one stale lock both get their adds kept", async () => {
  for (let round = 0; round < 5; round++) {
    const { tmp, file, done } = sandbox();
    try {
      const lock = join(tmp, "state", "bypass.lock");
      mkdirSync(lock, { recursive: true });
      const old = new Date(Date.now() - 60_000);
      utimesSync(lock, old, old);
      const mod = pathToFileURL(join(here, "..", "bypass.mjs")).href;
      const script = `import(${JSON.stringify(mod)}).then(m => { for (const f of process.argv.slice(1)) m.addBypass(${JSON.stringify(file)}, f, new Date()); })`;
      const run = (folders) => new Promise((resolve, reject) =>
        execFile(process.execPath, ["-e", script, ...folders], (err, _o, stderr) => (err ? reject(new Error(stderr)) : resolve())));
      const sets = [0, 1, 2].map((p) => Array.from({ length: 5 }, (_, i) => join(tmp, `p${p}-${i}`)));
      await Promise.all(sets.map(run));
      assert.deepEqual(readBypass(file).entries.map((e) => e.path).sort(), sets.flat().sort());
    } finally { done(); }
  }
});

test("an old bypass.lock that cannot be removed makes the add fail with a lock error, and the list is unchanged", { timeout: 8000 }, () => {
  const { tmp, file, done } = sandbox();
  try {
    const lock = join(tmp, "state", "bypass.lock");
    mkdirSync(join(tmp, "state"), { recursive: true });
    writeFileSync(lock, "not a folder");
    const old = new Date(Date.now() - 60_000);
    utimesSync(lock, old, old);
    const t0 = Date.now();
    assert.throws(() => addBypass(file, join(tmp, "proj"), NOW), /lock/i);
    if (process.env.CG_TIMING_TESTS === "1") assert.ok(Date.now() - t0 < 5000, `waited ${Date.now() - t0} ms`);
    assert.deepEqual(readBypass(file), { entries: [] });
  } finally { done(); }
});

test("an old bypass.lock folder that is not empty also fails with a lock error", { timeout: 8000 }, () => {
  const { tmp, file, done } = sandbox();
  try {
    const lock = join(tmp, "state", "bypass.lock");
    mkdirSync(lock, { recursive: true });
    writeFileSync(join(lock, "stuck"), "x");
    const old = new Date(Date.now() - 60_000);
    utimesSync(lock, old, old);
    assert.throws(() => addBypass(file, join(tmp, "proj"), NOW), /lock/i);
    assert.deepEqual(readBypass(file), { entries: [] });
  } finally { done(); }
});

test("a deleted folder under a symlinked parent can still be removed by the path the user typed", () => {
  const { tmp, file, done } = sandbox();
  try {
    mkdirSync(join(tmp, "Real", "p"), { recursive: true });
    symlinkSync(join(tmp, "Real"), join(tmp, "Link"));
    assert.deepEqual(addBypass(file, join(tmp, "Link", "p"), NOW), { result: "added" });
    assert.deepEqual(readBypass(file).entries.map((e) => e.path), [join(tmp, "Real", "p")]);
    rmSync(join(tmp, "Real", "p"), { recursive: true });
    assert.deepEqual(removeBypass(file, join(tmp, "Link", "p")), { result: "removed" });
    assert.deepEqual(readBypass(file), { entries: [] });
  } finally { done(); }
});

test("addBypass of a folder that does not exist yet stores the real path of its parent", () => {
  const { tmp, file, done } = sandbox();
  try {
    mkdirSync(join(tmp, "Real"));
    symlinkSync(join(tmp, "Real"), join(tmp, "Link"));
    addBypass(file, join(tmp, "Link", "new", "deep"), NOW);
    assert.deepEqual(readBypass(file).entries.map((e) => e.path), [join(tmp, "Real", "new", "deep")]);
  } finally { done(); }
});

test("removeBypass removes an entry that was stored as a symlink to the folder", () => {
  const { tmp, file, done } = sandbox();
  try {
    mkdirSync(join(tmp, "Real", "p"), { recursive: true });
    symlinkSync(join(tmp, "Real", "p"), join(tmp, "Link"));
    mkdirSync(join(tmp, "state"), { recursive: true });
    writeFileSync(file, JSON.stringify([{ path: join(tmp, "Link"), added: "2026-01-01T00:00:00.000Z" }]));
    assert.deepEqual(removeBypass(file, join(tmp, "Real", "p")), { result: "removed" });
    assert.deepEqual(readBypass(file), { entries: [] });
  } finally { done(); }
});

test("a stored entry with a trailing slash gives already, not covered", () => {
  const { tmp, file, done } = sandbox();
  try {
    const proj = join(tmp, "proj");
    mkdirSync(join(tmp, "state"), { recursive: true });
    writeFileSync(file, JSON.stringify([{ path: proj + "/", added: "2026-01-01T00:00:00.000Z" }]));
    assert.equal(addBypass(file, proj, NOW).result, "already");
  } finally { done(); }
});

test("a leftover tmp file with a wide mode is not reused", () => {
  const { tmp, file, done } = sandbox();
  try {
    mkdirSync(join(tmp, "state"), { recursive: true });
    const leftover = `${file}.${process.pid}.tmp`;
    writeFileSync(leftover, "old", { mode: 0o644 });
    addBypass(file, join(tmp, "proj"), NOW);
    assert.equal(statSync(file).mode & 0o777, 0o600);
  } finally { done(); }
});

test("a failed rename throws its own error and leaves no tmp file and the old list", () => {
  const { tmp, file, done } = sandbox();
  const real = __testHooks.renameSync;
  try {
    addBypass(file, join(tmp, "one"), NOW);
    const before = readFileSync(file, "utf8");
    __testHooks.renameSync = () => { throw Object.assign(new Error("rename boom"), { code: "EIO" }); };
    assert.throws(() => addBypass(file, join(tmp, "two"), NOW), /rename boom/);
    assert.equal(existsSync(`${file}.${process.pid}.tmp`), false);
    assert.equal(readFileSync(file, "utf8"), before);
  } finally { __testHooks.renameSync = real; done(); }
});
