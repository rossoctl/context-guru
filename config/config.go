// Package config loads context-guru's configuration and builds a pipeline from
// it. One strict YAML struct serves both hosts (design D9): the proxy loads a
// file; a sidecar plugin hands its config: subtree to LoadBytes; a k8s
// ConfigMap/CRD just renders the same YAML.
//
// The pipeline: name-list controls order + enablement. Each component's own
// typed config lives under components:<name>; it's handed to the component's
// constructor verbatim, so adding a component makes it configurable with no
// change here. A preset expands to a default pipeline + component configs,
// which the explicit fields then override.
package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rossoctl/context-guru/cgskills"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/store"
	"gopkg.in/yaml.v3"
)

// Config is the whole configuration document.
type Config struct {
	Preset     string               `yaml:"preset"`
	Pipeline   []string             `yaml:"pipeline"`
	Components map[string]yaml.Node `yaml:"components"`
	Store      store.Options        `yaml:"store"`
	// Mode is the operating mode: sync (default) | observe. See #31 and
	// docs/how-to/operating-modes.md. Empty = sync, which is byte-identical to the
	// behavior before modes existed.
	Mode string `yaml:"mode"`
	// Observe tunes observe mode's off-path measurement; ignored in sync mode.
	Observe ObserveConfig `yaml:"observe"`
	// Cache holds the provider prompt-cache policies the HOST applies between and
	// around requests, which no component can reach: keeping an idle session's cached
	// prefix alive, and which TTL tier its breakpoints ask for. Both default to off.
	Cache CacheConfig `yaml:"cache"`
	// Expand tunes how expanded content comes back; see ExpandConfig.
	Expand ExpandConfig `yaml:"expand"`
	// Events turns on the structural event stream (accountant/events, accountant#85): one
	// OTel log record per request and per keep-alive ping, to a collector. Off by default.
	Events EventsConfig `yaml:"events"`
	// CGSkills says whether Context Guru's own Claude Code skills (the `cg-skills` plugin, package
	// cgskills) stay in the skills listing of a request: `auto` (the default, also when absent),
	// `keep` or `remove`. `auto` keeps them only while tool deferral is on, which is the `ultrahigh`
	// preset, so in every lower preset except `off` their lines are taken out of the listing and
	// cost nothing. `off` forwards every request untouched: it edits nothing, so this key does nothing there. `keep` leaves them in every preset. `remove` takes them out in `ultrahigh` too.
	// The decision reads the skill names only. A change of the value changes the listing, so it
	// breaks the prompt cache once, in a session that is already running.
	CGSkills string `yaml:"cg_skills"`
	// EffortOffer turns on the effort offer; see EffortOfferConfig.
	EffortOffer EffortOfferConfig `yaml:"effort_offer"`
	// EffortExperiment turns on the effort experiment; see EffortExperimentConfig.
	EffortExperiment EffortExperimentConfig `yaml:"effort_experiment"`
}

// EffortOfferConfig is the `effort_offer:` block. When Enabled, an answered effort offer (the
// model's question that ends with the offer marker, then a short "yes") becomes a per-message
// effort marker, so the effort level changes without a break of the prompt cache. See package
// effortoffer.
//
// Off by default. No preset turns it on by itself. The effort experiment turns it on in the
// `ultrahigh` preset (EffortExperimentConfig). A value the document sets here (true or false) is a
// manual override and always wins. It reads the offer marker and the one short user reply after it.
// It stores nothing.
type EffortOfferConfig struct {
	// Enabled is nil when the document does not say. The experiment then decides, and no experiment
	// means off.
	Enabled *bool `yaml:"enabled"`
}

// On reports whether the document turns the effort offer on by itself. Nil is off. It does not
// know the experiment: Config.EffortFlags gives the final answer.
func (e EffortOfferConfig) On() bool { return e.Enabled != nil && *e.Enabled }

// PresetUltrahigh is the name of the preset that the effort experiment needs.
const PresetUltrahigh = "ultrahigh"

// EffortExperimentConfig is the `effort_experiment:` block. It is experimental and off by default.
//
// The experiment is on only when the preset is `ultrahigh` AND Enabled is true. In every other
// preset the flag does nothing. When it is on, it turns on:
//
//   - the effort offer step (EffortOfferConfig), unless the document sets `effort_offer.enabled`;
//   - the effort guide: one text block at the end of the `system` field of a main-session request
//     (package effortoffer), which tells the model when and how to make an offer.
//
// Both work in the library, so every host gets them. They need no plugin, skill or hook.
type EffortExperimentConfig struct {
	Enabled bool `yaml:"enabled"`
}

// On reports whether the experiment is on for this preset.
func (e EffortExperimentConfig) On(preset string) bool { return e.Enabled && preset == PresetUltrahigh }

// EffortFlags is the one decision on the effort features of a document. offer says the effort offer
// step runs: a marker goes in after an answered offer. guide says the effort guide block goes into
// main-session requests.
//
// Precedence:
//
//  1. `effort_offer.enabled`, when the document sets it, true or false, decides offer.
//  2. Otherwise offer is on exactly when the experiment is on (preset ultrahigh and
//     `effort_experiment.enabled: true`).
//  3. guide is on when the experiment is on AND offer is on. So `effort_offer.enabled: false` also
//     turns the guide off: a guide without the step would make offers that change nothing.
//
// `effort_offer.enabled: true` alone (no experiment) turns on the step and not the guide. That is the
// behavior before the experiment existed.
func (c *Config) EffortFlags() (offer, guide bool) {
	exp := c.EffortExperiment.On(c.Preset)
	offer = exp
	if c.EffortOffer.Enabled != nil {
		offer = *c.EffortOffer.Enabled
	}
	return offer, exp && offer
}

// ExpandConfig is the `expand:` block: how content the agent expanded with
// context_guru_expand is given back to it on the turns after the expand.
//
// A block of its own rather than a key on each offloader, because the choice spans every
// offloader at once: an expanded output may have been compacted by any of them (the measured
// case in #407 was extract, which has no replay path to put a per-component switch on), and the
// restored copy is inserted by the host, not by a component.
type ExpandConfig struct {
	// FixedRestore, when true, keeps the expanded original COMPACTED at its own position and gives
	// the agent the content as a separate message labelled with the same <<cg:HASH>> marker,
	// inserted at a fixed anchor right after the turn that expanded it and re-inserted there,
	// byte-identical, on every later turn.
	//
	// Off (the default) is the behaviour before this existed: the original reverts to its full form
	// at its own position (kept-verbatim). That is a byte change deep inside the cached prefix and
	// costs a cache-write of the whole suffix — measured on session e8f16627, request 3556, as
	// $0.615 to restore ~300 tokens. Off by default until fixed restore has been measured on real
	// traffic. Anything that makes the anchor unusable (store eviction, a client-side compaction,
	// an edited history) falls back to the off behaviour for that turn.
	FixedRestore bool `yaml:"fixed_restore"`
	// InBandBreakpoint, when true, moves the last cache_control in `messages`, whoever placed it, to
	// the end of each
	// in-band follow-up request (#784): the request the proxy sends upstream after it answered an
	// expand call itself. The provider then caches the new content (the tool call and the expanded
	// original) instead of billing it as plain input. The mark keeps the client's TTL and count.
	//
	// Off (the default) because a cache write costs more than plain input (1.25x, 2x for 1h) and
	// nothing reads this entry: the client never sees the in-band tool call, so its next request
	// diverges before the mark. Only a later round of the same loop can read it. See
	// apply.MarkInBandFollowUp.
	InBandBreakpoint bool `yaml:"inband_breakpoint"`
}

// CacheConfig is the `cache:` block: provider prompt-cache policy that lives above the
// pipeline.
//
// It is not a component and could not be. A component runs while a request is in flight,
// and the expensive event here happens when NO request is in flight — a session goes idle,
// its cached prefix lapses, and the next turn re-bills the whole prefix at the creation
// rate. Measured on this service over 19,805 requests: 742 such requests (3.7% of traffic)
// cost $741.07, which is 23.6% of all spend, at $0.9987 each against $0.1178 for a request
// that hit — an 8.5x penalty. $584.83 of it sits in misses whose idle gap was under an hour.
//
// Every field is off or zero by default. KeepAlive spends the caller's money without the
// caller asking, so it is opt-in per account, capped, and reported per ping.
type CacheConfig struct {
	// Strategy names a set of the keys below (see strategy.go): none, auto, 1-ping, 2-ping,
	// 1-hour-head, 1-hour-on-wait, 1-hour-always, 30-min-ping. The proxy fills the keys the file does not set. A key the file sets wins. Empty:
	// no strategy, and the file behaves as it always did. An unknown name is a config error.
	Strategy string `yaml:"strategy"`
	// KeepAlive turns on the idle keep-alive: for a session that has been idle
	// IdleSeconds, re-read its cached prefix once so the provider refreshes the TTL.
	//
	// Off by default and deliberately so. A ping is a real upstream request that costs
	// real money on the caller's own credential — small money (a cache read is 0.1x base
	// input where re-creating the prefix is 1.25x, so the saving:ping ratio is 11.5:1),
	// but money the caller did not ask to spend. That is a consent decision, not a
	// default.
	KeepAlive bool `yaml:"keepalive"`
	// KeepAliveIdleSeconds is X: how long a session must be idle before the first ping.
	// 0 = DefaultKeepAliveIdle (240).
	//
	// 240 so that a ping and its whole timeout fit inside the cache: 240 s + the 60 s ping
	// timeout = 300 s, the 5-minute lifetime. Measured on a live proxy: 92 of 95 failed pings were
	// 60 s timeouts, and at 270 a ping that times out returns about 30 s after the cache expired,
	// so it can only lose the cache (#707). 240 lowers that risk; it does not remove it, because a
	// ping that runs to its timeout at 240 s still leaves no time to retry. The value 240 needs a
	// measurement (#716). The earlier 270 choice (#435) was for robustness to where
	// the provider's cache cliff sits, from replays that did not count failed pings.
	KeepAliveIdleSeconds int `yaml:"keepalive_idle_seconds"`
	// KeepAliveOpenAIIdleSeconds is the separate Responses ping interval for
	// GPT-5.6+ implicit caches. Their guaranteed lifetime is 30 minutes after
	// the latest write or reuse; the default leaves two minutes of margin.
	// Zero selects that default. It may be shortened for a controlled test.
	KeepAliveOpenAIIdleSeconds int `yaml:"keepalive_openai_idle_seconds"`
	// KeepAliveMaxPings is K: the most pings one idle span may send. 0 =
	// DefaultKeepAliveMaxPings (2).
	//
	// K is the main control on the one waste this mechanism cannot avoid — a session that has
	// ENDED looks exactly like one that is thinking.
	//
	// 2 rather than 3, and NOT as a dollars-for-volume trade: the dollars are not real. K=3's
	// +$5.72 over the 4.47-day window is $1.28/day against a bootstrap CI of [$95, $237] and a
	// 1.4x split-half swing — statistically indistinguishable. What K=3 costs IS measurable:
	// +34% pings (1,226 against 912) onto a gateway path that returned 180 HTTP 429s in the same
	// window; the worst single session goes −$2.42 to −$3.63, 50% worse, with total losses +41%,
	// against a promise to save money and not raise anyone's bill while 85 of 119 pinged sessions
	// already lose; and the credential hold window grows 33%, 14 to 18.7 minutes.
	//
	// The decisive one: K=3's extra value comes from pings FURTHER from the last real request,
	// which is exactly where the ping-onto-a-dead-entry failure lives — the single mode that
	// inverts the feature from saving 11.5x to paying 12.5x.
	//
	// If K=3's dollars are ever wanted, the lever is the prefix floor rather than K:
	// KeepAliveMinPrefixTokens at 50,000 with K=2 gives +$125.12 on 908 pings — the same money
	// for fewer requests, a shorter hold, and no extra exposure to the dead-entry mode.
	KeepAliveMaxPings int `yaml:"keepalive_max_pings"`
	// KeepAliveIdleSeconds1h and KeepAliveMaxPings1h are X and K for a session whose cache the
	// provider BILLED at the one-hour tier (see proxy.kaEntry.ttl1h). The proxy reads the tier per
	// session from the traffic, so one proxy serves a 1h subscription session and a 5m API or
	// subagent session side by side: the 5m pair above runs the second, this pair runs the first.
	// 0 = DefaultKeepAliveIdle1h (3540 = 59 min) and DefaultKeepAliveMaxPings1h (1).
	KeepAliveIdleSeconds1h int `yaml:"keepalive_idle_seconds_1h"`
	KeepAliveMaxPings1h    int `yaml:"keepalive_max_pings_1h"`
	// KeepAliveOneHourOnWait turns on 1-hour-on-wait (#1243), MAIN AGENT ONLY. Since v0.7.12 it is fallback D
	// (#1261): the main thread runs as auto (5-minute cache and pings) until its first cold rebuild of a prefix
	// of at least KeepAliveOneHourRebuildTokens, which is written at 1 hour; from then on it writes at 1 hour
	// and gets no pings. There is no probe and no 1-hour keep-alive ping: a 5-minute to 1-hour READ keeps the
	// entry on claude-haiku-5-5 (7 of 7, 2026-11-30) but not on claude-opus-5-5 (cold, 13 of 13), so the
	// result depends on the model. EVERY subagent thread behaves as without it. It holds on every route
	// and model.
	KeepAliveOneHourOnWait bool `yaml:"keepalive_one_hour_on_wait"`
	// KeepAliveOneHourRebuildTokens is the threshold of 1-hour-on-wait, which is fallback D (#1261). A main
	// thread runs as auto until its first cold rebuild of a prefix of at least this many tokens. That rebuild
	// is written at 1 hour, and from then on the thread writes at 1 hour and gets no pings. Simulated at
	// 150,000 tokens: hosted -12% against auto, owner's laptop -25%. 0 = DefaultKeepAliveOneHourRebuildTokens.
	// NEGATIVE (-1) turns D off: the thread stays plain auto.
	KeepAliveOneHourRebuildTokens int `yaml:"keepalive_one_hour_rebuild_tokens"`
	// KeepAliveOneHourAlways is the C opt-in (#1261): the MAIN agent writes at 1 hour from its first request,
	// on any route. It is an explicit opt-in and never a default: ON MOST USERS IT DOES NOT PAY OFF. Simulated
	// on Bedrock-shaped data (main threads only): hosted, 97 main sessions: +22% cost against auto, 77 of 97
	// worse, the 1-hour premium 39% of the cost. The owner's laptop: -25%. See the strategy 1-hour-always and
	// docs/how-to/cache-strategies.md.
	KeepAliveOneHourAlways bool `yaml:"keepalive_one_hour_always"`
	// KeepAliveMaxUSDPerPing is an OPT-IN flat cap: it refuses a ping whose projected cost exceeds
	// this. 0 (the default) means the operator set none, and only the value rule applies: a planned
	// ping chain must cost less than the miss it protects (keepalive.Policy.PingVerdict). The
	// loader does not fill the field, so a set value is always the operator's own. Summary and
	// sweep calls that replace a ping follow the same rule (#1439): unset means no flat cap, and a call
	// is allowed when its cost is below the miss it protects. A set value still caps each call.
	// DefaultKeepAliveMaxUSDPerPing is no longer a cap for them.
	//
	// PER PING and not per session, which is the opposite of the obvious design and is
	// measured. Ping cost is bimodal — p50 $0.0004, mean $0.0084, p99 $0.2275, max $0.3780 —
	// because 45.7% of pings fire on single-request sessions with ~1k-token prefixes, so the
	// variance to guard is between pings and not between sessions. A per-SESSION budget, by
	// contrast, truncates exactly the long large-prefix sessions that hold the value: capping
	// the window's pings per session at 20 drops the net from +$164 to $92.34, and at 10 to
	// $54.04. So the guard bounds the outlier ping and never the productive session.
	KeepAliveMaxUSDPerPing float64 `yaml:"keepalive_max_usd_per_ping"`
	// KeepAliveMaxBodyBytes is the largest request body the keeper holds for one thread. It is a
	// memory guard. The per-ping cost cap decides whether a ping is worth it. 0 =
	// DefaultKeepAliveMaxBodyBytes (32 MiB). Set 8388608 for the limit before #1100.
	KeepAliveMaxBodyBytes int `yaml:"keepalive_max_body_bytes"`
	// KeepAliveMinPrefixTokens is the billed-prefix floor a session must reach before it is
	// pinged at all, in the provider's own units (cache_read + cache_write of the previous
	// request). 0 = DefaultKeepAliveMinPrefix.
	//
	// This is the gate that makes the policy deployable rather than merely profitable.
	// Combined with skipping a session's FIRST request, it sends 9.8x fewer pings (912 against
	// 8,915 over the production window) for 1.7% less money, because what it drops is the
	// near-free pings on tiny prefixes. That matters twice over: those 8,000 requests are
	// real load on a gateway that already returned 180 HTTP 429s in the same window, and the
	// gate leaves 3,748 of 3,891 sessions untouched entirely — which is the fairness answer as
	// well as the efficiency one.
	KeepAliveMinPrefixTokens int `yaml:"keepalive_min_prefix_tokens"`
	// KeepAliveTerminalTools names the tools whose call ENDS an agent (#857). When the last tool
	// call of a response is one of them, the thread is done: no tool result comes back, so the
	// keep-alive plans no pings for it, and the wait cause reads "done". Absent: the shipped list
	// (StructuredOutput). An empty list (`keepalive_terminal_tools: []`) turns the rule off, which
	// is the behavior before #857: such a thread gets its pings.
	KeepAliveTerminalTools []string `yaml:"keepalive_terminal_tools"`
	// KeepAliveWaitPlan turns on the per-wait ping plan (#858). Absent: on. `false` is the one switch
	// that brings back the behavior before #858: MaxPings for every wait, time windows for every wait,
	// sweep questions during tool waits, and pings for a thread with no tool call yet. It does not
	// bring back one floor for every wait: with it false, keepalive_min_prefix_tokens applies to all.
	//
	// With the plan on, the ping count follows what the thread waits for. "Base" is
	// keepalive_max_pings:
	//   - its own tool (main or subagent): keep pinging until the result comes, at most
	//     keepalive_tool_wait_max_pings (default 8);
	//   - main, end_turn, background work: base + keepalive_background_extra_pings (default 3);
	//   - main, end_turn, a person: base + keepalive_human_extra_pings (default 1);
	//   - main waiting for a teammate, or a subagent waiting for its main agent: base;
	//   - a finished thread, or one with no tool call yet: 0.
	// Manager-strategy time windows then apply only to a wait for a person, and the sweep question is
	// not asked while a thread waits for its own tool. It applies to the 5-minute tier. 0 on the three
	// counts means the default. The three counts are at most 11, the highest strategy ping count.
	KeepAliveWaitPlan         *bool `yaml:"keepalive_wait_plan"`
	KeepAliveToolWaitMaxPings int   `yaml:"keepalive_tool_wait_max_pings"`
	// KeepAliveToolWaitMinPrefixTokens is the billed-prefix floor for a tool wait, a wait for background
	// work or a teammate, and every wait of a subagent thread. A main thread that waits for a person, or
	// for an unknown cause, keeps keepalive_min_prefix_tokens. It never raises the general floor: the lower of
	// the two applies. 0 = DefaultKeepAliveToolWaitMinPrefix. Read only while the plan is on.
	KeepAliveToolWaitMinPrefixTokens int `yaml:"keepalive_tool_wait_min_prefix_tokens"`
	KeepAliveBackgroundExtraPings    int `yaml:"keepalive_background_extra_pings"`
	KeepAliveHumanExtraPings         int `yaml:"keepalive_human_extra_pings"`

	// HeadTTL1h asks for the ONE-HOUR tier on the request's HEAD breakpoints (`tools` and
	// `system`) while leaving the trailing message breakpoint at 5 minutes — the provider's
	// documented mixed-TTL shape, in the order it requires (1h entries must precede 5m
	// ones, and the head precedes the messages by construction).
	//
	// Off by default for a measured reason, and NOT the one people expect. A blanket 1h TTL
	// loses money: the 2.0x write premium falls on every cache-creating request (14,499 of
	// them, −$773.00) while the benefit lands on 290 (+$754.66), net −$18.34. Re-labelling
	// only the head fixes that arithmetic — the premium is paid on 769 head-write events
	// instead — and simulates net positive at every head share, +$20.19 at f=0.10 to
	// +$60.56 at f=0.30.
	//
	// It is off by default, and it protects only the head. Whether the provider grants the 1-hour
	// tier depends on the model and the provider, and it changes over time. Measured with fresh
	// writes on this gateway: aws/claude-haiku-4-5 GRANTED (ephemeral_1h_input_tokens 36,251 of
	// 36,574 written); aws/claude-sonnet-5 REFUSED on the earlier date (0 of 48,212 written at 1h,
	// an otherwise normal 200); on 2026-11-19 direct requests to the same gateway (litellm 1.108.4,
	// Bedrock), each writing a fresh ~12.6k-token system block with ttl 1h, were GRANTED on
	// claude-sonnet-5 (12,632), claude-sonnet-5-5 (12,635), claude-opus-4-8 (12,630),
	// claude-opus-5-5 (12,636) and claude-haiku-5-5 (12,632). So read Usage.CacheWrite1h on a
	// request that WROTE the entry, per model, and do not assume either way. A zero on a request that
	// only read the head says nothing: a read writes nothing. The head is a small part of a Claude
	// Code prompt and other sessions keep it warm, so for long waits see the 1-hour-on-wait strategy.
	HeadTTL1h bool `yaml:"head_ttl_1h"`
	// HeadTTLMinBytes gates the 1h head on the request's own size, in bytes of the request body.
	// 0 = the deprecated head_ttl_min_tokens x 4 when that is set, else DefaultHeadTTLMinBytes
	// (200,000). When both are set, this key wins.
	//
	// A dollar filter, not a probability filter, and that distinction is the whole result.
	// Gating 1h on the best available predictor of a long gap leaves the net unchanged
	// (−$18.32 against −$18.34 blanket) because the premium and the benefit scale with the
	// SAME cache_write on the same requests, so multiplying both by a probability cannot
	// flip the sign. Gating on size does flip it (+$48.81): it excludes small-prefix
	// requests that pay the premium and can never produce a large miss.
	HeadTTLMinBytes int `yaml:"head_ttl_min_bytes"`
	// HeadTTLMinTokens is DEPRECATED: use head_ttl_min_bytes. It is a byte gate with a token label
	// (the gate always measured len(body)/4). It still works: when head_ttl_min_bytes is not set,
	// this value x 4 is the gate, so an old config behaves exactly as before.
	HeadTTLMinTokens int `yaml:"head_ttl_min_tokens"`
	// TailBreakpoint adds one cache breakpoint at the end of a request whose client put its last
	// breakpoint far from the end (#795): Claude Code with CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1
	// puts it on the user's text and appends a ~3k-token `system` message after it, which the
	// provider then bills as plain input. The new mark copies the client's TTL, never takes the
	// 5th slot, and is added only when more than ~1k tokens follow the client's mark. See
	// apply.markTail.
	//
	// On by default (nil = on), because a live test showed a gain: $0.0574 to $0.0424 a run, 3
	// runs each way, and no change with default Claude Code settings. `tail_breakpoint: false`
	// turns it off. The switch is there mainly to debug a cache-cost problem; we know no reason
	// today to turn it off as a rule.
	// A pipeline with no components (`preset: off`) never runs it, so the A/B control arm stays a
	// passthrough.
	TailBreakpoint *bool `yaml:"tail_breakpoint"`
}

// Keep-alive and head-TTL defaults. Named constants because the same numbers are asserted
// in tests and quoted in the settings page, and three copies of 280 is how one of them
// becomes 240.
const (
	DefaultKeepAliveIdle          = 240
	DefaultKeepAliveOpenAIIdle    = int(modelinfo.OpenAIDefaultKeepAliveIdle / time.Second)
	DefaultKeepAliveMaxPings      = 2
	DefaultKeepAliveIdle1h        = int(modelinfo.AnthropicDefaultKeepAliveIdle1h / time.Second)
	DefaultKeepAliveMaxPings1h    = modelinfo.AnthropicDefaultKeepAliveMaxPings1h
	DefaultKeepAliveMaxUSDPerPing = 0.50
	// DefaultKeepAliveMaxBodyBytes mirrors keepalive.MaxBodyBytes (32 MiB).
	DefaultKeepAliveMaxBodyBytes = 32 << 20
	// DefaultKeepAliveOneHourRebuildTokens is the D fallback's threshold (#1261): 150,000 tokens.
	DefaultKeepAliveOneHourRebuildTokens = 150000

	// DefaultKeepAliveMinPrefix is the general floor: 80000 (#435). It applies to a main thread that
	// waits for a person or for an unknown cause. DefaultKeepAliveToolWaitMinPrefix replaces it for a tool wait,
	// background work, a teammate and for every wait of a subagent thread (keepalive.Policy.WaitMinPrefix).
	DefaultKeepAliveMinPrefix = 80000
	// DefaultKeepAliveToolWaitMinPrefix is 20000. No long subagent idle span had a prefix under 20k, and
	// a 20k floor cut subagent tool-wait misses from 65 to 31 (#858). keepalive.DefaultToolWaitMinPrefix is this value.
	DefaultKeepAliveToolWaitMinPrefix = 20000
	// The per-wait ping plan defaults (#858). They mirror keepalive.DefaultToolWaitMaxPings,
	// DefaultBackgroundExtraPings and DefaultHumanExtraPings, pinned equal by a test.
	DefaultKeepAliveToolWaitMaxPings     = 8
	DefaultKeepAliveBackgroundExtraPings = 3
	DefaultKeepAliveHumanExtraPings      = 1
	// MaxKeepAliveWaitPings bounds each of the three counts: the highest strategy ping count.
	MaxKeepAliveWaitPings  = 11
	DefaultHeadTTLMinBytes = 200000
	// DefaultHeadTTLMinTokens is DEPRECATED, kept for old callers: the old default of 50,000.
	DefaultHeadTTLMinTokens = DefaultHeadTTLMinBytes / HeadTTLBytesPerToken
	// HeadTTLBytesPerToken converts the deprecated head_ttl_min_tokens into bytes. It is the
	// factor the old gate used (len(body)/4).
	HeadTTLBytesPerToken = 4
	// MaxHeadTTLMinBytes bounds the size gate. 1 GiB is far above any request body, and it keeps
	// head_ttl_min_tokens x HeadTTLBytesPerToken from overflowing an int.
	MaxHeadTTLMinBytes = 1 << 30
)

// The provider's cache lifetimes in seconds, for the validate caps below.
const (
	lifetime5mSeconds = int(modelinfo.AnthropicCacheLifetime5m / time.Second)
	lifetime1hSeconds = int(modelinfo.AnthropicCacheLifetime1h / time.Second)
)

// Resolved returns the block with every zero replaced by its default, so callers never
// repeat the fallbacks. Disabled flags are left alone: `enabled: false` with a tuned
// interval is a legitimate parked configuration.
func (c CacheConfig) Resolved() CacheConfig {
	if c.KeepAliveIdleSeconds <= 0 {
		c.KeepAliveIdleSeconds = DefaultKeepAliveIdle
	}
	if c.KeepAliveOpenAIIdleSeconds <= 0 {
		c.KeepAliveOpenAIIdleSeconds = DefaultKeepAliveOpenAIIdle
	}
	if c.KeepAliveMaxPings <= 0 {
		c.KeepAliveMaxPings = DefaultKeepAliveMaxPings
	}
	if c.KeepAliveIdleSeconds1h <= 0 {
		c.KeepAliveIdleSeconds1h = DefaultKeepAliveIdle1h
	}
	if c.KeepAliveMaxPings1h <= 0 {
		c.KeepAliveMaxPings1h = DefaultKeepAliveMaxPings1h
	}
	if c.KeepAliveMaxBodyBytes <= 0 {
		c.KeepAliveMaxBodyBytes = DefaultKeepAliveMaxBodyBytes
	}
	if c.KeepAliveMinPrefixTokens <= 0 {
		c.KeepAliveMinPrefixTokens = DefaultKeepAliveMinPrefix
	}
	if c.KeepAliveOneHourRebuildTokens == 0 {
		c.KeepAliveOneHourRebuildTokens = DefaultKeepAliveOneHourRebuildTokens
	}
	if c.KeepAliveToolWaitMaxPings <= 0 {
		c.KeepAliveToolWaitMaxPings = DefaultKeepAliveToolWaitMaxPings
	}
	if c.KeepAliveToolWaitMinPrefixTokens <= 0 {
		c.KeepAliveToolWaitMinPrefixTokens = DefaultKeepAliveToolWaitMinPrefix
	}
	if c.KeepAliveBackgroundExtraPings <= 0 {
		c.KeepAliveBackgroundExtraPings = DefaultKeepAliveBackgroundExtraPings
	}
	if c.KeepAliveHumanExtraPings <= 0 {
		c.KeepAliveHumanExtraPings = DefaultKeepAliveHumanExtraPings
	}
	if c.HeadTTLMinBytes <= 0 {
		if c.HeadTTLMinTokens > 0 {
			c.HeadTTLMinBytes = c.HeadTTLMinTokens * HeadTTLBytesPerToken
		} else {
			c.HeadTTLMinBytes = DefaultHeadTTLMinBytes
		}
	}
	return c
}

// validate rejects a cache block that would misbehave rather than accepting it and
// degrading quietly. An idle interval at or past the provider's 5-minute lifetime cannot
// refresh anything — the entry is gone before the ping fires — and it is the one mistake
// here that turns a saving into a pure cost, because the ping then WRITES at 1.25x instead
// of reading at 0.1x.
func (c CacheConfig) validate() error {
	if c.KeepAliveIdleSeconds < 0 || c.KeepAliveOpenAIIdleSeconds < 0 ||
		c.KeepAliveMaxPings < 0 || c.HeadTTLMinTokens < 0 || c.HeadTTLMinBytes < 0 ||
		c.KeepAliveMaxUSDPerPing < 0 || c.KeepAliveMaxBodyBytes < 0 || c.KeepAliveMinPrefixTokens < 0 || c.KeepAliveToolWaitMinPrefixTokens < 0 ||
		c.KeepAliveIdleSeconds1h < 0 || c.KeepAliveMaxPings1h < 0 ||
		c.KeepAliveToolWaitMaxPings < 0 || c.KeepAliveBackgroundExtraPings < 0 || c.KeepAliveHumanExtraPings < 0 {
		return fmt.Errorf("config: cache: negative values are not meaningful")
	}
	if c.KeepAliveToolWaitMaxPings > MaxKeepAliveWaitPings || c.KeepAliveBackgroundExtraPings > MaxKeepAliveWaitPings ||
		c.KeepAliveHumanExtraPings > MaxKeepAliveWaitPings {
		return fmt.Errorf("config: cache: keepalive_tool_wait_max_pings, keepalive_background_extra_pings and "+
			"keepalive_human_extra_pings must be at most %d (the credential hold is (K+1) x the idle time)",
			MaxKeepAliveWaitPings)
	}
	if c.HeadTTLMinBytes > MaxHeadTTLMinBytes || c.HeadTTLMinTokens > MaxHeadTTLMinBytes/HeadTTLBytesPerToken {
		return fmt.Errorf("config: cache: head_ttl_min_bytes must be at most %d (head_ttl_min_tokens at most %d)",
			MaxHeadTTLMinBytes, MaxHeadTTLMinBytes/HeadTTLBytesPerToken)
	}
	if c.KeepAliveIdleSeconds >= lifetime5mSeconds {
		return fmt.Errorf("config: cache: keepalive_idle_seconds must be under %d "+
			"(the provider's 5-minute lifetime runs from the previous request's START, "+
			"so a later ping re-creates the entry at 1.25x instead of refreshing it at 0.1x); got %d",
			lifetime5mSeconds, c.KeepAliveIdleSeconds)
	}
	if c.KeepAliveIdleSeconds1h >= lifetime1hSeconds {
		return fmt.Errorf("config: cache: keepalive_idle_seconds_1h must be under %d "+
			"(the one-hour lifetime runs from the previous request's START); got %d",
			lifetime1hSeconds, c.KeepAliveIdleSeconds1h)
	}
	if c.KeepAliveMaxPings1h > modelinfo.AnthropicMaxKeepAliveMaxPings1h {
		return fmt.Errorf("config: cache: keepalive_max_pings_1h must be at most %d "+
			"(the credential hold is (K+1) x the 1-hour idle time); got %d",
			modelinfo.AnthropicMaxKeepAliveMaxPings1h, c.KeepAliveMaxPings1h)
	}
	if c.KeepAliveOpenAIIdleSeconds >= 1730 {
		return fmt.Errorf("config: cache: keepalive_openai_idle_seconds must be under 1730 " +
			"(leave at least 70 seconds for the ping before the GPT-5.6+ 30-minute minimum ends)")
	}
	return nil
}

// EventsConfig is the `events:` block: the structural event stream of accountant/events
// (accountant#85). The proxy emits one OTel log record for each request and each keep-alive ping to
// the collector at Endpoint. Every identifier in a record is a keyed hash (the HMAC key is read from
// HashKeyFile), so the stream carries no raw session, thread or user id.
//
// Off by default. When Enabled is true, Endpoint, HashKeyFile and HashKeyID are required: the stream
// cannot send a record without a collector to send it to, nor hash an id without a key.
type EventsConfig struct {
	// Enabled turns the event stream on. Off by default: with it off the proxy makes no connection
	// and builds no exporter.
	Enabled bool `yaml:"enabled"`
	// Endpoint is the collector base URL for OTLP/HTTP logs. https only, except an http loopback
	// host (so a test collector works and the bearer token never crosses the network in clear).
	Endpoint string `yaml:"endpoint"`
	// Token is the bearer token the collector asks for, if any. Sent as Authorization: Bearer.
	Token string `yaml:"token"`
	// HashKeyFile is the path to the HMAC key (at least 32 bytes) that keys every id_hash (§5). The
	// key never leaves the host; only the hashes do.
	HashKeyFile string `yaml:"hash_key_file"`
	// HashKeyID names the key in HashKeyFile (§6.1). A key rotation uses a new id, so hashes made
	// with different keys never join. It must match ^[a-z0-9][a-z0-9_.-]{0,31}$.
	HashKeyID string `yaml:"hash_key_id"`
	// PrefixAtMessages turns on accountant/events' WithPrefixAtMessages option (accountant#243):
	// one keyed hash plus a cumulative byte count per message position, on the forwarded body
	// only (body.out), never on a denied response. Off by default, matching the option's own
	// default.
	PrefixAtMessages bool `yaml:"prefix_at_messages"`
	// KeepAliveCalls turns on accountant/events' WithKeepAliveCalls option (§6.15): each keep-alive goes
	// out as an accountant.call event with reason keepalive, not as the deprecated accountant.ping. Off by
	// default: the shared collector's ClickHouse tables read keep-alives from accountant.ping only
	// (deploy/events-collector/clickhouse/003_ping_events.sql), so turn it on once the collector reads
	// accountant.call.
	KeepAliveCalls bool `yaml:"keepalive_calls"`
}

// eventsHashKeyIDPattern is the hash_key_id format of accountant/events (docs/events/events.md §6.1).
// Kept here so the config load rejects a bad value with a clear message, without the config package
// importing the events module.
var eventsHashKeyIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

// validate rejects an events block that cannot work, the same way CacheConfig.validate does. A
// disabled block is left alone: `enabled: false` with a parked endpoint and key is legitimate.
func (c EventsConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.Endpoint) == "" {
		return fmt.Errorf("config: events: endpoint is required when events.enabled is true")
	}
	if err := CheckCollectorURL(c.Endpoint); err != nil {
		return fmt.Errorf("config: events: %w", err)
	}
	if strings.TrimSpace(c.HashKeyFile) == "" {
		return fmt.Errorf("config: events: hash_key_file is required when events.enabled is true " +
			"(every id in a record is a keyed hash, so the stream needs a key)")
	}
	if !eventsHashKeyIDPattern.MatchString(c.HashKeyID) {
		return fmt.Errorf("config: events: hash_key_id %q must match %s", c.HashKeyID, eventsHashKeyIDPattern)
	}
	return nil
}

// CheckCollectorURL accepts an https URL, and http only for a loopback host, so a bearer token
// never crosses the network in clear text (R44). Exported so every host-side exporter
// (proxyapp/metricspush, proxyapp/eventsexport) shares one copy of this rule instead of each
// keeping its own.
func CheckCollectorURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q is not a collector URL", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("the collector URL must use https (http only for a loopback host): %q", raw)
}

// ObserveConfig is the `observe:` block.
type ObserveConfig struct {
	// MaxQueue bounds the off-path measurement queue (0 = 256). A full queue drops,
	// counted, and never blocks the request path.
	MaxQueue int `yaml:"max_queue"`
	// Workers is the number of drain goroutines (0 = 1).
	Workers int `yaml:"workers"`
}

// OperatingMode validates and returns the configured mode.
func (c *Config) OperatingMode() (components.Mode, error) {
	return components.ParseMode(c.Mode)
}

// Load reads and parses a YAML config file (strict: unknown keys are rejected).
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return LoadBytes(b)
}

// LoadBytes parses a YAML config document (strict). Used by a sidecar
// plugin's Configure, which receives its subtree as bytes.
func LoadBytes(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true) // reject typos loudly
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.applyPreset(); err != nil {
		return nil, err
	}
	c.dropRemoved()
	if _, err := c.OperatingMode(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.applyStrategy(b); err != nil {
		return nil, err
	}
	if err := c.Cache.validate(); err != nil {
		return nil, err
	}
	if err := c.Events.validate(); err != nil {
		return nil, err
	}
	if _, err := cgskills.Keep(c.CGSkills, false); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

// Validate reports whether a configuration document is usable, without keeping
// anything it builds. It is the full check, not just a parse: LoadBytes catches
// typos, an unknown preset and a bad mode, but only Build catches an unknown
// component name or a malformed per-component block. A hosted deployment saving a
// user-supplied config needs the strict answer at write time, so the failure is a
// 400 on their settings page rather than a surprise on their next agent turn.
func Validate(b []byte) error {
	c, err := LoadBytes(b)
	if err != nil {
		return err
	}
	_, err = c.Build(components.NopEmitter{})
	return err
}

// removedComponents are components that no longer exist. A stored config that still names one
// must keep working, so it is dropped from the pipeline with a warning instead of failing the load.
//
// coref cut tool outputs that no later turn referred to. It was in no preset, and
// extract_llm_sweep replaced it. The index it used stays in internal/coref.
//
// cachesplit split the git snapshot out of the system prompt. Claude Code 2.1.328 to 2.1.332 no
// longer puts the snapshot there, so it did nothing (#567).
var removedComponents = map[string]bool{
	"coref": true, "cachesplit": true,
}

// dropRemoved removes removedComponents from the pipeline and their config blocks.
func (c *Config) dropRemoved() {
	kept := c.Pipeline[:0:0]
	for _, n := range c.Pipeline {
		if removedComponents[n] {
			slog.Warn("config: component was removed and is ignored", "component", n)
			continue
		}
		kept = append(kept, n)
	}
	if len(kept) != len(c.Pipeline) {
		c.Pipeline = kept
	}
	for n := range c.Components {
		if removedComponents[n] {
			delete(c.Components, n)
		}
	}
}

// retiredPresets are presets that no longer exist, because each one named a component that
// deletes by a heuristic (age, size, a guess about the future). A config that names one loads,
// logs a warning and runs no preset components: an explicit pipeline in the same document still
// runs as written. The components stay and are reachable by a hand-written `pipeline:`.
//
// cache named cachesplit alone, which was removed (#567).
var retiredPresets = map[string]bool{
	"balanced": true, "aggressive": true, "coding": true, "mcp": true, "agent": true,
	"general": true, "agentdiet": true, "codesmart": true, "codesafe": true, "cache": true,
}

// applyPreset fills an empty Pipeline (and, for rich presets, default component
// configs) from the named preset. Explicit fields in the document always win — they
// were already decoded, so the preset only supplies what the user left unset.
func (c *Config) applyPreset() error {
	if c.Preset == "" {
		return nil
	}
	if retiredPresets[c.Preset] {
		slog.Warn("config: preset was retired and is ignored", "preset", c.Preset)
		return nil
	}
	// Rich preset: a full config doc carrying tuned per-component settings a bare
	// pipeline name-list can't express (e.g. extract_llm's cheap-model routing +
	// thresholds). Decode it into a scratch Config, then use its values only where the
	// user didn't specify (pipeline; per-component config merged with user override).
	if doc, ok := presetConfigs[c.Preset]; ok {
		// Decoded into the TWO fields applyPreset actually carries, not into a full Config.
		// With KnownFields(true) that turns "a preset declared a field this function ignores"
		// from a silent discard into a load error, which TestEveryPresetBuilds already
		// catches for every preset. The alternative — a test listing the ignored fields by
		// hand — is correct only until somebody adds a top-level Config field, because
		// KnownFields would happily accept it. `cache:` is the one that made this worth
		// closing: it carries the keep-alive, so a preset declaring it would look like it
		// spends the caller's money per ping and in fact do nothing at all.
		var pc struct {
			Pipeline   []string             `yaml:"pipeline"`
			Components map[string]yaml.Node `yaml:"components"`
		}
		dec := yaml.NewDecoder(bytes.NewReader([]byte(doc)))
		dec.KnownFields(true)
		if err := dec.Decode(&pc); err != nil {
			return fmt.Errorf("config: preset %q: %w", c.Preset, err)
		}
		if len(c.Pipeline) == 0 {
			c.Pipeline = pc.Pipeline
		}
		if len(pc.Components) > 0 {
			merged := make(map[string]yaml.Node, len(pc.Components)+len(c.Components))
			for k, v := range pc.Components {
				merged[k] = v
			}
			for k, v := range c.Components { // user config wins per component
				merged[k] = v
			}
			c.Components = merged
		}
		return nil
	}
	p, ok := presets[c.Preset]
	if !ok {
		return fmt.Errorf("config: unknown preset %q", c.Preset)
	}
	if len(c.Pipeline) == 0 {
		c.Pipeline = append([]string(nil), p...)
	}
	return nil
}

// presets map a name to a default pipeline (component names in run order). The
// referenced components are registered by P1+; an unknown name surfaces at
// Build time as a clear error.
//
// The LOSSLESS TRIO — format, textclean, searchfold — leads every preset that does any
// deterministic work. All three verify-then-adopt (format re-parses, textclean compares
// informative lines, searchfold checks its own inverse byte-for-byte) so they cannot lose
// content, and running them first makes every downstream token count honest.
// Measured on 2026-08 production traffic before this change:
//   - textclean was in `general` ALONE, on 5,734 of 19,775 requests, while 49.6% of corpus
//     messages carry ANSI and it had zero false positives across 861 acting requests.
//   - searchfold was written, tested, round-trip verified — and in ZERO presets. 22,014
//     tokens on the measured sample went unfolded because nothing ran it.
//
// `toon` is RETIRED from every preset (the component and its tests stay, so anyone with
// tabular traffic can enable it explicitly). Production: `not_uniform_object_array`
// 234,437, `below_min_tokens` 64,831, **acted 0 of 5,752 requests**, and an independent
// sweep found 0 convertible candidates in 11.67M tokens. It was costing 1.53 ms and a
// TextTokens call per tool message to convert nothing.
//
// CURRENT, OBSOLETE AND RETIRED PRESETS (#1345). Six presets are current: off, conservative,
// medium, high, xhigh, ultrahigh. They are the effort ladder the plugin preset pickers offer.
// Five more are OBSOLETE and stay in this map so old configs load: safe, summarize,
// summarizer1509, house, housellm. They run exactly as before.
//
// Ten presets are RETIRED (see retiredPresets). Each named a heuristic offloader. They are not in
// this map. A config that names one loads, logs a warning and runs no preset components. Published
// numbers for codesmart and codesafe are reproducible only on release v0.7.10 or older.
//
// Do not pick an obsolete preset for a new setup, and do not copy one into a doc example. `conservative`
// is the binary and tenant default. `house` is an alias of it and runs the same pipeline. Any
// wording below that calls an obsolete preset "recommended" is historical.
var presets = map[string][]string{
	"off": {}, // passthrough: no components (baseline / A-B control)
	// OBSOLETE (#1345): safe, summarize, summarizer1509, house, housellm.
	// OBSOLETE (#1345): safe.
	"safe": {"format", "textclean", "searchfold"},
	// OBSOLETE (#1345): summarize, summarizer1509.
	// summarize restructures the whole transcript (changes the message count) — run
	// it alone so no other component's in-place edits race apply's rebuild.
	"summarize": {"summarize"},
	// summarizer1509 is `summarize` configured as a CACHE-UNAWARE, NO-REUSE summarizer: the
	// reference shape the llm-d compaction work calls [P0] "compaction as a capability", and the
	// control arm the cache-aware trigger's payoff is measured against. Same component, three
	// settings (see presetConfigs): cache_state any, resummarize_tokens 0, keep_first 2.
	//
	// It is a preset rather than a second component on purpose. Everything that once distinguished
	// a separate llm-d summarizer — turn-aligned cuts at both ends, orphaned tool_result repair,
	// a configurable head — now lives in `summarize` itself, so a fork would duplicate ~500 lines
	// of summarizer to deliver three YAML values.
	"summarizer1509": {"summarize"},
	// OBSOLETE (#1345): house, housellm. `house` is not listed in this literal. init() below
	// copies it from `conservative`, which is the source of truth and the binary default.
	// house / housellm were the SERVICE configs: `conservative` is what every account runs unless
	// it says otherwise (tenant.DefaultConfigYAML is this document), `housellm` is the same
	// pipeline with the compaction-model pass added, applied per account on request.
	//
	// The component ORDER here is the operator's, not this file's usual rule. Two
	// deliberate deviations, recorded so nobody "fixes" them by reading the comments above:
	//
	//	toon runs, against the measurement in TestToonIsInNoPreset (0 acts on 5,752
	//	  production requests, 0 convertible candidates in 11.67M tokens, 1.53 ms and one
	//	  TextTokens call per tool message). It is a Reformat, so the cost is latency, never
	//	  content. If tabular traffic ever arrives it is already in the path.
	//	dedup and cmdfilter run BEFORE searchfold and textclean, so the lossless trio no
	//	  longer leads. Downstream token counts are therefore taken after two offloaders
	//	  have already edited the messages, which makes the per-component attribution in
	//	  /stats less honest than in `general` — the totals are unaffected.
	//
	// linecap is absent. Its 20.3% figure is GROSS reach — the share of shipped tokens its
	// rules touch — and not what adding it to this pipeline is worth. Measured incrementally
	// on the same 1,795-request corpus, house vs house+linecap: +152,615 tokens, +0.797 pp,
	// 14.5% of what was reachable. Real, and an order of magnitude short of "the largest
	// deterministic lever", which is what the gross number reads as.
	"housellm": {"format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract_llm", "extract_llm_sweep", "extract", "toolfilter"},

	// conservative/medium/high/xhigh: the effort ladder the Claude Code plugin's preset picker
	// offers (context-guru-plugin/skills/preset-picker), replacing the old off/cache/house/
	// codesmart/housellm chooser. Each tier is a strict superset of the one below it (#417):
	//   conservative = the source of truth for the old `house` alias. No summarizer.
	//   medium       = housellm minus extract_llm_sweep, plus cache_aware_summarizer with
	//                  cache_state: pre_expiry — the conservative mode. It prepares a summary in
	//                  the background (in place of one keep-alive ping), keeps it in reserve, and
	//                  uses it only when the user returns after the cache expired. It never
	//                  changes the history while the user is working.
	//   high         = medium with cache_aware_summarizer at its own default cache_state (`any`):
	//                  summarize at 0.9 of the window and use the summary on the next request.
	//   xhigh        = high + extract_llm_sweep — i.e. housellm + the cache-reusing summarizer.
	// `summarize` is no longer in any picker tier. It stays available by name for the cases
	// where it is the better choice (a much cheaper summary model than the agent's; a route with
	// no stored request; a gateway that rejects the reused-request shape) — see
	// docs/components/advanced-offload.md, "Two ways to use cache_state".
	// Unmeasured: nobody has benchmarked the summarizer ahead of the housellm offloaders (or in
	// combination with them at all) for savings, only for wire-shape correctness and for the
	// pipeline-order guard (proxy/cache_aware_pipeline_order_integration_test.go). It is placed
	// first so its stale-prefix guard and the stored request see the same messages; keep_last_turns
	// (default 10) leaves the tail the other components act on untouched regardless of order.
	"conservative": {"format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract", "toolfilter"},
	"medium":       {"cache_aware_summarizer", "format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract_llm", "extract", "toolfilter"},
	"high":         {"cache_aware_summarizer", "format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract_llm", "extract", "toolfilter"},
	// The sweep is back in xhigh (#404 PR C), with no production shadow phase first: the false-drop
	// signals (SweepDropCounters, the dashboard) are the watch on it.
	"xhigh": {"cache_aware_summarizer", "format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract_llm", "extract_llm_sweep", "extract", "toolfilter"},
	// ultrahigh = xhigh + tool deferral (#485): the same pipeline, with toolfilter's `defer: auto`.
	// Opt-in only. Every other preset, xhigh included, leaves deferral off. See package tooldefer.
	"ultrahigh": {"cache_aware_summarizer", "format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract_llm", "extract_llm_sweep", "extract", "toolfilter"},
}

// presetConfigs carries FULL config docs for presets whose behavior depends on tuned
// per-component settings a bare pipeline name-list cannot express.
var presetConfigs = map[string]string{
	// summarizer1509 — `summarize` as the cache-unaware, no-reuse reference summarizer. Three
	// settings carry the whole difference from the default, and each one is deliberate:
	//
	//   cache_state: any        turn the cache-aware gate OFF. This arm exists to be the thing the
	//     gate is measured against, so it must summarize on size alone, as the component did before
	//     the trigger gained a cache condition. It is also what a deployment on a backend whose
	//     prompt-cache lifetime this repo does not derive should set — a fraction of a cache TTL
	//     that was assumed rather than read is not a measurement.
	//   resummarize_tokens: 0   no checkpoint reuse: re-summarize on every eligible turn. That is
	//     the cost the prefix-preserving alternative is supposed to beat, so smuggling reuse in
	//     here would make the two arms differ by two variables instead of one.
	//   keep_first: 2           pin [system, task] verbatim. This preset is aimed at OpenAI-shaped
	//     traffic, where the default 1 pins only the system prompt and folds the task statement
	//     into the summary.
	//
	// keep_last: 10 is the one tail size measured to win on agentic traffic: 3 loses on the TURN
	// term (the summary is too aggressive to continue from, so the agent re-derives what it lost)
	// and 20 loses on the PER-TURN term (it re-summarizes on most requests). This arm already
	// carries the worst case of the per-turn term by construction, so it must not also pay the
	// turn term. Raise it if the agent starts re-deriving; do not lower it to force savings.
	"summarizer1509": `pipeline: [summarize]
components:
  summarize:
    keep_first: 2
    keep_last: 10
    summary_level: regular
    include_tool_calls: true
    min_tokens: 500
    resummarize_tokens: 0
    trigger:
      min_messages: 12
      min_request_tokens: 20000
      min_request_frac: 0
      cache_state: any
    model:
      source: config`,
	// housellm: house plus the compaction-model pass, as measured on this service.
	//
	// WHAT THIS COMPONENT ACTUALLY DOES HERE, measured on production traffic rather than
	// inferred from the knobs: every extraction call this service has ever made was a COLD
	// one. 132 calls, `extraction_calls.cold = 1` on all 132, across the two accounts that
	// ran the component before this preset existed. The hot per-output pass has never made a
	// single call in production, and that is not a defect — it is the caching-backend guard
	// working. Claude Code is a prompt-caching client, so a warm candidate is priced at the
	// cache-READ rate (a 10x haircut) and extract_econ.go declines it. So:
	//
	//	the cold sweep is the entire value of the compaction-model pass on this service, and
	//	the sweep's min_tokens is the knob that decides whether it fires at all.
	//
	// THE SWEEP IS ITS OWN COMPONENT NOW, `extract_llm_sweep`, and this preset is the migration:
	// what was `extract_llm.cold_cache.{enabled,min_tokens}` is that component's presence in the
	// pipeline and its `min_tokens`. It also stopped being a compaction pass pointed at deep history
	// and became an adjudicator — a batched keep-or-drop verdict — so the figures below describe the
	// value of sweeping this workload at all, not the yield of the mechanism that now does it. That
	// yield is unmeasured; see docs/proposals/sweep-adjudicator.md.
	//
	// It sits immediately after extract_llm so the two work disjoint regions of the same turn: the
	// tail pass first, then the sweep. Nothing enforces that ordering — they are gated on position and
	// on cache state, not on each other — but reading it in the other order invites the question every
	// time.
	//
	// THE SWEEP CONFIGURES ALMOST NOTHING, and that is the shape of the mechanism rather than an
	// omission. It asks the REQUEST's own model, because only that model's prompt cache holds the
	// transcript, so there is no `model` to name. The conversation IS the cached prefix, so there is
	// no `context` to size. One ask covers every candidate, so there is no call cap. And the economic
	// gate prices a per-output cheap-model call, which is not what this is. What remains is the floor.
	//
	// The sweep's floor is 1000 and not 3000. At 3000 the old preset produced ZERO extractions
	// across 3,437 requests: 3,401 warm turns did nothing, and on all 36 turns that DID sweep,
	// `below_output_floor` refused every candidate. The two accounts that measured net-positive
	// before it (+$2.21 saved against $1.01 of our own spend, 63% of calls accepted) both ran 1000.
	// Replayed on 28 captured requests with 1h idle gaps, 1000 recovers 53,071 tokens against 45,458
	// at 3000, at comparable cost.
	//
	// extract_llm's WARM/TAIL path is genuinely reachable, because
	// savedTokenValueAt prices a candidate by POSITION: the tail is being written into the
	// cache on this turn (measured: 17.2M cache_write against 9.4M fresh_input across 4,384
	// warm requests, ~4,124 written tokens per turn), so it is worth the cache-WRITE rate,
	// not the request-level cache-READ rate the gate used to apply to everything.
	//
	// min_tokens: 3000 is that path's floor, and it is DERIVED, not chosen. Measured on real
	// warm sessions through a local proxy, an extraction call costs ~$0.015-0.018 and the cost
	// is OUTPUT-dominated — trimming the prompt barely moves it (context_messages 7 -> 2 -> 0
	// gave $0.0149 / $0.0159 / $0.0179 per call). Including the 1-in-5 call that is rejected
	// outright and pays full price for nothing, cost per ACCEPTED call was $0.0193. Against
	// that, a saved token is worth the cache-WRITE rate times the amortization prior, and the
	// prior is turn-aware (reuses 12 on a long transcript): ~$9.31/MTok, so a call needs
	// ~2,073 saved tokens, which at the observed ~65% reduction needs a ~3,190-token candidate.
	// The 873-call per-band measurement agrees from the loss side: candidates under 2,000
	// tokens cost more per MTok saved than a token is worth even on a top-decile session, so
	// 2,000 is the measured lower bound and the shipped 3,000 clears it. The bands are the
	// authority, not this comment:
	// TestHousellmFloorClearsTheBandsThatLoseAtEveryK (config/config_more_test.go).
	//
	// An earlier revision of this derivation used 8,000, priced WITHOUT the amortization, and
	// was wrong twice over: the arithmetic ignored that a saved token is re-served many turns,
	// and on this workload tool outputs top out near 7,399 tokens — only 1 of 132 production
	// candidates reached 8,000, so that floor disabled the path rather than bounded it.
	// TestHousellmDoesNotAttemptTheTailBelowBreakEven (components/all/xglobal_test.go) pins
	// the floor's effect from the loss side.
	//
	// Below the floor the path is measurably a LOSS, which is why the floor is not lower:
	// at min_tokens 1000 real sessions made 5 warm calls, accepted 4, saved 8,718 tokens for
	// $0.0771 — net -$0.036. Every one of those calls was allowed by the EXPLORATION budget
	// (2 per session) rather than by the arithmetic, so a low floor buys exploration waste and
	// not savings. context_messages is 2 for the same reason it is
	// cheap: the tail call carries the candidate, not the conversation.
	//
	// allow_on_caching_backend IS DELIBERATELY ABSENT, and it is now VESTIGIAL rather than
	// load-bearing. It lifts one check — `val.cached && !allowCached` — and since
	// savedTokenValueAt prices per candidate that check no longer fires on a warm turn at all:
	// the tail reports cached:false (it is being written INTO the cache, at 1.25x fresh), and
	// depth reports cached:true but the tail gate refused it long before the economic gate saw
	// it. Leaving the key out keeps the preset honest about which brake is real. The brake is
	// the economic gate on a correctly-priced candidate, pinned from both sides by
	// TestDefaultConfigsSpendOnlyOnTheUncachedTail (position decides) and
	// TestTheTailIsStillGatedOnItsOwnEconomics (size still decides), the first of which reads
	// THIS literal rather than a copy of it.
	//
	// llm_max_per_session: 0 is UNLIMITED, by operator decision, and it is genuinely live: with the
	// sweep gone extract_llm has only the hot arm, which reads llm_max_per_request and
	// llm_max_per_session on every turn it fires. What bounds spend is therefore not the session cap
	// but
	// eligibility: 132 calls in three days of heavy use, under a per-session cap of 40 that
	// was never approached. llm_max_per_request: 8 is the per-turn brake.
	//
	// The sweep asks its question at the keep-alive ping, in place of the ping, and holds the answer for
	// the next cold request (#404). There is no window to size. The number that used to sit here was a
	// per-sweep CALL cap, motivated by a production request that made 27 calls, spent $0.229 and added
	// 76.6 s to a turn whose upstream took 33.5 s. That shape is gone: the sweep makes exactly one ask
	// per idle span per thread, and what bounds it is the keep-alive's own schedule.
	//
	// `shadow` is deliberately NOT set here or in any preset: it is the measurement switch.
	"housellm": `pipeline: [format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract_llm_sweep, extract, toolfilter]
components:
  extract:
    min_tokens: 400
  extract_llm:
    aggressiveness: medium
    context: recent
    context_messages: 2
    economic_gate: true
    fire_on: pressure
    llm_every_n_requests: 1
    llm_max_per_request: 8
    llm_max_per_session: 0
    min_tokens: 3000
    model:
      model: claude-haiku-4-5
      source: incoming
    strategy: code
    trigger:
      min_request_tokens: 3000
  extract_llm_sweep:
    min_tokens: 1000`,
	// conservative/medium/high/xhigh — the plugin picker's effort ladder. See the comment beside
	// their entries in the `presets` map above for what distinguishes each tier; the per-component
	// blocks below are `conservative`'s own and `housellm`'s copy, copied verbatim rather than re-derived, so a
	// future retune of the source preset does not silently drift these out of sync.
	// `conservative` is the service default: deterministic all the way through, no model call, so
	// it adds no upstream spend and no latency to anyone else's agent on a shared box.
	// tenant.DefaultConfigYAML is this pipeline with `mode: sync`, and a test there asserts
	// the two cannot drift apart. The obsolete name `house` is copied from this entry by init().
	"conservative": `pipeline: [format, dedup, toon, cmdfilter, searchfold, textclean, extract, toolfilter]
components:
  extract:
    min_tokens: 400`,
	// medium's summarizer runs in the conservative mode (#417): cache_state: pre_expiry holds the
	// summary in reserve and uses it only on a cold return. Everything else comes from the
	// component's defaults (min_request_frac 0.9, the money-gated refresh of #415).
	"medium": `pipeline: [cache_aware_summarizer, format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract, toolfilter]
components:
  cache_aware_summarizer:
    model:
      source: incoming
    trigger:
      cache_state: pre_expiry
  extract:
    min_tokens: 400
  extract_llm:
    aggressiveness: medium
    context: recent
    context_messages: 2
    economic_gate: true
    fire_on: pressure
    llm_every_n_requests: 1
    llm_max_per_request: 8
    llm_max_per_session: 0
    min_tokens: 3000
    model:
      model: claude-haiku-4-5
      source: incoming
    strategy: code
    trigger:
      min_request_tokens: 3000`,
	// high's summarizer is cache_aware_summarizer at its default cache_state (`any`): summarize at
	// 0.9 of the window and use the summary on the next request (#417). Only model.source is
	// carried over, as for xhigh below.
	"high": `pipeline: [cache_aware_summarizer, format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract, toolfilter]
components:
  cache_aware_summarizer:
    model:
      source: incoming
  extract:
    min_tokens: 400
  extract_llm:
    aggressiveness: medium
    context: recent
    context_messages: 2
    economic_gate: true
    fire_on: pressure
    llm_every_n_requests: 1
    llm_max_per_request: 8
    llm_max_per_session: 0
    min_tokens: 3000
    model:
      model: claude-haiku-4-5
      source: incoming
    strategy: code
    trigger:
      min_request_tokens: 3000`,
	// xhigh = high + extract_llm_sweep. Same summarizer settings as high: model.source: incoming,
	// trigger at the component's own defaults (min_request_frac 0.9, cache_state any).
	"xhigh": `pipeline: [cache_aware_summarizer, format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract_llm_sweep, extract, toolfilter]
components:
  cache_aware_summarizer:
    model:
      source: incoming
  extract:
    min_tokens: 400
  extract_llm:
    aggressiveness: medium
    context: recent
    context_messages: 2
    economic_gate: true
    fire_on: pressure
    llm_every_n_requests: 1
    llm_max_per_request: 8
    llm_max_per_session: 0
    min_tokens: 3000
    model:
      model: claude-haiku-4-5
      source: incoming
    strategy: code
    trigger:
      min_request_tokens: 3000
  extract_llm_sweep:
    min_tokens: 1000`,
	// ultrahigh = xhigh + toolfilter `defer: auto` (#485). Everything else is xhigh's block, copied
	// verbatim; TestUltrahighIsXhighPlusDeferral pins that the two cannot drift. The effort offer
	// is not here: the effort experiment turns it on (`effort_experiment.enabled`, #1694).
	"ultrahigh": `pipeline: [cache_aware_summarizer, format, dedup, toon, cmdfilter, searchfold, textclean, extract_llm, extract_llm_sweep, extract, toolfilter]
components:
  cache_aware_summarizer:
    model:
      source: incoming
  extract:
    min_tokens: 400
  extract_llm:
    aggressiveness: medium
    context: recent
    context_messages: 2
    economic_gate: true
    fire_on: pressure
    llm_every_n_requests: 1
    llm_max_per_request: 8
    llm_max_per_session: 0
    min_tokens: 3000
    model:
      model: claude-haiku-4-5
      source: incoming
    strategy: code
    trigger:
      min_request_tokens: 3000
  extract_llm_sweep:
    min_tokens: 1000
  toolfilter:
    defer: auto`,
}

// PresetPipeline returns the default pipeline (ordered component names) for a
// named preset. It's the safe way to resolve a caller-supplied preset name (e.g.
// a /compact ?preset= query param) — a map lookup, no YAML parsing of
// untrusted input. A retired preset resolves to an empty pipeline and logs a warning.
func PresetPipeline(name string) ([]string, bool) {
	if retiredPresets[name] {
		slog.Warn("config: preset was retired and is ignored", "preset", name)
		return nil, true
	}
	p, ok := presets[name]
	return append([]string(nil), p...), ok
}

// Build constructs the ordered pipeline from the config, wiring each named
// component with its raw config block.
func (c *Config) Build(e components.Emitter) (*components.Pipeline, error) {
	comps := make([]components.Component, 0, len(c.Pipeline))
	seen := make(map[string]bool, len(c.Pipeline))
	for _, name := range c.Pipeline {
		if seen[name] {
			return nil, fmt.Errorf("config: duplicate pipeline component %q", name)
		}
		seen[name] = true
		var raw []byte
		if node, ok := c.Components[name]; ok {
			b, err := yaml.Marshal(&node)
			if err != nil {
				return nil, fmt.Errorf("config: marshal %q block: %w", name, err)
			}
			raw = b
		}
		comp, err := components.New(name, raw)
		if err != nil {
			return nil, err
		}
		comps = append(comps, comp)
	}
	pipe := components.NewPipeline(comps, e)
	pipe.SetFixedRestore(c.Expand.FixedRestore)
	pipe.SetInBandBreakpoint(c.Expand.InBandBreakpoint)
	if _, err := cgskills.Keep(c.CGSkills, false); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	pipe.SetCGSkills(c.CGSkills)
	pipe.SetTailBreakpoint(len(comps) > 0 && (c.Cache.TailBreakpoint == nil || *c.Cache.TailBreakpoint))
	offer, guide := c.EffortFlags()
	pipe.SetEffortOffer(offer)
	pipe.SetEffortGuide(guide)
	return pipe, nil
}

// NewStore builds the configured state store: an in-memory TTL+LRU by default,
// or a no-op store when store.enabled is false (disables offload reversibility).
func (c *Config) NewStore() store.Store {
	if c.Store.Enabled != nil && !*c.Store.Enabled {
		return store.Nop{}
	}
	return store.NewMemory(c.Store)
}

// WaitPlanOn reports whether the per-wait ping plan is on (#858). Absent is on.
func (c CacheConfig) WaitPlanOn() bool { return c.KeepAliveWaitPlan == nil || *c.KeepAliveWaitPlan }

// init makes `house`, the obsolete name of the old default, an alias of `conservative`. It runs
// the same pipeline with the same component blocks. Existing configs that say `preset: house`
// load exactly as before.
func init() {
	presets["house"] = slices.Clone(presets["conservative"])
	presetConfigs["house"] = presetConfigs["conservative"]
}
