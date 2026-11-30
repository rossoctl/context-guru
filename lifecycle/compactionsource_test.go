package lifecycle

import (
	"context"
	"net/http"
	"testing"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

type statedCP map[string]int

func (statedCP) Window(context.Context, string) (int, bool) { return 0, false }
func (s statedCP) CompactionPoint(_ context.Context, m string) (int, bool) {
	n, ok := s[m]
	return n, ok
}

// legacyPoint is the code that lived in proxy.(*Handler).compactionPointFor before it moved here,
// kept as the reference the library must match.
func legacyPoint(local bool, set compactionpoint.Settings, bobWin func(string) int, op modelinfo.Resolver,
	cl agent.Client, model string, window int) compactionpoint.Point {
	if local {
		if p, ok := set.Pick(legacyClient(cl), model, window, bobWin); ok {
			return p
		}
	}
	stated := 0
	if n, found := modelinfo.OperatorCompactionPoint(op, context.Background(), model); found {
		stated = n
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
						want := legacyPoint(local, set, bobWin, op, cl, model, window)
						got := CompactionSource{UserSettings: local, Settings: set, BobWindow: bobWin, Operator: op}.
							For(context.Background(), cl, model, window)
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
	if p := hosted.For(ctx, id("claude-cli/2.1.319 (external, cli)"), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Assumed {
		t.Errorf("hosted: %+v", p)
	}
}

func TestRequestRatesFillsBothFields(t *testing.T) {
	p := fakePricer{"m": {Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25}}
	var o apply.Opts
	RequestRates(context.Background(), p, "m", &o)
	if o.SelfRates != SelfRates(context.Background(), p, "m") || o.SelfRates.Input != 1 {
		t.Errorf("SelfRates = %+v", o.SelfRates)
	}
	if o.RatesFor == nil || o.RatesFor("m") != o.SelfRates || o.RatesFor("nope").Input != 0 {
		t.Error("RatesFor does not give the rate card by model")
	}
	var none apply.Opts
	RequestRates(context.Background(), nil, "m", &none)
	if none.SelfRates.Input != 0 || none.RatesFor != nil {
		t.Errorf("nil pricer: %+v", none)
	}
}
