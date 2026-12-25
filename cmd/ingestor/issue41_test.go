package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Tests for #41: retention deletes run in bounded batches, survive
// cancellation, let ingest interleave, and run in the background
// maintenance loop after the ingest gate opens.

// setPruneBatchSizes shrinks the batch sizes for one test.
func setPruneBatchSizes(t *testing.T, single, packets int) {
	t.Helper()
	prevSingle, prevPackets := pruneBatchSize, prunePacketBatchSize
	pruneBatchSize, prunePacketBatchSize = single, packets
	t.Cleanup(func() { pruneBatchSize, prunePacketBatchSize = prevSingle, prevPackets })
}

// setPruneBatchHook installs pruneBatchHook for one test.
func setPruneBatchHook(t *testing.T, hook func(component string, total int64)) {
	t.Helper()
	pruneBatchHook = hook
	t.Cleanup(func() { pruneBatchHook = nil })
}

// seedTransmissions inserts count transmissions with first_seen = ts, each
// with obsPer observations, in one transaction. Hashes are prefixed by tag.
func seedTransmissions(t testing.TB, s *Store, tag string, count, obsPer int, ts time.Time) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	txStmt, err := tx.Prepare(`INSERT INTO transmissions (raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json)
		VALUES ('AA', ?, ?, 0, 1, 1, '{}')`)
	if err != nil {
		t.Fatal(err)
	}
	obsStmt, err := tx.Prepare(`INSERT INTO observations (transmission_id, observer_idx, timestamp) VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	stamp := ts.UTC().Format(time.RFC3339)
	for i := 0; i < count; i++ {
		res, err := txStmt.Exec(fmt.Sprintf("%s-%d", tag, i), stamp)
		if err != nil {
			t.Fatalf("seed tx: %v", err)
		}
		id, _ := res.LastInsertId()
		for o := 0; o < obsPer; o++ {
			if _, err := obsStmt.Exec(id, o, ts.Unix()); err != nil {
				t.Fatalf("seed obs: %v", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func countRows(t testing.TB, s *Store, query string, args ...interface{}) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func TestPruneOldPackets_BatchedDeletesAllExpired(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	var batches int
	setPruneBatchHook(t, func(string, int64) { batches++ })

	old := time.Now().AddDate(0, 0, -10)
	seedTransmissions(t, s, "old", 7, 3, old)
	seedTransmissions(t, s, "new", 3, 2, time.Now())

	n, err := s.PruneOldPackets(context.Background(), 5)
	if err != nil {
		t.Fatalf("PruneOldPackets: %v", err)
	}
	if n != 7 {
		t.Fatalf("deleted %d transmissions, want 7", n)
	}
	if batches != 4 { // 2+2+2+1
		t.Errorf("ran %d batches, want 4", batches)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM transmissions`); got != 3 {
		t.Errorf("transmissions remaining = %d, want 3", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM observations`); got != 6 {
		t.Errorf("observations remaining = %d, want 6 (the new transmissions' only)", got)
	}
	orphans := countRows(t, s, `SELECT COUNT(*) FROM observations o
		LEFT JOIN transmissions t ON t.id = o.transmission_id WHERE t.id IS NULL`)
	if orphans != 0 {
		t.Errorf("%d orphaned observations after batched prune", orphans)
	}
}

func TestPruneOldPackets_BatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name        string
		old         int
		wantBatches int
	}{
		{"none expired", 0, 1},
		{"exact multiple", 4, 3}, // 2, 2, then an empty batch ends the loop
		{"one over", 5, 3},       // 2, 2, 1
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			setPruneBatchSizes(t, 2, 2)
			var batches int
			setPruneBatchHook(t, func(string, int64) { batches++ })
			seedTransmissions(t, s, "old", tc.old, 1, time.Now().AddDate(0, 0, -10))

			n, err := s.PruneOldPackets(context.Background(), 5)
			if err != nil {
				t.Fatal(err)
			}
			if n != int64(tc.old) {
				t.Errorf("deleted %d, want %d", n, tc.old)
			}
			if batches != tc.wantBatches {
				t.Errorf("ran %d batches, want %d", batches, tc.wantBatches)
			}
		})
	}
}

// Cancelling mid-prune (shutdown) keeps every committed batch; the next run
// resumes with only the remainder. Before #41 the whole prune was one
// transaction and a restart rolled all of it back.
func TestPruneOldPackets_CancelKeepsCommittedBatches(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	seedTransmissions(t, s, "old", 7, 2, time.Now().AddDate(0, 0, -10))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setPruneBatchHook(t, func(string, int64) { cancel() })

	n, err := s.PruneOldPackets(ctx, 5)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n != 2 {
		t.Fatalf("deleted %d before cancel, want 2 (one batch)", n)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM transmissions`); got != 5 {
		t.Fatalf("transmissions remaining = %d, want 5 (first batch committed)", got)
	}

	pruneBatchHook = nil
	n, err = s.PruneOldPackets(context.Background(), 5)
	if err != nil || n != 5 {
		t.Fatalf("resume: deleted %d err=%v, want 5 <nil>", n, err)
	}
}

// The acceptance test for #41: with the gate open, a packet submitted to the
// ingest buffer is written while a multi-batch prune is still running.
// writerMu is the lock every writer (including the MQTT insert path) takes;
// the prune must release it between batches.
func TestPrune_IngestWritesWhileBatchedPruneRuns(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	seedTransmissions(t, s, "old", 7, 2, time.Now().AddDate(0, 0, -10))

	buf := NewIngestBuffer(16)
	buf.Start()
	buf.Ready()
	defer buf.Stop()

	var batches int
	var wroteMidPrune bool
	setPruneBatchHook(t, func(_ string, total int64) {
		batches++
		if batches != 1 {
			return
		}
		written := make(chan error, 1)
		buf.Submit(func() {
			_, err := s.WriterExec("mqtt_handler",
				`INSERT INTO transmissions (raw_hex, hash, first_seen, route_type, payload_type, payload_version, decoded_json)
				 VALUES ('BB', 'live-1', ?, 0, 1, 1, '{}')`, time.Now().UTC().Format(time.RFC3339))
			written <- err
		})
		select {
		case err := <-written:
			if err != nil {
				t.Errorf("live insert: %v", err)
			}
			wroteMidPrune = true
		case <-time.After(5 * time.Second):
			t.Error("live insert did not complete while prune was between batches")
		}
	})

	n, err := s.PruneOldPackets(context.Background(), 5)
	if err != nil || n != 7 {
		t.Fatalf("prune: deleted %d err=%v, want 7 <nil>", n, err)
	}
	if !wroteMidPrune {
		t.Fatal("ingest write did not land mid-prune")
	}
	if batches < 2 {
		t.Fatalf("prune ran %d batches; test needs the write to land before the last", batches)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM transmissions WHERE hash = 'live-1'`); got != 1 {
		t.Fatalf("live transmission rows = %d, want 1", got)
	}
}

func TestPruneOldMetrics_Batched(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	old := time.Now().UTC().AddDate(0, 0, -40)
	for i := 0; i < 5; i++ {
		s.db.Exec(`INSERT INTO observer_metrics (observer_id, timestamp) VALUES ('obs1', ?)`,
			old.Add(time.Duration(i)*time.Minute).Format(time.RFC3339))
	}
	s.db.Exec(`INSERT INTO observer_metrics (observer_id, timestamp) VALUES ('obs1', ?)`,
		time.Now().UTC().Format(time.RFC3339))

	n, err := s.PruneOldMetrics(context.Background(), 30)
	if err != nil || n != 5 {
		t.Fatalf("deleted %d err=%v, want 5 <nil>", n, err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM observer_metrics`); got != 1 {
		t.Fatalf("remaining = %d, want 1", got)
	}
}

func TestPruneDroppedPackets_Batched(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	for i := 0; i < 5; i++ {
		s.db.Exec(`INSERT INTO dropped_packets (hash, reason, dropped_at) VALUES (?, 'test', datetime('now', '-60 days'))`, fmt.Sprint(i))
	}
	s.db.Exec(`INSERT INTO dropped_packets (hash, reason, dropped_at) VALUES ('new', 'test', datetime('now'))`)

	n, err := s.PruneDroppedPackets(context.Background(), 30)
	if err != nil || n != 5 {
		t.Fatalf("deleted %d err=%v, want 5 <nil>", n, err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM dropped_packets`); got != 1 {
		t.Fatalf("remaining = %d, want 1", got)
	}
}

func TestPruneOldClientReceptions_Batched(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	old := time.Now().UTC().AddDate(0, 0, -40).Format(time.RFC3339)
	recent := time.Now().UTC().Format(time.RFC3339)
	for i := 0; i < 5; i++ {
		s.InsertClientReception(&ClientReception{RxPubkey: testCompanionPK, HeardKey: fmt.Sprintf("aa%02d", i), HeardKeyLen: 2, Lat: 51, Lon: 3.7, RxAt: old, IngestedAt: "x", Src: "rxlog"})
	}
	s.InsertClientReception(&ClientReception{RxPubkey: testCompanionPK, HeardKey: "bb", HeardKeyLen: 1, Lat: 51, Lon: 3.7, RxAt: recent, IngestedAt: "x", Src: "rxlog"})

	n, err := s.PruneOldClientReceptions(context.Background(), 7)
	if err != nil || n != 5 {
		t.Fatalf("deleted %d err=%v, want 5 <nil>", n, err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM client_receptions`); got != 1 {
		t.Fatalf("remaining = %d, want 1", got)
	}
}

func TestRemoveStaleObservers_BatchedMetricsCleanup(t *testing.T) {
	s := newTestStore(t)
	setPruneBatchSizes(t, 2, 2)
	stale := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339)
	fresh := time.Now().UTC().Format(time.RFC3339)
	s.db.Exec(`INSERT INTO observers (id, name, last_seen) VALUES ('gone', 'Gone', ?), ('live', 'Live', ?)`, stale, fresh)
	for i := 0; i < 5; i++ {
		ts := time.Now().UTC().Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)
		s.db.Exec(`INSERT INTO observer_metrics (observer_id, timestamp) VALUES ('gone', ?), ('live', ?)`, ts, ts)
	}

	removed, err := s.RemoveStaleObservers(context.Background(), 14)
	if err != nil || removed != 1 {
		t.Fatalf("removed %d err=%v, want 1 <nil>", removed, err)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM observer_metrics WHERE observer_id = 'gone'`); got != 0 {
		t.Errorf("inactive observer metrics remaining = %d, want 0", got)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM observer_metrics WHERE observer_id = 'live'`); got != 5 {
		t.Errorf("active observer metrics remaining = %d, want 5", got)
	}
}

// ─── runMaintenance ─────────────────────────────────────────────────────────

func TestRunMaintenance_FirstPassRunsAllInOrder(t *testing.T) {
	var mu sync.Mutex
	var order []string
	task := func(name string) maintenanceTask {
		return maintenanceTask{name: name, interval: time.Hour, run: func(context.Context) {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
		}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	firstPass := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMaintenance(ctx, []maintenanceTask{task("a"), task("b"), task("c")}, time.Hour,
			func(time.Duration) { close(firstPass) })
	}()
	select {
	case <-firstPass:
	case <-time.After(2 * time.Second):
		t.Fatal("first pass did not complete")
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(order) != "[a b c]" {
		t.Fatalf("first pass order = %v, want [a b c]", order)
	}
}

func TestRunMaintenance_RerunsOnlyDueTasks(t *testing.T) {
	var fast, slow atomic.Int32
	tasks := []maintenanceTask{
		{name: "fast", interval: 10 * time.Millisecond, run: func(context.Context) { fast.Add(1) }},
		{name: "slow", interval: time.Hour, run: func(context.Context) { slow.Add(1) }},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	runMaintenance(ctx, tasks, 5*time.Millisecond, nil)
	if fast.Load() < 3 {
		t.Errorf("fast task ran %d times in 200ms at 10ms interval, want >= 3", fast.Load())
	}
	if slow.Load() != 1 {
		t.Errorf("slow task ran %d times, want 1 (startup only)", slow.Load())
	}
}

// Shutdown during a running task: the task sees cancellation, the loop
// returns, and later tasks are not started.
func TestRunMaintenance_StopsOnCancelMidTask(t *testing.T) {
	started := make(chan struct{})
	var laterRan atomic.Bool
	tasks := []maintenanceTask{
		{name: "long", interval: time.Hour, run: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
		}},
		{name: "later", interval: time.Hour, run: func(context.Context) { laterRan.Store(true) }},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	firstPassCalled := false
	go func() {
		defer close(done)
		runMaintenance(ctx, tasks, time.Hour, func(time.Duration) { firstPassCalled = true })
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runMaintenance did not return after cancel")
	}
	if laterRan.Load() {
		t.Error("task after the cancelled one still ran")
	}
	if firstPassCalled {
		t.Error("onFirstPass called for an interrupted pass")
	}
}

// ─── Perf proof ─────────────────────────────────────────────────────────────

// TestPruneOldPackets_WriterHoldBounded is the perf proof for #41. It prunes
// the same synthetic backlog twice: once as a single batch (equivalent to
// the old one-transaction prune) and once with the default batch size, and
// compares the longest single writer hold — the time every other writer,
// including MQTT ingest, is blocked.
func TestPruneOldPackets_WriterHoldBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("perf test seeds 200K rows; skipped in -short")
	}
	const txCount, obsPer = 40000, 5 // 40K transmissions, 200K observations

	measure := func(batch int) (maxHoldMs float64, elapsed time.Duration) {
		s := newTestStore(t)
		seedTransmissions(t, s, "old", txCount, obsPer, time.Now().AddDate(0, 0, -10))
		setPruneBatchSizes(t, pruneBatchSize, batch)
		ResetWriterStatsForTest()
		start := time.Now()
		n, err := s.PruneOldPackets(context.Background(), 5)
		elapsed = time.Since(start)
		if err != nil || n != txCount {
			t.Fatalf("batch=%d: deleted %d err=%v, want %d", batch, n, err, txCount)
		}
		return s.WriterStatsSnapshot()["prune_packets"].HoldMsMax, elapsed
	}

	defaultBatch := prunePacketBatchSize
	singleHold, singleTotal := measure(txCount)
	batchedHold, batchedTotal := measure(defaultBatch)
	t.Logf("%d tx / %d obs: single transaction max writer hold %.1fms (total %s); batched (%d) max hold %.1fms (total %s)",
		txCount, txCount*obsPer, singleHold, singleTotal.Round(time.Millisecond),
		defaultBatch, batchedHold, batchedTotal.Round(time.Millisecond))

	if batchedHold >= singleHold/4 {
		t.Errorf("batched max hold %.1fms not well below single-transaction %.1fms", batchedHold, singleHold)
	}
}
