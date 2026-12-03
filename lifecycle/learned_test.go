package lifecycle

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/store"
)

func claudeClientV(version string) agent.Client {
	h := http.Header{}
	h.Set("User-Agent", "claude-cli/"+version+" (external, cli)")
	return agent.Identify(h)
}

// learnCompactions feeds n compactions at the given billed input through Finish, as the proxy does.
func learnCompactions(t *testing.T, st store.Store, cl agent.Client, model string, billed ...int) {
	t.Helper()
	key := compactionpoint.LearnKeyFor(cl, model, "anthropic:messages")
	for i, b := range billed {
		session := "s" + strconv.Itoa(i)
		apply.RecordBilledInput(st, session, int64(b))
		Finish(Fin{Store: st, Session: session, ThreadID: "main", Forwarded: true, Compaction: true, Learn: key})
	}
}

func TestFinishLearnsFromTheTurnBeforeACompaction(t *testing.T) {
	st := store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	learnCompactions(t, st, cl, "claude-opus-5", 367_000, 366_500, 367_500)
	src := CompactionSource{LearnStore: st, Route: "anthropic:messages"}
	p := src.For(context.Background(), cl, "claude-opus-5", 1_000_000)
	if p.Source != compactionpoint.Learned || p.Abs != 367_000 {
		t.Fatalf("got %+v", p)
	}
	// Another route and another version read nothing.
	if q := (CompactionSource{LearnStore: st, Route: "bedrock:messages"}).For(context.Background(), cl, "claude-opus-5", 1_000_000); q.Source == compactionpoint.Learned {
		t.Error("another route must not use it")
	}
	if q := src.For(context.Background(), claudeClientV("2.2.0"), "claude-opus-5", 1_000_000); q.Source == compactionpoint.Learned {
		t.Error("another client version must not use it")
	}
}

func TestFinishDoesNotLearnFromAnOrdinaryTurnOrAFailedForward(t *testing.T) {
	st := store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	key := compactionpoint.LearnKeyFor(cl, "claude-opus-5", "anthropic:messages")
	for i := 0; i < 5; i++ {
		s := "s" + strconv.Itoa(i)
		apply.RecordBilledInput(st, s, 367_000)
		Finish(Fin{Store: st, Session: s, Forwarded: true, Compaction: false, Learn: key})
		Finish(Fin{Store: st, Session: s, Forwarded: false, Compaction: true, Learn: key})
	}
	src := CompactionSource{LearnStore: st, Route: "anthropic:messages"}
	if p := src.For(context.Background(), cl, "claude-opus-5", 1_000_000); p.Source == compactionpoint.Learned {
		t.Fatalf("learned from nothing: %+v", p)
	}
}

func TestLearnedValuesAreNotSharedAcrossTenants(t *testing.T) {
	a, b := store.NewMemory(store.Options{}), store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	learnCompactions(t, a, cl, "claude-opus-5", 367_000, 367_000, 367_000)
	hosted := func(st store.Store) compactionpoint.Point {
		return CompactionSource{LearnStore: st, Route: "anthropic:messages"}.For(context.Background(), cl, "claude-opus-5", 1_000_000)
	}
	if p := hosted(a); p.Source != compactionpoint.Learned {
		t.Errorf("tenant a: %+v", p)
	}
	if p := hosted(b); p.Source == compactionpoint.Learned {
		t.Errorf("tenant b must learn nothing: %+v", p)
	}
}

func TestTheSettingWinsOverALearnedValueAndTheDisagreementIsCounted(t *testing.T) {
	st := store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	learnCompactions(t, st, cl, "claude-opus-5", 367_000, 367_000, 367_000)
	src := CompactionSource{
		UserSettings: true, LearnStore: st, Route: "anthropic:messages",
		Settings: compactionpoint.Settings{Claude: compactionpoint.ClaudeCode{EnvWindow: "1000000"}},
	}
	before := compactionpoint.LearnedDisagreements()
	p := src.For(context.Background(), cl, "claude-opus-5", 1_000_000)
	if p.Source != compactionpoint.Configured {
		t.Fatalf("the setting must win: %+v", p)
	}
	if compactionpoint.LearnedDisagreements() != before+1 {
		t.Error("the disagreement must be counted")
	}
}

func TestNoSettingUsesLearnedBeforeTheOperatorTable(t *testing.T) {
	st := store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	learnCompactions(t, st, cl, "claude-opus-5", 367_000, 367_000, 367_000)
	src := CompactionSource{UserSettings: true, LearnStore: st, Route: "anthropic:messages"}
	if p := src.For(context.Background(), cl, "claude-opus-5", 1_000_000); p.Source != compactionpoint.Learned {
		t.Errorf("got %+v", p)
	}
}

func TestLearnerClockIsInjected(t *testing.T) {
	st := store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	learnCompactions(t, st, cl, "claude-opus-5", 367_000, 367_000, 367_000)
	late := compactionpoint.Learner{Now: func() time.Time { return time.Now().Add(compactionpoint.LearnedTTL + time.Hour) }}
	src := CompactionSource{LearnStore: st, Route: "anthropic:messages", Learner: late}
	if p := src.For(context.Background(), cl, "claude-opus-5", 1_000_000); p.Source == compactionpoint.Learned {
		t.Errorf("a record over 7 days old must not count: %+v", p)
	}
}

// A learned point beats the 400k assumption for a native-1M Claude model, and the raise rule (which only
// moves a ClaudeAssumed point) leaves a learned point alone, also for a session far above it (#1629).
func TestLearnedBeatsTheAssumptionAndTheRaiseRuleLeavesItAlone(t *testing.T) {
	st := store.NewMemory(store.Options{})
	cl := claudeClientV("2.1.334")
	src := CompactionSource{LearnStore: st, Route: "anthropic:messages"} // hosted shape: assumption on, no files
	before := src.For(context.Background(), cl, "claude-opus-5", 1_000_000)
	if before.Source != compactionpoint.ClaudeAssumed {
		t.Fatalf("nothing learned: the assumption applies, got %+v", before)
	}
	learnCompactions(t, st, cl, "claude-opus-5", 500_000, 501_000, 499_000)
	p := src.For(context.Background(), cl, "claude-opus-5", 1_000_000)
	if p.Source != compactionpoint.Learned || p.Abs != 500_000 {
		t.Fatalf("a learned point must beat the assumption: %+v", p)
	}
	got, raised := compactionpoint.RaiseIfProvenWrong(p, "claude-opus-5", 1_000_000, "learned-raise-test", 900_000)
	if raised || got != p {
		t.Errorf("the raise rule must not move a learned point: %+v raised=%v", got, raised)
	}
	// The assumed point of the same session still raises: the rule is intact for its own source.
	if _, raised := compactionpoint.RaiseIfProvenWrong(before, "claude-opus-5", 1_000_000, "learned-raise-test-2", 900_000); !raised {
		t.Error("the assumed point must still be raised")
	}
}
