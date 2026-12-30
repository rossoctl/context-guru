# Advanced & experimental Offload components

Three Offload (LLM) components that are off-by-default, experimental, or reproduce a baseline
rather than recommending a preset: **extract_llm_sweep**, **agentdiet**, and
**cache_aware_summarizer**. Read the relevant section before turning one of these on — each has
sharp edges (cache-write economics, message-count restructuring, model-availability
requirements) that the deterministic components in
[Offload: deterministic reducers](offload-reducers.md) don't have.

---

## extract_llm_sweep

**Kind:** Offload. **Reversible:** yes (`marker_mode: full`, the default). **In presets:** `housellm`.

When a thread goes idle, this component asks the request's own model — over the conversation that
model has already cached, a batch of tool outputs at a time — which of them are spent. The question is
sent **in place of the keep-alive ping**, and the answer is **held**. On the next request that arrives
after the cache has expired, the held outputs are removed, leaving a short shape descriptor plus a
resolvable `<<cg:HASH>>` marker. It never rewrites anything.

> **It is on in `xhigh`** (#404). The sweep asks at the ping and applies on the next cold request
> whenever it is enabled. `shadow: true` still turns it into a measurement that applies nothing.

> **Which ping (#776).** After a turn that ends at a **tool_result**, the question may take a planned
> ping, as before: it renews the turn's cache entry (#777). After a turn that ends at a **text** turn,
> it cannot renew the entry, so it never takes a planned ping. Every ping the strategy plans goes out
> plain, and the question goes out once as an extra request at the slot after the last planned ping,
> 30 seconds before the hold ends. No ping follows it. A user back inside the strategy's warm period is
> covered exactly as without the sweep. `/stats` counts it as `keepalive_sweep_extra_asked`. The
> summarizer's keep-alive substitute follows the same rule; see docs/design.md, "Keep-alive: the cache
> strategy comes first".

### Why it is separate from `extract_llm`

`extract_llm` does the right thing on a **warm** turn: a cheap model trims one recent tool output
down to what the agent needs next. The output is recent, the agent may still want most of it, and a
smaller version of it is more useful than none of it.

On a **cold sweep** the same operation ran against outputs *deep in history*, and that is the wrong
operation on either branch of the only question that matters. Deep history is either still
load-bearing — in which case rewriting it corrupts content the model has already reasoned about — or
it is spent, in which case the answer is to remove it, not to produce a smaller version of something
nobody will read.

Until the split these were one component behind a `per_output` / `cold_cache.enabled` pair of
switches. They are two components now, and "is the sweep on" is its presence in the pipeline, like
every other component. The old keys are refused with an error naming their replacement.

### Why the cold turn is worth its own component

Measured on this deployment over 1.4 days: turns whose prompt cache had expired were **4% of
requests and 31% of spend** ($360 of $1,173, ~$1.64 each against $0.144 warm), because all 56.7M of
their tokens billed as `cache_creation_input_tokens`. The shipped pipeline saved 0.015% of it.

Two things are true only there, and both are load-bearing:

- removing a token is worth **12.5x** what it is worth on a warm turn (cache-write at 1.25x fresh
  against cache-read at 0.1x);
- acting at depth is **free**, because there is no live cached prefix left to invalidate.

### The contract

The model returns a **verdict**, never content:

- `needed_by` — which of **(a)** the step the agent is on now, **(b)** an unfinished user
  instruction, **(c)** a next step the agent itself stated, still needs this output; or `none`.
- `quote` — when `needed_by` is a/b/c, the transcript text creating that obligation, **verbatim**.
- `verdict` — `keep` (still needed, *or you are unsure — this is the default*) or `drop`. A `drop`
  **requires** `needed_by: none`.

There is no `trim`. It was measured and removed (`cc1aa9f`): chosen **zero times in 21 probe
opportunities**, identical metrics without it, and in production accepted **once against eight
rejected as invented**. It was the only verdict that asked the model to transport text. Removing it
removes the transporting *operation*, not merely the transporting *strategies* — after it, no reply
field can carry output content at all.

The criterion is a **required output field** rather than an instruction because arms carrying an
identical criterion differed only in whether the model had to name and quote the obligation, and the
arm that had to emit it **halved the false-drop rate** (4/4 → 2/4). Stating the criterion alone
measured inert.

### One call, to the request's own model, over its cached transcript

The question goes to the **request's own model**, appended as a trailing user message to the exact body
this session forwarded on the previous turn, so the provider reads the prompt cache those bytes
populated. What travels is an **inventory** — one line per candidate, carrying a small integer label, a
token count and a bounded locating head — never the outputs themselves.

Three measurements force that shape:

| | |
|---|---|
| appending to a byte-identical prefix | **19,595 tokens read from cache, 0 created** |
| verbatim quoting, cheap model at bulk batch sizes | **20.8%** |
| verbatim quoting, request model | **0 of 59 non-verbatim** |

The second and third settle *which* model is asked: a fabricated quote is the only remaining signal
that the model is inventing, so a judge that cannot quote faithfully cannot be checked. The first
settles how the transcript is afforded. And the judgement needs the whole transcript because need is
relevance *minus* what has already been captured elsewhere, and that second term lives in the later
turns — which a prompt carrying only the candidate cannot show.

Because nothing is copied per candidate, **one call covers all of them**. The batch assembler, the
12-item cap, per-batch concurrency and `max_calls` are gone; they existed only to bound copied content
against a cheap model's window.

Labels are integers because asked for opaque `tool_use` ids the model regularised them — `toolu_01..07`
for `toolu_probe_00..07` — since reproducing a random identifier from thousands of tokens back is a
copying task, not a judgement. With integers it was 0 bad labels in 40+ trials. The ids stay on our
side, for logs.

**The prefix is the previous turn's SENT body.** The upstream cache was populated by what context-guru
emitted, i.e. the compacted form; the incoming body is uncompacted and diverges at the first thing any
component removed, making everything past that point a fresh charge. The consequence: the ask sees the
transcript as of the previous turn, so the newest tool output is invisible to it. Acceptable — tail
content has had no turns in which to be superseded — and it keeps a large model call off the agent's
critical path.

Two construction facts, each measured and each a test: `tools` **are** in the cache key, so stripping
them reads a different, smaller entry; and the route rejects assistant prefill, which an appended user
message satisfies by construction.

#### `tool_choice`, and why the answer is a declared tool rather than a suppressed one

This page previously stated the inverse of what is now measured — that forcing `tool_choice: none` was
"free, and **necessary**, or the prefix's tools make the model answer with a `tool_use`". The second
half of that sentence was **right about the mechanism and wrong about the remedy**, and the fix is not
to suppress the tool call but to declare a tool worth calling.

The ask carries the agent's own tools, because `tools` are in the cache key and stripping them costs
the read. Three arms, same transcript, same ask model (`aws/claude-sonnet-5` over LOCA S2L, three tasks,
three passes each, run sequentially):

| arm | `tool_choice` | verdict tool declared | asks replied | unusable | answered via `tool_use` | verdict coverage |
|---|---|---|---|---|---|---|
| A | `{"type":"none"}` | no | 20 | **6 (30.0%)** | 0 | 71.5% |
| B | omitted | **no** | 24 | **14 (58.3%)** | 0 | 41.2% |
| C | omitted | **yes** | 77 | **7 (9.1%)** | **43 (55.8%)** | 90.9% |

Fisher two-tailed: A vs C `p = 0.0245`, B vs C `p = 0.0000`, A vs B `p = 0.0755`.

Arm **B is the one that had never been run**, and it is the reason the tool is declared rather than the
`tool_choice` simply being dropped. Removing the suppression without offering an answer tool is
**worse than either other arm**: the model, now free to call something and offered only the agent's
tools and `context_guru_expand`, calls one of those. Directly observed on the wire by logging every
reply's content blocks — `thinking,tool_use:context_guru_expand` with **no text block at all**, which
the text-only extraction reads as the empty string and files as unusable. Arm B also lost 5 asks to the
90 s `llmCallTimeout` against 0 in arm A and 1 in arm C.

So the three shapes are: suppress the call and the model argues its verdicts in prose (arm A's failures);
allow the call with nothing worth calling and the answer is lost into somebody else's tool (arm B);
allow it and declare the right tool, and 55.8% of replies come back schema-shaped, at cache-read price,
with the rest still read by the unchanged prose parser (arm C).

`tool_choice` is not free in every form either. Naming a tool wrote a **second** cache entry (8,378
against the 8,268 already cached), so `tool_choice` does participate in the key when it names a tool,
even though `none` does not. Omitting it entirely is what reads the prefix for free.

The residual 9.1% in arm C is dominated by a reply with a `thinking` block and no answer at all. That
is a separate defect, present in every arm, and it is tracked apart from this component's contract.

#### The verdict tool is advertised only where it can be used

`context_guru_adjudicate` is appended to the `tools` array of every request on the **Anthropic** route
whose pipeline **contains `extract_llm_sweep`** — and nowhere else. It costs a measured 946 bytes at the
head of the cacheable prefix, so both conditions matter:

- **Pipeline membership.** A preset with no sweep can never adjudicate. `off` is the control arm of every
  published comparison in this repo, and injecting there perturbed the baseline of all of them.
- **Provider.** `prefixAskerFor` returns nil for anything but Anthropic and `cheapmodel/openai.go` has no
  `CompletePrefixed` at all, so on the OpenAI route the definition is unreachable by construction.

Neither condition varies per turn — pipeline membership is fixed per **config document**, the provider
by the route — so the prefix stays byte-stable for every request under a given config and never flaps.
That is the distinction the cache argument actually requires: it forbids gating on something that
changes turn to turn, not on something fixed for the config. (Not "fixed at config load": `tenancy.go`
rebuilds a tenant's `*Pipeline` when the config document changes, mid-session. A config change that adds
or drops this component has already invalidated the prefix for much bigger reasons than 946 bytes.)

Because the model is told not to call it and sometimes still would, a call the **agent** makes is
answered on the response path before the client is written to — **except** when the model calls it
alongside a *client* tool in the same assistant turn. The response loop cannot continue a turn whose
other `tool_use` only the client can execute, so it hands that round over whole and
`adjudicate.AnswerStrayCalls` repairs it on the next request: the agent pays one turn, the session is
fine. `/stats` publishes `adjudicate_stray` either way — measured 0 across all three passes of arm C.

### The trigger: the keep-alive ping

The two halves of this component want **opposite** cache states:

- the **ask** needs a WARM cache — it reads an entry that must still exist, or the call pays fresh for
  the whole transcript;
- the **removal** wants a COLD cache — rewriting deep history on a live prefix forces a cache-write of
  the whole suffix at 1.25x fresh, and a warm removal almost never repays it (#491: 3.6% of 1,144 warm
  moments paid back, about −$900/week).

So the two halves happen at different moments:

1. **Ask at the keep-alive ping, in place of the ping.** The ping already reads the cached prefix to
   refresh it; the question is the same read plus an answer, so the answer is the only extra cost. There
   is no timer of its own. No keep-alive means no question, and a prompt under the keep-alive floor
   (80k tokens, or 20k except for a main thread that waits for a person or for an unknown cause; #444, #858) gets none. The summary call (`cache_aware_summarizer`) takes the ping first when
   it has material.
2. **Ask whenever there is at least one candidate.** No economic gate and no minimum of ten
   (`min_inventory` defaults to 1).
3. **Hold the answer**, per thread, in the store (`cg:swh:` namespace, pinned). While the cache is warm a
   held answer changes **no request**. Only `extract_llm` writes `cg:res:` now; the sweep keeps its own
   records (`cg:swd:`), so nothing replays a verdict before a cold request applies it.
4. **Recheck before use.** For each judged output the answer keeps its `tool_use_id` and a content hash of
   the message as the agent sent it. A verdict is dropped when the conversation is shorter than when it
   was judged (`conversation_shorter`), the output is gone (`output_gone`) or its bytes changed
   (`content_changed`), a later turn referenced it (`referenced_later`, from the co-reference index), or
   the agent expanded it (`expanded`).
5. **Apply on the next cold request** of the thread. The valid drops are replaced by a shape descriptor and
   a `<<cg:HASH>>` marker, and the original is stashed, so `expand` returns it byte for byte. Each drop
   writes a record, and every later request of the thread **replays** the same bytes, so the prefix the
   cold request wrote stays byte-stable. A warm request with an unchanged conversation never changes.
6. **A changed prefix** (a rewind, an edited turn, a fork) is cold from the change point on. Only the held
   drops **after** the first changed message are applied; the ones before it stay held. They are counted
   apart (`sweep_applied_changed_prefix`).
7. **Fail open.** A store that cannot hold an original refuses that drop and leaves the output in full. A
   panic anywhere in the apply restores every message it touched, writes no record, and forwards the
   request unchanged (`sweep_apply_panic`).

The old time window (`pre_expiry_seconds`: ask when `0 < remaining <= window`) is **removed** and the key
is ignored with a warning. It fired on 7 of about 4,170 requests, and when it fired the cache was still
alive: the removal forced a rewrite worth $0.57 and $0.45 against savings of cents.

**Models where the question breaks the cache (#422) get a plain ping.** On Haiku 4.5 and the older Sonnet
and Opus models, which keep only the last turn's thinking, the question strips earlier thinking blocks from
the cached prefix. When the conversation carries one, the keeper sends an ordinary ping and counts
`sweep_model_declined`.

#### Shadow mode

`shadow: true` (off by default, in no preset) asks, holds and rechecks exactly as above, and **applies
nothing, on any request**. On the first request after the ping it reports the ask; on the first **cold** request it runs
the recheck and reports what it would drop:

| event | meaning |
|---|---|
| `sweep_shadow_asked` / `sweep_shadow_proposed` / `sweep_shadow_proposed_tokens` | candidates asked about; drops the model voted for; tokens those drops would remove |
| `sweep_shadow_valid` / `sweep_shadow_valid_tokens` | proposed drops still valid at the cold request |
| `sweep_shadow_dropped_<reason>` | proposed drops the recheck turned down, by reason (above) |
| `sweep_shadow_wait_<cause>` | the thread's wait cause (#453) when it was asked: `human`, `own_tool`, `background`, `teammate`, `unknown`. (`retry` cannot occur here: a failed response never establishes a keeper entry.) Stored, never used to decide. |

They land in `request_components.events`, and a `cg.sweep.shadow` log line carries the same numbers.

#### The economic trigger (REMOVED in #404; kept here as the record behind #491)

> `econ_trigger`, `econ_ignore_ask_cost`, `reward_premium`, `min_pressure` and `block_fallback` are gone, and
> writing one is ignored: the config still loads, one warning names the key and the reason, and
> `SweepPingCounters().RetiredKeys` counts it. Every answer is now held for a cold request, so an
> in-request ask would only cost money, and the ping-time question never falls back to a full-price
> completion. The warm path is #491 and will design its own gate. The rest of this section describes
> what the removed trigger did.

`econ_trigger` was the warm-path experiment (#491): it asked **inside the request** when the economics
cleared, even while the cache was live, so it paid a real cache-write and had to clear a break-even
first. **No in-request ask remains.** A request only replays frozen decisions; the question is asked at
the keep-alive ping.

That break-even has three terms, and the third one is easy to forget because it is not a property of the
transcript:

| | |
|---|---|
| **benefit** | the mass removed, collected on every remaining turn — and discounted by how much of the inventory the adjudicator actually takes |
| **cost** | the cache-write the mutation forces, charged once, from the earliest dropped index to the cached boundary |
| **cost** | **the adjudication itself**, charged whether or not the answer turns out to be "drop something" |

Leaving that last term out is not a rounding error. Measured on iteration 025's pre-flight, it was the
*whole* cost: 9 asks authorised out of 9, six of which removed nothing, $0.4339 spent for $0.0017 of
value. The damage concentrated on the case where every candidate already sits past the cached boundary —
there the cache-write is genuinely free, which used to authorise unconditionally, and which is exactly
the case where the ask is the only thing being paid for.

Both the ask's price and the approval rate are **measured from this component's own asks** rather than
configured, for the same reason the rate card is preferred to a constant: a literal approval rate is one
workload's average wearing a threshold's authority. Two guards keep a self-referential gate from
strangling itself — a short warm-up, because a single ask can only ever report 0% or 100% of its
inventory, and a floor under the approval rate, without which one unlucky run of empty asks would
decline every future one and destroy the evidence that could revise the estimate.

#### The terms, and what the component knows about itself

Every turn the sweep may ask the model *"which of these tool outputs are spent?"*. That question costs
money, so a test decides whether to ask at all. Its vocabulary:

| term | meaning |
|---|---|
| **candidate** | one tool output being considered for removal |
| **inventory** / **batch size** | how many candidates go into a single ask (`offered` in the logs) |
| **approval** | the fraction of offered tokens the model actually agrees to remove. Offer 10,000, get 3,000 removed, approval is 0.30 |
| **the ledger** | a running record of what this component's own asks have cost and how much they removed — how approval gets *measured* rather than assumed |
| **warm-up** | the first three asks, before the ledger can average. Assumed values are used instead: approval 1.0, and a cost estimated from the request's shape |
| **floor** | the lowest approval the ledger will report, 0.05. A guard so a measured zero cannot drive the expected saving to zero and disable the component outright |
| **premium** | how much a removed token is believed to be worth relative to the cache read it saves (`reward_premium`, default 1). The only term in the test that is a *belief* rather than a measurement — see [What the break-even cannot price](#what-the-break-even-cannot-price) |

The ledger holds four running totals — asks, dollars spent, tokens offered, tokens actually removed — and
derives two predictions for the next ask: cost as `dollars / asks`, and approval as `removed / offered`.

**So approval answers "is the question worth asking?"** — when this component pays to ask, how much does
it get back? A poor track record predicts a poor next ask, and the price stops being justified. It is the
component observing its own history.

Two things that vocabulary hides and that matter:

- **The thing being asked is the ADJUDICATOR, not the agent.** It is a second call to the same model,
  judging which outputs are spent. The agent doing the task never sees it. A low approval means the
  *judge* kept the outputs, not that the agent did anything.
- **A low approval is not automatically a failure.** It means the judge found those outputs still
  load-bearing, and that may be correct. If they genuinely are not spent, declining to pay for the
  question is the right answer.

**Which is exactly what makes the estimator dangerous: it is self-referential.** It predicts its own
future from its own past, and its predictions determine what evidence it receives. Predict low, do not
ask, learn nothing, keep predicting low — defensible at every individual step and permanently wrong if the
early samples were unrepresentative.

That is not hypothetical. On the iteration 026 probe the first three asks all carried **three** candidates,
a batch size this repo had already measured as one where the model does not act (about 94% kept when shown
a single output, against 58% dropped at ~15). One drop out of nine candidates, approval measured near
zero, clamped to the 0.05 floor — and because approval sits in the DENOMINATOR of the break-even, 0.05
multiplies the turns-to-repay by twenty. A real decision at `need=36, have=7` was declined that would have
read `need≈2` at approval 1.0. After that no ask cleared the bar, so no new sample arrived, and the
estimate stayed floored.

**The floor prevents approval reaching zero. It does not prevent the estimator getting STUCK**, which is
the failure that actually occurred, and the deeper defect is one of shape rather than value: approval is a
CURVE in batch size and the code stores a single point on it. One scalar cannot express "a batch of three
will not yield but a batch of eight will", and that sentence is both true and necessary. Tracked in the
issue on the approval estimate.

#### When the trigger declines — and why it is usually *not* "no turns left"

The condition is `need > have`:

```
have = estimated turns before the request fills the window
need = turns of saving required to repay the one-time costs
     = ceil( (11.5 × rewritten  +  askUSD / cache_read_rate)
             ─────────────────────────────────────────────── )
                        offered × approval
```

Which gives **three** routes to a decline, not one:

| route | meaning |
|---|---|
| `have` falls | near the window ceiling, few turns left to collect on — this is the "no turns left" case |
| numerator rises | the question got expensive (more uncached prefix to read), or the rewrite reaches deeper |
| denominator falls | less mass on offer, or a measured approval rate saying the model will not take much of it |

**In the iteration 025 pre-flight only the last two fired.** `have` actually *rose* over the run, 27 → 120,
and the trigger declined anyway:

| | first ask | at the first decline |
|---|---|---|
| `offered` | 11,011 | 6,014 (÷1.8) |
| `approval` | 1.00 | 0.328 (÷3.1) |
| `askUSD` | $0.0161 | $0.0498 (×3.1) |
| **`need`** | **8** | **127** |
| `have` | 27 | 120 |

The numerator tripled as the ledger learned what an ask really costs; the denominator fell 5.6x as the
inventory thinned and the approval rate came in. **17x on `need`, while the turns available got better.**
So the decline meant *"the question now costs what it really costs, and what is left to ask about cannot
repay it"* — not *"we are running out of runway"*.

That is the shape to expect, because **the sweep eats its own lunch.** The first asks remove the large,
obviously-spent outputs (13,122 and 1,676 tokens here); what remains is smaller, while the ask's price
holds or climbs as the uncached prefix grows. The profitable sweeps happen and then the trigger shuts
itself off, which is why there is no call cap — it is self-limiting.

There is a second-order effect worth noticing in that table: `have` jumped from ~25 to ~120 immediately
after those first two removals. Taking 15k tokens out shrank the request, so more turns fit before the
window fills — **the sweep's own success bought it more runway**, which then part-funded the later asks.

#### Why there is no context-pressure floor

A natural-looking economy is "do not even evaluate the trigger until the context is, say, 70% full — that
saves paying for asks early in a conversation". **This component deliberately has no such floor, and on
the measured workload it would disable it completely.** Every ask in the pre-flight fired between
**13.9% and 29.3%** of the 64k window:

| ask | pressure | tokens removed |
|---|---|---|
| 1 | 29.3% | **13,122** |
| 2 | 13.9% | 1,676 |
| 3–9 | 18.3% – 23.5% | 0 – 1,194 each |
| 10 | 25.4% | **5,978** |

A 70% floor blocks all ten, and the two asks doing most of the work — 19,100 of 26,528 tokens between
them — are the *first* and the *last*, both under 30%.

Two reasons this is structural rather than a quirk of one run:

- **A pressure floor is also a HORIZON CAP.** The horizon is `turns x (1/p - 1)`, so a floor at pressure
  `p` puts a ceiling on the very term that authorises firing: 9x`turns` at 10%, 1x at 50%, **0.43x at
  70%**, 0.11x at 90%. At a 70% floor a transcript needs twelve assistant turns just to show a horizon
  of five. And the floor does not merely cap the multiplier, it *selects* for low turn counts — the
  requests that reach 70% fastest are the ones with few enormous tool outputs, which is precisely the
  shape this component exists to act on. Both factors fall together.
- **A pressure gate on a component that relieves pressure cannot fire once the component works.** The
  request stays at 20% *because* outputs are being removed. Requiring high pressure first is requiring
  the fever before the medicine that prevents it.

**Measured on iteration 024, whose firings are the only large sample that exists.** Counting only the
firings that still repay once priced against a correct window (74 of its 203):

| floor | firings kept | removal value lost |
|---|---|---|
| 10% | 57 of 74 | 8% |
| 20% | 51 of 74 | 12% |
| 30% | 48 of 74 | 21% |
| 50% | 39 of 74 | 37% |
| **70%** | **4 of 74** | **67%** |

So a floor is defensible at **10–20%** and destructive above about 30%. `min_pressure` exists for the
narrower job its own entry describes — keeping the ask ledger's warm-up samples off transcripts where
nothing has been superseded yet — and 0.70, tried in iteration 026, blocked 127 of iteration 024's 203
firings on its own and left the component firing zero times in a $65 run.

A free part of the same economy is `min_inventory`, which declines before any model call and raised
`sweep_inventory_below_min` **38 times** against 20 econ decisions in one run. It is not a substitute:
iteration 024's firings commonly carried **three** candidates, so a floor of 7 blocks a further quarter
of them.

#### What the break-even cannot price

`S x T > 11.5 x W` values a removal at **the cache reads it saves**. On the one iteration where this
component demonstrably helped, that is not what it was paid in.

| iteration 024, arm B | |
|---|---|
| sweep spend | **$20.26** |
| cache savings it banked | **$0.72** |
| ratio | **28:1 against** |
| task accuracy | 0.486 → **0.608**, 8 tasks better, 0 worse, clustered p = 0.0078 |
| cost per task | $2.808 → $3.419 (**+21.8%**) |
| steps per task | 24.3 → **29.0** (+19.4%) |
| cost per **step** | $0.1156 → $0.1179 (**+2%**) |

Read the last two rows together: the sweep's own overhead was 2%; the entire cost increase was **more
steps**. And the accuracy gains land exactly where the steps do — the 8 tasks that improved took +10.2
steps on average, the 7 that did not took −1.2. **The mechanism is trajectory headroom, not token
savings**, and headroom appears nowhere in the break-even.

`reward_premium` is where that gap is stated, in config, falsifiably: it multiplies the benefit, so a
premium of 20 says a removed token delivers twenty times the read it avoids. Priced at face value the
break-even authorises **19%** of the removal value that produced iteration 024's result; at a premium of
20 it reaches about **53%**. Two independent routes — sizing the premium to reproduce those firings, and
dividing that run's spend by its banked savings — both land near **28**.

**It cannot rescue a zero horizon.** `ceil(need/premium) >= 1 > 0`, so a request with no turns left
refuses at any premium. That is what the next section is about, and the two changes only work together.

#### The horizon is measured on the request the removal will leave behind

`T` used to be computed from the request **as it arrived** — which asks "how many turns remain if we do
nothing" and then charges the removal against that answer. At high pressure the two differ by everything:
a 90k request against a 64k window has no turns remaining and returns 0, so no benefit can ever repay it,
while the same request with 52k removed sits at 60% of the window with real turns ahead.

On iteration 024's own decisions the horizon was **exactly zero on 51 of 203 firings (25%)**, and a zero
refuses unconditionally. The growth *rate* still comes from the pre-removal request, because the rate is a
fact about history that already happened; only the *room left* is a fact about the future.


### When the cache read does not happen

`PrefixUsage` is returned rather than merely recorded, so the component gates on it. A read of zero is
**always counted** (`sweep_prefix_cache_read_ZERO`) — a silent miss looks identical to a working call
except on the bill. A read **below the last real turn's read** is counted too
(`sweep_prefix_cache_read_below_turn`): the question lost part of a prefix that turn could still read,
as a model switch does. The rule is the read rule only, so a write alone is
not refused. A write cap of min(2% of the prefix, 2,000 tokens), counted as `sweep_prefix_cache_write`,
exists in the code and is off; one constant, `prefixAskWriteCapEnabled`, turns it on. The provider never reads an entry that ends at a text turn, so a correct
question writes some tail; the read, not the write alone, shows the prefix held (#721).

The question leaves every byte of the turn it reads as sent, the last message's breakpoint included,
and copies that breakpoint onto its short "Understood." bridge only while the request stays at or under
the provider's 4 breakpoints (#776). The breakpoint names the turn's cache entry. A question that moved it
away refreshed only its own new entry, so the plain ping after it found the turn's entry expired and wrote
the whole conversation again.

It then **declines**: there is no fallback (#404). A question that reads nothing, or that writes the
agent's prefix again, is not acted on and the ordinary ping goes out. A failed prefix ask is logged at
WARN with the session and the gate it raised, so the reason is never visible only inside a rejection
string.

### The model is not a free choice here

Unlike `extract_llm`, this component cannot compact with any model you name — and the asymmetry is
structural rather than an oversight. `extract_llm`'s prompt **carries** the output it is compacting, so
any model can read it. This component's prompt carries an inventory, and the outputs are read from the
**prompt cache of the model being asked**. Only the request's model has that cache.

So `model.source: config` is not a cheaper configuration of this component, it is a broken one: the ask
would read nothing and degrade to paying fresh for the entire transcript. A `model` block is therefore
**refused** with an error naming that reason, rather than accepted and silently corrected.

### Safety

Every failure path resolves toward **keep**. A wrong keep costs tokens on one turn; a wrong drop is a
silent, permanent loss the agent does not notice and cannot ask about.

1. **A drop that names an outstanding obligation is refused**, not performed.
2. **Unsure defaults to keep** — a missing, malformed or unparseable verdict leaves the output
   verbatim.
3. **A fabricated obligation quote is counted.** It argues for keeping, so it is not dangerous, but
   it is the only remaining signal that the model is inventing, since nothing else it returns is
   content. Checked whitespace-insensitively on a miss, so a re-wrapped line does not cry wolf.
4. **An unanswered criterion field is tolerated and counted.** Requiring it would collapse yield
   against a model that omits it; ignoring it would hide that the forcing function never ran.
5. **A dropped output stays recoverable** — marker written, original stashed, `expand` resolves it
   byte-for-byte. The decision is frozen and replayed on later warm turns, so the saving survives and
   the cached prefix stays byte-stable.
6. **The descriptor transports nothing.** It is computed from the output's shape — content class,
   line count, record count, token count — by our code. No head peek: for a record set the first rows
   say nothing about whether the field you want is in there.

The prompt **never mentions recoverability**, even though the drop is recoverable. Measured:
reassuring the model that removals "stay recoverable on request" produced 91% removal at 6%
live-kept. Telling a model its mistakes are cheap makes it careless. The operator gets the safety
net; the model does not get to hear about it.

### Configuration

| key | default | what it does |
|---|---|---|
| `min_tokens` | 1000 | Per-output floor for naming a candidate in the inventory. Every line is paid fresh, and a small output's removal cannot repay the marker it leaves behind. At 3000 this produced **zero** extractions across 3,437 production requests. |
| `min_inventory` | 1 | Fewest candidates worth asking about; below it the sweep does not ask. It was 10, because the model's judgement is a function of how many candidates it **compares** (shown one output it scored 6% live-kept, ~15 together reached 58%). The question now replaces a ping, so a small inventory costs a small answer and a held answer is rechecked before use; `shadow` measures the real rates. Raise it to bring the old floor back. |
| `max_ask_batches` | 4 | How many batches of 12 outputs one sweep asks (at most 8). A list longer than 12 is split into balanced batches asked one after the other, each one more question and one more answer; the smallest outputs beyond `12 x max_ask_batches` are not asked (`sweep_over_ask_cap`). See [Batches](#batches-how-a-long-list-of-outputs-is-asked-max_ask_batches). |
| `shadow` | `false` | Ask, hold and recheck, report what *would* be dropped, change nothing. See [Shadow mode](#shadow-mode). Not in any preset. |
| `evidence` | `true` | Add the co-reference index's record to each inventory line (about 500 input tokens per question, under $0.003). Write `false` for the old prompt. It is **evidence the model weighs, never a filter** over the candidates — a pre-filter left about one candidate per request, collapsing a bulk arm into the per-output shape refuted at 6% live-kept. Also adds a paragraph teaching how to read the counters; counters with no explanation invite an invented reading. |
| `marker_mode` | `full` | `full` is the only mode that keeps a removal recoverable. |

Every other key is a **config error naming its reason**, not an ignored one. `strategy`, `rewrite`,
`aggressiveness` and `max_chars` because an adjudicator selects no strategy and produces no rewritten
text — a silently accepted `rewrite: false` would read as "verified deletion-only is on" when nothing is
being rewritten. `model` because only the request's model has the cache (above). `context` and
`context_messages` because the conversation *is* the cached prefix. `max_calls` because a list is asked
in batches of 12, up to `max_ask_batches`, and not bounded by a call count. `economic_gate` because it prices a per-output cheap-model call, which this is not.

### Batches: how a long list of outputs is asked (`max_ask_batches`)

One question used to keep the 12 largest outputs and drop the rest (`sweep_over_ask_cap`, #132). On a long session that
left most old outputs unasked. Now a list longer than 12 is **split into balanced batches** and asked **in sequence**:

- The batch size is 12. `k = ceil(n / 12)` batches. 16 gives 8+8, 23 gives 12+11. The largest-first order is dealt
  round-robin, so each batch mixes sizes. A list of 12 or fewer is **one question, as before**.
- `max_ask_batches` (default 4, at most 8) bounds the sweep. Outputs beyond `12 x max_ask_batches` (the smallest) are not
  asked and are counted as `sweep_over_ask_cap`.
- The questions run over the same cached prefix, under the thread's one claim and one question slot, so concurrency does
  not change. Each batch is one more question, so it costs one more answer.
- Each answer is judged on its own, and by the shared cache-read rule (`prefixAskCacheOK`) on its own.
- **A batch that fails fails open.** An error, a refused cache read, a truncated reply or an unparseable one: its outputs
  are left out of the held answer (they were never judged), so the next question may offer them again. The other batches
  still count. Counted as `sweep_batch_failed`, with the reason in `sweep_batch_failed_by`.
- All verdicts are merged into **one held answer**, keyed by tool-use id, with no output judged twice. The next cold
  request does **one recheck and one cut**.
- The answer cost is the sum of every batch's usage. `sweep_ask_batches` counts the questions asked.
- **The keep-alive cost rule prices every question the sweep will ask**, not one: `k x (prefix read + answer guess)`.
  A set `keepalive_max_usd_per_ping` caps it. With none set, the value rule decides: the `k` questions must cost less
  than the one miss they protect. The rule weighs the calls against that miss alone, so one idle span can cost more
  than one miss in total. If the rule admits fewer than planned, the sweep asks that many and leaves the smallest outputs unasked
  (`sweep_batches_lowered`, `sweep_over_ask_cap`). If it admits none, the ordinary ping goes out.
- **A batch never starts after the sweep's deadline.** The keeper's timeout (300 s) bounds the whole sweep and each
  question has its own 90 s bound, so `k` slow questions could add up past it. The rest are skipped
  (`sweep_batch_skipped`) and the ones already answered are kept.
- **A panic in one batch is one failed batch** (`batch_panic`): the answers before it are kept. The thread stays
  marked asked (the batch's model call may already have been paid for), so the next ping is plain and a repeating
  panic does not pay again on every ping.
- The ceiling's answer guess is 4,000 output tokens per question. A real 12-verdict reply is about 7,000, so the ceiling
  **under-prices one answer by about 1.8x** (and the number is left as it was). Read the per-ping ceiling with that
  tolerance, and remember it is now multiplied by the number of batches.
- The keeper's second-line stop (a question that wrote more than it read) judges the usage **summed** over the batches.
  A write-heavy batch can be masked by another batch's read. The per-batch cache rule still gates each batch.

The reply budget stays at the flat 16,000 tokens per batch. 12 is the batch size because one reply carries a verdict (with a
verbatim quote) for every output in it, and a reply cut off mid-array parses as nothing. A cut reply now loses its batch
and not the whole sweep.

### The warm path (#491, off by default, in no preset)

The cold apply never fires for a session that never goes idle. `warm: true` adds a second way, behind an
economic gate.

1. **Trigger, a rule.** On a warm request of a thread, at most once every `warm_every_n` requests
   (default 30). Only when old outputs could pay back a rewrite even if every one were dropped: each at
   least `min_tokens` (1,000) and at least `warm_min_age_turns` (default 30) model turns old. The removable mass must also be at least `warm_min_mass_frac` (default 0.20) of the conversation. The expected turns at the trigger are the warm turns the thread has run so far, capped. Every refusal is counted by reason (`keepalive.sweep_warm.trigger_refusals`). Each applied sweep leaves a record in `keepalive.sweep_warm.recent_sweeps`: tokens removed, conversation before and after, the gate's numbers and the net it expected.
2. **What to drop, the model.** The same question as at the ping, plus a file clause for a file read:
   `file_read=yes later_edits=N later_rereads=N`. It comes from tool names and tool input paths only. No
   path and no output text reaches the question.
3. **In the background.** The question runs after the request is forwarded, under the thread's ping claim
   and the shared question slots. A thread never has two questions at once. It reads the ping registry's
   existing copy of the conversation and keeps none of its own, so it asks only on a thread the keep-alive
   can ping (counted as `not_registered` otherwise).
   **A list longer than 12 is asked in balanced batches, by the same function the cold sweep uses**
   (see [Batches](#batches-how-a-long-list-of-outputs-is-asked-max_ask_batches)), up to `max_ask_batches`.
   The answers merge into ONE waiting answer, so the gate below decides once over all of them. The same
   rules apply as at the ping: each batch is judged on its own by the shared cache-read rule, a failed
   batch is left out, a panic keeps the thread marked asked, and the outer bound is the keeper's 300 s.
4. **Held in memory only.** The answer waits in a bounded per-thread map (256 threads, 30 minutes). It is
   never written to the Store. A restart loses it, which drops nothing.
5. **On a later warm request:** recheck as the cold apply does, then the gate, then apply. Apply only if
   `removed x read rate x expected warm turns` is more than `rewritten x (write rate - read rate)`. The
   rewrite is what comes after the last cache entry the provider can still reach. It looks back about 20
   content blocks from the previous request's last breakpoint. A drop farther back than that reaches only
   the fixed system prompt and tools, so the rewrite is the **whole conversation**. A drop inside it
   rewrites only the tail from the drop. In 6,968 recorded Opus calls every large cache drop read back
   exactly the fixed size, so a deep drop costs about ten times what it removes. Sizes
   come from the provider's billed count of the previous turn: the rewrite scales by billed over local
   size of the whole prompt, the removed content by the family factor (never more than that ratio). A
   missing billed size refuses. Expected warm turns are the thread's own warm run, capped at
   `warm_max_turns` (default 60, twice the question interval), times a wait-cause weight read off the
   request (last message a tool result 1.0, a person's message 0.5, other 0.75).
   **A refusal keeps the drops that passed the recheck, in memory only.** The next question's answer is
   merged with them by tool-use id. Each output counts once, and the NEWER verdict wins, a newer keep
   included. Every apply attempt rechecks the whole merged set, and a carried drop that fails the recheck
   leaves for good. The gate decides once on the surviving set. Accept means one cut, then the set is
   cleared. Refuse keeps the survivors. A carried set that was already refused is not retried on each warm
   request: the trigger asks a new question, and the gate runs when its answer arrives. The set is bounded:
   30 minutes from the OLDEST question that still contributes a verdict (a refusal does not make it
   younger), at most 256 carried drops (the oldest go first), and a conversation that gets shorter clears
   it. The trigger does not count carried drops. It prices every candidate as dropped, as before.
   A carried drop survives only if the next question does not cover its output, or also drops it. A question
   that covers it and keeps it overrides it.
6. **Same apply as the cold path.** Same markers, stash, drop records and replay. A cold request, or a
   changed prefix, that meets a waiting answer applies it as the cold apply does, with no gate.

**Every decision is recorded, accepted or refused.** `keepalive.sweep_warm.recent_decisions` (last 50, thread as a hash
label) lists each trigger and apply-gate decision with D (tokens removed, local and billed), R (tokens rewritten, local
and billed), N (expected warm turns), the wait-cause weight, the full and content ratios, deep or not, the gate's saving
and rewrite in USD, and the reason. Each decision also writes one INFO line (`cg.sweep.warm_decision`) with the same
numbers and no content. A refused apply books the same numbers as events on the row
(`sweep_warm_refused_removed_tokens`, `_rewrite_tokens`, `_expected_turns`, `_deep`).

`warm_gate_price_model` (unset, in no preset) is a **diagnostic**: the gate prices its saving and rewrite with that
model's rates (for example `claude-opus-5`), for a test run on a model the price table prices at $0. Only the gate's
decision uses it. The dashboard and `/stats` price the real model. It is logged once at start and shown as
`keepalive.sweep_warm.gate_price_model`, so such a run is never mistaken for a normal one. A model the rate card
does not know falls back to the built-in rates and is counted (`price_model_unknown`).

A decision also records `proposed`, the recheck's losses by reason (`dropped`), and the carried and new
counts and tokens. The recheck's reasons are booked BEFORE the gate, as `sweep_apply_dropped_<reason>`, so
a refusal shows them too. A held answer judged on a longer conversation than the request has is dropped
and counted as `held_shrunk` (decision reason `conversation_shrunk`). An empty proposal is
`no_drop_proposed`. `no_valid_drop` means the recheck threw out a whole proposal.
Carried-set counters in `keepalive.sweep_warm`: `carried_merged`, `carried_overridden`, `carried_refused`,
`carried_expired` (a carried set that aged out; an answer never refused that went stale is `held_expired`),
`carried_capped` (carried drops the 256 cap evicted); event `sweep_warm_carried_drops`.

Counted apart: `sweep_applied_warm`, `sweep_false_ref_warm`, `sweep_warm_gate_accept`,
`sweep_warm_gate_refuse_<reason>`; in `/stats` under `keepalive.sweep_drops` (`applied_warm`,
`false_drop_rate_warm`, `false_drop_rate_cold`) and `keepalive.sweep_warm` (trigger, question and gate
counts with refusal reasons).

### Sweep v3: rules and one big cut (`selector`, off by default)

Sweep v3 is a **setting** of the warm path. It is not a new component. It needs `warm: true`. It is off unless you write one
of its settings. With none written, the warm path runs exactly as described above.

A cut is one big removal, made late, when the conversation is near the point where it would be compacted anyway.

1. **Sweet spot.** The sweep tries a cut when `P >= fill(C) x C`.
   - `P` is the billed prompt of this thread. `C` is the **effective context**: where the client compacts, not the window.
     `C` is the summarizer's fraction of that point when a summarizer is in the pipeline (`c_source: cutfrac`), else the
     compaction point when it is known (`compaction`), else the window (`window`). `C` needs an exact window.
   - A compaction point comes from the operator (`compaction_point` in the `MODEL_PRICES` table), or from the built-in
     table (measured or assumed). A model with no entry has none: the built-in table calls it `window_fallback`, and v3
     treats that as the window.
   - Claude Code compacts a GLM near 167k billed of a 200k window. Without the field the sweet spot is 0.70 x 200k = 140k,
     which is a share of the window and not of where the client acts. State it and the sweet spot is 0.70 x 167k = 117k:
     `- {match: "rits/zai-org/glm-5-3", in: 1.00, out: 4.00, window: 200000, compaction_point: 167000}`.
     `compaction_point` is in billed tokens. It does not change `window`.
   - The summarizer and the dashboard (the compact-episode span, the summarize ledger and the replay cap) read the same figure, so an operator value applies to them too. Nothing changes
     unless the field is set.
   - `fill(C)` is `fill_small` (0.70, a general rule of 70% of the effective context) at `C <= 200k` and `fill_large` (0.6) at `C >= 1M`. It is linear in `C` between.
2. **One cut per round.** After an accepted cut, the next one waits until `P` has grown by `min_drop_frac x C` since the cut.
   A refused cut does not start this wait. The sweep asks the judge no question during the wait.
3. **Meaningful drop.** `D >= min_drop_frac x P` (default 0.15). `D` is the rule drops and the judge drops that survive the recheck.
4. **Payback.** The warm gate above. The saving is priced on **N only**: the turns until the compaction would have come
   without the cut, `N = (C - P) / g`, where `g` is the billed growth per turn. It is capped by `warm_max_turns` and
   weighted as before. The rule is: count until the compaction would have occurred, given the context growth. If the session
   ends before N, the saving is not collected. The reason is that a cut only **delays** the compaction. Compaction at N
   removes the dropped outputs anyway, so a saving counted past N would be paid for by a compaction that happens regardless.
   The gate accepts when `saving > rewrite` (strictly), as #720's does. The decision log also shows `N'`
   (`turns_after_cut`), the turns counted from the prompt after the cut, `(C - (P - D)) / g`, for reading only: nothing prices
   on it. N and N' come from one function (`turnsUntilCut`), shared with the co-reference horizon.

   **`compaction_premium_usd` (default 0, an experiment knob).** It exists to find out whether cutting as much as possible
   improves quality at all, with cost as a constraint and not the goal. When a cut postpones the compaction (N' is more than
   N, which is any cut that removes something in the `cut` turns model), the gate adds the premium to the saving side and
   accepts when `saving_to_N + premium > rewrite`. With 0 the gate is the cost gate above: saving to N, no credit. A high
   value (for example 10) effectively turns the cost gate off in a $0 test, while the Opus-priced cost is still logged
   (`saving_usd`, `rewrite_usd`). Every apply-stage decision logs `premium_usd` and `passed_on_cost` (true when the saving to
   N beat the rewrite by itself), so a run shows which cuts needed the premium. `/stats` counts the accepted cuts as
   `v3.cuts_on_cost` and `v3.cuts_on_premium`. Do not leave a premium set in production.

`selector` picks who chooses the drops:

- `judge` (default): the model, as before. Protected outputs are not offered.
- `rule`: rules only. **No model call.**
- `hybrid`: the rules, then the judge on what the rules did not decide. It is **one** cut: nothing is applied while the
  question is out. If the judge gives no answer, the rules go alone, through the same gates (`hybrid_rules_only`).

The same rules cover the keep-alive ping question and the cold apply. With `selector: rule` the ping stays a plain ping (no
model call, and no copy of the conversation is kept, so the ping counts as `sweep_no_candidate`; `ping_refused_rule` fires only for a
candidate left from before a config change). With `judge` or `hybrid` the ping question never offers a protected output, and
in `hybrid` it does not offer a rule-decided one. A stored answer applied on a cold request skips protected outputs
(`cold_protected_filtered`), so an answer made before a config change cannot drop them. A cold or changed-prefix apply counts
as a cut and starts the growth wait.

The rules read tool names, input paths and commands from the request in flight. They store nothing.

- `file_reread`: a file read whose same path was read again later, or edited or written later.
- `build_rerun`: a build, test or lint run in a shell tool whose same command (white space collapsed) ran again later.
- `unreferenced` (rule (c), off by default; `rule_unreferenced: true`): a tool output that nothing later references. It is the
  recheck's `referenced_later` signal, from the same code (`coref.IndexNovel`), run over the whole later conversation: no
  later model turn or tool call reuses an identifier the output introduced (a path, an id, a quoted value). An output that
  introduced no identifier is never chosen. `rule_unreferenced_min_age` (default 30) is how many tool calls newer the output
  must be. Setting `rule_unreferenced` switches v3 on. It needs `selector: rule` or `hybrid`.
- An output that already has a `<<cg:...>>` marker, or that the agent expanded, is never chosen.

Never dropped, by rule or by judge: outputs of `protect_tools` (tool names), outputs whose call path matches `protect_paths`
(globs; `*` stays in one folder, `**` crosses folders), the newest `protect_last_n` tool results (default 10), and anything
expanded in this session.

`not_in_sweet_spot`, `cut_point_unknown`, and in rule mode `drop_too_small` and `no_rule_drops`, are counted once per `warm_every_n` warm requests. Each leaves a `cg.sweep.warm_decision` line with D, D/P, C, `c_source` and `rule_d` (D by rule, for example `rule_d=build_rerun:567,unreferenced:8901`). `rule_d` is on every apply-stage decision line, accepted or refused, `does_not_pay` included.

**Tier target (`tier_target`, off by default).** Some prices bill the whole request at higher rates above a prompt size
(OpenAI GPT-5.4 and later above 272K, Haiku 5.5 above 100K). Below the sweet spot the sweep does nothing. With
`tier_target: true`, a request above such a line may be cut to just below it. It does nothing without v3 and does not
switch v3 on. The lines and rates come from the price table (`Price.Tiers`), not from constants. A flat price has no line.
- **Goal.** `line - margin`. The margin is 8 turns of the session's billed growth, at least 4% and at most 10% of the line
  (10.9K to 27.2K at 272K). It keeps the next turns from crossing back at once.
- **Gates.** The cut must reach the goal (`tier_line_not_reached` otherwise). Then the warm gate runs with tier rates: the
  saving is the step down in the per-turn read cost, counted for the turns until the prompt grows back to the line, at most.
  The rewrite is the cache write after the cut. Output is not counted. A request in the sweet spot keeps today's gate.
- **No growth wait.** A request above a line, below the sweet spot, is not held by the growth wait (`min_drop_frac x C`,
  150K at C = 1M). The tier gates decide when the next cut may happen. In the sweet spot the wait stays.
- **Cost.** A question the sweep asks is priced at the tier rates of its own prompt size (`TokenRates.Cost`).
- **Same cut.** The marker and the stash are the same as for every other cut.

**Dry run (`dry_run`, an experiment, off by default).** For a paired test of Context Guru in the path with no cut ever. With
`dry_run: true` everything runs as a normal v3 run, but no drop is applied on any path: warm, cold (a Store or a memory
answer), changed-prefix and the v3 cold branch. The gates run and their decision lines are written. Each cut the gate
accepted is logged as `cg.sweep.dry_run_cut`, with a real cut's fields (`billed_prompt`, `cut_point`, `c_source`,
`dropped_billed`, `d_share_of_p`, `p_share_of_c`, `rule_d`, `premium_usd`, `passed_on_cost`), and counted in
`v3.dry_run_cuts` (the drops in them in `v3.dry_run_drops`, the last cuts in `v3.dry_run_recent_cuts`).
- **No growth wait.** A would-be cut does not start the growth wait. The prompt never shrank, so a wait would make the run
  ask less often than a run with cuts does before its first cut. The result is that a dry run attempts a cut at every paced
  request in the sweet spot.
- **The forwarded request is the request of a run whose sweep drops nothing:** no message changes, nothing is stashed, no
  marker is made, and no drop record is written (`cg:swd:`, `cg:swx:`).
- **What Context Guru still adds to the wire in a dry run.** These are not sweep drops and `dry_run` does not touch them:
  the `context_guru_expand` tool (appended to `tools` when the pipeline can mint a marker and the store persists), the
  `context_guru_adjudicate` tool (when `extract_llm_sweep` is in the pipeline, on Anthropic and Responses), the
  cache-breakpoint work of `cacheinject` if it is in the pipeline (the placement of `cache_control`), the one-hour head TTL if it is switched on, and every other component in the
  pipeline. The keep-alive pings and the judge's questions are separate requests to the provider; they are not in the
  forwarded body. A pair test should hold these the same on both arms, or list them as the arm difference.

**Did the agent go back?** With v3 on, the drop record also stores the tool name and a **hash** of the file path or command of the call that produced the output. The path is never stored. On each later request the sweep hashes the path or command of the later tool calls and matches them against those hashes. Each drop is counted once, as `reread_after_drop`, by source and by kind. With `dropped_by_kind` it gives a re-read rate.

The drop record in the Store carries the name of what chose the drop (a rule, or `judge`). It is a name only. An expand reads it, so the expand rate can be shown per rule.

Counters, in `/stats` under `keepalive.sweep_warm.v3` and in the decision log (`d_share_of_p`, `p_share_of_c`):
`dropped_by_kind` (applied v3 drops by the class of the tool: `read`, `edit`, `command`, `other`) and `reread_after_drop` (later tool calls that went back to what a drop removed: the same file read or edited again, or the same command run again; `total`, `by_source` (a rule name or `judge`) and `by_kind`), `expands` (first expands of v3 drops, by what chose them: a rule name or `judge`; with `rule_drops` and `judge_drops` it gives the
expand rate per rule), `recent_refusals` (the last refusals made before the gate, with D, D/P, P/C, C, `c_source` and D by rule; the gate's own refusals are in the decision log),
`c_source` (how often C came from `cutfrac`, `compaction` or `window`, counted once per `warm_every_n` warm requests), `refused` by reason (`not_in_sweet_spot`, `drop_too_small`, `waiting_for_growth`, `does_not_pay`, `cut_point_unknown`,
`no_rule_drops`, `ping_refused_rule`, `cold_protected_filtered`), `rule_drops` by rule, `judge_drops`, `hybrid_rules_only`, `cuts`, and `recent_cuts` (C and its `c_source`, D as a share of P,
P as a share of C).

### How many warm turns are left (`warm_expected_turns`)

The warm gate collects its saving over N more warm turns. N comes from one of three models, and the decision log says which
(`turns_model`), with the raw N before the cap (`turns_raw`), the cut, and the growth per turn:

1. **`expected`** when `warm_expected_turns` is set: N = max(expected - warm turns so far, 0).
2. **`cut`** otherwise: the session is assumed to run until it is **cut**. The cut is the `cache_aware_summarizer` or
   `summarize` trigger's fraction of the window when one is in the pipeline (`trigger.min_request_frac`), else the full window.
   N = (cut - the current billed prompt) / (the average billed growth per turn on this thread). The growth restarts when the
   billed prompt shrinks (a client compaction, our own sweep, a rewind). Billed sizes only.
3. **`so_far_fallback`**: the warm turns so far. Used when the growth is unknown or not positive, there is no billed size, the
   window is only a family guess (the summarizer's own trigger refuses to act on a guessed window too), or the session is
   already past the cut. `turns_why` says which.

`warm_max_turns` caps N in every model, and the wait-cause weight applies on top.

The `cut` model needs an **exact** context window, as the summarizer's own trigger does. For a model the public map does
not list (a GLM behind a gateway, a preview id), an agent builder supplies it with a `window:` in the `MODEL_PRICES` table
(`MODEL_PRICES=<file>`); an operator's table is authoritative, so it counts as exact. See
[`deploy/service/prices.example.yaml`](https://github.com/rossoctl/context-guru/blob/main/deploy/service/prices.example.yaml).

### Counters

At the ping (published in `/stats` under the keep-alive block): `sweep_asked`, `sweep_held`,
`sweep_model_declined`, `sweep_no_inventory`, `sweep_already_asked`, `sweep_no_candidate`,
`sweep_hold_no_tool_id`, `sweep_ask_batches`, `sweep_batch_failed` (with `sweep_batch_failed_by`, the reason),
`sweep_batch_skipped` (the same count as the per-request event `sweep_batch_skipped_deadline`),
`sweep_batch_over_cap` (every candidate left unasked by any limit: `max_ask_batches` or the cost ceiling, the same
candidates `sweep_over_ask_cap` counts per request), `sweep_batches_lowered`, `keepalive_sweep_substituted`, `keepalive_sweep_ask_failed`,
`keepalive_sweep_over_budget` (counts both refusals: over the cap and not worth it), `sweep_batch_by_index` (per batch position: asked, items, judged,
fabricated, to see whether later batches judge worse), and `sweep_gates`: the adjudication's own gate and event names
(`sweep_kept`, `sweep_unparseable`, ...) summed over ping-time questions.

In a request: `sweep_applied_cold`, `sweep_applied_changed_prefix`, `sweep_apply_declined`,
`sweep_apply_panic`, `sweep_apply_dropped_<reason>` (the recheck's reasons), `sweep_false_ref`.

### Is it dropping things the agent needs? (the false-drop rate)

There is no production shadow phase before `xhigh`, so every drop is watched from day one. A drop is
**false** when a later turn needed it:

- the agent **expanded** the marker (`sweep_expands`, `sweep_expand_tokens`: charged to the sweep and taken
  off its saving), or
- a later turn **used something the dropped output introduced**, without expanding it
  (`sweep_false_ref`, `referenced_later`).

A drop that is both counts once. `false_drops / applied` is the **false-drop rate**, per thread and overall:
in `/stats` under `keepalive.sweep_drops` (threads under a hash label, never a session id), and on the
Components tab beside the sweep's row. If it is high, pull the sweep from `xhigh`. Everything behind it is
ids, hashes and counts. No output text is stored to compute it.

### The money

- **On the cold request** the credit is the removed tokens at the cache-write rate (1.25 x the input price).
- **On each later request** of the thread it is the removed tokens at the rate that request paid.
- **The expands of sweep markers come off the credit**, at the write rate.
- **The answer cost** (thinking tokens included) is booked **once**, on the ping row the question replaced,
  as the summary's call is. It sits in its own column (`sweep_answer_usd`), beside the credit, and is not
  taken off the credit a second time: the component's net already carries it as model spend.

The two to **alert** on:

- **`sweep_drop_refused_obligation`** — the model tried to remove an output it had, in the same
  reply, just said was still needed. The removal did not happen; that is the invariant. But a
  non-zero rate means the contract is not holding.
- **`sweep_quote_fabricated`** — the model cited transcript text that is not in the transcript. It is
  inventing evidence, and this is the only signal that says so. The quote is checked against the body the
  model READ (the stashed body the question was appended to), not the newest request: a quote from a message
  newer than that body is real and is not counted. It changes only this counter, never a drop decision.

Diagnostics, visible at `/stats` under the component and as
`cg_component_gate_declines_total{component="extract_llm_sweep",gate="…"}`:
`sweep_unparseable` (a text reply, with no foreign tool call, that did not parse), `sweep_reply_truncated` (a
different fix from unparseable: raise the budget, not the prompt), `sweep_reply_other_tool` (the
model called a tool that is not the sweep's own verdict tool — checked before the text parse, so this
also covers a reply that carries text AND a foreign tool call), `sweep_reply_empty` (no text and no
tool call at all), `sweep_verdict_unusable`,
`sweep_verdict_unknown_label`, `sweep_verdict_duplicate_label`,
`sweep_verdict_missing`, `sweep_prefix_cache_read_ok`, `sweep_prefix_cache_read_ZERO`,
`sweep_prefix_cache_write`, `sweep_prefix_cache_read_below_turn`, `sweep_no_asker`, `sweep_no_prefix`, `sweep_stale_prefix`,
`sweep_ask_failed`, `sweep_inventory_of_one`, `sweep_kept_everything` (a deliberate keep-all, which is
**not** a failure) and `sweep_drop_would_not_shrink`.

Counted at the ping (keep-alive block of `/stats`): `sweep_concurrency_full` (every question slot was
busy, so the ping stayed plain), `sweep_ping_panics`, `sweep_model_declined` and
`sweep_ask_needs_shadow`. `sweep_summary_owned_ping` (the summarizer had a candidate for the thread, so it
owned the ping, and the sweep did not ask, also when the summary then declined) and
`sweep_summary_in_flight` (a summary was already running for the thread, so the sweep did not ask) are
counted there as well, and so is `sweep_ping_thread_busy` (an earlier substitute still held the thread,
so the ping stayed plain). `sweep_not_registered` is counted at the **request**, not at a ping: the
keep-alive cannot ping that thread, so the request kept no conversation copy. It is in the same
`/stats` block.

The removed economic trigger's names (`prefix_rewrite_repaid`, `prefix_rewrite_not_repaid`,
`econ_ask_not_repaid`) and the fallback's (`sweep_fallback_*`) are no longer produced.

### Enabling it on real traffic

The sweep asks at the keep-alive ping and holds the answer. **Until the cold apply exists (PR C of
#404) it asks only with `shadow: true`**, and the held answer changes no request. Turn shadow on for a
subset of sessions first, with keep-alive on:

```yaml
components:
  extract_llm_sweep:
    shadow: true        # ask at the ping, hold, recheck, report what it WOULD drop
    evidence: true      # the default
```

What to read, from `/stats` (keep-alive block) and the request events: `sweep_asked` and `sweep_held`
(did it ask?), `sweep_shadow_proposed` against `sweep_shadow_valid` (how many proposed drops were still
valid at the next cold request), and `sweep_shadow_dropped_<reason>` (why not). The drop share and the
false-drop rate come from these.

#### What to read, in order

**1. Did it fire at all?** `acted`, `sweep_prefix_cache_read_ok`, `sweep_adjudicated`. If `acted` is 0,
read `sweep_no_inventory`, `sweep_already_asked`, `sweep_model_declined`, `sweep_ask_needs_shadow` and
`sweep_concurrency_full` in the keep-alive block: each names a reason the ping stayed plain.

**2. Did it lose anything?** This is the question that decides whether to continue.

- `expand_unresolved_missing` **must stay 0.** It is the direct measure of a removal the agent then asked
  for and could not get back. It was 0 → 0 across iteration 028's arms with 105 drops performed.
- `sweep_drop_refused_obligation` — the model tried to remove an output it had just said was still
  needed. The removal did not happen, but a non-zero rate means the contract is not holding.
- `sweep_quote_fabricated` — the model cited transcript text that is not in the transcript. On this
  design it is the only signal that says the model is inventing.

**3. Did it pay?** Not from the dollar total — on LOCA the pass-level dollar difference was +4% and
paired per environment it was `+$0.077 ± $0.80`, i.e. noise. Compute the ratio instead, which is exact:

```
saved_tokens                     (component counter)
incremental cache creation       (arm with the sweep − arm without, or before/after enabling)
ratio = saved_tokens / incremental_cache_creation
```

**A ratio above 11.5 means the removals paid for the cache writes they forced; below it they did not.**
11.5 is `(2.50 − 0.20) / 0.20` — the incremental price of writing a token to cache rather than reading
it. LOCA realised **11.0**. Because the rewrite span is fixed by the shallowest removal, the lever is
**drops per invalidation** (`sweep_dropped / acted`; LOCA managed 8.75), not the number of asks.

#### A first deployment that answers the question

- **Enable for a subset of sessions**, ideally long-running ones with large tool results — that is where
  `S·T` is largest and where a null result would be informative rather than structural.
- **Record the ratio, not the dollar delta.** The ratio is arithmetic on counters and needs no control
  arm; the dollar delta needs one and is dominated by step-count variance.
- **Treat any non-zero `expand_unresolved_missing` as a stop**, not as a rate to tune.
- **Expect it to decline often.** On LOCA it asked 15 times in 286 requests and that was correct
  behaviour, not a fault. `sweep_kept_everything` is likewise a deliberate keep-all.

### What is not measured

Three questions the design records rather than answers. The full argument, including which
measurements refuted earlier versions of this design, is in `docs/proposals/sweep-adjudicator.md` in
the repository — deliberately not published here, because it is addressed to whoever changes the code
next rather than to whoever runs it.

1. Whether the obligation quote pays for its tokens. Requiring evidence halved false drops at batch
   size, which is the shipped shape, so the measurement applies — but it has not been re-measured
   here.
2. Whether a spent-ness judgement needs `context: full`. The default is `recent` because `full` is
   what the predecessor lost money on, not because `recent` was shown sufficient.
3. The **width of the pre-expiry window**. It defaults to the codebase's own clock-uncertainty margin,
   which makes it safe rather than optimal. Widening it fires on more turns and invalidates prefixes
   with more remaining TTL; nothing measures either side of that trade.
4. Whether the **co-reference evidence** helps. The 58%-live-kept figure that justifies this shape was
   measured with an index supplying `refs` / `ref_age` / `used_frac` per candidate; on `main` the model
   gets none and reasons from the transcript alone. Plausibly better — it is not limited to exact
   matches, and the index's blind spot was transformed reuse — but untested. `AdjudicationItem.Evidence`
   is the seam it will arrive through.
5. How often `sweep_prefix_cache_read_ZERO` fires in practice. That number decides whether the
   fallback default is right, and it is the first thing to look at after this ships.

---

## agentdiet

!!! note "In no preset"
    The `agentdiet` preset was retired. Use the component from a hand-written `pipeline:`.

!!! info "Offload (LLM) — lossy, reversible"
    A baseline reproduction of the published **AgentDiet** trajectory-reduction method: one
    cheap-model reflection per turn, on the step that has just aged past a fixed delay.

### Why it exists

`agentdiet` is a **comparable baseline**, not a recommendation. It reproduces the method from
*"Reducing Cost of LLM Agents with Trajectory Reduction"* (Xiao, Gao, Peng, Xiong — FSE 2026,
[arXiv:2509.23586](https://arxiv.org/abs/2509.23586)), which the authors call AgentDiet, so the
published approach can be A/B'd against context-guru's own reducers on the same traffic, agent and
benchmark. The paper reports **−39.9%…−59.7% input tokens** and **−21.1%…−35.9% total cost** at
unchanged task success on SWE-bench Verified and Multi-SWE-bench Flash.

### How it works

Its unit is the **step** — one assistant message plus the tool results that answered it — not one
tool output. Four things follow from that, and together they are what distinguishes it from
[`extract_llm`](extract_llm.md):

1. **A fixed age chooses the target, not size or economics.** When the agent has completed step
   `s`, only step `s − a` is eligible (`delay_steps`, a=2). The most recent `a` steps are never
   touched, so a bad reduction cannot corrupt what the agent is working on right now — the paper's
   protection against a malfunctioning reflection model.
2. **The model gets a sliding window of neighbouring steps**, serialized as XML
   (`context_steps`, b=1 ⇒ steps `[s−a−b … s]`). This is the part `extract_llm` structurally cannot
   do: seeing the steps around the target is what lets the model call content *redundant* (already
   stated nearby) or *expired* (mattered only to a finished sub-goal) rather than merely verbose.
3. **Two thresholds bound the spend.** A step below `min_step_tokens` (θ=500) never earns a call;
   and a reduction that comes back is applied only if it clears `min_saved_tokens` **or**
   `max_keep_ratio`, so a marginal rewrite does not pay a cache-write for a handful of tokens.
4. **A reduction is made once, then frozen.** Later turns replay the same bytes, so the request
   prefix stays stable and reductions accumulate over the session — which is what the paper gets
   for free by editing the agent's own trajectory in place.

The window is serialized in the shape the reflection prompt describes:

```xml
<step id="7">
<think>The fix works. Now run the existing suite to check nothing broke.</think>
<call tool="bash">{"command":"python -m pytest testing/test_collection.py -v"}</call>
<result id="0">… 74 collected, per-test PASSED lines, summary …</result>
</step>
```

### Before → After

```
before:  <result id="0">  … 74 individual "PASSED" lines … 73 passed, 1 xfailed in 4.48s
after:   ... (individual test lines omitted; mostly PASSED)
         ======= 73 passed, 1 xfailed in 4.48s  <<cg:…>> [full output: call context_guru_expand]
```

### Lossiness

Lossy but reversible — each reduced tool result is stashed under its own `<<cg:…>>` marker and
recovered via `context_guru_expand` / `GET /expand`.

### Configuration

| Key | Default | Meaning |
|---|---|---|
| `delay_steps` | 2 | *a* — steps of protection; only the step this far back is eligible. `0` is accepted for an ablation, but it targets the step the agent has just completed and so gives up the protection described above. |
| `context_steps` | 1 | *b* — steps of leading context in the window (`[s−a−b … s]`). |
| `min_step_tokens` | 500 | *θ* — a step below this is not worth a reflection call. |
| `min_saved_tokens` | 400 | Apply the reduction if it saves at least this many tokens… |
| `max_keep_ratio` | 0.8 | …or if it keeps less than this fraction of the step. |
| `model.source` | `incoming` | LLM source: `incoming` or `config` (the cheap model). The endpoint and credential for `config` are the host's own (`CHEAP_MODEL*` env vars on the standalone proxy); this block never names one. |
| `model.model` | *the source's own model* | The reflection model, on that source's endpoint and credential. The method's economics depend on it being much cheaper than the agent's. |
| `marker_mode` | `full` | `full` (reversible) \| `summary` \| `off`. |
| `cache_tail_only` | `false` | Restrict new reductions to the uncached tail. See the warning below. |

`CONTEXT_GURU_AGENTDIET_TIMEOUT` (default `90s`) bounds one reflection call; `/stats` reports
`agentdiet_timeouts`, `agentdiet_errors` and `agentdiet_call_timeout_ms` beside it. A non-zero
timeout count means the budget is too small for the server's load, and that arm's savings are an
**undercount rather than a measurement**.

!!! warning "`cache_tail_only` defaults to `false`, unlike every other age-based offloader"
    The target step is chosen by age, so with `a ≥ 1` it is **always** inside the provider's cached
    prefix. A tail restriction would therefore make this component a silent no-op on every caching
    backend. The paper accepts one cache-write of the suffix per reduced step and counts it in its
    cost figures; because the decision is then frozen and replayed byte-identically, that write
    happens **once per step, not once per turn**. Set `true` only if you would rather keep the cache
    pristine and reduce nothing.

### Faithfulness to the paper

Defaults are the paper's tuned values (`a=2`, `b=1`, `θ=500`). `min_saved_tokens` (400) and
`max_keep_ratio` (0.8) come from the authors' artifact, whose apply-gate is
`saved >= 400 || keep < 0.8`; Algorithm 1 in the paper states this more simply as
`l_orig − l_reduced > θ`. The artifact's form is the default because it is what produced the
published numbers — set `min_saved_tokens: 500` and `max_keep_ratio: 0` to reproduce the paper's
stated gate exactly.

Three deviations, all forced by where context-guru sits:

- **The reduction is written in place**, into the step's tool-result messages. The paper's reflection
  module replaces the whole step with one assistant message; here only
  [`summarize`](summarize.md) changes the message count, and it must run alone for that reason.
  Tool results are where **63%** of trajectory tokens live by the paper's own accounting
  (30.4K of 48.4K).
- **Tool-call arguments are not reduced.** On Anthropic traffic bifrost's schema does not model
  `tool_use` blocks, so their name and input are not visible to any component here and the assistant
  message is not even rewritable. That forgoes the paper's `str_replace_editor` redundancy case
  (~25% of trajectory tokens) and is the main reason to expect a smaller reduction here than the
  published 39.9%–59.7%.
- **The prompt is written from the paper's description** of its four parts (job, format, the three
  waste categories with the examples the paper names, and the anti-loss guidelines) rather than
  copied from the authors' artifact. `components.Model` is one prompt in / text out, so the paper's
  system + user + assistant-prefill + `</step>` stop sequence is folded into a single prompt and the
  reply is parsed defensively instead (prose, code fences and a missing close tag are all tolerated;
  an unparseable reply reduces nothing). One case is declined rather than guessed: a `<result>` block
  whose `id` is missing or unparseable is used only when the step has a single result. On a step with
  parallel tool calls it is dropped, because placing it at `id 0` would put one tool's compressed
  output into another tool's message — smaller, so the never-worse check would pass it, and then
  frozen and replayed for the rest of the session.

### When it shines

Long agentic coding sessions with verbose tool output — test runs, build logs, directory listings —
where the same step is re-sent on every subsequent turn. Its `expired` category is the one signal no
other component here computes.

### When it's inert

Fewer than `b + a` completed steps; a target step below `min_step_tokens`; a reduction that fails the
apply-gate; no model available (it then replays what it already froze and reduces nothing new); or a
trajectory whose tool outputs are all small — GAIA-shaped traffic, where the median text tool output
is well under θ.

### Run it alone

The old `agentdiet` preset (retired) ran `[format, agentdiet]` on purpose. The method's claim is what **one**
age-targeted reflection achieves; stacking context-guru's own offloaders beside it would reduce the
same tool outputs first, and there would be nothing left to attribute.

---

## cache_aware_summarizer

Offload (LLM). Replaces the middle of a long transcript with one model-written summary — the same
output shape as [`summarize`](summarize.md) — but builds the **summarization call** differently, so
that call can reuse a prefix the backend already holds instead of paying fresh prefill for tokens
it has already seen.

Run it **alone**: it changes the message count, and `apply`'s count-change rebuild re-emits each
retained message's original raw bytes by matching them exactly, so a message another component
edited in place fails to match and is re-marshalled instead.

### Two ways to use `cache_state`

`trigger.cache_state` has two values: `any` and `pre_expiry`. Pick one.

**`any` — summarize now, use it now.** As soon as a turn crosses the size threshold, the
component writes a summary and uses it on the very next request. This is the simple choice: use
it to shrink an oversized conversation as soon as possible.

**`pre_expiry` — prepare a summary, but hold it until the cache goes cold.** Writing a summary
into a request the provider still has cached forces a full re-write of everything after it — the
same cost as if the cache were cold already, paid early for no reason. `pre_expiry` avoids this:
it writes the summary in the background, near the end of the cache's life, and holds it in
**reserve**. Nothing changes about the request sent upstream until the cache actually goes cold.
Only then does the reserve get used.

**The summarizer never changes how long the cache stays warm.** That is set by the cache
strategy (`keepalive_max_pings`). A summary call takes the place of one ping, counts the same way
a ping does, and never adds an extra one.

#### What happens, turn by turn

| | `any` | `pre_expiry` |
|---|---|---|
| **The summary call happens** | On the turn that crosses the size threshold | On a turn landing in the last minute before the cache would expire — or, since real turns rarely land in so narrow a window, at a keep-alive ping inside that same window |
| **The summary is used** | On the very next request | Only once a request actually arrives with the cache cold |
| **A normal keep-alive ping** | Not affected | Replaced by the summary call once there is a threshold-crossing summary to write |
| **Later keep-alive pings, before the cache goes cold** | Not affected | Stay plain pings, UNLESS the reserve has enough new material to be worth refreshing (see below) |
| **A request before the cache goes cold** | Sends the summary, like any other request | Sends the full conversation, unchanged |
| **A request once the cache goes cold** | Sends the summary, like any other request | Sends the summary for the first time |

#### Refreshing the reserve costs money, so it has to earn it back

A `pre_expiry` reserve can go stale: the conversation keeps growing while the reserve still only
covers the point it was written at. A later keep-alive ping can refresh it — write a new summary
covering the larger conversation — instead of sending a plain ping.

**That refresh is not free, so it only happens when it pays for itself.** The rule: refresh only
when the money a cold return will save is at least as much as the refresh **adds** to the ping it
replaces.

- A refresh at a planned keep-alive ping takes the place of that ping. Both read the whole
  conversation from the cache, so that read is paid either way. This holds when the summary call
  reads the same cached bytes as the ping: the `prefix_ask` path, which is every Anthropic request
  on the proxy.
- What the refresh adds is the **reply**: about 2,000 output tokens instead of 1, about $0.02 on
  Sonnet 5.
- The money it saves is the new material it folds in, priced at what writing it on a cold return
  would have cost (the cache **write** rate).

An earlier version of this used a fixed size instead — refresh once 6,000 new tokens had piled up.
That number was borrowed from a different decision (`resummarize_tokens`, which still controls
when a TURN re-derives its summary) and was too small for the cost it was weighed against then:
6,000 new tokens are worth about $0.015 on a cold return at Sonnet 5's prices, and the rule
counted the whole call, about $0.20 at 900,000 tokens, as the cost. A second version kept the
whole call as the cost. That asked for roughly 80,000 new tokens at 900,000 tokens, and it asked
for more as the conversation grew, although the read is paid by the ping anyway.

**Today the rule weighs the saving against the extra cost only (#1144), in the case above.** On
Sonnet 5's prices a refresh pays after about **8,000** new tokens, whatever the size of the
conversation: `$0.02 ÷ $2.50 per million`. The number adjusts automatically for other models' prices.

| | Cost the rule weighs | New tokens needed (Sonnet 5) |
|---|---|---|
| `refresh_cost: extra` (default) | about $0.02, the reply | about **8,000**, at any prompt size |
| `refresh_cost: full` | the whole call: the read and the reply | about **80,000** at a 900k prompt |

**These cases still weigh the whole call**, because no ping is replaced or the read is not shared:

- the **extra slot** (the one request after the planned pings are spent; a declined refresh sends
  nothing there);
- the `messages` path, where the pipeline builds the request itself;
- `model.source: config`, where another model reads the conversation with its own cache.

- **The per-ping spending cap does not change.** It still compares the whole call with the cap,
  because it limits what one keep-alive request spends.
- **To keep the old rule,** set `refresh_cost: full` on `cache_aware_summarizer`.
- **The first reserve** has no cost test. That did not change.

#### What it costs, at 900,000 tokens on Sonnet 5

Sonnet 5 prices: $2 per million input tokens, $0.20 per million cache-read tokens, $2.50 per
million cache-write tokens, $10 per million output tokens.

| | Full history (900k) | Summary (80k) |
|---|---|---|
| **A warm turn** (cache read) | $0.18 | $0.016 |
| **A cold return** (cache write) | $2.25 | $0.20 |

So on a cold return, sending the summary instead of the full history saves about **$2.05**. On a
warm turn it saves about **$0.16**. One summary call itself costs about **$0.20** (it reads the
whole 900k conversation to write the new summary).

#### Does the user come back? The return rate decides whether a reserve pays

A `pre_expiry` reserve pays only if a request **arrives after the cache has gone cold**. Before the
cache goes cold the reserve is not used, and if nobody comes back it is never used. So the
summary call is a bet on one number: **p, the share of idle sessions whose next request finds the
cache cold.**

**The cold point is later than the last turn's TTL.** The summary call reads the cache, so it renews
it, and later keep-alive pings renew it again (see Limits below: the reserve "gets used only after
pinging stops"). On a 1-hour cache with a summary call near minute 59 and no more pings, a request
finds the cache cold only after about minute 119.

**The break-even.** Using the Sonnet 5 example above (900k tokens): a cold return saves
$2.25 − $0.20 = $2.05.

- **The usual case: the call takes the place of a keep-alive ping.** Real turns rarely land in the
  last minute (see the table above), so the first `pre_expiry` call usually replaces a ping. The
  ping's read was going to be paid. The extra cost is only the reply, about $0.02. **The reserve
  pays when p is above about 1%.**
- **The rare case: no ping would have run.** The extra cost is the whole call, $0.20 (the read and
  the reply). The reserve pays when p is above about 10%.
- Both are lower bounds on the value. After a cold return, every warm turn on the summary saves
  about $0.16 more.

**The refresh rule had two errors, and they go in opposite directions. #1144 fixed (a). (b) is still open.**

- **(a) It counted the full call as the cost (fixed by default; `refresh_cost: full` restores it).** The code compared the saving with the read of the
  whole conversation plus a reply (the "own cost" described above). A refresh at a planned ping takes
  the place of that ping, so the read is paid either way. The extra cost is only the reply, about
  10 times less. This makes the rule refresh **too seldom**.
- **(b) It counts the saving as certain (p = 1).** For a session that never comes back, this makes
  the rule refresh **too often**.
- With the marginal cost, a refresh pays when `p × new tokens × $2.50 per million > $0.02`, so
  after about `8,000 ÷ p` new tokens. That is about 16k tokens at p = 49% and about 48k at p = 17%.
  The rule today uses p = 1, so it asks for about 8k. **For a session with a low p, such as a
  subagent, it refreshes at a small expected loss.** A per-session p would fix that.

**Measured return rates.** One developer's traffic through one proxy, Nov 8–15 (the dashboard's
`requests` table, real requests only, keep-alive pings left out). The sample is every gap of at
least 54 minutes after a request with a cached prefix of at least 100k tokens:

| Thread | Gaps | Back at 54–60 min | Back at 60–119 min | Back after 119 min | Never came back |
|---|---|---|---|---|---|
| Main agent | 80 | 3 | 23 | **39 (49%)** | 15 (19%) |
| Subagents | 48 | 1 | 6 | **8 (17%)** | 33 (69%) |

- **p is the "after 119 min" column**, when the summary call is the last renewal. Each further ping
  moves the cold point out by one TTL, so with more pings p is lower.
- "Never came back" means that the thread sent no later request in the data. No such thread ended
  within 24 hours of the end of the data, so the cut-off does not bias it much.
- A subagent seldom comes back, because its task has ended.
- **Both rates are far above the 1% break-even of the usual case.** The subagent rate is above the
  10% break-even of the rare case too.
- **p depends on the session.** The proxy already records facts that predict it: main thread or
  subagent, the wait cause (`waiting_for`), the prefix size, and the session's own past gaps. A
  per-session estimate is not built.

#### Who keeps the saving: subscription or API key

- **On an API key,** every token a summary saves is the user's money.
- **On a subscription,** the user pays a fixed price. A saved token counts only as plan usage that
  the user did not spend.
  - For a user who stays far below the plan limit, the summary saves the provider's GPU time, not
    the user's money. The user still loses detail.
  - For a user who reaches the limit, the same saving is more work in each window.

#### Which to choose

- **Use `any`** for a session that is being actively worked on. It saves money starting on the
  very next turn — about $0.16 per turn at 900k tokens — and never pays the cold-return rewrite
  twice.
- **Use `pre_expiry`** when you want the agent to see the FULL conversation for as long as
  possible, and sessions often sit idle past the cache's lifetime (a user steps away, keep-alive
  pings run out, the proxy restarts). It keeps full detail in every warm turn and only pays the
  summary's cost where a full rewrite was going to happen anyway.

#### Why there is no "summarize on every turn, but only ever use it when cold"

`cache_state` used to have two more values — `cold` and `pre_expiry_or_cold` — that waited for
the cache to be free to invalidate before firing at all. Both were removed, for three reasons
found on a real corpus:

- **The downside they were avoiding was small.** Firing on a warm cache and getting it wrong
  (summarizing something that should not have been summarized yet) cost about **$0.84 across the
  whole corpus** — not nothing, but not the large risk the wait was priced to avoid.
- **Firing on a warm cache and getting it right pays back fast.** 2-3 turns.
- **Waiting does not even avoid the thing it was waiting for.** Committing a summary always
  takes two turns — one turn writes it, the next turn uses it. By the time a cold-gated version
  can use its summary, it has already paid the first full rewrite anyway.

There is no config value left that fires on every turn but only ever applies when the cache goes
cold — it was tried, and it cost more than it saved.

#### Limits

- **A proxy restart loses everything in progress.** Checkpoints and reserves are held in memory
  only, so a restart clears every session's. On Anthropic traffic, the previous request this
  component reuses is also held in memory only: the first request after a restart has nothing to
  build on (`cache_aware_summarizer_no_prefix`) and goes through unchanged. That same request
  becomes the new starting point, so the component can summarize again from the next turn — one
  turn lost, not more.
- **While keep-alive pings keep a session's cache warm, the cache never goes cold.** A
  `pre_expiry` reserve is only used once the cache actually goes cold, so as long as pings keep
  running, the reserve just sits there (refreshed only when it is worth it — see above). It gets
  used only after pinging stops: the session's ping budget runs out, keep-alive is off, or the
  session sits idle longer than keep-alive covers.
- **On some models, an earlier thinking block costs the whole cache read.** `claude-haiku-4-5`
  is the one measured, but the same documented behavior covers Claude 3.7 Sonnet, bare Opus 4
  and Opus 4.1, and bare Sonnet 4 and Sonnet 4.5 (every one of them keeps only the LAST turn's
  thinking block), and appending this component's own instruction strips every earlier one at
  once, which also shrinks the cache the backend actually reads. On those models this component
  declines rather than pay for a smaller read than expected.

#### When to use `summarize` instead

- **A much cheaper model should write the summary.** This component's whole saving depends on
  reusing the SAME model's cache, so pointing it at a separate, cheaper model defeats the point.
  `summarize` has no such restriction.
- **There is no previous request to build on** — right after a restart, or on a session's very
  first turn.
- **Your gateway does not accept resending the previous request's exact bytes plus one more
  message.**
- **A very large thinking budget is in use.** The reply allowance this component's call gets can
  shrink to almost nothing when a large thinking budget pushes past the model's own hidden output
  limit.
- **Tool output should be left out of the summary.** This component always sends the whole
  conversation, tool output included. `summarize` can leave tool output out
  (`include_tool_calls: false`).

### Technical notes

#### Why the call shape matters

`summarize` builds a fresh prompt — a preamble plus the rendered transcript as one user message.
That prompt shares no prefix with the conversation it describes, so the call is a cache miss on
every token.

This component sends **`[the conversation, verbatim and in order] + [one appended instruction]`**.
The rendered prefix is the one the agent's own request produced, so a prefix-caching backend can
charge prefill only on the appended suffix.

#### How far the reuse actually goes

The prefix that gets hit is one the **backend** has seen, and the backend only ever receives what
this proxy forwards. The agent keeps sending its full uncompacted history, but from the first
triggering turn onward the backend has received **compacted** requests — so there is no
full-history prefix upstream to match, and the shared prefix is roughly the pinned head.

Two consequences, both worth measuring rather than assuming:

- the saving is largest on the **first** compaction and smaller afterwards;
- sending the full growing history as a side call can **evict** the compacted prefix the forwarded
  request needs.

Judge this component on the backend's own telemetry — `vllm:prefix_cache_hits_total`, or
`usage.cache_read_input_tokens`, which the OpenAI client records — never on a savings percentage.

#### Where the instruction goes, and why it is per model

The appended instruction is an **operator** instruction, so `role: system` is the correct channel
where it exists: it is non-spoofable, and a trailing user turn on a long trajectory reads to the
model as more trajectory and gets summarized instead of followed.

But a system message at the **end** of the messages array is not universally accepted, and the
constraint lives in two different places — on Anthropic the **server** decides, on vLLM the model's
**chat template** decides (vLLM validates only that `role` is a string).

The two failure modes are not equally visible:

| | |
|---|---|
| **loud** | the provider returns `400 role 'system' is not supported on this model` |
| **silent** | a template **drops** or **hoists** the message. The model continues the task, and its next turn is recorded as the summary. |

`instruction_role: auto` resolves per model from
[`summarizer_model_profiles.yaml`](https://github.com/rossoctl/context-guru/blob/main/components/offload/summarizer_model_profiles.yaml).
That file has two parts: `system_models`, an allow-list of match strings that take the instruction as
`role: system`, and `profiles`, a provenance record that grants nothing and only says what was
established about each model. A pinned `instruction_role: system` for a model the allow-list does not
name **declines** at request time and increments `cache_aware_summarizer_unverified_system`, rather
than risking the silent case.

**`system_models` is empty, so every model resolves to `user` today.** The reason is that a profile
described a *model*, while what has to accept a trailing system message is the whole *path* to it.
The component requires a `components.MessagesModel` and only the OpenAI-shaped client implements one,
so every reachable deployment sends OpenAI-shaped requests — and a gateway translating those to a
native provider API may lift a mid-array system message into that API's top-level `system` field.
Measured against a LiteLLM gateway fronting Bedrock: `aws/claude-opus-5` with a trailing `role: system`
returned `400 … the conversation must end with a user message` on every call (the instruction had been
removed from `messages[]`), while the same request with `role: user` returned 200. End to end, the
`claude-opus-5` arm compacted nothing and reported only `cache_aware_summarizer_errors`; the
`claude-sonnet-5` arm, which resolved to `user`, cut 2228 tokens to 876.

To promote a model, verify the **path** — probe through the same endpoint and credential production
uses and confirm the instruction arrives last — then add its match string to `system_models`, or ship
a `profiles_path` override so the promotion needs no rebuild.

#### The call is detached, so compaction takes two turns

A summary here covers most of the transcript, so the call is large by construction and its budget is
300 s. Running that inline would stall the triggering turn by minutes, billed against the agent's own
timeout — `summarize_async.go` exists because that was already found too expensive on the request
path.

So the control flow is the same two-turn shape `summarize` uses: **the turn that triggers commissions
a summary and forwards untouched; the next eligible turn finds the checkpoint and splices.** The
detached goroutine reuses the shared flight registry and the global concurrency bound, so a saturated
proxy sheds compaction (`cache_aware_summarizer_async_refused`) rather than queueing a call nobody is
waiting for.

Read the `async_started` / `async_committed` **pair**: started without committed is a summary that was
paid for and lost, which no other counter would reveal.

#### Two gates, two different quantities

`min_tokens` asks *is the span worth a call*. `max_request_tokens` asks *can we afford the call* — and
they differ because the request carries the **whole conversation**, not the span.

`max_request_tokens` is a **refusal, never a truncation**. Truncating the conversation to fit is not
available: the appended-suffix shape is the entire mechanism, and a truncated conversation is a
different prefix that matches nothing. An over-large session declines and says so
(`cache_aware_summarizer_too_large`).

#### Reversibility and reuse

`marker_mode: full` (default) stashes the replaced span through `commitMark`, so a store that
**refuses** the payload causes the compaction to be skipped rather than leaving a `<<cg:HASH>>`
marker pointing at nothing. `StashRoom` is checked before the model call, so a summary is not paid
for and then thrown away.

`resummarize_tokens` (default 6000) keeps a checkpoint: the spliced summary is re-emitted
**byte-identically** on later turns until the untouched tail passes that threshold. Without it the
forwarded prefix would change at the head on every turn and the component would invalidate the
cache it exists to protect. The checkpoint namespace is shared with `summarize` — safe because both
must run alone, and `CoveredHash` rejects a checkpoint whose covered prefix has changed.

The model's reply is treated as **untrusted**: `sanitizeSummary` strips forged expand markers (both
spellings), the summary sentinel and a premature `</summary>` before the text is framed as
trustworthy earlier context. The whole trajectory reaches the summarizer, so planted text in any
tool output gets a long run at it.

#### Counters at `/stats`

| field | means |
|---|---|
| `cache_aware_summarizer_calls` | summarization passes paid for; this method's cost is per compacted turn |
| `cache_aware_summarizer_declined` | ⭐ no `MessagesModel` was available. **A declining arm compacts nothing and is byte-identical to `off` on every other metric** — read this before believing any delta |
| `cache_aware_summarizer_empty` | a call was paid for and returned nothing usable — the signature of a dropped or hoisted instruction |
| `cache_aware_summarizer_unverified_system` | declined a pinned `system` role for a model no profile verifies |
| `cache_aware_summarizer_refused_stash` | the store would not accept the span, so the compaction was skipped |
| `cache_aware_summarizer_profile_fallbacks` | `profiles_path` was unreadable, so the embedded registry was used |
| `cache_aware_summarizer_too_large` | declined because the outbound request would exceed `max_request_tokens` |
| `cache_aware_summarizer_async_started` / `_committed` | the **pair** is the signal — started without committed is a summary paid for and lost |
| `cache_aware_summarizer_timeouts` / `_errors` | fail-open paths; a timeout means the budget is too small for this load, an error means the route is wrong |
| `cache_aware_summarizer_no_prefix` | the Anthropic (`PrefixAsk`) path's first-turn case — nothing stashed yet to build on. Counted apart from `_errors`: this is routine, not a failure |
| `prefix_stash_oversized` | the proxy did not keep a request body because it was over the per-body cap (8 MB). That thread then has nothing to build on, so its later `_no_prefix` is the cap, not a first turn. Before #703 the cap was 1.5 MB, and every thread near a 1M-token window was over it |
| `cache_aware_summarizer_prefix_ask_used` | the call went through `PrefixAsk` rather than a `MessagesModel` — whether this component is actually reaching Anthropic traffic |
| `cache_aware_summarizer_cache_read_tokens` / `_cache_write_tokens` | the summary call's own usage — the direct answer to "is the call actually reading warm", this component's whole argument |
| `cache_aware_summarizer_truncated` | a reply cut off before its closing tag was rejected rather than spliced in as a looks-complete fragment |

Gates that explain a turn with no summary, in the order the component checks them: `summary_span_empty` (the transcript is shorter than `keep_last_turns`), `summary_span_empty_after_expand_trim` (content the agent expanded protects the whole span), `client_compaction` (the request is the client's own compaction: the gates below still run and the request is forwarded as before, but no call, deferral or keep-alive candidate is made, and a held deferral is dropped), `below_request_trigger`, `window_not_exact`, `cache_state_declined_<phase>`, `summary_span_below_min_tokens`, `request_over_max_tokens`, `no_model` / `no_messages_model`, then the role and stash checks. A turn that starts a summary records the event `summary_started`.

Two more counters, on the keep-alive side (`proxy`'s `/stats`, not this component's own): `keepalive_summary_substitute_refresh_paid` and `_refresh_not_worth_it` are the `pre_expiry` refresh money gate's own decision, one per keep-alive ping that had a stale reserve to weigh.

#### Not yet measured

The prefix-cache-hit improvement this design predicts is **unverified** — there is no live run
behind it yet. The counters and the backend telemetry above are how to establish it.

See also: [Components overview](../components.md) · [extract_llm](extract_llm.md) ·
[summarize](summarize.md) · [Choose a preset](../reference/presets.md)
