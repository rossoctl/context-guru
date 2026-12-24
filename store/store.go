// both hosts (bifrost proxy, sidecar plugin) share it. v1 ships an in-memory
// TTL+LRU backend; SQLite/Redis slot in behind the same interface when a
// durable or multi-replica deployment is real (see the design doc, D5).
//
// It carries three things keyed by session:
//   - Rewind: cache_key -> original bytes, so Offload components are reversible
//     (the expand(id) tool loop resolves originals from here).
//   - Sticky: the set of content ids already reduced on prior turns, so a
//     component can keep its output byte-stable across turns (cache stability).
//   - per-session token/metric rollups (added with metrics in P0/P5).
package store

import (
	"container/list"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Store is the interface components and adapters depend on. Implementations
// must be safe for concurrent use — one instance serves all requests.
type Store interface {
	// Put stashes an original payload under key with the store's default TTL.
	Put(key string, payload []byte)
	// Get returns a stashed payload; ok=false if absent or expired.
	Get(key string) (payload []byte, ok bool)
	// Sticky returns the per-session set of already-reduced content ids.
	Sticky(session string) map[string]struct{}
	// MarkSticky records that id was reduced in this session.
	MarkSticky(session, id string)
	// Persists reports whether Put actually retains payloads. false (the Nop
	// store) means offloads cannot be made reversible, so a full marker_mode must
	// degrade to an irreversible drop rather than leave an unresolvable marker.
	Persists() bool
}

// Stasher is an OPTIONAL Store capability: writing a REWIND PAYLOAD — the original bytes
// behind a <<cg:HASH>> marker — under its own reserved budget, and reporting whether the
// payload was actually retained.
//
// It exists because a rewind payload cannot be recognised from its key. The pin namespaces
// below all carry a "cg:" prefix, but a stash key IS the marker id: a bare lowercase-hex
// content hash the model reads out of the request and hands back to the expand tool (see
// expand.Marker). Prefixing it would rewrite every marker's bytes, and marker bytes sit
// inside the provider's cached prefix — so the only way for the store to tell a payload from
// any other entry is for the writer to say so. That is this method.
//
// The RETURN VALUE is the load-bearing half. Before it, a payload was written with Put and
// then evicted as the least-recently-used entry of a cache whose pinned half held the
// DECISIONS referring to it, so a removal advertised as reversible (a marker was stamped)
// became irreversible with nothing reported — issue #187. false now means "this payload is
// NOT stored", and the caller's contract is to not advertise reversibility: refuse the
// removal and leave the content verbatim. See components/offload.commitMark.
//
// Stores that do not implement it degrade to the legacy behavior (Put, always "retained"),
// which is why writers go through the PutStash helper rather than asserting at each site.
type Stasher interface {
	// PutStash stores a rewind payload under key and reports whether it is now retained.
	// Refreshing a payload already present always succeeds — a live entry must never be
	// refused, or a replay of an already-stamped marker would flip that message's bytes.
	PutStash(key string, payload []byte) bool
	// StashRoom reports whether a NEW payload of size bytes would be admitted right now.
	// It is a probe, not a reservation: it claims nothing, and a PutStash after it can
	// still refuse (another goroutine took the slot). It exists for the one caller shape
	// that cannot recover from a refusal cheaply — a component that must PAY A MODEL CALL
	// to produce the text whose marker the payload backs. summarize's call was measured at
	// ~57k prompt tokens, and under a saturated reserve it was paid and thrown away on
	// every turn. Asking first turns that into a skip.
	StashRoom(size int) bool
}

// PutStash writes a rewind payload through the Stasher capability when the store has it,
// and reports whether the payload is retained. A store without the capability keeps the
// legacy behavior: an ordinary Put, reported as retained.
func PutStash(s Store, key string, payload []byte) bool {
	if st, ok := s.(Stasher); ok {
		return st.PutStash(key, payload)
	}
	s.Put(key, payload)
	return true
}

// StashRoom reports whether a new payload of size bytes would be admitted. A store without
// the Stasher capability has no reserve to exhaust, so it always has room — the same
// direction PutStash degrades in.
func StashRoom(s Store, size int) bool {
	if st, ok := s.(Stasher); ok {
		return st.StashRoom(size)
	}
	return true
}

// Peeker is an OPTIONAL Store capability: asking whether a key is live WITHOUT touching it.
//
// It exists because Get is not a read-only operation on this store. Get slides the TTL and moves
// the entry to the front of the LRU, which is right for a caller that is about to USE the value and
// wrong for one that only wants to know a fact about it. A DIAGNOSTIC that renews an entry's
// lifetime is making a resource decision by accident — and for the pinned namespaces it is not even
// a cheap one: pinned entries count against the shared exempt budget (exemptRoom), so a pin that no
// longer expires is pressure on the rewind reserve.
//
// The case that motivated it: components/offload.reapplyFrozen asks whether a frozen decision
// exists purely to decide whether abandoning it costs a cache-write (see ExpandPrefixFlips). It has
// already decided NOT to replay that decision, so renewing it is the opposite of what the answer
// means.
type Peeker interface {
	// Peek reports whether key is present and unexpired, without sliding the TTL or reordering
	// the LRU. It never resurrects an expired entry, and never removes one either — expiry is
	// still enforced where it always was.
	Peek(key string) bool
}

// Peek reports whether key is live, without touching it. A store without the capability falls back
// to Get, which is the answer the caller wanted at the cost of the side effects it wanted to avoid —
// the same direction every other optional capability degrades in.
func Peek(s Store, key string) bool {
	if pk, ok := s.(Peeker); ok {
		return pk.Peek(key)
	}
	_, ok := s.Get(key)
	return ok
}

// Keeps reports whether s can remember a value at all. It is false for a nil store and for Nop, the store of a
// tenant with storage switched off: there a Put is dropped and a Get always misses. It is a type test on purpose.
// "Get returned false" would also say it for a key that expired or was never written, and a reader must tell the
// two apart: a missing record in a store that keeps things means "no fact", and a store that keeps nothing never
// held the fact.
func Keeps(s Store) bool {
	switch s.(type) {
	case nil, Nop, *Nop:
		return false
	}
	return true
}

// ValuePeeker is an OPTIONAL Store capability: reading a live value WITHOUT touching it. It is Peeker with the
// payload. A reader that only reports a fact (the dashboard asking "was the last touch a free 1-hour ping")
// must not slide the TTL of a clock record, or its polling would keep a dead clock alive and a later cold
// check would read an old time instead of "unknown".
//
// The no-slide guarantee holds only for a store that implements this. Today that is Memory alone. PeekValue falls
// back to Get for any other store, and Get slides the TTL.
type ValuePeeker interface {
	// PeekValue returns the payload of a present, unexpired key, without sliding the TTL or reordering the LRU.
	// It never removes an expired entry and never reads the disk copy.
	PeekValue(key string) ([]byte, bool)
}

// PeekValue reads key without touching it, when the store can. A store without the capability falls back to
// Get, as Peek does.
func PeekValue(s Store, key string) ([]byte, bool) {
	if pk, ok := s.(ValuePeeker); ok {
		return pk.PeekValue(key)
	}
	return s.Get(key)
}

// FrozenLoser is an OPTIONAL Store capability: reporting that a frozen decision
// under key was dropped (TTL expiry / pin cap) rather than never taken. A bare Get
// miss cannot tell those apart, and they call for opposite behavior — "never frozen"
// means obey the tail gate, "was frozen, now lost" means re-derive the same bytes so
// the cached prefix does not flip. Stores that don't implement it degrade to the
// legacy indistinguishable behavior.
type FrozenLoser interface {
	// FrozenLost reports whether a frozen entry under key existed and was dropped.
	FrozenLost(key string) bool
}

// Key namespaces whose entries are a component's FROZEN decision — the replacement
// text it must replay on every later turn to keep an already-cached message
// byte-identical (see components/offload/state.go), plus the small per-session trackers
// the cache-safety machinery itself depends on.
//
// Entries under these prefixes are PINNED: exempt from LRU eviction, because losing one
// is not a cache miss, it is a cache-DESTRUCTIVE event — the message flips representation
// inside the provider's cached prefix and the whole suffix is re-written at 11.5x the
// read price. They are small (a marker line, a compacted projection, an integer), still
// honor the sliding TTL, and the exemption is capped at half the entry cap so a
// pathological session can never pin the whole cache.
//
// The prefixes are declared by their OWNERS (components/offload, apply) and passed in via
// Options.PinPrefixes — the store must not know what a component names its keys.
//
// The rewind stashes are NOT in this list and never can be (their keys are bare marker ids —
// see Stasher), which used to mean they were "fully evictable". That was the bug in #187:
// this cache kept "that output was dropped" while evicting "here is what it was", so the
// reversibility guarantee degraded exactly as the pipeline removed more. They now have their
// own reserve, claimed through PutStash and bounded by stashCap.
const (
	FrozenPrefix = "cg:frz:" // mask / failed_run freeze decisions
	ResultPrefix = "cg:res:" // extract_llm's replayed result (projection + summary, one key)
	// SweepKeepPrefix records that extract_llm_sweep's adjudicator judged a specific output STILL
	// NEEDED, and at what point in the conversation it said so.
	//
	// A SEPARATE NAMESPACE, not ResultPrefix, and the reason is a property of that one: a cg:res:
	// record holds a PROJECTION, and getResult treats an empty projection as absent so that half a
	// decision can never be spliced. A keep has no projection by definition — nothing is replaced —
	// so storing keeps there would either be discarded on read or would weaken that guard for
	// everyone. Different fact, different key.
	SweepKeepPrefix = "cg:swk:" // extract_llm_sweep: "the adjudicator said keep, at turn N"
	// SweepHeldPrefix holds extract_llm_sweep's HELD ANSWER for one thread: the verdicts a
	// keep-alive-ping question produced, waiting for a cold request to use them.
	//
	// A SEPARATE NAMESPACE from ResultPrefix, and this is what keeps a held answer from changing a
	// request. The same-session replay reads cg:res: and splices what it finds at any depth, so a
	// held verdict stored there would be applied on the very next request, warm or cold. Nothing
	// replays a cg:swh: record. PINNED, because the record is a paid model call: losing it to LRU
	// eviction throws the answer away.
	SweepHeldPrefix = "cg:swh:" // extract_llm_sweep: "the model said drop these, asked at the ping"
	// SweepDropPrefix holds the sweep's APPLIED drops (#404 PR C), one record per thread and dropped
	// output. It is the sweep's own replay state, and it is NOT ResultPrefix: only extract_llm writes
	// cg:res: now, and a sweep reader of that namespace would replay another component's decisions.
	// PINNED, because losing a record flips an output back to its full form inside the cached prefix,
	// which is a full-suffix cache write.
	SweepDropPrefix = "cg:swd:" // extract_llm_sweep: "this output was dropped at a cold request; replay it"
	// SweepExpandPrefix maps a sweep marker id to its drop record, so an expand of that marker can be
	// charged to the sweep (the false-drop signal). Metadata only: a thread key and a content key.
	SweepExpandPrefix = "cg:swx:"
	LenPrefix         = "cg:len:" // apply's prev-turn message count (the MaxCachedIdx boundary)
	// XResultPrefix is extract_llm's CROSS-session result namespace. Pinned for the same
	// reason ResultPrefix is: every entry is a model call already paid for, and the store's
	// default cap is 1,000 entries shared with the unpinned expand stashes — which are the
	// large payloads, so they evict the cheap keys that would have avoided a call.
	XResultPrefix = "cg:xres:"
	// TTLPrefix and SeenPrefix are apply's two cold-decision records. Losing either makes a
	// WARM prefix read cold, which is the cache-destructive direction: TTLPrefix narrows a
	// session that asked for the 1h tier back to 5m, and SeenPrefix drops the evidence that
	// another session id touched the same content-keyed entry. Both are refreshed on every
	// turn, so the sliding TTL keeps an active session's records alive; the pin is only
	// against LRU pressure from a busy proxy.
	TTLPrefix  = "cg:ttl:"  // longest cache lifetime this session has ever asked for
	SeenPrefix = "cg:seen:" // last activity under a content-derived session id
	// SumPrefix is summarize's per-session checkpoint: the exact summary text, the span it
	// covers, and that span's hash.
	//
	// PINNED ONLY SINCE summarize's TRIGGER GAINED A CACHE-STATE CONDITION, because that changed
	// what losing it costs. While the trigger was a size threshold, a lost checkpoint meant
	// summarize re-paid its model call and rolled a new one forward — money, not correctness, and
	// the reason this namespace sat unpinned. The trigger now declines on most turns by design,
	// and the checkpoint is the ONLY thing keeping those turns in the summarized shape. Losing it
	// makes the next gated turn send the transcript FULL, diverging from the bytes the provider
	// cached at the first summarized message and re-writing the whole suffix at 1.25x fresh.
	// That is cache-destructive, which is this list's entry criterion.
	SumPrefix = "cg:sum:"
	// BilledPrefix is the provider's own billed input-token count for this session's PREVIOUS
	// turn: fresh input + cache reads + cache writes, as the provider reported them.
	//
	// It exists because a fraction of the context window cannot be evaluated against
	// schema.MessagesTokens. That counts message TEXT only — no system prompt, no tool
	// declarations, no JSON envelope — while a context window is stated in the units the
	// provider bills. Measured on this deployment's uncompacted traffic the two differ by a
	// median 3.38x (p25 2.43, p90 6.80; see dash/overview.go's EstimatorDivergence), so
	// `MessagesTokens >= 0.9 * window` demands roughly three times the window's worth of
	// transcript and never becomes true at all. This is the numerator in the DENOMINATOR's
	// units, which is the only way that comparison is meaningful.
	//
	// PINNED, for the same reason SumPrefix is. summarize's default trigger declines when this
	// is absent (an unknown fill must not be guessed at), so losing the key does not merely
	// cost a re-measurement — it turns the component off until the next response writes it
	// back, and the turns in between send the transcript full.
	//
	// Written on the RESPONSE path, read on the request path, so it is always the previous
	// turn's figure. That is a deliberate one-turn lag rather than an estimate: a transcript
	// only grows, so the previous turn is a sound lower bound on this one, and a gate that
	// fires one turn late is the safe direction.
	BilledPrefix = "cg:bin:"
	// BilledThreadPrefix is BilledPrefix per THREAD: the billed input of the previous turn of one
	// thread (thread.Key(session, thread)), so a side request or a subagent that shares the
	// session cannot move the main thread's figure. It is metadata (one integer), read only by the
	// billed-growth horizon (Ctx.PrevBilledInputThread). BilledPrefix stays the session figure every
	// other reader uses. Pinned like BilledPrefix, so memory pressure does not erase it between
	// turns. A lost key is safe: the growth run restarts and the horizon falls back to the estimate.
	BilledThreadPrefix = "cg:bint:"
	// RatioThreadPrefix is the request ratio of the previous turn of one thread (thread.Key(session, thread)):
	// the provider's billed tokens of the forwarded text and its bytes, as "tokens:bytes" (#1533). Two integers, no
	// text. The warm gate reads it to turn removed bytes into the provider's tokens before the request is sent
	// (Ctx.PrevRatioTokens). Pinned like BilledThreadPrefix. A lost key is safe: the gate keeps the table answer.
	RatioThreadPrefix = "cg:ratio:"
	// OneHourStatePrefix is the keep-alive keeper's 1-hour state of a MAIN thread (#1596), under the session id
	// (thread.Key(session, thread)): "<in the mode 0|1>:<last touch ms>:<cache lifetime ms>:<prefix tokens>". Four
	// numbers, so metadata. It lets 1-hour-on-wait keep a thread in the mode, and the entry rule see the last
	// touch, across a restart. The keeper drops a record whose last touch is older than 70 minutes. Pinned: losing
	// it sends a thread back to the 5-minute cache until its next cold rebuild, which is a full rewrite. A lost
	// key is safe: the keeper falls back to memory.
	OneHourStatePrefix = "cg:1hs:"
	// UsagePrefix is model usage a DETACHED summarizer call incurred, waiting to be attributed to
	// this session's next turn.
	//
	// summarize produces its summary off the hot path, so the goroutine finishes after the
	// request that started it has been answered and its row written — leaving that row's
	// cg_llm_cost_usd at 0 while the money was genuinely spent. The compaction-episode panel
	// charges that spend as a debit, so losing it makes the panel overstate its own saving.
	//
	// PINNED, like SumPrefix and BilledPrefix: losing it loses a cost figure permanently, and a
	// savings measurement missing its costs is worse than one that is simply absent.
	UsagePrefix = "cg:use:"
	// RestorePrefix is a session's fixed-restore anchors (expand.Anchor, #407): where each
	// expanded original is re-inserted as its own message on every later turn.
	//
	// PINNED, because losing it is cache-destructive by construction: the turn after the loss falls
	// back to kept-verbatim, which reverts the original to its full form inside the cached prefix —
	// the very cache-write fixed restore exists to avoid — and drops the inserted copy as well.
	RestorePrefix = "cg:rst:"
	// ToolDeferPrefix is tooldefer's per-thread decision (#485): the names of the tools deferred
	// at the thread's first request. Metadata (tool names only), so the disk store keeps it under
	// every storage level. PINNED, because losing it moves tools between loaded and deferred inside
	// the cached prefix, which rewrites the whole prefix.
	ToolDeferPrefix = "cg:tdf:"
	// ToolSearchOffPrefix is a session's tool search opt-out (#485): the user set ENABLE_TOOL_SEARCH
	// to an off value, so new threads of that session are not deferred. A flag only (metadata),
	// pinned for the same reason as ToolDeferPrefix: losing it would change a later decision.
	ToolSearchOffPrefix = "cg:tso:"
	// KeptPrefix is the "keep in full" mark (#1097): the agent expanded this output, so no offloader
	// may compact it again in this session. The key is the session id and a content hash, and the
	// value is one byte, so it is metadata. It is session state: it takes the state lifetime and the
	// disk copy, and a rebuilt tenant pipeline carries it over (CarryPrefix). It is NOT pinned:
	// pinning is a separate decision about eviction under load.
	KeptPrefix = "cg:keep:"
	// LearnedPrefix holds what the proxy learned about where a client compacts (#1629): one record for each
	// (client, model, route), under that key and no session id. The record is a client version and up to 15
	// pairs of a time and a billed input count: the billed input of the last request before each compaction
	// the client made. Numbers only, so metadata. It carries no session id, so it is a global namespace: a
	// hosted table keeps it in memory, for each tenant, and an erase of one session leaves it. The reader
	// drops it when the client version changes and 7 days after each pair. Pinned: a lost record only
	// delays the learning, but eviction under load would stop it from ever reaching 3 pairs.
	LearnedPrefix = "cg:cpl:"
)

// DefaultPinPrefixes is the shipped set of key namespaces whose loss is cache-destructive.
// Callers that build their own Store may pass a different set; the zero value means "none",
// so a host that opts out simply gets plain TTL+LRU.
var DefaultPinPrefixes = []string{FrozenPrefix, ResultPrefix, LenPrefix, XResultPrefix, TTLPrefix, SeenPrefix, SumPrefix,
	BilledPrefix, BilledThreadPrefix, RatioThreadPrefix, OneHourStatePrefix, UsagePrefix, RestorePrefix, SweepHeldPrefix, SweepDropPrefix, SweepExpandPrefix,
	ToolDeferPrefix, ToolSearchOffPrefix, LearnedPrefix}

// pinned reports whether key belongs to one of the configured pin namespaces.
func (m *Memory) isPinPrefix(key string) bool {
	for _, p := range m.pinPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

type entry struct {
	key     string
	payload []byte
	expires time.Time
	pinned  bool // exempt from LRU eviction (frozen decision); TTL still applies
	// state marks a key in a pin namespace (session state). It takes the state lifetime, which
	// can be longer than ttl (Options.StateTTLSeconds). It is a property of the KEY, not of the pin
	// slot: a pin that lost its slot to the cap is still session state.
	state bool
	// fromDisk marks a value LoadSession read from disk and this store has not written since. A
	// later load replaces it: the disk may hold a newer value that another Memory wrote.
	fromDisk bool
	// stash marks a REWIND PAYLOAD written through PutStash. Also exempt from LRU
	// eviction, and — unlike a pin, which silently degrades to an evictable entry once
	// over its cap — a stash that cannot be admitted is REFUSED, so the caller declines
	// the removal instead of stamping a marker nothing can resolve. TTL still applies.
	stash bool
}

// Memory is an in-memory Store: a TTL+LRU cache for rewind payloads plus a
// bounded per-session sticky-id set. The TTL is SLIDING (refreshed on Get), and
// the default (DefaultTTL) is sized past a long-horizon agent task rather than
// mirroring headroom's 1800s CCR store: a frozen compaction that dies mid-task is
// a cache-destructive event, not a saving.
type Memory struct {
	mu sync.Mutex
	// ttl is every other namespace's lifetime; stashTTL is the rewind payloads', and it is
	// shorter because a payload is re-derivable from the transcript and a frozen decision is
	// not. See DefaultStashTTL.
	ttl         time.Duration
	stashTTL    time.Duration
	stateTTL    time.Duration // lifetime of pin-namespace keys; 0 = ttl (the default)
	max         int
	ll          *list.List               // LRU, front = most recent
	items       map[string]*list.Element // key -> element(*entry)
	sticky      map[string]map[string]struct{}
	maxStick    int
	pinPrefixes []string
	now         func() time.Time // injectable for tests
	pinnedN     int              // live pinned (frozen) entries, capped at pinCap()
	stashN      int              // live rewind payloads, capped at stashCap()
	// stashBytes is the reserve's REAL cost, and stashMaxBytes is what bounds it. Entries
	// are the wrong unit for this one namespace: every other exempt entry is a marker line,
	// a compacted projection or an integer, while a payload is a whole tool output — so
	// "5,000 entries" names a memory figure anywhere between a few megabytes and a few
	// gigabytes depending on nothing the operator chose. The entry caps below still apply
	// (list and map slots cost something, and the evictable floor is an entry property);
	// this is the budget that binds first when payloads are large.
	stashBytes    int64
	stashMaxBytes int64
	// nextExpiry is a LOWER BOUND on the earliest expires among live entries, so a sweep
	// can be skipped outright when nothing can possibly have expired. Without it every
	// refused PutStash walked the whole list under this mutex looking for reclaimable
	// entries — O(max) per refusal, on precisely the saturated path where refusals are
	// continuous. A lower bound is enough: too low costs one wasted sweep, and it can never
	// be too high because every write sets its entry's expiry to now+ttl, the latest of any.
	nextExpiry time.Time
	// stashRefusedN counts payloads PutStash DECLINED because the reserve was full — i.e.
	// removals that were not made, rather than removals made irreversibly. stashExpiredN
	// counts payloads the TTL reclaimed, which is the only way a stash leaves now that LRU
	// pressure cannot evict one.
	stashRefusedN int64
	stashExpiredN int64
	// reclaimed remembers keys whose PAYLOAD the TTL took, so a later PutStash under the same
	// key can be recognised as a REVIVAL rather than a first stash. That distinction is the
	// evidence for the whole shorter-payload-TTL trade (see DefaultStashTTL): a reclamation the
	// next replay re-creates cost nothing, and one it does not shows up as stash_missing.
	// Without it stash_expired reports both outcomes at once and an operator cannot tell which
	// they have — the ambiguous-counter shape #188 split stash_refused/stash_missing over.
	//
	// Bounded and FIFO exactly like lostFrozen, for the same reason: it is a diagnostic set, so
	// dropping the oldest mark costs at most one uncounted revival.
	reclaimed      map[string]struct{}
	reclaimedOrder []string
	stashRevivedN  int64
	// lostFrozen remembers keys whose FROZEN entry was dropped anyway (TTL expiry, or
	// the pin cap). It is the "was frozen, now LOST" signal a caller cannot otherwise
	// distinguish from "never frozen" — see FrozenLost. Bounded like sticky.
	lostFrozen map[string]struct{}
	lostOrder  []string // insertion order, so the OLDEST mark is evicted first
	lostN      int64
	repairedN  int64
	noSlide    bool // tests only: restore the old write-only expiry (see DisableSlidingTTLForTest)
	// disk is the optional write-through copy of the session state (see Disk). nil = memory only,
	// which is the default and the behavior before the disk store existed.
	disk *Disk
	// loadedAt is when each session was last seen by LoadSession. A session seen within the state
	// lifetime still has its state in memory, so it is not read from disk again.
	loadedAt    map[string]time.Time
	loadedOrder []string // insertion order of loadedAt, oldest first
	// loadedCloses is the disk's sharedDB.closes when loadedAt was last valid. When it changes,
	// another Disk on the database closed after writing rows, so every session loads again.
	loadedCloses uint64
	// loadFailedAt is when a session's disk read last failed; it backs off the retry.
	loadFailedAt map[string]time.Time
	// eraseGen counts erases (EraseSession, EraseAll). A disk read that started before an erase
	// and ends after it keeps none of its rows: they may be the erased ones.
	eraseGen uint64
	// afterLoadRead, when set, runs in LoadSession after the disk read and before the rows go to
	// memory. Tests only: it puts an erase in that window.
	afterLoadRead func()
}

// Options configures a Memory store; the zero value yields sane defaults.
// yaml tags let it drop straight into the config file's store: block.
type Options struct {
	// Enabled toggles the state store. nil/absent => on (backward-compatible).
	// false => no store: reversibility is off, so offload components must run
	// marker_mode: off (a full-marker offload would leave dangling markers).
	Enabled    *bool `yaml:"enabled"`
	TTLSeconds int   `yaml:"ttl_seconds"`
	// PinPrefixes are key namespaces whose entries are exempt from LRU eviction because
	// losing one is cache-destructive rather than merely a miss (see FrozenPrefix). nil =>
	// DefaultPinPrefixes. Not a yaml knob: it is a code-level property of the key layout,
	// not something an operator should be tuning.
	PinPrefixes []string `yaml:"-"`
	MaxEntries  int      `yaml:"max_entries"`
	// StashMaxBytes caps the rewind reserve in BYTES. Zero => DefaultStashMaxBytes. See
	// Memory.stashBytes for why this namespace is budgeted in bytes and the rest in entries.
	StashMaxBytes int64 `yaml:"stash_max_bytes"`
	// StashTTLSeconds is the REWIND PAYLOADS' own entry lifetime, shorter than TTLSeconds.
	// Zero => DefaultStashTTL. Capped at TTLSeconds, since a payload outliving the decision that
	// names it is a reserve slot held for almost nothing. Report it through
	// EffectiveStashTTLSeconds, never raw: the cap is applied silently, and publishing the
	// configured value while the store uses another is the same silent divergence #200 is about.
	// See DefaultStashTTL for why the two namespaces do not want the same horizon.
	StashTTLSeconds int `yaml:"stash_ttl_seconds"`
	MaxSessions     int `yaml:"max_sessions"`
	// StateTTLSeconds is the lifetime of the SESSION STATE keys (the pin namespaces: summary
	// checkpoint, billed input, freeze decisions...). Zero => TTLSeconds, which is the behavior
	// before this setting existed. It does not touch the rewind payloads (StashTTLSeconds) or the
	// other entries. Set it with the disk store (see Disk): a session that comes back after the
	// memory lifetime is then loaded from disk, so a longer memory lifetime only saves that read.
	StateTTLSeconds int `yaml:"state_ttl_seconds"`
}

// Nop is a Store that persists nothing: Put discards, Get/Sticky always miss.
// Used when the store is disabled — the expand loop resolves nothing and lossy
// offloads become irreversible, which is why they must use marker_mode: off.
type Nop struct{}

func (Nop) Put(string, []byte) {}

// PutStash retains nothing, so it reports nothing retained. Reachable only if a caller
// skips effectiveMode (which already degrades a full marker to off when !Persists()), and
// the answer is the same either way: do not advertise reversibility.
func (Nop) PutStash(string, []byte) bool { return false }

// StashRoom is false for the same reason PutStash is: there is nowhere to put a payload, so
// a caller about to pay a model call for content this store would have to back should not.
func (Nop) StashRoom(int) bool { return false }

func (Nop) Get(string) ([]byte, bool)         { return nil, false }
func (Nop) Sticky(string) map[string]struct{} { return nil }
func (Nop) MarkSticky(string, string)         {}
func (Nop) Persists() bool                    { return false }

// DefaultTTL is the store's default (sliding) entry lifetime. Terminal-Bench tasks
// averaged 1975s of wall clock and run up to 4h, so the old 1800s default expired
// live frozen decisions mid-task; ~2.8h covers a long-horizon task's idle gaps
// (test suites, training runs) with the sliding refresh doing the rest.
const DefaultTTL = 10000 * time.Second

// DefaultStashTTL is how long a REWIND PAYLOAD lives: 1800s, a fifth of DefaultTTL.
//
// The two namespaces have genuinely different horizons, and giving them one TTL is what made a
// saturated reserve hold for ~2.8h after the busy period that filled it (#190). A slot was
// released only by the TTL, the store is one process-wide instance, and while the reserve is
// saturated every new removal is refused for every session at once — so savings fell to zero
// long after the load that caused it was gone.
//
// WHAT MAKES THE SHORT HORIZON SAFE is that a payload, unlike a frozen decision, is
// RE-DERIVABLE from the request in flight:
//
//   - A frozen decision is the replacement bytes the provider ALREADY CACHED. Nothing else
//     holds them; losing one flips an already-cached message and re-writes the suffix at ~11.5x
//     the read price. It needs to survive a whole long-horizon task, idle gaps included, which
//     is what DefaultTTL is sized for.
//   - A payload is a copy of content the AGENT RE-SENDS every turn. The replay path calls
//     components/offload.commitRefresh, which PutStashes the payload again from the message text
//     it just read. So a live marker's payload has its expiry slid every turn, and one already
//     reclaimed is RE-CREATED on the REQUEST path, before the request goes upstream and
//     therefore before any expand call in the response could ask for it.
//
// The horizon a payload actually needs is one INTER-TURN GAP, not one session. 1800s is the
// value DefaultTTL's own comment records as too short for a frozen decision (headroom's CCR
// store) — reused here, in the one namespace whose horizon it does fit, rather than invented.
//
// WHICH OFFLOADERS ACTUALLY DO THAT, because an earlier version of this comment said "every
// offloader on every turn" and that quantifier is false in two ways with different consequences:
//
//   - The reapplyFrozen family (mask, cmdfilter, collapse, failed_run, skeleton, readlifecycle,
//     agentdiet) does behave as described: the replay runs on every turn regardless of the
//     cache-tail gate, because it must, or the message reverts full→compacted→full.
//   - summarize and extract_llm have GATES AHEAD of their replay phase — summarize returns at
//     summarize.go:157 on its trigger and at :162/:165 when no model client resolves, both before
//     tryReuse; extract_llm returns at extract_llm.go:659 on no_goal_keywords, before Phase 1.
//     A skipped turn refreshes none of their payloads. summarize's trigger skip is RECURRING
//     rather than a one-off, because the agent's own compaction shrinks the incoming request and
//     can drop it back under Trigger.MinRequestTokens for several consecutive turns; "the cheap
//     model is down" likewise persists for many turns by nature. A skipped component splices
//     nothing, so no marker of its goes upstream on those turns and no marker dangles — the
//     payload's reclamation is harmless while the skip lasts, and the exposure is only that its
//     next firing may find the payload gone and the reserve full at the same moment.
//   - dedup, extract, linecap and smartcrush have NO replay path at all (no reapplyFrozen and no
//     commitRefresh). They redo the transformation from the re-sent original every turn, so their
//     per-turn write goes through the REFUSABLE commitMark. While the payload is live that lands
//     in PutStash's refresh branch and is retained unconditionally; once reclaimed it is a NEW
//     stash, and a new stash into a saturated reserve is refused, the component declines, and the
//     message goes upstream verbatim after earlier turns sent it compacted. So for these four the
//     outcome is stash_refused PLUS a representation flip, not stash_missing — and stash_refused's
//     operator-facing text promises "nothing became irreversible", which is true about
//     reversibility and silent about the cache-write actually paid. Reachable at 10,000s too, so
//     not introduced here; this horizon shortens the distance to it by 5.5x.
//
// The residual exposure, stated rather than waved at: a turn that runs NO pipeline performs no
// refresh (an x-context-guru-bypass request), so a long
// unbroken run of bypassed turns could outlive a payload while its marker is still live in the
// transcript. Both are single-request events in practice. On the reapplyFrozen family the outcome
// is then the already-reported one — stash_missing on the next replay — not a silent loss, and
// stash_revived is what says whether reclamation is being absorbed as designed.
const DefaultStashTTL = 1800 * time.Second

// DefaultMaxEntries is the store's default entry cap.
//
// It was 1,000, and that was the quantity #187 was measured against: ONE process-wide store
// serves every concurrent session (cmd/context-guru-proxy builds it once), and each
// reversible removal writes FIVE entries — the payload, cg:own:, cg:xseen:, and two pinned
// decision records (cg:res:, cg:xres:). So a 1,000-entry cache held roughly 1/5 of half its
// slots' worth of payloads while the decisions naming them were pinned, and iteration 024's
// arm B — hundreds of removals across eight concurrent workers — overran it by an order of
// magnitude. 5,000 puts the cap in the same order as the observed volume; PutStash's refusal
// is what makes overrunning it visible rather than silent, so this number does not have to be
// right, only sane.
//
// Entry count is a PROXY for memory, and a poor one for the payloads: pinned decisions and
// the bookkeeping flags are tiny, a stashed payload is a whole tool output. That is why the
// reserve carries its own BYTE budget (DefaultStashMaxBytes) rather than leaving max_entries
// to mean two unrelated things — this constant now bounds only how many entries the cache
// tracks, and stash_max_bytes bounds what they cost.
const DefaultMaxEntries = 5000

// DefaultStashMaxBytes bounds the rewind reserve's memory: 256 MiB.
//
// The arithmetic it comes from, so an operator can redo it with their own numbers: the reserve
// holds at most stashCap() = max_entries/2 = 2,500 payloads, and a payload is one tool output.
// Real agent traffic in this repo's own corpus runs tens of kilobytes per output (the measured
// examples in extract_llm's comments are a 26k-token access log and a ~7k-token file read), so
// 2,500 × ~100 KB ≈ 250 MB is the entry cap's worth at the large end of ordinary. 256 MiB is
// therefore the point where the two budgets bind at roughly the same time for ordinary
// payloads — and the byte budget binds FIRST, as it should, for a workload whose outputs are
// bigger than that.
//
// It is sane rather than measured, exactly like max_entries, and for the same reason: what
// makes a wrong value safe is that overrunning it REFUSES removals and says so
// (stash_refused), instead of quietly making them irreversible.
const DefaultStashMaxBytes = 256 << 20

// EffectiveTTL is the entry lifetime this Options actually yields, defaulting included.
//
// Exported and used by NewMemory itself rather than duplicated, because a second copy of
// "zero means DefaultTTL" is exactly the drift that would matter: IdleExitFloor sizes a
// process's whole lifetime off this number, and a floor computed from a different default
// than the store runs with is a floor that protects nothing.
func (o Options) EffectiveTTL() time.Duration {
	if o.TTLSeconds <= 0 {
		return DefaultTTL
	}
	return time.Duration(o.TTLSeconds) * time.Second
}

// IdleExitFloor is the shortest idle-exit threshold that is not destructive.
//
// Process exit WIPES this store: rewind stashes, frozen decisions, `cg:len:`. A frozen
// decision that dies mid-session is the 11.5x cache-WRITE regression that FrozenLost exists
// to detect — the session's next turn re-creates the whole prefix at write prices instead of
// reading it. So an idle-exit threshold shorter than the store's own entry lifetime turns a
// convenience feature into a cost regression that looks like the proxy misbehaving.
//
// 2x the TTL, with a 1h absolute floor. Twice, not once, because the TTL is a SLIDING
// window: an entry touched just before the idle clock started still has a full TTL ahead of
// it, so 1x can expire live state. The 1h term covers a config that sets a tiny ttl_seconds
// (a test rig, or an operator trimming memory) where 2x would collapse to seconds and the
// threshold would be shorter than the keep-alive's own ping window.
//
// With the default TTL of 10000s the floor is ~5h34m, so the installer's 24h default clears
// it comfortably; a 30-minute threshold is refused at startup rather than documented.
func IdleExitFloor(o Options) time.Duration {
	if f := 2 * o.EffectiveTTL(); f > time.Hour {
		return f
	}
	return time.Hour
}

// ValidateIdleExit checks an idle-exit threshold against IdleExitFloor. Zero or negative
// means the watchdog is off, which is always valid — a gateway or eval-containers
// deployment must never self-terminate, so off is the default and the only way to a
// self-killing proxy is to ask for one.
//
// The message says WHICH of the floor's two terms produced the number, and offers only remediations
// that actually lower it. An earlier version did neither: it credited the floor to "2x the store's
// entry lifetime" even when the 1h term was the binding one (with ttl_seconds: 30 it printed a 1h
// floor attributed to 2x30s), and it advised raising ttl_seconds — which raises the floor, so an
// operator who followed it got the same refusal with a larger number. Startup-fatal messages are the
// only evidence anyone gathers, so being exactly right here matters more than it looks.
func ValidateIdleExit(d time.Duration, o Options) error {
	if d <= 0 {
		return nil
	}
	floor := IdleExitFloor(o)
	if d >= floor {
		return nil
	}
	ttl := o.EffectiveTTL()
	if 2*ttl > time.Hour {
		// The store term binds: lowering the TTL lowers the floor with it.
		return fmt.Errorf("idle-exit %s is below the floor of %s, which is 2x the store's %s entry "+
			"lifetime: exiting wipes the in-memory store, so a shorter threshold drops live frozen "+
			"decisions and re-bills their prefix as cache creation instead of a cache read. Raise "+
			"--idle-exit to at least %s, or LOWER store.ttl_seconds if the short threshold is what "+
			"you want (the floor follows it)", d, floor, ttl, floor)
	}
	// The absolute term binds: ttl_seconds is not what is stopping this, so do not mention it as a
	// lever. 2x this TTL is only %s, which is why the 1h minimum is doing the work.
	return fmt.Errorf("idle-exit %s is below the absolute minimum of %s. The store's entry lifetime "+
		"is %s, so the 2x-TTL floor would only be %s and is not what refuses this: a threshold "+
		"under an hour is shorter than the keep-alive's own ping window, and exiting inside it "+
		"drops live frozen decisions. Raise --idle-exit to at least %s",
		d, floor, ttl, 2*ttl, floor)
}

// EffectiveStashTTLSeconds is the payload horizon a store built from these Options will ACTUALLY
// use, in seconds — the default filled in and the ttl_seconds cap applied.
//
// It exists so the config surface cannot drift from the store. /config published the configured
// value, so `stash_ttl_seconds: 20000` with `ttl_seconds: 10000` displayed 20000 on the dashboard
// while the store used 10000 — a silent divergence between what an operator is told and what runs,
// which is the shape #200 is about, in the config surface instead of the metrics one. Derived from
// the same code path NewMemory uses rather than re-implemented, so the two cannot disagree.
func EffectiveStashTTLSeconds(o Options) int {
	return int(NewMemory(o).stashTTL / time.Second)
}

// NewMemory builds an in-memory store. Zero/negative option fields fall back to
// defaults (DefaultTTL, DefaultMaxEntries, 100 sessions of sticky sets).
func NewMemory(o Options) *Memory {
	ttl := o.EffectiveTTL()
	max := o.MaxEntries
	if max <= 0 {
		max = DefaultMaxEntries
	}
	stashMax := o.StashMaxBytes
	if stashMax <= 0 {
		stashMax = DefaultStashMaxBytes
	}
	stashTTL := time.Duration(o.StashTTLSeconds) * time.Second
	if o.StashTTLSeconds <= 0 {
		stashTTL = DefaultStashTTL
	}
	// A payload outliving the frozen decision that names its marker is a reserve slot held for
	// almost nothing: once the decision is gone, no replay stamps that marker again. Not "nothing
	// can EVER read it" — the model can still call expand on a marker it read in an earlier turn's
	// context, because the marker lives in the conversation it is reasoning over and not only in
	// the request the proxy just built. That path is rare and short-lived and does not change the
	// conclusion, so the cap stands; the claim is just narrower than it was.
	//
	// So an operator who shortens ttl_seconds below the payload default gets the shorter of the
	// two rather than a reserve held open by dead payloads — which would be #190's saturation
	// arrived at by configuration. Deliberately no escape hatch: a workload that wants payloads to
	// outlive decisions is better served by raising ttl_seconds. EffectiveStashTTLSeconds is what
	// the config surface must report, so the cap is not silent.
	if stashTTL > ttl {
		stashTTL = ttl
	}
	stick := o.MaxSessions
	if stick <= 0 {
		stick = 100
	}
	pins := o.PinPrefixes
	if pins == nil {
		pins = DefaultPinPrefixes
	}
	var stateTTL time.Duration
	if o.StateTTLSeconds > 0 {
		stateTTL = time.Duration(o.StateTTLSeconds) * time.Second
	}
	return &Memory{
		stateTTL: stateTTL, loadedAt: map[string]time.Time{}, loadFailedAt: map[string]time.Time{},
		ttl: ttl, stashTTL: stashTTL, max: max, maxStick: stick, pinPrefixes: pins,
		stashMaxBytes: stashMax,
		ll:            list.New(), items: map[string]*list.Element{},
		sticky:     map[string]map[string]struct{}{},
		lostFrozen: map[string]struct{}{},
		reclaimed:  map[string]struct{}{},
		now:        time.Now,
	}
}

// SetStateTTL gives the session state keys a lifetime after the store is built, but only when
// the store has none: a value set in Options.StateTTLSeconds wins. Zero or less changes nothing.
// Call it before serving.
func (m *Memory) SetStateTTL(d time.Duration) {
	if d <= 0 {
		return
	}
	m.mu.Lock()
	if m.stateTTL <= 0 {
		m.stateTTL = d
	}
	m.mu.Unlock()
}

func (*Memory) Persists() bool { return true }

// Durable reports whether this store's state survives a restart: a disk copy is attached.
func (m *Memory) Durable() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.disk != nil
}

// Durable reports whether s keeps its state across a restart. Persists means "keeps state at all";
// a plain Memory does, but only until the process ends. A Store that does not say is not durable.
//
// An optional interface rather than a Store method, so a host's own Store keeps compiling.
func Durable(s Store) bool {
	d, ok := s.(interface{ Durable() bool })
	return ok && d.Durable()
}

// evictableEntriesForTest counts entries the LRU may take. For TESTS only: the evictable floor
// is a property of the whole cache rather than of any one write, so asserting it needs the
// count, and a test that inferred it from "one Put survived" would pass with a floor of one.
func (m *Memory) evictableEntriesForTest() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for el := m.ll.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*entry); !e.pinned && !e.stash {
			n++
		}
	}
	return n
}

// StashedKeysForTest lists the keys the reserve currently holds. For TESTS only: a test that
// needs to act on a specific payload cannot recompute its key without duplicating the component's
// hashing, and a duplicate would pass while the real key drifted.
func (m *Memory) StashedKeysForTest() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for el := m.ll.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*entry); e.stash {
			out = append(out, e.key)
		}
	}
	return out
}

// SetClock replaces the store's time source. For TESTS only — TTL behavior over a
// multi-hour agent session is not testable in real time, and the freeze lifetime is
// exactly what this store gets wrong when it's wrong.
func (m *Memory) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

// DisableSlidingTTLForTest restores the old write-only expiry (and un-pins frozen
// entries) so a test can measure what the previous behavior cost. For TESTS only.
func (m *Memory) DisableSlidingTTLForTest() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.noSlide = true
}

// The three entry budgets, and why there are three.
//
// pinCap and stashCap are each half the entry cap: those are the two things reversibility
// needs at once — the payload to serve, and the decision that keeps the message it came out
// of byte-stable — so neither may starve the other.
//
// evictableFloor is what stops them from adding up. Each cap alone is half, so together they
// could reach the WHOLE entry cap, and then evictOldest walks the list, finds every entry
// exempt, and returns false. A cache with nothing evictable does not fail loudly: the next
// plain Put pushes its entry to the front, the eviction loop finds that same just-inserted
// entry as the only non-exempt one and removes it, so writes to the UNPINNED namespaces
// become silent no-ops — and each of those namespaces is load-bearing:
//
//   - cg:keep: (offload.MarkKeptVerbatim) — isKeptVerbatim goes permanently false, so content
//     the agent just expanded is re-compacted, which is the expand loop the flag exists to stop.
//   - cg:own:  (offload.recordOwner) — GET /expand refuses a key the session really does own.
//   - cg:xseen: — the economic gate misprices recurrence.
//
// Worse, that state is reached by exactly the workload this reserve was built for: a
// reversible removal writes two pinned decisions and one stash, so pin pressure and reserve
// pressure saturate together. So a quarter of the entry cap is held back from BOTH exemptions
// and stays evictable, unconditionally.
//
// Which exemption loses when the joint budget binds is whoever asks last, and each keeps its
// own existing over-cap behavior: a pin degrades to an ordinary evictable entry (it is still
// readable, and its loss is reported where losses happen), a stash is REFUSED (so the caller
// declines the removal rather than promising what it cannot deliver). No new failure shape.
// ttlFor is the lifetime an entry gets when it is written or read. Rewind payloads take the
// shorter stashTTL, everything else the full ttl — keyed on the STASH FLAG rather than on the
// key, because a payload's key is a bare content hash the store cannot recognise (see Stasher).
func (m *Memory) ttlFor(e *entry) time.Duration {
	if e.stash {
		return m.stashTTL
	}
	if e.state && m.stateTTL > 0 {
		return m.stateTTL
	}
	return m.ttl
}

// setExpiry stamps an entry's deadline from its own horizon and keeps nextExpiry a valid lower
// bound. EVERY write that can move a deadline goes through here.
//
// It exists because the correctness argument otherwise has to be redone per site. Three of the five
// sites can only move a deadline LATER, where noteExpiry is a no-op by construction, and two can
// move it EARLIER (a plain entry claimed as a stash, ttl -> stashTTL). Getting that wrong is not a
// visible bug: a bound left above an entry's real expiry makes sweepExpired return early, so the
// entry is never reclaimed and — for a payload — the reserve slot is held for the life of the
// process, which is the permanent version of the saturation this whole change is about. The safety
// of the later-only sites also rests on stashTTL <= ttl and a monotonic clock, so it is a
// consequence of a cap elsewhere rather than a local property. One helper, one comparison, and a
// sixth site cannot get it wrong.
func (m *Memory) setExpiry(e *entry) {
	e.expires = m.now().Add(m.ttlFor(e))
	m.noteExpiry(e.expires)
}

func (m *Memory) pinCap() int   { return m.max / 2 }
func (m *Memory) stashCap() int { return m.max / 2 }

// evictableFloor is at least ONE entry. max/4 alone is 0 for max_entries of 2 or 3, and the
// exemptions (max/2 each) could then reach the whole cap — so the guarantee this comment and
// docs/reference/config.md both describe as unconditional had a hole at the bottom of the range.
// Only absurd configs reach it, but "unconditional" is either true or it is not.
func (m *Memory) evictableFloor() int {
	if f := m.max / 4; f > 0 {
		return f
	}
	return 1
}

// exemptRoom reports whether one more exempt entry can be admitted without eating into the
// evictable floor. Consulted by both exemptions, which is what makes the floor a floor.
func (m *Memory) exemptRoom() bool {
	return m.pinnedN+m.stashN < m.max-m.evictableFloor()
}

// StashRoom reports whether a NEW payload of size bytes would be admitted right now: a free
// entry slot under both the reserve cap and the shared exempt budget, and enough of the byte
// budget left. It reclaims what the TTL has released first, exactly as PutStash does, so the
// answer is not stale — a probe that said "full" on the strength of payloads that expired
// hours ago would skip work the store would in fact have taken.
//
// It claims nothing. See Stasher.StashRoom for why a probe exists at all.
func (m *Memory) StashRoom(size int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stashN >= m.stashCap() || !m.exemptRoom() || !m.byteRoom(size) {
		m.sweepExpired()
	}
	return m.stashN < m.stashCap() && m.exemptRoom() && m.byteRoom(size)
}

// byteRoom reports whether size more bytes fit in the reserve's byte budget. A payload larger
// than the whole budget is refused rather than admitted-and-over: the budget is the promise
// the operator sized, and one outsized output must not be the thing that breaks it.
func (m *Memory) byteRoom(size int) bool {
	return m.stashBytes+int64(size) <= m.stashMaxBytes
}

// PutStash stores a rewind payload under its marker key and reports whether it is retained.
// See Stasher for why the store cannot recognise these keys on its own, and why the boolean
// is the point.
//
// The policy, and the property it is chosen for: a live stash is NEVER evicted to make room
// for a new one. Under the old plain-Put behavior the guarantee decayed as the pipeline
// succeeded — every extra removal both consumed a slot and added a pinned decision, so more
// compaction meant more BROKEN promises. Refusing instead moves that pressure onto the
// removals not yet made: promises already outstanding stay good however long the run gets,
// and the mechanism declines new work rather than doing it irreversibly. Capacity becomes a
// configured quantity (max_entries) and exhaustion becomes a counter, in exchange for
// reversibility no longer being load-dependent.
func (m *Memory) PutStash(key string, payload []byte) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.items[key]; ok {
		e := el.Value.(*entry)
		// Byte accounting follows the payload, not the write: a refresh replaces the bytes,
		// so the reserve must be charged the difference. In practice it is zero — a stash key
		// IS the hash of its payload, so a refresh under the same key carries the same bytes —
		// but the accounting must not depend on that being true of every caller.
		if e.stash {
			m.stashBytes += int64(len(payload)) - int64(len(e.payload))
		}
		e.payload = payload
		// Claim a reserve slot if one has freed, exactly as Put re-claims a pin slot. An
		// entry already present is retained whatever the reserve says: refusing a REFRESH
		// would make a component decline to replay a marker it has already stamped, which
		// flips the message inside the provider's cached prefix — the cache-destructive
		// direction, and for content that is sitting right there. That is also why the byte
		// budget is not consulted here: a refresh is never refused, so an over-budget refresh
		// is charged honestly and the refusals it causes land on the NEXT new payload.
		if !e.stash && m.stashN < m.stashCap() && m.exemptRoom() {
			e.stash = true
			m.stashN++
			m.stashBytes += int64(len(payload))
		}
		// AFTER the slot claim above, so an entry that just became a stash gets the payload horizon
		// rather than keeping the one it was written with — the one refresh that moves a deadline
		// EARLIER, which is why setExpiry lowers the sweep bound unconditionally.
		m.setExpiry(e)
		m.ll.MoveToFront(el)
		return true
	}
	// The TTL is the only thing that releases a reserve slot now, so collect what it has
	// released before declaring the reserve full — otherwise a long-lived process refuses
	// forever on the strength of payloads that expired hours ago. One sweep, not one per
	// reclaimed entry: this is the saturated path, so it runs on every refusal.
	if m.stashN >= m.stashCap() || !m.exemptRoom() || !m.byteRoom(len(payload)) {
		m.sweepExpired()
	}
	if m.stashN >= m.stashCap() || !m.exemptRoom() || !m.byteRoom(len(payload)) {
		m.stashRefusedN++
		return false
	}
	e := &entry{key: key, payload: payload, stash: true}
	m.setExpiry(e)
	// A key the TTL took and a caller has now written again is the shorter payload horizon
	// working as designed: the replay re-derived the payload from the transcript, and the marker
	// it is about to send resolves. Counted here — the one place that knows the entry was absent
	// — because "reclaimed" and "reclaimed and absorbed" call for opposite operator responses.
	if _, wasReclaimed := m.reclaimed[key]; wasReclaimed {
		delete(m.reclaimed, key)
		for i, k := range m.reclaimedOrder {
			if k == key {
				m.reclaimedOrder = append(m.reclaimedOrder[:i], m.reclaimedOrder[i+1:]...)
				break
			}
		}
		m.stashRevivedN++
	}
	m.stashN++
	m.stashBytes += int64(len(payload))
	m.items[key] = m.ll.PushFront(e)
	for m.ll.Len() > m.max {
		if !m.evictOldest() {
			break // everything left is pinned or stashed
		}
	}
	return true
}

// StashStat is the rewind reserve's state, reported as a struct because the reserve now has
// two budgets and returning six positional values invites the caller to mix them up.
type StashStat struct {
	Live     int   // payloads held right now
	Capacity int   // the reserve's entry cap (stashCap)
	Bytes    int64 // what those payloads cost
	MaxBytes int64 // the reserve's byte budget
	// Refused counts payloads PutStash DECLINED — removals not made, rather than removals
	// made irreversibly. Expired counts payloads the TTL reclaimed, which is the only way a
	// stash leaves now that LRU pressure cannot evict one.
	Refused int64
	Expired int64
	// Revived counts payloads WRITTEN AGAIN under a key the TTL had reclaimed — a replay
	// re-derived the payload from the transcript before its marker went upstream, so the
	// reclamation cost nothing. It is the half of Expired that is benign, split out for the same
	// reason stash_refused and stash_missing are: Expired alone reports both "the reserve
	// released a payload nobody wanted" and "an outstanding marker just lost its payload", and
	// those call for opposite responses (nothing vs. raise stash_ttl_seconds).
	//
	// Read it as a RATE against Expired. Revived tracking Expired means the shorter payload
	// horizon is being absorbed as designed; Expired climbing while Revived stays flat means
	// payloads are being reclaimed from sessions that then never came back — also fine, that is
	// the reclamation this exists to do — and the outcome to alert on is neither of these but
	// stash_missing, which is what a reclamation that was NOT absorbed produces.
	Revived int64
}

// StashStats reports the rewind reserve against both of its budgets.
//
// Refused is the operator-facing number, and it is deliberately upstream of
// expand_unresolved_missing: that counter only moves when the AGENT asks for content and is
// told it is gone, so a run could exhaust the reserve for an hour and read as healthy until
// something happened to request an expand. This one moves at the moment the budget binds.
//
// Reading Live/Capacity against Bytes/MaxBytes is what tells an operator WHICH budget bound,
// and so which knob to turn: entries near capacity with bytes far from the budget means raise
// max_entries; the reverse means raise stash_max_bytes (or reduce what the pipeline removes).
func (m *Memory) StashStats() StashStat {
	m.mu.Lock()
	defer m.mu.Unlock()
	return StashStat{
		Live: m.stashN, Capacity: m.stashCap(),
		Bytes: m.stashBytes, MaxBytes: m.stashMaxBytes,
		Refused: m.stashRefusedN, Expired: m.stashExpiredN, Revived: m.stashRevivedN,
	}
}

func (m *Memory) Put(key string, payload []byte) {
	if d, late := m.put(key, payload); late {
		d.flushClosed()
	}
}

// put is Put under m.mu. late is true when the row went to a closed Disk, which Put then
// flushes without the lock.
func (m *Memory) put(key string, payload []byte) (*Disk, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putLocked(key, payload)
	// Write-through to disk, after the memory write and without waiting for it: enqueue only
	// records the value in a map. A rewind payload never gets here (PutStash), and enqueue refuses
	// any key outside the persisted namespaces.
	d := m.disk
	return d, d != nil && d.enqueue(key, payload, m.now())
}

// putLocked is Put's memory write. The caller holds m.mu. LoadSession uses it too, so a value read
// back from disk is not written to disk again.
func (m *Memory) putLocked(key string, payload []byte) {
	// Writing a key previously recorded as lost IS the repair — the decision is present
	// again. Counted here, before either branch, so it is not missed when the entry still
	// exists (over the pin cap it stays in the map, unpinned) and so a decision that is
	// immediately unprotected again is not ALSO scored as repaired: repaired must never
	// exceed dropped, or frozen_flips reads 0 while messages are in fact flipping.
	if _, wasLost := m.lostFrozen[key]; wasLost {
		delete(m.lostFrozen, key)
		for i, k := range m.lostOrder {
			if k == key {
				m.lostOrder = append(m.lostOrder[:i], m.lostOrder[i+1:]...)
				break
			}
		}
		m.repairedN++
	}
	if el, ok := m.items[key]; ok {
		e := el.Value.(*entry)
		e.payload = payload
		e.fromDisk = false
		// setExpiry, not m.ttl: a plain Put must not hand a rewind payload the long horizon and
		// undo the split. Namespaces do not collide today (a payload's key is a bare hash), so
		// this is the invariant held at the write rather than a fix for an observed path.
		m.setExpiry(e)
		// Claim a pin slot if one has since freed (an earlier session's decisions expired):
		// the cap is a live-entry budget, not a lifetime quota, so re-freezing every turn
		// eventually protects this decision instead of leaving it permanently second-class.
		if !e.pinned && m.isPinPrefix(key) && !m.noSlide && m.pinnedN < m.pinCap() && m.exemptRoom() {
			e.pinned = true
			m.pinnedN++
		}
		m.ll.MoveToFront(el)
		return
	}
	e := &entry{key: key, payload: payload, state: isStateKey(key)}
	// Pin frozen decisions, but never more than half the cache: past that the marginal
	// pin protects one message while starving the rewind stashes the expand loop needs.
	// Over the cap the entry is simply evictable — NOT recorded as lost: it is present and
	// readable right now, and calling it "dropped" at write time both inflates the drop
	// count with live entries and makes the very next re-freeze look like a repair. Its
	// loss, if it comes, is recorded where losses actually happen (remove).
	if m.isPinPrefix(key) && !m.noSlide && m.pinnedN < m.pinCap() && m.exemptRoom() {
		e.pinned = true
		m.pinnedN++
	}
	m.setExpiry(e)
	m.items[key] = m.ll.PushFront(e)
	for m.ll.Len() > m.max {
		if !m.evictOldest() {
			break // everything left is pinned
		}
	}
}

// noteLost records that a frozen decision under key is gone, so a later Get miss is
// distinguishable from "never frozen". Bounded by the entry cap, evicting the OLDEST mark
// first: dropping an arbitrary one let a busy session delete another session's fresh mark,
// so that session's next turn saw a plain miss and flipped its message unrepaired.
// ponytail: FIFO over one shared budget, not a per-session quota — the marks are
// session-scoped keys and short-lived (cleared by the next re-freeze), so age is a good
// enough proxy. Revisit if one session's churn is ever shown to starve another's.
func (m *Memory) noteLost(key string) {
	if _, dup := m.lostFrozen[key]; dup {
		return // already marked; don't double-count or re-queue
	}
	for len(m.lostFrozen) >= m.max && len(m.lostOrder) > 0 {
		oldest := m.lostOrder[0]
		m.lostOrder = m.lostOrder[1:]
		delete(m.lostFrozen, oldest)
	}
	m.lostFrozen[key] = struct{}{}
	m.lostOrder = append(m.lostOrder, key)
	m.lostN++
}

// noteReclaimed records that the TTL took the payload under key, so a later PutStash of the
// same key is recognisable as a revival. Bounded FIFO like noteLost: oldest mark goes first, so
// a busy session cannot delete another's fresh mark and under-count its revival.
func (m *Memory) noteReclaimed(key string) {
	if _, dup := m.reclaimed[key]; dup {
		return
	}
	for len(m.reclaimed) >= m.max && len(m.reclaimedOrder) > 0 {
		oldest := m.reclaimedOrder[0]
		m.reclaimedOrder = m.reclaimedOrder[1:]
		delete(m.reclaimed, oldest)
	}
	m.reclaimed[key] = struct{}{}
	m.reclaimedOrder = append(m.reclaimedOrder, key)
}

// FrozenLost reports whether a frozen entry under key existed and was dropped (TTL
// expiry or the pin cap) — the "was frozen, now lost" signal. See FrozenLoser.
func (m *Memory) FrozenLost(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.lostFrozen[key]
	return ok
}

// FrozenLossStats returns how many frozen decisions this store has DROPPED since start
// (TTL expiry, or eviction) and how many of those were later re-Put — restored to the
// store, so a replay can land again instead of the message flipping.
//
// Counted per DROP EVENT, not per distinct key: one key that expires, is re-frozen, and
// expires again contributes 2 drops and 1 repair. That is the intended reading — each
// event is a separate opportunity for a flip — but it means dropped−repaired is a running
// balance (marks still outstanding), not a total of distinct broken keys. A repeat drop of
// an already-marked key is not double-counted while its mark is outstanding.
func (m *Memory) FrozenLossStats() (dropped, repaired int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lostN, m.repairedN
}

// Peek reports whether key is live without sliding its TTL or reordering the LRU. See Peeker.
//
// It deliberately does NOT remove an entry it finds expired, unlike Get. Removing would make a
// read-only probe mutate the store's accounting — including stash_expired and the reserve's byte
// total — from a caller that only asked a question. The sweep reclaims it at the normal time.
func (m *Memory) Peek(key string) bool {
	_, ok := m.PeekValue(key)
	return ok
}

// PeekValue is Peek with the payload. See ValuePeeker. The slice is the stored one: the caller reads it only.
func (m *Memory) PeekValue(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.items[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*entry)
	if m.now().After(e.expires) {
		return nil, false
	}
	return e.payload, true
}

func (m *Memory) Get(key string) ([]byte, bool) {
	if v, ok := m.getMem(key); ok {
		return v, true
	}
	return m.getGlobal(key) // a miss: the disk copy may hold a session-less key (nil disk: false)
}

func (m *Memory) getMem(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.items[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*entry)
	if m.now().After(e.expires) {
		m.remove(el)
		return nil, false
	}
	// Sliding TTL: an entry still being read is still live. The TTL exists to reclaim
	// state for FINISHED sessions, not to kill a decision an ongoing session replays
	// every turn — expiring a frozen compaction mid-task flips an already-cached
	// message's representation and forces the provider to re-write the whole suffix
	// (one cache-write costs 11.5 cache-reads). Recency and lifetime refresh together.
	if !m.noSlide {
		m.setExpiry(e)
	}
	m.ll.MoveToFront(el)
	return e.payload, true
}

func (m *Memory) Sticky(session string) map[string]struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	src := m.sticky[session]
	out := make(map[string]struct{}, len(src))
	for k := range src {
		out[k] = struct{}{}
	}
	return out
}

func (m *Memory) MarkSticky(session, id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sticky[session]
	if s == nil {
		if len(m.sticky) >= m.maxStick {
			// drop an arbitrary session to stay bounded; ponytail: good enough
			// until a real eviction policy is warranted.
			for k := range m.sticky {
				delete(m.sticky, k)
				break
			}
		}
		s = map[string]struct{}{}
		m.sticky[session] = s
	}
	s[id] = struct{}{}
}

// noteExpiry keeps nextExpiry a valid LOWER BOUND on the earliest expires in the store: it only
// ever lowers the bound, so a sweep is skipped only when nothing can possibly have expired.
//
// Being too LOW is safe — it costs one wasted sweep. Being too HIGH is not: sweepExpired returns
// early and an expired entry is never reclaimed, which for a payload means a reserve slot held
// forever. That is why every write that can move a deadline earlier must come through here. Two
// horizons make this less obvious than it was: a plain write's now+ttl is no longer "the latest
// of any live entry", because a payload written a moment later gets now+stashTTL, which is
// sooner. A sweep recomputes the bound exactly from what survived.
func (m *Memory) noteExpiry(t time.Time) {
	if m.nextExpiry.IsZero() || t.Before(m.nextExpiry) {
		m.nextExpiry = t
	}
}

// sweepExpired removes EVERY already-expired entry, pinned and stashed included, and reports
// how many it took. Without it an exempt entry is immortal — the TTL is otherwise only
// enforced in Get, and a dead session is never read again — so pinnedN/stashN would ratchet
// to their caps and stay there, leaking the reserve and silently disabling the exemption for
// every later session.
//
// One pass over the list, and skipped outright when nextExpiry proves nothing can have
// expired. The predecessor reclaimed a single entry per call, so a saturated reserve walked
// the whole list under the global mutex on every refused PutStash, and again per entry when
// several had expired.
func (m *Memory) sweepExpired() int {
	now := m.now()
	if !m.nextExpiry.IsZero() && !now.After(m.nextExpiry) {
		return 0 // the earliest expiry is still in the future; nothing to find
	}
	n := 0
	var soonest time.Time
	for el := m.ll.Back(); el != nil; {
		prev := el.Prev()
		e := el.Value.(*entry)
		if now.After(e.expires) {
			m.remove(el)
			n++
		} else if soonest.IsZero() || e.expires.Before(soonest) {
			soonest = e.expires
		}
		el = prev
	}
	// Recomputed from what survived, so the bound is exact here and only decays (safely,
	// downward) as later writes seed it.
	m.nextExpiry = soonest
	return n
}

// evictOldest drops the least-recently-used entry that is neither pinned nor stashed,
// walking back over the exempt ones. Reports false when nothing is evictable.
func (m *Memory) evictOldest() bool {
	if m.sweepExpired() > 0 {
		return true
	}
	// Nothing expired, so take the LRU entry that is not exempt. Stashes are exempt for a
	// DIFFERENT reason from pins: a pin protects the bytes of an already-cached message, a
	// stash protects a promise this proxy made to the model in a marker it has already sent.
	// Evicting one here is what #187 was — the cheap decision record survived, the payload it
	// pointed at did not, and the removal became irreversible with nothing reported.
	for el := m.ll.Back(); el != nil; el = el.Prev() {
		if e := el.Value.(*entry); !e.pinned && !e.stash {
			m.remove(el)
			return true
		}
	}
	return false
}

func (m *Memory) remove(el *list.Element) {
	e := el.Value.(*entry)
	if e.pinned {
		m.pinnedN--
	}
	if e.stash {
		m.stashN--
		m.stashBytes -= int64(len(e.payload))
		m.noteReclaimed(e.key)
		// A stash reaches here only from a TTL-driven caller — sweepExpired, or Get's lazy-expiry
		// branch on a single entry it finds past its deadline. LRU pressure cannot take one
		// (evictOldest skips on !e.pinned && !e.stash), which is the case that WOULD make this
		// counter wrong: an eviction booked as a TTL expiry would send an operator to ttl_seconds
		// for a capacity problem. Both real callers are TTL-driven, so the increment is right.
		//
		// (An earlier version of this comment named sweepExpired as the only path. Get's branch
		// makes that false while leaving the conclusion intact, and the sentence below leans on the
		// conclusion — so it is worth being exact about which claim is doing the work.)
		//
		// Counted rather than silent because it is the one remaining way an outstanding marker can
		// stop resolving, and an operator seeing expand_unresolved_missing needs to know whether
		// the answer is "raise max_entries" (refused) or "raise stash_ttl_seconds" (expired).
		m.stashExpiredN++
	}
	// Any replay decision disappearing must be detectable — keyed on the NAMESPACE, not on
	// the pin flag. An entry that missed the pin cap is exactly the one most likely to be
	// dropped, and gating this on e.pinned would let it vanish silently: unreported, and so
	// never repaired. (noSlide reproduces the OLD store, which had no loss signal at all.)
	if m.isPinPrefix(e.key) && !m.noSlide {
		m.noteLost(e.key)
	}
	m.ll.Remove(el)
	delete(m.items, e.key)
}

// PrefixCopier is an OPTIONAL Store capability: listing the live entries under one key prefix.
// CarryPrefix uses it to move a small namespace from one store to another.
type PrefixCopier interface {
	// EntriesWithPrefix returns a copy of every live (not expired) entry whose key starts with prefix.
	EntriesWithPrefix(prefix string) map[string][]byte
}

// EntriesWithPrefix lists the live entries under prefix. It does not change any lifetime or order.
func (m *Memory) EntriesWithPrefix(prefix string) map[string][]byte {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	out := map[string][]byte{}
	for k, el := range m.items {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		e := el.Value.(*entry)
		if now.After(e.expires) {
			continue
		}
		out[k] = append([]byte(nil), e.payload...)
	}
	return out
}

// CarryPrefix copies every entry under prefix from one store to another and returns how many it
// copied. It does nothing, and returns 0, when either store is nil or the source cannot list. It
// never fails: the caller treats a store that cannot carry as today's behavior (a fresh store).
func CarryPrefix(from, to Store, prefix string) (n int) {
	if from == nil || to == nil {
		return 0
	}
	defer func() {
		if recover() != nil {
			n = 0 // fail open
		}
	}()
	pc, ok := from.(PrefixCopier)
	if !ok || !to.Persists() {
		return 0 // a destination that keeps nothing (store.Nop) keeps no marks either
	}
	for k, v := range pc.EntriesWithPrefix(prefix) {
		to.Put(k, v)
		n++
	}
	return n
}
