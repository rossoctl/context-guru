package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rossoctl/accountant"
)

// replayDigests runs one fixed request set through the tracker and returns a digest of each booked Result.
// The set has two threads, a replayed change, a client edit that ends a change, a change on a second thread,
// and a save and restore between the two halves (a restart). The digests were taken on the tracker before it
// moved into accrec, so a move that changes a booked figure changes a digest.
func replayDigests(t *testing.T, dir string) []string {
	t.Helper()
	big, nBig := msg("user", strings.Repeat("tool result ", 400))
	small, nSmall := msg("user", "[masked]")
	m0, _ := msg("user", "first")
	m2, _ := msg("assistant", "answer")
	next := mustMsg("user", "next")
	m0b, _ := msg("user", "first, edited")
	main, side := accountant.Thread{ID: "main"}, accountant.Thread{ID: "side"}
	type step struct {
		th          accountant.Thread
		client, fwd []byte
		u           Usage
		ops         []accountant.Operation
	}
	op := rewriteOp("cg:mask:a1", 1, nBig, nSmall)
	steps := []step{
		{main, body(m0, big, m2), body(m0, small, m2), Usage{FreshInput: 10, CacheWrite: 300}, []accountant.Operation{op}},
		{main, body(m0, big, m2, next), body(m0, small, m2, next), Usage{FreshInput: 10, CacheRead: 300, CacheWrite: 20}, []accountant.Operation{op}},
		{side, body(m0, big, m2), body(m0, small, m2), Usage{FreshInput: 10, CacheWrite: 300}, []accountant.Operation{rewriteOp("cg:mask:b1", 1, nBig, nSmall)}},
		{main, body(m0b, big, m2), body(m0b, big, m2), Usage{FreshInput: 400, CacheWrite: 100}, nil},
		{main, body(m0b, big, m2), body(m0b, small, m2), Usage{FreshInput: 10, CacheRead: 100, CacheWrite: 20}, []accountant.Operation{op}},
		{side, body(m0, big, m2, next), body(m0, small, m2, next), Usage{FreshInput: 10, CacheRead: 300, CacheWrite: 20, CacheWrite1h: 20}, nil},
	}
	var out []string
	s := newSavingsTracker()
	path := filepath.Join(dir, "state.json")
	for i, st := range steps {
		if i == 3 { // a restart: the state goes to the file and a new tracker reads it back
			if err := s.save(path); err != nil {
				t.Fatal(err)
			}
			s = newSavingsTracker()
			if !s.restore(path, time.Now()) {
				t.Fatal("state not restored")
			}
		}
		meta := accountant.RequestMeta{RequestID: fmt.Sprint("r", i), Session: "s", At: time.Unix(int64(1000+i*10), 0),
			Billing: accountant.Billing{Mode: accountant.BillingAPI}}
		r := s.begin(meta, st.client)
		s.end(r, st.th, st.fwd, st.ops, accFacts)
		res := s.compute(r, st.u)
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%x", sha256.Sum256(raw))[:16])
	}
	return out
}

// The booked figures of a fixed request set do not change when the tracker moves.
func TestReplayBooksTheSameFigures(t *testing.T) {
	got := strings.Join(replayDigests(t, t.TempDir()), " ")
	t.Log("digests:", got)
	// Accountant v0.10.0 (#121) adds the field Check.Claims to the marshaled Result. Cases 0, 1, 2 and 5 carry a
	// ratio_range check, so their digests changed. No booked figure changed.
	// Accountant v0.11.0 (#126) adds Result.MessageTokens and PricedOp.SavedMessages and CausedMessages, so all six
	// digests changed again. With those three fields cut out, the digests are the same as at v0.10.0, so no booked
	// figure changed.
	// Accountant #153 (rule R58, design 6.9) adds the field Result.BaselineCompaction, which is null here: the
	// request set names no model, so no default window applies. All six digests changed again. With that one
	// field cut out, the marshaled Results are the same as before, so no booked figure changed.
	// Accountant v0.17.0 (#145, the cachesplit removal) raises RulesVersion from 1 to 2, and Result.Version carries it.
	// All six digests changed again. Each case was dumped as JSON before and after the bump and compared field by
	// field: the only difference in all six is Version, 1 to 2. Every token count, every PricedOp and every
	// cache effect is the same, so no booked figure changed. No case here carries a cg:cachesplit: op.
	// Accountant v0.18.0 (#177, the pricer request-context change) does not touch RulesVersion or any field this
	// test marshals: PriceAt's new RequestContext argument has no effect when a host passes no Endpoint, which is
	// every case here. The digests are unchanged from v0.17.0.
	// Accountant v0.22.0 (Option B, #200) raises RulesVersion from 2 to 3. All six digests changed again. With
	// Result.Version set back from 3 to 2 in the marshaled bytes, the six digests are the same as at v0.21.0 (checked
	// on this request set), so the only difference is Version and no booked figure changed.
	// Accountant v0.33.0 (#261, cg.summary.refresh to the ping) does not touch RulesVersion or any field this
	// test marshals: the request set here has no keep-alive ping. The digests are unchanged from v0.22.0.
	// Accountant v0.34.0 (#264, the R58 cut-break fix) raises RulesVersion from 3 to 4. All six digests changed
	// again. With Result.Version set back from 4 to 3 in the marshaled bytes, the six digests are the same as
	// before (checked on this request set, dumped field by field), so the only difference is Version: this
	// request set names no model and reaches no R58 baseline cut, so #264's fix has no figure to change here.
	// No booked figure changed.
	const want = "6e11077f81a74114 d5c077c596eb85cf c6c023db6def1e4e 0f92525fdc24b18d ab37f740e137f62e 749a269d42bbb2a8"
	if got != want {
		t.Fatalf("booked figures changed:\n got  %s\n want %s", got, want)
	}
}
