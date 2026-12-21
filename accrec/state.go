package accrec

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/rossoctl/accountant/host/record"
	"github.com/rossoctl/accountant/host/snapshot"
)

// A thread's state lives in memory in the library. Without a save, every restart drops the active
// changes of every live session: the next request of each one is priced as an estimate (context-guru#768,
// major 2). The snapshot holds hashes and sizes, no message text (accountant persist.go).
// This file holds the format and the rules of that state, now accountant/host/snapshot's Payload
// (accountant#150 phase 5 item 2, context-guru#1599). The host reads and writes the file through
// that package's Save/Load/Keep (see proxy/accountant_state.go).
//
// NAMED BEHAVIOR CHANGE: the on-disk file shape changes with this move (the StateFile wrapper this
// file used to define is gone; a host now writes snapshot.Payload's own JSON: savedAt/format/
// state/extra). A file saved by the previous format fails Payload's own json.Unmarshal (or, if it
// happens to parse as a Payload with Format 0, fails the version check below, since the old format's
// cgStateVersion lived at Payload's own top level, not inside it), so a running process crossing this
// upgrade cold-starts once on its first restart after the switch: the next request of each live
// session is priced as an estimate again, exactly as a first-ever start is today, self-healing from
// there. Same one-time tradeoff Cortex already accepted for the same move (cortex#2325).
const (
	// StateMaxAge is how old a snapshot may be and still be restored. No cache entry outlives the longest
	// TTL (1h), so an older snapshot holds only expired state.
	StateMaxAge = time.Hour
	// StateEvery is how often a host should save the state while running, so a kill -9 or a crash loses minutes, not all.
	StateEvery = time.Minute
	// StateVersion is the version of the host's own part of the state: how accwire hashes a body. Change it
	// whenever that hash changes. The library snapshot has its own version inside. A file with another version is
	// ignored (issue #917). Version 1 was the unwrapped library snapshot, so a file from before the wrap fails the
	// check too. Version 2 is the wrap with the hash that leaves out cache marks, nested ones included. This is
	// snapshot.Payload's own Format field: the package round-trips it and never reads it itself (see its doc).
	StateVersion = 2
	// ThinkingMaxAge is how old a state file may be and still give back its thinking counts. A count is
	// keyed by a signature's hash, not by a time, and a block can come back long after its cache entry expired
	// (it is billed as fresh input then), so the counts outlive the snapshot's hour.
	ThinkingMaxAge = 24 * time.Hour
)

// The Extra keys a host's Payload carries, beside the library's own State blob.
const (
	extraThinking = "thinking"
	extraSiblings = "siblings"
)

// BuildPayload returns the snapshot.Payload a host writes to its state file: the library's own blob
// (Trackers.Snapshot) as State, this proxy's own hash-scheme version as Format, and the thinking-
// count table and the sibling-store export under Extra. now is the host's own clock: the sibling
// store leaves out an entry that no breakpoint could credit any more, and is also the payload's own
// SavedAt, which a restore's age check reads back (snapshot.Payload.Age) instead of the file's mtime
// (context-guru#1618).
func (s *Recorder) BuildPayload(now time.Time) (snapshot.Payload, error) {
	snap, err := s.Trackers.Snapshot()
	if err != nil {
		return snapshot.Payload{}, err
	}
	thinking, err := json.Marshal(s.Thinking)
	if err != nil {
		return snapshot.Payload{}, err
	}
	sibs, err := json.Marshal(s.Siblings.Export(now))
	if err != nil {
		return snapshot.Payload{}, err
	}
	return snapshot.Payload{
		SavedAt: now,
		Format:  StateVersion,
		State:   snap,
		Extra:   map[string]json.RawMessage{extraThinking: thinking, extraSiblings: sibs},
	}, nil
}

// RestoreResult is what RestoreFrom did, for the host to log. It fails open: Restored is false for a
// state it could not use, and the host starts with empty state.
type RestoreResult struct {
	// Restored is true when the snapshot was loaded.
	Restored bool
	// ThinkingErr is set when the thinking counts were bad. They only refine a price, so the snapshot is still read.
	ThinkingErr error
	// TooOld is true when the snapshot was older than StateMaxAge: only the thinking counts were restored.
	TooOld bool
	// Err is why the state was not restored, when it was not and TooOld is false.
	Err error
}

// RestoreFrom loads a snapshot.Payload BuildPayload made (snapshot.Load's own return). age is how old
// the payload's content is (p.Age(now), from its embedded SavedAt, not the file's mtime); the host
// checks it against ThinkingMaxAge before it even calls this (see proxy/accountant_state.go's
// restore). now is the host's own clock at the restore: the sibling store drops an entry that expired
// between the save and now. The thinking counts are restored on their own: from a payload up to
// ThinkingMaxAge old, and also when the snapshot is refused for being too old (but not when the
// Format itself does not match: a mismatched hash scheme makes the thinking table's own keys
// untrustworthy too, the same rule the previous StateFile-based format kept).
func (s *Recorder) RestoreFrom(p snapshot.Payload, age time.Duration, now time.Time) RestoreResult {
	var res RestoreResult
	if p.Format != StateVersion {
		res.Err = errors.New("state file has proxy version " + strconv.Itoa(p.Format) + ", this proxy uses " + strconv.Itoa(StateVersion))
	}
	if res.Err == nil {
		if raw, ok := p.Extra[extraThinking]; ok && len(raw) > 0 {
			// The counts only refine a price, so a bad table is dropped, and the snapshot is still read.
			if terr := json.Unmarshal(raw, s.Thinking); terr != nil {
				res.ThinkingErr = terr
			}
		}
	}
	if res.Err == nil && age > StateMaxAge {
		res.TooOld = true
		return res
	}
	if res.Err == nil {
		res.Err = s.Trackers.Restore(p.State)
	}
	if res.Err == nil {
		if raw, ok := p.Extra[extraSiblings]; ok && len(raw) > 0 {
			// A bad store only costs the sibling facts: a lower saving, the safe direction. The snapshot is still read.
			var in map[string]map[string]record.SiblingWire
			if json.Unmarshal(raw, &in) == nil {
				s.Siblings.Import(in, now)
			}
		}
	}
	res.Restored = res.Err == nil
	return res
}
