// Package store persists app data in bytdb — an embedded, pure-Go relational
// engine over a single ordered keyspace (SQLite's niche, no cgo). The demo
// schema is a single "visits" table.
//
// Two latency measures shape this package (see bench_test.go):
//
//   - A durable commit fsyncs, costing ~5ms — so visits are not written on
//     the caller's goroutine. RecordVisit enqueues to a single writer
//     goroutine that folds queued visits into one transaction: one fsync
//     amortized over up to maxBatch rows.
//
//   - Counting by scanning is O(rows) — so the count lives in an atomic,
//     seeded from the id sequence at Open and bumped as visits are accepted.
//
//     RecordVisit ──> msgCh ──> writer goroutine ──> one Txn per batch ──> fsync
//     VisitCount  ──> atomic load (no engine touch)
//
// # Retention
//
// The table keeps the newest maxVisits visits (see Open). Ids are issued in
// order, so the visits to drop are always a range at the low end of the
// primary key, and finding them takes neither an index nor a count:
//
//	id:  1 ............ last-max │ last-max+1 ............ last
//	     └────── pruned ───────┘ └──────── kept ─────────────┘
//
// Each batch prunes in the transaction that inserts it. That costs no extra
// fsync, and a crash cannot leave one done without the other. Capping by number
// rather than by age bounds the table whatever the traffic, and needs no timer
// to expire visits while the app is idle.
//
// VisitCount is unaffected: it counts every visit ever recorded, not the rows
// that remain. The id sequence survives pruning and has no gaps, so its last
// value is that total.
//
// Deleting a row does not shrink the file. bytdb is log-structured, so a delete
// is one more record, and only compaction reclaims space (see compactLargeLog).
//
// # Write mode
//
// bytdb v0.7.0 added an opt-in concurrent-write mode
// (bytdb.WithConcurrentWrites): parallel writers on COW snapshots validated
// at commit, instead of one writer lock. This package deliberately stays on
// the default single-writer mode. OCC relieves contention between writers,
// and the design above has exactly one — so there is nothing to relieve, and
// two costs land instead (both measured in bench_test.go):
//
//   - Per-commit snapshot and validation overhead with no offsetting win.
//   - Sequence draws go non-transactional in that mode, so the NextSeq calls
//     inside commitBatch stop riding the batch transaction and commit
//     separately (in blocks of 32). A 256-row batch then costs ~9 durable
//     commits instead of 1 — measured 13µs/visit → 99µs/visit.
//
// It would also break the count: those draws leave gaps, and the sequence is
// only a total because in the default mode it has none.
//
// Batching, not parallelism, is what this workload needs: the cost is the
// fsync, and only amortizing it across rows removes it. Revisit the mode if
// independent writers ever contend here (e.g. several unrelated tables).
package store

import (
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/logger"
	"github.com/rohanthewiz/serr"
)

// Option re-exports the underlying engine option type so callers can tune the
// engine (e.g. bytdb.WithSyncNever() for benchmarks/bulk loads) without
// importing btypedb themselves.
type Option = btypedb.Option

const (
	visitsTable = "visits"
	// visitSeq is a bytdb named sequence: monotonic ids without us having to
	// read-modify-write a counter row (the engine owns the atomicity). The
	// writer allocates from it inside the batch transaction, so the sequence
	// bump and the inserts share a single commit.
	visitSeq = "visit_id"

	// queueDepth bounds memory while the writer is mid-commit: a durable
	// batch fsync takes ~5ms, and 1024 slots comfortably hold what arrives
	// in that window (measured sustained durable throughput is ~69k
	// visits/sec) before RecordVisit starts shedding.
	queueDepth = 1024

	// maxBatch caps rows per transaction so one commit's fsync is amortized
	// widely, without letting a single transaction grow unboundedly under
	// sustained load.
	maxBatch = 256

	// pruneChunk caps the visits deleted per transaction. A batch never gets
	// near it, since it only has to make room for itself. It matters at Open,
	// where the backlog can be a whole database (first run with a cap, or a
	// lowered one), and one transaction holding all of it would be unbounded.
	pruneChunk = 10_000

	// compactAtOpen is the log size from which Open compacts. It matches the
	// engine's own minimum for automatic compaction (see compactLargeLog).
	compactAtOpen = 32 << 20
)

// KeepAll, as Open's maxVisits, turns retention off.
const KeepAll = 0

// Visit is one recorded page view, decoded from a visits row.
type Visit struct {
	ID   int64
	At   time.Time
	Path string
}

// pendingVisit is a visit accepted but not yet committed. The timestamp is
// stamped at accept time (not commit time) so batching never skews it; the id
// is allocated by the writer inside the batch transaction.
type pendingVisit struct {
	atMicros int64
	path     string
}

// flushReq is a barrier message: the writer closes it once every message
// enqueued before it has been committed. FIFO channel order is what makes
// that guarantee hold.
type flushReq chan struct{}

// stopMsg tells the writer to commit what it holds and exit.
type stopMsg struct{}

// Store wraps the bytdb engine behind app-level methods so handlers never
// touch tables or column names directly.
type Store struct {
	eng       *bytdb.Engine
	maxVisits int64 // visits kept; KeepAll (or less) keeps every one

	// visitCount is the number of visits ever recorded, pruned ones included:
	// seeded from the id sequence at Open, incremented when a visit is
	// accepted, decremented if its batch later fails to commit. Reads are a
	// single atomic load — O(1) at any table size, where a counting scan was
	// ~160ns/row.
	visitCount atomic.Int64

	msgCh      chan any // carries pendingVisit, flushReq, or stopMsg
	writerDone chan struct{}
	closed     atomic.Bool
	closeOnce  sync.Once
}

// Open opens (or creates) the database file, ensures the schema exists, seeds
// the in-memory count, and starts the batch writer.
//
// maxVisits is how many visits to keep: older ones are deleted, here for those
// already in the file and then as new ones arrive. KeepAll keeps every visit.
// It is a required argument because it decides whether data is deleted, which
// a caller should not get by default without knowing.
func Open(path string, maxVisits int, opts ...Option) (*Store, error) {
	eng, err := bytdb.Open(path, opts...)
	if err != nil {
		return nil, serr.Wrap(err, "opening bytdb at "+path)
	}

	// The descriptor catalog lives inside the database file, so the table
	// survives restarts; CreateTable is not idempotent, hence the existence
	// check. Primary key is the sequence-issued id — inserts are naturally
	// append-ordered, which is what makes "recent visits" a cheap reverse
	// scan with no secondary index.
	if eng.Table(visitsTable) == nil {
		_, err = eng.CreateTable(visitsTable, []bytdb.Column{
			{Name: "id", Type: bytdb.TInt, NotNull: true},
			{Name: "at", Type: bytdb.TTimestamp, NotNull: true},
			{Name: "path", Type: bytdb.TString, NotNull: true},
		}, "id")
		if err != nil {
			_ = eng.Close()
			return nil, serr.Wrap(err, "creating visits table")
		}
	}

	st := &Store{
		eng:        eng,
		maxVisits:  int64(maxVisits),
		msgCh:      make(chan any, queueDepth),
		writerDone: make(chan struct{}),
	}

	// Seed the counter from the sequence: ids start at 1 and have no gaps, so
	// the last one issued is the number of visits ever recorded. That is a
	// single key read, and still right once old rows have been pruned, which a
	// row count would not be.
	nextID, issued, err := eng.PeekSeq(visitSeq)
	if err != nil {
		_ = eng.Close()
		return nil, serr.Wrap(err, "seeding visit count")
	}
	var lastID int64 // stays 0 until the first visit creates the sequence
	if issued {
		lastID = int64(nextID) - 1
	}
	st.visitCount.Store(lastID)

	// Before the writer starts, so that every batch begins at or under the cap
	// and only has to make room for itself.
	if err = st.pruneBacklog(lastID); err != nil {
		_ = eng.Close()
		return nil, err
	}
	st.compactLargeLog()

	go st.writer()

	return st, nil
}

// RecordVisit accepts a visit for asynchronous persistence and returns
// immediately — the caller never waits on a commit. If the queue is full
// (writer saturated), the visit is shed and an error returned; page views are
// analytics-grade data, so callers may reasonably log and continue.
func (s *Store) RecordVisit(path string) error {
	if s.closed.Load() {
		return serr.New("store is closed")
	}

	select {
	case s.msgCh <- pendingVisit{atMicros: time.Now().UnixMicro(), path: path}:
		// Count on accept, not on commit: the page that triggered this visit
		// renders before the batch lands, and it should include itself.
		s.visitCount.Add(1)
		return nil
	default:
		return serr.New("visit queue full; visit dropped")
	}
}

// Flush blocks until every visit enqueued before the call is committed.
// Used by tests and anywhere read-your-write on the table itself matters.
//
// Both waits also watch writerDone, because the closed check alone cannot rule
// out a concurrent Close: a barrier can still land behind the stop message,
// where no writer is left to release it, and Flush would block forever.
//
//	Flush: closed? no ─────────────────> send barrier ─> wait ... forever
//	Close:            closed=true, send stop ─> writer exits
func (s *Store) Flush() error {
	if s.closed.Load() {
		return serr.New("store is closed")
	}

	barrier := make(flushReq)
	select {
	case s.msgCh <- barrier:
	case <-s.writerDone: // the queue may be full with nobody draining it
		return serr.New("store closed before flush")
	}

	select {
	case <-barrier:
		return nil
	case <-s.writerDone:
		// The writer releases the barriers it holds before it exits, so both
		// channels can be ready here and select picks at random. Look again,
		// so that a flush that did complete is not reported as a failure.
		select {
		case <-barrier:
			return nil
		default:
			return serr.New("store closed before flush")
		}
	}
}

// writer is the single goroutine that owns table writes. It greedily drains
// the queue into a batch (never blocking once it holds work), then commits
// the whole batch in one transaction — so under load, one fsync covers up to
// maxBatch visits, and when idle, a lone visit still commits promptly.
func (s *Store) writer() {
	defer close(s.writerDone)

	pending := make([]pendingVisit, 0, maxBatch)
	var barriers []flushReq

	// commit writes the held batch (if any) and releases any flush barriers.
	// A failed commit sheds the batch: the error is logged and the counter
	// walked back so VisitCount stays honest.
	commit := func() {
		if len(pending) > 0 {
			if err := s.commitBatch(pending); err != nil {
				logger.LogErr(err, "committing visit batch",
					"batchSize", strconv.Itoa(len(pending)))
				s.visitCount.Add(-int64(len(pending)))
			}
			pending = pending[:0]
		}
		for _, barrier := range barriers {
			close(barrier)
		}
		barriers = barriers[:0]
	}

	for msg := range s.msgCh {
		// Absorb this message plus everything immediately available, up to
		// the batch cap. FIFO order means a barrier releases only after the
		// visits enqueued before it are part of the committed batch.
		for {
			switch m := msg.(type) {
			case pendingVisit:
				pending = append(pending, m)
			case flushReq:
				barriers = append(barriers, m)
			case stopMsg:
				commit()
				return
			}

			if len(pending) >= maxBatch {
				break
			}
			select {
			case msg = <-s.msgCh:
				continue
			default:
			}
			break
		}

		commit()
	}
}

// pruneBacklog deletes the visits already past the cap when the file is opened.
// Normally there are none, because each batch prunes after itself; there are
// when the file predates the cap or the cap was lowered. Interrupting it is
// harmless: each chunk is a transaction, and the next Open does the rest.
func (s *Store) pruneBacklog(lastID int64) error {
	total := 0
	for {
		var pruned int
		err := s.eng.WriteTxn(func(tx *bytdb.Txn) (err error) {
			pruned, err = s.pruneVisits(tx, lastID)
			return err
		})
		if err != nil {
			return serr.Wrap(err, "pruning visits past the cap")
		}

		total += pruned
		if pruned < pruneChunk {
			break
		}
	}

	// Worth a line in the log: this is the one place where changing a setting
	// deletes existing data.
	if total > 0 {
		logger.Info("Pruned visits past the cap",
			"pruned", strconv.Itoa(total),
			"maxVisits", strconv.FormatInt(s.maxVisits, 10))
	}
	return nil
}

// pruneVisits deletes, within tx, the visits that fall outside the newest
// maxVisits given the last id issued: at most pruneChunk of them, oldest first.
// It reports how many it deleted.
func (s *Store) pruneVisits(tx *bytdb.Txn, lastID int64) (int, error) {
	if s.maxVisits <= KeepAll || lastID <= s.maxVisits {
		return 0, nil
	}
	firstKept := lastID - s.maxVisits + 1

	// Collect, then delete, so the scan never walks a tree that is changing
	// under it. Scanning for the oldest rows, rather than remembering where the
	// last prune stopped, leaves no state to correct when a batch rolls back.
	// It is cheap: the scan starts at the first row and reads only what goes.
	var ids []any
	for row, err := range tx.ScanRange(visitsTable, nil, []any{firstKept}) {
		if err != nil {
			return 0, serr.Wrap(err, "scanning visits to prune")
		}
		ids = append(ids, row.Col("id"))
		if len(ids) >= pruneChunk {
			break
		}
	}

	for _, id := range ids {
		if _, err := tx.Delete(visitsTable, id); err != nil {
			return 0, serr.Wrap(err, "deleting visit")
		}
	}
	return len(ids), nil
}

// compactLargeLog rewrites the log without its dead records if it is large.
//
// The engine compacts by itself, but only once the log has doubled since it was
// opened. An app that restarts before that never gets there: each start takes
// the grown file as the new baseline. With 100k visits kept and 90k arriving
// between restarts, 16 restarts left 214MB on disk for 7MB of data.
//
// Size alone decides, since nothing cheap says how much of the log is dead. The
// cost follows the live data, not the log (~15ms for 100k visits), so when a
// high cap makes the live data itself this large, compacting for little gain
// still only adds a fraction of a second to startup.
//
// Without a cap there are no deletes to reclaim, so the engine's policy stands.
// A failure is logged rather than returned: the old log is still in place and
// valid, and an app that can run should not stay down over disk space.
func (s *Store) compactLargeLog() {
	if s.maxVisits <= KeepAll {
		return
	}

	_, size, err := s.eng.LogState()
	if err != nil {
		logger.LogErr(serr.Wrap(err, "reading log size"))
		return
	}
	if size < compactAtOpen {
		return
	}
	if err = s.eng.Compact(); err != nil {
		logger.LogErr(serr.Wrap(err, "compacting the log at open"))
	}
}

// commitBatch writes one batch atomically: sequence allocations, inserts, and
// the pruning that makes room for them share the transaction, so the whole
// batch costs a single fsync.
func (s *Store) commitBatch(batch []pendingVisit) error {
	tx, err := s.eng.Begin(true)
	if err != nil {
		return serr.Wrap(err, "beginning visit batch txn")
	}

	var lastID int64
	for _, v := range batch {
		id, seqErr := tx.NextSeq(visitSeq)
		if seqErr != nil {
			_ = tx.Rollback()
			return serr.Wrap(seqErr, "allocating visit id")
		}
		// TTimestamp columns store int64 microseconds since the Unix epoch
		// (UTC); the wall-clock conversion happened at accept time.
		if insErr := tx.Insert(visitsTable, int64(id), v.atMicros, v.path); insErr != nil {
			_ = tx.Rollback()
			return serr.Wrap(insErr, "inserting visit")
		}
		lastID = int64(id)
	}

	if _, err = s.pruneVisits(tx, lastID); err != nil {
		_ = tx.Rollback()
		return serr.Wrap(err, "pruning old visits")
	}

	if err = tx.Commit(); err != nil {
		return serr.Wrap(err, "committing visit batch")
	}
	return nil
}

// VisitCount reports the number of visits ever accepted, including those since
// pruned — an atomic load, O(1) at any table size. It also includes visits
// still queued for commit (see RecordVisit); the walk-back on a failed batch
// keeps it eventually exact.
func (s *Store) VisitCount() int {
	return int(s.visitCount.Load())
}

// RecentVisits returns up to limit committed visits, newest first; pruned ones
// are gone, so there may be fewer. Because the primary key is the monotonically
// increasing id, "newest first" is just a reverse primary-key scan (nil bounds
// = whole table) cut off at limit — no index, no sort. Visits still in the
// write queue are not yet visible; call Flush first when that matters.
func (s *Store) RecentVisits(limit int) (visits []Visit, err error) {
	// The loop checks the limit after appending, so that it stops without
	// fetching a row it will not use; asking for none has to be handled here.
	if limit <= 0 {
		return nil, nil
	}

	for row, scanErr := range s.eng.ScanRangeRev(visitsTable, nil, nil, false) {
		if scanErr != nil {
			return nil, serr.Wrap(scanErr, "scanning recent visits")
		}

		// Column value types follow the schema: TInt/TTimestamp decode to
		// int64, TString to string. The soft assertions (ok-form) mean a
		// future schema change degrades to zero values instead of panicking
		// mid-request.
		id, _ := row.Col("id").(int64)
		atMicros, _ := row.Col("at").(int64)
		pagePath, _ := row.Col("path").(string)

		visits = append(visits, Visit{
			ID:   id,
			At:   time.UnixMicro(atMicros).UTC(),
			Path: pagePath,
		})
		if len(visits) >= limit {
			break
		}
	}
	return visits, nil
}

// Close stops accepting visits, waits for the writer to commit everything
// already queued, then closes the engine. Called via the shutdown service so
// in-flight writes settle before process exit.
func (s *Store) Close() (err error) {
	s.closeOnce.Do(func() {
		// Order matters: refuse new visits first, then send the sentinel.
		// FIFO delivery means the writer sees (and commits) every visit that
		// was accepted before the sentinel. A racing RecordVisit that slips
		// in between the flag check and the send can at worst enqueue behind
		// the sentinel and be dropped — at process exit, an acceptable loss
		// for analytics data.
		s.closed.Store(true)
		s.msgCh <- stopMsg{}
		<-s.writerDone

		if closeErr := s.eng.Close(); closeErr != nil {
			err = serr.Wrap(closeErr, "closing bytdb engine")
		}
	})
	return err
}
