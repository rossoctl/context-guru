package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Disk is the optional database copy of the SESSION STATE: the keys a session needs between turns
// (summary checkpoint, last billed input, freeze decisions and so on, see statePrefixes). It
// backs a Memory store; it is not a Store itself.
//
// How it works:
//   - Memory.Put hands each state key to enqueue. Enqueue only records the value in a map, so a
//     write adds no disk wait to the request. A flusher goroutine writes the map in ONE
//     transaction every flushEvery. Writes to one key inside that window collapse to the last.
//   - Nothing is read at startup. Memory.LoadSession reads ONE session's keys when a request for
//     that session finds no recent load in memory. Memory.Get reads one key of a global
//     namespace (cg:xres:, cg:swx:) on a miss, because those keys carry no session id.
//   - Two Disks on one *sql.DB (a host's old and new instance during a config reload) share a
//     sharedDB. When one closes, every Memory on the database loads each session again, so it
//     sees what the closed one wrote after that Memory's first load. A Put after Close flushes at once.
//   - Rows older than the retention are deleted by a sweep (open, then hourly).
//   - Rewind payloads (the stash) never reach this type: PutStash does not call enqueue, and
//     enqueue refuses every key outside statePrefixes.
//
// Fail open: every error is logged once per operation, counted, and otherwise ignored. A request never waits on
// a disk error. A crash loses at most flushEvery of writes; Close flushes the rest.
//
// Known limit: the data is not encrypted. The file is the host's (the dashboard database).
type Disk struct {
	db        *sql.DB
	metaOnly  bool
	hosted    bool
	retention time.Duration
	now       func() time.Time

	mu      sync.Mutex
	pending map[string]pendingRow
	// flushMu is held for the whole of Flush, so an erase can wait for a flush that already took
	// its batch: without it, the flush could write the erased rows back after the delete.
	flushMu sync.Mutex

	flushEvery  time.Duration
	loadTimeout time.Duration
	stop        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
	closed      atomic.Bool
	shared      *sharedDB
	logged      sync.Map // op -> struct{}: each distinct op is logged once
	errN        atomic.Int64
	// afterEraseStart, when set, runs in deleteSession/deleteAll right after the start bump of
	// the erase mark and before the delete itself. Tests only — lets a test run a concurrent
	// read's whole bracket while gen sits on its odd, mid-erase value, without a sleep.
	afterEraseStart func()
}

type pendingRow struct {
	val     []byte
	updated int64
}

// DefaultDiskRetention is how long a disk row lives after its last write: 30 days.
const DefaultDiskRetention = 720 * time.Hour

// DefaultStateTTL is the memory lifetime the proxy gives the state keys when the disk copy is on.
const DefaultStateTTL = 24 * time.Hour

const (
	defaultFlushEvery = time.Second
	sweepEvery        = time.Hour
	// defaultLoadTimeout bounds OpenDisk's schema step and each load. DiskOptions.LoadTimeout
	// overrides it for one Disk.
	defaultLoadTimeout = 3 * time.Second
	maxPending         = 50000
)

// DiskOptions configures OpenDisk. The zero value is "everything", 720 h.
type DiskOptions struct {
	// MetadataOnly keeps content keys (summary text, results, freeze decisions, held answers) off
	// the disk. Only the metadata keys are written.
	MetadataOnly bool
	// Hosted is the shared table of a multi-tenant proxy (#1104). It is always metadata-only, and
	// it refuses the namespaces with no session id in the key (globalPrefixes): their rows are
	// keyed by a content hash, so two tenants would share one row, and a tenant purge could not
	// find it. Those keys stay in memory, per tenant, as before.
	Hosted bool
	// Retention is how long a row lives after its last write. Zero => DefaultDiskRetention.
	Retention time.Duration
	// FlushEvery is how often pending writes go to the file. Zero => 1 s.
	FlushEvery time.Duration
	// LoadTimeout bounds OpenDisk's schema step and each read. Zero => 3 s. Tests on a loaded
	// machine set a long one. No production caller sets it.
	LoadTimeout time.Duration
}

// metadataPrefixes hold counts, hashes, ids, flags and verdicts: no transcript text and no model
// output text.
var metadataPrefixes = []string{
	BilledPrefix, BilledThreadPrefix, RatioThreadPrefix, OneHourStatePrefix, LenPrefix, TTLPrefix, SeenPrefix,
	SweepDropPrefix, SweepKeepPrefix, SweepExpandPrefix, RestorePrefix, UsagePrefix, ToolDeferPrefix,
	ToolSearchOffPrefix, KeptPrefix, LearnedPrefix,
}

// contentPrefixes hold text the proxy made or kept: the summary, extract_llm's rewrite, a frozen
// replacement, and the sweep's held answer.
var contentPrefixes = []string{
	SumPrefix, ResultPrefix, XResultPrefix, FrozenPrefix, SweepHeldPrefix,
}

// globalPrefixes carry no session id in the key, so LoadSession cannot find them.
// Memory.Get reads them from disk one key at a time.
var globalPrefixes = []string{XResultPrefix, SweepExpandPrefix, LearnedPrefix}

// StatePrefixes is every namespace the disk copy can hold. It is also the set that takes the
// state lifetime in memory (Options.StateTTLSeconds).
var StatePrefixes = append(append([]string{}, metadataPrefixes...), contentPrefixes...)

func hasAnyPrefix(key string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func isStateKey(key string) bool { return hasAnyPrefix(key, StatePrefixes) }

func (d *Disk) allowed(key string) bool {
	if d.hosted && hasAnyPrefix(key, globalPrefixes) {
		return false
	}
	if d.metaOnly {
		return hasAnyPrefix(key, metadataPrefixes)
	}
	return isStateKey(key)
}

func (d *Disk) prefixes() []string {
	if d.metaOnly {
		return metadataPrefixes
	}
	return StatePrefixes
}

// OpenDisk makes a Disk over db, a database the HOST owns and keeps open: in the proxy, the
// dashboard's. The state lives in its own table, session_state, which OpenDisk creates when it is
// missing, so an older dashboard database gets it on the first open. Disk never closes db and
// never touches another table.
//
// It uses db's own connection pool, so SQLite serializes this writer and the host's in the same
// process. The flush is one short transaction. A non-nil error means the caller runs memory only.
func OpenDisk(db *sql.DB, o DiskOptions) (*Disk, error) {
	if db == nil {
		return nil, fmt.Errorf("session state: no database")
	}
	lt := o.LoadTimeout
	if lt <= 0 {
		lt = defaultLoadTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), lt)
	defer cancel()
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS session_state (key BLOB PRIMARY KEY, val BLOB NOT NULL, updated INTEGER NOT NULL) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS session_state_updated ON session_state(updated)`,
		`CREATE TABLE IF NOT EXISTS erase_marks (id INTEGER PRIMARY KEY CHECK (id = 0), gen INTEGER NOT NULL, active INTEGER NOT NULL)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return nil, err
		}
	}
	ret := o.Retention
	if ret <= 0 {
		ret = DefaultDiskRetention
	}
	fe := o.FlushEvery
	if fe <= 0 {
		fe = defaultFlushEvery
	}
	d := &Disk{
		db: db, metaOnly: o.MetadataOnly || o.Hosted, hosted: o.Hosted, retention: ret, now: time.Now,
		pending: map[string]pendingRow{}, flushEvery: fe, loadTimeout: lt,
		stop: make(chan struct{}), done: make(chan struct{}), shared: acquireShared(db),
	}
	d.sweep()
	go d.run()
	return d, nil
}

// DeleteTenantState deletes every session-state row of one hosted tenant (#1104): in each
// namespace, the keys that start with the tenant-scoped session id "<tenant>:" (session.Scoped).
// The range is "<tenant>:" up to "<tenant>;", so tenant "t1" never takes the rows of "t10". The
// host calls it when it purges a tenant. The namespaces with no session id in the key (the
// global ones) carry no tenant and stay. A missing table is not an error. It returns the rows
// deleted.
func DeleteTenantState(ctx context.Context, db *sql.DB, tenantID string) (int64, error) {
	if db == nil || tenantID == "" {
		return 0, nil
	}
	var n int64
	for _, p := range StatePrefixes {
		if hasAnyPrefix(p, globalPrefixes) {
			continue
		}
		lo := p + tenantID + ":"
		hi := p + tenantID + ";" // ':' + 1
		res, err := db.ExecContext(ctx, `DELETE FROM session_state WHERE key >= ? AND key < ?`, []byte(lo), []byte(hi))
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return n, nil
			}
			return n, err
		}
		c, _ := res.RowsAffected()
		n += c
	}
	return n, nil
}

// TenantStateRows counts the rows DeleteTenantState would delete.
func TenantStateRows(ctx context.Context, db *sql.DB, tenantID string) (int64, error) {
	if db == nil || tenantID == "" {
		return 0, nil
	}
	var n int64
	for _, p := range StatePrefixes {
		if hasAnyPrefix(p, globalPrefixes) {
			continue
		}
		var c int64
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_state WHERE key >= ? AND key < ?`,
			[]byte(p+tenantID+":"), []byte(p+tenantID+";")).Scan(&c)
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return n, nil
			}
			return n, err
		}
		n += c
	}
	return n, nil
}

// DeleteSessionState deletes one session's rows from db's session_state table (every thread, and
// the drop records). The host calls it when it deletes or archives the session. A missing table is
// not an error. Rows of a session whose id continues the given one after a ':' go too: the key
// format cannot tell them apart, and state is rebuilt from traffic.
func DeleteSessionState(db *sql.DB, session string) (int64, error) {
	return deleteSessionState(db, session, defaultLoadTimeout)
}

// deleteSessionState is DeleteSessionState with its time limit. EraseSession gives it the erase's.
func deleteSessionState(db *sql.DB, session string, timeout time.Duration) (int64, error) {
	if db == nil || session == "" {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var n int64
	for _, p := range StatePrefixes {
		if hasAnyPrefix(p, globalPrefixes) {
			continue
		}
		lo := p + session
		rows, err := db.QueryContext(ctx, `SELECT key FROM session_state WHERE key >= ? AND key < ?`,
			[]byte(lo), []byte(lo+"\xff"))
		if err != nil {
			if strings.Contains(err.Error(), "no such table") {
				return n, nil
			}
			return n, err
		}
		var del [][]byte
		for rows.Next() {
			var k []byte
			if rows.Scan(&k) == nil && boundaryOK(string(k), session, []string{p}) {
				del = append(del, k)
			}
		}
		// A scan that fails midway deletes less than it found; the caller must hear about
		// the failure rather than take the partial delete for the whole one (#772).
		if err := rows.Err(); err != nil {
			rows.Close()
			return n, err
		}
		rows.Close()
		for _, k := range del {
			if _, err := db.ExecContext(ctx, `DELETE FROM session_state WHERE key = ?`, k); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// Errors reports how many disk operations failed since open.
func (d *Disk) Errors() int64 { return d.errN.Load() }

func (d *Disk) fail(op string, err error) {
	d.errN.Add(1)
	if _, seen := d.logged.LoadOrStore(op, struct{}{}); !seen {
		slog.Warn("context-guru: session state disk error; continuing with memory only for what fails",
			"op", op, "err", err)
	}
}

// enqueue records a state write for the next flush. It never blocks on the disk. late is true
// when the Disk is closed, so no flusher runs: the caller calls flushClosed, without its lock.
func (d *Disk) enqueue(key string, val []byte, now time.Time) (late bool) {
	if d == nil || !d.allowed(key) {
		return false
	}
	cp := append([]byte(nil), val...)
	d.mu.Lock()
	// At the cap a NEW key is dropped, but an update to a key already waiting is kept: otherwise
	// the flush would write the older value.
	if _, waiting := d.pending[key]; waiting || len(d.pending) < maxPending {
		d.pending[key] = pendingRow{val: cp, updated: now.UnixMilli()}
	}
	d.mu.Unlock()
	// After the write to pending: if Close set closed later, its last flush takes this row.
	return d.closed.Load()
}

func (d *Disk) run() {
	defer close(d.done)
	flush := time.NewTicker(d.flushEvery)
	sweep := time.NewTicker(sweepEvery)
	defer flush.Stop()
	defer sweep.Stop()
	for {
		select {
		case <-flush.C:
			d.Flush()
		case <-sweep.C:
			d.sweep()
		case <-d.stop:
			d.Flush()
			return
		}
	}
}

// Flush writes the pending rows now, in one transaction.
func (d *Disk) Flush() {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()
	d.mu.Lock()
	batch := d.pending
	d.pending = map[string]pendingRow{}
	d.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		d.fail("begin", err)
		return
	}
	st, err := tx.PrepareContext(ctx, `INSERT INTO session_state(key,val,updated) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET val=excluded.val, updated=excluded.updated`)
	if err != nil {
		_ = tx.Rollback()
		d.fail("prepare", err)
		return
	}
	defer st.Close()
	for k, r := range batch {
		if _, err := st.ExecContext(ctx, []byte(k), r.val, r.updated); err != nil {
			_ = tx.Rollback()
			d.fail("write", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		d.fail("commit", err)
	}
}

func (d *Disk) sweep() { d.sweepAt(d.now()) }

func (d *Disk) sweepAt(now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cut := now.Add(-d.retention).UnixMilli()
	if _, err := d.db.ExecContext(ctx, `DELETE FROM session_state WHERE updated < ?`, cut); err != nil {
		d.fail("sweep", err)
	}
}

// Close flushes pending rows and stops the flusher. It does NOT close the database: the host owns
// it. Safe to call twice.
func (d *Disk) Close() error {
	if d == nil {
		return nil
	}
	var err error
	d.closeOnce.Do(func() {
		d.closed.Store(true)
		close(d.stop)
		<-d.done
		// The last flush is in the file: every other Memory on this database reads its sessions
		// again. After the bump, so a reader that missed the rows sees the bump.
		d.shared.closes.Add(1)
		releaseShared(d.db)
	})
	return err
}

// flushClosed writes the rows a Put sent to this Disk after Close, and tells the other Memories
// on the database to read again. A draining request writes to the Disk after its host closed it.
func (d *Disk) flushClosed() {
	d.Flush()
	d.shared.closes.Add(1)
	// The last Close released d.shared, and a Disk opened since then has a new one.
	sharedMu.Lock()
	s := sharedDBs[d.db]
	sharedMu.Unlock()
	if s != nil && s != d.shared {
		s.closes.Add(1)
	}
}

// sharedDB is the state that every Disk on one *sql.DB shares in this process. A host that runs
// two Memories on one database (an old plugin instance that drains and a new one after a config
// reload) gives each its own Disk.
type sharedDB struct {
	refs int
	// closes counts each Close of a Disk on this database, and each flush after that Close. A
	// Memory clears its load marks when it changes: the closed Disk wrote rows that a load in
	// another Memory did not read.
	closes atomic.Uint64
}

var (
	sharedMu  sync.Mutex
	sharedDBs = map[*sql.DB]*sharedDB{}
)

func acquireShared(db *sql.DB) *sharedDB {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	s := sharedDBs[db]
	if s == nil {
		s = &sharedDB{}
		sharedDBs[db] = s
	}
	s.refs++
	return s
}

func releaseShared(db *sql.DB) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if s := sharedDBs[db]; s != nil {
		if s.refs--; s.refs <= 0 {
			delete(sharedDBs, db)
		}
	}
}

type diskRow struct {
	key string
	val []byte
}

// loadSession returns the stored rows of one session: every state key whose session part is
// session, on any thread. It may also return a key of a session whose id starts with this one
// (for example "a:b" for "a"): those rows are real state of another session and restoring them
// is harmless.
func (d *Disk) loadSession(session string) ([]diskRow, bool) {
	if session == "" {
		return nil, true
	}
	var (
		conds []string
		args  []any
	)
	for _, p := range d.prefixes() {
		if hasAnyPrefix(p, globalPrefixes) {
			continue
		}
		lo := p + session
		conds = append(conds, "(key >= ? AND key < ?)")
		args = append(args, []byte(lo), []byte(lo+"\xff"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), d.loadTimeout)
	defer cancel()
	rows, err := d.db.QueryContext(ctx, `SELECT key, val FROM session_state WHERE `+strings.Join(conds, " OR "), args...)
	if err != nil {
		d.fail("load", err)
		return nil, false
	}
	defer rows.Close()
	var out []diskRow
	for rows.Next() {
		var k, v []byte
		if err := rows.Scan(&k, &v); err != nil {
			d.fail("scan", err) // a corrupt row: skip it, keep the rest (not a failed load)
			continue
		}
		key := string(k)
		if !boundaryOK(key, session, d.prefixes()) {
			continue
		}
		out = append(out, diskRow{key: key, val: v})
	}
	if err := rows.Err(); err != nil {
		d.fail("load", err)
		return out, false
	}
	return out, true
}

// boundaryOK checks the byte after the session id. Keys continue with ":" (id), "\x00" (thread),
// "\x01" or "\x02" (sweep drop records), or end there.
func boundaryOK(key, session string, prefixes []string) bool {
	for _, p := range prefixes {
		if !strings.HasPrefix(key, p+session) {
			continue
		}
		rest := key[len(p)+len(session):]
		if rest == "" {
			return true
		}
		switch rest[0] {
		case ':', 0, 1, 2:
			return true
		}
	}
	return false
}

func (d *Disk) isGlobal(key string) bool { return d.allowed(key) && hasAnyPrefix(key, globalPrefixes) }

// erase_marks holds two counters every process sharing this database file can see, the
// cross-process mirror of Memory.eraseGen (#1572 finding 1): eraseGen lives in one process's own
// memory, so a LoadSession or getGlobal in another process reading the SAME disk cannot tell
// that this process's EraseSession or EraseAll just ran, or is running right now.
//
// gen counts FINISHED erases: deleteSession and deleteAll's startErase/finishErase pair bumps it
// once, in finishErase, each time a delete completes. active counts STARTED-BUT-NOT-FINISHED
// erases, across every process: startErase increments it, finishErase decrements it. A reader
// bracketing its own read with two eraseMark calls (see EraseChanged) discards when the LATER
// reading's active is above zero (a delete is running right now) or when gen moved (one or more
// finished during the read).
//
// A single parity bit on gen (odd = "a delete is running") was tried first and reviewed off
// (#1801, round 2): two erases overlapping across processes — a second one STARTING while the
// first is still deleting — flips gen back to even, so a read inside both windows would see "even,
// unchanged" and install the rows the first erase is deleting. A separate active counter does not
// have that failure mode: it only reaches zero when every MARKED started erase has also
// finished. A startErase write can itself fail (see finishErase's own comment on the clamp this
// leaves it needing).
//
// Like eraseGen, both counters are ONE for every erase, not one per session: a LoadSession in
// flight for session A is discarded by an unrelated erase of session B exactly as it already is,
// in-process, by eraseGen. The caller holds flushMu (deleteSession and deleteAll do), so each
// mark and the delete between them commit relative to a flush the same way the delete itself
// always has.

// startErase increments erase_marks.active by one: a delete is now running. The caller holds
// flushMu.
func (d *Disk) startErase() error {
	ctx, cancel := context.WithTimeout(context.Background(), eraseDeleteTimeout)
	defer cancel()
	_, err := d.db.ExecContext(ctx, `INSERT INTO erase_marks(id, gen, active) VALUES (0, 0, 1)
		ON CONFLICT(id) DO UPDATE SET active = erase_marks.active + 1`)
	return err
}

// finishErase decrements erase_marks.active by one (never below zero) and increments gen by
// one: this delete is done. The caller holds flushMu.
//
// Clamped at zero because startErase's own write can fail (a transient disk error; startErase is
// fail-open, same as the delete it brackets), and finishErase still runs regardless — unclamped,
// that pairs a decrement with no matching increment, drives active negative, and the deficit
// never repairs itself: every later erase's in-flight window would read a lower, eventually
// non-positive active, silently weakening or killing the "a delete is running" signal for good
// (#1801 review, round 3). The INSERT branch, which only runs when a row does not exist yet —
// exactly the state a failed startErase leaves it in — writes active 0 for the same reason, not
// -1.
func (d *Disk) finishErase() error {
	ctx, cancel := context.WithTimeout(context.Background(), eraseDeleteTimeout)
	defer cancel()
	_, err := d.db.ExecContext(ctx, `INSERT INTO erase_marks(id, gen, active) VALUES (0, 1, 0)
		ON CONFLICT(id) DO UPDATE SET gen = erase_marks.gen + 1, active = MAX(erase_marks.active - 1, 0)`)
	return err
}

// eraseMark reads the current erase_marks row's gen and active (both 0 if no erase has ever
// run). ok is false on a disk error, which a caller bracketing a read with two eraseMark calls
// must treat like "it changed": a hiccup costs a discarded read, not a chance of installing
// erased data.
func (d *Disk) eraseMark() (gen, active int64, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), d.loadTimeout)
	defer cancel()
	err := d.db.QueryRowContext(ctx, `SELECT gen, active FROM erase_marks WHERE id = 0`).Scan(&gen, &active)
	if err == sql.ErrNoRows {
		return 0, 0, true
	}
	if err != nil {
		d.fail("erasemark", err)
		return 0, 0, false
	}
	return gen, active, true
}

// get reads one key.
func (d *Disk) get(key string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), d.loadTimeout)
	defer cancel()
	d.mu.Lock()
	if r, ok := d.pending[key]; ok {
		d.mu.Unlock()
		return r.val, true
	}
	d.mu.Unlock()
	var v []byte
	err := d.db.QueryRowContext(ctx, `SELECT val FROM session_state WHERE key = ?`, []byte(key)).Scan(&v)
	if err == sql.ErrNoRows {
		return nil, false
	}
	if err != nil {
		d.fail("get", err)
		return nil, false
	}
	return v, true
}

// SessionLoader is an OPTIONAL Store capability: restoring one session's state from the disk copy
// into memory. apply calls it once per request, before the pipeline reads the store. A store
// without a disk copy does not implement it, or does nothing.
type SessionLoader interface {
	LoadSession(session string)
}

// LoadSession restores a session's state keys from disk when memory has no recent load of that
// session. See SessionLoader. One disk read per session per state lifetime, and one more after
// any Disk on the same database closes (see sharedDB.closes). A key this store wrote is not
// overwritten; a key an earlier load read is.
func (m *Memory) LoadSession(session string) {
	if m == nil || session == "" {
		return
	}
	m.mu.Lock()
	d := m.disk
	if d == nil {
		m.mu.Unlock()
		return
	}
	now := m.now()
	life := m.stateTTL
	if life <= 0 {
		life = m.ttl
	}
	// Read before the disk read below, so a Close that lands during the read moves it again.
	if c := d.shared.closes.Load(); c != m.loadedCloses {
		clear(m.loadedAt)
		m.loadedOrder = m.loadedOrder[:0]
		m.loadedCloses = c
	}
	if at, ok := m.loadedAt[session]; ok && now.Sub(at) < life {
		m.loadedAt[session] = now // sliding, like the entries it covers
		m.mu.Unlock()
		return
	}
	// A read failed lately: do not pay the read timeout again on every request.
	if at, ok := m.loadFailedAt[session]; ok && now.Sub(at) < loadRetryAfter {
		m.mu.Unlock()
		return
	}
	m.markLoaded(session, now)
	gen := m.eraseGen
	m.mu.Unlock()

	// before/after bracket the disk read with the one erase signal every process sharing this
	// database file can see (#1572 finding 1: eraseGen lives in this process's own memory, so an
	// erase another process ran, or one still running here, would otherwise be invisible).
	preDiskGen, preDiskActive, preOK := d.eraseMark()
	before := EraseSnapshot{Gen: gen, DiskGen: preDiskGen, DiskActive: preDiskActive, DiskOK: preOK}
	rows, ok := d.loadSession(session) // outside the lock: this is a disk read
	if m.afterLoadRead != nil {
		m.afterLoadRead()
	}
	postDiskGen, postDiskActive, postOK := d.eraseMark()
	if !ok {
		// A failed read must not block a retry for a whole lifetime, so the mark goes (from the
		// order list too, or a failing disk would grow it by one per request). It does block a
		// retry for loadRetryAfter, so a hanging disk costs one timeout per session per minute.
		m.mu.Lock()
		m.unmarkLoaded(session)
		if len(m.loadFailedAt) >= maxLoaded {
			clear(m.loadFailedAt) // bounded; a cleared mark costs one early retry
		}
		m.loadFailedAt[session] = m.now()
		m.mu.Unlock()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	after := EraseSnapshot{Gen: m.eraseGen, DiskGen: postDiskGen, DiskActive: postDiskActive, DiskOK: postOK}
	if EraseChanged(before, after) {
		// An erase ran, or was running, during the read: the rows may be the erased ones. Keep
		// none, and let the session's next request read the disk again.
		m.unmarkLoaded(session)
		return
	}
	for _, r := range rows {
		if el, ok := m.items[r.key]; ok && !m.now().After(el.Value.(*entry).expires) && !el.Value.(*entry).fromDisk {
			continue // this store wrote it: memory is newer than disk
		}
		m.putLocked(r.key, r.val)
		if el, ok := m.items[r.key]; ok {
			el.Value.(*entry).fromDisk = true
		}
	}
}

// maxLoaded bounds the loaded-session record, like noteLost bounds its marks: past it the OLDEST
// id is dropped on insert. A dropped id costs one more disk read when that session returns.
const maxLoaded = 4096

// markLoaded records a load. The caller holds m.mu. No scan: eviction pops the oldest id.
func (m *Memory) markLoaded(session string, now time.Time) {
	if _, ok := m.loadedAt[session]; !ok {
		for len(m.loadedAt) >= maxLoaded && len(m.loadedOrder) > 0 {
			oldest := m.loadedOrder[0]
			m.loadedOrder = m.loadedOrder[1:]
			delete(m.loadedAt, oldest)
		}
		m.loadedOrder = append(m.loadedOrder, session)
	}
	m.loadedAt[session] = now
}

// unmarkLoaded forgets a session's load mark. The caller holds m.mu. It scans the order list, on
// the failure path only.
func (m *Memory) unmarkLoaded(session string) {
	delete(m.loadedAt, session)
	for i, k := range m.loadedOrder {
		if k == session {
			m.loadedOrder = append(m.loadedOrder[:i], m.loadedOrder[i+1:]...)
			break
		}
	}
}

// loadRetryAfter is the pause before a session whose disk read failed is read again.
const loadRetryAfter = time.Minute

// AttachDisk makes d the write-through copy of this store's state. Call it once, before serving.
func (m *Memory) AttachDisk(d *Disk) {
	m.mu.Lock()
	m.disk = d
	m.mu.Unlock()
}

// getGlobal is Get's disk fallback for the namespaces with no session id in the key.
func (m *Memory) getGlobal(key string) ([]byte, bool) {
	m.mu.Lock()
	d := m.disk
	gen := m.eraseGen
	m.mu.Unlock()
	if d == nil || !d.isGlobal(key) {
		return nil, false
	}
	// before/after are getGlobal's own #1572-finding-1 bracket: see LoadSession's comment on why
	// eraseGen alone misses an erase another process ran, or one still running here.
	preDiskGen, preDiskActive, preOK := d.eraseMark()
	before := EraseSnapshot{Gen: gen, DiskGen: preDiskGen, DiskActive: preDiskActive, DiskOK: preOK}
	v, ok := d.get(key)
	if !ok {
		return nil, false
	}
	postDiskGen, postDiskActive, postOK := d.eraseMark()
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, live := m.items[key]; live && !m.now().After(el.Value.(*entry).expires) {
		return el.Value.(*entry).payload, true // another goroutine wrote it meanwhile
	}
	after := EraseSnapshot{Gen: m.eraseGen, DiskGen: postDiskGen, DiskActive: postDiskActive, DiskOK: postOK}
	if EraseChanged(before, after) {
		return nil, false // an erase ran, or was running, during the read: the value may be erased
	}
	m.putLocked(key, v)
	return v, true
}

// DropPrefix removes every key that starts with prefix from memory, and every write of such a key
// still waiting for the disk. The rows already on disk are the caller's to delete (a purge). It
// returns how many keys left memory.
func (m *Memory) DropPrefix(prefix string) int {
	if m == nil || prefix == "" {
		return 0
	}
	m.mu.Lock()
	n := m.dropLocked(func(k string) bool { return strings.HasPrefix(k, prefix) })
	m.mu.Unlock()
	return n
}

// dropLocked removes every key that match accepts from memory, and every write of such a key still
// waiting for the disk. The caller holds m.mu; the pending map is cleared under it, so a Put
// (which enqueues under m.mu) cannot slip a write between the two. It returns how many keys left
// memory.
func (m *Memory) dropLocked(match func(string) bool) int {
	n := 0
	for k, el := range m.items {
		if match(k) {
			// Not m.remove: that books a pinned key as LOST and a payload as EXPIRED, and a purge
			// is neither.
			e := el.Value.(*entry)
			if e.pinned {
				m.pinnedN--
			}
			if e.stash {
				m.stashN--
				m.stashBytes -= int64(len(e.payload))
			}
			m.ll.Remove(el)
			delete(m.items, k)
			n++
		}
	}
	if d := m.disk; d != nil {
		d.mu.Lock()
		for k := range d.pending {
			if match(k) {
				delete(d.pending, k)
			}
		}
		d.mu.Unlock()
	}
	return n
}
