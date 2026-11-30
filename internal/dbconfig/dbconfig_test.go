package dbconfig

import "testing"

func TestGetIncrementalVacuumPages_Default(t *testing.T) {
	var c *DBConfig
	if got := c.GetIncrementalVacuumPages(); got != 1024 {
		t.Fatalf("nil DBConfig: got %d, want 1024", got)
	}
	c = &DBConfig{}
	if got := c.GetIncrementalVacuumPages(); got != 1024 {
		t.Fatalf("zero DBConfig: got %d, want 1024", got)
	}
}

func TestGetIncrementalVacuumPages_Configured(t *testing.T) {
	c := &DBConfig{IncrementalVacuumPages: 512}
	if got := c.GetIncrementalVacuumPages(); got != 512 {
		t.Fatalf("got %d, want 512", got)
	}
}

// --- Server read-connection tuning (mmap / page cache / busy timeout) ---

func TestReadTuning_Defaults(t *testing.T) {
	for name, c := range map[string]*DBConfig{"nil": nil, "zero": {}} {
		if got := c.GetMmapSizeMB(); got != DefaultMmapSizeMB {
			t.Errorf("%s: GetMmapSizeMB = %d, want %d", name, got, DefaultMmapSizeMB)
		}
		if got := c.GetCacheSizeMB(); got != DefaultCacheSizeMB {
			t.Errorf("%s: GetCacheSizeMB = %d, want %d", name, got, DefaultCacheSizeMB)
		}
		if got := c.GetBusyTimeoutMs(); got != DefaultBusyTimeoutMs {
			t.Errorf("%s: GetBusyTimeoutMs = %d, want %d", name, got, DefaultBusyTimeoutMs)
		}
	}
}

func TestReadTuning_Configured(t *testing.T) {
	c := &DBConfig{MmapSizeMB: 256, CacheSizeMB: 512, BusyTimeoutMs: 2500}
	if got := c.GetMmapSizeMB(); got != 256 {
		t.Errorf("GetMmapSizeMB = %d, want 256", got)
	}
	if got := c.GetCacheSizeMB(); got != 512 {
		t.Errorf("GetCacheSizeMB = %d, want 512", got)
	}
	if got := c.GetBusyTimeoutMs(); got != 2500 {
		t.Errorf("GetBusyTimeoutMs = %d, want 2500", got)
	}
}

func TestReadTuning_NegativeFallsBackToDefault(t *testing.T) {
	c := &DBConfig{MmapSizeMB: -1, CacheSizeMB: -1, BusyTimeoutMs: -1}
	if got := c.GetMmapSizeMB(); got != DefaultMmapSizeMB {
		t.Errorf("GetMmapSizeMB = %d, want default %d", got, DefaultMmapSizeMB)
	}
	if got := c.GetCacheSizeMB(); got != DefaultCacheSizeMB {
		t.Errorf("GetCacheSizeMB = %d, want default %d", got, DefaultCacheSizeMB)
	}
	if got := c.GetBusyTimeoutMs(); got != DefaultBusyTimeoutMs {
		t.Errorf("GetBusyTimeoutMs = %d, want default %d", got, DefaultBusyTimeoutMs)
	}
}

func TestReadTuning_ClampedToMax(t *testing.T) {
	c := &DBConfig{MmapSizeMB: 8192, CacheSizeMB: 100000}
	if got := c.GetMmapSizeMB(); got != MaxMmapSizeMB {
		t.Errorf("GetMmapSizeMB = %d, want clamp %d", got, MaxMmapSizeMB)
	}
	if !c.MmapSizeClamped() {
		t.Error("MmapSizeClamped should be true for 8192")
	}
	if got := c.GetCacheSizeMB(); got != MaxCacheSizeMB {
		t.Errorf("GetCacheSizeMB = %d, want clamp %d", got, MaxCacheSizeMB)
	}
	if !c.CacheSizeClamped() {
		t.Error("CacheSizeClamped should be true for 100000")
	}
	ok := &DBConfig{MmapSizeMB: MaxMmapSizeMB, CacheSizeMB: MaxCacheSizeMB}
	if ok.MmapSizeClamped() || ok.CacheSizeClamped() {
		t.Error("values exactly at the max must not report clamped")
	}
	var nilCfg *DBConfig
	if nilCfg.MmapSizeClamped() || nilCfg.CacheSizeClamped() {
		t.Error("nil config must not report clamped")
	}
}
