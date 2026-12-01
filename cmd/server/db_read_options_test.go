package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

// newEmptyDBFile creates a minimal SQLite file that the read-only server
// connection can open (mode=ro requires the file to exist).
func newEmptyDBFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "read-opts.db")
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`CREATE TABLE observations (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadConnOptionsFromConfig_Defaults(t *testing.T) {
	o := ReadConnOptionsFromConfig(nil)
	if o.MmapSizeBytes != 2047*1024*1024 {
		t.Errorf("MmapSizeBytes = %d, want %d", o.MmapSizeBytes, 2047*1024*1024)
	}
	if o.CacheSizeKiB != 64*1024 {
		t.Errorf("CacheSizeKiB = %d, want %d", o.CacheSizeKiB, 64*1024)
	}
	if o.BusyTimeoutMs != 5000 {
		t.Errorf("BusyTimeoutMs = %d, want 5000", o.BusyTimeoutMs)
	}
}

func TestReadConnOptionsFromConfig_Configured(t *testing.T) {
	o := ReadConnOptionsFromConfig(&DBConfig{MmapSizeMB: 128, CacheSizeMB: 512, BusyTimeoutMs: 1234})
	if o.MmapSizeBytes != 128*1024*1024 || o.CacheSizeKiB != 512*1024 || o.BusyTimeoutMs != 1234 {
		t.Errorf("unexpected options: %+v", o)
	}
}

// The modernc driver only understands `_pragma=name(value)`. The old DSN
// used mattn-style `_busy_timeout=` / `_journal_mode=` keys, which modernc
// silently ignores — so the server ran with busy_timeout=0. Guard the format.
func TestReadOnlyDSN_UsesModerncPragmaSyntax(t *testing.T) {
	dsn := readOnlyDSN("/data/meshcore.db", ReadConnOptions{MmapSizeBytes: 1048576, CacheSizeKiB: 2048, BusyTimeoutMs: 5000})
	for _, want := range []string{
		"file:/data/meshcore.db?",
		"mode=ro",
		"_pragma=busy_timeout(5000)",
		"_pragma=mmap_size(1048576)",
		"_pragma=cache_size(-2048)",
		"_pragma=temp_store(MEMORY)",
	} {
		if !strings.Contains(dsn, want) {
			t.Errorf("DSN %q missing %q", dsn, want)
		}
	}
	for _, bad := range []string{"_busy_timeout=", "_journal_mode="} {
		if strings.Contains(dsn, bad) {
			t.Errorf("DSN %q contains driver-ignored key %q", dsn, bad)
		}
	}
}

type connPragmas struct {
	busyTimeout, mmapSize, cacheSize, tempStore int64
}

func readConnPragmas(t *testing.T, c *sql.Conn) connPragmas {
	t.Helper()
	ctx := context.Background()
	var p connPragmas
	for _, q := range []struct {
		sql string
		dst *int64
	}{
		{"PRAGMA busy_timeout", &p.busyTimeout},
		{"PRAGMA mmap_size", &p.mmapSize},
		{"PRAGMA cache_size", &p.cacheSize},
		{"PRAGMA temp_store", &p.tempStore},
	} {
		if err := c.QueryRowContext(ctx, q.sql).Scan(q.dst); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	return p
}

// Every pooled connection must carry the tuning, not just the first one —
// a PRAGMA run once via db.Exec would only reach a single pool member.
func TestOpenDBWithOptions_AppliesPragmasToEveryPooledConn(t *testing.T) {
	path := newEmptyDBFile(t)
	opts := ReadConnOptions{MmapSizeBytes: 64 * 1024 * 1024, CacheSizeKiB: 8 * 1024, BusyTimeoutMs: 4321}
	db, err := OpenDBWithOptions(path, opts)
	if err != nil {
		t.Fatalf("OpenDBWithOptions: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conns := make([]*sql.Conn, 0, readPoolMaxOpen)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for i := 0; i < readPoolMaxOpen; i++ { // hold all at once → distinct connections
		c, err := db.conn.Conn(ctx)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		p := readConnPragmas(t, c)
		if p.busyTimeout != 4321 {
			t.Errorf("conn %d busy_timeout = %d, want 4321", i, p.busyTimeout)
		}
		if p.mmapSize != opts.MmapSizeBytes {
			t.Errorf("conn %d mmap_size = %d, want %d", i, p.mmapSize, opts.MmapSizeBytes)
		}
		if p.cacheSize != -opts.CacheSizeKiB {
			t.Errorf("conn %d cache_size = %d, want %d", i, p.cacheSize, -opts.CacheSizeKiB)
		}
		if p.tempStore != 2 { // 2 = MEMORY
			t.Errorf("conn %d temp_store = %d, want 2 (MEMORY)", i, p.tempStore)
		}
	}
	if db.readOpts != opts {
		t.Errorf("db.readOpts = %+v, want %+v", db.readOpts, opts)
	}
}

// Regression: OpenDB(path) previously left busy_timeout at 0.
func TestOpenDB_DefaultsSetBusyTimeout(t *testing.T) {
	db, err := OpenDB(newEmptyDBFile(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := db.conn.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if p := readConnPragmas(t, c); p.busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", p.busyTimeout)
	}
}

// /api/perf/sqlite must report the tuning SQLite actually applied (read
// back via PRAGMA) next to what was configured, so a clamp or a DSN
// regression is visible on the perf page.
func TestPerfSqliteEndpoint_ReportsReadTuning(t *testing.T) {
	opts := ReadConnOptions{MmapSizeBytes: 32 * 1024 * 1024, CacheSizeKiB: 16 * 1024, BusyTimeoutMs: 2500}
	db, err := OpenDBWithOptions(newEmptyDBFile(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := NewServer(db, &Config{Port: 3000}, NewHub())
	router := mux.NewRouter()
	srv.RegisterRoutes(router)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/perf/sqlite", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got PerfSqliteResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got.MmapSizeBytes != opts.MmapSizeBytes {
		t.Errorf("mmapSizeBytes = %d, want %d", got.MmapSizeBytes, opts.MmapSizeBytes)
	}
	if got.MmapConfiguredBytes != opts.MmapSizeBytes {
		t.Errorf("mmapConfiguredBytes = %d, want %d", got.MmapConfiguredBytes, opts.MmapSizeBytes)
	}
	if got.CacheSizeBytesPerConn != opts.CacheSizeKiB*1024 {
		t.Errorf("cacheSizeBytesPerConn = %d, want %d", got.CacheSizeBytesPerConn, opts.CacheSizeKiB*1024)
	}
	if got.PoolConns != readPoolMaxOpen {
		t.Errorf("poolConns = %d, want %d", got.PoolConns, readPoolMaxOpen)
	}
	if got.BusyTimeoutMs != 2500 {
		t.Errorf("busyTimeoutMs = %d, want 2500", got.BusyTimeoutMs)
	}
}

func TestCacheSizeBytes(t *testing.T) {
	// Negative PRAGMA cache_size is KiB; positive is a page count.
	if got := cacheSizeBytes(-2048, 4096); got != 2048*1024 {
		t.Errorf("negative: got %d", got)
	}
	if got := cacheSizeBytes(100, 4096); got != 100*4096 {
		t.Errorf("positive: got %d", got)
	}
	if got := cacheSizeBytes(0, 4096); got != 0 {
		t.Errorf("zero: got %d", got)
	}
}
