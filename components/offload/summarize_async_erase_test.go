package offload

import (
	"testing"

	bschemas "github.com/maximhq/bifrost/core/schemas"

	"github.com/rossoctl/context-guru/store"
)

// Reproduces context-guru#1572 finding 2: commitAsyncSummary can write after an erase.
//
// commitAsyncSummary runs from a detached goroutine, with no erase-generation check of its own
// (unlike LoadSession and getGlobal in store/disk.go, which both compare m.eraseGen before
// installing a disk read). So work that was already under way when EraseSession ran for that
// same session still lands: the stash and the checkpoint commit as if the erase had not
// happened, leaving the "erased" session non-empty.
func TestCommitAsyncSummaryWritesAfterErase(t *testing.T) {
	t.Skip("known bug, context-guru#1572 finding 2: commitAsyncSummary has no erase-generation " +
		"check; remove this Skip once a fix lands")
	m := store.NewMemory(store.Options{})
	const session = "s1"

	// The erase runs first, as it would if a host asked to forget this session WHILE a summary
	// call that started earlier was still in flight.
	if _, err := m.EraseSession(session); err != nil {
		t.Fatal(err)
	}

	span := []bschemas.ChatMessage{{Role: bschemas.ChatMessageRoleUser}}
	s := &Summarize{}
	// This is exactly what the detached goroutine in summarize_async.go does once the model call
	// returns: it has no idea an erase ran, because nothing told it to check.
	s.commitAsyncSummary(markerFull, session, m, span, []byte(`[]`), "coveredhash", "A SUMMARY", 1)

	if _, ok := m.Get(sumKey(session)); ok {
		t.Error("commitAsyncSummary committed a checkpoint for a session that was erased before " +
			"the commit ran; the erase should have left the session empty")
	}
}
