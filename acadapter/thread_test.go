package acadapter_test

import (
	"testing"

	"github.com/rossoctl/accountant/host/record"

	"github.com/rossoctl/context-guru/acadapter"
	"github.com/rossoctl/context-guru/accrec"
	"github.com/rossoctl/context-guru/thread"
)

// ThreadID, ThreadOf and PingKey must agree with accrec's own today, so a future swap is a no-op for
// the thread key. accrec is the real call path.
func TestThreadMatchesAccrec(t *testing.T) {
	ids := []string{thread.Primary, "", "sub-1", "main", "abc\x00def"}
	for _, id := range ids {
		if got, want := acadapter.ThreadID(id), accrec.ThreadID(id); got != want {
			t.Errorf("ThreadID(%q) = %q, want %q (accrec)", id, got, want)
		}
	}
	if acadapter.ThreadID(thread.Primary) != "main" {
		t.Errorf("primary thread must map to \"main\"")
	}

	type to struct {
		id, parent string
		hasParent  bool
	}
	for _, c := range []to{
		{thread.Primary, "", false},
		{"sub-1", thread.Primary, true},
		{"sub-2", "sub-1", true},
		{"sub-3", "ignored", false},
	} {
		got := acadapter.ThreadOf(c.id, c.parent, c.hasParent)
		want := accrec.ThreadOf(c.id, c.parent, c.hasParent)
		if got != want {
			t.Errorf("ThreadOf(%q,%q,%v) = %+v, want %+v (accrec)", c.id, c.parent, c.hasParent, got, want)
		}
	}

	for _, c := range []struct{ session, tid string }{
		{"s1", thread.Primary},
		{"s1", "sub-1"},
		{"", "main"},
	} {
		if got, want := acadapter.PingKey(c.session, c.tid), record.PingKey(c.session, accrec.ThreadID(c.tid)); got != want {
			t.Errorf("PingKey(%q,%q) = %q, want %q", c.session, c.tid, got, want)
		}
	}
}
