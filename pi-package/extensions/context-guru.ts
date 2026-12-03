// context-guru for Pi.
//
// Routing lives in Pi's models.json (written by scripts/pi_plugin.py after the user says yes), and the
// proxy runs as a user service. This extension sends no request of its own when Pi sends a request.
// It only:
//   0. checks the proxy once when a session starts (a localhost /healthz, in the background, never
//      awaited by Pi), restarts the service once if it does not answer, and warns once if it is still down.
//      The session's end stops its own check, the restart child included. While it restarts, routed
//      requests wait for it (at most 10 s), so the first one does not fail on a proxy that is starting;
//   1. tags each routed request with Pi's own session id (header x-context-guru-session), so the proxy
//      keeps one session across a compaction instead of splitting it in two;
//   2. stops Pi's own cache warming for routed models while the proxy's keep-alive is on, so the cache
//      is pinged by one owner, not two;
//   3. tells the proxy when a session ends or compacts (content-free: id, event, reason), so the
//      keep-alive stops pinging a cache no later request will read; sent after the fact, never awaited;
//   4. keeps Sign in with ChatGPT working on a routed `openai` model: Pi leaves out the request fields
//      ChatGPT tokens reject only when the baseUrl is api.openai.com, so the extension does it here;
//   5. adds the OpenCode plugin's commands: /context-guru install, -status, -preset, -strategy, -update and
//      -uninstall. Without an installed proxy, only /context-guru install is registered and runs.
import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

import type { ExtensionAPI, ExtensionCommandContext, ExtensionContext } from "@earendil-works/pi-coding-agent";

const STATE_DIR = join(process.env.XDG_STATE_HOME || join(homedir(), ".local", "state"), "context-guru-pi");
const PACKAGE_DIR = join(dirname(fileURLToPath(import.meta.url)), "..");
const SCRIPT = join(PACKAGE_DIR, "scripts", "pi_plugin.py");
/** The settings.json that Pi uses: $PI_CODING_AGENT_DIR/settings.json when that is set (#1289). */
export function settingsPath(env: Record<string, string | undefined> = process.env): string {
  return env.PI_CODING_AGENT_DIR ? join(env.PI_CODING_AGENT_DIR, "settings.json") : "~/.pi/agent/settings.json";
}

/** The package folder of the copy that runs in this Pi process. Two installed copies (two clones, or a
 *  worktree) both load; without this, Pi renames both commands and /context-guru disappears (#1154). */
export const LOADED = Symbol.for("rossoctl.context-guru.pi.loaded");
const SESSION_HEADER = "x-context-guru-session";
/** Names Pi to the proxy. Pi calls the model through a provider SDK, so the User-Agent is the SDK's. */
const CLIENT_HEADER = "x-context-guru-client";
const KIND_HEADER = "x-context-guru-request-kind";
const SESSION_ID = /^[A-Za-z0-9._:-]{1,128}$/;
const PRESETS = ["off", "conservative", "medium", "high", "xhigh", "ultrahigh"];
/** One line per preset, the Claude Code plugin's preset-picker text without its markdown. A test fails
 *  when the two drift apart. */
export const PRESET_TEXT: Record<string, string> = {
  off: "nothing runs, requests go through untouched",
  conservative: "trims obvious waste — the safe first step into \"carry less\"",
  medium: "conservative plus a cheap model that keeps only what looks relevant in recent tool output, and a summary " +
    "prepared in the background that is used only if you come back after the cache expired",
  high: "medium, but the summary of older turns is used as soon as the context window is nearly full",
  xhigh: "high plus a deep-adjudication sweep over turns whose cache has already gone cold — the deepest cut",
  ultrahigh: "Experimental. xhigh plus tool deferral: tools your own last sessions never used are sent as names only, " +
    "and the model loads one through search when it needs it. Opt-in. Turn it off for one session with " +
    "ENABLE_TOOL_SEARCH=false",
};
const SUBCOMMANDS = ["install", "status", "preset", "strategy", "update", "uninstall"] as const;
type Subcommand = (typeof SUBCOMMANDS)[number];
/** The commands that can do something now. Without an installed proxy (after an uninstall too), only
 *  install: as in the OpenCode plugin, the others have nothing to act on (#1290). An uninstall that could
 *  not restore models.json leaves the routing record, so uninstall stays until it can finish (#1581). */
export function subcommandsFor(install: Install | undefined, routingLeft = false): readonly Subcommand[] {
  if (install?.port) return SUBCOMMANDS;
  return routingLeft ? ["install", "uninstall"] : ["install"];
}
const NOT_INSTALLED = "context-guru is not installed for Pi. Run /context-guru install.";
/** The OpenCode plugin's command descriptions, so each harness explains a command in the same words. */
const DESCRIPTIONS: Record<Subcommand, string> = {
  install: "Repair the context-guru proxy and routing for Pi",
  status: "Show the context-guru proxy status, routing, and savings",
  preset: "Show the running context-guru preset and switch it",
  strategy: "Show the context-guru cache strategy and switch it",
  update: "Check for a newer context-guru-proxy binary",
  uninstall: "Stop the context-guru proxy and disable routing",
};
/** The install text when nothing is installed (OpenCode: "Turn context-guru on again in this project"). */
const INSTALL_FIRST = "Turn context-guru on for Pi";
/** The time limit of each /healthz check at session start (the user's choice). */
export const START_CHECK_TIMEOUT_MS = 5000;
/** The time limit of the /healthz check before a window joins the route. A message waits for it. */
export const JOIN_CHECK_TIMEOUT_MS = 1000;
/** The longest a routed request waits for a start-check restart that is running (#1149). */
export const FIRST_REQUEST_WAIT_MS = 10_000;

interface Install {
  preset?: string;
  restart_pending?: boolean;
  port?: number;
  base_urls?: Record<string, string>;
  cache_strategy?: string;
  /** Providers chained behind the endpoint models.json named before setup: {provider: proxy upstream}. */
  upstreams?: Record<string, string>;
}

/** The install record pi_plugin.py writes. A local file read; undefined when not installed. */
export function readInstall(dir: string = STATE_DIR): Install | undefined {
  try {
    const value = JSON.parse(readFileSync(join(dir, "install.json"), "utf8"));
    return value && typeof value === "object" ? (value as Install) : undefined;
  } catch {
    return undefined;
  }
}

/** True when this model's requests go to our proxy: its baseUrl is one of the URLs setup wrote. */
export function isRouted(install: Install | undefined, baseUrl: string | undefined): boolean {
  if (!install?.base_urls || !baseUrl) return false;
  const want = baseUrl.replace(/\/+$/, "");
  return Object.values(install.base_urls).some((url) => url.replace(/\/+$/, "") === want);
}

type RouteModel = { provider: string; id: string; baseUrl?: string };

/** After an uninstall, a Pi window opened while context-guru routed it still holds the proxy URL in memory:
 *  Pi reads models.json at start and on /model only. Every request then fails on a stopped proxy (#1341).
 *  When the session's model is our route and context-guru's install record is gone, read models.json again
 *  and switch the session to the same model at its real endpoint. Fail open: a removed context-guru must
 *  never break Pi. While the record exists, a down proxy is the start check's restart, not this. */
export async function recoverStaleRoute(deps: {
  model: RouteModel | undefined;
  installedAtStart: Install | undefined;
  installNow: Install | undefined;
  refresh: () => Promise<unknown>;
  find: (provider: string, id: string) => RouteModel | undefined;
  setModel: (model: RouteModel) => Promise<boolean>;
  notify: (text: string) => void;
}): Promise<"not-routed" | "still-installed" | "no-better-model" | "switched"> {
  const { model } = deps;
  if (!model || !isRouted(deps.installedAtStart, model.baseUrl)) return "not-routed";
  // Installed and still on this URL: a down proxy is the start check's restart. A record on another port (a
  // re-run moved it) does not count: the URL this window holds is dead.
  if (isRouted(deps.installNow, model.baseUrl)) return "still-installed";
  await deps.refresh();
  const fresh = deps.find(model.provider, model.id);
  if (!fresh || isRouted(deps.installedAtStart, fresh.baseUrl) || !(await deps.setModel(fresh))) return "no-better-model";
  const where = fresh.baseUrl ? fresh.baseUrl.split("//").pop()!.split("/")[0] : "the provider's own API";
  deps.notify(isRouted(deps.installNow, fresh.baseUrl)
    ? `context-guru moved to ${where}. This Pi window now uses it.`
    : `context-guru was removed. This Pi window now sends its ${model.provider} requests to ${where} directly.`);
  return "switched";
}

/** The other direction of recoverStaleRoute: a window open during an install still holds the direct URL, and
 *  its requests skip the proxy until /model or a restart. When models.json now routes the same model, switch
 *  the session to it: exactly what a restart would use. `checked` holds what was already read, so models.json
 *  is read once per change of record or model, not on each message. A proxy that does not answer is never
 *  joined, and is not remembered: the next message tries again. */
export async function joinRoute(deps: {
  model: RouteModel | undefined;
  installNow: Install | undefined;
  checked: Set<string>;
  refresh: () => Promise<unknown>;
  find: (provider: string, id: string) => RouteModel | undefined;
  answers: () => Promise<boolean>;
  setModel: (model: RouteModel) => Promise<boolean>;
  notify: (text: string) => void;
}): Promise<"not-installed" | "already-routed" | "checked" | "not-our-route" | "proxy-down" | "not-switched" | "switched"> {
  const { model, installNow } = deps;
  if (!model || !installNow?.base_urls) return "not-installed";
  if (isRouted(installNow, model.baseUrl)) return "already-routed";
  const key = JSON.stringify([installNow.base_urls, model.provider, model.id, model.baseUrl ?? ""]);
  if (deps.checked.has(key)) return "checked";
  await deps.refresh();
  const fresh = deps.find(model.provider, model.id);
  if (!fresh || !isRouted(installNow, fresh.baseUrl)) {
    deps.checked.add(key);
    return "not-our-route";
  }
  if (!(await deps.answers())) return "proxy-down";
  // Remembered before the switch: a setModel that fails must not be tried again on every message.
  deps.checked.add(key);
  if (!(await deps.setModel(fresh))) return "not-switched";
  deps.notify("context-guru is on. This Pi window now uses it.");
  return "switched";
}

/** True when a session start must check the proxy: context-guru is installed and at least one of these
 *  model URLs (the session's model, and every model Pi knows) goes to our proxy. */
export function needsStartCheck(install: Install | undefined, baseUrls: Array<string | undefined>): boolean {
  if (!install?.port) return false;
  return baseUrls.some((url) => isRouted(install, url));
}

/** One GET /healthz on localhost: true only on HTTP 200 within the time limit. No model call, no tokens.
 *  `stop` ends the check at once, so an open check does not keep a finished `pi -p` alive. */
export async function proxyAnswers(port: number, timeoutMs: number = START_CHECK_TIMEOUT_MS,
  fetcher: typeof fetch = fetch, stop?: AbortSignal): Promise<boolean> {
  const limit = AbortSignal.timeout(timeoutMs);
  try {
    const response = await fetcher(`http://127.0.0.1:${port}/healthz`,
      { signal: stop ? AbortSignal.any([limit, stop]) : limit });
    await response.arrayBuffer().catch(() => undefined);
    return response.status === 200;
  } catch {
    return false;
  }
}

/** The time limit of `pi_plugin.py restart` and `configure`: both can wait for the restart lock. */
export const RESTART_TIMEOUT_MS = 60_000;

/** The facts of a `restart` run. `pi.exec` resolves (it does not reject) when it stops a command at its
 * time limit or on abort, with `killed: true` (ExecResult in pi-coding-agent's dist/core/exec.d.ts).
 * Python printed nothing then, so the extension adds its own `killed` fact. */
export function restartFacts(result: { killed?: boolean; facts: Record<string, string> }): Record<string, string> {
  return result.killed ? { ...result.facts, killed: "true" } : result.facts;
}

/** Why the proxy is still down, from the facts `pi_plugin.py restart` printed (empty when it did not run).
 * `killed` is the extension's own fact: the restart ran past its time limit and was stopped. */
export function downReason(facts: Record<string, string>): string {
  if (facts.killed === "true") {
    return `the restart did not finish within ${RESTART_TIMEOUT_MS / 1000} seconds and was stopped`;
  }
  if (facts.result === "not_installed") return "context-guru has no install record, so nothing was restarted";
  if (facts.result === "busy") return "another context-guru command held the restart lock, so nothing was restarted";
  switch (facts.service) {
    case "restarted":
      return "one restart did not help";
    case "no_service":
      return "its service file is missing, so nothing was restarted. Run /context-guru install to install it again";
    case "not_owned":
      return "its service file was not written by context-guru, so context-guru did not restart it";
    case "unsupported":
      return "this platform has no user service for it, so nothing was restarted";
    case "failed":
      return "the restart command failed";
  }
  if (facts.result === "already_up") return "it answered the restart check, but not the check after it";
  return "the restart did not run";
}

/** The one warning when the proxy is still down. Names the reset command only when there is one. */
export function downNotice(port: number, facts: Record<string, string>, hatch?: string): string {
  return `context-guru: the proxy on port ${port} does not answer: ${downReason(facts)}. ` +
    "Requests routed through it will fail. Run /context-guru status." +
    (hatch ? ` If Pi cannot talk, run ${hatch} from a shell.` : "");
}

/** The session-start checks that are still running, by Pi session id. `session_shutdown` stops only the
 *  check of the session that ended: it aborts its open /healthz and its restart, and keeps it quiet. */
export class StartChecks {
  private running = new Map<string, AbortController>();

  begin(session: string): { signal: AbortSignal; active: () => boolean } {
    this.end(session); // a session that starts again (a reload) replaces its own earlier check
    const stop = new AbortController();
    this.running.set(session, stop);
    return { signal: stop.signal, active: () => !stop.signal.aborted };
  }

  end(session: string): void {
    this.running.get(session)?.abort();
    this.running.delete(session);
  }

  /** Forget a check that finished, without stopping anything. */
  done(session: string, signal: AbortSignal): void {
    if (this.running.get(session)?.signal === signal) this.running.delete(session);
  }
}

/** Holds routed requests while the session-start check restarts the proxy. Without it the first request
 *  goes out before the proxy listens, fails 3 times, and Pi's retries make a 1 s prompt take 30 s (#1149).
 *  Nothing is held while no restart runs, so a healthy proxy adds no wait. */
export class RestartGate {
  private held?: Promise<void>;

  hold(): () => void {
    let release!: () => void;
    const mine = new Promise<void>((resolve) => { release = resolve; });
    this.held = mine;
    return () => {
      release();
      if (this.held === mine) this.held = undefined;
    };
  }

  /** Ends when the restart ends, at the limit, or when `signal` aborts (the user pressed Esc). */
  async wait(limitMs: number, signal?: AbortSignal): Promise<void> {
    if (!this.held || signal?.aborted) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let onAbort: (() => void) | undefined;
    await Promise.race([
      this.held,
      new Promise<void>((resolve) => { timer = setTimeout(resolve, limitMs); }),
      new Promise<void>((resolve) => { onAbort = resolve; signal?.addEventListener("abort", resolve, { once: true }); }),
    ]);
    clearTimeout(timer);
    if (onAbort) signal?.removeEventListener("abort", onAbort);
  }
}

export interface StartCheck {
  port: number;
  /** The reset command to name when the restart does not report one. Undefined when it does not exist. */
  hatch?: string;
  answers: () => Promise<boolean>;
  /** Runs `pi_plugin.py restart` once; returns its facts. */
  restart: () => Promise<Record<string, string>>;
  /** False once the session has ended: a check for an ended session restarts and says nothing. */
  active: () => boolean;
  notify: (text: string) => void;
  /** Holds routed requests from the restart until the check after it; returns the release. */
  hold?: () => () => void;
}

/** The session-start check: one check, at most one restart, one more check, at most one notice. No loop. */
export async function checkAtStart(check: StartCheck): Promise<"up" | "restarted" | "down" | "ended"> {
  if (await check.answers()) return "up";
  if (!check.active()) return "ended";
  let facts: Record<string, string> = {};
  const release = check.hold?.();
  let answered: boolean;
  try {
    try {
      facts = await check.restart();
    } catch {
      // A failed restart is the same as a restart that did not help: check again, then warn.
    }
    answered = await check.answers();
  } finally {
    release?.();
  }
  if (answered) return "restarted";
  if (!check.active()) return "ended";
  check.notify(downNotice(check.port, facts, facts.reset_hatch || check.hatch));
  return "down";
}

// The fields Pi's openai-responses API leaves out for a Sign in with ChatGPT token (pi-ai 1.5.0,
// api/openai-responses.js `omitUnsupportedFields`). Pi decides that by `baseUrl === api.openai.com/v1`,
// which a routed model no longer has.
const CHATGPT_REJECTED = ["prompt_cache_retention", "prompt_cache_options", "max_output_tokens", "temperature"];

/** The payload without the fields a Sign in with ChatGPT token rejects, or undefined when it has none.
 *  A new object: the request Pi built stays as it was. */
export function forChatGPTSignIn(payload: unknown): Record<string, unknown> | undefined {
  if (!payload || typeof payload !== "object" || Array.isArray(payload)) return undefined;
  const body = payload as Record<string, unknown>;
  if (!CHATGPT_REJECTED.some((key) => key in body)) return undefined;
  const out = { ...body };
  for (const key of CHATGPT_REJECTED) delete out[key];
  return out;
}

export const CHAIN = "Chain (recommended): Pi -> context-guru -> the endpoint you use now";
export const REPLACE = "Replace: Pi -> context-guru -> the provider's public API";
export const KEEP = "Don't change anything";

/** The plan's `existing_base_url` ({provider: url} as JSON) in plain words: "anthropic: https://gw". */
export function conflictWords(json: string | undefined): string {
  try {
    const value = JSON.parse(json ?? "");
    if (value && typeof value === "object" && !Array.isArray(value)) {
      const words = Object.entries(value).map(([provider, url]) => `${provider}: ${String(url)}`);
      // "; " and not ", ": a URL can hold a comma.
      if (words.length) return words.join("; ");
    }
  } catch {
    // fall through: show the text as it came
  }
  return json ?? "unknown";
}

/** True when the ChatGPT sign-in field removal applies to a routed `openai` model. A chained `openai`
 *  went to another endpoint before setup, where Pi left those fields in, so it keeps them. */
export function stripsChatGPTFields(install: Install | undefined): boolean {
  return !install?.upstreams?.openai;
}

/** The consent text with the plan's strategy note, so a fallback to `none` is named before the yes. */
export function consentText(question: string, note: string | undefined): string {
  return note ? `${question} ${note}.` : question;
}

/** The question for a models.json that already sends a provider elsewhere, built from the plan's paired
 *  answers. The title is a short question (#1158); the consent text of each answer is shown in a confirm
 *  dialog after the pick. `answers` maps each option to its --on-conflict value; KEEP has none. Chain is
 *  offered only when the plan printed it (the proxy can reproduce that URL). */
export function conflictPrompt(f: Record<string, string>): {
  title: string; options: string[]; answers: Record<string, string>; consent: Record<string, string>;
} {
  const options: string[] = [];
  const answers: Record<string, string> = {};
  const consent: Record<string, string> = {};
  const parts = [`models.json already sends a provider somewhere else: ${conflictWords(f.existing_base_url)}.`];
  if (f.consent_question_chain) {
    options.push(CHAIN);
    answers[CHAIN] = "chain";
    consent.chain = consentText(f.consent_question_chain, f.cache_strategy_note);
  } else if (f.chain_refused) {
    parts.push(`Chain is not offered: context-guru cannot forward to that URL the way Pi does (${f.chain_refused}).`);
  }
  if (f.consent_question_replace) {
    options.push(REPLACE);
    answers[REPLACE] = "replace";
    consent.replace = consentText(f.consent_question_replace, f.cache_strategy_note);
  }
  options.push(KEEP);
  return { title: parts.join("\n\n"), options, answers, consent };
}

/** The message after a setup that routed Pi. `joined`: this window already switched to the route. */
export function setupDoneText(r: Record<string, string>, joined = false): string {
  return [
    `context-guru routes Pi's Anthropic and OpenAI models through port ${r.port}: ${r.routes}.`,
    `Preset ${r.preset}, cache strategy ${r.cache_strategy}. Dashboard: ${r.dashboard}`,
    ...(r.cache_strategy_note ? [`${r.cache_strategy_note}.`] : []),
    joined ? "This Pi window now uses context-guru."
      : "Re-select the model with /model (or restart Pi) so this session uses the new route.",
    `If Pi ever stops being able to talk, run: ${r.reset_hatch}`,
  ].join("\n");
}

/** The cache strategy names from the facts of `pi_plugin.py configure --list`. The proxy owns the table, so
 *  the names come from it. On a proxy that cannot list them, only `none` is offered, and `error` says why. */
export function strategyChoices(facts: Record<string, string>): { names: string[]; error?: string } {
  const names = (facts.strategies ?? "").split(",").filter(Boolean);
  return { names: names.length ? names : ["none"], error: facts.strategy_error || undefined };
}

/** The message after `uninstall`. A binary the person supplied stays, and the message names it (#1153). */
export function uninstallText(f: Record<string, string>): string {
  const text = `context-guru removed (models.json: ${f.models_restore}, service: ${f.service}). `;
  // pi_plugin.py keeps the routing record in this case, so the next uninstall can restore models.json.
  if (f.models_restore === "models_unreadable") {
    return text + "models.json was not restored: fix the file, then run /context-guru uninstall again.";
  }
  return text + (f.binary_kept ? `Kept your proxy binary ${f.binary_kept}. ` : "") + "Re-select the model with /model, or restart Pi.";
}

type Message = { text: string; level: "info" | "error" };

/** What a failed proxy start tells the user: the proxy is off, and what to run (#1146). */
function proxyOff(f: Record<string, string>): string {
  return `the proxy did not start and is off. Run /context-guru status.${f.log ? ` The log is ${f.log}.` : ""}`;
}

/** The result of `update --install`. A non-zero exit is never shown as a success (#1155). */
export function updateMessage(f: Record<string, string>, code: number): Message {
  if (f.result === "updated" && f.restart === "failed") {
    return { text: `context-guru updated to ${f.version}, but ${proxyOff(f)}`, level: "error" };
  }
  if (f.result === "updated" && code === 0) return { text: `context-guru updated to ${f.version}.`, level: "info" };
  return { text: ["context-guru update:", f.result ?? "error", f.version, f.reason, f.detail].filter(Boolean).join(" "),
    level: "error" };
}

/** The result of `configure --preset` or `--cache-strategy`. */
export function configureMessage(f: Record<string, string>, code: number, stderr: string): Message {
  if (f.result === "unchanged") {
    return { text: `Already set: preset ${f.preset}, cache strategy ${f.cache_strategy}. Nothing changed.`, level: "info" };
  }
  if (f.result === "configured" && code === 0) {
    return { text: `context-guru now runs preset ${f.preset}, cache strategy ${f.cache_strategy}.` +
      (f.probe ? ` Tool deferral probe: ${f.probe}.` : ""), level: "info" };
  }
  if (f.result === "not_applied") return { text: `context-guru: the new setting is saved, but ${proxyOff(f)}`, level: "error" };
  return { text: `context-guru: ${f.result ?? "error"} ${f.detail ?? stderr.trim()}`, level: "error" };
}

/** Parse the `key=value` lines pi_plugin.py prints. Later keys win. */
export function parseFacts(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const line of text.split("\n")) {
    const at = line.indexOf("=");
    if (at > 0) out[line.slice(0, at)] = line.slice(at + 1);
  }
  return out;
}

/** A preset pick-list option: the name, then what it does (#1156). */
export function presetLabel(name: string): string {
  return `${name}: ${PRESET_TEXT[name]}`;
}

/** The current preset or cache strategy, read fresh: another Pi session may have changed it. Undefined
 *  while a restart is pending (the last one failed), so choosing the same value restarts again. */
export function currentSetting(key: "preset" | "cache_strategy", dir: string = STATE_DIR): string | undefined {
  const fresh = readInstall(dir);
  return fresh?.restart_pending ? undefined : fresh?.[key];
}

export function presetFromLabel(label: string | undefined): string | undefined {
  return label?.split(":", 1)[0];
}

/** Why a chosen name is not applied: it is unknown, or it is the current setting (a restart would only
 *  cost a cache rewrite). Undefined when the change goes ahead. */
export function choiceProblem(kind: "preset" | "cache strategy", value: string, names: string[], current?: string):
  { text: string; level: "info" | "error" } | undefined {
  if (!names.includes(value)) {
    return { text: `Unknown ${kind} '${value}'. ${kind === "preset" ? "Presets" : "Cache strategies"}: ${names.join(", ")}`,
      level: "error" };
  }
  if (value === current) return { text: `Already set: ${kind} ${value}. Nothing changed.`, level: "info" };
  return undefined;
}

/** Split `/context-guru` arguments. A bare command (or only spaces) means `status`. */
export function parseArgs(args: string): { sub: string; value: string } {
  const [sub = "status", value = ""] = args.trim().split(/\s+/).filter(Boolean);
  return { sub, value };
}

/** Pi's shutdown reason as the proxy's SessionEnd kind. `reload` keeps the session, so it sends nothing. */
export function endKind(reason: string): string | undefined {
  return ({ quit: "prompt_input_exit", new: "clear", resume: "resume", fork: "other" } as Record<string, string>)[reason];
}

/** How long a compaction mark lasts. A summary that hangs, or ends with no event, must not mark the session
 *  for ever. */
export const COMPACTION_MARK_MS = 10 * 60 * 1000;

/** True when the session started a compaction less than COMPACTION_MARK_MS ago. An old entry is dropped. */
export function isCompacting(marks: Map<string, number>, session: string, now: number): boolean {
  const since = marks.get(session);
  if (since === undefined) return false;
  if (now - since < COMPACTION_MARK_MS) return true;
  marks.delete(session);
  return false;
}

export default function contextGuru(pi: ExtensionAPI) {
  const shared = globalThis as Record<symbol, unknown>;
  const owner = shared[LOADED];
  if (typeof owner === "string" && owner !== PACKAGE_DIR) {
    let warned = false;
    pi.on("session_start", (_event, ctx) => {
      if (warned) return;
      warned = true;
      const text = `context-guru: two copies of the Pi package are loaded, ${owner} and ${PACKAGE_DIR}. ` +
        `Only the first one runs. Remove the other one from "packages" in ${settingsPath()}.`;
      if (ctx.hasUI) ctx.ui.notify(text, "warning");
      else console.warn(text);
    });
    return;
  }
  shared[LOADED] = PACKAGE_DIR;
  let install = readInstall();
  // The last install record that routed Pi. An uninstall (in this window too) clears `install`, but this one
  // stays, so recoverStaleRoute still knows the proxy URL the session holds.
  let routedInstall = install?.base_urls ? install : undefined;
  const loadInstall = () => {
    install = readInstall();
    if (install?.base_urls) routedInstall = install;
  };

  const routed = (ctx: ExtensionContext) => isRouted(install, ctx.model?.baseUrl);
  /** Pi sessions whose own summary request is running (session_before_compact until session_compact(_failed)). */
  const compacting = new Map<string, number>();

  const signal = (ctx: ExtensionContext, event: string, kind: string) => {
    const port = install?.port;
    const session = ctx.sessionManager.getSessionId();
    if (!port || !routed(ctx) || !SESSION_ID.test(session)) return;
    // Fire and forget: a lost signal only means the keep-alive behaves as it would without signals.
    void fetch(`http://127.0.0.1:${port}/signal`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ session, event, kind }),
      signal: AbortSignal.timeout(1000),
    }).catch(() => undefined);
  };

  const run = async (args: string[], timeout = 180_000, signal?: AbortSignal) => {
    const result = await pi.exec("python3", [SCRIPT, ...args], { timeout, signal });
    return { ...result, facts: parseFacts(result.stdout) };
  };

  const checks = new StartChecks();
  const gate = new RestartGate();

  /** The strategy names the proxy offered at the last `strategy` command (for completion). */
  let strategyNames: string[] = [];

  pi.on("session_start", (_event, ctx) => {
    loadInstall();
    const port = install?.port;
    let urls: Array<string | undefined> = [ctx.model?.baseUrl];
    try {
      urls = urls.concat(ctx.modelRegistry.getAll().map((model) => model.baseUrl));
    } catch {
      // Without the registry, the session's own model decides.
    }
    if (!port || !needsStartCheck(install, urls)) return;
    // Read now: ctx throws once the session is replaced, and the notice may come seconds later.
    const hasUI = ctx.hasUI;
    const session = ctx.sessionManager.getSessionId();
    const hatch = join(STATE_DIR, "context-guru-reset");
    // The session's end aborts both the /healthz and the restart child, so a finished `pi -p` exits at once.
    const current = checks.begin(session);
    // Not awaited: Pi awaits session_start handlers, and this check must not delay the session.
    void checkAtStart({
      port,
      hatch: existsSync(hatch) ? hatch : undefined,
      answers: () => proxyAnswers(port, START_CHECK_TIMEOUT_MS, fetch, current.signal),
      // A restart can wait for another session's restart to finish (a lock in pi_plugin.py).
      restart: async () => restartFacts(await run(["restart"], RESTART_TIMEOUT_MS, current.signal)),
      active: current.active,
      hold: () => gate.hold(),
      notify: (text) => {
        try {
          // Print and JSON modes have no UI. stdout carries the answer there, so the warning goes to stderr.
          if (hasUI) ctx.ui.notify(text, "warning");
          else console.error(text);
        } catch {
          // The session was replaced; its successor runs its own check.
        }
      },
    }).catch(() => undefined).finally(() => checks.done(session, current.signal));
  });

  pi.on("before_provider_headers", (event, ctx) => {
    if (!routed(ctx)) return;
    event.headers[CLIENT_HEADER] = "pi";
    const session = ctx.sessionManager.getSessionId();
    if (SESSION_ID.test(session)) event.headers[SESSION_HEADER] = session;
    // Pi's own summary request runs between session_before_compact and session_compact(_failed), on the
    // same stream function as a turn (agent-session.js: compact(..., this.agent.streamFunction, ...),
    // @earendil-works/pi-coding-agent 1.6.0). The proxy reads this mark, not the prompt.
    if (isCompacting(compacting, session, Date.now())) event.headers[KIND_HEADER] = "compaction";
  });

  pi.on("session_before_compact", (_event, ctx) => {
    compacting.set(ctx.sessionManager.getSessionId(), Date.now());
  });
  pi.on("session_compact_failed", (_event, ctx) => {
    compacting.delete(ctx.sessionManager.getSessionId());
  });

  /** What joinRoute already read in this window, so models.json is not read again on each message. */
  const joinChecked = new Set<string>();
  const joinWindow = (ctx: ExtensionContext, now: Install | undefined,
    notify = (text: string) => (ctx.hasUI ? ctx.ui.notify(text, "info") : console.error(text))) => joinRoute({
    model: ctx.model, installNow: now, checked: joinChecked,
    refresh: () => ctx.modelRegistry.refresh(), find: (p, id) => ctx.modelRegistry.find(p, id),
    answers: () => (now?.port ? proxyAnswers(now.port, JOIN_CHECK_TIMEOUT_MS) : Promise.resolve(false)),
    setModel: (m) => pi.setModel(m as never), notify,
  });

  // #1341: on each prompt, a session that still uses our route after an uninstall moves to its real endpoint.
  // And a session that does not use the route after an install moves to it.
  const recover = async (ctx: ExtensionContext) => {
    try {
      // Read the record once per prompt, and keep a route it shows: a window can take the route after it
      // started (/model), and must still know that URL after an uninstall.
      const now = readInstall();
      // Only a record that routes this window's URL: a record on a new port must not hide the old one.
      if (now?.base_urls && isRouted(now, ctx.model?.baseUrl)) routedInstall = now;
      await recoverStaleRoute({
        model: ctx.model, installedAtStart: routedInstall, installNow: now,
        refresh: () => ctx.modelRegistry.refresh(), find: (p, id) => ctx.modelRegistry.find(p, id),
        setModel: (m) => pi.setModel(m as never),
        notify: (text) => (ctx.hasUI ? ctx.ui.notify(text, "info") : console.error(text)),
      });
      if ((await joinWindow(ctx, now)) === "switched") {
        // The window now takes the route, so routed(), the headers and the cache warming read this record.
        install = now;
        routedInstall = now;
      }
    } catch {
      // A failed recovery leaves the session as it was; /model or a restart still fixes it.
    }
  };
  pi.on("input", async (_event, ctx) => {
    await recover(ctx);
    return { action: "continue" as const };
  });
  pi.on("before_agent_start", async (_event, ctx) => {
    await recover(ctx);
    return undefined;
  });

  // Only a routed built-in `openai` Responses model with a stored ChatGPT login, and only for a request
  // to that same model. An API key (or any other provider) passes through unchanged.
  pi.on("before_provider_request", async (event, ctx) => {
    if (routed(ctx)) await gate.wait(FIRST_REQUEST_WAIT_MS, ctx.signal);
    const model = ctx.model;
    if (!model || model.provider !== "openai" || model.api !== "openai-responses" || !routed(ctx)) return undefined;
    if (!stripsChatGPTFields(install)) return undefined;
    const payload = event.payload as { model?: unknown } | undefined;
    if (payload?.model !== model.id || !ctx.modelRegistry.isUsingOAuth(model)) return undefined;
    return forChatGPTSignIn(payload);
  });

  pi.on("cache_warming_decision", (_event, ctx) => {
    if (routed(ctx) && install?.cache_strategy && install.cache_strategy !== "none") return { action: "stop" as const };
    return undefined;
  });

  pi.on("session_compact", (_event, ctx) => {
    compacting.delete(ctx.sessionManager.getSessionId());
    signal(ctx, "SessionStart", "compact");
  });

  pi.on("session_shutdown", (event, ctx) => {
    // A reload, /new, /resume or /fork loads every copy again, so the first copy to load claims it again.
    if (shared[LOADED] === PACKAGE_DIR) delete shared[LOADED];
    try {
      compacting.delete(ctx.sessionManager.getSessionId());
      checks.end(ctx.sessionManager.getSessionId());
    } catch {
      // No session id: nothing of ours to stop.
    }
    const kind = endKind(event.reason);
    if (kind) signal(ctx, "SessionEnd", kind);
  });

  const say = (ctx: ExtensionCommandContext, text: string, level: "info" | "warning" | "error" = "info") => {
    if (ctx.hasUI) ctx.ui.notify(text, level);
    else console.log(text);
  };

  const reloadModels = async (ctx: ExtensionCommandContext) => {
    loadInstall();
    try {
      await ctx.modelRegistry.refresh();
    } catch {
      // Pi also reloads models.json when /model opens and at the next start.
    }
  };

  const setup = async (ctx: ExtensionCommandContext) => {
    const plan = await run(["setup", "--plan"]);
    const f = plan.facts;
    const args = ["setup", "--i-consent-to-traffic-interception"];
    if (f.result === "needs_decision") {
      // One question with three answers. Print mode has no dialog, and no answer changes nothing.
      const hatch = f.reset_hatch ? ` If an earlier context-guru install wrote that URL, run ${f.reset_hatch} from a shell, then /context-guru install again.` : "";
      const prompt = conflictPrompt(f);
      if (!ctx.hasUI) {
        say(ctx, `context-guru install needs an interactive choice, so nothing changed. ${prompt.title}${hatch}`, "warning");
        return;
      }
      const choice = await ctx.ui.select(prompt.title, prompt.options);
      const answer = choice ? prompt.answers[choice] : undefined;
      if (!answer || !(await ctx.ui.confirm("Route Pi through context-guru?", prompt.consent[answer]))) {
        say(ctx, `Nothing changed.${hatch}`);
        return;
      }
      args.push("--on-conflict", answer);
    } else if (f.result !== "planned") {
      say(ctx, `context-guru install: ${f.reason ?? f.result ?? plan.stderr.trim()}${f.detail ? `: ${f.detail}` : ""}`, "error");
      return;
    } else {
      // Consent comes from a person. Print mode has no dialog, and no answer is a no.
      if (!ctx.hasUI) {
        say(ctx, `context-guru install needs an interactive yes. Question: ${f.consent_question}`, "warning");
        return;
      }
      const yes = await ctx.ui.confirm("Route Pi through context-guru?", consentText(f.consent_question, f.cache_strategy_note));
      if (!yes) {
        say(ctx, "Nothing changed.");
        return;
      }
    }
    const done = await run(args, 300_000);
    const r = done.facts;
    if (r.result !== "routed") {
      say(ctx, `context-guru install failed: ${r.reason ?? r.result ?? done.stderr.trim()}` +
        (r.log ? `. Log: ${r.log}` : "") + (r.routing_written === "false" ? ". Pi was not routed." : ""), "error");
      return;
    }
    await reloadModels(ctx);
    // Switch this window now, so the person does not have to re-select the model. setupDoneText says so.
    let joined = false;
    try {
      const result = await joinWindow(ctx, install, () => undefined);
      joined = result === "switched" || result === "already-routed";
      if (result === "switched") routedInstall = install;
    } catch {
      // The window stays direct; the done text asks for /model.
    }
    say(ctx, setupDoneText(r, joined));
  };

  const status = async (ctx: ExtensionCommandContext) => {
    const out = await run(["status"], 10_000);
    const f = out.facts;
    if (f.result === "not_installed") {
      say(ctx, NOT_INSTALLED);
      return;
    }
    say(ctx, [
      `proxy ${f.proxy_up === "true" ? "up" : "DOWN"} on port ${f.port} · routed ${f.routed}`,
      ...(f.routes ? [`routes: ${f.routes}`] : []),
      `this model routed: ${routed(ctx) ? "yes" : "no"} (${ctx.model?.provider ?? "no model"})`,
      `preset ${f.preset}${f.running_preset && f.running_preset !== f.preset ? ` (proxy runs ${f.running_preset})` : ""}` +
        ` · cache strategy ${f.cache_strategy} · requests ${f.requests ?? "?"}`,
      `dashboard: ${f.dashboard}`,
      ...(f.proxy_up === "true" && f.routed?.includes("false") ? ["A provider is not routed. Run /context-guru install to route it."] : []),
    ].join("\n"), f.result === "ok" ? "info" : "warning");
  };

  const pick = async (ctx: ExtensionCommandContext, title: string, options: string[], given: string) => {
    if (given) return options.includes(given) ? given : undefined;
    return ctx.hasUI ? ctx.ui.select(title, options) : undefined;
  };

  /** One yes for a command that writes or restarts. Print mode has no dialog, and no answer is a no. */
  const agree = async (ctx: ExtensionCommandContext, title: string, message: string) => {
    if (!ctx.hasUI) {
      say(ctx, `${title} needs an interactive yes, so nothing changed. ${message}`, "warning");
      return false;
    }
    if (await ctx.ui.confirm(title, message)) return true;
    say(ctx, "Nothing changed.");
    return false;
  };

  const configure = async (ctx: ExtensionCommandContext, flag: "--preset" | "--cache-strategy", value: string) => {
    if (!(await agree(ctx, "Restart the proxy?",
      "The new setting applies after a restart. A restart costs one cache rewrite in every open Pi session."))) return;
    // As for restart: configure can wait for a session-start restart that holds the lock.
    const out = await run(["configure", flag, value], RESTART_TIMEOUT_MS);
    loadInstall();
    const m = configureMessage(out.facts, out.code, out.stderr);
    say(ctx, m.text, m.level);
  };

  const offeredNow = () => subcommandsFor(readInstall(), existsSync(join(STATE_DIR, "routing.json")));
  pi.registerCommand("context-guru", {
    // Pi copies the description at load. It loads the extension again at each start, /new and /resume.
    description: install?.port ? `context-guru: ${SUBCOMMANDS.join(", ")}` : "Run /context-guru install to turn context-guru on for Pi",
    getArgumentCompletions: (prefix) => {
      const [sub, rest] = prefix.split(/\s+/, 2);
      // Read the record on each call, so an uninstall in any window changes the list at once.
      const now = readInstall();
      const offered = offeredNow();
      const describe = (s: Subcommand) => (s === "install" && !now?.port ? INSTALL_FIRST : DESCRIPTIONS[s]);
      if (rest === undefined) {
        return offered.filter((s) => s.startsWith(sub)).map((s) => ({ value: s, label: s, description: describe(s) }));
      }
      if (!offered.includes(sub as Subcommand)) return [];
      const values = sub === "preset" ? PRESETS : sub === "strategy" ? strategyNames : [];
      return values.filter((v) => v.startsWith(rest)).map((v) => ({ value: `${sub} ${v}`, label: v }));
    },
    handler: async (args, ctx) => {
      const { sub, value } = parseArgs(args);
      const offered = offeredNow();
      if ((SUBCOMMANDS as readonly string[]).includes(sub) && !offered.includes(sub as Subcommand)) {
        return say(ctx, NOT_INSTALLED);
      }
      switch (sub) {
        case "install":
          return setup(ctx);
        case "status":
          return status(ctx);
        case "preset": {
          if (!value && !ctx.hasUI) return say(ctx, `Presets: ${PRESETS.join(", ")}`);
          const name = value || presetFromLabel(await ctx.ui.select("Preset (each one includes the one above it)",
            PRESETS.map(presetLabel)));
          if (!name) return say(ctx, "Nothing changed.");
          const problem = choiceProblem("preset", name, PRESETS, currentSetting("preset"));
          if (problem) return say(ctx, problem.text, problem.level);
          return configure(ctx, "--preset", name);
        }
        case "strategy": {
          const listed = await run(["configure", "--list"], 30_000);
          if (listed.facts.result === "not_installed") return say(ctx, NOT_INSTALLED);
          const { names, error } = strategyChoices(listed.facts);
          strategyNames = names;
          if (error) say(ctx, `context-guru: only "none" can be set. ${error}`, "warning");
          if (value && !names.includes(value)) {
            return say(ctx, `context-guru: cache strategy ${value} cannot be set. ${error ?? `Offered: ${names.join(", ")}`}`, "error");
          }
          if (!value && !ctx.hasUI) return say(ctx, `Cache strategies: ${names.join(", ")}`);
          const name = await pick(ctx, "Cache strategy", names, value);
          if (!name) return say(ctx, "Nothing changed.");
          const problem = choiceProblem("cache strategy", name, names, currentSetting("cache_strategy"));
          if (problem) return say(ctx, problem.text, problem.level);
          return configure(ctx, "--cache-strategy", name);
        }
        case "update": {
          const check = (await run(["update", "--check"], 30_000)).facts;
          if (check.update_available !== "true") return say(ctx, `context-guru proxy ${check.installed_version ?? "?"} is current.`);
          if (!(await agree(ctx, "Update the proxy?",
            `Install ${check.latest_version} (now ${check.installed_version}) and restart the proxy?`))) return;
          const out = await run(["update", "--install"], 300_000);
          const m = updateMessage(out.facts, out.code);
          return say(ctx, m.text, m.level);
        }
        case "uninstall": {
          if (!(await agree(ctx, "Remove context-guru?",
            "Restore models.json, stop and remove the proxy service, and delete the binary that setup downloaded."))) return;
          const f = (await run(["uninstall"], 60_000)).facts;
          await reloadModels(ctx);
          return say(ctx, uninstallText(f));
        }
        default:
          return say(ctx, `Unknown subcommand ${sub}. Use one of: ${offered.join(", ")}`, "warning");
      }
    },
  });
}
