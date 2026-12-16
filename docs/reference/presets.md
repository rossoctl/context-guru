# Presets

A preset is a named, ordered pipeline. Set it once and every explicit field you add overrides it.

```sh
context-guru-proxy --preset conservative      # or PRESET=conservative, or preset: in YAML
```

Six presets are current. They form one ladder. Each step adds to the step below it.

## Which preset?

| Your workload | Preset |
|---|---|
| Nothing: passthrough, A/B baseline | `off` |
| **Start here.** No model calls. | **`conservative`** |
| Long sessions. Adds a summary for a cold return. | `medium` |
| Long sessions. Summary at 90% of the window, warm or cold. | `high` |
| Deepest cut. Adds the model sweep of old tool outputs. | `xhigh` |
| Deepest cut and tool deferral. Opt-in, experimental. | `ultrahigh` |

`conservative` is the default of the proxy binary and of new hosted accounts. The old default
name, `house`, runs the same pipeline. It is [obsolete](#obsolete-presets) as a name, and still works.

## What each one runs

| Preset | What it adds | Pipeline |
|---|---|---|
| `off` | Nothing. | *(empty)* |
| `conservative` | Lossless repack, dedup, command filters, `extract`. No model calls. | `format, dedup, toon, cmdfilter, searchfold, textclean, extract, toolfilter` |
| `medium` | `conservative` plus `extract_llm` plus `cache_aware_summarizer` (`cache_state: pre_expiry`). The summary stays in reserve. The proxy uses it only when the cache has expired. | `cache_aware_summarizer, format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract, toolfilter` |
| `high` | `medium`, with the summarizer at `cache_state: any`. The summary is made at 90% of the window and used on the next request. | same pipeline as `medium` |
| `xhigh` | `high` plus `extract_llm_sweep`. It asks the model at the keep-alive ping which old tool outputs are spent. It removes content only on a cold request. | `cache_aware_summarizer, format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract_llm_sweep, extract, toolfilter` |
| `ultrahigh` | `xhigh` plus tool deferral (`toolfilter` with `defer: auto`). **Opt-in. Experimental.** The [effort experiment](../how-to/effort-offer.md#the-effort-experiment) is a second opt-in on top of it (`effort_experiment.enabled: true`). | same pipeline as `xhigh` |

- `medium` and `high` differ in the settings of `cache_aware_summarizer`, not in the pipeline.
- `xhigh` and `ultrahigh` differ in the setting `defer: auto` of `toolfilter`, not in the pipeline.
- **No preset turns the [effort offer](../how-to/effort-offer.md) on by itself.** The setting `effort_experiment.enabled: true` turns it on, and only with `preset: ultrahigh`. In every other preset the flag does nothing.
- `medium`, `high`, `xhigh` and `ultrahigh` call a model. The component gates limit the spend.
- Full detail for each tier, with the exact rules, is in [Exact pipelines, verbatim](#exact-pipelines-verbatim).

## Context Guru's own skills

Context Guru ships its own Claude Code skills, the `cg-skills` plugin. Each one costs tokens: a line
in the skills listing of every request, and its whole text for every request after the model loads it.

- **Only `ultrahigh` shows them to the model.** In `conservative`, `medium`, `high` and `xhigh`
  the proxy takes their lines out of the skills listing, so they cost nothing and the model never loads them.
- **`off` makes no edit.** It forwards every request untouched, so the proxy removes nothing and counts
  nothing. If the plugin is installed, its lines reach the model. Install it only when you use `ultrahigh`.
- **A cg-skill is a listed name that starts with `cg-skills:`.** The proxy reads the name only, never
  a description or a skill text. Every other skill stays.
- **In `ultrahigh` the skills are a cost.** The proxy counts their listing lines and loaded texts on each
  request and writes the sizes to its log line. The accountant does not price them yet: a later change
  does that. Until then the reported savings do not include this cost. The proxy prices nothing.
- **Change it with `cg_skills` in the configuration.** `auto` is the default: keep them when tool
  deferral is on (`ultrahigh`), else remove them. `keep` keeps them in every preset. `remove` removes them in
  `ultrahigh` too.
- **A change of preset in a running session breaks the prompt cache once**, because the listing is part of
  the cached prompt. A skill text that is already in the history stays: the proxy never edits history.
- **Only the chat wire (Claude Code).** On the Responses wire nothing is removed.

Order is deliberate. The proxy repacks lossless first, then runs the cheap structural
offloaders, then anything that costs a model call. The `house` family (`house`, `housellm`,
`conservative` and up) keeps the operator's order: `dedup` and `cmdfilter` run ahead of the
lossless pair, and `toolfilter` runs last. That costs per-component attribution
in `/stats`, never content. See [`config/config.go`](../design.md#config-registry).

## Obsolete presets

!!! warning "Obsolete (#1345)"
    These 5 presets are **obsolete**: `safe`, `summarize`, `summarizer1509`, `house`,
    `housellm`. Do not pick one for a new setup. Use one of the six current presets above.

    They still load and run as before. The proxy keeps them so that old configs work and
    so that published benchmark numbers stay reproducible. A later release may remove them.

| Preset | Use a current preset instead |
|---|---|
| `house` | `conservative` (same pipeline). `house` was the binary default before `conservative`. |
| `housellm` | `xhigh` (adds the summarizer to it) or `medium`. |
| `safe` | `conservative` (no model calls). |
| `summarize`, `summarizer1509` | None. These stay by name for baselines and A/B runs. |

| Preset | Pipeline |
|---|---|
| `safe` | `format, textclean, searchfold` |
| `summarize` | `summarize` |
| `summarizer1509` | `summarize` |
| `house` | `format, dedup, toon, cmdfilter, searchfold, textclean, extract, toolfilter` |
| `housellm` | `format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract_llm_sweep, extract, toolfilter` |

`house` and `housellm` are the old **service** configs. Neither is a recommendation.

## Retired presets

!!! warning "Retired"
    These 10 presets no longer exist: `cache`, `balanced`, `aggressive`, `coding`, `mcp`, `agent`,
    `general`, `agentdiet`, `codesmart`, `codesafe`. Nine of them named a component that deletes
    by a heuristic (age, size or a guess about the future). `cache` named `cachesplit` alone, which
    was removed because it did nothing on current Claude Code (#567).

    A config that names one **still loads**. The proxy logs a warning and runs no preset
    components. An explicit `pipeline:` in the same document still runs as written. Nothing is
    sent differently to the provider: the request goes through as the client sent it.

- **To keep the old behavior:** pin release `v0.7.10` or older. The published `codesmart` and
  `codesafe` SWE-bench numbers are reproducible only there.
- **To keep part of it on a new release:** pick a current preset, or write the components
  in a `pipeline:` by hand. The components themselves stay. See
  [Offload reducers](../components/offload-reducers.md).
- **What they named:** `cache` (`cachesplit`), `balanced` (`failed_run`, `linecap`), `aggressive` (`failed_run`,
  `smartcrush`, `linecap`), `coding` (`linecap`), `mcp` (`smartcrush`), `agent` (`failed_run`,
  `mask`), `general` (`failed_run`, `mask`, `collapse`, `linecap`), `agentdiet` (`agentdiet`),
  `codesmart` (`failed_run`, `linecap`) and `codesafe` (`failed_run`, `collapse`, `linecap`).

## Notes on the obsolete presets

These notes describe how the obsolete presets behave. They stay so that old configs make sense.

**`summarize`** must run alone. It restructures the whole transcript, so no other component's
in-place edits can share the request with it.

<details markdown="1">
<summary>Troubleshooting</summary>

**The proxy exits with `components: unknown component "skeleton"`.** You are naming
`skeleton` in a pipeline built without the `cg_skeleton` tag — it is the only cgo component
and `make build` does not pass the tag, so it is not registered. No preset names it. Either drop
`skeleton` from your pipeline or build with
`CGO_ENABLED=1 go build -tags cg_skeleton ./cmd/context-guru-proxy`.

**`skeleton` is loaded but never fires.** It is inert on unfenced file reads, unknown
languages, and whenever the skeleton would not be smaller than the body.

**`extract_llm` makes no calls.** Three normal reasons: no cheap model is configured
(`CHEAP_MODEL*`), so it silently no-ops and the deterministic `extract` beside it does the
cheap pass; the request is below its `min_tokens` / `trigger.min_request_tokens` floor; or
you are on a prompt-caching backend, where it declines unless
`allow_on_caching_backend: true` because it measured net-negative there. None of these is an
error, and none of them announces itself.

**`cmdfilter` never fires.** It is only enabled when at least one filter is loaded, and it
only acts when the output's selector matches one. It ships 26 filters covering test runners,
build tools, package managers, IaC plans and verbose network clients — check
`cmdfilter_selector_misses` in `/stats` to see which shapes went unclaimed, and
[write a filter](../components/dsl.md#write-a-custom-filter) for them.

**`summarize` produced nothing.** It needs a model; with none configured it no-ops.

**A preset spent money I did not expect.** `medium`, `high`, `xhigh`, `ultrahigh` and
`housellm` (via `extract_llm`), the summarizers, and `summarize` call a model. Every call is gated by a `trigger`,
throttled per session, and a prior compaction is replayed byte for byte on later turns, so
they do not fire every turn. Choose the model with `model.source`: `incoming` reuses the
request's own model and key, `config` uses a dedicated cheap model from `CHEAP_MODEL*`. See
[LLM components](../design.md#llm-components).

**I want breakpoint placement (`cacheinject`).** It is in no preset and must be opted into
explicitly. See the [`cacheinject` page](../components/caching.md#cacheinject).

</details>

Presets are only defaults: an explicit `pipeline:` or `components:` block always wins, so
start from the closest preset and tune. Full expansions live in
[`config/config.go`](../design.md#config-registry); per-component behaviour is in
[Components](../components.md).

## Exact pipelines, verbatim

Pipelines below are taken exactly from the `presets` map in `config/config.go`. Rows for the 6 obsolete presets are marked in the [list above](#obsolete-presets).

| Preset | Ordered pipeline | When to use |
|---|---|---|
| `house` | `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract` → `toolfilter` | **Obsolete name** of the old default. It is now an alias of `conservative`, which is the default for the standalone proxy and for every hosted tenant that has not chosen otherwise. Deterministic all the way through: no model call, so it adds no upstream spend and no latency to anyone else's agent on a shared box. `toolfilter` carries an empty removal list until an account names something. The order is the operator's, not this file's lossless-first rule — see the note below the table. |
| `housellm` | `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract_llm` → `extract_llm_sweep` → `extract` → `toolfilter` | `house` plus **both** compaction-model passes, applied per account on request. `extract_llm` works the uncached tail on any turn; `extract_llm_sweep` asks the request's own model **at the keep-alive ping**, in place of the ping, which old tool outputs are spent. It holds the answer and **removes content only on a cold request** (or, after a changed prefix, only after the change point). Each removal leaves a `<<cg:HASH>>` marker, and `expand` gives the original back. With no keep-alive there is no question. The bounds that apply: the sweep asks about at most 12 outputs per question, `extract_llm`'s `llm_max_per_request: 8` with its economic gate, and a 3,000-token request trigger. |
| `conservative` | `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract` → `toolfilter` | The default, and the Claude Code plugin picker's tier 1. `house` is its obsolete alias. Deterministic, no model calls. |
| `medium` | `cache_aware_summarizer` → `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract_llm` → `extract` → `toolfilter` | The picker's tier 2: `conservative` plus `extract_llm` (`housellm` minus its cold-cache sweep), plus [`cache_aware_summarizer`](../components/advanced-offload.md#two-ways-to-use-cache_state) with `cache_state: pre_expiry`. The summary is prepared in the background, in place of one keep-alive ping, and kept in reserve. It is used only when the user comes back after the cache expired, so the history never changes while the user works. Spends on its own, gated by `extract_llm`'s economic gate and 3,000-token trigger, and by the summarizer's 90%-of-window trigger. Needs keep-alive to prepare a summary; with cache strategy `none` the summarizer almost never acts. |
| `high` | `cache_aware_summarizer` → `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract_llm` → `extract` → `toolfilter` | The picker's tier 3: `medium` with `cache_aware_summarizer` at its default `cache_state: any`. The summary is made at 90% of the window and used on the next request, warm or cold. `summarize` is no longer in any picker tier; it stays available by name (see [Two ways to use `cache_state`](../components/advanced-offload.md#two-ways-to-use-cache_state) for when it is the better choice). |
| `xhigh` | `cache_aware_summarizer` → `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract_llm` → `extract_llm_sweep` → `extract` → `toolfilter` | The picker's tier 4, and the deepest cut it offers: `high` plus `extract_llm_sweep` (it asks at the keep-alive ping and removes content only on a cold request), i.e. `housellm` plus [`cache_aware_summarizer`](../components/advanced-offload.md#two-ways-to-use-cache_state) at its default trigger (`min_request_frac: 0.9`, `cache_state: any`). The summarizer sends the conversation itself plus one appended instruction, so its call reads the provider's cached prefix instead of paying full price. On Anthropic traffic it depends on #402, #406, #413 and #431. |
| `ultrahigh` | `cache_aware_summarizer` → `format` → `dedup` → `toon` → `cmdfilter` → `searchfold` → `textclean` → `extract_llm` → `extract_llm_sweep` → `extract` → `toolfilter` | **Experimental** (see the README's "Experimental: ultrahigh"). The picker's tier 5, **opt-in only**: `xhigh` plus **tool deferral** (`toolfilter` with `defer: auto`, #485). A tool that the user's last 3 sessions declared and never used, that this project did not use in its last 10 sessions, and that weighs at least 200 tokens (counted with the proxy's own o200k tokenizer, about 340 Claude tokens) is deferred. An MCP server is one unit: all its tools are deferred together when no tool of it was used, and the 200-token minimum applies to the server's total. The set is decided once per conversation thread and never changes within it. Without 3 sessions of history it defers nothing. **On Claude models** the tool is sent with `defer_loading: true` and is never removed; the model sees its name in a short list and loads it through the API's search tool (`tool_search_tool_bm25`). **When the request has Claude Code's own `ToolSearch`** (#898), the proxy adds no `tool_search_tool_bm25`: the model loads through `ToolSearch`, and the proxy adds `tool_reference` blocks for its own deferred tools to a `select:Name1,Name2` result, on the next request. Any other query passes through. A non-`select:` query passes through untouched and disables nothing. An unknown `ToolSearch` description, or a call to a deferred tool whose own result is a "not loaded", "no such tool" or "does not exist" error, disables the mode for that description (24 h): nothing is deferred. See [the search matrix](../tool-search-matrix.md). A thread that started with the server-side search keeps it. This needs a provider check: picking the preset in the preset picker starts it, and the first session after that is not deferred. **On GPT, GLM and Kimi** (#825), which ignore `defer_loading`, the tool is removed from `tools` and listed by name; the model loads it through Context Guru's own search tool, `context_guru_tools`, which adds it back for the rest of the thread. No provider check runs there, so the first request of a thread can already defer. Off with `toolfilter: {defer: off}`, or in Claude Code with `ENABLE_TOOL_SEARCH=false`. Two account lists change the rule: `keep` (never defer these) and `always_defer` (#878: defer these in every new thread, without the history rule and the project veto; empty by default). The keep list wins over `always_defer`, and a tool on `always_defer` still stays loaded when the thread uses it, when `tool_choice` forces it, when it is a core tool, or when it weighs under 200 tokens. Each list takes a tool name, or `mcp__<server>` for a whole server. The per-thread record is kept on disk in every setup (the session-state table with `--dashboard`, else `context-guru-tooldefer.db` next to the dashboard database path), so a restart never moves a tool; with no durable place, it defers nothing. A Responses request that declares its own `tool_search` (Codex) keeps it, and nothing is deferred on it (#876). |
| `off` | *(empty)* | Passthrough — no components. The baseline / A-B control, and what the [Claude Code plugin](../how-to/install-plugin.md) installs by default; the plugin's actual default saving mechanism is the `auto` cache strategy (keep-alive), not a pipeline component. |
| `safe` | `format` → `textclean` → `searchfold` | Lossless only: repack JSON compactly and split the volatile system tail so the shared prefix stays cacheable. Zero risk of dropping content. |
| `summarize` | `summarize` | Long trajectories where the transcript itself is the cost. **Runs alone** — it restructures the whole transcript (changes the message count), so no other component's in-place edits race the rebuild. |
| `summarizer1509` | `summarize` | The same component configured as a **cache-unaware, no-reuse** summarizer — `cache_state: any`, `resummarize_tokens: 0`, `keep_first: 2` — i.e. the reference shape the llm-d compaction work calls [P0], and the control arm the cache-aware trigger is measured against. Also the right starting point on a backend whose prompt-cache lifetime this repo cannot derive. **Runs alone**, for the same reason as `summarize`. |

!!! info "The lossless trio and `toon`'s retirement (August 2026)"
    `format` → `textclean` → `searchfold` leads every preset that does deterministic work.
    All three verify-then-adopt — `format` re-parses, `textclean` compares informative lines,
    `searchfold` checks its own inverse byte-for-byte — so there is no risk argument for omitting
    one, and running them first makes every downstream token count honest.

    [`toon`](../components/reformat.md#toon) is retired from every preset. Production: 0 acts in 5,752
    requests, `not_uniform_object_array` 234,437, and 0 convertible candidates in 11.67M measured
    tokens — at 1.53 ms and one `TextTokens` call per tool message. The component and its tests
    stay, so tabular traffic can enable it by hand.

!!! warning "`house` / `housellm` depart from two rules above, on purpose"
    Both are the operator's ordering, and the two deviations are recorded here so nobody
    "corrects" them by reading the section above:

    **The lossless trio does not lead.** `dedup` and `cmdfilter` run before `searchfold` and
    `textclean`, so two offloaders have already edited the messages by the time the folds count
    theirs. The consequence is confined to **attribution** — the per-component split in `/stats`
    is less honest than it was in the old presets. Totals are unaffected, and nothing can lose content: all
    three folds verify-then-adopt whatever order they run in.

    **`toon` runs**, against its own retirement measurement (0 acts in 5,752 requests, 0
    convertible candidates in 11.67M tokens). It is a `Reformat`, so the cost is latency and
    never content: 1.53 ms and one `TextTokens` call per tool message. If tabular traffic ever
    arrives, it is already in the path.

    **`linecap` is absent.** Its **20.3%** is GROSS reach — the share of shipped tokens its
    rules touch — not what adding it to this pipeline buys. Measured incrementally on the same
    1,795-request corpus, `house` against `house`+`linecap`: **+152,615 tokens, +0.797 pp**,
    which is 14.5% of what was reachable once the other offloaders had taken their share. Worth
    adding; not the headline the gross number implies.

!!! tip "Order matters"
    Components run in pipeline order: lossless repack first, then offloads
    (old-then-large).

!!! info "`cacheinject` is in no preset"
    Breakpoint *placement* ([`cacheinject`](../components/caching.md#cacheinject)) is in **no**
    preset, because it has never been shown to help. Add it by hand if you want to run the
    placement study.

!!! warning "`extract_llm` is off by default on prompt-caching backends"
    `extract_llm` is the only component that spends money to save money, and on a
    prompt-caching backend it was measured **~8× underwater**: a token removed from a cached
    region saves the cache-read rate (`$0.30/MTok`), not the fresh-input rate (`$3/MTok`), so
    break-even is **~40,300 tokens per output** at the measured compression ratio and amortization — far above a
    typical tool output (the largest in one capture was 2,053).

    Since #28 the component **declines to run at all on caching backends** unless
    `allow_on_caching_backend: true` is set. This is enforced in code rather than documented as
    advice, because every caching workload measured came out net-negative even with the
    [economic gate](../components/extract_llm.md#economics) working correctly. So `medium` and
    `housellm` still list `extract_llm`, but on caching traffic it makes **zero calls**
    and costs nothing; the deterministic passes do the work.

    On **non-caching** traffic it runs, and the gate decides per call — a strict improvement
    over the old behavior in every arm measured (waste cut 68% while saving more tokens on one
    capture; 26 calls reduced to 1 on another). Even there the honest result on those captures
    is break-even rather than profit: it earns its place when outputs are genuinely large.
    See [the component's measured tables](../components/extract_llm.md#measured-with-the-gate-on-replay-of-real-captures-awsclaude-haiku-4-5).


Every component's config lives in [Components](../components.md).
