package compactionpoint

import (
	"testing"
	"testing/fstest"
)

const (
	m1 = 1_000_000
	op = "claude-opus-5"
)

func read(t *testing.T, env map[string]string, files fstest.MapFS) ClaudeCode {
	t.Helper()
	return ReadClaudeIn(envOf(env), "/home/u", "linux", "", mapOpen(files, nil))
}

func TestAssumeNativeLongWindow(t *testing.T) {
	c := read(t, nil, fstest.MapFS{})
	p, ok := c.Assume(op, m1)
	if !ok || p.Abs != 367_000 || p.Source != ClaudeAssumed || p.Kind() != KindAbsolute || p.Tokens(m1) != 367_000 {
		t.Fatalf("default: %+v ok=%v", p, ok)
	}
	for _, m := range []struct {
		name, model string
		window      int
	}{
		{"200k model", "claude-haiku-4-5", 200_000},
		{"unknown window", op, 0},
		{"not a Claude model", "gpt-5", m1},
		{"[1m] opt-in id", "claude-sonnet-4-5[1m]", m1},
	} {
		if p, ok := c.Assume(m.model, m.window); ok {
			t.Errorf("%s: want no assumption, got %+v", m.name, p)
		}
	}
	// A literal ClaudeCode (no read ran) and the off switch give no assumption.
	if _, ok := (ClaudeCode{}).Assume(op, m1); ok {
		t.Error("a ClaudeCode that was not read must not assume")
	}
	off := ReadClaudeIn(envOf(map[string]string{OffEnv: "off"}), "/home/u", "linux", "", mapOpen(fstest.MapFS{}, nil))
	if _, ok := off.Assume(op, m1); ok {
		t.Error("the off switch must stop the assumption")
	}
}

func TestHintCachedFlag(t *testing.T) {
	flag := func(js string) fstest.MapFS {
		return fstest.MapFS{"home/u/.claude.json": file(`{"cachedGrowthBookFeatures":{"` + FlagName + `":` + js + `}}`)}
	}
	for _, c := range []struct {
		name string
		js   string
		want int
		flag bool
	}{
		{"empty object: server path gave nothing", `{}`, 400_000, false},
		{"no windows", `{"x":1}`, 400_000, false},
		{"model entry", `{"windows":{"claude-opus-5":600000,"default":500000}}`, 600_000, true},
		{"default entry", `{"windows":{"default":500000}}`, 500_000, true},
		{"too low", `{"windows":{"default":299999}}`, 400_000, false},
		{"too high", `{"windows":{"default":1000001}}`, 400_000, false},
		{"not an integer", `{"windows":{"default":500000.5}}`, 400_000, false},
		{"a string", `{"windows":{"default":"500000"}}`, 400_000, false},
		{"another model", `{"windows":{"claude-sonnet-5":600000}}`, 400_000, false},
	} {
		h := read(t, nil, flag(c.js)).Hint(op)
		if h.N != c.want || h.FromFlag != c.flag {
			t.Errorf("%s: %+v", c.name, h)
		}
	}
	// N = 600k gives T = 567k.
	p, _ := read(t, nil, flag(`{"windows":{"default":600000}}`)).Assume(op, m1)
	if p.Abs != 567_000 {
		t.Errorf("flag 600k: %+v", p)
	}
	// N = 1M gives the old default, 967k.
	p, _ = read(t, nil, flag(`{"windows":{"default":1000000}}`)).Assume(op, m1)
	if p.Abs != 967_000 {
		t.Errorf("flag 1M: %+v", p)
	}
}

func TestHintReadsClaudeConfigDir(t *testing.T) {
	fsys := fstest.MapFS{"cfg/.claude.json": file(`{"cachedGrowthBookFeatures":{"` + FlagName + `":{"windows":{"default":700000}}}}`)}
	c := ReadClaudeIn(envOf(map[string]string{"CLAUDE_CONFIG_DIR": "/cfg"}), "/home/u", "linux", "", mapOpen(fsys, nil))
	if h := c.Hint(op); h.N != 700_000 {
		t.Errorf("%+v", h)
	}
}

func TestHintNoServerFlagsEnv(t *testing.T) {
	files := fstest.MapFS{"home/u/.claude.json": file(`{"cachedGrowthBookFeatures":{"` + FlagName + `":{"windows":{"default":700000}}}}`)}
	for _, k := range serverFlagsOffEnv {
		c := read(t, map[string]string{k: "1"}, files)
		if h := c.Hint(op); h.N != 400_000 || !h.NoServerFlags || h.FromFlag {
			t.Errorf("%s: %+v", k, h)
		}
	}
	if h := read(t, map[string]string{"DISABLE_GROWTHBOOK": "0"}, files).Hint(op); h.N != 700_000 {
		t.Errorf("a false value must not count: %+v", h)
	}
}

// A bad or huge config file adds nothing.
func TestHintFailsOpen(t *testing.T) {
	for _, b := range []string{`not json`, `{"cachedGrowthBookFeatures":5}`, `[]`} {
		c := read(t, nil, fstest.MapFS{"home/u/.claude.json": file(b)})
		if p, ok := c.Assume(op, m1); !ok || p.Abs != 367_000 {
			t.Errorf("%q: %+v %v", b, p, ok)
		}
	}
}

// An explicit setting wins over the assumption, and a percent override counts against the capped window.
func TestSettingBeatsAssumption(t *testing.T) {
	c := read(t, nil, fstest.MapFS{"home/u/.claude/settings.json": file(`{"autoCompactWindow":1000000}`)})
	p, ok := c.Resolve(op, m1)
	if !ok || p.Source != Configured || p.Abs != 967_000 {
		t.Errorf("explicit 1M window: %+v %v", p, ok)
	}
	c = read(t, nil, fstest.MapFS{"home/u/.claude/settings.json": file(`{"autoCompactWindow":"auto"}`)})
	if _, ok := c.Resolve(op, m1); ok {
		t.Error(`"auto" is skipped, so Resolve has nothing`)
	}
	if p, ok := c.Assume(op, m1); !ok || p.Abs != 367_000 {
		t.Errorf(`"auto": %+v %v`, p, ok)
	}
	c = read(t, nil, fstest.MapFS{"home/u/.claude/settings.json": file(`{"autoCompactEnabled":false}`)})
	if p, ok := c.Resolve(op, m1); !ok || p.Source != Configured {
		t.Errorf("auto-compact off: %+v %v", p, ok)
	}
	// 50% of (400k - 20k) = 190k, against the capped window.
	c = read(t, map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "50"}, fstest.MapFS{})
	if p, ok := c.Resolve(op, m1); !ok || p.Abs != 190_000 || p.Source != Configured {
		t.Errorf("percent override: %+v %v", p, ok)
	}
}

func TestRaiseIfProvenWrong(t *testing.T) {
	forgetRaised()
	t.Cleanup(forgetRaised)
	a, _ := read(t, nil, fstest.MapFS{}).Assume(op, m1)
	// At or below 1.25 x 367,000 = 458,750 nothing changes.
	for _, billed := range []int{0, 300_000, 367_000, 458_750} {
		if _, r := RaiseIfProvenWrong(a, op, m1, "s1", billed); r {
			t.Errorf("billed %d raised", billed)
		}
	}
	p, r := RaiseIfProvenWrong(a, op, m1, "s1", 458_751)
	if !r || p.Source != ClaudeRaised || p.Kind() != KindAbsolute || p.Tokens(m1) != m1 || !p.FromClient() {
		t.Fatalf("past the factor: %+v %v", p, r)
	}
	// Sticky: the same session stays raised after the transcript shrinks. Another session does not.
	if _, r := RaiseIfProvenWrong(a, op, m1, "s1", 100_000); !r {
		t.Error("the session must stay raised")
	}
	if _, r := RaiseIfProvenWrong(a, op, m1, "s2", 100_000); r {
		t.Error("another session must not be raised")
	}
	// Other sources and no session id are never touched.
	cfg := Point{Abs: 100_000, Source: Configured}
	if _, r := RaiseIfProvenWrong(cfg, op, m1, "s3", 900_000); r {
		t.Error("a configured point must not be raised")
	}
	if _, r := RaiseIfProvenWrong(a, op, m1, "", 900_000); r {
		t.Error("no session id")
	}
}

func TestRaiseSetIsBounded(t *testing.T) {
	forgetRaised()
	t.Cleanup(forgetRaised)
	a, _ := read(t, nil, fstest.MapFS{}).Assume(op, m1)
	for i := 0; i < 3*maxRaised; i++ {
		RaiseIfProvenWrong(a, op, m1, string(rune('a'+i%26))+string(rune(i)), 900_000)
	}
	raised.Lock()
	n := len(raised.m)
	raised.Unlock()
	if n > maxRaised {
		t.Errorf("%d sessions kept, limit %d", n, maxRaised)
	}
}
