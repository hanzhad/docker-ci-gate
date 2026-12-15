package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

const (
	defaultMemInfoPath = "/proc/meminfo"
	defaultLoadAvgPath = "/proc/loadavg"
)

// MachineMetrics holds host memory, load, and active admission limits for one tick.
type MachineMetrics struct {
	MemoryAvailMB *int
	MemoryFloorMB int
	LoadAvg1m     *float64
	LoadCeiling   float64
}

// SysInfoReader reads host memory, load, and machine-limits overrides without crashing.
type SysInfoReader struct {
	MemInfoPath string
	LoadAvgPath string
	LimitsDir   string
	logf        func(format string, args ...any)

	memInfoWarned     bool
	loadAvgWarned     bool
	memoryFloorWarned bool
	loadCeilingWarned bool
}

// NewSysInfoReader builds a SysInfoReader using cfg.Paths.MachineLimitsDir and Linux procfs paths.
func NewSysInfoReader(cfg config.Config, logf func(string, ...any)) *SysInfoReader {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &SysInfoReader{
		MemInfoPath: defaultMemInfoPath,
		LoadAvgPath: defaultLoadAvgPath,
		LimitsDir:   cfg.Paths.MachineLimitsDir,
		logf:        logf,
	}
}

// Read gathers host memory, load average, and machine-limits overrides, logging once on unreadable files.
func (r *SysInfoReader) Read(cfg config.Config) MachineMetrics {
	limitsDir := r.LimitsDir
	if limitsDir == "" {
		limitsDir = cfg.Paths.MachineLimitsDir
	}

	memFloor := r.readIntLimit(
		filepath.Join(limitsDir, "memory-floor-mb"),
		cfg.MemoryFloorMiB,
		&r.memoryFloorWarned,
		"memory-floor-mb",
	)
	loadCeiling := r.readFloatLimit(
		filepath.Join(limitsDir, "load-ceiling"),
		cfg.MaxLoadAvg,
		&r.loadCeilingWarned,
		"load-ceiling",
	)

	memAvail := r.readMemAvailableMB()
	load1m := r.readLoadAvg1m()

	return MachineMetrics{
		MemoryAvailMB: memAvail,
		MemoryFloorMB: memFloor,
		LoadAvg1m:     load1m,
		LoadCeiling:   loadCeiling,
	}
}

func (r *SysInfoReader) readIntLimit(path string, fallback int, warned *bool, label string) int {
	if strings.TrimSpace(path) == "" {
		return fallback
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !*warned {
			r.logf("cannot read %s from %s (%v) — using default %d", label, path, err, fallback)
			*warned = true
		}
		return fallback
	}
	val, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || val < 0 {
		if !*warned {
			r.logf("invalid %s in %s — using default %d", label, path, fallback)
			*warned = true
		}
		return fallback
	}
	*warned = false
	return val
}

func (r *SysInfoReader) readFloatLimit(path string, fallback float64, warned *bool, label string) float64 {
	if strings.TrimSpace(path) == "" {
		return fallback
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !*warned {
			r.logf("cannot read %s from %s (%v) — using default %.2f", label, path, err, fallback)
			*warned = true
		}
		return fallback
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	if err != nil {
		if !*warned {
			r.logf("invalid %s in %s — using default %.2f", label, path, fallback)
			*warned = true
		}
		return fallback
	}
	*warned = false
	return val
}

func (r *SysInfoReader) readMemAvailableMB() *int {
	path := r.MemInfoPath
	if path == "" {
		path = defaultMemInfoPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !r.memInfoWarned {
			r.logf("cannot read MemAvailable from %s (%v) — admitting without memory check", path, err)
			r.memInfoWarned = true
		}
		return nil
	}

	mb, err := parseMemAvailableMiB(string(data))
	if err != nil {
		if !r.memInfoWarned {
			r.logf("cannot parse MemAvailable from %s (%v) — admitting without memory check", path, err)
			r.memInfoWarned = true
		}
		return nil
	}
	r.memInfoWarned = false
	return &mb
}

func (r *SysInfoReader) readLoadAvg1m() *float64 {
	path := r.LoadAvgPath
	if path == "" {
		path = defaultLoadAvgPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !r.loadAvgWarned {
			r.logf("cannot read load average from %s (%v) — admitting without load check", path, err)
			r.loadAvgWarned = true
		}
		return nil
	}

	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		if !r.loadAvgWarned {
			r.logf("empty load average in %s — admitting without load check", path)
			r.loadAvgWarned = true
		}
		return nil
	}

	val, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || val < 0 {
		if !r.loadAvgWarned {
			r.logf("invalid load average in %s — admitting without load check", path)
			r.loadAvgWarned = true
		}
		return nil
	}
	r.loadAvgWarned = false
	return &val
}

func parseMemAvailableMiB(content string) (int, error) {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, "MemAvailable:"))
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, errors.New("missing MemAvailable value")
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kb < 0 {
			return 0, fmt.Errorf("invalid MemAvailable kB %q", fields[0])
		}
		return int(kb / 1024), nil
	}
	return 0, errors.New("MemAvailable entry not found")
}
