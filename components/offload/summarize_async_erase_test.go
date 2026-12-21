package offload

import (
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/store"
)

// Fixes context-guru#1572 finding 2: commitAsyncSummary can write after an erase.
//
// commitAsyncSummary runs from a detached goroutine, with no erase-generation check of its own
// (unlike LoadSession and getGlobal in store/disk.go, which both compare m.eraseGen before
// installing a disk read). So work that was already under way when EraseSession ran for that
// same session could land anyway: the stash and the checkpoint would commit as if the erase had
// not happened, leaving the "erased" session non-empty. startAsyncSummary (and commissionSync)
// now snapshot the store's erase generation before the model call and commitAsyncSummary refuses
// to write when that generation has moved by the time it runs.
func TestCommitAsyncSummaryRefusesAfterErase(t *testing.T) {
	m := store.NewMemory(store.Options{})
	const session = "s1"

	// startAsyncSummary's own snapshot, taken before the (here, simulated) model call.
	startGen, hasGen := store.EraseGen(m)
	if !hasGen {
		t.Fatal("*store.Memory does not implement store.EraseWatcher")
	}

	// The erase runs while that call would have been in flight.
	if _, err := m.EraseSession(session); err != nil {
		t.Fatal(err)
	}

	span := []bschemas.ChatMessage{{Role: bschemas.ChatMessageRoleUser}}
	s := &Summarize{}
	s.commitAsyncSummary(markerFull, session, m, span, []byte(`[]`), "coveredhash", "A SUMMARY", 1,
		startGen, hasGen)

	if _, ok := m.Get(sumKey(session)); ok {
		t.Error("commitAsyncSummary committed a checkpoint for a session that was erased before " +
			"the commit ran; the erase should have left the session empty")
	}
}

// Without an erase in between, commitAsyncSummary still commits: the generation check must not
// refuse ordinary, uncontested work.
func TestCommitAsyncSummaryCommitsWithoutErase(t *testing.T) {
	m := store.NewMemory(store.Options{})
	const session = "s1"

	startGen, hasGen := store.EraseGen(m)

	span := []bschemas.ChatMessage{{Role: bschemas.ChatMessageRoleUser}}
	s := &Summarize{}
	s.commitAsyncSummary(markerFull, session, m, span, []byte(`[]`), "coveredhash", "A SUMMARY", 1,
		startGen, hasGen)

	if _, ok := m.Get(sumKey(session)); !ok {
		t.Error("commitAsyncSummary did not commit a checkpoint when no erase ran")
	}
}
