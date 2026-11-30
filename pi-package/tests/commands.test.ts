// /context-guru uses the OpenCode plugin's command names, and follows the install state as that plugin does:
// without an installed proxy only `install` is offered and runs. Its own file, because the extension reads
// XDG_STATE_HOME when it loads.
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, beforeEach, test } from "node:test";

const stateHome = mkdtempSync(join(tmpdir(), "cg-commands-"));
process.env.XDG_STATE_HOME = stateHome;
const stateDir = join(stateHome, "context-guru-pi");
const record = join(stateDir, "install.json");
const routing = join(stateDir, "routing.json");
// Each test starts with nothing installed, so a test that fails early leaves nothing for the next one.
beforeEach(() => {
  rmSync(record, { force: true });
  rmSync(routing, { force: true });
});
after(() => rmSync(stateHome, { recursive: true, force: true }));
const { default: contextGuru, LOADED } = await import("../extensions/context-guru.ts");

const NOT_INSTALLED = "context-guru is not installed for Pi. Run /context-guru install.";
const ALL = ["install", "status", "preset", "strategy", "update", "uninstall"];

function writeRecord() {
  mkdirSync(stateDir, { recursive: true });
  writeFileSync(record, JSON.stringify({ port: 8800, base_urls: { anthropic: "http://127.0.0.1:8800/anthropic" } }));
}

type Spec = {
  description: string;
  getArgumentCompletions: (prefix: string) => Array<{ value: string; label: string; description?: string }> | null;
  handler: (args: string, ctx: unknown) => Promise<unknown>;
};

/** The real extension with a fake Pi. `runs` records each pi_plugin.py call; its uninstall removes the record. */
function load() {
  const said: string[] = [];
  const runs: string[] = [];
  let spec: Spec | undefined;
  const ctx = {
    hasUI: true,
    model: undefined,
    ui: { notify: (text: string) => said.push(text), confirm: async () => true, select: async () => undefined },
    modelRegistry: { getAll: () => [], refresh: async () => undefined },
    sessionManager: { getSessionId: () => "s1" },
  };
  const pi = {
    on: () => undefined,
    registerCommand: (name: string, s: Spec) => {
      if (name === "context-guru") spec = s;
    },
    exec: async (_cmd: string, args: string[]) => {
      runs.push(args.slice(1).join(" "));
      if (args[1] === "uninstall") rmSync(record, { force: true });
      return { stdout: "", stderr: "", code: 0, killed: false, truncated: false };
    },
  };
  delete (globalThis as Record<symbol, unknown>)[LOADED];
  contextGuru(pi as never);
  const offered = () => (spec!.getArgumentCompletions("") ?? []).map((item) => item.value);
  return { said, runs, spec: spec!, offered, command: (args: string) => spec!.handler(args, ctx) };
}

test("without an install, only install is offered", () => {
  rmSync(record, { force: true });
  const p = load();
  assert.deepEqual(p.offered(), ["install"]);
  assert.equal(p.spec.description, "Run /context-guru install to turn context-guru on for Pi");
  assert.deepEqual(p.spec.getArgumentCompletions("preset "), []);
  assert.deepEqual(p.spec.getArgumentCompletions(""),
    [{ value: "install", label: "install", description: "Turn context-guru on for Pi" }]);
});

test("with an install, all six subcommands are offered under the OpenCode names", () => {
  writeRecord();
  const p = load();
  assert.deepEqual(p.offered(), ALL);
  assert.equal(p.spec.description, "context-guru: install, status, preset, strategy, update, uninstall");
  assert.deepEqual(p.spec.getArgumentCompletions("preset me")!.map((item) => item.value), ["preset medium"]);
  rmSync(record);
});

test("with an install, each subcommand has the OpenCode command's description", () => {
  writeRecord();
  const p = load();
  const described = Object.fromEntries((p.spec.getArgumentCompletions("") ?? []).map((item) => [item.value, item.description]));
  assert.deepEqual(described, {
    install: "Repair the context-guru proxy and routing for Pi",
    status: "Show the context-guru proxy status, routing, and savings",
    preset: "Show the running context-guru preset and switch it",
    strategy: "Show the context-guru cache strategy and switch it",
    update: "Check for a newer context-guru-proxy binary",
    uninstall: "Stop the context-guru proxy and disable routing",
  });
  rmSync(record);
});

for (const args of ["", "status", "preset", "preset medium", "strategy", "strategy none", "update", "uninstall"]) {
  test(`without an install, "/context-guru ${args}" says so and runs nothing`, async () => {
    rmSync(record, { force: true });
    const p = load();
    await p.command(args);
    assert.deepEqual(p.said, [NOT_INSTALLED]);
    assert.deepEqual(p.runs, []);
  });
}

test("install starts the setup plan", async () => {
  rmSync(record, { force: true });
  const p = load();
  await p.command("install");
  assert.deepEqual(p.runs, ["setup --plan"]);
});

test("strategy lists the strategies the proxy offers", async () => {
  writeRecord();
  const p = load();
  await p.command("strategy");
  assert.deepEqual(p.runs, ["configure --list"]);
  rmSync(record);
});

for (const old of ["setup", "cache-strategy"]) {
  test(`the old name ${old} is gone`, async () => {
    writeRecord();
    const p = load();
    await p.command(old);
    assert.deepEqual(p.said, [`Unknown subcommand ${old}. Use one of: ${ALL.join(", ")}`]);
    assert.deepEqual(p.runs, []);
    rmSync(record);
  });
}

test("after an uninstall in this window, only install is offered and the rest stop at once", async () => {
  writeRecord();
  const p = load();
  await p.command("uninstall");
  assert.deepEqual(p.offered(), ["install"]);
  p.said.length = 0;
  p.runs.length = 0;
  await p.command("update");
  assert.deepEqual(p.said, [NOT_INSTALLED]);
  assert.deepEqual(p.runs, []);
});

test("an unknown subcommand without an install names only install", async () => {
  rmSync(record, { force: true });
  const p = load();
  await p.command("bogus");
  assert.deepEqual(p.said, ["Unknown subcommand bogus. Use one of: install"]);
});

test("an uninstall that could not restore models.json can run again", async () => {
  // pi_plugin.py keeps routing.json when models.json is unreadable, and removes install.json anyway.
  mkdirSync(stateDir, { recursive: true });
  writeFileSync(routing, "{}");
  const p = load();
  assert.deepEqual(p.offered(), ["install", "uninstall"]);
  await p.command("uninstall");
  assert.deepEqual(p.runs, ["uninstall"]);
});
