package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/meshcore-analyzer/dbschema"
)

// ─── Batched retention deletes (#41) ───────────────────────────────────────
//
// Every retention DELETE runs in bounded batches, each batch its own
// writer-locked statement/transaction. This matters because the ingestor
// has a single SQLite connection and every writer (including the MQTT
// insert path) serialises on writerMu: one unbounded DELETE over a large,
// cold DB held the writer for 1h+, grew the WAL by GBs, and lost all
// progress when the process restarted mid-prune. With batches:
//   - committed batches survive a restart (the next run resumes),
//   - the WAL can checkpoint between batches,
//   - ingest writes interleave between batches.

// pruneBatchSize bounds the rows deleted per batch for single-table
// retention deletes. Vars so tests can shrink them.
var pruneBatchSize = 5000

// prunePacketBatchSize bounds transmissions deleted per batch. Each
// transmission carries its observations (often dozens), so this is
// smaller than pruneBatchSize to keep one batch's writer hold short.
var prunePacketBatchSize = 1000

// pruneProgressEvery logs a progress line every N batches so operators
// can see a long prune moving.
const pruneProgressEvery = 50

// pruneMaxYield caps the pause between batches (see pruneYield).
const pruneMaxYield = time.Second

// pruneBatchHook, when non-nil, runs after every committed batch, outside
// writerMu. Test-only seam; nil in production.
var pruneBatchHook func(component string, total int64)

// pruneYield pauses between batches for as long as the last batch held
// the writer (capped at pruneMaxYield), so ingest gets at least half of
// the writer's time while a large prune runs. Returns early with the
// context's error on shutdown.
func pruneYield(ctx context.Context, batchDur time.Duration) error {
	if batchDur > pruneMaxYield {
		batchDur = pruneMaxYield
	}
	t := time.NewTimer(batchDur)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// runPruneBatches calls batch until it deletes fewer than batchSize rows,
// the context is cancelled, or it fails. batch must delete at most
// batchSize rows in a single writer-locked statement or transaction and
// return how many it deleted. Returns the total deleted; on cancellation
// the total so far plus ctx.Err() (committed batches stay deleted).
func runPruneBatches(ctx context.Context, label string, batchSize int, batch func() (int64, error)) (int64, error) {
	var total int64
	for batches := 1; ; batches++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		start := time.Now()
		n, err := batch()
		if err != nil {
			return total, err
		}
		total += n
		if pruneBatchHook != nil {
			pruneBatchHook(label, total)
		}
		if n < int64(batchSize) {
			return total, nil
		}
		if batches%pruneProgressEvery == 0 {
			log.Printf("[prune] %s: deleted %d rows so far…", label, total)
		}
		if err := pruneYield(ctx, time.Since(start)); err != nil {
			return total, err
		}
	}
}

// deleteInBatches runs a bounded single-statement DELETE repeatedly. query
// must end in "LIMIT ?" (inside a rowid/id subquery); the batch size is
// appended as the last argument.
func (s *Store) deleteInBatches(ctx context.Context, component, query string, args ...interface{}) (int64, error) {
	batchArgs := append(append([]interface{}{}, args...), pruneBatchSize)
	return runPruneBatches(ctx, component, pruneBatchSize, func() (int64, error) {
		res, err := s.WriterExec(component, query, batchArgs...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	})
}

// PruneOldPackets deletes transmissions (and their child observations)
// older than `days`, in batches of prunePacketBatchSize transmissions.
// Returns count of transmissions deleted. On cancellation it returns the
// count deleted so far and ctx.Err().
//
// Owned by the ingestor per #1283: the writer process is the only one
// allowed to hold the DB write lock; previously this lived in
// cmd/server/db.go and raced ingestor INSERTs (SQLITE_BUSY).
func (s *Store) PruneOldPackets(ctx context.Context, days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)

	// Both statements select the same victims: the oldest N by
	// (first_seen, id). id is unique, so the order is total and — inside
	// one transaction on our single connection — both subqueries return
	// the identical set. Walks idx_transmissions_first_seen.
	const victims = `SELECT id FROM transmissions WHERE first_seen < ? ORDER BY first_seen, id LIMIT ?`

	n, err := runPruneBatches(ctx, "prune_packets", prunePacketBatchSize, func() (int64, error) {
		var deleted int64
		// Tagged for writer-perf visibility (#1340).
		err := s.WriterTx("prune_packets", func(tx *sql.Tx) error {
			// Delete child observations first (no CASCADE in SQLite).
			if _, err := tx.Exec(`DELETE FROM observations WHERE transmission_id IN (`+victims+`)`,
				cutoff, prunePacketBatchSize); err != nil {
				return fmt.Errorf("prune observations: %w", err)
			}
			res, err := tx.Exec(`DELETE FROM transmissions WHERE id IN (`+victims+`)`,
				cutoff, prunePacketBatchSize)
			if err != nil {
				return fmt.Errorf("prune transmissions: %w", err)
			}
			deleted, _ = res.RowsAffected()
			return nil
		})
		return deleted, err
	})
	if n > 0 {
		log.Printf("[prune] deleted %d transmissions older than %d days", n, days)
	}
	return n, err
}

// PruneOldClientReceptions deletes mobile client-RX coverage rows older than
// `days` (by rx_at, batched), and client_observers (companion names) whose
// last_seen has aged out. This bounds the otherwise-unbounded
// client_receptions table the opt-in coverage feature feeds. 0 disables.
// Owned by the ingestor writer (#1283). Returns the number of
// client_receptions rows deleted.
func (s *Store) PruneOldClientReceptions(ctx context.Context, days int) (int64, error) {
	if days <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)

	n, err := s.deleteInBatches(ctx, "prune_client_receptions",
		`DELETE FROM client_receptions WHERE id IN (
			SELECT id FROM client_receptions WHERE rx_at < ? LIMIT ?)`, cutoff)
	if n > 0 {
		log.Printf("[prune] deleted %d client_receptions older than %d days", n, days)
	}
	if err != nil {
		return n, fmt.Errorf("prune client_receptions: %w", err)
	}
	// Drop companion name rows not refreshed within the window. One row
	// per companion device, so this stays a single statement.
	if _, err := s.WriterExec("prune_client_receptions",
		`DELETE FROM client_observers WHERE last_seen < ?`, cutoff); err != nil {
		return n, fmt.Errorf("prune client_observers: %w", err)
	}
	return n, nil
}

// SoftDeleteBlacklistedObservers marks observers in the blacklist as
// inactive=1 so they are hidden from API responses. Owned by ingestor
// per #1287. Runs once at startup.
func (s *Store) SoftDeleteBlacklistedObservers(blacklist []string) {
	n, err := dbschema.SoftDeleteBlacklistedObservers(s.db, blacklist)
	if err != nil {
		log.Printf("[observer-blacklist] warning: soft-delete failed: %v", err)
		return
	}
	if n > 0 {
		log.Printf("[observer-blacklist] soft-deleted %d blacklisted observer(s)", n)
	}
}

// PruneNeighborEdges deletes rows older than maxAgeDays from
// neighbor_edges. Owned by the ingestor per #1287 (was in cmd/server).
// Returns DB rows deleted.
func (s *Store) PruneNeighborEdges(maxAgeDays int) (int64, error) {
	if maxAgeDays <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-time.Duration(maxAgeDays) * 24 * time.Hour).Format(time.RFC3339)
	res, err := s.db.Exec("DELETE FROM neighbor_edges WHERE last_seen < ?", cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune neighbor_edges: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		log.Printf("[neighbor-prune] removed %d DB rows older than %d days", n, maxAgeDays)
	}
	return n, nil
}

// ─── from_pubkey backfill (#1143) ──────────────────────────────────────────
//
// Moved from cmd/server/from_pubkey_migration.go in #1287. Runs from the
// ingestor's maintenance loop. Populates transmissions.from_pubkey for
// ADVERT rows whose value is still NULL, by parsing decoded_json.pubKey.

// FromPubkeyBackfillStats holds progress for /api/healthz exposure.
// The ingestor exposes these via stats_file.go so the server can read
// them without writing.
type FromPubkeyBackfillStats struct {
	Total     int64 `json:"total"`
	Processed int64 `json:"processed"`
	Done      bool  `json:"done"`
}

// BackfillFromPubkey scans transmissions where from_pubkey IS NULL and
// payload_type = 4 (ADVERT) and populates from_pubkey from decoded_json.
// Chunked + yields between batches. Safe to call repeatedly; once a row
// is set to either "" or hex it never matches the WHERE clause again.
func (s *Store) BackfillFromPubkey(chunkSize int, yieldDuration time.Duration, progress func(total, processed int64, done bool)) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[backfill] from_pubkey panic recovered: %v", r)
		}
		if progress != nil {
			progress(0, 0, true) // signal done; values overwritten below if collected
		}
	}()
	if chunkSize <= 0 {
		chunkSize = 5000
	}

	var total int64
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM transmissions WHERE from_pubkey IS NULL AND payload_type = 4",
	).Scan(&total); err != nil {
		log.Printf("[backfill] from_pubkey count error: %v", err)
		return
	}
	if total == 0 {
		log.Println("[backfill] from_pubkey: nothing to do")
		if progress != nil {
			progress(0, 0, true)
		}
		return
	}
	if progress != nil {
		progress(total, 0, false)
	}
	log.Printf("[backfill] from_pubkey starting: %d ADVERT rows", total)

	stmt, err := s.db.Prepare("UPDATE transmissions SET from_pubkey = ? WHERE id = ?")
	if err != nil {
		log.Printf("[backfill] from_pubkey prepare: %v", err)
		return
	}
	defer stmt.Close()

	var processed int64
	for {
		rows, err := s.db.Query(
			"SELECT id, decoded_json FROM transmissions WHERE from_pubkey IS NULL AND payload_type = 4 LIMIT ?",
			chunkSize)
		if err != nil {
			log.Printf("[backfill] from_pubkey select: %v", err)
			return
		}
		type row struct {
			id int64
			pk string
		}
		batch := make([]row, 0, chunkSize)
		for rows.Next() {
			var id int64
			var dj sql.NullString
			if err := rows.Scan(&id, &dj); err != nil {
				continue
			}
			batch = append(batch, row{id: id, pk: extractPubkeyFromAdvertJSON(dj.String)})
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}

		tx, err := s.db.Begin()
		if err != nil {
			log.Printf("[backfill] from_pubkey begin tx: %v", err)
			return
		}
		txStmt := tx.Stmt(stmt)
		for _, b := range batch {
			// Sentinel: "" = scanned-no-pubkey (so the WHERE clause
			// won't keep rescanning this row). hex = real pubkey.
			var val interface{} = ""
			if b.pk != "" {
				val = b.pk
			}
			if _, err := txStmt.Exec(val, b.id); err != nil {
				log.Printf("[backfill] from_pubkey update id=%d: %v", b.id, err)
			}
		}
		if err := tx.Commit(); err != nil {
			log.Printf("[backfill] from_pubkey commit: %v", err)
			return
		}
		processed += int64(len(batch))
		if progress != nil {
			progress(total, processed, false)
		}
		if len(batch) < chunkSize {
			break
		}
		if yieldDuration > 0 {
			time.Sleep(yieldDuration)
		}
	}
	log.Printf("[backfill] from_pubkey complete: %d rows processed", processed)
	if progress != nil {
		progress(total, processed, true)
	}
}

// extractPubkeyFromAdvertJSON parses an ADVERT decoded_json blob and
// returns the pubKey field, or "" if absent/invalid.
func extractPubkeyFromAdvertJSON(s string) string {
	if s == "" {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return ""
	}
	if v, ok := m["pubKey"].(string); ok {
		return v
	}
	return ""
}
