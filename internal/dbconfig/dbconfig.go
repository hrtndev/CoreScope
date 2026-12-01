// Package dbconfig provides the shared DBConfig struct used by both the server
// and ingestor binaries for SQLite vacuum, maintenance and read-connection
// tuning settings (#919, #921).
package dbconfig

// DBConfig controls SQLite vacuum and maintenance behavior (#919).
type DBConfig struct {
	VacuumOnStartup        bool `json:"vacuumOnStartup"`        // one-time full VACUUM on startup if auto_vacuum is not INCREMENTAL
	IncrementalVacuumPages int  `json:"incrementalVacuumPages"` // pages returned to OS per reaper cycle (default 1024)

	// Load controls chunked startup loading (#1009).
	Load *LoadConfig `json:"load,omitempty"`

	// Server read-only connection tuning. Applied as PRAGMAs on every
	// pooled connection when cmd/server opens the DB, so changes need a
	// server restart. The ingestor does not read these.
	MmapSizeMB    int `json:"mmapSizeMB"`    // memory-mapped I/O window, shared via the OS page cache (default 2047, max 2047)
	CacheSizeMB   int `json:"cacheSizeMB"`   // private page cache PER pooled connection (default 64, max 4096)
	BusyTimeoutMs int `json:"busyTimeoutMs"` // how long a read waits on a lock before SQLITE_BUSY (default 5000)
}

const (
	// MaxMmapSizeMB is the largest mmap window the bundled SQLite build
	// honours: modernc.org/sqlite compiles with SQLITE_MAX_MMAP_SIZE =
	// 2147418112 bytes (just under 2 GiB). Larger requests are silently
	// truncated by SQLite, so we clamp explicitly and log instead.
	MaxMmapSizeMB     = 2047
	DefaultMmapSizeMB = 2047

	// DefaultCacheSizeMB is deliberately modest: it is allocated per
	// pooled connection, and small (e.g. ARM) hosts share this default.
	// Large deployments should raise it in config.json.
	DefaultCacheSizeMB = 64
	MaxCacheSizeMB     = 4096

	DefaultBusyTimeoutMs = 5000
)

// LoadConfig controls the chunked startup-load behavior (#1009).
type LoadConfig struct {
	// ChunkSize is the number of transmission rows fetched per chunk
	// during PacketStore.LoadChunked. 0/unset → 10000.
	ChunkSize int `json:"chunkSize"`
}

// GetIncrementalVacuumPages returns the configured pages or 1024 default.
func (c *DBConfig) GetIncrementalVacuumPages() int {
	if c != nil && c.IncrementalVacuumPages > 0 {
		return c.IncrementalVacuumPages
	}
	return 1024
}

// GetLoadChunkSize returns the configured chunk size or 10000 default (#1009).
func (c *DBConfig) GetLoadChunkSize() int {
	if c != nil && c.Load != nil && c.Load.ChunkSize > 0 {
		return c.Load.ChunkSize
	}
	return 10000
}

// GetMmapSizeMB returns the configured mmap window in MiB, defaulting to
// DefaultMmapSizeMB and clamped to MaxMmapSizeMB.
func (c *DBConfig) GetMmapSizeMB() int {
	if c == nil || c.MmapSizeMB <= 0 {
		return DefaultMmapSizeMB
	}
	if c.MmapSizeMB > MaxMmapSizeMB {
		return MaxMmapSizeMB
	}
	return c.MmapSizeMB
}

// MmapSizeClamped reports whether the configured mmap size exceeded MaxMmapSizeMB.
func (c *DBConfig) MmapSizeClamped() bool {
	return c != nil && c.MmapSizeMB > MaxMmapSizeMB
}

// GetCacheSizeMB returns the per-connection page cache in MiB, defaulting
// to DefaultCacheSizeMB and clamped to MaxCacheSizeMB.
func (c *DBConfig) GetCacheSizeMB() int {
	if c == nil || c.CacheSizeMB <= 0 {
		return DefaultCacheSizeMB
	}
	if c.CacheSizeMB > MaxCacheSizeMB {
		return MaxCacheSizeMB
	}
	return c.CacheSizeMB
}

// CacheSizeClamped reports whether the configured cache size exceeded MaxCacheSizeMB.
func (c *DBConfig) CacheSizeClamped() bool {
	return c != nil && c.CacheSizeMB > MaxCacheSizeMB
}

// GetBusyTimeoutMs returns the read busy timeout in ms, defaulting to
// DefaultBusyTimeoutMs.
func (c *DBConfig) GetBusyTimeoutMs() int {
	if c == nil || c.BusyTimeoutMs <= 0 {
		return DefaultBusyTimeoutMs
	}
	return c.BusyTimeoutMs
}
