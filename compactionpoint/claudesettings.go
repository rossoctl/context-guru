package compactionpoint

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// This file reads Claude Code's own auto-compact settings from every source the client reads, and
// re-reads them at most once in RereadAfter (#1629). It lives in the library, so each host gets the
// same result with no host logic. A host passes only env, home, an opener and its OS.
//
// WHICH FILES. Read from the Claude Code 2.1.334 bundle. The client merges settings files in this
// order, and a later source wins:
//
//	user       ${CLAUDE_CONFIG_DIR:-~/.claude}/settings.json
//	project    <cwd>/.claude/settings.json
//	local      <cwd>/.claude/settings.local.json
//	managed    managed-settings.json, then managed-settings.d/*.json in name order
//
// The managed folder is /Library/Application Support/ClaudeCode on macOS and /etc/claude-code on
// Linux. The legacy ${CLAUDE_CONFIG_DIR:-~}/.claude.json holds autoCompactEnabled and ranks below
// them all. Each key merges on its own: a later file that sets only autoCompactEnabled does not
// remove an earlier autoCompactWindow. Remote policy and the Windows registry are not read.
//
// THE MANAGED TIER IS APPROXIMATED. In the client, remote and MDM sources outrank the managed file,
// and the Windows registry ranks with them. None of these is read here. Only the file and its
// drop-in folder are. A user with such a source can see a different C than the client uses.
//
// FALLBACK. A file that is missing, too big or not JSON adds nothing. A host with no Open reads
// no file, only env. No cwd gives no project or local file.

// RereadAfter is how old the last read may be before the next session reads again.
const RereadAfter = 5 * time.Minute

// maxDropIns bounds the entries read from the managed drop-in folder.
const maxDropIns = 4096

// maxReadCwds bounds the cache: one entry for each working directory seen.
const maxReadCwds = 64

// ManagedSettingsDir is the client's own rule for the managed folder (Claude Code 2.1.334).
func ManagedSettingsDir(goos string) string {
	switch goos {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	}
	return "/etc/claude-code"
}

// ReadClaudeIn reads the settings for a client that runs in cwd (empty = not known). See the file
// comment for the sources and their order. It never fails.
func ReadClaudeIn(getenv func(string) string, home, goos, cwd string, open Open) ClaudeCode {
	if readOff(getenv) {
		return ClaudeCode{}
	}
	c := ClaudeCode{
		Read:           true,
		NoServerFlags:  noServerFlags(getenv),
		EnvWindow:      short(getenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW")),
		EnvPct:         short(getenv("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")),
		EnvDisableAuto: short(getenv("DISABLE_AUTO_COMPACT")),
		EnvDisable:     short(getenv("DISABLE_COMPACT")),
	}
	if open == nil {
		return c
	}
	dir := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR"))
	var paths []string // lowest rank first
	// A relative CLAUDE_CONFIG_DIR, or no home at all, would name a path that depends on the
	// working directory: the user files are not read then.
	if dir == "" && home != "" {
		if b := readSmall(open, filepath.Join(home, ".claude.json")); b != nil {
			c.applyEnabled(b)
			c.applyFlag(b)
		}
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"))
	} else if dir != "" && filepath.IsAbs(dir) {
		if b := readSmall(open, filepath.Join(dir, ".claude.json")); b != nil {
			c.applyEnabled(b)
			c.applyFlag(b)
		}
		paths = append(paths, filepath.Join(dir, "settings.json"))
	}
	if filepath.IsAbs(cwd) {
		paths = append(paths,
			filepath.Join(cwd, ".claude", "settings.json"),
			filepath.Join(cwd, ".claude", "settings.local.json"))
	}
	mdir := ManagedSettingsDir(goos)
	paths = append(paths, filepath.Join(mdir, "managed-settings.json"))
	paths = append(paths, dropIns(open, filepath.Join(mdir, "managed-settings.d"))...)
	for _, p := range paths {
		if b := readSmall(open, p); b != nil {
			c.applyFile(b)
		}
	}
	return c
}

// dropIns lists the *.json files of a drop-in folder in name order (the client's own order).
func dropIns(open Open, dir string) []string {
	f, err := open(dir)
	if err != nil {
		return nil
	}
	defer f.Close()
	d, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil
	}
	// Read in blocks of 256 until a block comes back short, so no file hides behind the first block.
	// The total is bounded: a file past maxDropIns entries is not read (no host has so many).
	var names []string
	for seen := 0; seen < maxDropIns; {
		ents, err := d.ReadDir(256)
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		seen += len(ents)
		if err != nil || len(ents) < 256 {
			break
		}
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(dir, n)
	}
	return out
}

func (c *ClaudeCode) applyEnabled(b []byte) {
	if v := gjson.GetBytes(b, "autoCompactEnabled"); v.Type == gjson.True || v.Type == gjson.False {
		c.SettingsEnabled = fmt.Sprint(v.Bool())
	}
}

// applyFile merges one settings file over what is there: each key on its own, later wins.
func (c *ClaudeCode) applyFile(b []byte) {
	if v := gjson.GetBytes(b, "autoCompactWindow"); v.Type == gjson.Number || v.Type == gjson.String {
		c.SettingsWindow = short(v.String())
	}
	c.applyEnabled(b)
	if ms := gjson.GetBytes(b, "modelSettings"); ms.IsObject() {
		ms.ForEach(func(name, val gjson.Result) bool {
			w := val.Get("autoCompactWindow")
			if len(name.String()) > 64 || (w.Type != gjson.Number && w.Type != gjson.String) {
				return true
			}
			if _, have := c.ModelWindows[name.String()]; !have && len(c.ModelWindows) >= 16 {
				return true
			}
			if c.ModelWindows == nil {
				c.ModelWindows = map[string]string{}
			}
			c.ModelWindows[name.String()] = short(w.String())
			return true
		})
	}
}

// ClaudeReader gives the settings and reads them again only when the last read is older than
// RereadAfter (#1629). A burst of sessions causes one read. It is safe for concurrent use.
type ClaudeReader struct {
	// Getenv, Home and Open are the host's. A nil Open reads no file (a host with no client files).
	Getenv func(string) string
	Home   string
	// GOOS names the managed folder. Empty means runtime.GOOS.
	GOOS string
	Open Open
	// Now is the clock. Nil means time.Now. Tests inject one.
	Now func() time.Time

	mu    sync.Mutex
	cache map[string]readEntry // by cwd
}

type readEntry struct {
	at time.Time
	c  ClaudeCode
}

// Get returns the settings for cwd (empty = not known), read again when the last read for that
// cwd is RereadAfter old or older. The read runs under the lock, so a burst waits for one read.
func (r *ClaudeReader) Get(cwd string) ClaudeCode {
	if r == nil || r.Getenv == nil {
		return ClaudeCode{}
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t := now() // inside the lock, so a read that waited for the lock does not carry an older time
	if e, ok := r.cache[cwd]; ok && t.Sub(e.at) < RereadAfter && !t.Before(e.at) {
		return e.c
	}
	goos := r.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	c := ReadClaudeIn(r.Getenv, r.Home, goos, cwd, r.Open)
	// At maxReadCwds the whole cache is dropped, not one entry. No host passes a cwd yet, so only
	// the "" entry exists today.
	if r.cache == nil || len(r.cache) >= maxReadCwds {
		r.cache = map[string]readEntry{}
	}
	r.cache[cwd] = readEntry{at: t, c: c}
	return c
}
