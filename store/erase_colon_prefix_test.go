package store

import "testing"

// Reproduces context-guru#1572 finding 3: EraseSession("a") also erases "a:b", because
// boundaryOK treats ':' right after the session id as a valid continuation (same rule
// DeleteSessionState uses for disk rows). This is working as documented in EraseSession's own
// comment, not a crash — but it means a session id containing ':' erases every OTHER session
// whose id is "<that id>:<anything>" too, not just its own "child" threads. If a host can hand
// context-guru a session id that legitimately contains ':' for a reason other than "this is a
// child of that session", this is a cross-session leak.
func TestEraseSessionAlsoErasesColonContinuedID(t *testing.T) {
	m := NewMemory(Options{})
	m.Put(SumPrefix+"a", []byte("A"))
	m.Put(SumPrefix+"a:b", []byte("A-CHILD-OR-UNRELATED-SESSION"))
	m.Put(SumPrefix+"ab", []byte("DIFFERENT SESSION, NO BOUNDARY")) // same stem, no ':' after "a"

	if _, err := m.EraseSession("a"); err != nil {
		t.Fatal(err)
	}

	if _, ok := m.Get(SumPrefix + "a"); ok {
		t.Error("EraseSession(\"a\") left its own data behind")
	}
	// This pins today's documented behavior: the ':' continuation after a session id also goes,
	// per EraseSession's own doc comment and DeleteSessionState's convention. If "a:b" survives
	// here, that rule changed, and finding 3 in #1572 is answered the other way: a session id
	// containing ':' no longer risks erasing an unrelated session of the form "a:...".
	if got, ok := m.Get(SumPrefix + "a:b"); ok {
		t.Errorf("EraseSession(%q) left %q's data behind (%q); its doc comment says the ':' "+
			"continuation after a session id also goes, same as DeleteSessionState's rows",
			"a", "a:b", got)
	}
	if got, ok := m.Get(SumPrefix + "ab"); !ok || string(got) != "DIFFERENT SESSION, NO BOUNDARY" {
		t.Errorf("EraseSession(%q) wrongly touched unrelated session %q", "a", "ab")
	}
}
