// The shared bypass list, through the copy that Pi ships (extensions/bypass.mjs), on the same cases as
// host-common/test/bypass.test.mjs. host-common/bypass.mjs is the source; go test checks the copy matches.
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { addBypass, bypassedBy, readBypass } from "../extensions/bypass.mjs";

type Case = {
  name: string; platform?: string; file: string; entries: string[]; folder: string;
  setup?: { mkdir?: string[]; symlink?: string[][] }; expect: Record<string, unknown>;
};
const { cases } = JSON.parse(readFileSync(new URL("../../host-common/testdata/bypass-cases.json", import.meta.url), "utf8")) as { cases: Case[] };

for (const c of cases) {
  const skip = c.platform && c.platform !== process.platform ? `only on ${c.platform}` : false;
  test(`bypassedBy: ${c.name}`, { skip }, () => {
    const tmp = realpathSync.native(mkdtempSync(join(tmpdir(), "cg-bypass-ts-")));
    const sub = (s: string) => s.replaceAll("{tmp}", tmp);
    const file = join(tmp, "state", "bypass.json");
    try {
      for (const d of c.setup?.mkdir ?? []) mkdirSync(sub(d), { recursive: true });
      for (const [link, target] of c.setup?.symlink ?? []) symlinkSync(sub(target), sub(link));
      mkdirSync(join(tmp, "state"), { recursive: true });
      if (c.file === "list") writeFileSync(file, JSON.stringify({ entries: c.entries.map((p) => ({ path: sub(p), added: "2026-01-01T00:00:00.000Z" })) }));
      if (c.file === "empty") writeFileSync(file, "");
      if (c.file === "corrupt") writeFileSync(file, "{not json");
      if (c.file === "unreadable") { writeFileSync(file, "{}"); chmodSync(file, 0o000); }
      if (c.file === "unreadable" && process.getuid?.() === 0) return; // root reads anything
      const want = Object.fromEntries(Object.entries(c.expect).map(([k, v]) => [k, typeof v === "string" ? sub(v) : v]));
      assert.deepEqual(bypassedBy(sub(c.folder), readBypass(file)), want);
    } finally {
      try { chmodSync(file, 0o600); } catch { /* no file */ }
      rmSync(tmp, { recursive: true, force: true });
    }
  });
}

test("addBypass through the shipped copy writes a list the copy reads back", () => {
  const tmp = realpathSync.native(mkdtempSync(join(tmpdir(), "cg-bypass-ts-")));
  try {
    const file = join(tmp, "state", "bypass.json");
    assert.deepEqual(addBypass(file, join(tmp, "proj"), new Date("2026-12-03T10:00:00Z")), { result: "added" });
    assert.deepEqual(readBypass(file), { entries: [{ path: join(tmp, "proj"), added: "2026-12-03T10:00:00.000Z" }] });
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});
