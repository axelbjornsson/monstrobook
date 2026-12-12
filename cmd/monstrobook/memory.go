package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/metrics"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"
)

const memoryDiagnosticsEnv = "MONSTROBOOK_MEMORY_DIAGNOSTICS"

type memoryDiagnostics struct {
	dir       string
	file      *os.File
	mu        sync.Mutex
	closeOnce sync.Once
	stop      chan struct{}
	done      chan struct{}
	closed    bool
	started   bool
}

type memorySnapshot struct {
	Time    time.Time         `json:"time"`
	Stage   string            `json:"stage"`
	Metrics map[string]any    `json:"metrics"`
	Proc    map[string]uint64 `json:"proc,omitempty"`
	Cgroup  map[string]any    `json:"cgroup,omitempty"`
}

// startMemoryDiagnostics enables local diagnostics only when the environment
// variable names an output directory. Startup profiles are written before DB
// initialization; the caller starts sampling before opening the database.
func startMemoryDiagnostics() (*memoryDiagnostics, error) {
	dir := strings.TrimSpace(os.Getenv(memoryDiagnosticsEnv))
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create memory diagnostics directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("secure memory diagnostics directory: %w", err)
	}
	d := &memoryDiagnostics{dir: dir, stop: make(chan struct{}), done: make(chan struct{})}
	file, err := os.OpenFile(filepath.Join(dir, "samples.ndjson"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open memory diagnostics samples: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure memory diagnostics samples: %w", err)
	}
	d.file = file
	if err := d.writeProfiles("startup"); err != nil {
		d.Close()
		return nil, err
	}
	d.Snapshot("startup")
	return d, nil
}

func (d *memoryDiagnostics) Start() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.closed || d.started {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.mu.Unlock()
	go func() {
		defer close(d.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				d.Snapshot("sample")
			case <-d.stop:
				return
			}
		}
	}()
}

func (d *memoryDiagnostics) Snapshot(stage string) {
	if d == nil {
		return
	}
	snapshot := memorySnapshot{Time: time.Now().UTC(), Stage: stage, Metrics: readRuntimeMetrics(), Proc: readProcStatus(), Cgroup: readCgroup()}
	data, err := json.Marshal(snapshot)
	if err == nil {
		data = append(data, '\n')
		d.mu.Lock()
		if !d.closed {
			_, err = d.file.Write(data)
		}
		d.mu.Unlock()
	}
	if err != nil {
		slog.Error("memory diagnostics snapshot failed", "error", err)
	}
}

func (d *memoryDiagnostics) Close() {
	if d == nil {
		return
	}
	d.closeOnce.Do(d.close)
}

func (d *memoryDiagnostics) close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	started := d.started
	d.mu.Unlock()
	close(d.stop)
	if started {
		<-d.done
	}
	d.Snapshot("shutdown")
	if err := d.writeProfiles("shutdown"); err != nil {
		slog.Error("memory diagnostics profile failed", "error", err)
	}
	d.mu.Lock()
	d.closed = true
	if err := d.file.Close(); err != nil {
		slog.Error("memory diagnostics close failed", "error", err)
	}
	d.mu.Unlock()
}

func (d *memoryDiagnostics) writeProfiles(stage string) error {
	for _, profile := range []struct {
		name  string
		write func(*os.File) error
	}{
		{"heap", func(f *os.File) error { return pprof.WriteHeapProfile(f) }},
		{"allocs", func(f *os.File) error { return pprof.Lookup("allocs").WriteTo(f, 0) }},
	} {
		path := filepath.Join(d.dir, stage+"-"+profile.name+".pprof")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("create %s profile: %w", stage+"-"+profile.name, err)
		}
		if err = f.Chmod(0o600); err == nil {
			err = profile.write(f)
		}
		closeErr := f.Close()
		if err != nil {
			return fmt.Errorf("write %s profile: %w", stage+"-"+profile.name, err)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s profile: %w", stage+"-"+profile.name, closeErr)
		}
	}
	return nil
}

func readRuntimeMetrics() map[string]any {
	var samples []metrics.Sample
	for _, description := range metrics.All() {
		if strings.HasPrefix(description.Name, "/memory/classes/") || strings.HasPrefix(description.Name, "/gc/") ||
			strings.HasPrefix(description.Name, "/cpu/classes/gc/") || description.Name == "/sched/goroutines:goroutines" {
			samples = append(samples, metrics.Sample{Name: description.Name})
		}
	}
	metrics.Read(samples)
	result := make(map[string]any, len(samples))
	for _, sample := range samples {
		switch sample.Value.Kind() {
		case metrics.KindUint64:
			result[sample.Name] = sample.Value.Uint64()
		case metrics.KindFloat64:
			result[sample.Name] = sample.Value.Float64()
		case metrics.KindFloat64Histogram:
			histogram := sample.Value.Float64Histogram()
			buckets := make([]string, len(histogram.Buckets))
			for i, bucket := range histogram.Buckets {
				buckets[i] = strconv.FormatFloat(bucket, 'g', -1, 64)
			}
			result[sample.Name] = map[string]any{"buckets": buckets, "counts": histogram.Counts}
		}
	}
	return result
}

func readProcStatus() map[string]uint64 {
	allowed := map[string]bool{"VmPeak": true, "VmSize": true, "VmRSS": true, "VmHWM": true, "VmSwap": true,
		"Rss": true, "Pss": true, "Pss_Anon": true, "Pss_File": true, "Private_Clean": true, "Private_Dirty": true,
		"Shared_Clean": true, "Shared_Dirty": true, "Anonymous": true, "Swap": true}
	result := map[string]uint64{}
	if file, err := os.Open("/proc/self/status"); err == nil {
		for key, value := range parseProcValues(file, allowed) {
			result[key] = value
		}
		_ = file.Close()
	}
	if file, err := os.Open("/proc/self/smaps_rollup"); err == nil {
		for key, value := range parseProcValues(file, allowed) {
			result["smaps_"+key] = value
		}
		_ = file.Close()
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func parseProcValues(file *os.File, allowed map[string]bool) map[string]uint64 {
	result := make(map[string]uint64, len(allowed))
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), ":")
		if !ok || !allowed[key] {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		parsed, err := strconv.ParseUint(fields[0], 10, 64)
		if err == nil {
			result[key] = parsed // proc status memory values are kB
		}
	}
	return result
}

func readCgroup() map[string]any {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil
	}
	result := map[string]any{}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		base := ""
		if parts[1] == "" { // cgroup v2
			base = filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(filepath.Clean(parts[2]), "/"))
			readCgroupFiles(result, base, "v2")
		} else if hasController(parts[1], "memory") { // cgroup v1
			base = filepath.Join("/sys/fs/cgroup/memory", strings.TrimPrefix(filepath.Clean(parts[2]), "/"))
			readCgroupFiles(result, base, "v1")
		}
	}
	// Some containers expose the current cgroup files at the mount root while
	// keeping a host-relative path in /proc/self/cgroup.
	if len(result) == 0 {
		readCgroupFiles(result, "/sys/fs/cgroup", "v2")
		if len(result) == 0 {
			readCgroupFiles(result, "/sys/fs/cgroup/memory", "v1")
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func hasController(list, controller string) bool {
	for _, name := range strings.Split(list, ",") {
		if name == controller {
			return true
		}
	}
	return false
}

func readCgroupFiles(out map[string]any, dir, version string) {
	if version == "v2" {
		if value, err := readUintFile(filepath.Join(dir, "memory.current")); err == nil {
			out["memory.current"] = value
		}
		if value, err := readKeyValues(filepath.Join(dir, "memory.stat")); err == nil {
			out["memory.stat"] = value
		}
	} else {
		if value, err := readUintFile(filepath.Join(dir, "memory.usage_in_bytes")); err == nil {
			out["memory.usage_in_bytes"] = value
		}
		if value, err := readKeyValues(filepath.Join(dir, "memory.stat")); err == nil {
			out["memory.stat"] = value
		}
	}
}

func readUintFile(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

func readKeyValues(path string) (map[string]uint64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	result := map[string]uint64{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 || len(result) >= 64 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err == nil {
			result[fields[0]] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(result) == 0 {
		return nil, errors.New("no cgroup memory stats")
	}
	return result, nil
}
