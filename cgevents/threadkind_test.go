package cgevents_test

import (
	"testing"

	"github.com/rossoctl/accountant/events"
	"github.com/rossoctl/context-guru/cgevents"
	"github.com/rossoctl/context-guru/thread"
	"go.opentelemetry.io/otel/log/noop"
)

// TestThreadKind checks cgevents.ThreadKind's 3-way split against the id shapes thread.Resolve
// actually produces (thread.Primary, thread.AgentThread, and a prefix id), plus the two inputs
// that must agree (the raw "" and the host's own "main"-translated form), and the unrecognized
// shape a host outside this engine's own id space (Cortex's bare subagent id, context-guru#1916's
// research comment) would hit if it mistakenly called this function.
func TestThreadKind(t *testing.T) {
	cases := []struct {
		name string
		id   string
		want string
	}{
		{"primary id", thread.Primary, cgevents.ThreadKindMain},
		{"host-translated main", "main", cgevents.ThreadKindMain},
		{"agent header thread", thread.AgentThread("agent-42"), cgevents.ThreadKindAgent},
		{"prefix thread", "p:aabbccddeeff", cgevents.ThreadKindPrefix},
		{"unrecognized shape", "agent-42", ""}, // Cortex's own bare subagent id, no "a:" prefix
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cgevents.ThreadKind(c.id); got != c.want {
				t.Errorf("ThreadKind(%q) = %q, want %q", c.id, got, c.want)
			}
		})
	}
}

// TestThreadKindValuesIsThe3Kinds checks ThreadKindValues() holds exactly the 3 values ThreadKind
// can return for a recognized id, in the order ThreadKindExtra declares its Enum -- so a drift
// between the two (a 4th value added to one but not the other) fails here, not in production.
func TestThreadKindValuesIsThe3Kinds(t *testing.T) {
	want := []string{cgevents.ThreadKindMain, cgevents.ThreadKindAgent, cgevents.ThreadKindPrefix}
	got := cgevents.ThreadKindValues()
	if len(got) != len(want) {
		t.Fatalf("ThreadKindValues() = %v, want %v", got, want)
	}
	for i, v := range want {
		if got[i] != v {
			t.Errorf("ThreadKindValues()[%d] = %q, want %q", i, got[i], v)
		}
	}
}

// TestThreadKindValuesReturnsACopy checks a caller cannot mutate this engine's own enum list by
// changing the slice ThreadKindValues() returns.
func TestThreadKindValuesReturnsACopy(t *testing.T) {
	got := cgevents.ThreadKindValues()
	got[0] = "mutated"
	again := cgevents.ThreadKindValues()
	if again[0] != cgevents.ThreadKindMain {
		t.Fatalf("ThreadKindValues()[0] = %q after a caller mutated an earlier copy, want %q", again[0], cgevents.ThreadKindMain)
	}
}

// TestThreadKindExtraDeclares checks ThreadKindExtra builds a usable events.Option: a real
// Emitter accepts it with no error, under ExtraThreadKind's own key and shape -- the same way
// proxyapp/eventsexport.Start declares it. WithExtra validates the key and the Enum's values
// eagerly, so a typo in ExtraThreadKind or in ThreadKindValues fails New itself, not a later Call.
func TestThreadKindExtraDeclares(t *testing.T) {
	hasher, err := events.NewHasher([]byte("01234567890123456789012345678901"), "k1")
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	producer, err := events.NewProducer("11111111222233334444555566667777", "context-guru", "1.0.0")
	if err != nil {
		t.Fatalf("NewProducer: %v", err)
	}
	em, err := events.New(noop.NewLoggerProvider().Logger("test"), hasher, producer, cgevents.ThreadKindExtra())
	if err != nil {
		t.Fatalf("New with ThreadKindExtra(): %v", err)
	}
	em.Close()
}
