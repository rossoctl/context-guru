package dash

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Helpers that write Claude Code session transcripts for the project-grouping tests.

// writeJSONL writes lines to a transcript file, creating the project directory.
func writeJSONL(t *testing.T, home, enc, sess string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", enc)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sess+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// turnLine builds one billed assistant turn, shaped as the real transcripts are.
func turnLine(sess, cwd string, tsMs int64, cacheWrite, out int64) string {
	return turnEntry(sess, cwd, tsMs, cacheWrite, out)
}

func turnEntry(sess, cwd string, tsMs, cacheWrite, out int64, blocks ...string) string {
	ts := time.UnixMilli(tsMs).UTC().Format(time.RFC3339Nano)
	return `{"type":"assistant","sessionId":"` + sess + `","cwd":"` + cwd + `",` +
		`"timestamp":"` + ts + `","message":{"model":"claude-opus-5","role":"assistant",` +
		`"usage":{"input_tokens":1,"cache_creation_input_tokens":` + strconv.FormatInt(cacheWrite, 10) +
		`,"cache_read_input_tokens":0,"output_tokens":` + strconv.FormatInt(out, 10) + `},"content":[` +
		strings.Join(blocks, ",") + `]}}`
}
