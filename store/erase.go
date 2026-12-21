package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// ErrHostedEraseAll is EraseAll's answer on a hosted (multi-tenant) table: the table and its
// pending writes are shared by every tenant, so "every session" is not one caller's to erase. A
// hosted host purges a tenant (DeleteTenantState). EraseAll changes nothing when it returns this.
var ErrHostedEraseAll = errors.New("store: EraseAll refused on a hosted table; purge per tenant")

// OwnPrefix is the namespace of the stash ownership records: OwnPrefix + session + ":" + key says
// that session stashed the payload under key (offload's recordOwner; GET /expand checks it). It is
// here so EraseSession can find a session's records and the payloads only that session owns.
const OwnPrefix = "cg:own:"

// eraseDeleteTimeout bounds an erase's disk delete. It is Flush's bound, not the 3 s read bound:
// EraseAll deletes a whole table.
const eraseDeleteTimeout = 10 * time.Second

// EraseSnapshot is one EraseWatcher reading: this process's own erase count (Gen) and the
// cross-process disk mark (DiskGen, DiskActive, DiskOK) at the moment it was taken. See
// EraseChanged for how two of these compare.
type EraseSnapshot struct {
	// Gen is this process's own count of EraseSession and EraseAll calls (Memory.eraseGen). ONE
	// number for every erase, not one per session: work for session A is also discarded by an
	// unrelated erase of session B.
	Gen uint64
	// DiskGen is Disk.eraseMark's completed-erase counter, bumped once by each deleteSession or
	// deleteAll that FINISHES. Zero with no disk attached.
	DiskGen int64
	// DiskActive is how many deleteSession/deleteAll calls, across every process sharing this
	// disk file, have STARTED but not finished at the moment of this reading. A reading taken
	// while DiskActive > 0 means a delete is running somewhere right now, so a caller must not
	// trust whatever it read at the same time. DiskGen alone cannot carry this: parity (odd =
	// one erase running) breaks under two erases overlapping across processes — a second one
	// starting while the first is still deleting flips the count back to even — which is why
	// this is its own counter, not a bit of DiskGen (#1801 review, round 2).
	DiskActive int64
	// DiskOK is false when the disk read that produced DiskGen/DiskActive failed, or there is no
	// disk. A caller must not trust them when this is false.
	DiskOK bool
}

// EraseWatcher is an OPTIONAL Store capability: telling a caller whether an erase (EraseSession or
// EraseAll) ran, or is running, since a snapshot it took earlier.
//
// It exists for work that starts before an erase of the session it is for and must not let its
// result land after one — context-guru#1572 finding 2: components/offload's commitAsyncSummary
// stashes a rewind payload and writes a checkpoint from a detached goroutine, with nothing that
// told it an erase of that session had already run, in this process or (sharing the same disk
// file) another one, while the goroutine's model call was still in flight.
type EraseWatcher interface {
	// EraseSnapshot returns the current reading. A caller takes one before starting work and
	// one when it is about to write, and compares them with EraseChanged.
	EraseSnapshot() EraseSnapshot
}

// EraseSnapshotOf reads s's current EraseSnapshot through the EraseWatcher capability. ok is
// false when s does not have it — the Nop store, for example, which never erases and so has
// nothing to compare against. A caller that gets ok=false has no way to detect an erase either
// way, so it proceeds as it always did before this capability existed.
func EraseSnapshotOf(s Store) (snap EraseSnapshot, ok bool) {
	ew, ok := s.(EraseWatcher)
	if !ok {
		return EraseSnapshot{}, false
	}
	return ew.EraseSnapshot(), true
}

// EraseChanged reports whether, between before and after (two EraseSnapshots of the SAME store),
// an erase ran or was running. Equal Gen with a changed DiskGen counts (one or more erases
// finished in between); after.DiskActive above zero counts too (a delete is running AT the
// moment of the later reading, regardless of what DiskGen says — see its own comment on why
// parity cannot carry this under overlapping erases). Either DiskOK being false counts too, so a
// disk hiccup costs a discarded read rather than a chance of missing a cross-process erase. A
// caller holding work from before `before` must discard it when this returns true.
func EraseChanged(before, after EraseSnapshot) bool {
	if before.Gen != after.Gen {
		return true
	}
	if !before.DiskOK || !after.DiskOK {
		return true
	}
	if after.DiskActive > 0 {
		return true // a delete is running right now, somewhere sharing this disk file
	}
	return before.DiskGen != after.DiskGen
}

// sessionPrefixes is every namespace whose key carries a session id: StatePrefixes without the
// global ones.
func sessionPrefixes() []string {
	out := make([]string, 0, len(StatePrefixes))
	for _, p := range StatePrefixes {
		if !hasAnyPrefix(p, globalPrefixes) {
			out = append(out, p)
		}
	}
	return out
}

// EraseSession removes one session's data, for a host that erases the session. It returns how
// many disk rows went. It removes:
//   - the session's state keys, every thread included: in memory, in the writes still waiting for
//     the disk, and on disk (DeleteSessionState);
//   - its stash ownership records (OwnPrefix), and each rewind payload that no other session's
//     record names. A payload another session also stashed stays: it is that session's too;
//   - its sticky set.
//
// It does not remove the global namespaces (XResultPrefix, SweepExpandPrefix, and the offload
// recurrence marks): they are keyed by content, not by session, so a session's entries cannot be
// told apart. EraseAll removes them.
//
// The order is what makes it complete:
//  1. Memory and the pending writes go together, under the memory lock, so a concurrent Put
//     cannot add a pending write between the two.
//  2. It waits for a flush already running: that flush took its batch before step 1, and would
//     write the rows back after the delete.
//  3. It deletes the rows.
//  4. It repeats step 1 for the state keys. A LoadSession that started after step 1 read rows that
//     step 3 then deleted: if it put them in memory already, they go now; if not, the second
//     erase count makes it keep none of them (eraseGen).
//
// A request for the session that arrives during the erase is new traffic. What it writes before
// step 4 may go from memory, and a flush between steps 3 and 4 may still write it to disk, where
// the next LoadSession finds it. What it writes after step 4 stays, as in the host's own session
// store. No erased data comes back either way.
//
// The ownership records match by prefix (OwnPrefix + session + ":"), so the records of a session
// whose id continues the given one after a ':' go too, as DeleteSessionState documents for rows.
func (m *Memory) EraseSession(session string) (int64, error) {
	if m == nil || session == "" {
		return 0, nil
	}
	sp := sessionPrefixes()
	state := func(k string) bool { return boundaryOK(k, session, sp) }
	m.mu.Lock()
	m.dropLocked(m.sessionMatchLocked(session, state))
	m.forgetSessionLocked(session)
	d := m.disk
	m.mu.Unlock()
	if d == nil {
		return 0, nil
	}
	n, err := d.deleteSession(session)
	m.mu.Lock()
	m.dropLocked(state)
	m.forgetSessionLocked(session)
	m.mu.Unlock()
	return n, err
}

// sessionMatchLocked is the first pass's match for EraseSession: the session's state keys, its
// ownership records, and the payloads only it owns. The caller holds m.mu.
func (m *Memory) sessionMatchLocked(session string, state func(string) bool) func(string) bool {
	own := OwnPrefix + session + ":"
	mine := map[string]bool{} // payload keys this session's records name
	for k := range m.items {
		if strings.HasPrefix(k, own) {
			mine[k[len(own):]] = true
		}
	}
	if len(mine) > 0 {
		// A payload another session also owns stays. Its record is OwnPrefix + other + ":" + key,
		// and a key may hold ':', so test each of this session's keys as a suffix.
		for k := range m.items {
			if !strings.HasPrefix(k, OwnPrefix) || strings.HasPrefix(k, own) {
				continue
			}
			for p := range mine {
				if strings.HasSuffix(k, ":"+p) {
					delete(mine, p)
				}
			}
		}
	}
	return func(k string) bool {
		if state(k) || strings.HasPrefix(k, own) {
			return true
		}
		if !mine[k] {
			return false
		}
		el := m.items[k]
		return el != nil && el.Value.(*entry).stash
	}
}

// forgetSessionLocked ends the erased session's load marks and sticky set, and counts the erase,
// so a disk read that spans it keeps nothing. The caller holds m.mu.
func (m *Memory) forgetSessionLocked(session string) {
	m.eraseGen++
	m.unmarkLoaded(session)
	delete(m.loadFailedAt, session)
	delete(m.sticky, session)
}

// EraseGen implements EraseWatcher.
func (m *Memory) EraseSnapshot() EraseSnapshot {
	if m == nil {
		return EraseSnapshot{}
	}
	m.mu.Lock()
	gen := m.eraseGen
	d := m.disk
	m.mu.Unlock()
	if d == nil {
		return EraseSnapshot{Gen: gen, DiskOK: true} // nothing cross-process to miss
	}
	diskGen, active, ok := d.eraseMark()
	return EraseSnapshot{Gen: gen, DiskGen: diskGen, DiskActive: active, DiskOK: ok}
}

// deleteSession waits for a running flush, then deletes the session's rows. It marks the disk's
// erase state (Disk.startErase/finishErase) once before the delete and once after, so a
// cross-process LoadSession or getGlobal whose read overlaps ANY part of the delete — not only
// its end — sees DiskActive above zero, even with another erase (in this process or another)
// also in flight at the same time.
func (d *Disk) deleteSession(session string) (int64, error) {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()
	if err := d.startErase(); err != nil {
		d.fail("erasemark", err)
	}
	if d.afterEraseStart != nil {
		d.afterEraseStart()
	}
	defer func() {
		if err := d.finishErase(); err != nil {
			d.fail("erasemark", err)
		}
	}()
	return deleteSessionState(d.db, session, eraseDeleteTimeout)
}

// EraseAll removes everything this store holds, for a host that erases every session: every key in
// memory (state, rewind payloads, ownership and recurrence marks, the global namespaces), the
// pending writes, every row of the session_state table, the sticky sets and the diagnostic marks.
// It returns how many disk rows went. The order is EraseSession's, with step 4 for every key.
//
// On a hosted table it returns ErrHostedEraseAll and changes nothing: the table and its pending
// writes are shared by every tenant.
func (m *Memory) EraseAll() (int64, error) {
	if m == nil {
		return 0, nil
	}
	all := func(string) bool { return true }
	m.mu.Lock()
	d := m.disk
	if d != nil && d.hosted {
		m.mu.Unlock()
		return 0, ErrHostedEraseAll
	}
	m.dropLocked(all)
	m.forgetAllLocked()
	m.mu.Unlock()
	if d == nil {
		return 0, nil
	}
	n, err := d.deleteAll()
	m.mu.Lock()
	m.dropLocked(all)
	m.forgetAllLocked()
	m.mu.Unlock()
	return n, err
}

// forgetAllLocked is forgetSessionLocked for every session, plus the diagnostic marks. The caller
// holds m.mu.
func (m *Memory) forgetAllLocked() {
	m.eraseGen++
	clear(m.loadedAt)
	m.loadedOrder = nil
	clear(m.loadFailedAt)
	clear(m.sticky)
	clear(m.lostFrozen)
	m.lostOrder = nil
	clear(m.reclaimed)
	m.reclaimedOrder = nil
}

// deleteAll waits for a running flush, then empties the table. It marks the disk's erase state
// once before and once after, same as deleteSession — see that comment for why. A missing table
// is not an error.
func (d *Disk) deleteAll() (int64, error) {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()
	if err := d.startErase(); err != nil {
		d.fail("erasemark", err)
	}
	defer func() {
		if err := d.finishErase(); err != nil {
			d.fail("erasemark", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), eraseDeleteTimeout)
	defer cancel()
	res, err := d.db.ExecContext(ctx, `DELETE FROM session_state`)
	if err != nil && !strings.Contains(err.Error(), "no such table") {
		return 0, err
	}
	var n int64
	if err == nil {
		n, _ = res.RowsAffected()
	}
	return n, nil
}
