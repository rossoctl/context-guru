package compactionpoint

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/context-guru/agent"
)

// This file holds the choice of the compaction point for one request, and the readers of each
// client's own settings. It moved out of proxy/compactioncfg.go (#1300), so that every host gets
// the same C for the same client. A host passes only what it alone can know: the env (getenv),
// the home directory, an opener for files (Open), and its runtime.GOOS (goos). The library finds
// Bob's system-settings path itself.

// OffEnv turns the start-up read off ("off", "0" or "false"). C then comes from the table.
const OffEnv = "CONTEXT_GURU_CLIENT_COMPACT_CONFIG"

func readOff(getenv func(string) string) bool {
	switch strings.ToLower(strings.TrimSpace(getenv(OffEnv))) {
	case "off", "0", "false":
		return true
	}
	return false
}

// Client names a client for the choice of C. ClientOf maps an agent.Client to it (from agent.Identify, which
// reads the headers), so this package parses no User-Agent.
type Client string

const (
	ClientNone   Client = ""
	ClientClaude Client = "claude"
	ClientBob    Client = "bob"
	ClientCodex  Client = "codex"
)

// ClientOf maps the request's agent.Client (agent.Identify, from the headers) to the client the compaction
// point keys on. A client with no setting (Pi, OpenCode, any other) gives ClientNone: the table applies.
func ClientOf(cl agent.Client) Client {
	switch cl.Name {
	case agent.ClientClaude:
		return ClientClaude
	case agent.ClientBob:
		return ClientBob
	case agent.ClientCodex:
		return ClientCodex
	}
	return ClientNone
}

// Settings holds each client's own settings, read in local mode. The zero value
// changes nothing.
type Settings struct {
	Claude ClaudeCode
	// ClaudeReader, when set, gives the Claude settings and replaces Claude. It re-reads at most
	// once in RereadAfter (#1629).
	ClaudeReader *ClaudeReader
	Bob          Bob
	Codex        Codex
}

// Pick is C for a request from this client, from the user's own setting for that client, when
// it changes C. ok is false when the caller must use the operator's price table instead. A hosted
// proxy must not call Pick: it never has a user setting. bobWindow gives Bob's own window for the
// model (0 = not seen). It runs only for a Bob request.
func (s Settings) Pick(client Client, model string, window int, bobWindow func(model string) int) (Point, bool) {
	switch client {
	case ClientClaude:
		if s.ClaudeReader != nil {
			// No host gives a working directory yet, so no project or local file is read.
			return s.ClaudeReader.Get("").Resolve(model, window)
		}
		return s.Claude.Resolve(model, window)
	case ClientBob:
		bw := 0
		if bobWindow != nil {
			bw = bobWindow(model)
		}
		return s.Bob.Resolve(window, bw)
	case ClientCodex:
		return s.Codex.Resolve(window)
	}
	return Point{}, false
}

// Assume is C when the user changed nothing and the library can still tell what the client does
// (assumed.go). ok is false when it cannot: the caller then uses the old table. It is the last
// step before the table, after the user's setting (Pick), any learned value and the operator.
func (s Settings) Assume(client Client, model string, window int) (Point, bool) {
	if client != ClientClaude {
		return Point{}, false
	}
	if s.ClaudeReader != nil {
		return s.ClaudeReader.Get("").Assume(model, window)
	}
	return s.Claude.Assume(model, window)
}

// CleanBobWindows returns the catalog to store, or nil when nothing should be stored. An empty
// catalog, or one over max entries, stores nothing. The host passes the agent's own cap
// (bob.MaxModelWindows), so the cap has one definition. A window <= 0 is dropped. The result
// is a copy: the caller keeps no handle on the agent's map.
func CleanBobWindows(windows map[string]int, max int) map[string]int {
	if len(windows) == 0 || len(windows) > max {
		return nil
	}
	got := make(map[string]int, len(windows))
	for m, w := range windows {
		if w > 0 {
			got[m] = w
		}
	}
	if len(got) == 0 {
		return nil
	}
	return got
}

// short trims a raw setting and drops a value over 32 bytes.
func short(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 32 {
		return ""
	}
	return s
}

// Open opens a file by the OS path the library names. A host passes a function that calls os.Open,
// so each path means what it meant before: a relative path is relative to the working directory, a
// `.` or `..` element works, and a Windows drive path works. A test passes an in-memory one.
type Open func(path string) (fs.File, error)

// readSmall reads a settings file of at most 4 MiB, or nil. A missing file is the normal case.
func readSmall(open Open, path string) []byte {
	f, err := open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() > 4<<20 {
		return nil
	}
	var raw json.RawMessage
	if json.NewDecoder(f).Decode(&raw) != nil {
		return nil
	}
	return raw
}

// ReadClaude reads Claude Code's auto-compact settings from env and the settings files (#948,
// #1629): user, managed, and no project files (no directory is given). It is ReadClaudeIn with an
// empty cwd and this host's OS. getenv, home and open are injected. It never fails.
func ReadClaude(getenv func(string) string, home string, open Open) ClaudeCode {
	return ReadClaudeIn(getenv, home, runtime.GOOS, "", open)
}

// ReadBob reads Bob Shell's model.compressionThreshold (#963) from the user settings file
// ~/.bob/settings.json and the system settings file (BobSystemSettingsPath), which wins in the
// client's merge. goos is the host's runtime.GOOS. The project file is not read.
// Read is true whenever the read ran, so Bob's own default (0.5) applies when nothing is set. Same
// off switch as the others. It never fails.
func ReadBob(getenv func(string) string, home, goos string, open Open) Bob {
	if readOff(getenv) {
		return Bob{}
	}
	b := Bob{Read: true}
	var paths []string
	if home != "" {
		paths = append(paths, filepath.Join(home, ".bob", "settings.json"))
	}
	paths = append(paths, BobSystemSettingsPath(getenv, goos))
	for _, p := range paths { // later wins: system over user
		if !filepath.IsAbs(p) {
			continue
		}
		if raw := readSmall(open, p); raw != nil {
			if v := gjson.GetBytes(raw, "model.compressionThreshold"); v.Type == gjson.Number || v.Type == gjson.String {
				b.Threshold = short(v.String())
			}
		}
	}
	return b
}

// BobSystemSettingsPath is the client's own rule (getSystemSettingsPath in bob.js). goos is
// runtime.GOOS of the host.
func BobSystemSettingsPath(getenv func(string) string, goos string) string {
	if p := strings.TrimSpace(getenv("BOB_SHELL_CLI_SYSTEM_SETTINGS_PATH")); p != "" {
		return p
	}
	if goos == "darwin" {
		return "/Library/Application Support/Bob-Shell/settings.json"
	}
	return "/etc/bob-shell/settings.json"
}

// ReadCodex reads three top-level keys of $CODEX_HOME/config.toml (default ~/.codex) (#963):
// model_auto_compact_token_limit, model_auto_compact_token_limit_scope and
// model_post_turn_compact_threshold_percent. It is a small line scanner, not a TOML parser: it reads
// only `key = value` lines before the first [table] header, and skips anything it does not
// understand (fail open). Same off switch as the others.
func ReadCodex(getenv func(string) string, home string, open Open) Codex {
	if readOff(getenv) {
		return Codex{}
	}
	dir := strings.TrimSpace(getenv("CODEX_HOME"))
	if dir == "" {
		if home == "" {
			return Codex{}
		}
		dir = filepath.Join(home, ".codex")
	}
	if !filepath.IsAbs(dir) {
		return Codex{}
	}
	f, err := open(filepath.Join(dir, "config.toml"))
	if err != nil {
		return Codex{}
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() > 4<<20 {
		return Codex{}
	}
	var c Codex
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			break // the first table header ends the top level
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if i := strings.Index(v, "#"); i >= 0 { // a trailing comment (no setting here holds a #)
			v = v[:i]
		}
		v = short(strings.Trim(strings.TrimSpace(v), `"'`))
		switch strings.TrimSpace(k) {
		case "model_auto_compact_token_limit":
			c.Limit = v
		case "model_auto_compact_token_limit_scope":
			c.Scope = v
		case "model_post_turn_compact_threshold_percent":
			c.PostTurn = v
		}
	}
	return c
}
