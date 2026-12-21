package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/rossoctl/accountant/host/snapshot"
	"github.com/rossoctl/context-guru/accrec"
)

// The format of the state and the rules for when it may be restored are accrec's (state.go). This
// file holds the file I/O: where the state goes, how it is written and when it is saved, now through
// accountant/host/snapshot's Save/Load (accountant#150 phase 5 item 2, context-guru#1599). That
// package fixes two bugs this file used to carry on its own:
//   - context-guru#1617: save() had no os.MkdirAll, so the first save failed when the state
//     directory did not exist yet. snapshot.Save creates it.
//   - context-guru#1618: restore's age check read the file's mtime (os.Stat's ModTime), not an
//     embedded timestamp, so a copy, a backup or a restore of the file corrupted the age it was
//     judged by. snapshot.Payload embeds SavedAt, and Payload.Age reads that, never the file's mtime.
const (
	accStateMaxAge    = accrec.StateMaxAge
	accStateEvery     = accrec.StateEvery
	accStateVersion   = accrec.StateVersion
	accThinkingMaxAge = accrec.ThinkingMaxAge
)

// lastSaved holds the bytes of the last payload written, so a save with no change skips the write.
// snapshot.Save has no such de-dup of its own (by design: it is one atomic write, not a policy), so
// the host keeps it, the same way save() always has.
type lastSaved struct {
	mu   sync.Mutex
	data []byte
}

// save writes the snapshot to path through snapshot.Save (a temp file in the same directory, synced,
// then a rename, so a crash mid-write leaves the old file; see accountant/host/snapshot's own doc).
// It writes nothing when the CONTENT equals the last payload written.
//
// The comparison deliberately leaves SavedAt out: it is now part of the file (context-guru#1618, so
// a restore's age comes from the content, not the file's mtime), and it differs on every call by
// construction, which would make every tick look "changed" and defeat this de-dup entirely. Content
// means State and Extra only, the two fields that actually describe the accounting state.
func (s *savingsTracker) save(path string) error {
	p, err := s.BuildPayload(time.Now())
	if err != nil {
		return err
	}
	content, err := json.Marshal(struct {
		State []byte                     `json:"state"`
		Extra map[string]json.RawMessage `json:"extra,omitempty"`
	}{p.State, p.Extra})
	if err != nil {
		return err
	}
	s.written.mu.Lock()
	defer s.written.mu.Unlock()
	if s.written.data != nil && bytes.Equal(s.written.data, content) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
	}
	if err := snapshot.Save(path, p); err != nil {
		return err
	}
	s.written.data = content
	return nil
}

// restore loads a snapshot saved by save. It fails open: a missing, stale or unreadable file is logged
// and the proxy starts with empty state, as before. It reports whether it restored the snapshot. The
// thinking counts are restored on their own: from a file up to accThinkingMaxAge old, and also when the
// snapshot is refused (accrec.Recorder.RestoreFrom holds the rules).
func (s *savingsTracker) restore(path string, now time.Time) bool {
	p, err := snapshot.Load(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("accountant: state file unreadable; starting empty", "path", path, "err", err)
		}
		return false
	}
	age := p.Age(now)
	if age > accThinkingMaxAge {
		slog.Info("accountant: state file is older than any cache entry; starting empty", "path", path, "age", age.Round(time.Second))
		return false
	}
	res := s.RestoreFrom(p, age, now)
	if res.ThinkingErr != nil {
		slog.Warn("accountant: thinking counts not restored", "path", path, "err", res.ThinkingErr)
	}
	if res.TooOld {
		slog.Info("accountant: state file is older than any cache entry; only the thinking counts are restored", "path", path, "age", age.Round(time.Second))
		return false
	}
	if res.Err != nil {
		slog.Warn("accountant: state not restored; starting empty", "path", path, "err", res.Err)
		return false
	}
	slog.Info("accountant: state restored", "path", path, "bytes", len(p.State))
	return true
}

// keepSaved saves the state every accStateEvery until stop is closed, then once more. It returns when done.
func (s *savingsTracker) keepSaved(path string, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(accStateEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-stop:
			if err := s.save(path); err != nil {
				slog.Warn("accountant: state not saved at shutdown", "path", path, "err", err)
			}
			return
		}
		if err := s.save(path); err != nil {
			slog.Warn("accountant: state not saved", "path", path, "err", err)
		}
	}
}
