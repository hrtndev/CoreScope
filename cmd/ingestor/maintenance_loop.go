package main

import (
	"context"
	"errors"
	"log"
	"time"
)

// maintenanceTask is one periodic retention job run by runMaintenance.
type maintenanceTask struct {
	name     string
	interval time.Duration
	run      func(ctx context.Context)
}

// maintenancePollInterval is how often runMaintenance checks for due tasks.
const maintenancePollInterval = time.Minute

// maintenanceShutdownTimeout bounds how long shutdown waits for the
// in-flight retention batch. Kept well inside Docker's default 10s stop
// grace period, which also has to cover the MQTT disconnect. If it
// expires, the open batch simply rolls back; earlier batches are kept.
const maintenanceShutdownTimeout = 5 * time.Second

// runMaintenance runs every task once at startup, in order, then each again
// whenever its interval has elapsed since its last run. All tasks run on
// this one goroutine, so retention jobs never overlap each other; each one
// takes the writer only per batch, so MQTT ingest interleaves (#41).
//
// It returns when ctx is cancelled. Tasks receive ctx and are expected to
// stop between batches on cancellation. onFirstPass, if non-nil, is called
// with the duration of the startup pass once it completes.
func runMaintenance(ctx context.Context, tasks []maintenanceTask, poll time.Duration, onFirstPass func(time.Duration)) {
	next := make([]time.Time, len(tasks)) // zero time: due immediately
	start := time.Now()
	firstPass := true
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		for i, t := range tasks {
			if ctx.Err() != nil {
				return
			}
			if time.Now().Before(next[i]) {
				continue
			}
			t.run(ctx)
			next[i] = time.Now().Add(t.interval)
		}
		if firstPass && ctx.Err() == nil {
			firstPass = false
			if onFirstPass != nil {
				onFirstPass(time.Since(start))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// logPruneResult logs a retention error. A shutdown cancellation is not an
// error: committed batches stay deleted and the next run resumes.
func logPruneResult(label string, n int64, err error) {
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled):
		log.Printf("[prune] %s: stopped by shutdown after %d rows; will resume next run", label, n)
	default:
		log.Printf("[prune] %s error: %v", label, err)
	}
}

// retentionTasks builds the ingestor's retention jobs from config. Day
// values follow each prune's own semantics (0/negative = disabled where
// documented).
func retentionTasks(store *Store, cfg *Config) []maintenanceTask {
	nodeDays := cfg.NodeDaysOrDefault()
	observerDays := cfg.ObserverDaysOrDefault()
	metricsDays := cfg.MetricsRetentionDays()
	packetDays := cfg.PacketDaysOrZero()
	clientRxDays := cfg.ClientRxDaysOrZero()
	vacuumPages := cfg.IncrementalVacuumPages()

	tasks := []maintenanceTask{
		{name: "nodes", interval: time.Hour, run: func(ctx context.Context) {
			if _, err := store.MoveStaleNodes(nodeDays); err != nil {
				log.Printf("[prune] nodes error: %v", err)
			}
		}},
		{name: "observers", interval: 24 * time.Hour, run: func(ctx context.Context) {
			n, err := store.RemoveStaleObservers(ctx, observerDays)
			logPruneResult("observers", n, err)
		}},
		{name: "metrics", interval: 24 * time.Hour, run: func(ctx context.Context) {
			n, err := store.PruneOldMetrics(ctx, metricsDays)
			logPruneResult("metrics", n, err)
			n, err = store.PruneDroppedPackets(ctx, metricsDays)
			logPruneResult("dropped_packets", n, err)
		}},
	}
	// Packet (transmissions) retention: moved to the ingestor in #1283.
	// Hourly (#41): the backlog per run stays small, instead of the
	// startup run doing a whole day's (or a whole downtime's) work.
	if packetDays > 0 {
		tasks = append(tasks, maintenanceTask{name: "packets", interval: time.Hour, run: func(ctx context.Context) {
			n, err := store.PruneOldPackets(ctx, packetDays)
			logPruneResult("packets", n, err)
		}})
		log.Printf("[prune] auto-prune enabled: packets older than %d days will be removed hourly", packetDays)
	}
	// Client-RX coverage retention (#1727). Independent of the feature
	// flag, so data persists are reaped even after the feature is off.
	if clientRxDays > 0 {
		tasks = append(tasks, maintenanceTask{name: "client_receptions", interval: 24 * time.Hour, run: func(ctx context.Context) {
			n, err := store.PruneOldClientReceptions(ctx, clientRxDays)
			logPruneResult("client_receptions", n, err)
		}})
		log.Printf("[prune] auto-prune enabled: client_receptions older than %d days will be removed daily", clientRxDays)
	}
	// Return freed pages to the OS after the prunes (#919). Bounded per
	// call by vacuumPages, so it never holds the writer for long.
	tasks = append(tasks, maintenanceTask{name: "vacuum", interval: time.Hour, run: func(ctx context.Context) {
		store.RunIncrementalVacuum(vacuumPages)
	}})
	return tasks
}
