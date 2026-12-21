package acadapter

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/record"

	"github.com/rossoctl/context-guru/thread"
)

// ThreadID maps context-guru's primary thread (thread.Primary, the empty string) onto "main", the
// library's name for the first thread. Every other id passes through unchanged. host/record is
// key-agnostic and does not normalize (record.ThreadOf, record.PingKey keep the id they are given),
// because the primary-thread name depends on context-guru's own thread identifiers. So a caller maps
// here first, then calls the generic store. This mirrors accrec.ThreadID.
func ThreadID(id string) string {
	if id == thread.Primary {
		return "main"
	}
	return id
}

// ThreadOf is the library thread for a context-guru thread id and, when the thread continues another
// by content, its parent. It maps the primary thread to "main" first, then calls record.ThreadOf.
// A continuing thread names its parent but starts with no state of its own (design §4.1). This
// mirrors accrec.ThreadOf. When hasParent is false, parent is ignored (record.ThreadOf drops it),
// so a primary-thread "" parent is never mismapped.
func ThreadOf(id, parent string, hasParent bool) accountant.Thread {
	return record.ThreadOf(ThreadID(id), ThreadID(parent), hasParent)
}

// PingKey is the key record.PingStore and record.TierStore keep one thread's facts under, with the
// primary thread mapped to "main" first. It is record.PingKey(session, ThreadID(threadID)), the same
// NUL-joined format record.PingKey builds (accrec called this itself before context-guru#1599
// deleted its own PingKey alias).
func PingKey(session, threadID string) string {
	return record.PingKey(session, ThreadID(threadID))
}
