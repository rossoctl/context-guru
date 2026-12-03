package lifecycle

import (
	"context"
	"io/fs"
	"net/http"
	"testing"
	"testing/fstest"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/internal/modelinfo"
)

func claudeClient() agent.Client {
	h := http.Header{}
	h.Set("User-Agent", "claude-cli/2.1.334 (external, cli)")
	return agent.Identify(h)
}

// readerOn is a reader over an empty temp home: the user changed nothing.
func readerOn(files fstest.MapFS, env map[string]string) *compactionpoint.ClaudeReader {
	return &compactionpoint.ClaudeReader{
		Getenv: func(k string) string { return env[k] }, Home: "/home/u", GOOS: "linux",
		Open: func(p string) (fs.File, error) { return files.Open(p[1:]) },
	}
}

func TestCompactionSourceAssumesForClaudeCode(t *testing.T) {
	src := CompactionSource{UserSettings: true, Settings: compactionpoint.Settings{ClaudeReader: readerOn(fstest.MapFS{}, nil)}}
	ctx := context.Background()
	p := src.For(ctx, claudeClient(), "claude-opus-5", 1_000_000)
	if p.Source != compactionpoint.ClaudeAssumed || p.Tokens(1_000_000) != 367_000 || p.Kind() != compactionpoint.KindAbsolute {
		t.Errorf("claude code, 1M model: %+v", p)
	}
	// 200k model, other client, hosted: the old answer.
	if p := src.For(ctx, claudeClient(), "claude-haiku-4-5", 200_000); p.Source != compactionpoint.Measured {
		t.Errorf("200k model: %+v", p)
	}
	h := http.Header{}
	h.Set("User-Agent", "codex_cli_rs/0.160.0")
	if p := src.For(ctx, agent.Identify(h), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Assumed {
		t.Errorf("other client: %+v", p)
	}
	hosted := CompactionSource{Settings: src.Settings}
	if p := hosted.For(ctx, claudeClient(), "claude-opus-5", 1_000_000); p.Source != compactionpoint.ClaudeAssumed || p.Tokens(1_000_000) != 367_000 {
		t.Errorf("hosted: %+v", p)
	}
	if p := hosted.For(ctx, claudeClient(), "claude-haiku-4-5", 200_000); p.Source != compactionpoint.Measured {
		t.Errorf("hosted 200k: %+v", p)
	}
	hctx := context.WithValue(ctx, ctxKey{}, true)
	hostedOp := CompactionSource{Operator: statedCP{"claude-opus-5": 900_000}}
	if p := hostedOp.For(hctx, claudeClient(), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Operator {
		t.Errorf("hosted operator statement must win: %+v", p)
	}
	// The user's setting wins, and the operator's statement wins over the assumption.
	set := readerOn(fstest.MapFS{"home/u/.claude/settings.json": &fstest.MapFile{Data: []byte(`{"autoCompactWindow":"1m"}`)}}, nil)
	own := CompactionSource{UserSettings: true, Settings: compactionpoint.Settings{ClaudeReader: set}}
	if p := own.For(ctx, claudeClient(), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Configured || p.Tokens(1_000_000) != 967_000 {
		t.Errorf("setting: %+v", p)
	}
	stated := CompactionSource{UserSettings: true, Settings: src.Settings, Operator: statedCP{"claude-opus-5": 500_000}}
	sctx := context.WithValue(ctx, ctxKey{}, true)
	if p := stated.For(sctx, claudeClient(), "claude-opus-5", 1_000_000); p.Source != compactionpoint.Operator || p.Tokens(1_000_000) != 500_000 {
		t.Errorf("operator: %+v", p)
	}
	var _ modelinfo.Resolver = statedCP{}
}

// THE SUMMARIZER TRIGGER. summarize reads Trigger.Fires, which compares the previous billed input
// with MinRequestFrac x Ctx.FillDenominator (the resolved C). ultrahigh sets 0.9. At 340k billed
// the trigger fires on the assumed C and does not on the old one.
func TestSummarizerTriggerReadsTheAssumedPoint(t *testing.T) {
	src := CompactionSource{UserSettings: true, Settings: compactionpoint.Settings{ClaudeReader: readerOn(fstest.MapFS{}, nil)}}
	p := src.For(context.Background(), claudeClient(), "claude-opus-5", 1_000_000)
	tr := components.Trigger{MinRequestFrac: 0.9}
	fill := func(c int, billed int) *components.Ctx {
		return &components.Ctx{CtxWindow: 1_000_000, CtxWindowExact: true, CompactionPoint: c, CompactionPointSource: string(p.Source),
			PrevBilledInput: billed, PrevBilledInputThread: billed}
	}
	req := &schemas.BifrostChatRequest{}
	if !tr.Fires(req, fill(p.Tokens(1_000_000), 340_000)) {
		t.Error("must fire at 340k on the assumed point (0.9 x 367k = 330.3k)")
	}
	if tr.Fires(req, fill(p.Tokens(1_000_000), 330_000)) {
		t.Error("must not fire under 330.3k")
	}
	old := compactionpoint.For("claude-opus-5").Tokens(1_000_000)
	if tr.Fires(req, fill(old, 340_000)) {
		t.Error("the old point must not fire at 340k")
	}
}
