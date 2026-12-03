// The #1341 wiring: the real extension, loaded with its state folder in a temporary place, driven through
// its own handlers. Its own file, because the extension reads XDG_STATE_HOME when it loads.
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";

const stateHome = mkdtempSync(join(tmpdir(), "cg-recover-"));
process.env.XDG_STATE_HOME = stateHome;
const stateDir = join(stateHome, "context-guru-pi");
const record = join(stateDir, "install.json");
const PROXY = "http://127.0.0.1:8800/anthropic";
const GATEWAY = "https://gw.example.com";
const { default: contextGuru, LOADED } = await import("../extensions/context-guru.ts");

function writeRecord() {
  mkdirSync(stateDir, { recursive: true });
  writeFileSync(record, JSON.stringify({ port: 8800, base_urls: { anthropic: PROXY } }));
}

/** A Pi with one session. `onDisk` is the baseUrl that models.json names now. Handlers are awaited. */
function world(startUrl: string, over: { setModel?: (m: unknown) => Promise<boolean>;
  exec?: (args: string[]) => Promise<string> } = {}) {
  const handlers: Record<string, Array<(event: unknown, ctx: unknown) => unknown>> = {};
  const commands: Record<string, { handler: (args: string, ctx: unknown) => Promise<unknown> }> = {};
  const seen = { set: [] as string[], models: [] as Array<{ provider: string; id: string }>, notices: [] as string[],
    onDisk: GATEWAY };
  const ctx = {
    hasUI: true,
    model: { provider: "anthropic", id: "aws/claude-opus-5-5", baseUrl: startUrl } as { provider: string; id: string; baseUrl: string; api?: string },
    ui: { notify: (text: string) => seen.notices.push(text), confirm: async () => true },
    modelRegistry: {
      getAll: () => [],
      refresh: async () => undefined,
      find: (provider: string, id: string) => ({ provider, id, baseUrl: seen.onDisk }),
      isUsingOAuth: () => true,
    },
    sessionManager: { getSessionId: () => "s1" },
  };
  const pi = {
    on: (name: string, fn: (event: unknown, c: unknown) => unknown) => (handlers[name] ??= []).push(fn),
    registerCommand: (name: string, spec: { handler: (args: string, c: unknown) => Promise<unknown> }) => {
      commands[name] = spec;
    },
    exec: async (_cmd: string, args: string[]) => {
      if (args[1] === "uninstall") rmSync(record, { force: true }); // what pi_plugin.py uninstall does
      return {
        stdout: over.exec ? await over.exec(args)
          : args[1] === "uninstall" ? "models_restore=restored\nservice=stopped\nresult=removed\n" : "",
        stderr: "", code: 0, killed: false, truncated: false,
      };
    },
    setModel: over.setModel ?? (async (m: { provider: string; id: string; baseUrl: string }) => {
      seen.set.push(m.baseUrl);
      seen.models.push({ provider: m.provider, id: m.id });
      ctx.model = { ...ctx.model, baseUrl: m.baseUrl };
      return true;
    }),
  };
  delete (globalThis as Record<symbol, unknown>)[LOADED];
  contextGuru(pi as never);
  const emit = async (name: string, event: unknown = {}) => {
    const results = [];
    for (const fn of handlers[name] ?? []) results.push(await fn(event, ctx));
    return results;
  };
  return { ctx, seen, emit, command: (args: string) => commands["context-guru"].handler(args, ctx) };
}

test("a window routed at load switches to models.json's endpoint after the record is gone", async () => {
  writeRecord();
  const w = world(PROXY);
  rmSync(record);
  assert.deepEqual(await w.emit("input", { text: "hi" }), [{ action: "continue" }]);
  assert.deepEqual(w.seen.set, [GATEWAY]);
  // Exactly the same model: the same provider and id. Only the address is read again from models.json.
  assert.deepEqual(w.seen.models, [{ provider: "anthropic", id: "aws/claude-opus-5-5" }]);
  assert.equal(w.ctx.model.id, "aws/claude-opus-5-5");
  assert.equal(w.seen.notices.length, 1);
  assert.match(w.seen.notices[0], /context-guru was removed/);
});

test("a second prompt after the switch changes nothing and says nothing more", async () => {
  writeRecord();
  const w = world(PROXY);
  rmSync(record);
  await w.emit("input", { text: "one" });
  await w.emit("input", { text: "two" });
  await w.emit("before_agent_start", {});
  assert.deepEqual(w.seen.set, [GATEWAY]);
  assert.equal(w.seen.notices.length, 1);
});

test("an uninstall from this same window recovers on the next prompt", async () => {
  writeRecord();
  const w = world(PROXY);
  await w.command("uninstall"); // removes the record, and the command reloads it (now gone) in the extension
  await w.emit("input", { text: "hi" });
  assert.deepEqual(w.seen.set, [GATEWAY]);
});

test("a window that took the route only after it started (via /model) recovers too", async () => {
  rmSync(record, { force: true });
  const w = world(GATEWAY);          // started before context-guru was on
  writeRecord();                     // then context-guru was set up
  w.ctx.model = { ...w.ctx.model, baseUrl: PROXY }; // and /model picked up the route
  await w.emit("input", { text: "while routed" });
  assert.deepEqual(w.seen.set, []);  // still installed: nothing to do
  rmSync(record);                    // the uninstall
  await w.emit("input", { text: "after" });
  assert.deepEqual(w.seen.set, [GATEWAY]);
});

test("a setModel that throws leaves the prompt alive (fail open)", async () => {
  writeRecord();
  const w = world(PROXY, { setModel: async () => { throw new Error("No API key for anthropic/m"); } });
  rmSync(record);
  assert.deepEqual(await w.emit("input", { text: "hi" }), [{ action: "continue" }]);
  assert.deepEqual(await w.emit("before_agent_start", {}), [undefined]);
});

test("while installed, a window on the proxy is left alone", async () => {
  writeRecord();
  const w = world(PROXY);
  await w.emit("input", { text: "hi" });
  assert.deepEqual(w.seen.set, []);
  assert.deepEqual(w.seen.notices, []);
  rmSync(record);
});

test("a re-run that moved context-guru to another port moves this window there too", async () => {
  writeRecord();
  const w = world(PROXY);
  writeFileSync(record, JSON.stringify({ port: 8801, base_urls: { anthropic: "http://127.0.0.1:8801/anthropic" } }));
  w.seen.onDisk = "http://127.0.0.1:8801/anthropic";
  await w.emit("input", { text: "hi" });
  assert.deepEqual(w.seen.set, ["http://127.0.0.1:8801/anthropic"]);
  assert.match(w.seen.notices[0], /context-guru moved to 127\.0\.0\.1:8801/);
  rmSync(record);
});

// The other direction: a window open during an install switches to the route (the plugin's join).
const DIRECT = "https://api.anthropic.com";

/** A /healthz that answers 200, on a free port. The record names this port, so the join sees a live proxy. */
async function liveProxy() {
  const server = createServer((_req, res) => { res.statusCode = 200; res.end("ok"); });
  await new Promise<void>((done) => server.listen(0, "127.0.0.1", done));
  const port = (server.address() as AddressInfo).port;
  const url = `http://127.0.0.1:${port}/anthropic`;
  const write = (extra: Record<string, unknown> = {}, urls: Record<string, string> = { anthropic: url }) => {
    mkdirSync(stateDir, { recursive: true });
    writeFileSync(record, JSON.stringify({ port, base_urls: urls, ...extra }));
  };
  return { url, write, close: () => new Promise<void>((done) => server.close(() => done())) };
}

test("a window open during an install switches to the route on its next message", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  t.after(async () => { rmSync(record, { force: true }); await proxy.close(); });
  const w = world(DIRECT);           // started before context-guru was on
  proxy.write();                     // another window, or the curl installer, installs it
  w.seen.onDisk = proxy.url;         // and models.json now names the proxy
  assert.deepEqual(await w.emit("input", { text: "hi" }), [{ action: "continue" }]);
  assert.deepEqual(w.seen.set, [proxy.url]);
  assert.deepEqual(w.seen.models, [{ provider: "anthropic", id: "aws/claude-opus-5-5" }]);
  assert.deepEqual(w.seen.notices, ["context-guru is on. This Pi window now uses it."]);
  await w.emit("before_agent_start", {});
  await w.emit("input", { text: "again" });
  assert.deepEqual(w.seen.set, [proxy.url]);
  assert.equal(w.seen.notices.length, 1);
});

test("a window open during an install stays direct while the proxy does not answer", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  await proxy.close();               // the port is free again: nothing answers there
  t.after(() => rmSync(record, { force: true }));
  const w = world(DIRECT);
  proxy.write();
  w.seen.onDisk = proxy.url;
  assert.deepEqual(await w.emit("input", { text: "hi" }), [{ action: "continue" }]);
  assert.deepEqual(w.seen.set, []);
  assert.deepEqual(w.seen.notices, []);
});

test("/context-guru install switches this window at once and does not ask for /model", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  t.after(async () => { rmSync(record, { force: true }); await proxy.close(); });
  const w = world(DIRECT, {
    exec: async (args) => {
      if (args[1] !== "setup") return "";
      if (args.includes("--plan")) return "result=planned\nconsent_question=Route Pi?\n";
      proxy.write();                 // what pi_plugin.py setup does: the record, and models.json
      w.seen.onDisk = proxy.url;
      return "result=routed\nport=8800\nroutes=r\npreset=off\ncache_strategy=none\ndashboard=d\nreset_hatch=h\n";
    },
  });
  await w.command("install");
  assert.deepEqual(w.seen.set, [proxy.url]);
  const done = w.seen.notices.at(-1) ?? "";
  assert.match(done, /This Pi window now uses context-guru\./);
  assert.doesNotMatch(done, /Re-select/);
});

// A window that joined the route must use the record that routes it, not the one it read at load.
test("a window that joined sends the client and session headers on its next request", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  t.after(async () => { rmSync(record, { force: true }); await proxy.close(); });
  const w = world(DIRECT);
  proxy.write();
  w.seen.onDisk = proxy.url;
  await w.emit("input", { text: "hi" });
  const event = { headers: {} as Record<string, string> };
  await w.emit("before_provider_headers", event);
  assert.equal(event.headers["x-context-guru-client"], "pi");
  assert.equal(Object.values(event.headers).includes("s1"), true);
});

test("a window that joined strips the fields a ChatGPT sign-in rejects", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  t.after(async () => { rmSync(record, { force: true }); await proxy.close(); });
  const openaiUrl = `${proxy.url.replace(/anthropic$/, "openai")}/v1`;
  const w = world("https://api.openai.com/v1");
  w.ctx.model = { provider: "openai", id: "gpt-5.6-luna", api: "openai-responses", baseUrl: "https://api.openai.com/v1" };
  proxy.write({}, { openai: openaiUrl });
  w.seen.onDisk = openaiUrl;
  await w.emit("input", { text: "hi" });
  assert.deepEqual(w.seen.set, [openaiUrl]);
  const payload = { model: "gpt-5.6-luna", input: [], max_output_tokens: 1000 };
  assert.deepEqual(await w.emit("before_provider_request", { payload }), [{ model: "gpt-5.6-luna", input: [] }]);
});

test("a window that joined stops Pi's own cache warming when a cache strategy is set", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  t.after(async () => { rmSync(record, { force: true }); await proxy.close(); });
  const w = world(DIRECT);
  proxy.write({ cache_strategy: "5-min-ping" });
  w.seen.onDisk = proxy.url;
  await w.emit("input", { text: "hi" });
  assert.deepEqual(await w.emit("cache_warming_decision", {}), [{ action: "stop" }]);
});

test("/context-guru install on a window that is already routed does not ask for /model", async (t) => {
  rmSync(record, { force: true });
  const proxy = await liveProxy();
  t.after(async () => { rmSync(record, { force: true }); await proxy.close(); });
  proxy.write();
  const w = world(proxy.url, {
    exec: async (args) => {
      if (args[1] !== "setup") return "";
      if (args.includes("--plan")) return "result=planned\nconsent_question=Route Pi?\n";
      return "result=routed\nport=8800\nroutes=r\npreset=off\ncache_strategy=none\ndashboard=d\nreset_hatch=h\n";
    },
  });
  w.seen.onDisk = proxy.url;
  await w.command("install");
  const done = w.seen.notices.at(-1) ?? "";
  assert.match(done, /This Pi window now uses context-guru\./);
  assert.doesNotMatch(done, /Re-select/);
});
