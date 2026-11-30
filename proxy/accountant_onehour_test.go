package proxy

import (
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/thread"
)

// Since v0.7.12 the proxy never sets Provider.ReadSetsTTL. A 5-minute to 1-hour read keeps the entry on Haiku
// 5.5 but not on Opus 5.5 (direct to the gateway, 2026-11-30), and the keeper sends no 1-hour ping.

const ohPrefix = 100_000

func ohBody(turns int) []byte {
	// 4 bytes a token: the first message is the 100,000-token prefix.
	msgs := `[{"role":"user","content":"` + strings.Repeat("x", ohPrefix*4) + `","cache_control":{"type":"ephemeral"}}`
	for i := 1; i < turns; i++ {
		msgs += `,{"role":"assistant","content":"ok"},{"role":"user","content":"more","cache_control":{"type":"ephemeral"}}`
	}
	return []byte(`{"model":"m","system":[{"type":"text","text":"sys"}],"messages":` + msgs + `]}`)
}

// pingFromReport carries the TTL of a 1-hour ping, and leaves a plain ping at 0 (not known).
func TestPingFromReportCarriesTheOneHourTTL(t *testing.T) {
	r := okReport()
	if got := pingFromReport(r).TTL; got != 0 {
		t.Errorf("a plain ping carries TTL %v, want 0", got)
	}
	r.OneHour = true
	if got := pingFromReport(r).TTL; got != time.Hour {
		t.Errorf("a 1-hour ping carries TTL %v, want 1h", got)
	}
}

// A request after a 1-hour ping report still books no rescue and sets no ReadSetsTTL: the proxy does not
// claim that a read sets the TTL, on any route or model. (The ping report with OneHour stays readable for a
// host that still sends one.)
func TestTheProxyNeverSetsReadSetsTTL(t *testing.T) {
	for _, oneHour := range []bool{false, true} {
		pings := NewPingStore()
		if oneHour {
			r := okReport()
			r.Session, r.Thread, r.OneHour, r.Model = "s", "", true, "m"
			if _, ok := PingSavings(r, pings); !ok {
				t.Fatal("ping not stored")
			}
		}
		c := &capture{savings: newSavingsTracker(), pings: pings, provider: string(bschemas.Anthropic), route: "/v1/messages"}
		c.accBegin(accountant.RequestMeta{RequestID: "r", Session: "s", Model: "m", At: time.Unix(1_700_000_000, 0)}, ohBody(1))
		c.accEnd(thread.Result{}, ohBody(1), nil)
		c.accWait()
		if c.accFacts.Provider.ReadSetsTTL {
			t.Errorf("a 1-hour ping in the store = %v: ReadSetsTTL was set", oneHour)
		}
	}
}

// prefixRewritten is true after the agent's own compaction or when the thread forks another one, and
// nowhere else. Nil-safe.
func TestCapturePrefixRewritten(t *testing.T) {
	var nilC *capture
	if nilC.prefixRewritten() {
		t.Error("a nil capture reports a rewritten prefix")
	}
	if (&capture{}).prefixRewritten() {
		t.Error("a plain request reports a rewritten prefix")
	}
	if !(&capture{compKnown: true, compVerdict: "unknown"}).prefixRewritten() {
		t.Error("a request after a client compaction does not report it")
	}
	if !(&capture{hasInherit: true}).prefixRewritten() {
		t.Error("a forked thread does not report it")
	}
	if (&capture{compKnown: false, compVerdict: "unknown"}).prefixRewritten() {
		t.Error("an unjudged request reports a compaction")
	}
}
