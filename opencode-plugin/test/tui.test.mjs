import assert from "node:assert/strict"
import test from "node:test"
import { existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"

process.env.CONTEXT_GURU_STATE = mkdtempSync(join(tmpdir(), "context-guru-tui-test-"))
process.env.CONTEXT_GURU_PORT_START = "9900"

import plugin, { stateDirectory } from "../index.js"
import tuiModule, { pickAndSwitch, registerPickerCommands } from "../tui.js"
import { stubProxyBinary, waitFor, waitUntilUnhealthy } from "./helpers.mjs"

const server = (directory) => ({ directory, client: { app: { log: async () => {} } } })

// A fake api.ui that records each dialog and lets the test answer it.
function fakeApi(directory, { keymap = true, legacy = false } = {}) {
  const shown = []
  const toasts = []
  const registered = { layers: [], legacy: [] }
  const api = {
    state: { path: { directory } },
    ui: {
      DialogSelect: (props) => ({ kind: "select", props }),
      DialogConfirm: (props) => ({ kind: "confirm", props }),
      toast: (input) => toasts.push(input),
      dialog: { replace: (render) => shown.push(render()), clear: () => shown.push({ kind: "cleared" }) },
    },
  }
  if (keymap) api.keymap = { registerLayer: (layer) => { registered.layers.push(layer); return () => {} } }
  if (legacy) api.command = { register: (cb) => { registered.legacy.push(cb); return () => {} } }
  return { api, shown, toasts, registered }
}

async function setup(directory) {
  process.env.CONTEXT_GURU_BIN = stubProxyBinary()
  const hooks = await plugin.server(server(directory))
  await hooks.config({ provider: { anthropic: { options: { baseURL: "https://api.anthropic.com" } } } })
  return stateDirectory(directory)
}

test("the TUI module exports id and tui, and no server", () => {
  assert.equal(typeof tuiModule.tui, "function")
  assert.equal(typeof tuiModule.id, "string")
  assert.equal(tuiModule.server, undefined)
})

// What the OpenCode 1.19.5 host does with a keymap command (read from its bundled code, function Mt):
// a command is listed in the palette when its namespace is "palette". It gets a slash entry only when it
// also has a string slashName. A command with `slash: { name }` and no namespace registers without error
// and is invisible. That was the first defect the real-host test found.
//
// Rule: the native pickers are palette-only. /context-guru-preset and
// /context-guru-strategy open ONLY the chat commands of the server plugin, so each slash name shows once.
function hostVisible(layers) {
  const palette = []
  const slash = []
  for (const layer of layers) for (const command of layer.commands ?? []) {
    if (command.namespace === "palette" && typeof command.title === "string") {
      palette.push({ name: command.name, title: command.title, category: command.category })
      if (typeof command.slashName === "string") slash.push(command.slashName)
    }
  }
  return { palette, slash }
}

test("registers both commands in the palette, and in no slash menu", async () => {
  const { api, registered } = fakeApi("/tmp/context-guru-tui-reg")
  await tuiModule.tui(api)
  assert.equal(registered.layers.length, 1)
  const { palette, slash } = hostVisible(registered.layers)
  assert.deepEqual(palette.map((command) => command.title).sort(), ["Context Guru: cache strategy", "Context Guru: preset"])
  for (const command of palette) assert.equal(command.category, "Context Guru")
  assert.deepEqual(slash, [], "a native command has a slash name, so the slash menu would list the name twice")
  for (const command of registered.layers[0].commands) {
    assert.equal(typeof command.run, "function")
    assert.equal("slashName" in command, false, `${command.name} has slashName`)
    assert.equal("slash" in command, false, `${command.name} has slash`)
  }
})

test("the legacy form carries the fields the host converts, with no slash name", () => {
  const legacy = fakeApi("/tmp/x", { keymap: false, legacy: true })
  registerPickerCommands(legacy.api, "/tmp/x")
  const items = legacy.registered.legacy[0]()
  assert.equal(items.length, 2)
  for (const item of items) {
    assert.equal(typeof item.title, "string")
    assert.equal(typeof item.value, "string")
    assert.equal(typeof item.onSelect, "function")
    assert.equal("slash" in item, false, `${item.value} has slash`)
    assert.equal("slashName" in item, false, `${item.value} has slashName`)
  }
})

test("falls back to the legacy api.command when there is no keymap, and to nothing when neither exists", () => {
  const legacy = fakeApi("/tmp/x", { keymap: false, legacy: true })
  assert.equal(registerPickerCommands(legacy.api, "/tmp/x"), "legacy")
  const items = legacy.registered.legacy[0]()
  assert.deepEqual(items.map((item) => item.title).sort(), ["Context Guru: cache strategy", "Context Guru: preset"])
  const none = fakeApi("/tmp/x", { keymap: false })
  assert.equal(registerPickerCommands(none.api, "/tmp/x"), "none")
})

// #1291 review, round 4: the pickers stay in ctrl+p until a restart. They must say "uninstalled", not "no script".
test("in the session of an uninstall, the picker shows the uninstalled note and no dialog", async () => {
  const directory = "/tmp/context-guru-tui-uninstalled"
  const state = await setup(directory)
  const before = JSON.parse(readFileSync(join(state, "install.json"), "utf8"))
  try {
    writeFileSync(join(state, "disabled"), "disabled by context-guru-uninstall\n")
    const { api, shown, toasts } = fakeApi(directory)

    await pickAndSwitch(api, directory, "preset")

    assert.deepEqual(shown, [])
    assert.equal(toasts.length, 1)
    assert.equal(toasts[0].variant, "info")
    assert.match(toasts[0].message, /^context-guru is uninstalled for this project; to turn it on again, run \/context-guru-install in this project/)
  } finally {
    delete process.env.CONTEXT_GURU_BIN
    process.kill(before.pid, "SIGTERM")
    await waitUntilUnhealthy(before.port)
  }
})

test("when the picker script is gone after an uninstall, the picker shows the uninstalled note", async () => {
  const directory = mkdtempSync(join(tmpdir(), "context-guru-tui-gone-"))
  const state = stateDirectory(directory)
  mkdirSync(state, { recursive: true })
  writeFileSync(join(state, "disabled"), "disabled by context-guru-uninstall\n")
  const { api, shown, toasts } = fakeApi(directory)

  await pickAndSwitch(api, directory, "strategy")

  assert.deepEqual(shown, [])
  assert.deepEqual(toasts.map(({ variant, message }) => ({ variant, message })), [
    { variant: "info", message: "context-guru is uninstalled for this project; restart OpenCode to remove these commands" },
  ])
})

test("native preset flow: select, confirm switch, confirm restart, then the proxy restarts", async () => {
  const directory = "/tmp/context-guru-tui-flow"
  const state = await setup(directory)
  const before = JSON.parse(readFileSync(join(state, "install.json"), "utf8"))
  try {
    const { api, shown, toasts } = fakeApi(directory)
    await pickAndSwitch(api, directory, "preset")
    const select = shown.at(-1)
    assert.equal(select.kind, "select")
    assert.deepEqual(select.props.options.map((option) => option.value), ["off", "conservative", "medium", "high", "xhigh", "ultrahigh"])
    assert.equal(select.props.current, "off")
    assert.ok(select.props.options.find((option) => option.value === "off").title.includes("(current)"))
    assert.ok(select.props.options.every((option) => option.description.length > 0))

    select.props.onSelect({ value: "medium" })
    const confirmSwitch = shown.at(-1)
    assert.equal(confirmSwitch.kind, "confirm")
    // Nothing is saved before the first yes.
    assert.ok(!(await import("node:fs")).existsSync(join(state, "settings.env")))

    await confirmSwitch.props.onConfirm()
    assert.match(readFileSync(join(state, "settings.env"), "utf8"), /preset=medium/)
    const confirmRestart = shown.at(-1)
    assert.equal(confirmRestart.kind, "confirm")
    assert.match(confirmRestart.props.message, /one cache rewrite/)
    // The proxy keeps running with the old setting until the second yes.
    assert.equal(JSON.parse(readFileSync(join(state, "install.json"), "utf8")).pid, before.pid)

    await confirmRestart.props.onConfirm()
    assert.match(readFileSync(join(state, "proxy.yaml"), "utf8"), /preset: medium/)
    assert.notEqual(Number(readFileSync(join(state, "proxy.pid"), "utf8")), before.pid)
    assert.equal(toasts.at(-1).variant, "success")
    process.kill(Number(readFileSync(join(state, "proxy.pid"), "utf8")), "SIGTERM")
    await waitUntilUnhealthy(before.port)
  } finally {
    delete process.env.CONTEXT_GURU_BIN
  }
})

test("cancelling the first confirm saves nothing, and cancelling the restart saves but keeps the proxy", async () => {
  const directory = "/tmp/context-guru-tui-cancel"
  const state = await setup(directory)
  const before = JSON.parse(readFileSync(join(state, "install.json"), "utf8"))
  try {
    const { api, shown, toasts } = fakeApi(directory)
    await pickAndSwitch(api, directory, "strategy")
    const select = shown.at(-1)
    assert.deepEqual(select.props.options.map((option) => option.value), ["none", "auto", "1-ping", "2-ping", "1-hour-head"])
    assert.equal(select.props.current, "auto")

    select.props.onSelect({ value: "2-ping" })
    const first = shown.at(-1)
    assert.match(first.props.message, /spends your own credential/)
    first.props.onCancel()
    assert.equal(shown.at(-1).kind, "cleared")
    // Cancel is synchronous and starts no write, so the file is absent as soon as it returns.
    assert.ok(!existsSync(join(state, "settings.env")))

    select.props.onSelect({ value: "none" })
    const second = shown.at(-1)
    assert.ok(!second.props.message.includes("spends your own credential"))
    await second.props.onConfirm()
    shown.at(-1).props.onCancel()
    const settings = join(state, "settings.env")
    await waitFor(() => existsSync(settings) && /strategy=none/.test(readFileSync(settings, "utf8")), "settings.env to hold strategy=none", 30000)
    assert.equal(JSON.parse(readFileSync(join(state, "install.json"), "utf8")).pid, before.pid)
    assert.match(toasts.at(-1).message, /next OpenCode start/)
    process.kill(before.pid, "SIGTERM")
    await waitUntilUnhealthy(before.port)
  } finally {
    delete process.env.CONTEXT_GURU_BIN
  }
})

test("choosing the current value shows no confirm", async () => {
  const directory = "/tmp/context-guru-tui-same"
  await setup(directory).then(async (state) => {
    const record = JSON.parse(readFileSync(join(state, "install.json"), "utf8"))
    const { api, shown, toasts } = fakeApi(directory)
    await pickAndSwitch(api, directory, "preset")
    shown.at(-1).props.onSelect({ value: "off" })
    assert.equal(shown.at(-1).kind, "cleared")
    assert.match(toasts.at(-1).message, /already saved/)
    process.kill(record.pid, "SIGTERM")
    await waitUntilUnhealthy(record.port)
  })
  delete process.env.CONTEXT_GURU_BIN
})

test("with the script but no strategy table, the toast names the table, not the script", async () => {
  const directory = "/tmp/context-guru-tui-notable"
  const state = stateDirectory(directory)
  const hooks = await plugin.server(server(directory))
  // Nothing routed: the scripts exist, the table was never written.
  await hooks.config({ provider: { custom: { options: { baseURL: "https://example.test" } } } })
  const { api, shown, toasts } = fakeApi(directory)
  await pickAndSwitch(api, directory, "strategy")
  assert.equal(shown.length, 0)
  assert.match(toasts.at(-1).message, /strategy table is missing/)
  assert.ok(!/script found/.test(toasts.at(-1).message))
  const gone = fakeApi("/tmp/context-guru-tui-missing")
  await pickAndSwitch(gone.api, "/tmp/context-guru-tui-missing", "strategy")
  assert.match(gone.toasts.at(-1).message, /script found/)
})

test("without an installed script the picker shows a toast and no dialog", async () => {
  const { api, shown, toasts } = fakeApi("/tmp/context-guru-tui-missing")
  await pickAndSwitch(api, "/tmp/context-guru-tui-missing", "preset")
  assert.equal(shown.length, 0)
  assert.equal(toasts.at(-1).variant, "error")
})

test("the chat fallback still registers both pickers and runs the same script", async () => {
  const hooks = await plugin.server(server("/tmp/context-guru-tui-chat"))
  const config = { provider: { custom: { options: { baseURL: "https://example.test" } } } }
  await hooks.config(config)
  for (const name of ["context-guru-preset", "context-guru-strategy"]) {
    const template = config.command[name].template
    assert.match(template, new RegExp(`context-guru-${name.split("-").pop()}`))
    assert.match(template, /set NAME --restart/)
    assert.match(template, /Never restart without the yes/)
  }
})
