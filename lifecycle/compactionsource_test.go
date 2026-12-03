package lifecycle

import (
	"context"
	"net/http"
	"testing"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

type statedCP map[string]int

func (statedCP) Window(context.Context, string) (int, bool) { return 0, false }

// CompactionPoint answers only for a context that carries the mark, so a lost context fails the test.
func (s statedCP) CompactionPoint(ctx context.Context, m string) (int, bool) {
	if ctx.Value(ctxKey{}) == nil {
		return 0, false
	}
	n, ok := s[m]
	return n, ok
}

// legacyPoint is the code that lived in proxy.(*Handler).compactionPointFor before it moved here,
// kept as the reference the library must match.
func legacyPoint(ctx context.Context, local bool, set compactionpoint.Settings, bobWin func(string) int, op modelinfo.Resolver,
	cl agent.Client, model string, window int) compactionpoint.Point {
	if local {
		if p, ok := set.Pick(legacyClient(cl), model, window, bobWin); ok {
			return p
		}
	}
	stated := 0
	if n, found := modelinfo.OperatorCompactionPoint(op, ctx, model); found {
		stated = n
	}
	// New in #1629: a hosted host assumes Claude Code's default cap when nothing is stated.
	if !local && stated == 0 {
		if p, ok := compactionpoint.AssumeHosted(legacyClient(cl), model, window); ok {
			return p
		}
	}
	return compactionpoint.Resolve(model, stated, window)
}

func legacyClient(cl agent.Client) compactionpoint.Client {
	switch cl.Name {
	case agent.ClientClaude:
		return compactionpoint.ClientClaude
	case agent.ClientBob:
		return compactionpoint.ClientBob
	case agent.ClientCodex:
		return compactionpoint.ClientCodex
	}
	return compactionpoint.ClientNone
}

func TestCompactionSourceMatchesTheOldProxyCode(t *testing.T) {
	set := compactionpoint.Settings{
		Claude: compactionpoint.ClaudeCode{EnvWindow: "200k"},
		Bob:    compactionpoint.Bob{Read: true},
		Codex:  compactionpoint.Codex{Limit: "150000"},
	}
	bobWin := func(m string) int {
		if m == "claude-opus-5" {
			return 400_000
		}
		return 0
	}
	ops := map[string]modelinfo.Resolver{"none": nil, "operator": statedCP{"claude-opus-5": 123_000}}
	clients := map[string]string{
		"claude code": "claude-cli/2.1.319 (external, cli)",
		"codex":       "codex_cli_rs/0.160.0",
		"bob":         "bobshell/1.0.3",
		"no client":   "",
		"other":       "curl/8",
	}
	ctx := context.WithValue(context.Background(), ctxKey{}, true)
	for cname, ua := range clients {
		for oname, op := range ops {
			for _, local := range []bool{true, false} {
				for _, model := range []string{"claude-opus-5", "other"} {
					for _, window := range []int{0, 272_000, 1_000_000} {
						h := http.Header{}
						if ua != "" {
							h.Set("User-Agent", ua)
						}
						cl := agent.Identify(h)
						want := legacyPoint(ctx, local, set, bobWin, op, cl, model, window)
						got := CompactionSource{UserSettings: local, Settings: set, BobWindow: bobWin, Operator: op}.
							For(ctx, cl, model, window)
						if got != want {
							t.Errorf("%s/%s local=%v model=%s window=%d: got %+v, want %+v", cname, oname, local, model, window, got, want)
						}
					}
				}
			}
		}
	}
}

// One sample per client shows the library answer itself, not only its equality with the old code.
func TestCompactionSourcePerClient(t *testing.T) {
	set := compactionpoint.Settings{
		Claude: compactionpoint.ClaudeCode{EnvWindow: "200k"},
		Bob:    compactionpoint.Bob{Read: true},
		Codex:  compactionpoint.Codex{Limit: "150000"},
	}
	src := CompactionSource{UserSettings: true, Settings: set}
	id := func(ua string) agent.Client {
		h := http.Header{}
		if ua != "" {
			h.Set("User-Agent", ua)
		}
		return agent.Identify(h)
	}
	ctx := context.Background()
	if p := src.For(ctx, id("claude-cli/2.1.319 (external, cli)"), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Configured || p.Tokens(1_000_000) != 167_000 {
		t.Errorf("claude code: %+v", p)
	}
	if p := src.For(ctx, id("codex_cli_rs/0.160.0"), "claude-opus-5", 272_000); p.Source != compactionpoint.Configured || p.Tokens(272_000) != 150_000 {
		t.Errorf("codex: %+v", p)
	}
	if p := src.For(ctx, id("bobshell/1.0.3"), "claude-opus-5", 1_000_000); p.Source != compactionpoint.ClientDefault || p.Tokens(1_000_000) != 100_000 {
		t.Errorf("bob: %+v", p)
	}
	if p := src.For(ctx, id(""), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Assumed {
		t.Errorf("no client: %+v", p)
	}
	hosted := CompactionSource{Settings: set}
	if p := hosted.For(ctx, id("claude-cli/2.1.319 (external, cli)"), "claude-opus-5", 1_000_000); p.Source != compactionpoint.ClaudeAssumed {
		t.Errorf("hosted: %+v", p)
	}
}

type ctxKey struct{}

// ctxPricer prices by model, and doubles the price when the context carries the mark. It shows which
// context each rate reads.
type ctxPricer map[string]modelinfo.Price

func (f ctxPricer) Price(ctx context.Context, m string) (modelinfo.Price, bool) {
	p, ok := f[m]
	if ctx.Value(ctxKey{}) != nil {
		p.Input *= 2
	}
	return p, ok
}

// The old proxy code: selfRates(r.Context(), model) and ratesFor(r.ctx), as two lines.
func TestRequestRatesMatchesTheOldProxyLines(t *testing.T) {
	p := ctxPricer{"m": {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25}, "zero": {}}
	plain := context.Background()
	marked := context.WithValue(plain, ctxKey{}, true)
	for _, model := range []string{"m", "zero", "nope", ""} {
		for _, pr := range []modelinfo.Pricer{p, nil} {
			wantSelf, wantFor := SelfRates(plain, pr, model), RatesFor(marked, pr)
			gotSelf, gotFor := RequestRates(plain, marked, pr, model)
			if gotSelf != wantSelf {
				t.Errorf("%q self: got %+v, want %+v", model, gotSelf, wantSelf)
			}
			if (gotFor == nil) != (wantFor == nil) {
				t.Fatalf("%q lookup nil mismatch", model)
			}
			if gotFor != nil {
				for _, m := range []string{"m", "zero", "nope"} {
					if gotFor(m) != wantFor(m) {
						t.Errorf("lookup %q: got %+v, want %+v", m, gotFor(m), wantFor(m))
					}
				}
			}
		}
	}
	// The two contexts are used as the proxy used them: self from the first, the lookup from the second.
	self, by := RequestRates(plain, marked, p, "m")
	if self.Input != 1 || by("m").Input != 2 {
		t.Errorf("contexts: self %v, lookup %v, want 1 and 2", self.Input, by("m").Input)
	}
}
