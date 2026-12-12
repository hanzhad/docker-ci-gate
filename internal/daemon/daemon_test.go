package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
	"github.com/hanzhad/docker-ci-gate/internal/scheduler"
)

type fakeForge struct {
	queued        []forge.Job
	deleteOutcome map[int64]forge.DeleteOutcome
	deletedIDs    []int64
	jitCount      int64
}

func (f *fakeForge) CheckRepoPrivate(context.Context, string, string) (bool, error) { return true, nil }
func (f *fakeForge) ListQueuedJobs(context.Context, string, string) ([]forge.Job, error) {
	return f.queued, nil
}
func (f *fakeForge) GenerateJITConfig(_ context.Context, _, _, _, _ string, _ []string) (forge.JITConfig, error) {
	f.jitCount++
	return forge.JITConfig{
		RunnerID:         100 + f.jitCount,
		RunnerName:       "local-app-pod",
		EncodedJITConfig: "encoded",
	}, nil
}
func (f *fakeForge) DeleteRunner(_ context.Context, _, _ string, runnerID int64) (forge.DeleteOutcome, error) {
	f.deletedIDs = append(f.deletedIDs, runnerID)
	if out, ok := f.deleteOutcome[runnerID]; ok {
		return out, nil
	}
	return forge.DeleteDeleted, nil
}
func (f *fakeForge) GetAuthenticatedUser(context.Context, string) (string, error) { return "acme", nil }
func (f *fakeForge) OwnerStatuses() map[string]forge.OwnerStatus {
	return map[string]forge.OwnerStatus{"acme": {Authenticated: true, RateLimitRemaining: 4500}}
}

type fakeRuntime struct {
	pods    []scheduler.PodState
	spawned []scheduler.SpawnAction
	stopped []string
}

func (r *fakeRuntime) ListPods(context.Context) ([]scheduler.PodState, error) { return r.pods, nil }
func (r *fakeRuntime) SpawnPod(_ context.Context, act scheduler.SpawnAction, _ forge.JITConfig, _ map[string]string) (string, error) {
	r.spawned = append(r.spawned, act)
	return "pod-new", nil
}
func (r *fakeRuntime) StopPod(_ context.Context, podID string) error {
	r.stopped = append(r.stopped, podID)
	return nil
}

func TestDaemonTickAtomicDeleteBeforeStopAndSpawn(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.Repos = []string{"acme/app"}
	cfg.BootGraceSec = 90

	ff := &fakeForge{
		queued: []forge.Job{
			{ID: 7, Repo: "acme/app", Labels: []string{"self-hosted", "local-docker-light"}, CreatedAt: now},
		},
		deleteOutcome: map[int64]forge.DeleteOutcome{
			10: forge.DeleteDeleted, // 204/404 -> must stop pod-idle
			11: forge.DeleteBusy,    // 422 -> must NOT stop pod-busy
		},
	}
	rt := &fakeRuntime{
		pods: []scheduler.PodState{
			{PodID: "pod-idle", RunnerID: 10, Repo: "acme/app", SlotClass: config.ClassLittle, JobClass: config.ClassLittle, State: "idle", StartedAt: now.Add(-100 * time.Second)},
			{PodID: "pod-busy", RunnerID: 11, Repo: "acme/app", SlotClass: config.ClassBig, JobClass: config.ClassBig, State: "idle", StartedAt: now.Add(-100 * time.Second)},
		},
	}

	d := New(cfg, ff, rt)
	d.Now = func() time.Time { return now }
	d.ReadMetrics = func() scheduler.HostMetrics {
		return scheduler.HostMetrics{MemAvailableMiB: 24000, LoadAvg1m: 0.5}
	}

	if err := d.Tick(context.Background()); err != nil {
		t.Fatalf("Tick failed: %v", err)
	}
	if len(rt.stopped) != 1 || rt.stopped[0] != "pod-idle" {
		t.Fatalf("expected only pod-idle stopped after DELETE 204/404, got %v", rt.stopped)
	}
	if len(rt.spawned) != 1 || rt.spawned[0].Job.ID != 7 {
		t.Fatalf("expected job 7 spawned, got %+v", rt.spawned)
	}

	snap := d.StatusSnapshot()
	if snap.SchemaVersion != 2 || snap.Budget.UsedToday != 1 || snap.RegistryCache.CapGB != 5 {
		t.Fatalf("unexpected status snapshot: %+v", snap)
	}
}
