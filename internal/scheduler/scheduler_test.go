package scheduler

import (
	"testing"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
)

func TestClassifyJobAliasesAndExclusions(t *testing.T) {
	cfg := config.Default()
	cfg.Slots.Mega.Count = 0
	nl := cfg.NodeLabels()

	cases := []struct {
		name   string
		labels []string
		want   string
		ok     bool
	}{
		{"v1 light alias", []string{"self-hosted", "Linux", "local-docker-light"}, config.ClassLittle, true},
		{"v1 big alias", []string{"self-hosted", "local-docker"}, config.ClassBig, true},
		{"v2 little", []string{"self-hosted", "Linux", "little"}, config.ClassLittle, true},
		{"v1 mega disabled", []string{"self-hosted", "local-docker-mega"}, "", false},
		{"macOS excluded", []string{"self-hosted", "macOS", "big"}, "", false},
		{"crm-deploy excluded", []string{"self-hosted", "Linux", "big", "crm-deploy"}, "", false},
		{"missing self-hosted", []string{"Linux", "big"}, "", false},
		{"conflicting classes", []string{"self-hosted", "little", "big"}, "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ClassifyJob(forge.Job{Labels: tc.labels}, cfg, nl)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ClassifyJob(%v) = (%q, %v), want (%q, %v)", tc.labels, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestBigStealsLittleAfterStealAfterAndImmediatelyWhenZeroLittle(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// Case 1: slots.little == 1 (busy) -> big waits steal_after.
	cfg := config.Default()
	cfg.Slots.Little.Count = 1
	cfg.Slots.Big.Count = 1
	cfg.StealAfterSec = 30
	eng := NewEngine(cfg)

	busyLittle := []PodState{{
		PodID: "p1", RunnerID: 1, SlotClass: config.ClassLittle, JobClass: config.ClassLittle,
		State: "busy", StartedAt: now.Add(-10 * time.Second),
	}}
	freshJob := forge.Job{ID: 10, Repo: "a/b", Labels: []string{"self-hosted", "local-docker-light"}, CreatedAt: now.Add(-5 * time.Second)}
	plan1 := eng.PlanTick(now, busyLittle, []forge.Job{freshJob}, HostMetrics{MemAvailableMiB: 20000, LoadAvg1m: 1.0}, BudgetState{DailyLimit: 50}, false)
	if len(plan1.Spawns) != 0 {
		t.Fatalf("big should wait steal_after before stealing little, got %+v", plan1.Spawns)
	}

	oldJob := forge.Job{ID: 11, Repo: "a/b", Labels: []string{"self-hosted", "local-docker-light"}, CreatedAt: now.Add(-45 * time.Second)}
	plan2 := eng.PlanTick(now, busyLittle, []forge.Job{oldJob}, HostMetrics{MemAvailableMiB: 20000, LoadAvg1m: 1.0}, BudgetState{DailyLimit: 50}, false)
	if len(plan2.Spawns) != 1 || plan2.Spawns[0].SlotClass != config.ClassBig || plan2.Spawns[0].JobClass != config.ClassLittle {
		t.Fatalf("expected big stealing little with little limits, got %+v", plan2.Spawns)
	}
	if plan2.Spawns[0].Limits.MemoryMiB != cfg.Slots.Little.MemoryMiB {
		t.Fatalf("stolen little job must use little memory limit, got %d", plan2.Spawns[0].Limits.MemoryMiB)
	}

	// Case 2: slots.little == 0 -> big steals immediately with zero delay.
	cfgZero := config.Default()
	cfgZero.Slots.Little.Count = 0
	cfgZero.Slots.Big.Count = 1
	engZero := NewEngine(cfgZero)
	plan3 := engZero.PlanTick(now, nil, []forge.Job{freshJob}, HostMetrics{MemAvailableMiB: 20000, LoadAvg1m: 1.0}, BudgetState{DailyLimit: 50}, false)
	if len(plan3.Spawns) != 1 || plan3.Spawns[0].SlotClass != config.ClassBig || plan3.Spawns[0].JobClass != config.ClassLittle {
		t.Fatalf("expected immediate big steal when slots.little == 0, got %+v", plan3.Spawns)
	}
}

func TestInTickMemoryDecrementPreventsOvercommit(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Slots.Little.Count = 3
	cfg.Slots.Little.MemoryMiB = 4096
	cfg.MemoryFloorMiB = 4096
	eng := NewEngine(cfg)

	jobs := []forge.Job{
		{ID: 1, Labels: []string{"self-hosted", "little"}},
		{ID: 2, Labels: []string{"self-hosted", "little"}},
		{ID: 3, Labels: []string{"self-hosted", "little"}},
	}
	// 12288 avail - 4096 floor = 8192 usable => at most 2 little pods (4096 each).
	plan := eng.PlanTick(now, nil, jobs, HostMetrics{MemAvailableMiB: 12288, LoadAvg1m: 1.0}, BudgetState{}, false)
	if len(plan.Spawns) != 2 {
		t.Fatalf("expected exactly 2 spawns respecting memory floor, got %d", len(plan.Spawns))
	}
}

func TestMegaDrainNoLivelockWhenHostTooSmall(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Slots.Mega.Count = 1
	cfg.Slots.Mega.MemoryMiB = 16384
	cfg.MemoryFloorMiB = 4096
	eng := NewEngine(cfg)

	running := []PodState{{
		PodID: "p1", RunnerID: 1, SlotClass: config.ClassLittle, JobClass: config.ClassLittle,
		State: "busy", StartedAt: now.Add(-10 * time.Second),
	}}
	jobs := []forge.Job{
		{ID: 100, Labels: []string{"self-hosted", "mega"}},
		{ID: 101, Labels: []string{"self-hosted", "little"}},
	}

	// Host has 10000 avail + 4096 used = 14096; 14096 - 16384 < 4096 floor => mega can never fit => do NOT drain.
	planNoDrain := eng.PlanTick(now, running, jobs, HostMetrics{MemAvailableMiB: 10000, LoadAvg1m: 1.0}, BudgetState{}, false)
	if planNoDrain.DrainingForMega {
		t.Fatalf("must not enter mega drain when host cannot fit mega even empty")
	}
	if len(planNoDrain.Spawns) != 1 || planNoDrain.Spawns[0].Job.ID != 101 {
		t.Fatalf("little job should still spawn when mega drain is inactive, got %+v", planNoDrain.Spawns)
	}

	// Host has 18000 avail + 4096 used = 22096; 22096 - 16384 = 5712 >= 4096 floor, while 18000 - 16384 < 4096 => drain!
	planDrain := eng.PlanTick(now, running, jobs, HostMetrics{MemAvailableMiB: 18000, LoadAvg1m: 1.0}, BudgetState{}, false)
	if !planDrain.DrainingForMega {
		t.Fatalf("expected mega drain barrier to activate")
	}
	if len(planDrain.Spawns) != 0 {
		t.Fatalf("no little/big jobs should spawn during mega drain, got %+v", planDrain.Spawns)
	}
}

func TestIssuedResetAndColdQuietReap(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.BootGraceSec = 90
	cfg.ClaimTimeoutSec = 120
	eng := NewEngine(cfg)

	eng.RecordIssued(50, IssuedEntry{
		PodID: "dead-pod", RunnerID: 9, RunnerName: "n-1", IssuedAt: now.Add(-10 * time.Second),
	})

	idlePod := PodState{
		PodID: "old-idle", RunnerID: 42, Repo: "acme/app",
		SlotClass: config.ClassBig, JobClass: config.ClassBig,
		State: "idle", StartedAt: now.Add(-95 * time.Second),
	}
	job50 := forge.Job{ID: 50, Repo: "acme/app", Labels: []string{"self-hosted", "little"}}

	plan := eng.PlanTick(now, []PodState{idlePod}, []forge.Job{job50}, HostMetrics{MemAvailableMiB: 20000, LoadAvg1m: 1.0}, BudgetState{}, false)
	if len(plan.Spawns) != 1 || plan.Spawns[0].Job.ID != 50 {
		t.Fatalf("issued entry for exited pod must reset so job 50 respawns, got %+v", plan.Spawns)
	}
	if len(plan.Reaps) != 1 || plan.Reaps[0].RunnerID != 42 {
		t.Fatalf("expected cold_quiet reap for idle pod past boot_grace, got %+v", plan.Reaps)
	}

	lbls := PodLabels(42, config.ClassBig, config.ClassLittle)
	if lbls["ci-gate.runner-id"] != "42" || lbls["ci-gate.slot-class"] != "big" || lbls["ci-gate.job-class"] != "little" {
		t.Fatalf("unexpected pod labels: %+v", lbls)
	}
}
