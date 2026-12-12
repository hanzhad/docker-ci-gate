package daemon

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/control"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
	"github.com/hanzhad/docker-ci-gate/internal/scheduler"
)

// PodRuntime abstracts container/VM lifecycle operations (wired to Kata in Phase 2).
type PodRuntime interface {
	ListPods(ctx context.Context) ([]scheduler.PodState, error)
	SpawnPod(ctx context.Context, action scheduler.SpawnAction, jit forge.JITConfig, labels map[string]string) (string, error)
	StopPod(ctx context.Context, podID string) error
}

// MetricsReader reads live host memory and loadavg.
type MetricsReader func() scheduler.HostMetrics

// Daemon coordinates polling, scheduling, reaping, and Control API state.
type Daemon struct {
	Cfg         config.Config
	Forge       forge.Adapter
	Runtime     PodRuntime
	ReadMetrics MetricsReader
	Now         func() time.Time

	mu          sync.RWMutex
	engine      *scheduler.Engine
	paused      bool
	budget      scheduler.BudgetState
	lastPods    []scheduler.PodState
	lastQueue   scheduler.QueueCounts
	lastMetrics scheduler.HostMetrics
	regSize     int64
}

// New constructs a Daemon from cfg, forge adapter, and optional pod runtime.
func New(cfg config.Config, adapter forge.Adapter, rt PodRuntime) *Daemon {
	return &Daemon{
		Cfg:         cfg,
		Forge:       adapter,
		Runtime:     rt,
		ReadMetrics: ReadLinuxHostMetrics,
		Now:         time.Now,
		engine:      scheduler.NewEngine(cfg),
		budget: scheduler.BudgetState{
			DailyLimit: cfg.Budget.DailyJobs,
		},
	}
}

func (d *Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// SetPaused pauses or resumes new pod spawning.
func (d *Daemon) SetPaused(paused bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paused = paused
}

// SetDailyBudget updates the daily job limit.
func (d *Daemon) SetDailyBudget(limit int) error {
	if limit < 0 {
		return fmt.Errorf("daily_limit must be >= 0")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.budget.DailyLimit = limit
	return nil
}

// StatusSnapshot builds a status.v2.schema.json compliant snapshot.
func (d *Daemon) StatusSnapshot() control.StatusSnapshot {
	d.mu.RLock()
	defer d.mu.RUnlock()

	used := map[string]int{
		config.ClassLittle: 0,
		config.ClassBig:    0,
		config.ClassMega:   0,
	}
	podsCopy := make([]scheduler.PodState, len(d.lastPods))
	copy(podsCopy, d.lastPods)
	for _, p := range podsCopy {
		used[p.SlotClass]++
	}

	aliasesCopy := make(map[string]string, len(d.Cfg.LabelAliases))
	for k, v := range d.Cfg.LabelAliases {
		aliasesCopy[k] = v
	}

	owners := map[string]forge.OwnerStatus{}
	if d.Forge != nil {
		owners = d.Forge.OwnerStatuses()
	}

	return control.StatusSnapshot{
		SchemaVersion: 2,
		GeneratedAt:   d.now().UTC(),
		Paused:        d.paused,
		Slots: control.SlotsStatus{
			Little: control.SlotStatus{
				Capacity:       d.Cfg.Slots.Little.Count,
				Used:           used[config.ClassLittle],
				MemoryMiB:      d.Cfg.Slots.Little.MemoryMiB,
				MaxBusySeconds: d.Cfg.Slots.Little.MaxBusySeconds,
			},
			Big: control.SlotStatus{
				Capacity:       d.Cfg.Slots.Big.Count,
				Used:           used[config.ClassBig],
				MemoryMiB:      d.Cfg.Slots.Big.MemoryMiB,
				MaxBusySeconds: d.Cfg.Slots.Big.MaxBusySeconds,
			},
			Mega: control.SlotStatus{
				Capacity:       d.Cfg.Slots.Mega.Count,
				Used:           used[config.ClassMega],
				MemoryMiB:      d.Cfg.Slots.Mega.MemoryMiB,
				MaxBusySeconds: d.Cfg.Slots.Mega.MaxBusySeconds,
			},
		},
		LabelAliases: aliasesCopy,
		Pods:         podsCopy,
		Queue:        d.lastQueue,
		Budget: control.BudgetStatus{
			DailyLimit: d.budget.DailyLimit,
			UsedToday:  d.budget.UsedToday,
			Exhausted:  d.budget.Exhausted(),
		},
		Host: control.HostStatus{
			MemAvailableMiB: d.lastMetrics.MemAvailableMiB,
			MemoryFloorMiB:  d.Cfg.MemoryFloorMiB,
			LoadAvg1m:       d.lastMetrics.LoadAvg1m,
			MaxLoadAvg:      d.Cfg.MaxLoadAvg,
		},
		Owners: owners,
		RegistryCache: control.RegistryCacheStatus{
			Enabled:   true,
			SizeBytes: d.regSize,
			CapGB:     d.Cfg.RegistryCacheCapGB,
		},
	}
}

// Tick executes one poll, schedule, reap, and spawn cycle.
func (d *Daemon) Tick(ctx context.Context) error {
	now := d.now()

	var pods []scheduler.PodState
	if d.Runtime != nil {
		var err error
		pods, err = d.Runtime.ListPods(ctx)
		if err != nil {
			return fmt.Errorf("list pods: %w", err)
		}
	}

	var allQueued []forge.Job
	if d.Forge != nil {
		for _, slug := range d.Cfg.Repos {
			owner, repo, ok := strings.Cut(slug, "/")
			if !ok {
				continue
			}
			jobs, err := d.Forge.ListQueuedJobs(ctx, owner, repo)
			if err != nil {
				continue
			}
			allQueued = append(allQueued, jobs...)
		}
	}

	metrics := scheduler.HostMetrics{}
	if d.ReadMetrics != nil {
		metrics = d.ReadMetrics()
	}

	d.mu.Lock()
	plan := d.engine.PlanTick(now, pods, allQueued, metrics, d.budget, d.paused)
	d.lastPods = pods
	d.lastQueue = plan.Queue
	d.lastMetrics = metrics
	d.mu.Unlock()

	// Execute cold_quiet reaps: DELETE .../runners/{id} BEFORE SIGTERM.
	for _, reap := range plan.Reaps {
		if d.Forge == nil || d.Runtime == nil || reap.RunnerID == 0 {
			continue
		}
		owner, repo, ok := strings.Cut(reap.Repo, "/")
		if !ok {
			continue
		}
		outcome, err := d.Forge.DeleteRunner(ctx, owner, repo, reap.RunnerID)
		if err != nil || outcome == forge.DeleteBusy {
			continue
		}
		_ = d.Runtime.StopPod(ctx, reap.PodID)
	}

	// Execute planned spawns.
	for _, spawn := range plan.Spawns {
		if d.Forge == nil || d.Runtime == nil {
			continue
		}
		owner, repo, ok := strings.Cut(spawn.Job.Repo, "/")
		if !ok {
			continue
		}
		podUUID := fmt.Sprintf("%d-%d", spawn.Job.ID, now.UnixNano()%1000000)
		jit, err := d.Forge.GenerateJITConfig(ctx, owner, repo, d.Cfg.HostName, podUUID, spawn.Job.Labels)
		if err != nil {
			continue
		}
		labels := scheduler.PodLabels(jit.RunnerID, spawn.SlotClass, spawn.JobClass)
		podID, err := d.Runtime.SpawnPod(ctx, spawn, jit, labels)
		if err != nil {
			_, _ = d.Forge.DeleteRunner(ctx, owner, repo, jit.RunnerID)
			continue
		}
		d.mu.Lock()
		d.engine.RecordIssued(spawn.Job.ID, scheduler.IssuedEntry{
			PodID:      podID,
			RunnerID:   jit.RunnerID,
			RunnerName: jit.RunnerName,
			IssuedAt:   now,
		})
		d.budget.UsedToday++
		d.mu.Unlock()
	}

	return nil
}

// RunLoop executes Tick periodically until ctx is cancelled.
func (d *Daemon) RunLoop(ctx context.Context) error {
	_ = d.Tick(ctx)
	ticker := time.NewTicker(d.Cfg.PollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = d.Tick(ctx)
		}
	}
}

// ReadLinuxHostMetrics reads MemAvailable from /proc/meminfo and 1m loadavg from /proc/loadavg.
func ReadLinuxHostMetrics() scheduler.HostMetrics {
	var m scheduler.HostMetrics
	if f, err := os.Open("/proc/meminfo"); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "MemAvailable:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.Atoi(fields[1]); err == nil {
						m.MemAvailableMiB = kb / 1024
					}
				}
				break
			}
		}
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) >= 1 {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				m.LoadAvg1m = v
			}
		}
	}
	return m
}
