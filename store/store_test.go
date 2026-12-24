package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()

	st, err := Open(filepath.Join(t.TempDir(), "test.db"), KeepAll)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestRecordAndCount(t *testing.T) {
	st := openTestStore(t)

	for range 3 {
		if err := st.RecordVisit("/"); err != nil {
			t.Fatalf("record visit: %v", err)
		}
	}

	// The counter includes queued (not yet committed) visits by design —
	// no Flush needed for the count to be visible.
	if count := st.VisitCount(); count != 3 {
		t.Fatalf("count = %d, want 3", count)
	}
}

func TestRecentVisitsNewestFirst(t *testing.T) {
	st := openTestStore(t)

	paths := []string{"/a", "/b", "/c"}
	for _, p := range paths {
		if err := st.RecordVisit(p); err != nil {
			t.Fatalf("record visit %s: %v", p, err)
		}
	}
	// Writes are async; the scan only sees committed rows, so barrier first.
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	recent, err := st.RecentVisits(2)
	if err != nil {
		t.Fatalf("recent visits: %v", err)
	}
	if len(recent) != 2 {
		t.Fatalf("len(recent) = %d, want 2 (limit respected)", len(recent))
	}
	// Reverse primary-key order: the last insert comes back first.
	if recent[0].Path != "/c" || recent[1].Path != "/b" {
		t.Fatalf("recent order = [%s, %s], want [/c, /b]", recent[0].Path, recent[1].Path)
	}
	if recent[0].ID <= recent[1].ID {
		t.Fatalf("ids not descending: %d then %d", recent[0].ID, recent[1].ID)
	}
	if recent[0].At.IsZero() {
		t.Fatal("visit timestamp is zero")
	}
}

// TestBatchedWritesAllLand pushes enough visits to span several batches and
// verifies every one of them is committed after a flush.
func TestBatchedWritesAllLand(t *testing.T) {
	st := openTestStore(t)

	const visits = maxBatch*2 + 7 // deliberately not a multiple of the batch size
	for range visits {
		if err := st.RecordVisit("/burst"); err != nil {
			t.Fatalf("record visit: %v", err)
		}
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	// Count the committed rows directly (bypassing the atomic counter) so
	// this asserts what actually reached disk.
	rows, err := st.RecentVisits(visits + 10)
	if err != nil {
		t.Fatalf("recent visits: %v", err)
	}
	if len(rows) != visits {
		t.Fatalf("committed rows = %d, want %d", len(rows), visits)
	}
}

// TestSchemaSurvivesReopen ensures the second Open of the same file takes the
// "table already exists" path, reseeds the counter from disk, and can still
// read prior data.
func TestSchemaSurvivesReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")

	st, err := Open(dbPath, KeepAll)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if err = st.RecordVisit("/persist"); err != nil {
		t.Fatalf("record visit: %v", err)
	}
	// Close drains the write queue, so no explicit Flush is needed.
	if err = st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(dbPath, KeepAll)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	if count := st2.VisitCount(); count != 1 {
		t.Fatalf("count after reopen = %d, want 1", count)
	}
}

// TestClosedStoreRejectsWrites pins the shutdown contract: after Close, both
// RecordVisit and Flush refuse cleanly instead of hanging or panicking.
func TestClosedStoreRejectsWrites(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"), KeepAll)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err = st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err = st.RecordVisit("/late"); err == nil {
		t.Fatal("RecordVisit after Close should error")
	}
	if err = st.Flush(); err == nil {
		t.Fatal("Flush after Close should error")
	}
}

// TestFlushBehindCloseReturns reproduces, without the timing, a Flush that
// passes the closed check and then loses the race with Close: its barrier
// lands behind the stop message. It must report that, not block forever.
func TestFlushBehindCloseReturns(t *testing.T) {
	st := openTestStore(t)

	// The state a concurrent Close leaves for that Flush: the writer is gone,
	// and closed was still false when Flush looked.
	st.msgCh <- stopMsg{}
	<-st.writerDone

	flushed := make(chan error, 1)
	go func() { flushed <- st.Flush() }()

	select {
	case err := <-flushed:
		if err == nil {
			t.Fatal("Flush reported success with no writer running")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Flush blocked with no writer running")
	}
}

// TestRecentVisitsLimitZero: asking for no rows returns none.
func TestRecentVisitsLimitZero(t *testing.T) {
	st := openTestStore(t)

	if err := st.RecordVisit("/"); err != nil {
		t.Fatalf("record visit: %v", err)
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	for _, limit := range []int{0, -1} {
		visits, err := st.RecentVisits(limit)
		if err != nil {
			t.Fatalf("RecentVisits(%d): %v", limit, err)
		}
		if len(visits) != 0 {
			t.Fatalf("RecentVisits(%d) returned %d rows, want 0", limit, len(visits))
		}
	}
}

// openAt opens the store at dbPath, failing the test on error. Tests that
// reopen a file close it themselves, so there is no cleanup here.
func openAt(t *testing.T, dbPath string, maxVisits int, opts ...Option) *Store {
	t.Helper()

	st, err := Open(dbPath, maxVisits, opts...)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return st
}

// recordN commits n visits to path, flushing each time the queue fills.
func recordN(t *testing.T, st *Store, n int, path string) {
	t.Helper()

	for i := range n {
		if i%queueDepth == queueDepth-1 {
			if err := st.Flush(); err != nil {
				t.Fatalf("flush: %v", err)
			}
		}
		if err := st.RecordVisit(path); err != nil {
			t.Fatalf("record visit %d: %v", i, err)
		}
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

// checkKept asserts that exactly the newest kept of total visits are on disk,
// and that the count still covers all of them.
func checkKept(t *testing.T, st *Store, kept, total int) {
	t.Helper()

	rows, err := st.RecentVisits(total + 1)
	if err != nil {
		t.Fatalf("recent visits: %v", err)
	}
	if len(rows) != kept {
		t.Fatalf("rows kept = %d, want %d", len(rows), kept)
	}
	// Ids run 1..total without gaps, so the newest kept are the top ones.
	for i, v := range rows {
		if want := int64(total - i); v.ID != want {
			t.Fatalf("rows[%d].ID = %d, want %d", i, v.ID, want)
		}
	}
	if count := st.VisitCount(); count != total {
		t.Fatalf("count = %d, want %d (pruned visits still count)", count, total)
	}
}

// TestCapKeepsNewestVisits: the table stays at the cap as visits arrive, and
// neither pruning nor a restart changes the running total.
func TestCapKeepsNewestVisits(t *testing.T) {
	const (
		maxVisits = 10
		total     = maxBatch*2 + 7 // several batches, each far over the cap
	)
	dbPath := filepath.Join(t.TempDir(), "test.db")

	st := openAt(t, dbPath, maxVisits)
	recordN(t, st, maxVisits, "/")
	checkKept(t, st, maxVisits, maxVisits) // exactly full: nothing to prune yet
	recordN(t, st, 1, "/")
	checkKept(t, st, maxVisits, maxVisits+1)
	recordN(t, st, total-maxVisits-1, "/")
	checkKept(t, st, maxVisits, total)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st = openAt(t, dbPath, maxVisits)
	defer st.Close()
	checkKept(t, st, maxVisits, total)
}

// TestOpenPrunesBacklog: a cap applied to a file that is already over it takes
// effect at Open, across more than one chunk, without waiting for a visit.
func TestOpenPrunesBacklog(t *testing.T) {
	const (
		maxVisits = 100
		total     = pruneChunk + maxVisits + 50
	)
	dbPath := filepath.Join(t.TempDir(), "test.db")

	st := openAt(t, dbPath, KeepAll, bytdb.WithSyncNever())
	recordN(t, st, total, "/")
	checkKept(t, st, total, total)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st = openAt(t, dbPath, maxVisits)
	defer st.Close()
	checkKept(t, st, maxVisits, total)
}

// TestOpenCompactsLargeLog: a capped store must not carry a mostly dead log
// from one start to the next. The first store has automatic compaction off, to
// stand in for one that restarts before the engine gets around to it.
func TestOpenCompactsLargeLog(t *testing.T) {
	const maxVisits = 10
	longPath := "/" + strings.Repeat("x", 16<<10) // reaches the threshold in few visits
	total := compactAtOpen/len(longPath) + 1
	dbPath := filepath.Join(t.TempDir(), "test.db")

	st := openAt(t, dbPath, maxVisits, bytdb.WithSyncNever(), btypedb.WithAutoCompactDisabled())
	recordN(t, st, total, longPath)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if size := fileSize(t, dbPath); size < compactAtOpen {
		t.Fatalf("log is %d bytes before reopening, want at least %d", size, compactAtOpen)
	}

	st = openAt(t, dbPath, maxVisits)
	defer st.Close()
	// The live data is ten of those paths; allow as much again for the rest.
	if size, limit := fileSize(t, dbPath), int64(2*maxVisits*len(longPath)); size > limit {
		t.Fatalf("log is %d bytes after reopening, want at most %d", size, limit)
	}
	checkKept(t, st, maxVisits, total)
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	return info.Size()
}

// TestRolledBackBatchLeavesNoGap pins what the count rests on: ids drawn by a
// transaction that rolls back are issued again. If the engine ever burned them,
// the last id would overstate the total after a restart.
func TestRolledBackBatchLeavesNoGap(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st := openAt(t, dbPath, KeepAll)

	tx, err := st.eng.Begin(true)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	for range 3 {
		if _, err = tx.NextSeq(visitSeq); err != nil {
			t.Fatalf("next seq: %v", err)
		}
	}
	if err = tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	recordN(t, st, 2, "/")
	if err = st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st = openAt(t, dbPath, KeepAll)
	defer st.Close()
	checkKept(t, st, 2, 2)
}
