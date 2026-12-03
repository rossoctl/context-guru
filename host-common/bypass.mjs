// The bypass list: folders that context-guru must leave alone. A request from one of them, or from any
// folder inside it, goes straight to the provider. Pi and OpenCode share one file, so a folder bypassed in
// one host is bypassed in the other. The list is a privacy promise, so it fails closed: a list that exists
// but cannot be read bypasses everything. A missing list is an empty list.
//
// The canonical source is host-common/bypass.mjs. The copies in pi-package/extensions/ and opencode-plugin/
// are checked in and must be byte-identical (host-common/common_test.go checks it).
import { mkdirSync, readFileSync, realpathSync, renameSync, rmSync, rmdirSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { basename, dirname, join, resolve, sep } from "node:path";

const LOCK_WAIT_MS = 2000;
const LOCK_STALE_MS = 10_000;

/** The list file: ${XDG_STATE_HOME:-~/.local/state}/context-guru/bypass.json */
export function bypassPath(env = process.env) {
  const base = env.XDG_STATE_HOME || join(homedir(), ".local", "state");
  return join(base, "context-guru", "bypass.json");
}

/** A missing file is { entries: [] }. Any other failure sets `error`, and the caller must fail closed. */
export function readBypass(file) {
  let text;
  try {
    text = readFileSync(file, "utf8");
  } catch (err) {
    if (err?.code === "ENOENT") return { entries: [] };
    return { entries: [], error: `cannot read ${file}: ${err?.code ?? err?.message}` };
  }
  if (text.trim() === "") return { entries: [] };
  try {
    const list = JSON.parse(text);
    if (!Array.isArray(list) || !list.every((e) => e && typeof e.path === "string" && e.path !== "" && typeof e.added === "string")) {
      throw new Error("the list must be an array of { path, added }");
    }
    return { entries: list.map((e) => ({ path: e.path, added: e.added })) };
  } catch (err) {
    return { entries: [], error: `cannot read ${file}: ${err.message}` };
  }
}

// Resolve the nearest parent that exists, then add the rest. A folder that is deleted (or not made yet) still
// gets the same real path as when it existed, so /tmp/x is /private/tmp/x on macOS either way.
function resolveFolder(folder) {
  let rest = "";
  let cur = resolve(folder);
  for (;;) {
    try {
      return join(realpathSync.native(cur), rest);
    } catch {
      const up = dirname(cur);
      if (up === cur) return resolve(folder);
      rest = rest ? join(basename(cur), rest) : basename(cur);
      cur = up;
    }
  }
}

const trimSep = (p) => (p.length > 1 && p.endsWith(sep) ? p.slice(0, -sep.length) : p);

const covers = (root, path) => path === root || path.startsWith(root.endsWith(sep) ? root : root + sep);

/**
 * The entry that covers `path` (equal, or a parent on a folder boundary), or undefined. A hand-edited entry
 * may be a symlink or a case variant, so each entry is compared as stored and as resolved. Returns the entry as stored.
 */
function coveringEntry(entries, path) {
  for (const e of entries) {
    const stored = trimSep(e.path);
    if (covers(stored, path)) return e.path;
    let real;
    try { real = trimSep(realpathSync.native(e.path)); } catch { continue; } // the folder is gone: only the stored form counts
    if (covers(real, path)) return e.path;
  }
  return undefined;
}

// Called on every request, so it never throws: any failure bypasses (fail closed).
export function bypassedBy(folder, read) {
  try {
    if (read.error) return { bypassed: true, unreadable: true };
    const by = coveringEntry(read.entries, trimSep(resolveFolder(folder)));
    return by === undefined ? { bypassed: false } : { bypassed: true, by };
  } catch {
    return { bypassed: true, unreadable: true };
  }
}

const sleep = (ms) => Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);

const isStale = (dir) => Date.now() - statSync(dir).mtimeMs > LOCK_STALE_MS;

/**
 * Remove a stale lock. Only the holder of bypass.reap may do it, and it checks again inside, so a waiter that
 * lost the race cannot remove the fresh lock that the winner made. True means the lock is gone, so try it again
 * now. A lock that is stale but cannot be removed gives false: the caller waits and hits its deadline.
 */
function removeIfStale(dir, lock) {
  const reap = join(dir, "bypass.reap");
  try {
    if (!isStale(lock)) return false;
  } catch (err) {
    return err?.code === "ENOENT"; // the holder released it between our two calls
  }
  try {
    mkdirSync(reap);
  } catch {
    try { if (isStale(reap)) rmdirSync(reap); } catch { /* another waiter is reaping */ }
    return false;
  }
  try {
    if (!isStale(lock)) return false;
    rmdirSync(lock);
    return true;
  } catch (err) {
    return err?.code === "ENOENT";
  } finally {
    try { rmdirSync(reap); } catch { /* already removed */ }
  }
}

function withLock(file, fn) {
  const dir = dirname(file);
  const lock = join(dir, "bypass.lock");
  mkdirSync(dir, { recursive: true });
  const deadline = Date.now() + LOCK_WAIT_MS;
  for (;;) {
    try {
      mkdirSync(lock);
      break;
    } catch (err) {
      if (err?.code !== "EEXIST") throw err;
    }
    if (Date.now() >= deadline) throw new Error(`bypass list is locked (${lock}); try again`);
    if (removeIfStale(dir, lock)) continue;
    sleep(20);
  }
  try {
    return fn();
  } finally {
    try { rmdirSync(lock); } catch { /* already removed as stale */ }
  }
}

// Tests replace renameSync here to make the write fail after the tmp file exists. Not part of the public types.
export const __testHooks = { renameSync };

function write(file, entries) {
  const tmp = `${file}.${process.pid}.tmp`;
  rmSync(tmp, { force: true }); // a leftover with a wider mode must not be reused
  try {
    writeFileSync(tmp, JSON.stringify(entries, null, 2) + "\n", { mode: 0o600, flag: "wx" });
    __testHooks.renameSync(tmp, file);
  } catch (err) {
    rmSync(tmp, { force: true });
    throw err;
  }
}

function readOrThrow(file) {
  const read = readBypass(file);
  if (read.error) throw new Error(`bypass list is unreadable, not changing it: ${read.error}`);
  return read.entries;
}

export function addBypass(file, folder, now) {
  const path = trimSep(resolveFolder(folder));
  return withLock(file, () => {
    const entries = readOrThrow(file);
    const by = coveringEntry(entries, path);
    if (by !== undefined) return { result: trimSep(by) === path ? "already" : "covered", by };
    write(file, [...entries, { path, added: now.toISOString() }]);
    return { result: "added" };
  });
}

export function removeBypass(file, folder) {
  const path = trimSep(resolveFolder(folder));
  const names = new Set([path, trimSep(resolve(folder))]);
  const isTarget = (e) => {
    if (names.has(trimSep(e.path))) return true;
    try { return names.has(trimSep(realpathSync.native(e.path))); } catch { return false; }
  };
  return withLock(file, () => {
    const entries = readOrThrow(file);
    const kept = entries.filter((e) => !isTarget(e));
    if (kept.length < entries.length) {
      write(file, kept);
      return { result: "removed" };
    }
    const by = coveringEntry(entries, path);
    return by === undefined ? { result: "not-listed" } : { result: "covered-by-parent", by };
  });
}
