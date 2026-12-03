package compactionpoint

import (
	"fmt"
	"io/fs"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestReadClaudeInOrderAndSources(t *testing.T) {
	fsys := fstest.MapFS{
		"home/u/.claude/settings.json":                                 file(`{"autoCompactWindow":"1m","modelSettings":{"a":{"autoCompactWindow":"1m"},"b":{"autoCompactWindow":"1m"}}}`),
		"work/p/.claude/settings.json":                                 file(`{"autoCompactWindow":"900k"}`),
		"work/p/.claude/settings.local.json":                           file(`{"autoCompactWindow":"800k","modelSettings":{"a":{"autoCompactWindow":"700k"}}}`),
		"etc/claude-code/managed-settings.json":                        file(`{"autoCompactEnabled":true}`),
		"etc/claude-code/managed-settings.d/20-b.json":                 file(`{"modelSettings":{"b":{"autoCompactWindow":"600k"}}}`),
		"etc/claude-code/managed-settings.d/10-a.json":                 file(`{"modelSettings":{"b":{"autoCompactWindow":"500k"}}}`),
		"etc/claude-code/managed-settings.d/ignored.txt":               file(`{"autoCompactWindow":"100k"}`),
		"Library/Application Support/ClaudeCode/managed-settings.json": file(`{"autoCompactWindow":"300k"}`),
	}
	c := ReadClaudeIn(envOf(nil), "/home/u", "linux", "/work/p", mapOpen(fsys, nil))
	if c.SettingsWindow != "800k" || c.SettingsEnabled != "true" || c.ModelWindows["a"] != "700k" || c.ModelWindows["b"] != "600k" {
		t.Errorf("linux with cwd: %+v", c)
	}
	c = ReadClaudeIn(envOf(nil), "/home/u", "linux", "", mapOpen(fsys, nil))
	if c.SettingsWindow != "1m" || c.ModelWindows["a"] != "1m" {
		t.Errorf("no cwd must skip project and local: %+v", c)
	}
	c = ReadClaudeIn(envOf(nil), "/home/u", "darwin", "", mapOpen(fsys, nil))
	if c.SettingsWindow != "300k" {
		t.Errorf("macOS managed path wins over user: %+v", c)
	}
	c = ReadClaudeIn(envOf(map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "200k"}), "", "linux", "work/p", mapOpen(fsys, nil))
	if c.EnvWindow != "200k" || c.SettingsWindow != "" {
		t.Errorf("no home, relative cwd: %+v", c)
	}
	if c.ModelWindows["a"] != "" {
		t.Errorf("no home and a relative cwd must read no user or project file: %+v", c)
	}
	if c := ReadClaudeIn(envOf(map[string]string{"DISABLE_COMPACT": "1"}), "/home/u", "linux", "/work/p", nil); c.EnvDisable != "1" || c.SettingsWindow != "" {
		t.Errorf("nil Open reads env only: %+v", c)
	}
}

func TestPrecedenceEnvModelTopLevelAndAuto(t *testing.T) {
	c := ClaudeCode{EnvWindow: "300k", ModelWindows: map[string]string{"claude-opus-5": "500k"}, SettingsWindow: "600k"}
	if p, _ := c.Resolve("claude-opus-5", 1_000_000); p.Tokens(1_000_000) != 267_000 {
		t.Errorf("env first: %+v", p)
	}
	c.EnvWindow = ""
	if p, _ := c.Resolve("claude-opus-5", 1_000_000); p.Tokens(1_000_000) != 467_000 {
		t.Errorf("model before top level: %+v", p)
	}
	c.ModelWindows["claude-opus-5"] = "auto"
	if p, _ := c.Resolve("claude-opus-5", 1_000_000); p.Tokens(1_000_000) != 567_000 {
		t.Errorf("auto skipped, top level applies: %+v", p)
	}
	c.SettingsWindow = "auto"
	if _, ok := c.Resolve("claude-opus-5", 1_000_000); ok {
		t.Error("all auto must change nothing")
	}
}

func TestClaudeReaderRereadsAfterFiveMinutes(t *testing.T) {
	fsys := fstest.MapFS{"home/u/.claude/settings.json": file(`{"autoCompactWindow":"300k"}`)}
	opens := 0
	var mu sync.Mutex
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	r := &ClaudeReader{Getenv: envOf(nil), Home: "/home/u", GOOS: "linux", Now: clk.now,
		Open: func(p string) (fs.File, error) {
			mu.Lock()
			opens++
			mu.Unlock()
			return mapOpen(fsys, nil)(p)
		}}
	if got := r.Get("").SettingsWindow; got != "300k" {
		t.Fatalf("first read: %q", got)
	}
	n := opens
	fsys["home/u/.claude/settings.json"] = file(`{"autoCompactWindow":"500k"}`)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.Get("") }()
	}
	wg.Wait()
	clk.add(RereadAfter - time.Second)
	if got := r.Get("").SettingsWindow; got != "300k" || opens != n {
		t.Errorf("inside the gate: %q, opens %d vs %d", got, opens, n)
	}
	clk.add(time.Second)
	if got := r.Get("").SettingsWindow; got != "500k" {
		t.Errorf("after 5 minutes: %q", got)
	}
	n = opens
	clk.add(-time.Hour) // a clock that goes back reads again, never serves a stale value forever
	if got := r.Get(""); got.SettingsWindow != "500k" || opens == n {
		t.Errorf("clock back: %+v, opens %d vs %d", got, opens, n)
	}
	var nilReader *ClaudeReader
	if got := nilReader.Get(""); got.SettingsWindow != "" {
		t.Errorf("nil reader: %+v", got)
	}
}

func TestPickUsesTheReader(t *testing.T) {
	fsys := fstest.MapFS{"home/u/.claude/settings.json": file(`{"autoCompactWindow":"200k"}`)}
	r := &ClaudeReader{Getenv: envOf(nil), Home: "/home/u", GOOS: "linux", Open: mapOpen(fsys, nil)}
	p, ok := Settings{ClaudeReader: r}.Pick(ClientClaude, "claude-opus-5", 1_000_000, nil)
	if !ok || p.Tokens(1_000_000) != 167_000 {
		t.Errorf("%+v %v", p, ok)
	}
}

func TestDropInsPastTheFirstBlockOfEntriesAreRead(t *testing.T) {
	fsys := fstest.MapFS{}
	for i := 0; i < 300; i++ {
		fsys[fmt.Sprintf("etc/claude-code/managed-settings.d/%03d.json", i)] = file(`{}`)
	}
	// The last file in name order sets the window. It is the 301st entry.
	fsys["etc/claude-code/managed-settings.d/999.json"] = file(`{"autoCompactWindow":"250k"}`)
	c := ReadClaudeIn(envOf(nil), "", "linux", "", mapOpen(fsys, nil))
	if c.SettingsWindow != "250k" {
		t.Errorf("a drop-in past the 256th entry was not read: %+v", c)
	}
}
