package scheduler_test

import (
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

func acceptanceConfig(hostTag string) config.Config {
	cfg := config.DefaultConfig()
	cfg.HostTag = hostTag
	cfg.Repos = []string{"org/app"}
	cfg.Slots.Little = config.SlotSpec{Count: 2, CPUs: 2, MemoryMiB: 2048, MaxBusySeconds: 1800}
	cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 2700, StealAfterSeconds: 30}
	cfg.Slots.Mega = config.SlotSpec{Count: 1, CPUs: 8, MemoryMiB: 8192, MaxBusySeconds: 7200}
	cfg.MemoryFloorMiB = 1024
	cfg.MaxLoadAvg = 8.0
	return cfg
}

func planSingleJob(t *testing.T, cfg config.Config, now time.Time, job forge.WorkflowJob) scheduler.TickPlan {
	t.Helper()
	mem := 65536
	load := 0.5
	p := scheduler.NewPlanner()
	return p.PlanTick(scheduler.TickInput{
		Now:           now,
		Config:        cfg,
		MemoryAvailMB: &mem,
		LoadAvg1m:     &load,
		RepoSnapshots: map[string]scheduler.RepoSnapshot{
			"org/app": {
				PollOK:     true,
				QueuedJobs: []forge.WorkflowJob{job},
			},
		},
	})
}

func runtimeArchPair() (matchArch, mismatchArch string, ok bool) {
	switch runtime.GOARCH {
	case "amd64":
		return "X64", "ARM64", true
	case "arm64":
		return "ARM64", "X64", true
	default:
		return "", "", false
	}
}

func TestAcceptanceRoutingAndHostLabels(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		hostTag   string
		labels    []string
		wantSpawn bool
		wantClass config.SlotClass
	}{
		{name: "R1 bare self-hosted routes to big", hostTag: "vps", labels: []string{"self-hosted"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R1 ubuntu-latest ignored", hostTag: "vps", labels: []string{"ubuntu-latest"}, wantSpawn: false},
		{name: "R1 macos-latest ignored", hostTag: "vps", labels: []string{"macos-latest"}, wantSpawn: false},
		{name: "R1 unknown label ignored", hostTag: "vps", labels: []string{"self-hosted", "gpu"}, wantSpawn: false},
		{name: "R2 host_tag targets matching host", hostTag: "vps", labels: []string{"self-hosted", "vps"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R2 host_tag matches case-insensitively", hostTag: "vps", labels: []string{"self-hosted", "VPS"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R2 host_tag skips non-matching host", hostTag: "pc", labels: []string{"self-hosted", "vps"}, wantSpawn: false},
		{name: "R3 standalone little", hostTag: "vps", labels: []string{"little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "R3 standalone big", hostTag: "vps", labels: []string{"big"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R3 standalone mega", hostTag: "vps", labels: []string{"mega"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "R3 self-hosted little", hostTag: "vps", labels: []string{"self-hosted", "little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "R3 self-hosted vps mega on vps", hostTag: "vps", labels: []string{"self-hosted", "vps", "mega"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "R3 self-hosted vps mega skipped on pc", hostTag: "pc", labels: []string{"self-hosted", "vps", "mega"}, wantSpawn: false},
		{name: "R3 self-hosted pc little on pc", hostTag: "pc", labels: []string{"self-hosted", "pc", "little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "R3 self-hosted pc little skipped on vps", hostTag: "vps", labels: []string{"self-hosted", "pc", "little"}, wantSpawn: false},
	}

	if matchArch, mismatchArch, ok := runtimeArchPair(); ok {
		cases = append(cases,
			struct {
				name      string
				hostTag   string
				labels    []string
				wantSpawn bool
				wantClass config.SlotClass
			}{name: "R4 OS and runtime arch exact case", hostTag: "vps", labels: []string{"self-hosted", "Linux", matchArch}, wantSpawn: true, wantClass: config.SlotBig},
			struct {
				name      string
				hostTag   string
				labels    []string
				wantSpawn bool
				wantClass config.SlotClass
			}{name: "R4 OS and runtime arch lowercase", hostTag: "vps", labels: []string{"self-hosted", "linux", string([]byte(matchArch))}, wantSpawn: true, wantClass: config.SlotBig},
			struct {
				name      string
				hostTag   string
				labels    []string
				wantSpawn bool
				wantClass config.SlotClass
			}{name: "R4 mismatched arch rejected", hostTag: "vps", labels: []string{"self-hosted", "linux", mismatchArch}, wantSpawn: false},
		)
		// Normalize lowercase test case label so amd64 tests "x64" and arm64 tests "arm64".
		lowerIdx := len(cases) - 2
		if matchArch == "X64" {
			cases[lowerIdx].labels[2] = "x64"
		} else {
			cases[lowerIdx].labels[2] = "arm64"
		}
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := acceptanceConfig(tc.hostTag)
			job := forge.WorkflowJob{
				ID:        int64(100 + i),
				RunID:     int64(1000 + i),
				Repo:      "org/app",
				Status:    "queued",
				Labels:    tc.labels,
				CreatedAt: now,
			}
			plan := planSingleJob(t, cfg, now, job)
			if tc.wantSpawn {
				if len(plan.Spawns) != 1 {
					t.Fatalf("len(Spawns) = %d, want 1 (waiting=%q)", len(plan.Spawns), plan.Waiting)
				}
				sp := plan.Spawns[0]
				if sp.SlotClass != tc.wantClass || sp.JobClass != tc.wantClass {
					t.Fatalf("spawn classes = (%s, %s), want (%s, %s)", sp.SlotClass, sp.JobClass, tc.wantClass, tc.wantClass)
				}
				if !slices.Equal(sp.JobLabels, tc.labels) {
					t.Fatalf("JobLabels = %v, want %v", sp.JobLabels, tc.labels)
				}
				if plan.NonLocalQueued != 0 {
					t.Fatalf("NonLocalQueued = %d, want 0", plan.NonLocalQueued)
				}
			} else {
				if len(plan.Spawns) != 0 {
					t.Fatalf("len(Spawns) = %d, want 0 (%+v)", len(plan.Spawns), plan.Spawns)
				}
				if plan.NonLocalQueued != 1 {
					t.Fatalf("NonLocalQueued = %d, want 1", plan.NonLocalQueued)
				}
			}
		})
	}
}

func TestAcceptanceClaimDelaySeconds(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)

	t.Run("zero delay claims immediately", func(t *testing.T) {
		cfg := acceptanceConfig("vps")
		cfg.ClaimDelaySeconds = 0
		job := forge.WorkflowJob{ID: 1, RunID: 10, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted"}, CreatedAt: t0}
		plan := planSingleJob(t, cfg, t0, job)
		if len(plan.Spawns) != 1 {
			t.Fatalf("len(Spawns) = %d, want 1 (waiting=%q)", len(plan.Spawns), plan.Waiting)
		}
	})

	t.Run("positive delay uses job.CreatedAt and blocks mega drain while waiting", func(t *testing.T) {
		cfg := acceptanceConfig("pc")
		cfg.ClaimDelaySeconds = 60
		mem := 65536
		load := 0.5
		p := scheduler.NewPlanner()
		job := forge.WorkflowJob{ID: 2, RunID: 20, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "mega"}, CreatedAt: t0}
		active := []scheduler.PodState{{Name: "busy-big", Repo: "org/app", RunnerName: "pc-busy", JobID: 99, SlotClass: config.SlotBig, CreatedAt: t0}}

		tick := func(now time.Time) scheduler.TickPlan {
			return p.PlanTick(scheduler.TickInput{
				Now:           now,
				Config:        cfg,
				MemoryAvailMB: &mem,
				LoadAvg1m:     &load,
				ActivePods:    active,
				RepoSnapshots: map[string]scheduler.RepoSnapshot{
					"org/app": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
				},
			})
		}

		// Hold before 60s and avoid triggering mega drain barrier.
		before := tick(t0.Add(59 * time.Second))
		if len(before.Spawns) != 0 || before.Waiting != "claim_delay" || before.Draining != nil {
			t.Fatalf("at 59s: spawns=%d waiting=%q draining=%+v, want 0/claim_delay/nil", len(before.Spawns), before.Waiting, before.Draining)
		}
		if len(before.EligibleQueue) != 1 {
			t.Fatalf("at 59s: len(EligibleQueue) = %d, want 1", len(before.EligibleQueue))
		}

		// Clear active pods and advance to exact boundary 60s; mega job spawns.
		active = nil
		atBoundary := tick(t0.Add(60 * time.Second))
		if len(atBoundary.Spawns) != 1 || atBoundary.Spawns[0].SlotClass != config.SlotMega {
			t.Fatalf("at 60s: spawns = %+v, want 1 mega spawn (waiting=%q)", atBoundary.Spawns, atBoundary.Waiting)
		}
	})

	t.Run("positive delay falls back to FirstSeenQueuedAt when CreatedAt is zero", func(t *testing.T) {
		cfg := acceptanceConfig("pc")
		cfg.ClaimDelaySeconds = 30
		mem := 65536
		load := 0.5
		p := scheduler.NewPlanner()
		job := forge.WorkflowJob{ID: 3, RunID: 30, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted"}}

		tick := func(now time.Time) scheduler.TickPlan {
			return p.PlanTick(scheduler.TickInput{
				Now:           now,
				Config:        cfg,
				MemoryAvailMB: &mem,
				LoadAvg1m:     &load,
				RepoSnapshots: map[string]scheduler.RepoSnapshot{
					"org/app": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
				},
			})
		}

		if plan := tick(t0); len(plan.Spawns) != 0 || plan.Waiting != "claim_delay" {
			t.Fatalf("at t0: spawns=%d waiting=%q, want 0/claim_delay", len(plan.Spawns), plan.Waiting)
		}
		if plan := tick(t0.Add(29 * time.Second)); len(plan.Spawns) != 0 || plan.Waiting != "claim_delay" {
			t.Fatalf("at t0+29s: spawns=%d waiting=%q, want 0/claim_delay", len(plan.Spawns), plan.Waiting)
		}
		if plan := tick(t0.Add(30 * time.Second)); len(plan.Spawns) != 1 || plan.Spawns[0].SlotClass != config.SlotBig {
			t.Fatalf("at t0+30s: spawns=%+v, want 1 big spawn (waiting=%q)", plan.Spawns, plan.Waiting)
		}
	})
}
