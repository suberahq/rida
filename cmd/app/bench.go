package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"time"

	"github.com/suberahq/rida/internal/core"
	"github.com/suberahq/rida/internal/driver"
)

// BenchService drives the spike's measurement run. It does nothing unless
// RIDA_BENCH=1 is set; the UI then connects to the compose database, runs the
// acceptance scenarios, reports through Report and the app quits.
//
// Settings, all optional:
//
//	RIDA_BENCH_HOST, RIDA_BENCH_PORT, RIDA_BENCH_DATABASE, RIDA_BENCH_USER,
//	RIDA_BENCH_PASSWORD  connection (defaults match docker-compose.yml)
//	RIDA_BENCH_OUT       report path (default bench-<os>-<arch>.json)
type BenchService struct {
	mgr     *core.Manager
	quit    func()
	enabled bool
	cfg     driver.ConnConfig
	out     string
}

func newBenchService(mgr *core.Manager, quit func()) *BenchService {
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	port, _ := strconv.Atoi(env("RIDA_BENCH_PORT", "5432"))
	return &BenchService{
		mgr:     mgr,
		quit:    quit,
		enabled: os.Getenv("RIDA_BENCH") == "1",
		cfg: driver.ConnConfig{
			Host:     env("RIDA_BENCH_HOST", "localhost"),
			Port:     port,
			Database: env("RIDA_BENCH_DATABASE", "rida"),
			User:     env("RIDA_BENCH_USER", "rida"),
			Password: env("RIDA_BENCH_PASSWORD", "rida"),
			Options:  map[string]string{"sslmode": "disable"},
		},
		out: env("RIDA_BENCH_OUT", fmt.Sprintf("bench-%s-%s.json", runtime.GOOS, runtime.GOARCH)),
	}
}

// Enabled reports whether this run is a benchmark run.
func (b *BenchService) Enabled() bool { return b.enabled }

// Connect opens a session to the benchmark database. The credentials stay in
// this process.
func (b *BenchService) Connect(ctx context.Context) (core.SessionInfo, error) {
	if !b.enabled {
		return core.SessionInfo{}, fmt.Errorf("benchmark mode is off")
	}
	return b.mgr.Connect(ctx, "postgres", b.cfg)
}

// MemSample is the Go side's memory use, in MiB.
type MemSample struct {
	HeapInuseMiB float64 `json:"heapInuseMiB"`
	SysMiB       float64 `json:"sysMiB"`
}

// GoMemory samples the Go heap.
func (b *BenchService) GoMemory() MemSample {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return MemSample{HeapInuseMiB: float64(ms.HeapInuse) / (1 << 20), SysMiB: float64(ms.Sys) / (1 << 20)}
}

// Report writes the UI's measurements, with platform details, and quits.
func (b *BenchService) Report(results string) error {
	if !b.enabled {
		return fmt.Errorf("benchmark mode is off")
	}
	var parsed any
	if err := json.Unmarshal([]byte(results), &parsed); err != nil {
		return err
	}
	report := map[string]any{
		"os":        runtime.GOOS,
		"arch":      runtime.GOARCH,
		"goVersion": runtime.Version(),
		"cpus":      runtime.NumCPU(),
		"at":        time.Now().UTC().Format(time.RFC3339),
		"results":   parsed,
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(b.out, data, 0o644); err != nil {
		return err
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		b.quit()
	}()
	return nil
}
