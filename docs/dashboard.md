# Dashboard

context-guru ships a **persistent observability dashboard**: an embedded single-page UI
plus a JSON/SSE API, backed by a durable per-request store. It exists to answer one
question honestly — **what value is context-guru providing?** — including when the
answer is "less than you hoped".

```sh
context-guru-proxy --preset conservative --dashboard
# open http://localhost:4000/dashboard/
```

`/dashboard/` opens the **Overview**. The older links `/dashboard/#home` and `/dashboard/#cache` open
Overview and Cache strategy, and `/dashboard/home.html` redirects to the dashboard.

The dashboard uses the words *preset* and *cache strategy*. The older names, compaction and keep-alive, mean the same things.

It is **off by default**. Turning it on adds `/dashboard/` and `/api/*`; every existing
route, including [`/stats`](reference/reference.md), is byte-for-byte unchanged.

!!! info "No CDN, no build step, no network"
    The whole UI is a handful of static files (`index.html`, `style.css`, `app.js`, one file
    per tab under `tabs/`, `charts.js`, `tools.js`, `kvcache.js`, `campaigns.js` and one
    bundled font) embedded in the binary with `go:embed`. They are plain scripts that
    `index.html` loads in order, with no bundler. Charts are hand-drawn SVG — no chart library, no framework.
    The page fetches nothing off-origin, so it works in a VPC or fully air-gapped.

!!! tip "New to the dashboard?"
    [The dashboard, tab by tab](how-to/dashboard-guide.md) walks through every tab with a
    screenshot and a plain-words explanation. This page is the reference.

## What you'll see

- **Overview** — "What context-guru saved": one **total** in dollars, out of what the traffic would
  have cost without context-guru, with the percent saved and the input tokens removed. Below it, one
  card each for the **Cache** (with automatic vs manual pings, tokens read instead of rewritten,
  waiting time saved and cache writes prevented), the **Preset** and the **Tools and skills filter**.
  Each card shows its money and tokens out of the same whole, with a percent. An "i" explains the
  total and the waiting-time estimate. Below: "Tools and
  skills to remove" (a ranked list, with `/context-guru:remove-mcp-and-skills` and
  `/context-guru:insights tools`), "About the other tabs", and one closed "Detailed diagnostics"
  section with five plots (net saving over time; money saved and added, where an outlined bar is an
  upper bound; tokens removed; where input tokens went, as 100% columns of cache read, cache write
  and fresh; time added per request and requests with cache misses) and a live requests table.
  Every plot shows exact figures on hover.
  On a Claude subscription the Overview shows every saving in **tokens**, not dollars, with an
  estimate of the 5-hour limit share below the total. See
  [On a subscription, the Overview shows tokens](#on-a-subscription-the-overview-shows-tokens).
- **Savings** — Cache strategy (also called keep-alive), Inventory (the [tool inventory](#tool-inventory-panel)), Cleanup (what to remove, with one command) and Usage over time.
- **Traffic** — Sessions (newest or costliest first; six columns, more with a checkbox) and
  Requests, including a git-style diff of exactly what was rewritten on the wire. On a Claude
  subscription the Sessions tab shows tokens, not dollars. See
  [On a subscription, the Sessions tab shows tokens](#on-a-subscription-the-sessions-tab-shows-tokens).
- **Admin** — Config, Cache strategies, Tenants, Setup, Settings, Archive and Feedback
  (some of these appear only in a [hosted service](hosted.md)).
- **Advanced** — Preset steps (per-component economics), [Cache detail](#kv-cache-panel) (the KV-cache view),
  and Strategy campaigns (per-account cache strategies).

Every tab starts with a title and one line saying what it shows. Dark mode, small
viewports, and empty states (a blank dashboard explains *why* each panel is blank) are
all handled.

## Honest-metrics rules

The dashboard follows a few rules that are the difference between a dashboard and a
marketing surface:

1. **Every ratio names its denominator.** "Saved" is ambiguous on its own — gross
   (re-sent history counted every turn) and unique (content that genuinely never
   reached the provider) are shown separately, never blended into one number.
2. **The cost of our own safety mechanisms sits beside their benefit**, as a number —
   not a promise in prose.
3. **A component that ran and did nothing is distinguishable from a component that
   never ran at all.** Only components actually in your pipeline appear in the table.
4. **Cache misses are attributed**, and a cold start is not treated as a failure.
5. **"Why didn't you compact this?" is a first-class answer**, not an absence of data.

## Access

| Surface | Who can see it |
|---|---|
| Aggregates, series, per-component and per-session rollups | anyone who can reach the port |
| Per-request **content** (the diff view) and prompt text | loopback, or an explicit trusted CIDR |
| Effective **configuration** | loopback, or a trusted CIDR |

Aggregates are open on purpose — a proxy bound to `0.0.0.0` should still show its own
numbers. Content and prompt text are gated because a transcript can carry a user's
source code. There is no "disable observability in production" switch, for a tool
whose value *is* observability.

Running as a [hosted service](hosted.md) adds a sign-in gate and a few tenant-scoped
tabs (Setup, Settings, Archive, and — for a manager — Tenants), on top of the same UI.

## Storage & retention

SQLite (pure Go, no C toolchain), in WAL mode. Retention is bounded by both **age**
(`--dashboard-retention`) and **size** (`--dashboard-max-bytes`), so a burst can't
blow past the limit and a quiet week can't erase itself. `--dashboard-db :memory:`
runs with no persistence at all.

## Money unit

Every `*_usd` field is in the row's `currency`: the unit of the price that costed it. That is USD,
unless the price file names another unit (Bob's says `currency: Bobcoins`). The field names stay
`*_usd`. Every money reply (`/api/stats`, `/api/series`, `/api/sessions`, `/api/requests`,
`/api/cachestate`, and the Components, Keep-alive, Tools, KV-cache, Insights, spend and adapt
replies; the list is `currencyRoutes` in `dash/currency.go`) also says `currency`: the one unit of the priced
rows in its filter, `USD` when there are none, or `mixed` when there is more than one. The UI then
shows costs in that unit, with a coins icon on the tiles. For `mixed` it shows no money figure and
says why.

## Savings source

Every saving the dashboard stores comes from the accountant library
([rossoctl/accountant](https://github.com/rossoctl/accountant)). It needs `--dashboard`: the
library's result is attached to the recorded event, so without a recorder nothing runs. The proxy
itself books no saving: `Event.Price` stores the cost, the provider's own cache saving and the
accounting fields, and nothing else.

What the library prices:

- **Components.** Each component's saved dollars, net of the cache break it caused, and the baseline
  cost. The component figures sum to baseline minus cost. Each row also stores the library's split:
  `saved_first_usd` (saved tokens priced at the write or input tier: content the provider had not
  cached), `saved_replay_usd` (at the read tier: content in the cached prefix), and the costs, which
  are `saved_usd` minus both. `priced_by` is `accountant`. On a request the library could not price (a
  fallback) it is `none`: the row books no saving, and the read views do not value it.
- **The envelope.** The proxy changes `tools` and `system` in six places (toolschema, toolfilter,
  headttl, the tail mark, expand and adjudicate). It reports each change to the library
  from a diff of the two bodies. An injected tool declaration (expand, adjudicate) is a cost on a
  row of its own.
- **Keep-alive.** `keepalive_saved_usd` is the library's rescue. The proxy passes each ping's usage,
  and the library derives the extent the ping read from it. A prefix that another thread of the
  session kept warm inside the TTL is not credited (`EntryFacts.SharedWarm`, accountant R54).
  When the override applies, the request stores `requests.acc_priced = 1` (sent as `acc_priced`). The
  keep-alive views trust the stored `keepalive_saved_usd` of such a request as the library's own
  decision, with no ping probe and with no component row needed, so a keep-alive-only setup keeps its
  rescue. A row with `acc_priced = 0` (older rows, and requests the library could not price) keeps the
  read-side reachability test. The entry TTL given to the library follows the billed tier: if the
  request asked for 1h and the response billed 5m, the library judges the next gap against 5 minutes.
- **Tool-filter credit.** A request whose `toolfilter` row is `priced_by = accountant` adds no dollars
  to the measured filter credit (the net saving has them). The exception is a request whose figure was held out
  (`estimate_held = 1`): the net saving has nothing for it, so the measured credit keeps its dollars. It still counts in the request count, the
  tokens not sent and the first date, so the Realized block and the item list stay.
- **Head TTL.** The 1h premium and the rescue it earns are on the `headttl` row.
- **A break nobody owns.** A break that a change left behind when it ended is counted on the
  `ended_change` row. A break the client body has too (a client edit, an expiry) is not counted.
- **The interaction.** On a rescued request, a ping kept the cache warm and an operation also
  changed the body. Some tokens the client body would have written cold were read instead. No
  single operation or ping owns them (accountant design §6.2), so the library reports them apart,
  as `Result.Interaction`. They are counted on the `interaction` row, inside the baseline delta.
  The metrics book the same dollars as `llm_savings_interaction_usd_total`. Before, the dashboard
  left them out, so its saving was lower than the metrics on a rescued request. One difference is
  older than this row: the metrics also book the re-rate that no component owns in that counter,
  and the dashboard books it on the `ended_change` row. The totals agree; the two rows do not.

When the library cannot price an event, the event books **no saving**, and the proxy logs one
`acc_fallback` line with the reason: `no_result`, `ops_dropped`, `observe`, `unpriced`,
`check_sum`, `check_unique_change`, `check_spans`, `check_other`, `implausible_size`,
`figure_without_row`, `duplicate_name`, `acted_without_figure` or `server_held_history`. A saving nothing
measured is not shown.

The library's reasons (`check_sum`, `check_unique_change`, `check_spans`, `check_other`, `unpriced`, `implausible_size`) come from
`accountant.Withhold`, the same rule the metrics push and the `/stats` deferral ledger use (#1465). A `check_sum`
failure in a section that no operation claims (accountant `Check.Claims` 0) is not one of them: a change that no
operation reported moved that section, the reported operations are still right, and the request books their
saving. `ops_dropped`, `observe` and the three row reasons are the host's own gates. The size bound is the library's: it measures the client messages and compares them with the message tokens the operations saved, less the ones they caused. Rows stored before this change can hold `size_unknown`. They stay readable as text.

The same reason is stored in `requests.acc_fallback` for each request that logs the line. A request with no
accountant record (`no_record`) logs no line and stores no reason: it had nothing to price. A bypassed request
(`x-context-guru-bypass: true`) stores no reason: the client asked for no context-guru, so its $0 is a measured $0. Overview reads the column:

- `fallback_requests` is the count, `fallback` the count by reason, and `fallback_cost_usd` their `cost_usd`
  plus `cg_llm_cost_usd`.
- A fallback request can still book some saving the library did not price: tool deferral's figure (none today), the
  measured filter credit, and minus its own model calls. `fallback_saved` gives it by part (`compaction_usd`,
  `defer_usd`, `keepalive_usd`, `filter_usd`).
- The hero and its part cards leave fallback requests out on both sides. Each part is the server's part less
  its fallback share, and "You spent" is the spend less `fallback_cost_usd`. A line under the total names the
  requests, the spend and the saving left out. Cost totals on other pages, and the token figures, still
  count them.
- The lean read (`/api/stats?lean=1`), which paints the hero first, carries the same fields except `fallback`
  and `filter_usd`: it has no filter credit either.
- Rows written before the column existed are back-filled once from their components: a request with a
  `priced_by = 'none'` component reads `unrecorded`. That rule is close to the live one, not the same. It
  cannot find a fallback with no component row, or one with no usage or no price (those components are not
  marked). It also marks a row with components but no accountant record, which the live code leaves empty.
  The old rows age out with the dashboard's retention.

For `no_result` the line also carries `why`: `no_record` (no session, or the pipeline did not run), `no_usage`,
`upstream_rounds=N` (an expand loop) or `compute_panicked`.

For `unpriced` the line carries `why` too: `no_usage` (the request has no billed token counts), `no_price`
(the model has no price), or the library's own cause for the first operation or effect it could not price,
as `opID:reason` (or `reason` alone when the refusal is for the whole request, as `ratio_range` is). The
cause is in the log line only. No stored column and no API field carries it.

The three wires are priced: the Anthropic Messages API, Chat Completions and the OpenAI Responses API. On
Responses the library reads `instructions` as the system section and each `input` item as one message
position, so a change is placed on the item it changed.

`server_held_history` is a Responses request that leaves part of its prompt on the provider's side: it
carries `previous_response_id`, a `conversation`, or an `input` item of type `item_reference`. The provider
adds stored items that the body does not carry, so the proxy cannot see the prefix the provider reads. Such
a request books no saving. A Responses account that sends every turn in full is priced as the other wires
are.

Limits:

- On Responses, a pipeline component that rewrites `instructions` books no saving for that request
  (`ops_dropped`): the change is in the system section, and the proxy places component changes only on
  `input` items. The tool filter's own edit of `instructions` (a skill taken out of the list) is priced
  on the `toolfilter` row. When the skill list is in a leading `developer` item of `input` instead, that
  edit has no operation, the sum check fails in that section. No operation claims the section, so the failure does not
  gate (#1465): the request books the saving of its other operations.
- A request with no history to classify a cache break against gets `penalty_unknown`. This is the
  first request of a thread, and a request after a gap longer than the cache lifetime when the
  provider's lifetime is unknown (no explicit breakpoints). The gross saving is right, and the net
  can be too high if a component broke the cache on that request (accountant design §6.4). The
  event carries an estimate flag, stored in `requests.price_estimated` and sent as `price_estimated`
  in the request JSON. The library prices each removal as a write the provider would have made. If the cache was
  in fact already warm (a restart that lost the state file, or a session begun before the proxy), the figure is
  about 2x too high, and the proxy cannot say by how much, because the size of the unseen warm prefix is what the
  missing history held. So the proxy books no saving on such a request: `baseline_cost_usd` equals `cost_usd` and
  every component `saved_usd` is 0. Net saved, total saved, the Components table and the keep-alive tab therefore
  agree. The figure that was not booked is stored in `requests.estimated_saved_usd` and sent as `estimated_saved_usd`
  (request JSON) and as `estimated_saved_usd` (Overview, summed over the window). The request detail shows it on its
  own line, marked "≈". The Preset card says how many requests are not counted and shows the estimated figure beside
  them (`estimated_requests`, on the full and the lean path). The count uses a separate marker,
  `requests.estimate_held` (sent as `estimate_held`), set only when the hold-out applied. `price_estimated` alone is not
  enough: it existed before the hold-out, and a row written then has `price_estimated = 1` and DID book its figure.
  Such a row has `estimate_held = 0` (the column defaults to 0), keeps the figure it was booked with, and is not in
  `estimated_requests`. The hold-out covers the whole figure: every component, the head-TTL premium and rescue legs
  (so the 1h premium of a thread's first request shows as $0 there), the ended-change break and the filter's part.
  The held figure is a ceiling. The usage does not give the size of the unseen warm prefix, so the proxy also stores
  a floor (`requests.estimated_saved_low_usd`, sent as `estimated_saved_low_usd`, summed in the Overview): the same
  removed tokens priced at the read rate. The true saving lies between the floor and the ceiling. Neither is booked.
  The issue's request (8010 read, 7966 written): the bounds bracket the hand figure of $0.021569. Booking one of them
  is a behavior change that needs the owner's decision (#915).
  The figure can be negative when the request's net effect is a cost (a tool-names list, an injected expand or
  adjudicate declaration). The UI then shows "a cost of $x". The keep-alive rescue (`keepalive_saved_usd`) and the
  split saving do not depend on a break and stay booked, each in its own column.
  The filter's dollars on a held request are owned by the measured tool-filter credit, not by the held figure:
  the credit keeps its dollars for such a request, so no total counts it twice and none leaves it out.
- A request the provider rejected (any status that is not 2xx) books no saved tokens: `tokens_after` equals
  `tokens_before`, `saved_unique` and `attempted_tokens` are 0, and each component row has `saved_gross` 0,
  `saved_unique` 0 and `acted` false. The provider billed none of it, so tokens and dollars agree. This holds even when the
  error body carries a `usage` object: the proxy then skips the accountant for that request (`acc_fallback`
  reason `rejected_status`), so the row books 0 dollars too: `baseline_cost_usd` equals `cost_usd` and every
  component `saved_usd` is 0. A status of 0
  (the request never reached a provider, such as `/compact`) and any 2xx are not changed.
- The library keeps each thread's state in memory. The proxy saves it to `<dashboard-db>.accountant-state.json`
  every minute and at a clean shutdown, and restores it at start, so a restart does not drop the active
  changes of a live session. The file holds hashes, sizes and ids, no message text, and is mode 0600.
  The file carries a proxy version (`cgStateVersion`) around the library snapshot. A file with another version is
  ignored, because the hash of a body changed between versions. The save syncs the file before the rename, skips the
  write when nothing changed, and the start removes temp files a crash left. The hash leaves out every `cache_control`
  mark, nested ones too.
  A file older than one hour is ignored (no cache entry lives longer), and so is a missing or unreadable
  one: the proxy then starts empty, as before. A crash (kill -9) loses up to one minute of state. A
  request that follows a lost state is priced as a first request and carries the estimate flag. The
  library also drops the least recently used threads past its own bound; that is not saved or restored.
  Two proxies must not share one dashboard database: they would write the same state file and the last writer wins.
- A thread that continues another by content (a rewind, a fork) is priced as a first request. The
  proxy passes the parent thread to the library, but the library does not read it, so the new thread
  does not start from a copy of the parent's cache state (accountant design §4.1).
- A request is priced at the rates of its own prompt size. The prompt size is fresh input plus cache
  reads plus cache writes (output does not count). Some models bill every token at higher rates above a
  line: OpenAI GPT-5.4 and later (not mini or nano) above 272,000 tokens (2x input, cache read and cache
  write, 1.5x output), and `claude-haiku-5-5` above 100,000 (5x every rate). The LiteLLM feed's
  `*_above_<N>k_tokens` fields win over these built-in tiers. `cost_usd`, the keep-alive per-ping dollar
  limit (`max_usd_per_ping`) and the cache-state and keep-alive figures use the tier of the request they
  describe. A saving is the bill of the request without context-guru minus the bill of the request as
  sent, each priced at its own prompt size. The two can sit on different sides of a line, and then the
  tokens that stay in both requests change rate too. Example, gpt-5.6, line at 272,000: a trim takes
  290,000 tokens to 250,000. The saving is 290,000 x 2x minus 250,000 x 1x on input, plus the output
  re-rate (output bills 1.5x above the line, and all output stays). Removed tokens price at the size
  without context-guru, added tokens at the size with it. The re-rate is split over the components in
  proportion to each one's net saved tokens (saved minus caused, only where above 0), so the rows add up
  to the request total. A component that only causes cost (no net saved tokens) gets no share. With no
  such component the re-rate books to the `ended_change` row, whose name is then approximate: that dollar
  figure is the re-rate, not a break (it has no tokens). The re-rate is booked in the first-removal column
  (`saved_first_usd`), also the re-rate of cache-read tokens that stay. So that column can no longer be
  derived from the token columns. A re-rate can be negative, and a component that has a net saving can
  then show a saving below 0. A request that crosses no line has no
  re-rate, and a price with no tiers gives the figures of before.
  Totals that sum tokens by model, with no request size (for example the per-model tier cost split, the
  replay figures of legacy rows and the summary and sweep model
  estimates) still use the base rates. Two figures are not in that list (#1438). The declaration-filter saving prices each row at the size the request would have had without the filter: fresh input, cache reads and cache writes, plus the removed tokens. The carried-declaration cost (`/api/adapt/tools`, the Inventory projections) prices each request at its own prompt size too. For a filter saving it adds the removed tokens, so the items and the total agree. A row stored before `fresh_input` existed has 0 there. Its size is too small, so its tier is never too dear. The savings counters of the metrics module push
  (`llm_savings_saved_usd_total`, `llm_savings_added_usd_total`) use the same
  rule as the dashboard: each side is priced at its own prompt size, the tokens that stay are re-rated,
  and so is the output. Set `flat: true` on a price-file entry to turn the tiers off for it.
  Other Claude models are flat across their window, so the tiers change nothing for them.
- The cache lifetime comes from the provider rule the cold gate uses (`apply.CacheLifetime`): an
  exact expiry for Anthropic, a minimum for OpenAI's 30-minute entries. Where it is unknown, the
  library does not credit a keep-alive rescue after a gap past the TTL.
- The proxy measures the operations against the body it forwards, and starts the request record from
  the body it received. When a repair runs before the pipeline (`repairExpandErrors`,
  `AnswerStrayCalls`, a forced model), the two differ, and the sum check fails. When an operation claims the changed section
  the event books no saving (`check_sum`). A section that no operation claims does not gate (#1465). A request with no usage, or a model with no price, books no saving and logs
  `unpriced`.
- A change the pipeline made that no operation can describe drops every operation of the request
  (`ops_dropped`): a cache anchor written after a count-changing splice, and a splice that moves the
  later messages in a request the equal-count writeback handled. Such a request books no saving. A
  message whose only change is an added `cache_control` mark is not in this list: the mark is written at
  its path and reported as an operation, so a `cacheinject` mark is priced (#938). It used to be in this
  list.
- A request whose response called `context_guru_expand` (more than one upstream round) books no
  saving (`no_result`): the usage is billed on the expanded body, which the library did not see.
- The thread state lives in memory. After a restart, and for a thread dropped by the library's cap
  of 10,000 threads (the oldest go first), the next request of the thread is a first request again.
- The figures are estimates. The library converts removed bytes to tokens with the request's own
  billed-token ratio. A figure that implies more removed tokens than the request had is rejected
  (`implausible_size`). The library measures the client messages itself. The bound counts message tokens, so it leaves out the tokens of tool
  declarations (removed or rewritten).
- The cost and the provider's cache saving are not the library's.
- Rows stored before the switch (`priced_by` empty) keep whatever dollar figure they were written
  with, but no first-removal/replay split: the Components tab, the summarize ledger and the replay
  cap no longer value such a row at read time (context-guru#1123). They sum only the stored split
  on the rows the library priced (`priced_by = 'accountant'`); a pre-switch row's own saving is
  reported as unknown, not zero, and the replay cap drops it from its credit entirely. These rows
  are old enough now (the switch predates this by months on a live deployment) that read-time
  support for them was removed rather than replaced.
- The replay cap works in epochs (#940). A close ends the replay credit of the removals made before it.
  A removal first made after a close earns credit until the next close. There are two kinds of close:
  - A real client compaction. Both worlds pay for it, so there is no one-time credit. The close is on
    the first request after the compaction, which the thread tracker marks (`client_compaction`,
    #947). A row from before #947 has no mark, and a drop in `tokens_before` decides for it.
  - A counterfactual compaction: the point where the baseline (the transcript that the provider billed
    plus what we removed) reaches the compaction point. The baseline then restarts from a summary of
    80,000 tokens. That size is an assumption: it is the median of the first turn after 34 real compactions.
    When the compaction point is 160,000 tokens or less, the summary is half of the compaction point
    instead. A smaller compaction point cannot keep an 80,000-token summary, and a restart at or above it
    would close an epoch on every request.
    The next close is when the summary plus the growth since the close reaches the compaction point again.

  Inside an epoch after a close, the replay credit of a row counts up to the first-removal tokens seen
  since that close. The first epoch of a conversation counts its replay in full, because a window that
  starts mid-session cannot know what was removed before it.

  `avoided_compaction_usd` is the price of the compaction request that the baseline pays at each
  counterfactual close and we do not: the compaction point in tokens at the cache-read rate, plus the
  summary at the output rate. It is a separate figure. It is not a saving on any request, and no total
  includes it. `avoided_compaction_assumed` is true when it rests on the assumed summary size. The rule
  does not subtract the turns where our trimmed transcript is larger than the baseline summary, so it can
  over-count on those turns.
- The savings tracker runs only when a dashboard is on. The pipeline records what each component
  changed on every request, with or without a dashboard (a scan of the changed messages). That cost
  is accepted.
- A request that asks for the one-hour tier and is billed the five-minute tier (a gateway that
  downgrades it) keeps the one-hour TTL in the facts, because the facts are written before the
  response. The library can then credit a rescue after a gap of 5 to 60 minutes that the provider
  did not honour. The keeper uses the billed tier.

## Tool inventory panel

*How much of what your agent carries in every request does it actually use?*

An agent declares its whole toolbox — every tool, every MCP server, every skill — on
**every** request, inside the cached prefix. The panel scans the request's `tools` array
and system-prompt skills listing (never the conversation itself), records the token
weight of each declaration, and tracks which ones actually got called. On real Claude
Code traffic, roughly 80% of declared tokens are typically never invoked in a session.

Reading it: `GET /api/tools` for the rollup, `GET /api/prompt` for one session's actual
prefix text. See [Config & routes reference](reference/reference.md) for both routes.

Two read-only routes serve the plugin's cost commands (`/context-guru:insights` and
`/context-guru:status`): `GET /api/spend/explain?since=&tz=` prices the window at the configured gateway
rates by token type, classifies full-prefix cache rewrites from the token columns
(`cache_write >= 0.8 x context`; the cause is inferred from the idle gap and message count),
and reports live session cache state and Context Guru's own ledger; `GET /api/tools/last-used`
returns when each tool or skill was last called (names and times only).

Two more serve the status line. `GET /api/stats?lean=1&session=<id>` is one session's totals from a
single indexed read, including `keepalive_pings` and `keepalive_ping_usd`; `lean=1` with no session
and no `since`/`until` is answered by the full handler. `GET /api/cachestate?session=<id>` is the
session's live cache state per thread (`threads[]`, `a:<agent id>` for a sub-agent), and its money
in one read: `money.main` for the main thread and `money.others` summed over every other thread,
each `saved_usd` of `baseline_usd`. `baseline_usd` is what those requests would have cost without
context-guru (the uncompacted baseline plus the keep-alive savings); `saved_usd` is
that minus what was paid, context-guru's own model calls and pings included, so it never exceeds
`baseline_usd`. Each listed thread carries its own pair. A thread the
keep-alive still plans to ping also carries `pings_left`, `held_until_ms` and `next_ping_ms`: when its
cache goes cold if nothing else is sent (the last planned ping's start plus the cache lifetime), and when
the next planned ping fires. The mod hides its Ping button while that ping fires before the cache expires.

The session and each thread also carry `next_warm_usd` and `next_cold_usd`: what the next request
costs for the cached prefix if the cache is still warm (a cache read) or already cold (a rewrite;
the same number as `rewrite_usd`). Both are left out when the model has no price.

`POST /api/me/cache/ping` with `{"session": "<id>", "thread": "<id, optional>"}` is the Ping
button. It sends **one** keep-alive ping on that thread now, with the same request and the same
price as a scheduled ping. It answers `200` with `cache_read`, `cache_write`, `ping_usd`, `warm_until_ms`
and `saving: "pending"`: the accountant credits the saving on the thread's next real request, so the
answer carries no estimate. (Before #1460 it also carried `rewrite_usd` and `saved_usd`, the write it
avoided minus the ping. A client must read a missing `saved_usd` as "no figure yet".) Other answers:
`409 cold` (nothing left to keep warm), `409 not held` (keep-alive is off, so the proxy keeps no
body or key to ping with), `404 unknown session`, and `429 too soon` (one press per thread every
30 seconds). It reaches only the caller's own sessions. The caller is the same as for
`/api/adapt/*`: the dashboard cookie, the account's own proxy token, or a direct loopback request
to a single-tenant proxy.

`pingable` and `ping_reason` on `/api/cachestate` say whether a press can work. `pingable` is true only
while the proxy holds the thread. When it is false, `ping_reason` is one of:
`not opted in` (no keep-alive for the account and the request did not carry the header),
`below limits` (keep-alive is on, but the thread is under its minimum prefix or fails its gates),
`over budget` (one ping would cost more than the flat per-ping cap the operator set; there is none by default),
`not worth it` (the planned pings cost at least as much as the one cache miss they protect, #1420),
`too large` (the body is over the per-body limit, 32 MiB, or 8 MiB for a model with no price), `unsupported` (extended thinking, or a route that cannot be pinged cheaply),
`done` (the thread's last response ended with a terminal tool such as `StructuredOutput`, so the agent is finished and the proxy sends no pings),
`unavailable` (the route is failing in a row, or the provider refused this credential),
`pings used` (the planned pings ran out and the proxy let go of the thread),
`stopped` (the proxy stopped the thread after a miss, a refused ping or a failure, and has let go of its copy),
`expired` (a manual-only hold ran out) and
`no entry` (nothing is known about the thread: the proxy restarted, or has seen no request on it since).
While a thread whose planned pings ran out is still held and its cache can still be warm, a press is allowed,
under the same cost ceiling and 30-second gap. A press is also allowed after a miss or a refused ping, while the proxy
still holds the copy: the refusal may not repeat, and no automatic ping is left to keep the cache warm.

**Ping with keep-alive off.** A request that carries `x-context-guru-ping: 1` is held for the button
even when the account has no automatic keep-alive. Nothing is pinged for it. The proxy keeps the body and
the key from the start of the LAST REAL request for at most 300 seconds on a 5-minute cache, and for at most
59 minutes on a 1-hour cache (the proxy reads the tier from the traffic), then releases and zeroes them. Only a
new request starts that time again. A press never does, so pressing
cannot keep a credential held. The usual limits still apply: 32 MiB per body (8 MiB for an unpriced model), 512 threads, 128 MiB in all, and
the value rule (a ping must cost less than the miss it protects), plus the operator's own per-ping cap if one is set. One account may hold at most 16 such threads and 32 MiB, and they are released
before any automatic keep-alive hold, so a client that sends the header cannot starve other accounts. Claude Code sends the
header when `ANTHROPIC_CUSTOM_HEADERS` in its settings `env` contains `x-context-guru-ping: 1` (one `Name: Value`
per line when there are several headers). The proxy never forwards it upstream.

Its row is a keep-alive row with `manual_ping` set. `GET /api/stats` reports these rows as
`manual_pings` (`count`, `ping_usd`, `saved_usd` net of the pings' cost, and `writes_avoided`: the pings that found the cache warm). They are a savings
category of their own: they join `total_saved_usd`, and no cache strategy's ledger counts them.
**Before #1460** (rows written then keep this figure): the figure is an estimate, not a measurement. It is the write the ping avoided. It comes from the cache lifetime and the prefix size. No request read it back. The Overview marks it "estimate". The figure is an upper bound. A press needs the proxy to hold the thread for keep-alive. With automatic pings on, it can overlap the keep-alive credit for the same avoided write. `saved_usd` is
`avoided - ping` summed over all presses, so a ping that missed shows as a loss; the per-press
`saved_usd` in the reply (before #1460) was never below 0, so the two need not match. Since #1460 a new row
holds no estimate (`manual_saved_usd` is 0), so `saved_usd` here is the pings' cost as a negative number, and it stays so.
The rescue a ping buys appears in the keep-alive figures, on the thread's next real request. The Ping answer says `saving: "pending"`. A press is refused with
`409 over budget` when one ping would cost more than the operator's per-ping cap, or more than the miss it protects, and `?tenant=` is ignored:
it pings only the caller's own account.

Top to bottom, the panel shows:

- **Headline tiles and gauge** — declared vs. invoked tokens, over the *controllable*
  set only (your MCP tools and skills); the agent's own built-in tools are shown
  separately at the bottom and are never included in this ratio, since removing them
  isn't an option.
- **Who owns your system prompt** — a part-to-whole bar of the whole prefix, colored by
  whether that region is yours to change.
- **Your system prompt, and what shares it** — the prompt broken into its own sections
  (by markdown heading), each measured and readable.
- **Carried by every request, never once called** — the actionable list, grouped by
  what one action removes (a whole MCP server, or a single tool/skill), each group with
  the exact command to run.
- **Realized by your removals** — what a removal *actually* avoided on requests really
  sent, kept separate from the projected savings above it.
- **Full declaration table and MCP/skills rollups** — sortable, per-server and
  per-skill detail.

To act on it: add the dead weight to [`toolfilter`](components/reformat.md#toolfilter)'s
`remove:` list — it never removes a name you didn't list. The opt-out checkbox in the
UI does the same thing without editing config, and it's reversible, but toggling it has
a one-time cost: declarations sit at the very front of the cached prompt, so changing
the set changes the prefix, and every live session's next turn pays a full cache-miss
write instead of a cache read. Switch off everything you mean to switch off in one pass.

Declaration **names and token weights** are gated on tenant scoping only. The **text**
of a declaration (the schema itself, the skill listing, the system prompt) is
transcript-class data and needs the same operator + tenant consent that gates any other
captured content — see [Access](#access) above. Without that consent the measurement
still works; only the text is withheld.

## Subscription limits

`GET /api/me/limits` returns the newest subscription limit values the proxy saw for your account.

- **Where they come from:** Anthropic sends `anthropic-ratelimit-unified-5h-*` and `-7d-*` headers
  on each answer to a Claude subscription. The proxy reads the used share (`utilization`), the reset
  time (`reset_s`, unix seconds) and the status word of each window.
- **Where they go:** the proxy stores them on the request's row, beside its token counts. A missing
  or bad value is left out. The proxy never changes the answer it forwards.
- **Subscription or not:** the proxy also stores the auth kind on each Anthropic request. It is a
  subscription when the client sent `Authorization: Bearer sk-ant-oat…` (a Claude sign-in token).
  The proxy tests only that fixed prefix and stores only the yes or no, never the token.
- **`{}`** when the account's newest Anthropic request did not use a subscription token: an API key,
  Bedrock or Vertex. This holds even when older rows carry limit values, so an account that moves to
  an API key stops showing the old share at once. Keep-alive pings do not count.

```json
{
  "subscription": true,
  "at_ms": 1794233089000,
  "five_hour": {"utilization": 0.54, "reset_s": 1794249600, "status": "allowed"},
  "seven_day": {"utilization": 0.08, "reset_s": 1794348000, "status": "allowed"}
}
```

- `subscription` comes from the auth kind, not from the headers.
- `utilization` is a fraction 0..1, in steps of 0.01 (`0.54`).
- `at_ms` is the time of the request that carried the values. On a subscription whose answers never
  had the headers, the answer is `{"subscription": true}` alone.
- A window whose `reset_s` is in the past is over. Treat it as absent.
- A window, or a field, is left out when the newest answer did not carry it.
- In hosted mode it is always the caller's own account, a manager's too. A single-tenant proxy has
  one account.


## Savings in tokens

`/api/stats` returns every saving the accountant library measured in **tokens**, beside the
dollars. A subscription is limited in tokens, so a screen can show tokens and no dollars.

The full read has every field below. The lean read (`lean=1` with a session or a window) has
`tokens.saved`, `tokens.caused` and `tokens_unmeasured_requests` only. It has no `by_feature` and no
ping tokens: they cost the status line's read 1.3x to 4x its time budget (#502). The lean totals
equal the full totals.

- **Tiers.** Each figure has four tiers: `input` (fresh input), `cache_read`, `cache_write_5m` and
  `cache_write_1h`. The tiers are never added into one number. The provider does not say how a
  usage limit weights them.
- **Saved and caused.** Each figure has `saved` (tokens the request did not send or write) and
  `caused` (tokens the change made the request pay). A feature can save in one tier and pay in
  another: the keep-alive rescue saves a cache write and pays cache reads.
- **`tokens.saved`, `tokens.caused`.** The sums over every feature.
- **`tokens.by_feature`.** One entry per compaction component (by its name, for example `mask`,
  `extract`, `tailbreakpoint`, `toolfilter`), plus `keepalive` (the rescue), `ttl`
  (the 1-hour head's premium and rescue), `ended_change` (the break a change left when it
  ended) and `interaction` (the tokens no operation owns on a rescued request). A feature with no tokens has no entry. Full read only. Cachesplit was removed (#567): the
  dashboard no longer shows its figures, and old rows no longer count.
- **`keepalive_ping_tokens`, `keepalive_ping_output_tokens`** (beside `tokens`, next to
  `keepalive_ping_usd`). What the cache strategy's pings paid, in billed tokens by tier. A ping is
  not agent traffic, so this is not in `tokens.caused`. Show it beside the keep-alive rescue, never
  subtracted from it: the tiers have no common unit. Full read only.
- **`tokens_unmeasured_requests`.** The requests in the period with no token figure: rows from
  before the accountant, and rows it could not price. That is "not measured", not "saved nothing".
- A request whose estimate is held out of the totals (`estimated_requests`) is held out of the
  component tokens too, as its dollars are.

```json
"tokens": {
  "saved":  {"input": 0, "cache_read": 600,  "cache_write_5m": 6000, "cache_write_1h": 0},
  "caused": {"input": 0, "cache_read": 4000, "cache_write_5m": 600,  "cache_write_1h": 0},
  "by_feature": {
    "mask":      {"saved": {"input": 0, "cache_read": 600, "cache_write_5m": 2000, "cache_write_1h": 0},
                  "caused": {"input": 0, "cache_read": 0, "cache_write_5m": 600, "cache_write_1h": 0}},
    "keepalive": {"saved": {"input": 0, "cache_read": 0, "cache_write_5m": 4000, "cache_write_1h": 0},
                  "caused": {"input": 0, "cache_read": 4000, "cache_write_5m": 0, "cache_write_1h": 0}}
  }
},
"tokens_unmeasured_requests": 2,
"keepalive_ping_tokens": {"input": 3, "cache_read": 9000, "cache_write_5m": 20, "cache_write_1h": 10},
"keepalive_ping_output_tokens": 1
```

### On a subscription, the Overview shows tokens

When `GET /api/me/limits` says the account is on a Claude subscription (`subscription: true`, or an
open 5-hour window), the Overview shows every saving in tokens. Dollars do not show.

- **Who sees it.** A member or a local proxy on a subscription. A manager's Overview spans other
  accounts, so it keeps dollars and shows no estimate. API-key, Bedrock and Vertex users keep
  dollars. In hosted mode `/api/me/limits` answers `{}` for now, so hosted users keep dollars (#997).
- **The display rule.** One line per saving: the saved tiers that are not 0, in the order `wr`
  (`cache_write_5m`), `wr1h` (`cache_write_1h`), `rd` (`cache_read`), `in` (`input`). The caused
  tiers follow as `cost`. Example: `saved 85.0k wr · cost 40.0k rd`. Tiers are never added.
- **Zero or not measured** (`tokenFigure` in `dash/ui/savings.js`, one rule for every screen):
  - a figure with tokens shows its line;
  - an all-zero figure with no unpriced request shows `saved 0 tokens`. The server leaves a
    feature with no tokens out of `by_feature`, so a missing feature on a priced period is a zero;
  - an all-zero figure while `tokens_unmeasured_requests` is more than 0, or a server with no
    `tokens` (before #999), shows `not measured`.
- **The total.** `tokens.saved` and `tokens.caused`. The cards add up to it, tier by tier.
- **Keep-alive pings** show on a line of their own, under the total and on the Cache card:
  `Keep-alive pings (not in the total): cost 900 wr · 410.0k rd`. A ping is not agent traffic, so
  `keepalive_ping_tokens` is not in the total or in any card's cost. Every screen follows this rule:
  the band's lean read has no ping tokens.
- **The cards** read `tokens.by_feature`:
  - Cache: `keepalive` (the rescue) and `ttl`, with one row each, and the pings line.
    A row with no tokens does not show; with no rows, the list does not show. Manual pings have no
    token figure, so they do not show.
  - Tools and skills filter: `toolfilter`. Tool deferral: `tooldefer`. The Tool deferral card says
    "Net of the names list." The dollar card says "Net of the names list and the searches": the
    searches are requests of their own and have no token figure here.
  - Preset: every other entry (the preset's components, `ended_change` and `interaction`).
- **The estimate.** Below the total, dim: `≈ 3% of the 5-hour limit (estimate at API-price
  weights)`. It needs an open 5-hour window, $0.50 of spend and 2% used in it. It is
  `min(used% × saved_usd / cost_usd, 100 − used%)` for the window: the provider stops a user at
  100%, so the share saved is never more than the room that was left. At the cap the line says that
  without context-guru the limit would have been hit. The estimate is for the whole account, so it
  is hidden while a page filter (a session, a time range, a model, ...) narrows the Overview.
  With learned 5-hour weights (see [Learned 5-hour weights](#learned-5-hour-weights)), the estimate
  is `100 × Σ (saved − caused − pings) × weight`, tier by tier, with the same floors and cap. The
  label then says `(estimate at learned 5-hour weights (from N requests))`.
- **Not measured.** When `tokens_unmeasured_requests` is more than 0, a note under the total says
  how many requests have no token figure.

### On a subscription, the Sessions tab shows tokens

The Sessions tab uses the same test and the same display rule as the Overview (#1023). Managers,
API-key users and hosted mode keep dollars. Three columns change:

| Column (dollars) | On a subscription | Source in `/api/sessions` |
|---|---|---|
| Cost | **Tokens used**: the session's billed input tokens by tier, for example `1.6k wr · 20.0k rd · 400 in`. `n/a` with the reason when no turn reported usage, as the dollar cell. Output tokens are not in it. context-guru's own model calls (`cg_llm_cost_usd`) have no token form, so they do not show. | `used_tokens` |
| Net saved $ | **Tokens saved**: `saved … · cost …`. The shared rule for zero: an all-zero figure reads `saved 0 tokens` when every request of the session was priced, and `not measured` when any was not, or when the row has no `tokens`. A † marks a measured figure on a session with requests that have no token figure. | `tokens`, `tokens_unmeasured_requests` |
| Keep-alive net | **Keep-alive**: the rescue on one line, through the same rule for zero (`not measured` when the session has unpriced requests), and the pings on a line of their own (`Keep-alive pings (not in the total): cost …`). The pings are never added into the rescue's cost. `n/a` when the cache strategy did not run. | `keepalive_tokens`, `keepalive_ping_tokens` |

Each session row in `/api/sessions` has these fields for every caller:

- **`tokens`.** The session's accountant figure (`tok_total_*`) less the keep-alive rescue. It is the
  token form of `saved_usd`, and it also has the split, the 1-hour head and the ended-change break.
- **`keepalive_tokens`.** The accountant's own keep-alive rescue figure (`tok_ka_*`). It is a
  different measurement from `keepalive_saved_usd`, the legacy credit that is checked on read, so the
  two can disagree on a session. `tokens` plus `keepalive_tokens` is the
  session's `/api/stats` `tokens.saved` and `tokens.caused`, tier by tier.
- **`keepalive_ping_tokens`.** What the session's pings paid, in billed tokens by tier.
- **`used_tokens`.** The agent requests' billed input tokens by tier (`fresh_input`, `cache_read`,
  and `cache_write` split into 5-minute and 1-hour).
- **`tokens_unmeasured_requests`.** The session's agent requests with no token figure.

The table paints on the sessions answer and does not wait for `/api/me/limits`. When the limits
answer changes the view, the table paints again. The Overview and the Sessions tab share one
limits request while it is in flight, and the Sessions tab reuses a good answer for a minute. A
failed limits read keeps dollars and is asked again on the next load. **Costliest first** still orders by the dollar cost, labelled "at API
prices": one order in tokens would add the tiers.

**Query cost.** A second query reads these figures for the sessions on the page only
(`session_id IN (…)`, on a session index). The list's own aggregate does not change. On a test
database of 20,000 requests (no `-race`), the list takes 103 ms and the token read 2.5 ms of it
(`TestSessionTokens_StaysCheapOnALargeWindow`).

### On a subscription, the Cache strategy tab shows tokens

The same rule applies to the Cache strategy tab (`#/keepalive`). The same people see it: a member
or a local proxy on a subscription. Managers, API-key users and hosted mode keep dollars.

- **Source.** `GET /api/keepalive` (the ledger) has the token form of its two halves, for the same
  filter:
  - `tokens`: the rescue, as `{saved, caused}` by tier. It equals `/api/stats`
    `tokens.by_feature.keepalive`.
  - `keepalive_ping_tokens`: what the pings paid, by tier. It equals `/api/stats`
    `keepalive_ping_tokens`.
  - `tokens_unmeasured_requests`: the requests with no token figure.
- **Two lines, never netted.** The measured figure is the rescue line, for example
  `saved 85.0k wr · cost 40.0k rd`. The pings show on their own line: `Pings: cost 900 wr · 410.0k rd`.
  The ping cost is never added into the rescue's cost.
- **Not measured is not zero.** When the rescue is all zero and `tokens_unmeasured_requests` is more
  than 0, the rescue line says `not measured`. Only a zero from priced requests says `saved 0 tokens`.
- **Ping output tokens.** The pings line has the input-side tiers only. The pings tile says that it
  leaves out the pings' output tokens.
- **What changes.** The measured tiles, the facts list, the measured line under the forecast, and the
  head of "Which sessions gained and which lost". The count of expiries still worth acting on shows
  without its dollars.
- **What stays in dollars.** The forecast ("Forecast for all your traffic") is a replay that adds
  saved writes and paid reads in dollars. A yes or no in tokens needs a rule that weighs one tier
  against another, so the forecast keeps dollars, with the line `Forecast at API-price weights`.
  With learned 5-hour weights, the forecast uses them: the line says `Forecast at learned 5-hour
  weights (from N requests), in API dollars`, and the yes or no and the range come from
  `learned` in `/api/keepalive/recommend`. Both panels that show the forecast use it: the decision
  row and "Which setting should I use?" (the suggested setting, its range, or its refusal), each
  with the same line. The fixed-count comparison and the 3-ping offer are API-price figures, so that
  panel leaves them out when it shows the learned forecast.
  "Ahead" or "Behind", the winner and loser split, and the "costs more than it saves" banner use
  the dollar net too, and say "at API-price weights". The tables below the ledger follow the same
  rule (#1048): see below.

#### The tables below the ledger

Each session's keep-alive figures come from the Sessions tab's own query (`sessionTokens`, #1023).
The two tabs cannot disagree about a session. `GET /api/keepalive/sessions` and
`GET /api/keepalive/live` add these fields to each row, for every caller:

- `keepalive_tokens`: the rescue, as `{saved, caused}` by tier (the accountant's `tok_ka_*`).
- `keepalive_ping_tokens`: what the session's pings paid, by tier.
- `tokens_unmeasured_requests`: the session's agent requests with no token figure.
- `expiry_tokens` (sessions only): the billed input tokens of the session's expiries, by tier. It
  is the token form of `expiry_usd`.

`GET /api/keepalive/behaviour` adds `tokens` (the expiries' billed input tokens, by tier) to each
day of `daily` and to each band of `gap_bands`, `prefix_bands` and `hour_bins`. It is the token
form of `usd`. These are the requests' own usage columns, so every expiry has a figure.

| Table | On a subscription | Stays in dollars, labelled "at API-price weights" |
|---|---|---|
| Which sessions gained and which lost (the session table) | **Tokens at running out**: `expiry_tokens`. **Their tokens**: the pings, in a column of their own, never added into the rescue. **Avoided (upper bound)**: the rescue, with the shared rule for zero (`saved 0 tokens` against `not measured`). **Ahead or behind**: a word, not a net. The kinds of token have no common unit. The note under the table counts expiries, not dollars. | Ahead or behind, and the row order, use the dollar net and the dollar cost of the expiries. |
| Sessions with a warm cache right now (the live table) | **Realised (tokens)**: the rescue on one line, and `Keep-alive pings (not in the total): cost …` on a line of its own. The hint under the table shows the ledger's rescue and pings lines. | One warm-up, If it lapses, Requests per rewrite, the expiry warning's total and the "still open" total. Each is a price what-if on the session's prefix. |
| How often your cache ran out (the behaviour panel) | The daily chart shows one line per kind of token, on one token scale. The kinds are never added. Each band and the table view show `count · tokens`. | Nothing. |
| What would other settings have earned? (the calculator) | Nothing. A line above the ladder says `Dollars at API-price weights. A subscription does not bill per token.` | The whole ladder and the note above it. It is a replay priced at one prefix: a price what-if. Tokens come later with #1047. |

The tables reuse the tab's one subscription test, so managers, API-key users and hosted mode keep
dollars. Only a session on the page is read (`session_id IN (…)`, on a session index).

### Learned 5-hour weights

The provider does not publish how the 5-hour limit weighs each token kind. With enough history,
the dashboard learns it from the stored 5-hour share and token counts (#1047).
`GET /api/me/fivehour-weights` returns the weights for your own account.

- **Who gets it.** The caller's own account on a Claude subscription. `{}` otherwise, the same test
  as `/api/me/limits`. A manager gets their own account, never the service-wide view.
- **The data.** The last 14 days of rows that carry a 5-hour share (at most 100,000 rows): the
  time, the share, the reset time, the billed tokens by tier and the model. Pings count too: they
  used the limit. Only rows sent with your own credential carry a share.
- **The method.**
  1. Rows with the same reset time are one 5-hour window, in time order.
  2. The provider reports whole percents. A row where the share changes is a change point: the true
     usage crossed that percent within one request.
  3. A span runs from one change point to the next one at least 2 percents higher. Its change comes
     from the tokens billed between them.
  4. Non-negative least squares fits one weight per tier (input, cache read, 5-minute write, 1-hour
     write, output) over all spans.
  5. Traffic that does not go through the proxy (claude.ai, another machine) moves the share with no
     tokens on our rows. It can only push a span up. The fit drops spans far above the rest (3.5
     robust standard deviations, at most 20% of spans) and fits again.
  6. The fit runs twice: with each row's header counting the row itself, and without. It keeps the
     one with the smaller error.
- **The gate.** At least 200 requests, 3 windows and 30 spans. The fit error (the root mean square
  of the span errors over the mean span change) is at most 0.25. The cache-read weight and one
  cache-write weight are learned: present in at least 10 spans (and 10% of them), with a relative
  standard error of at most 0.5. Below the gate the answer is `ok: false` with a `reason`, and every
  screen keeps its API-price figures and labels.
- **A tier it cannot learn** (for example no 1-hour writes, or input tokens too few to matter)
  takes its API price, scaled to the account's own spend. `learned` says which tiers came from the fit.
- **The forecast scale.** `forecast_scale` turns the cache strategy forecast's dollars into dollars at
  the learned weights: `save_5m` and `save_1h` scale a rescued expiry (a write less a read),
  `ping` scales a ping (a read). The total scale of the account's spend does not change.
- **`window_ping`.** With `since` (the open window's start, unix ms) and `ok: true`: the tokens the
  cache strategy's pings billed since then, for the Overview estimate.
- **Cache.** One fit per account for 15 minutes. A page load never fits again.
- **The plugin's band.** On a subscription the Claude Code band and pane price the next message as a share of the
  5-hour limit with these weights (#1095). `cg.py` reads the endpoint at most once a minute. See
  [the band](plugin/statusline.md#the-band).
- **Fail open.** An error in the read or the fit gives `ok: false`. The pages then show the
  API-price figures.

```json
{
  "ok": true,
  "weights": {"input": 3e-7, "cache_read": 1.1e-8, "cache_write_5m": 3.5e-7, "cache_write_1h": 4.8e-7, "output": 1.5e-6},
  "learned": {"input": false, "cache_read": true, "cache_write_5m": true, "cache_write_1h": false, "output": true},
  "rel_se": {"cache_read": 0.11, "cache_write_5m": 0.01, "output": 0.06},
  "requests": 1079, "windows": 8, "spans": 286, "dropped_spans": 0,
  "fit_error": 0.12, "header_after_row": true,
  "forecast_scale": {"save_5m": 1.23, "save_1h": 1.03, "ping": 0.45},
  "window_ping": {"input": 0, "cache_read": 90000, "cache_write_5m": 0, "cache_write_1h": 0, "output": 1}
}
```

A weight is the share of the limit (0 to 1) that one token of that tier uses.

## KV-cache panel

*How long your conversations actually stay idle, what the prompt cache is costing you
at that idle profile, and what a different TTL policy would have cost on the same
history.*

The tab sits next to **Cache strategy** — both answer "what is the prompt cache doing to my
bill." It respects the shared filter bar (time range, model, agent, account), plus
three narrowings that exist only here because they're derived rather than stored
columns: time-of-day band, observed TTL tier, and whether a request has a successor at
all.

Top to bottom:

- **Coverage statement** — what the analysis could *not* answer: rows with no recorded
  TTL, rows with no cost, conversations with a single request.
- **Summary tiles** — requests, conversations, median/mean idle time, 5-minute and
  1-hour reuse probability, cache-hit rate as billed, requests with no successor.
- **Idle histogram and survival curve** — how long until the next request, and the
  cumulative share of conversations that had returned by each elapsed time.
- **Breakdowns** — the same measurements grouped by observed TTL, user, model, and
  time-of-day (UTC only — there is no per-user timezone in the store).
- **Prices** — every rate the simulation uses, editable, priced against this window's
  own median cached prefix.
- **Strategies** — pick a TTL policy from the server's registry and compare its cost
  against a baseline. Each cell reads `$X cheaper` or `$X MORE` rather than a bare
  signed number, and `optimal` (the ceiling — reads the true next-request time in
  hindsight) can never be selected as a baseline.
- **Every request in the analysis** — the derived dataset, sortable, linking back to
  the request drawer.

A few gotchas worth knowing when reading this page:

- A request with **no next request** in its conversation has no idle time and is
  excluded from every average rather than counted as an instant return.
- A blank `cache_ttl` on an older row means *not recorded*, not "no cache used" — the
  two are distinguished by whether the request billed at the 1-hour tier or cached
  anything at all, and reported as **unknown** rather than assumed.
- The hit rate is shown because operators ask for it, but the page doesn't sort or
  color by it: on real traffic, holding every prefix for an hour gives the best hit
  rate while costing more overall than a 5-minute TTL, because it pays a larger write
  cost than the reads it saves.
- A conversation is keyed by `(account, session, model)` — a cache entry doesn't
  transfer between models, so two requests in one session on different models are
  never treated as each other's successor.

Cost model (every rate is per-provider/model and editable in the page):

```text
uncached input        input_tokens   × input_rate
cache read             cache_read     × cache_read_rate      (default 0.1× input; 0.05× Opus/Sonnet 5.5, 0.025× Fable/Mythos 5.1)
cache write, 5m        written_tokens × write_5m_rate         (default 1.25× input)
cache write, 1h        written_tokens × write_1h_rate         (default 2.0× input)
cache premium          total_cost − uncached_cost   (negative = the cache paid for itself)
```

The 1-hour write rate is derived (no provider publishes one) as a multiplier over base
input; both the multiplier and the resulting rate are shown on the page. Routes: four,
all `GET`, all tenant-scoped — see [Config & routes reference](reference/reference.md).

## Verifying it yourself

```sh
CGO_ENABLED=1 go test ./dash/ ./proxy/           # unit + integration
curl -s localhost:4000/api/stats | jq '.denominators[] | {label, percent, available}'
```

See [Config & routes reference](reference/reference.md) for every dashboard flag and
the full `/api/*` surface.
