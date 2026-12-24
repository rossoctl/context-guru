package keepalive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/internal/testutil"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
	"github.com/rossoctl/context-guru/thread"
)

// sweepAsker stands in for the host's PrefixAsker: it answers "drop" for every label it is shown, and
// reports the cache read the caller gates on.
type sweepAsker struct {
	calls     atomic.Int64
	lastAsk   atomic.Value
	cacheRead int
	err       error
}

func (a *sweepAsker) Ask(_ context.Context, _ string, ask string) (string, components.PrefixUsage, error) {
	a.calls.Add(1)
	a.lastAsk.Store(ask)
	if a.err != nil {
		return "", components.PrefixUsage{}, a.err
	}
	var parts []string
	for i := 0; strings.Contains(ask, fmt.Sprintf("[%d] ", i)); i++ {
		parts = append(parts, fmt.Sprintf(`{"i":%d,"needed_by":"none","quote":"","verdict":"drop"}`, i))
	}
	return "[" + strings.Join(parts, ",") + "]", components.PrefixUsage{CacheRead: a.cacheRead, Fresh: 600, Output: 300}, nil
}

func sweepToolMsg(id, text string) bschemas.ChatMessage {
	m := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleTool}
	schema.SetMessageText(&m, text)
	call := id
	m.ChatToolMessage = &bschemas.ChatToolMessage{ToolCallID: &call}
	return m
}

// sweepConversation is a user turn and n large tool outputs with wire ids.
// kaToolBody is kaBody ending at a tool_result turn, the shape on which the sweep's question may stand in
// for a planned ping (#776): after it the question renews the turn's cache entry (#777).
const kaToolBody = `{"model":"aws/claude-sonnet-5","max_tokens":32000,"stream":true,` +
	`"tools":[{"name":"Bash","description":"run a command","input_schema":{"type":"object"}}],` +
	`"system":[{"type":"text","text":"you are claude code","cache_control":{"type":"ephemeral"}},` +
	`{"type":"text","text":"Current branch: main","cache_control":{"type":"ephemeral"}}],` +
	`"messages":[{"role":"user","content":"hi"},` +
	`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok",` +
	`"cache_control":{"type":"ephemeral"}}]},` +
	`{"role":"system","content":"reminder"}]}`

func sweepConversation(n int) []bschemas.ChatMessage {
	user := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
	schema.SetMessageText(&user, "fix the failing tests")
	msgs := []bschemas.ChatMessage{user}
	for i := 0; i < n; i++ {
		msgs = append(msgs, sweepToolMsg(fmt.Sprintf("toolu_k%d", i),
			strings.Repeat(fmt.Sprintf("candidate %d distinct line\n", i), 900)))
	}
	return msgs
}

// registerSweep puts the sweep's registration for session "sess-1" in place, through the sweep's own
// Offload, and arranges for it to be removed.
func registerSweep(t *testing.T, st store.Store, asker components.PrefixAsker, model string, msgs []bschemas.ChatMessage) {
	t.Helper()
	if err := offload.RegisterSweepPingForTest("sess-1", "", st, asker, model, msgs, "min_tokens: 2000\n"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { offload.ClearKeepAliveCandidate(thread.Key("sess-1", "")) })
}

func waitSweepOutcome(t *testing.T, k *Keeper, fs *fakeDispatcher) {
	t.Helper()
	testutil.WaitFor(t, "a sweep outcome", func() bool {
		return k.sweepSubstituted.Load()+k.sweepAskFailed.Load()+k.sweepOverBudget.Load()+int64(fs.n()) >= 1
	})
}

// ⭐ POINT 1 (A1): the question takes the place of the ping. It is counted once as THE ping for the
// span, no ordinary ping is sent, and the answer is held for the thread with its wait cause (point 12).
func TestKeepAliveSendsTheSweepQuestionInPlaceOfTheNextPing(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	if n := k.Sweep(clock.advance(281 * time.Second)); n != 1 {
		t.Fatalf("the due ping did not fire (%d)", n)
	}
	waitSweepOutcome(t, k, fs)
	if k.sweepSubstituted.Load() != 1 {
		t.Fatalf("sweepSubstituted = %d, want 1 (ask failed %d, over budget %d, ordinary pings %d)",
			k.sweepSubstituted.Load(), k.sweepAskFailed.Load(), k.sweepOverBudget.Load(), fs.n())
	}
	if fs.n() != 0 {
		t.Errorf("sent %d ordinary pings: the question must replace the ping, not add to it", fs.n())
	}
	if got := k.pings.Load(); got != 1 {
		t.Errorf("pings = %d, want 1: a substituted ping counts once", got)
	}
	if asker.calls.Load() != 1 {
		t.Errorf("asked %d times, want 1", asker.calls.Load())
	}
	asked, proposed, waiting, ok := offload.HeldSweepAnswerForTest(st, thread.Key("sess-1", ""))
	if !ok || asked != 3 || proposed != 3 {
		t.Fatalf("held answer = (%d asked, %d proposed, ok=%v), want 3 and 3", asked, proposed, ok)
	}
	// rec's response carried no tool_use and parsed usage, so the thread waits on the human.
	if waiting != "human" {
		t.Errorf("wait cause = %q, want human", waiting)
	}
	s := k.Stats()
	if s.SweepSubstituted != 1 || s.SweepHeld < 1 || s.SweepAsked < 1 {
		t.Errorf("stats = substituted %d, held %d, asked %d", s.SweepSubstituted, s.SweepHeld, s.SweepAsked)
	}
}

// The wait cause is the establishing response's own: a response that called a tool waits on its tool.
func TestTheWaitCauseComesFromTheEstablishingResponse(t *testing.T) {
	k, fs, clock := testKeeperWith(t, func(o *Options) {
		o.OpenTasks = func(string, string, string) (int, int) { return 0, 0 }
	})
	st := store.NewMemory(store.Options{MaxEntries: 400})
	registerSweep(t, st, &sweepAsker{cacheRead: 48576}, "claude-sonnet-5", sweepConversation(2))
	at := clock.now()
	for _, d := range []time.Duration{-time.Second, 0} {
		k.Record(Record{Key: sess1, StartedAt: at.Add(d), Body: []byte(kaToolBody), Provider: bschemas.Anthropic,
			Route: "/v1/messages", Status: http.StatusOK, Usage: Usage{CacheRead: 48576, CacheWrite: 1200},
			UsageOK: true, ToolUseNames: []string{"Read", "Bash"}, Policy: kaPolicy(), Header: kaHeader(),
			Hold: fakeOf(k).hold(sess1)})
	}
	k.Sweep(clock.advance(281 * time.Second))
	waitSweepOutcome(t, k, fs)
	_, _, waiting, ok := offload.HeldSweepAnswerForTest(st, thread.Key("sess-1", ""))
	if !ok || waiting != "own_tool" {
		t.Fatalf("wait cause = %q (held %v), want own_tool", waiting, ok)
	}
}

// A second ping in the same idle span is an ordinary ping: the conversation was already asked about.
func TestKeepAliveSecondPingOfASpanIsPlain(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(2))

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 2)
	if asker.calls.Load() != 1 {
		t.Errorf("asked %d times across two pings, want 1", asker.calls.Load())
	}
	if fs.n() != 1 {
		t.Errorf("sent %d ordinary pings, want 1 (the second ping of the span)", fs.n())
	}
}

// FAIL OPEN: a question that fails is replaced by the ordinary ping.
func TestKeepAliveSweepQuestionFallsBackToAPingOnFailure(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576, err: errors.New("upstream 529")}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(2))

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if fs.n() != 1 {
		t.Fatalf("sent %d ordinary pings after the question failed, want 1", fs.n())
	}
	if k.sweepSubstituted.Load() != 0 || k.sweepAskFailed.Load() != 1 {
		t.Errorf("substituted %d, failed %d, want 0 and 1", k.sweepSubstituted.Load(), k.sweepAskFailed.Load())
	}
	if _, _, _, ok := offload.HeldSweepAnswerForTest(st, thread.Key("sess-1", "")); ok {
		t.Error("an answer that never arrived was held")
	}
}

// ⭐ A4: a plain ping, and the skip is counted as sweep_model_declined.
func TestKeepAliveSendsAPlainPingWhereTheQuestionWouldBreakTheCache(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	msgs := sweepConversation(3)
	// A thinking block before the last message, on a model that keeps only the last turn's thinking.
	think := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleAssistant,
		ChatAssistantMessage: &bschemas.ChatAssistantMessage{}}
	reasoning := "working through it"
	think.ChatAssistantMessage.Reasoning = &reasoning
	schema.SetMessageText(&think, "looking")
	msgs = append([]bschemas.ChatMessage{msgs[0], think}, msgs[1:]...)
	registerSweep(t, st, asker, "claude-haiku-4-5", msgs)

	before := k.Stats().SweepModelDeclined
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if asker.calls.Load() != 0 {
		t.Fatalf("the question was sent %d times on a model it breaks the cache of", asker.calls.Load())
	}
	if fs.n() != 1 {
		t.Fatalf("sent %d ordinary pings, want 1", fs.n())
	}
	if got := k.Stats().SweepModelDeclined - before; got != 1 {
		t.Errorf("sweep_model_declined moved by %d, want 1", got)
	}
}

// The per-ping ceiling applies to the question's own projected cost.
func TestKeepAliveSweepQuestionRespectsTheCostCap(t *testing.T) {
	k, fs, clock := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 20000}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))

	pol := kaPolicy()
	pol.MaxUSDPerPing = 0.02 // ping ≈ $0.0076; the question ≈ $0.0836
	at := clock.now()
	for _, d := range []time.Duration{-time.Second, 0} {
		rec(k, pol, sess1, at.Add(d), kaToolBody, http.StatusOK, Usage{CacheRead: 20000}, true)
	}
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if asker.calls.Load() != 0 {
		t.Errorf("an over-budget question was dispatched %d times", asker.calls.Load())
	}
	if k.sweepOverBudget.Load() != 1 || fs.n() != 1 {
		t.Errorf("over-budget %d, ordinary pings %d, want 1 and 1", k.sweepOverBudget.Load(), fs.n())
	}
}

// No registration, no question: the ordinary ping goes out and the reason is counted.
func TestKeepAliveWithNoSweepRegistrationSendsAnOrdinaryPing(t *testing.T) {
	k, fs, clock := testKeeper(t)
	before := k.Stats().SweepNoCandidate
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if fs.n() != 1 || k.sweepSubstituted.Load() != 0 {
		t.Fatalf("ordinary pings %d, substituted %d, want 1 and 0", fs.n(), k.sweepSubstituted.Load())
	}
	if k.Stats().SweepNoCandidate-before < 1 {
		t.Error("the missing registration was not counted")
	}
}

// The summary goes first when it has material: it replaces the very candidates the sweep would ask
// about (#404 point 10, which PR D makes explicit).
func TestKeepAliveSummaryTakesThePingBeforeTheSweep(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(2))
	model := &fakeSummaryModel{out: "<summary>explored the handler, 3 tests fail.</summary>"}
	kaCandidate(t, "sess-1", st, model)

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	testutil.WaitFor(t, "a substitute or a plain ping", func() bool {
		return k.summarySubstituted.Load()+k.sweepSubstituted.Load()+int64(fs.n()) >= 1
	})
	if k.summarySubstituted.Load() != 1 || k.sweepSubstituted.Load() != 0 || asker.calls.Load() != 0 {
		t.Errorf("summary %d, sweep %d, sweep asks %d: the summary must take the ping",
			k.summarySubstituted.Load(), k.sweepSubstituted.Load(), asker.calls.Load())
	}
}

// ⭐ A2. Keep-alive off, or a prompt under the keep-alive floor (80k): the keeper never pings, so the
// sweep is never asked. No keep-alive means no question.
func TestNoKeepAliveNoQuestion(t *testing.T) {
	for _, tc := range []struct {
		name string
		pol  func() Policy
	}{
		{"keep-alive off", func() Policy { p := kaPolicy(); p.KeepAlive = false; return p }},
		{"prompt under the 80k floor", func() Policy { p := kaPolicy(); p.MinPrefixTokens = 80000; return p }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, fs, clock := testKeeper(t)
			st := store.NewMemory(store.Options{MaxEntries: 400})
			asker := &sweepAsker{cacheRead: 48576}
			registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
			recordOne(t, k, tc.pol(), kaToolBody, clock.now())
			if n := k.Sweep(clock.advance(281 * time.Second)); n != 0 {
				t.Fatalf("a ping fired (%d) where the keeper should track nothing", n)
			}
			if asker.calls.Load() != 0 || fs.n() != 0 {
				t.Fatalf("question asks %d, pings %d, want none", asker.calls.Load(), fs.n())
			}
		})
	}
}

// ⭐ A3: one candidate gives a question (the offload tests use one); zero candidates give a plain ping.
func TestKeepAliveWithZeroCandidatesSendsAPlainPing(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	small := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
	schema.SetMessageText(&small, "hello")
	// A big output that is already a marker: it registers, and offers nothing. The marker is real,
	// so its original is stashed (text that only quotes marker syntax is a candidate, #721).
	st.Put("abcdef0", []byte("the stashed original"))
	registerSweep(t, st, asker, "claude-sonnet-5", []bschemas.ChatMessage{small,
		sweepToolMsg("toolu_s", strings.Repeat("a spent line\n", 900)+expand.Marker("abcdef0"))})
	before := k.Stats().SweepNoInventory
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if asker.calls.Load() != 0 || fs.n() != 1 {
		t.Fatalf("question asks %d, ordinary pings %d, want 0 and 1", asker.calls.Load(), fs.n())
	}
	if k.Stats().SweepNoInventory-before != 1 {
		t.Error("the empty inventory was not counted")
	}
}

type panicAskerKA struct{}

func (panicAskerKA) Ask(context.Context, string, string) (string, components.PrefixUsage, error) {
	panic("boom in Ask")
}

// FAIL OPEN: a panic in the question leaves the ordinary ping, the keeper keeps running, and the panic
// is counted.
func TestKeepAliveSurvivesAPanicInTheQuestion(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	registerSweep(t, st, panicAskerKA{}, "claude-sonnet-5", sweepConversation(3))
	before := k.Stats().SweepPanics
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if fs.n() != 1 {
		t.Fatalf("sent %d ordinary pings after the panic, want 1", fs.n())
	}
	if k.Stats().SweepPanics-before != 1 {
		t.Errorf("the panic was not counted (%d)", k.Stats().SweepPanics-before)
	}
	if k.sweepSubstituted.Load() != 0 {
		t.Error("a panicked question was booked as the ping")
	}
}

// The keeper's own recover is the last line: a panic OUTSIDE the offload package's recovers (here the
// host's open-task hook, called while the wait cause is built) must still leave the ordinary ping.
func TestKeepAliveSurvivesAPanicInTheKeepersOwnQuestionCode(t *testing.T) {
	k, fs, clock := testKeeperWith(t, func(o *Options) {
		o.OpenTasks = func(string, string, string) (int, int) { panic("boom in OpenTasks") }
	})
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if fs.n() != 1 {
		t.Fatalf("sent %d ordinary pings after the keeper-level panic, want 1", fs.n())
	}
	if k.sweepAskFailed.Load() != 1 || k.sweepSubstituted.Load() != 0 {
		t.Errorf("ask failed %d, substituted %d, want 1 and 0", k.sweepAskFailed.Load(), k.sweepSubstituted.Load())
	}
}

// registerSweepThread is registerSweep for one thread of session "sess-1".
func registerSweepThread(t *testing.T, th string, st store.Store, asker components.PrefixAsker, msgs []bschemas.ChatMessage) {
	t.Helper()
	if err := offload.RegisterSweepPingForTest("sess-1", th, st, asker, "claude-sonnet-5", msgs, "min_tokens: 2000\n"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { offload.ClearKeepAliveCandidate(thread.Key("sess-1", th)) })
}

// kaCandidateThread registers a summary candidate for one thread of session "sess-1".
func kaCandidateThread(t *testing.T, th string, st store.Store, m *fakeSummaryModel) {
	t.Helper()
	msg := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
	schema.SetMessageText(&msg, "conversation of thread "+th)
	span := []bschemas.ChatMessage{msg}
	call := func(ctx context.Context) (string, error) { return m.CompleteMessages(ctx, "", span) }
	offload.RegisterThreadKeepAliveCandidateForTest("sess-1", th, st, call, "messages", span, 1, "", 0)
	t.Cleanup(func() { offload.ClearKeepAliveCandidate(thread.Key("sess-1", th)) })
}

// ⭐ S1, trigger fired. A thread the summarizer registered for (its trigger fired) has the summary
// take the ping. The sweep does not ask, and the skip is counted.
func TestWhenTheSummarizerTriggerFiresTheSummaryTakesThePingAndTheSweepDoesNotAsk(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(2))
	model := &fakeSummaryModel{out: "<summary>explored the handler, 3 tests fail.</summary>"}
	kaCandidate(t, "sess-1", st, model)
	before := k.Stats().SweepSummaryOwnedPing

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	testutil.WaitFor(t, "a substitute or a plain ping", func() bool {
		return k.summarySubstituted.Load()+k.sweepSubstituted.Load()+int64(fs.n()) >= 1
	})
	if k.summarySubstituted.Load() != 1 || model.calls.Load() != 1 {
		t.Errorf("summary substituted %d, summary calls %d, want 1 and 1", k.summarySubstituted.Load(), model.calls.Load())
	}
	if asker.calls.Load() != 0 || k.sweepSubstituted.Load() != 0 {
		t.Errorf("the sweep asked (%d asks, %d substituted) on a ping the summary owns",
			asker.calls.Load(), k.sweepSubstituted.Load())
	}
	if got := k.Stats().SweepSummaryOwnedPing - before; got != 1 {
		t.Errorf("sweep_summary_owned_ping rose by %d, want 1", got)
	}
}

// ⭐ S1, trigger did not fire. No summary candidate on the thread: the sweep asks and nothing is counted
// as a skip.
func TestWhenTheSummarizerTriggerDoesNotFireTheSweepAsks(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(2))
	before := k.Stats().SweepSummaryOwnedPing

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitSweepOutcome(t, k, fs)
	if k.sweepSubstituted.Load() != 1 || asker.calls.Load() != 1 || fs.n() != 0 {
		t.Errorf("substituted %d, asks %d, ordinary pings %d, want 1, 1, 0",
			k.sweepSubstituted.Load(), asker.calls.Load(), fs.n())
	}
	if got := k.Stats().SweepSummaryOwnedPing - before; got != 0 {
		t.Errorf("sweep_summary_owned_ping rose by %d with no summary candidate", got)
	}
}

// ⭐ One ping never runs both calls, with 2 threads due at the same time. Thread A has both a summary
// and a sweep candidate (summary wins). Thread B has only a sweep candidate (sweep asks). Each ping runs
// exactly one call, and the sweep's ask on B is its only ask.
func TestOnePingNeverRunsBothCallsWithTwoThreadsDue(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	sumA := &fakeSummaryModel{out: "<summary>thread A so far.</summary>"}
	registerSweepThread(t, "", st, asker, sweepConversation(2))
	kaCandidateThread(t, "", st, sumA)
	registerSweepThread(t, "a:B", st, asker, sweepConversation(2))

	t0 := clock.now()
	for _, th := range []string{"", "a:B"} {
		for i := 0; i < 2; i++ {
			rec(k, kaPolicy(), Key{Tenant: "t1", Session: "sess-1", Thread: th},
				t0.Add(time.Duration(i)*time.Second), kaToolBody, http.StatusOK, Usage{CacheRead: 48576}, true)
		}
	}
	if n := k.Sweep(clock.advance(283 * time.Second)); n != 2 {
		t.Fatalf("fired %d pings, want 2 (both threads due at once)", n)
	}
	waitPings(t, k, 2)
	if got := k.pings.Load(); got != 2 {
		t.Fatalf("pings = %d, want 2: one per thread, never 2 on one thread", got)
	}
	if sumA.calls.Load() != 1 {
		t.Errorf("summary calls on thread A = %d, want 1", sumA.calls.Load())
	}
	if asker.calls.Load() != 1 {
		t.Errorf("sweep asks = %d, want 1 (thread B only)", asker.calls.Load())
	}
	if k.summarySubstituted.Load() != 1 || k.sweepSubstituted.Load() != 1 || fs.n() != 0 {
		t.Errorf("summary %d, sweep %d, ordinary %d, want 1, 1, 0",
			k.summarySubstituted.Load(), k.sweepSubstituted.Load(), fs.n())
	}
}

// A claimed ping frees the thread and the sweep's collection slot on every exit, a declined question
// included: the next ping on the thread can claim and ask again.
func TestAClaimedPingFreesTheThreadAndTheSlotOnEveryExit(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	small := bschemas.ChatMessage{Role: bschemas.ChatMessageRoleUser}
	schema.SetMessageText(&small, "hello")
	st.Put("abcdef0", []byte("the stashed original"))
	registerSweep(t, st, asker, "claude-sonnet-5", []bschemas.ChatMessage{small,
		sweepToolMsg("toolu_s", strings.Repeat("a spent line\n", 900)+expand.Marker("abcdef0"))})
	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second)) // declines: no inventory, ordinary ping
	waitPings(t, k, 1)
	_ = fs
	c := offload.ClaimPing(thread.Key("sess-1", ""))
	defer c.Release()
	if c.Choice != offload.PingSweep {
		t.Errorf("claim after a declined ping = %q, want sweep: the thread was not freed", c.Choice)
	}
	if offload.SweepSlotsInUseForTest() != 0 {
		t.Errorf("%d sweep slots still held after the ping", offload.SweepSlotsInUseForTest())
	}
}

// R1-1. The summary owns the ping even when it declines: the sweep does not ask, the ordinary ping goes
// out, and the owned-ping counter rises. The ping is never lost, and never turned into a sweep question.
func TestWhenTheSummaryDeclinesTheSweepStillDoesNotAskAndAPlainPingGoesOut(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(2))
	model := &fakeSummaryModel{err: errors.New("upstream refused")}
	kaCandidate(t, "sess-1", st, model)
	before := k.Stats().SweepSummaryOwnedPing

	recordOne(t, k, kaPolicy(), kaToolBody, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if model.calls.Load() != 1 || k.summarySubstituted.Load() != 0 {
		t.Errorf("summary calls %d, substituted %d, want 1 and 0 (it must have declined)",
			model.calls.Load(), k.summarySubstituted.Load())
	}
	if fs.n() != 1 {
		t.Errorf("ordinary pings = %d, want 1", fs.n())
	}
	if asker.calls.Load() != 0 || k.sweepSubstituted.Load() != 0 {
		t.Errorf("the sweep asked (%d asks, %d substituted) after the summary declined",
			asker.calls.Load(), k.sweepSubstituted.Load())
	}
	if got := k.Stats().SweepSummaryOwnedPing - before; got != 1 {
		t.Errorf("sweep_summary_owned_ping rose by %d, want 1", got)
	}
}

// ⭐ C5 (#404 point 15). After a cold apply, the next ping carries the FORWARDED body.
//
// The keeper records the bytes that went upstream, so when a cold request is forwarded with its drops
// applied, the entry it holds is the dropped form, and the ping that follows reads THAT prefix. The wasted
// ping of the issue's finding 6 read the conversation the sweep had just abandoned ($0.08). The test
// feeds the keeper two requests: one with the original output, then a cold one whose forwarded body is
// the dropped form. The ping body must be the second, byte for byte, and must not carry the abandoned
// output.
func TestC5AfterAColdApplyTheNextPingCarriesTheForwardedBody(t *testing.T) {
	k, fs, clock := testKeeper(t)
	const big = "ORIGINAL-OUTPUT-THE-SWEEP-DROPPED"
	before := `{"model":"aws/claude-sonnet-5","max_tokens":32000,"stream":true,` +
		`"system":[{"type":"text","text":"you are claude code","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":"fix it"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"` + big + `"}]},` +
		`{"role":"assistant","content":"done","cache_control":{"type":"ephemeral"}}]}`
	forwarded := `{"model":"aws/claude-sonnet-5","max_tokens":32000,"stream":true,` +
		`"system":[{"type":"text","text":"you are claude code","cache_control":{"type":"ephemeral"}}],` +
		`"messages":[{"role":"user","content":"fix it"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"[context-guru removed a spent tool output]\n<<cg:abc123>>"}]},` +
		`{"role":"assistant","content":"done","cache_control":{"type":"ephemeral"}}]}`
	pol := kaPolicy()
	pol.MinPrefixTokens = 0
	at := clock.now()
	rec(k, pol, sess1, at.Add(-time.Second), before, http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
	rec(k, pol, sess1, at, before, http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true)
	// The cold request: forwarded with the drops applied. The keeper is handed the forwarded bytes.
	at2 := at.Add(10 * time.Minute)
	clock.advance(10 * time.Minute)
	rec(k, pol, sess1, at2, forwarded, http.StatusOK, Usage{CacheWrite: 30000}, true)

	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if fs.n() != 1 {
		t.Fatalf("sent %d pings, want 1", fs.n())
	}
	fs.mu.Lock()
	sent := append([]byte(nil), fs.sent[0].Body...)
	fs.mu.Unlock()
	if strings.Contains(string(sent), big) {
		t.Fatal("the ping carries the output the sweep dropped: it re-read the prefix the cold request abandoned")
	}
	if !strings.Contains(string(sent), "<<cg:abc123>>") {
		t.Fatalf("the ping does not carry the forwarded (dropped) form:\n%s", sent)
	}
	// Byte for byte the forwarded messages: only max_tokens and stream differ, as for any ping.
	if got, want := gjson.GetBytes(sent, "messages").Raw, gjson.Get(forwarded, "messages").Raw; got != want {
		t.Errorf("ping messages differ from the forwarded body:\n got %s\nwant %s", got, want)
	}
}

// ⭐ M1 (keeper half, #404 point 9). The answer cost is booked ONCE, on the ping row the question
// replaced, and it is the OUTPUT (thinking included) plus the question's own fresh input: never the
// cache read, which the plain ping would have made anyway. An ordinary ping carries none.
func TestTheAnswerCostIsBookedOnceOnThePingRowTheQuestionReplaced(t *testing.T) {
	k, fd, clock := testKeeper(t)
	price := modelinfo.Price{Input: 3e-6, Output: 15e-6, CacheRead: 3e-7, CacheWrite: 3.75e-6}
	fd.setPrices(proxyPricer{fixedPrice{price}})
	sink := &reportSink{}
	st := store.NewMemory(store.Options{MaxEntries: 400})
	registerSweep(t, st, &sweepAsker{cacheRead: 48576}, "claude-sonnet-5", sweepConversation(3))
	recordBodyWithSink(k, sink, sess1, clock.now(), kaToolBody)
	// The registration is for "sess-1" with no thread: sess1's session id is the same.
	k.Sweep(clock.advance(281 * time.Second))
	waitSweepOutcome(t, k, fd)
	if k.sweepSubstituted.Load() != 1 {
		t.Fatalf("the question did not replace the ping (ordinary pings %d)", fd.n())
	}
	reps := sink.all()
	var onPing []components.KeepAliveReport
	for _, r := range reps {
		if r.Pings > 0 || r.SweepAnswerUSD > 0 {
			onPing = append(onPing, r)
		}
	}
	var withAnswer int
	var r components.KeepAliveReport
	for _, x := range onPing {
		if x.SweepAnswerUSD > 0 {
			withAnswer++
			r = x
		}
	}
	if withAnswer != 1 {
		t.Fatalf("%d ping rows carry the answer cost, want exactly 1 (reports: %+v)", withAnswer, onPing)
	}
	// sweepAsker's usage: Fresh 600, Output 300, CacheRead 48576.
	wantAnswer := 600*price.Input + 300*price.Output
	if math.Abs(r.SweepAnswerUSD-wantAnswer) > 1e-12 {
		t.Errorf("answer cost = %v, want output + fresh = %v (NOT including the cache read)", r.SweepAnswerUSD, wantAnswer)
	}
	// The row's own cost is the whole call: the read PLUS the answer. The answer is part of it.
	wantRow := wantAnswer + 48576*price.CacheRead
	if math.Abs(r.CostUSD-wantRow) > 1e-9 {
		t.Errorf("ping row cost = %v, want the read + the answer = %v", r.CostUSD, wantRow)
	}
	if r.SweepAnswerUSD >= r.CostUSD {
		t.Errorf("the answer (%v) is the whole row (%v): the read the ping pays anyway was lost", r.SweepAnswerUSD, r.CostUSD)
	}
}

// A plain ping, and a summary-substituted ping, carry NO sweep answer cost.
func TestAnOrdinaryPingCarriesNoSweepAnswerCost(t *testing.T) {
	k, fd, clock := testKeeper(t)
	fd.setPrices(proxyPricer{fixedPrice{modelinfo.Price{Input: 3e-6, Output: 15e-6, CacheRead: 3e-7, CacheWrite: 3.75e-6}}})
	sink := &reportSink{}
	recordWithSink(k, sink, sess1, clock.now())
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	for _, r := range sink.all() {
		if r.SweepAnswerUSD != 0 {
			t.Errorf("an ordinary ping carries a sweep answer cost of %v", r.SweepAnswerUSD)
		}
	}
}

// ⭐ #712 with the sweep (a). A ping the sweep's question replaced uses NO output-budget step, so the next
// plain ping on the thread is not identical to the last plain ping before it. The question is the "a
// substitute took it" case #712 names.
func TestAPingTheSweepQuestionReplacedUsesNoStep(t *testing.T) {
	k, fs, clock := testKeeper(t)
	pol := kaPolicy()
	pol.MaxPings = pingVary + 4
	pol.MinPrefixTokens = 0
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
	recordOne(t, k, pol, kaToolBody, clock.now())
	key := thread.Key("sess-1", "")
	k.mu.Lock()
	before, had := k.lastVary[sess1.id()]
	k.mu.Unlock()
	if had {
		t.Fatalf("fixture: a step already exists (%d)", before)
	}
	k.Sweep(clock.advance(281 * time.Second)) // the question takes the ping
	waitSweepOutcome(t, k, fs)
	if k.sweepSubstituted.Load() != 1 || fs.n() != 0 {
		t.Fatalf("the question did not replace the ping (substituted %d, plain %d)", k.sweepSubstituted.Load(), fs.n())
	}
	k.mu.Lock()
	_, used := k.lastVary[sess1.id()]
	k.mu.Unlock()
	if used {
		t.Fatal("the substituted ping used up an output-budget step")
	}
	// Two plain pings follow (the question is spent: asked once per idle period). They must differ.
	_ = key
	k.Sweep(clock.advance(281 * time.Second))
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 3)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.sent) < 2 {
		t.Fatalf("sent %d plain pings, want 2", len(fs.sent))
	}
	if bytes.Equal(fs.sent[0].Body, fs.sent[1].Body) {
		t.Error("two consecutive plain pings after a substituted one are byte-identical")
	}
}

// (b) A failed question is not a transport failure of a PING, so #710's give-back does not apply to it
// (and must not be set by it): the ordinary ping goes out in the same cycle, which is the retry. Whether
// the question may ask again follows #508's rule: a call that never left the process (no tokens billed)
// reopens the ask for the next ping, because it cost nothing; a call that billed anything stays asked,
// so a question that cost money cannot be paid for twice in one idle period.
func TestAFailedSweepQuestionFallsToAPlainPingAndAsksOnceWhenItBilled(t *testing.T) {
	for _, tc := range []struct {
		name      string
		billed    bool
		wantAsked int64
	}{{"errored before billing: may ask again", false, 2}, {"billed then failed to parse: asks once", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			k, _, clock := testKeeper(t)
			pol := kaPolicy()
			pol.MinPrefixTokens = 0
			st := store.NewMemory(store.Options{MaxEntries: 400})
			var asker components.PrefixAsker
			sa := &sweepAsker{cacheRead: 48576, err: errors.New("upstream 500")}
			asker = sa
			var ba *unparseableAsker
			if tc.billed {
				ba = &unparseableAsker{}
				asker = ba
			}
			registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))
			recordOne(t, k, pol, kaToolBody, clock.now())
			k.Sweep(clock.advance(281 * time.Second))
			waitPings(t, k, 1)
			k.Sweep(clock.advance(281 * time.Second))
			waitPings(t, k, 2)
			calls := sa.calls.Load()
			if ba != nil {
				calls = ba.calls.Load()
			}
			if calls != tc.wantAsked {
				t.Errorf("the question was asked %d times over two pings, want %d", calls, tc.wantAsked)
			}
			k.mu.Lock()
			retried := sess1Entry(k).retried
			k.mu.Unlock()
			if retried {
				t.Error("a failed QUESTION set the transport-retry flag: #710 retries a failed ping, not a question")
			}
		})
	}
}

// unparseableAsker bills tokens and returns text that is not a verdict.
type unparseableAsker struct{ calls atomic.Int64 }

func (a *unparseableAsker) Ask(context.Context, string, string) (string, components.PrefixUsage, error) {
	a.calls.Add(1)
	return "I cannot answer that.", components.PrefixUsage{CacheRead: 48576, Fresh: 600, Output: 300}, nil
}

func sess1Entry(k *Keeper) *kaEntry {
	for _, e := range k.live {
		return e
	}
	return &kaEntry{}
}

// #721: the keeper hands the sweep the cache_read of the real turn that made the entry.
func TestSweepWaitCauseCarriesTheTurnsRead(t *testing.T) {
	k, _, _ := testKeeper(t)
	e := &kaEntry{turnRead: 25512}
	got := k.sweepWaitCause(pingJob{e: e})
	if got.LastTurnRead != 25512 {
		t.Fatalf("LastTurnRead = %d, want 25512", got.LastTurnRead)
	}
}

// ⭐ THE CEILING PRICES EVERY QUESTION THE SWEEP WILL ASK (#132). A long list is asked in batches, and each
// batch reads the prefix again and pays its own answer. The ceiling used to price ONE answer, so a 48-candidate
// sweep spent about 4x the per-ping $ cap the operator approved.
//
// Price: prefix 20,000 x 3.8e-7 + 4,000 x 19e-6 = $0.0836 per question. 48 candidates plan 4 questions
// ($0.3344). A ceiling of $0.10 admits 1, $0.20 admits 2, $0.40 admits all 4.
func TestTheSweepCeilingPricesEveryBatchAndLowersTheCount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ceiling    float64
		wantAsks   int64
		wantLowers int64
		wantRefuse int64
	}{
		{"a ceiling that admits one answer asks ONE batch, never four", 0.10, 1, 1, 0},
		{"a ceiling that admits two asks two", 0.20, 2, 1, 0},
		{"a ceiling that admits all four asks four, unlowered", 0.40, 4, 0, 0},
		{"a ceiling below one answer sends the ordinary ping", 0.02, 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offload.ResetSweepBatchForTest()
			k, fs, clock := testKeeper(t)
			fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
			st := store.NewMemory(store.Options{MaxEntries: 400})
			asker := &sweepAsker{cacheRead: 20000}
			registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(48))

			pol := kaPolicy()
			pol.MaxUSDPerPing = tc.ceiling
			at := clock.now()
			for _, d := range []time.Duration{-time.Second, 0} {
				rec(k, pol, sess1, at.Add(d), kaToolBody, http.StatusOK, Usage{CacheRead: 20000}, true)
			}
			k.Sweep(clock.advance(281 * time.Second))
			waitPings(t, k, 1)
			if got := asker.calls.Load(); got != tc.wantAsks {
				t.Fatalf("the sweep asked %d questions, want %d (a ceiling of $%.2f)", got, tc.wantAsks, tc.ceiling)
			}
			if got := k.sweepBatchesLowered.Load(); got != tc.wantLowers {
				t.Errorf("sweep_batches_lowered = %d, want %d", got, tc.wantLowers)
			}
			if got := k.sweepOverBudget.Load(); got != tc.wantRefuse {
				t.Errorf("sweep_over_budget = %d, want %d", got, tc.wantRefuse)
			}
			if tc.wantAsks == 0 && fs.n() != 1 {
				t.Errorf("ordinary pings %d, want 1 when not even one answer fits", fs.n())
			}
			// And the candidates the ceiling left out are COUNTED, not silently lost.
			if lowered := tc.wantAsks > 0 && tc.wantAsks < 4; lowered {
				if offload.SweepBatchCounters().OverCap != int64(48-12*int(tc.wantAsks)) {
					t.Errorf("over-cap = %d, want %d candidates left unasked", offload.SweepBatchCounters().OverCap, 48-12*int(tc.wantAsks))
				}
			}
		})
	}
}

// The projected cost is n x one question, and affordableSweepBatches never exceeds the plan.
func TestAffordableSweepBatchesIsTheLargestCountTheCeilingAdmits(t *testing.T) {
	k, _, _ := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	one := k.projectedSweepBatchesUSD("claude-sonnet-5", "", 20000, 1)
	if one <= 0 {
		t.Fatal("fixture: no price")
	}
	if got := k.projectedSweepBatchesUSD("claude-sonnet-5", "", 20000, 4); math.Abs(got-4*one) > 1e-12 {
		t.Fatalf("4 questions project %.6f, want 4 x %.6f", got, one)
	}
	for _, tc := range []struct {
		ceiling float64
		planned int
		want    int
	}{{0.5 * one, 4, 0}, {one, 4, 1}, {2.5 * one, 4, 2}, {4 * one, 4, 4}, {100, 4, 4}, {100, 1, 1}, {100, 0, 1}} {
		if got := k.affordableSweepBatches("claude-sonnet-5", "", 20000, tc.planned, tc.ceiling, 0); got != tc.want {
			t.Errorf("ceiling %.4f planned %d: %d batches, want %d", tc.ceiling, tc.planned, got, tc.want)
		}
	}
}

// An unpriced model projects nothing and keeps the plan: there is nothing to compare, so the sweep is not
// refused for a price nobody knows (the old behaviour for one question).
func TestAnUnpricedModelKeepsThePlannedSweepBatches(t *testing.T) {
	k, _, _ := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{noPrice{}})
	if got := k.projectedSweepBatchesUSD("unpriced-model", "", 20000, 4); got != 0 {
		t.Fatalf("an unpriced model projected %.6f, want 0", got)
	}
	if got := k.affordableSweepBatches("unpriced-model", "", 20000, 4, 0.0001, 0); got != 4 {
		t.Errorf("an unpriced model was lowered to %d batches, want the planned 4", got)
	}
}

type noPrice struct{}

func (noPrice) Price(context.Context, string) (modelinfo.Price, bool) {
	return modelinfo.Price{}, false
}

// The batch fields of Stats() come from ONE snapshot of the ledger, and the new counters are published.
func TestStatsPublishesTheBatchCountersFromOneSnapshot(t *testing.T) {
	offload.ResetSweepBatchForTest()
	k, _, clock := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 20000}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(48))
	pol := kaPolicy()
	pol.MaxUSDPerPing = 0.20 // admits 2 of the 4 planned
	at := clock.now()
	for _, d := range []time.Duration{-time.Second, 0} {
		rec(k, pol, sess1, at.Add(d), kaToolBody, http.StatusOK, Usage{CacheRead: 20000}, true)
	}
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	s := k.Stats()
	want := offload.SweepBatchCounters()
	if s.SweepAskBatches != want.Batches || s.SweepAskBatches != 2 {
		t.Errorf("sweep_ask_batches = %d (ledger %d), want 2", s.SweepAskBatches, want.Batches)
	}
	if s.SweepBatchOverCap != 24 || s.SweepBatchesLowered != 1 {
		t.Errorf("over-cap %d, lowered %d, want 24 and 1", s.SweepBatchOverCap, s.SweepBatchesLowered)
	}
	if s.SweepBatchSkipped != 0 || s.SweepBatchFailed != 0 {
		t.Errorf("skipped %d failed %d, want 0 and 0", s.SweepBatchSkipped, s.SweepBatchFailed)
	}
	// A skipped batch (the sweep's deadline passed) is published too.
	offload.NoteSweepBatchSkippedForTest(3)
	if got := k.Stats().SweepBatchSkipped; got != 3 {
		t.Errorf("sweep_batch_skipped = %d, want the 3 the ledger holds", got)
	}
}

// R2. "No ceiling" must not refuse every sweep. Policy.Ceiling() returns +Inf for a negative MaxUSDPerPing;
// int(+Inf / cost) is MinInt64 on gc, which a clamp turned into zero batches.
func TestAnInfiniteCeilingAdmitsEveryPlannedBatch(t *testing.T) {
	k, _, _ := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	for _, planned := range []int{1, 2, 4, 8} {
		if got := k.affordableSweepBatches("claude-sonnet-5", "", 20000, planned, math.Inf(1), 0); got != planned {
			t.Errorf("a ceiling of +Inf admits %d of %d planned batches, want all of them", got, planned)
		}
	}
	// The policy that asks for it, end to end.
	pol := Policy{MaxUSDPerPing: -1}
	if !math.IsInf(pol.Ceiling(), 1) {
		t.Fatalf("fixture: Policy{-1}.Ceiling() = %v, want +Inf", pol.Ceiling())
	}
	if got := k.affordableSweepBatches("claude-sonnet-5", "", 20000, 4, pol.Ceiling(), 0); got != 4 {
		t.Errorf("the no-cap policy admits %d of 4 batches", got)
	}
}

// A ceiling of zero or less keeps the meaning the old check had: every positive cost exceeds it, so nothing
// is admitted. Policy.Ceiling() never returns one (zero resolves to the default), so this guards a direct caller.
func TestAZeroOrNegativeOrNaNCeilingAdmitsNothing(t *testing.T) {
	k, _, _ := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	for _, ceiling := range []float64{0, -1, math.Inf(-1), math.NaN()} {
		if got := k.affordableSweepBatches("claude-sonnet-5", "", 20000, 4, ceiling, 0); got != 0 {
			t.Errorf("a ceiling of %v admits %d batches, want 0", ceiling, got)
		}
	}
	if (Policy{}).Ceiling() != DefaultMaxUSDPerPing {
		t.Errorf("a zero MaxUSDPerPing resolves to %v, want the default %v", (Policy{}).Ceiling(), DefaultMaxUSDPerPing)
	}
}

// panicFirstEmitter panics on its first KeepAlivePing call, modeling a bug inside the ping-row
// emission path itself (Keeper.recordSubstitutePing's own call to it) -- AFTER a sweep question
// already spent real usage (#1590).
type panicFirstEmitter struct {
	calls atomic.Int64
}

func (*panicFirstEmitter) Component(components.Report) {}
func (*panicFirstEmitter) Run(components.RunReport)    {}
func (e *panicFirstEmitter) KeepAlivePing(components.KeepAliveReport) {
	if e.calls.Add(1) == 1 {
		panic("boom in KeepAlivePing")
	}
}

// recordWithEmitter is recordBodyWithSink for an arbitrary components.Emitter (not just a
// reportSink), so a test can hand the keeper one that panics.
func recordWithEmitter(k *Keeper, emitter components.Emitter, key Key, at time.Time, body string) {
	for _, d := range []time.Duration{-time.Second, 0} {
		k.Record(Record{Key: key, StartedAt: at.Add(d), Body: []byte(body), Provider: bschemas.Anthropic,
			Route: "/v1/messages", Status: http.StatusOK, Usage: Usage{CacheRead: 48576, CacheWrite: 1200},
			UsageOK: true, Policy: kaPolicy(), Header: kaHeader(), Emitter: emitter, Hold: fakeOf(k).hold(key)})
	}
}

// #1590. A sweep question that already spent real usage (the dispatch succeeded and touched the
// cache) must not lose that usage silently when something panics afterwards, before the keeper's
// own booking of it completes. The outer recover in askSweep still falls back to an ordinary ping --
// that part already worked -- but a host that meters its own dispatcher skipped booking this call
// itself (WithBilledElsewhere), counting on the library to book it instead. When a host registers a
// BilledElsewhereCallback on the ctx it hands the library, that callback must fire exactly once, with
// the usage the dispatch actually returned, so the host can book the call itself.
func TestASweepQuestionPanicAfterDispatchReportsUnbookedUsageToTheHostCallback(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}

	var calls atomic.Int64
	var got []components.PrefixUsage
	var mu sync.Mutex
	ctx := components.WithBilledElsewhereCallback(context.Background(),
		func(_ context.Context, usage components.PrefixUsage) {
			calls.Add(1)
			mu.Lock()
			got = append(got, usage)
			mu.Unlock()
		})
	if err := offload.RegisterSweepPingWithCtxForTest(ctx, "sess-1", "", st, asker, "claude-sonnet-5",
		sweepConversation(3), "min_tokens: 2000\n"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { offload.ClearKeepAliveCandidate(thread.Key("sess-1", "")) })

	emitter := &panicFirstEmitter{}
	recordWithEmitter(k, emitter, sess1, clock.now(), kaToolBody)
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)

	if fs.n() != 1 {
		t.Fatalf("sent %d ordinary pings after the panic, want 1: the outer recover must still fall back", fs.n())
	}
	if k.sweepSubstituted.Load() != 0 {
		t.Error("a ping whose own booking panicked was still counted as a substituted ping")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the host callback fired %d times, want exactly 1", n)
	}
	// sweepAsker's usage: Fresh 600, Output 300, CacheRead 48576 (see
	// TestTheAnswerCostIsBookedOnceOnThePingRowTheQuestionReplaced).
	want := components.PrefixUsage{CacheRead: 48576, Fresh: 600, Output: 300}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("reported usage = %+v, want exactly one report of %+v", got, want)
	}
}

// The same panic, with no BilledElsewhereCallback registered on ctx: ReportBilledElsewhereUnbooked is
// then a no-op, and nothing else breaks -- the ordinary ping still goes out.
func TestASweepQuestionPanicAfterDispatchWithNoCallbackIsANoOp(t *testing.T) {
	k, fs, clock := testKeeper(t)
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 48576}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(3))

	emitter := &panicFirstEmitter{}
	recordWithEmitter(k, emitter, sess1, clock.now(), kaToolBody)
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)

	if fs.n() != 1 {
		t.Fatalf("sent %d ordinary pings after the panic, want 1", fs.n())
	}
	if k.sweepSubstituted.Load() != 0 {
		t.Error("a ping whose own booking panicked was still counted as a substituted ping")
	}
}

// End to end: a no-cap policy asks every planned batch.
func TestANoCapPolicyAsksEveryBatchEndToEnd(t *testing.T) {
	offload.ResetSweepBatchForTest()
	k, _, clock := testKeeper(t)
	fakeOf(k).setPrices(proxyPricer{fixedPrice{modelinfo.Price{CacheRead: 3.8e-7, Output: 19e-6}}})
	st := store.NewMemory(store.Options{MaxEntries: 400})
	asker := &sweepAsker{cacheRead: 20000}
	registerSweep(t, st, asker, "claude-sonnet-5", sweepConversation(48))
	pol := kaPolicy()
	pol.MaxUSDPerPing = -1 // no cap
	at := clock.now()
	for _, d := range []time.Duration{-time.Second, 0} {
		rec(k, pol, sess1, at.Add(d), kaToolBody, http.StatusOK, Usage{CacheRead: 20000}, true)
	}
	k.Sweep(clock.advance(281 * time.Second))
	waitPings(t, k, 1)
	if got := asker.calls.Load(); got != 4 {
		t.Fatalf("a no-cap policy asked %d questions, want all 4 planned", got)
	}
	if k.sweepOverBudget.Load() != 0 || k.sweepBatchesLowered.Load() != 0 {
		t.Errorf("over-budget %d lowered %d, want 0 and 0", k.sweepOverBudget.Load(), k.sweepBatchesLowered.Load())
	}
}
