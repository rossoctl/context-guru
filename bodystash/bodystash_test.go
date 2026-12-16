package bodystash

import (
	"fmt"
	"strings"
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/apply"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/thread"
)

// bodyFixture is a small Anthropic body with two messages, enough for a span hash.
const bodyFixture = `{"model":"claude-sonnet-5",` +
	`"messages":[{"role":"user","content":"find the flaky test"},` +
	`{"role":"assistant","content":"I will run the suite."}]}`

// The bounds are real, and the failure is a forgone opportunity rather than a wrong answer: a body
// over the per-body cap is not stashed at all, and the refusal is counted.
func TestAnOversizedBodyIsNotStashed(t *testing.T) {
	s := New()
	before := PrefixStashOversized()
	big := []byte(strings.Repeat("x", DefaultMaxBody+1))
	s.Put("sess", bschemas.Anthropic, big, big)
	if got := s.Get("sess"); got != nil {
		t.Fatalf("a %d-byte body was stashed past the %d cap", len(got), DefaultMaxBody)
	}
	// context-guru#703: the refusal must show in /stats, or a no_prefix it causes reads as a first turn.
	if got := PrefixStashOversized() - before; got != 1 {
		t.Fatalf("PrefixStashOversized rose by %d, want 1", got)
	}
	// Under the cap it is held.
	s.Put("sess", bschemas.Anthropic, []byte(bodyFixture), []byte(bodyFixture))
	if got := s.Get("sess"); len(got) == 0 {
		t.Fatal("a body under the cap was not stashed, so no session could ever ask")
	}
}

// An oversized body DELETES a session's previous entry rather than leaving a stale smaller one.
func TestAnOversizedBodyDeletesThePreviousEntry(t *testing.T) {
	s := New()
	s.Put("sess", bschemas.Anthropic, []byte(bodyFixture), []byte(bodyFixture))
	big := []byte(strings.Repeat("x", DefaultMaxBody+1))
	s.Put("sess", bschemas.Anthropic, big, big)
	if got := s.Get("sess"); got != nil {
		t.Fatalf("an oversized put left a stale %d-byte body behind", len(got))
	}
}

// context-guru#703: a body from a thread near a 1M-token window (about 4 MB of request JSON) must be
// stashed. At an old 1.5 MB cap it was refused, and 30 of 30 live summaries failed.
func TestAFullWindowBodyIsStashed(t *testing.T) {
	const fullWindowBody = 4_500_000
	s := New()
	body := []byte(strings.Repeat("x", fullWindowBody))
	s.Put("sess", bschemas.Anthropic, body, body)
	if got := s.Get("sess"); len(got) != fullWindowBody {
		t.Fatalf("a %d-byte full-window body was not stashed (cap %d)", fullWindowBody, DefaultMaxBody)
	}
}

// A full stash drops the OLDEST entries, so a key that keeps being put -- the active main thread --
// is never the one dropped (context-guru#423). Keys are opaque strings to the stash.
func TestDropsTheOldestEntryNotTheActiveOne(t *testing.T) {
	s := New()
	body := []byte(bodyFixture)
	s.Put("main", bschemas.Anthropic, body, body) // the main thread, first
	for i := 0; i < DefaultMaxSessions*2; i++ {
		s.Put(fmt.Sprint("aux", i), bschemas.Anthropic, body, body)
		if i%10 == 0 {
			s.Put("main", bschemas.Anthropic, body, body) // the main thread keeps talking
		}
	}
	if s.Get("main") == nil {
		t.Fatal("the active main thread's body was evicted")
	}
	if s.Get("aux0") != nil {
		t.Error("the oldest auxiliary entry survived; eviction is not oldest-first")
	}
	if n := s.Len(); n > DefaultMaxSessions {
		t.Errorf("stash holds %d entries, bound is %d", n, DefaultMaxSessions)
	}
}

// Has reports a present session and not an absent one, and Forget deletes exactly the named
// session's entry, counting its bytes back out of the bound and leaving every other session alone.
func TestHasAndForget(t *testing.T) {
	s := New()
	body := []byte(bodyFixture)
	s.Put("a", bschemas.Anthropic, body, body)
	s.Put("b", bschemas.Anthropic, body, body)
	if !s.Has("a") || !s.Has("b") {
		t.Fatal("Has reported false for a session that was just Put")
	}
	if s.Has("never") {
		t.Fatal("Has reported true for a session that was never Put")
	}
	before := s.bytes

	s.Forget("a")

	if s.Has("a") {
		t.Error("Forget left the session's entry in place")
	}
	if !s.Has("b") {
		t.Error("Forget removed a different session's entry")
	}
	if got := s.Get("a"); got != nil {
		t.Errorf("Get(\"a\") after Forget = %v, want nil", got)
	}
	if want := before - len(body) - len(body); s.bytes != want {
		t.Errorf("s.bytes = %d after Forget, want %d (byte accounting leaked)", s.bytes, want)
	}

	// Forgetting an absent or empty session is a no-op, not a panic.
	s.Forget("never")
	s.Forget("")
}

// Forget erases every thread of the session, thread.Key(session, thread), and no other session's
// threads, including a session whose id starts with the same characters.
func TestForgetErasesEveryThreadOfTheSession(t *testing.T) {
	s := New()
	body := []byte(bodyFixture)
	for _, k := range []string{"s", thread.Key("s", "main"), thread.Key("s", "sub1"),
		"s2", thread.Key("s2", "main")} {
		s.Put(k, bschemas.Anthropic, body, body)
	}

	s.Forget("s")

	for _, k := range []string{"s", thread.Key("s", "main"), thread.Key("s", "sub1")} {
		if s.Has(k) {
			t.Errorf("Forget(\"s\") left %q in the stash", k)
		}
	}
	for _, k := range []string{"s2", thread.Key("s2", "main")} {
		if !s.Has(k) {
			t.Errorf("Forget(\"s\") removed %q of a different session", k)
		}
	}
	if want := 2 * 2 * len(body); s.bytes != want {
		t.Errorf("s.bytes = %d after Forget, want %d", s.bytes, want)
	}
}

// ForgetPrefix erases every session and thread whose scoped session key starts with a host's own
// prefix (here, a tenant scope "t1:"), and no session of a different scope, even one that is a
// raw-string prefix of the erased scope's base ("t1" without the colon is not "t1:").
func TestForgetPrefixErasesEveryScopedSessionAndThread(t *testing.T) {
	s := New()
	body := []byte(bodyFixture)
	for _, k := range []string{"t1:a", thread.Key("t1:a", "sub"), "t1:b",
		"t10:a", "t1"} {
		s.Put(k, bschemas.Anthropic, body, body)
	}

	s.ForgetPrefix("t1:")

	for _, k := range []string{"t1:a", thread.Key("t1:a", "sub"), "t1:b"} {
		if s.Has(k) {
			t.Errorf("ForgetPrefix(\"t1:\") left %q in the stash", k)
		}
	}
	for _, k := range []string{"t10:a", "t1"} {
		if !s.Has(k) {
			t.Errorf("ForgetPrefix(\"t1:\") removed %q of a different scope", k)
		}
	}
	if want := 2 * 2 * len(body); s.bytes != want {
		t.Errorf("s.bytes = %d after ForgetPrefix, want %d", s.bytes, want)
	}

	// An empty prefix is a no-op, not a wipe of everything.
	s.ForgetPrefix("")
	if n := s.Len(); n != 2 {
		t.Errorf("Len = %d after ForgetPrefix(\"\"), want 2 unchanged", n)
	}
}

// ForgetAll empties the stash: every session reports Has == false and Len == 0.
func TestForgetAll(t *testing.T) {
	s := New()
	body := []byte(bodyFixture)
	s.Put("a", bschemas.Anthropic, body, body)
	s.Put("b", bschemas.Anthropic, body, body)

	s.ForgetAll()

	if n := s.Len(); n != 0 {
		t.Fatalf("Len = %d after ForgetAll, want 0", n)
	}
	if s.Has("a") || s.Has("b") {
		t.Fatal("ForgetAll left a session behind")
	}
	// The stash still works after being emptied.
	s.Put("c", bschemas.Anthropic, body, body)
	if !s.Has("c") {
		t.Fatal("stash unusable after ForgetAll")
	}
}

// A nil *Stash is safe for Has, Forget and ForgetAll, the same as every other method.
func TestNilStashHasForgetForgetAll(t *testing.T) {
	var s *Stash
	if s.Has("x") {
		t.Fatal("nil stash: Has(x) = true")
	}
	s.Forget("x")
	s.ForgetAll()
}

// NewBounded honors a host's own numbers, so the Cortex plugin keeps its smaller caps.
func TestNewBoundedHonorsHostNumbers(t *testing.T) {
	s := NewBounded(2, DefaultMaxBody, DefaultMaxBytes)
	body := []byte(bodyFixture)
	s.Put("a", bschemas.Anthropic, body, body)
	s.Put("b", bschemas.Anthropic, body, body)
	s.Put("c", bschemas.Anthropic, body, body)
	if n := s.Len(); n > 2 {
		t.Fatalf("stash holds %d entries, bound is 2", n)
	}
}

// The body SnapshotCovering returns is the entry it read and checked, not a second read of the
// stash: replace the stash at the point right after the read and the original still comes back.
func TestSnapshotCoveringReturnsTheEntryItChecked(t *testing.T) {
	s := New()
	const session = "covered"
	s.Put(session, bschemas.Anthropic, []byte(bodyFixture), []byte(bodyFixture))
	hash := components.SpanHash(apply.NormalizeMessages(bschemas.Anthropic, []byte(bodyFixture))[:1])
	other := strings.Replace(bodyFixture, "find the flaky test", "write the release notes", 1)
	s.afterEntryRead = func() { s.Put(session, bschemas.Anthropic, []byte(other), []byte(other)) }

	body, err := s.SnapshotCovering(session, 1, hash)
	if err != nil {
		t.Fatalf("SnapshotCovering: %v", err)
	}
	if !strings.Contains(string(body), "find the flaky test") || strings.Contains(string(body), "release notes") {
		t.Fatalf("the snapshot is not the entry that was checked: %q", body)
	}
}

// CoversSpan and SnapshotRead agree on a missing, a covering and a short span.
func TestCoverageOutcomes(t *testing.T) {
	s := New()
	const session = "s"
	// A missing session is "covered" for CoversSpan and ErrNoPrefix for SnapshotRead.
	if !s.CoversSpan("never", 1, "h") {
		t.Error("a missing session reported not covered")
	}
	if _, _, err := s.SnapshotRead("never", 1, "h"); err != components.ErrNoPrefix {
		t.Errorf("missing session: err = %v, want ErrNoPrefix", err)
	}
	s.Put(session, bschemas.Anthropic, []byte(bodyFixture), []byte(bodyFixture))
	norm := apply.NormalizeMessages(bschemas.Anthropic, []byte(bodyFixture))
	hash := components.SpanHash(norm[:1])
	if !s.CoversSpan(session, 1, hash) {
		t.Error("a covering span reported not covered")
	}
	if _, _, err := s.SnapshotRead(session, 1, hash); err != nil {
		t.Errorf("a covering span: err = %v, want nil", err)
	}
	// A span longer than the stash, or a wrong hash, is short.
	if s.CoversSpan(session, 99, hash) {
		t.Error("a span longer than the stash reported covered")
	}
	if _, _, err := s.SnapshotRead(session, 1, "wrong"); err != components.ErrStalePrefix {
		t.Errorf("a wrong hash: err = %v, want ErrStalePrefix", err)
	}
	// A negative count skips the check.
	if _, _, err := s.SnapshotRead(session, -1, ""); err != nil {
		t.Errorf("a negative count: err = %v, want nil (skips the check)", err)
	}
}
