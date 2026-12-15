package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/auth"
	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
	"github.com/hanzhad/docker-ci-gate/internal/scheduler"
)

type fakeForge struct {
	mu                sync.Mutex
	privateErr        map[string]error
	runs              map[string][]forge.WorkflowRun
	jobs              map[int64][]forge.WorkflowJob
	runners           map[string][]forge.Runner
	rateLimits        map[string]forge.RateLimitState
	jitErr            error
	jitValue          string
	jitCalls          []jitCall
	deleteResult      forge.DeleteResult
	deleteErr         error
	deleteCalls       []deleteCall
	onListRuns        func()
	onCreateJITConfig func()
}

type jitCall struct {
	repo       string
	runnerName string
	labels     []string
}

type deleteCall struct {
	repo     string
	runnerID int64
}

func newFakeForge() *fakeForge {
	return &fakeForge{
		privateErr:   make(map[string]error),
		runs:         make(map[string][]forge.WorkflowRun),
		jobs:         make(map[int64][]forge.WorkflowJob),
		runners:      make(map[string][]forge.Runner),
		rateLimits:   make(map[string]forge.RateLimitState),
		jitValue:     "encoded-jit-token",
		deleteResult: forge.Deleted,
	}
}

func (f *fakeForge) CheckPrivate(_ context.Context, repo string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.privateErr[repo]
}

func (f *fakeForge) ListQueuedRuns(_ context.Context, repo string) ([]forge.WorkflowRun, error) {
	f.mu.Lock()
	cb := f.onListRuns
	runs := slices.Clone(f.runs[repo])
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return runs, nil
}

func (f *fakeForge) ListRunJobs(_ context.Context, _ string, runID int64) ([]forge.WorkflowJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs[runID]), nil
}

func (f *fakeForge) CreateJITConfig(_ context.Context, repo, runnerName string, labels []string) (string, error) {
	f.mu.Lock()
	cb := f.onCreateJITConfig
	f.jitCalls = append(f.jitCalls, jitCall{repo: repo, runnerName: runnerName, labels: slices.Clone(labels)})
	jitErr := f.jitErr
	jitVal := f.jitValue
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	if jitErr != nil {
		return "", jitErr
	}
	return jitVal, nil
}

func (f *fakeForge) ListRunners(_ context.Context, repo string) ([]forge.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runners[repo]), nil
}

func (f *fakeForge) DeleteRunner(_ context.Context, repo string, runnerID int64) (forge.DeleteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, deleteCall{repo: repo, runnerID: runnerID})
	return f.deleteResult, f.deleteErr
}

func (f *fakeForge) RateLimits() map[string]forge.RateLimitState {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]forge.RateLimitState, len(f.rateLimits))
	for k, v := range f.rateLimits {
		out[k] = v
	}
	return out
}

type fakeDocker struct {
	mu           sync.Mutex
	pods         []scheduler.PodState
	listErr      error
	cleanupErr   error
	runErr       error
	stopErr      error
	forceErr     error
	cleanupCalls int
	runCalls     []RunPodSpec
	stopCalls    []string
	forceCalls   []string
	actionsOrder []string
	onRunPod     func()
}

func (d *fakeDocker) ListPods(_ context.Context) ([]scheduler.PodState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return nil, d.listErr
	}
	return slices.Clone(d.pods), nil
}

func (d *fakeDocker) RunPod(_ context.Context, spec RunPodSpec) error {
	d.mu.Lock()
	cb := d.onRunPod
	d.actionsOrder = append(d.actionsOrder, "run:"+spec.Name)
	d.runCalls = append(d.runCalls, spec)
	runErr := d.runErr
	d.mu.Unlock()
	if cb != nil {
		cb()
	}
	if runErr != nil {
		return runErr
	}
	return nil
}

func (d *fakeDocker) StopPod(_ context.Context, podName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.actionsOrder = append(d.actionsOrder, "stop:"+podName)
	d.stopCalls = append(d.stopCalls, podName)
	return d.stopErr
}

func (d *fakeDocker) ForceRemovePod(_ context.Context, podName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.actionsOrder = append(d.actionsOrder, "force:"+podName)
	d.forceCalls = append(d.forceCalls, podName)
	return d.forceErr
}

func (d *fakeDocker) CleanupExitedPods(_ context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cleanupCalls++
	return d.cleanupErr
}

type fakeTokens struct {
	owners []auth.OwnerTokenMeta
	err    error
}

func (t fakeTokens) GetToken(owner string) (string, error) {
	return "token-" + owner, nil
}

func (t fakeTokens) ListOwners() ([]auth.OwnerTokenMeta, error) {
	if t.err != nil {
		return nil, t.err
	}
	return slices.Clone(t.owners), nil
}

func daemonTestConfig(t *testing.T) config.Config {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.HostTag = "box"
	cfg.Repos = []string{"org/app"}
	cfg.Paths.PauseFile = filepath.Join(tmp, "paused")
	cfg.Paths.MachineLimitsDir = filepath.Join(tmp, "limits")
	cfg.Slots.Little = config.SlotSpec{Count: 1, CPUs: 2, MemoryMiB: 2048, MaxBusySeconds: 600}
	cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 900, StealAfterSeconds: 30}
	cfg.BootGraceSeconds = 90
	cfg.ColdQuietTicks = 2
	return cfg
}

func TestCLIDockerClientBuildRunArgsAndListPodsFiltering(t *testing.T) {
	var recorded [][]string
	cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
		recorded = append(recorded, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "ps" {
			lines := strings.Join([]string{
				`{"Names":"/pod-running","State":"running","Status":"Up 2 minutes","CreatedAt":"2026-12-12 10:00:00 +0000 UTC","Labels":"ci-gate.runner-id=pod-running,ci-gate.slot-class=big,ci-gate.job-class=little,ci-gate.repo=org/app,ci-gate.job-id=42"}`,
				`{"Names":"/pod-exited","State":"exited","Status":"Exited (0) 5 seconds ago","CreatedAt":"2026-12-12 09:50:00 +0000 UTC","Labels":"ci-gate.runner-id=pod-exited,ci-gate.slot-class=big,ci-gate.job-class=big,ci-gate.repo=org/app,ci-gate.job-id=41"}`,
			}, "\n")
			return []byte(lines), nil
		}
		return nil, nil
	}))

	spec := RunPodSpec{
		Name:       "box-org-app-00000001",
		JITConfig:  "jit-xyz",
		Repo:       "org/app",
		JobID:      42,
		RunnerID:   "box-org-app-00000001",
		SlotClass:  config.SlotBig,
		JobClass:   config.SlotLittle,
		CPUs:       4,
		MemoryMiB:  2048,
		AutoRemove: true, // RunPod must force AutoRemove: false (never emit --rm).
	}
	if err := cli.RunPod(context.Background(), spec); err != nil {
		t.Fatalf("RunPod() error = %v", err)
	}
	if _, err := cli.BuildRunArgs(RunPodSpec{
		Name:      "pod-bad-ip",
		Repo:      "org/app",
		JITConfig: "tok",
		IPv4:      "10.249.0.3",
	}); err == nil {
		t.Fatalf("BuildRunArgs must fail when IPv4 is set without Network")
	}
	runCmd := recorded[0]
	if slices.Contains(runCmd, "--rm") {
		t.Fatalf("RunPod unexpectedly passed --rm: %v", runCmd)
	}
	for _, forbidden := range []string{
		"--privileged",
		"--init",
		"host.docker.internal",
		"ci-runner-npm-",
		"ci-runner-cache-",
		"ci-runner-pnpm-",
		"ci-runner-git-",
	} {
		if strings.Contains(strings.Join(runCmd, " "), forbidden) {
			t.Fatalf("RunPod unexpectedly contained forbidden v1/privileged arg %q: %v", forbidden, runCmd)
		}
	}
	joined := strings.Join(runCmd, " ")
	for _, want := range []string{
		"--runtime io.containerd.kata-rs.v2",
		"--stop-timeout 30",
		"--cap-add=ALL",
		"seccomp=unconfined",
		"apparmor=unconfined",
		"b 7:* rwm",
		"c 10:237 rwm",
		"net.ipv4.ip_forward=1",
		"ci-runner-seed:/mnt/seed:ro",
		"CI_CPUS=4",
		"ci-gate.runner-id=box-org-app-00000001",
		"ci-gate.slot-class=big",
		"ci-gate.job-class=little",
		"ci-gate.repo=org/app",
		"ci-gate.job-id=42",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("RunPod args missing %q: %v", want, runCmd)
		}
	}

	pods, err := cli.ListPods(context.Background())
	if err != nil {
		t.Fatalf("ListPods() error = %v", err)
	}
	if len(pods) != 1 || pods[0].Name != "pod-running" || pods[0].JobID != 42 || pods[0].JobClass != config.SlotLittle {
		t.Fatalf("ListPods() = %+v, want only pod-running", pods)
	}

	if err := cli.StopPod(context.Background(), "pod-running"); err != nil {
		t.Fatalf("StopPod() error = %v", err)
	}
	if !slices.Equal(recorded[2], []string{"docker", "stop", "--time", "30", "pod-running"}) {
		t.Fatalf("StopPod stop command = %v", recorded[2])
	}
	if !slices.Equal(recorded[3], []string{"docker", "rm", "--force", "pod-running"}) {
		t.Fatalf("StopPod rm command = %v", recorded[3])
	}
}

func TestCLIDockerClientCleanupExitedPodsRemovesStoppedAndSkipsRunning(t *testing.T) {
	var rmTargets []string
	var psArgs [][]string
	cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "docker" || len(args) == 0 {
			return nil, nil
		}
		if args[0] == "ps" {
			psArgs = append(psArgs, append([]string{}, args...))
			if slices.Contains(args, "--all") {
				lines := strings.Join([]string{
					`{"Names":"/pod-exited","State":"exited","Status":"Exited (0) 5 seconds ago","CreatedAt":"2026-12-12 09:50:00 +0000 UTC","Labels":"ci-gate.slot-class=little"}`,
					`{"Names":"/pod-dead","State":"dead","Status":"Dead","CreatedAt":"2026-12-12 09:49:00 +0000 UTC","Labels":"ci-gate.slot-class=big"}`,
					`{"Names":"/pod-running","State":"running","Status":"Up 2 minutes","CreatedAt":"2026-12-12 10:00:00 +0000 UTC","Labels":"ci-gate.slot-class=little"}`,
				}, "\n")
				return []byte(lines), nil
			}
			return []byte(`{"Names":"/pod-running","State":"running","Status":"Up 2 minutes","CreatedAt":"2026-12-12 10:00:00 +0000 UTC","Labels":"ci-gate.slot-class=little"}`), nil
		}
		if args[0] == "rm" {
			target := args[len(args)-1]
			rmTargets = append(rmTargets, strings.Join(args, " "))
			if target == "pod-dead" {
				return []byte("Error response from daemon: No such container: pod-dead"), errors.New("exit status 1")
			}
		}
		return nil, nil
	}))

	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	d, err := NewDaemon(cfg, fg, cli, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}

	if len(psArgs) < 2 {
		t.Fatalf("expected both ListPods and CleanupExitedPods docker ps calls, got %v", psArgs)
	}
	if !slices.Contains(rmTargets, "rm --volumes pod-exited") {
		t.Fatalf("expected docker rm --volumes pod-exited, got %v", rmTargets)
	}
	if !slices.Contains(rmTargets, "rm --volumes pod-dead") {
		t.Fatalf("expected docker rm --volumes pod-dead, got %v", rmTargets)
	}
	for _, cmd := range rmTargets {
		if strings.Contains(cmd, "pod-running") {
			t.Fatalf("running container must not be removed during exited sweep: %v", rmTargets)
		}
	}
}

func TestSysInfoReaderLimitsAndLogOnce(t *testing.T) {
	tmp := t.TempDir()
	limitsDir := filepath.Join(tmp, "machine-limits")
	if err := os.MkdirAll(limitsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(limitsDir, "memory-floor-mb"), []byte("3072\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(limitsDir, "load-ceiling"), []byte("6.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	memPath := filepath.Join(tmp, "meminfo")
	loadPath := filepath.Join(tmp, "loadavg")
	if err := os.WriteFile(memPath, []byte("MemTotal:       16384000 kB\nMemAvailable:   10485760 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loadPath, []byte("2.25 1.90 1.50 2/300 1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := daemonTestConfig(t)
	cfg.Paths.MachineLimitsDir = limitsDir

	logs := 0
	reader := NewSysInfoReader(cfg, func(string, ...any) { logs++ })
	reader.MemInfoPath = memPath
	reader.LoadAvgPath = loadPath

	m := reader.Read(cfg)
	if m.MemoryFloorMB != 3072 || m.LoadCeiling != 6.5 {
		t.Fatalf("limits = (%d, %v), want (3072, 6.5)", m.MemoryFloorMB, m.LoadCeiling)
	}
	if m.MemoryAvailMB == nil || *m.MemoryAvailMB != 10240 {
		t.Fatalf("MemoryAvailMB = %v, want 10240", m.MemoryAvailMB)
	}
	if m.LoadAvg1m == nil || *m.LoadAvg1m != 2.25 {
		t.Fatalf("LoadAvg1m = %v, want 2.25", m.LoadAvg1m)
	}
	if logs != 0 {
		t.Fatalf("expected 0 warnings, got %d", logs)
	}

	// Missing procfs + corrupt limit files must log once each and never crash.
	reader.MemInfoPath = filepath.Join(tmp, "missing-meminfo")
	reader.LoadAvgPath = filepath.Join(tmp, "missing-loadavg")
	if err := os.WriteFile(filepath.Join(limitsDir, "memory-floor-mb"), []byte("not-an-int"), 0o644); err != nil {
		t.Fatal(err)
	}

	m1 := reader.Read(cfg)
	m2 := reader.Read(cfg)
	if m1.MemoryAvailMB != nil || m1.LoadAvg1m != nil || m1.MemoryFloorMB != cfg.MemoryFloorMiB {
		t.Fatalf("unexpected fallback metrics: %+v", m1)
	}
	if m2.MemoryAvailMB != nil || logs != 3 {
		t.Fatalf("expected exactly 3 one-time warnings across 2 reads, got %d", logs)
	}
}

func TestPauseFilePersistence(t *testing.T) {
	cfg := daemonTestConfig(t)
	d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	if d.Paused() {
		t.Fatalf("expected initial Paused=false")
	}

	if err := d.Pause(); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true after Pause()")
	}
	info, err := os.Stat(cfg.Paths.PauseFile)
	if err != nil {
		t.Fatalf("PauseFile stat error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("PauseFile mode = %o, want 0600", info.Mode().Perm())
	}

	// Simulate restart: new Daemon reads existing PauseFile.
	d2, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{})
	if err != nil {
		t.Fatalf("NewDaemon restart error = %v", err)
	}
	if !d2.Paused() || !d2.Snapshot().Paused {
		t.Fatalf("expected Paused=true on restart when PauseFile exists")
	}

	if err := d2.Resume(); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if d2.Paused() || d2.Snapshot().Paused {
		t.Fatalf("expected Paused=false after Resume()")
	}
	if _, err := os.Stat(cfg.Paths.PauseFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected PauseFile removed, stat err = %v", err)
	}
}

func TestSpawnRollbackOnCreateJITConfigAndRunPodFailure(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[10] = []forge.WorkflowJob{{
		ID: 55, RunID: 10, Repo: "org/app", Name: "test", Status: "queued",
		Labels: []string{"self-hosted", "Linux", "local-docker"}, CreatedAt: t0,
	}}
	dk := &fakeDocker{}
	planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "abcd1234" }))
	d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithPlanner(planner),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. CreateJITConfig failure rolls back issued[55].
	fg.jitErr = errors.New("jit failed")
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce error = %v", err)
	}
	if _, exists := planner.State.Issued[55]; exists {
		t.Fatalf("expected Issued[55] rolled back on CreateJITConfig failure")
	}
	if len(dk.runCalls) != 0 {
		t.Fatalf("expected RunPod not called when CreateJITConfig failed")
	}

	// 2. RunPod failure rolls back issued[55].
	fg.jitErr = nil
	dk.runErr = errors.New("docker daemon failed")
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce error = %v", err)
	}
	if _, exists := planner.State.Issued[55]; exists {
		t.Fatalf("expected Issued[55] rolled back on RunPod failure")
	}

	// 3. Recovery on next tick succeeds and preserves verbatim JobLabels.
	dk.runErr = nil
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce error = %v", err)
	}
	if _, exists := planner.State.Issued[55]; !exists {
		t.Fatalf("expected Issued[55] retained after successful spawn")
	}
	if len(dk.runCalls) != 2 || len(fg.jitCalls) != 3 {
		t.Fatalf("unexpected call counts: run=%d jit=%d", len(dk.runCalls), len(fg.jitCalls))
	}
	if !slices.Equal(fg.jitCalls[2].labels, []string{"self-hosted", "Linux", "local-docker"}) {
		t.Fatalf("verbatim labels not forwarded: %v", fg.jitCalls[2].labels)
	}
	if dk.runCalls[1].AutoRemove != false || dk.runCalls[1].StopTimeout != 30 {
		t.Fatalf("unexpected RunPodSpec flags: %+v", dk.runCalls[1])
	}
}

func TestAtomicColdQuietReapAndMaxBusyReap(t *testing.T) {
	cfg := daemonTestConfig(t)
	cfg.BootGraceSeconds = 60
	cfg.ColdQuietTicks = 1
	cfg.Slots.Big.MaxBusySeconds = 120
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	now := t0.Add(120 * time.Second)

	pod := scheduler.PodState{
		Name: "box-org-app-11111111", RunnerName: "box-org-app-11111111",
		Repo: "org/app", JobID: 71, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0,
	}

	fg := newFakeForge()
	fg.runners["org/app"] = []forge.Runner{{ID: 888, Name: pod.RunnerName, Busy: false}}
	dk := &fakeDocker{pods: []scheduler.PodState{pod}}
	planner := scheduler.NewPlanner()
	planner.State.Issued[71] = scheduler.IssuedEntry{RunnerName: pod.RunnerName, IssuedAt: t0, Repo: "org/app"}

	d, err := NewDaemon(cfg, fg, dk, fakeTokens{},
		WithClock(func() time.Time { return now }),
		WithPlanner(planner),
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 422 BusyConflict aborts StopPod and keeps Issued[71].
	fg.deleteResult = forge.BusyConflict
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(dk.stopCalls) != 0 {
		t.Fatalf("StopPod must not be called on 422 BusyConflict")
	}
	if _, ok := planner.State.Issued[71]; !ok {
		t.Fatalf("Issued[71] must remain on 422 BusyConflict")
	}

	// 2. 204 Deleted proceeds to StopPod AFTER DeleteRunner and clears Issued[71].
	fg.deleteResult = forge.Deleted
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fg.deleteCalls) != 2 || len(dk.stopCalls) != 1 {
		t.Fatalf("expected StopPod after DeleteRunner, got delete=%d stop=%d", len(fg.deleteCalls), len(dk.stopCalls))
	}
	if _, ok := planner.State.Issued[71]; ok {
		t.Fatalf("expected Issued[71] cleared after cold_quiet reap")
	}

	// 3. max_busy_seconds reap calls ForceRemovePod, best-effort DeleteRunner, and clears Issued.
	busyPod := scheduler.PodState{
		Name: "box-org-app-22222222", RunnerName: "box-org-app-22222222",
		Repo: "org/app", JobID: 72, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: t0,
	}
	fg.runners["org/app"] = []forge.Runner{{ID: 999, Name: busyPod.RunnerName, Busy: true}}
	dk.pods = []scheduler.PodState{busyPod}
	planner.State.Issued[72] = scheduler.IssuedEntry{RunnerName: busyPod.RunnerName, IssuedAt: t0, Repo: "org/app"}
	planner.State.BusySince[busyPod.RunnerName] = t0

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dk.forceCalls, []string{busyPod.Name}) {
		t.Fatalf("ForceRemovePod calls = %v, want [%s]", dk.forceCalls, busyPod.Name)
	}
	if _, ok := planner.State.Issued[72]; ok {
		t.Fatalf("expected Issued[72] cleared after max_busy_seconds reap")
	}
}

func TestPollIntervalSwitchingAndCircuitBreakerClamp(t *testing.T) {
	cfg := daemonTestConfig(t)
	cfg.Repos = []string{"org-a/r1", "org-b/r2"}
	cfg.PollIntervalSeconds = 20
	cfg.IdlePollIntervalSeconds = 30
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	d, err := NewDaemon(cfg, fg, &fakeDocker{}, fakeTokens{}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	if got := d.NextPollInterval(0, 0, now); got != 30*time.Second {
		t.Fatalf("idle poll = %v, want 30s", got)
	}
	if got := d.NextPollInterval(1, 0, now); got != 20*time.Second {
		t.Fatalf("active pod poll = %v, want 20s", got)
	}
	if got := d.NextPollInterval(0, 2, now); got != 20*time.Second {
		t.Fatalf("queued poll = %v, want 20s", got)
	}

	// Only one owner throttled -> do not clamp.
	r1 := now.Add(90 * time.Second)
	fg.rateLimits["org-a"] = forge.RateLimitState{Throttled: true, ResetAt: &r1}
	if got := d.NextPollInterval(0, 0, now); got != 30*time.Second {
		t.Fatalf("partial open breaker poll = %v, want 30s", got)
	}

	// Both owners throttled -> clamp to earliest reset (90s), capped at DefaultMaxBreakerPause (300s).
	r2 := now.Add(150 * time.Second)
	fg.rateLimits["org-b"] = forge.RateLimitState{Throttled: true, ResetAt: &r2}
	if got := d.NextPollInterval(0, 0, now); got != 90*time.Second {
		t.Fatalf("all open breaker poll = %v, want 90s", got)
	}

	r1Far := now.Add(900 * time.Second)
	r2Far := now.Add(900 * time.Second)
	fg.rateLimits["org-a"] = forge.RateLimitState{Throttled: true, ResetAt: &r1Far}
	fg.rateLimits["org-b"] = forge.RateLimitState{Throttled: true, ResetAt: &r2Far}
	if got := d.NextPollInterval(0, 0, now); got != forge.DefaultMaxBreakerPause {
		t.Fatalf("far open breaker poll = %v, want %v", got, forge.DefaultMaxBreakerPause)
	}
}

func TestStatusSnapshotJSONShapeAndConcurrentAccess(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.privateErr["org/app"] = forge.ErrRepoNotPrivate
	dk := &fakeDocker{}
	d, err := NewDaemon(cfg, fg, dk, fakeTokens{err: os.ErrNotExist},
		WithClock(func() time.Time { return t0 }),
		WithBuildInfo("2.0.0", "abc1234"),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(d.Snapshot())
	if err != nil {
		t.Fatalf("json.Marshal(Snapshot) error = %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("json.Unmarshal error = %v", err)
	}

	if doc["schema"] != float64(2) {
		t.Fatalf("schema = %v, want 2", doc["schema"])
	}
	if doc["locked"] != true {
		t.Fatalf("locked = %v, want true", doc["locked"])
	}
	for _, arrayField := range []string{"owner_tokens", "pods", "queue", "repos"} {
		v, ok := doc[arrayField]
		if !ok || v == nil || reflect.ValueOf(v).Kind() != reflect.Slice {
			t.Fatalf("%s must be non-null JSON array, got %#v", arrayField, v)
		}
	}
	rl, ok := doc["rate_limit"].(map[string]any)
	if !ok || rl == nil {
		t.Fatalf("rate_limit must be non-null JSON object, got %#v", doc["rate_limit"])
	}
	slots := doc["slots"].(map[string]any)
	bigSlot := slots["big"].(map[string]any)
	if bigSlot["max_busy_seconds"] != float64(cfg.Slots.Big.MaxBusySeconds) {
		t.Fatalf("slots.big.max_busy_seconds = %v, want %d", bigSlot["max_busy_seconds"], cfg.Slots.Big.MaxBusySeconds)
	}

	// Concurrent RunOnce + Pause/Resume + Snapshot stress check under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if id%2 == 0 {
					_, _ = d.RunOnce(context.Background())
				} else {
					_ = d.Pause()
					_ = d.Snapshot()
					_ = d.Resume()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestMidTickPauseAndResumePreservedInSnapshot(t *testing.T) {
	cfg := daemonTestConfig(t)
	fg := newFakeForge()
	dk := &fakeDocker{}

	d, err := NewDaemon(cfg, fg, dk, fakeTokens{})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	// Pause mid-tick during forge polling: Snapshot().Paused must remain true after RunOnce finishes.
	fg.onListRuns = func() {
		if err := d.Pause(); err != nil {
			t.Errorf("mid-tick Pause() error = %v", err)
		}
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce (pause mid-tick) error = %v", err)
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true and Snapshot().Paused=true after mid-tick Pause(), got (%v, %v)", d.Paused(), d.Snapshot().Paused)
	}

	// Resume mid-tick during forge polling: Snapshot().Paused must remain false after RunOnce finishes.
	fg.onListRuns = func() {
		if err := d.Resume(); err != nil {
			t.Errorf("mid-tick Resume() error = %v", err)
		}
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce (resume mid-tick) error = %v", err)
	}
	if d.Paused() || d.Snapshot().Paused {
		t.Fatalf("expected Paused=false and Snapshot().Paused=false after mid-tick Resume(), got (%v, %v)", d.Paused(), d.Snapshot().Paused)
	}
}

func TestMidPollPausePreventsSpawn(t *testing.T) {
	cfg := daemonTestConfig(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	fg := newFakeForge()
	fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
	fg.jobs[10] = []forge.WorkflowJob{{
		ID: 55, RunID: 10, Repo: "org/app", Name: "test", Status: "queued",
		Labels: []string{"self-hosted", "Linux", "local-docker"}, CreatedAt: t0,
	}}
	dk := &fakeDocker{}
	planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "abcd1234" }))
	d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return t0 }),
		WithPlanner(planner),
	)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	fg.onListRuns = func() {
		if err := d.Pause(); err != nil {
			t.Errorf("mid-poll Pause() error = %v", err)
		}
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if len(dk.runCalls) != 0 {
		t.Fatalf("expected 0 RunPod calls after mid-poll Pause(), got %d", len(dk.runCalls))
	}
	if len(fg.jitCalls) != 0 {
		t.Fatalf("expected 0 CreateJITConfig calls after mid-poll Pause(), got %d", len(fg.jitCalls))
	}
	if !d.Paused() || !d.Snapshot().Paused {
		t.Fatalf("expected Paused=true and Snapshot().Paused=true, got (%v, %v)", d.Paused(), d.Snapshot().Paused)
	}
	if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
		t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
	}
	if _, exists := planner.State.Issued[55]; exists {
		t.Fatalf("expected Issued[55] absent after mid-poll Pause()")
	}
}

func TestMidSpawnLoopPauseClearsRemainingIssued(t *testing.T) {
	t.Run("pause during CreateJITConfig before RunPod", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Slots.Little.Count = 2
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 101, RunID: 10, Repo: "org/app", Name: "job-1", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0},
			{ID: 102, RunID: 10, Repo: "org/app", Name: "job-2", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)},
		}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner()
		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPlanner(planner),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		fg.onCreateJITConfig = func() {
			if err := d.Pause(); err != nil {
				t.Errorf("mid-loop Pause() error = %v", err)
			}
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(fg.jitCalls) != 1 || len(dk.runCalls) != 0 {
			t.Fatalf("expected jit=1 run=0, got jit=%d run=%d", len(fg.jitCalls), len(dk.runCalls))
		}
		for _, jobID := range []int64{101, 102} {
			if _, exists := planner.State.Issued[jobID]; exists {
				t.Fatalf("expected Issued[%d] cleared after mid-loop Pause()", jobID)
			}
		}
		if !d.Paused() || !d.Snapshot().Paused {
			t.Fatalf("expected Paused=true and Snapshot().Paused=true")
		}
		if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
			t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
		}
	})

	t.Run("pause during RunPod clears subsequent unspawned items", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Slots.Little.Count = 2
		t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 201, RunID: 10, Repo: "org/app", Name: "job-1", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0},
			{ID: 202, RunID: 10, Repo: "org/app", Name: "job-2", Status: "queued", Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0.Add(time.Second)},
		}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner()
		d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPlanner(planner),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		dk.onRunPod = func() {
			if err := d.Pause(); err != nil {
				t.Errorf("mid-RunPod Pause() error = %v", err)
			}
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if len(fg.jitCalls) != 1 || len(dk.runCalls) != 1 {
			t.Fatalf("expected jit=1 run=1, got jit=%d run=%d", len(fg.jitCalls), len(dk.runCalls))
		}
		if _, exists := planner.State.Issued[201]; !exists {
			t.Fatalf("expected Issued[201] retained for spawned pod")
		}
		if _, exists := planner.State.Issued[202]; exists {
			t.Fatalf("expected Issued[202] cleared for unspawned item")
		}
		if !d.Paused() || !d.Snapshot().Paused {
			t.Fatalf("expected Paused=true and Snapshot().Paused=true")
		}
		if snap := d.Snapshot(); snap.Waiting == nil || *snap.Waiting != "paused" {
			t.Fatalf("expected Waiting=paused, got %v", snap.Waiting)
		}
	})
}

func TestSchedulerAndDaemonHaveNoExcludedTerms(t *testing.T) {
	paths := []string{
		"docker.go",
		"sysinfo.go",
		"status.go",
		"daemon.go",
		"daemon_test.go",
		filepath.Join("..", "scheduler", "planner.go"),
		filepath.Join("..", "scheduler", "planner_test.go"),
	}
	excluded := []string{"bud" + "get", "daily_" + "jobs", "Bud" + "getConfig", "Bud" + "getState"}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", p, err)
		}
		lower := strings.ToLower(string(data))
		for _, term := range excluded {
			if strings.Contains(lower, strings.ToLower(term)) {
				t.Fatalf("%s unexpectedly contains excluded term %q", p, term)
			}
		}
	}
}

func TestRuntimeConstantsAndWithDockerRuntimeProfile(t *testing.T) {
	if DefaultKataRuntime != "io.containerd.kata-rs.v2" {
		t.Fatalf("DefaultKataRuntime = %q, want io.containerd.kata-rs.v2", DefaultKataRuntime)
	}
	if DefaultKataVZRuntime != "io.containerd.kata.v2" {
		t.Fatalf("DefaultKataVZRuntime = %q, want io.containerd.kata.v2", DefaultKataVZRuntime)
	}
	if DefaultSysboxRuntime != "sysbox-runc" {
		t.Fatalf("DefaultSysboxRuntime = %q, want sysbox-runc", DefaultSysboxRuntime)
	}

	def := NewCLIDockerClient()
	if def.RuntimeProfile != config.RuntimeKataDragonball {
		t.Fatalf("default RuntimeProfile = %q, want %q", def.RuntimeProfile, config.RuntimeKataDragonball)
	}
	if def.Runtime != DefaultKataRuntime {
		t.Fatalf("default Runtime = %q, want %q", def.Runtime, DefaultKataRuntime)
	}

	cases := []struct {
		name        string
		opts        []CLIDockerOption
		wantProfile config.RuntimeProfile
		wantRuntime string
	}{
		{
			name:        "kata-dragonball",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeKataDragonball)},
			wantProfile: config.RuntimeKataDragonball,
			wantRuntime: DefaultKataRuntime,
		},
		{
			name:        "kata-vz",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeKataVZ)},
			wantProfile: config.RuntimeKataVZ,
			wantRuntime: DefaultKataVZRuntime,
		},
		{
			name:        "sysbox",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeSysbox)},
			wantProfile: config.RuntimeSysbox,
			wantRuntime: DefaultSysboxRuntime,
		},
		{
			name:        "WithRuntime after WithDockerRuntimeProfile overrides runtime",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeSysbox), WithRuntime("custom-runc")},
			wantProfile: config.RuntimeSysbox,
			wantRuntime: "custom-runc",
		},
		{
			name:        "WithDockerRuntimeProfile after WithRuntime updates runtime",
			opts:        []CLIDockerOption{WithRuntime("custom-runc"), WithDockerRuntimeProfile(config.RuntimeSysbox)},
			wantProfile: config.RuntimeSysbox,
			wantRuntime: DefaultSysboxRuntime,
		},
		{
			name:        "invalid profile ignored and preserves default",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile(config.RuntimeProfile("runc"))},
			wantProfile: config.RuntimeKataDragonball,
			wantRuntime: DefaultKataRuntime,
		},
		{
			name:        "empty profile ignored and preserves default",
			opts:        []CLIDockerOption{WithDockerRuntimeProfile("")},
			wantProfile: config.RuntimeKataDragonball,
			wantRuntime: DefaultKataRuntime,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := NewCLIDockerClient(tc.opts...)
			if cli.RuntimeProfile != tc.wantProfile {
				t.Fatalf("RuntimeProfile = %q, want %q", cli.RuntimeProfile, tc.wantProfile)
			}
			if cli.Runtime != tc.wantRuntime {
				t.Fatalf("Runtime = %q, want %q", cli.Runtime, tc.wantRuntime)
			}
		})
	}
}

func TestCLIDockerClientBuildRunArgsRuntimeProfiles(t *testing.T) {
	baseSpec := func(profile config.RuntimeProfile) RunPodSpec {
		return RunPodSpec{
			Name:            "box-org-app-12345678",
			Image:           "ci-runner:v2",
			RuntimeProfile:  profile,
			JITConfig:       "jit-secret",
			Repo:            "org/app",
			JobID:           99,
			RunnerID:        "box-org-app-12345678",
			SlotClass:       config.SlotBig,
			JobClass:        config.SlotLittle,
			CPUs:            4,
			MemoryMiB:       4096,
			AutoRemove:      true,
			StopTimeout:     45,
			SeedVolume:      "custom-seed",
			ScratchDir:      "/var/lib/ci-gate/scratch/pod1",
			Network:         "ci-net-1",
			IPv4:            "10.249.1.2",
			EgressProxy:     "http://10.249.1.1:3128",
			RegistryMirror:  "http://10.249.1.1:5000",
			EphemeralSizeGB: 40,
		}
	}

	hasArgPair := func(args []string, key, val string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == key && args[i+1] == val {
				return true
			}
		}
		return false
	}

	profileCases := []struct {
		profile     config.RuntimeProfile
		wantRuntime string
		wantKata    bool
	}{
		{config.RuntimeKataDragonball, DefaultKataRuntime, true},
		{config.RuntimeKataVZ, DefaultKataVZRuntime, true},
		{config.RuntimeSysbox, DefaultSysboxRuntime, false},
	}

	for _, tc := range profileCases {
		t.Run(string(tc.profile), func(t *testing.T) {
			var runArgs []string
			cli := NewCLIDockerClient(
				WithDockerRuntimeProfile(tc.profile),
				WithCommandRunner(func(_ context.Context, _ string, args ...string) ([]byte, error) {
					runArgs = append([]string{}, args...)
					return nil, nil
				}),
			)

			spec := baseSpec(tc.profile)
			if err := cli.RunPod(context.Background(), spec); err != nil {
				t.Fatalf("RunPod() error = %v", err)
			}
			if slices.Contains(runArgs, "--rm") {
				t.Fatalf("RunPod unexpectedly emitted --rm: %v", runArgs)
			}
			if !hasArgPair(runArgs, "--runtime", tc.wantRuntime) {
				t.Fatalf("missing --runtime %s in %v", tc.wantRuntime, runArgs)
			}
			if !hasArgPair(runArgs, "--env", "CI_RUNTIME_PROFILE="+string(tc.profile)) {
				t.Fatalf("missing CI_RUNTIME_PROFILE=%s in %v", tc.profile, runArgs)
			}

			// Preserved flags across all profiles.
			requiredPairs := [][2]string{
				{"--stop-timeout", "45"},
				{"--cpus", "4"},
				{"--memory", "4096m"},
				{"--network", "ci-net-1"},
				{"--ip", "10.249.1.2"},
				{"--sysctl", "net.ipv4.ip_forward=1"},
				{"--label", LabelRunnerID + "=box-org-app-12345678"},
				{"--label", LabelSlotClass + "=big"},
				{"--label", LabelJobClass + "=little"},
				{"--label", LabelRepo + "=org/app"},
				{"--label", LabelJobID + "=99"},
				{"--env", "JITCONFIG=jit-secret"},
				{"--env", "CI_CPUS=4"},
				{"--env", "CI_REPO=org/app"},
				{"--env", "EPHEMERAL_SIZE_GB=40"},
				{"--env", "CI_EGRESS_PROXY=http://10.249.1.1:3128"},
				{"--env", "CI_REGISTRY_MIRROR=http://10.249.1.1:5000"},
				{"--volume", "custom-seed:/mnt/seed:ro"},
				{"--volume", "/var/lib/ci-gate/scratch/pod1:/mnt/pod-scratch:rw"},
			}
			for _, kv := range requiredPairs {
				if !hasArgPair(runArgs, kv[0], kv[1]) {
					t.Fatalf("missing %s %s in %v", kv[0], kv[1], runArgs)
				}
			}

			kataPairs := [][2]string{
				{"--security-opt", "seccomp=unconfined"},
				{"--security-opt", "apparmor=unconfined"},
				{"--device-cgroup-rule", "b 7:* rwm"},
				{"--device-cgroup-rule", "c 10:237 rwm"},
			}
			if tc.wantKata {
				if !slices.Contains(runArgs, "--cap-add=ALL") {
					t.Fatalf("missing --cap-add=ALL for %s: %v", tc.profile, runArgs)
				}
				for _, kv := range kataPairs {
					if !hasArgPair(runArgs, kv[0], kv[1]) {
						t.Fatalf("missing %s %s for %s: %v", kv[0], kv[1], tc.profile, runArgs)
					}
				}
			} else {
				if slices.Contains(runArgs, "--cap-add=ALL") {
					t.Fatalf("sysbox must omit --cap-add=ALL: %v", runArgs)
				}
				joined := strings.Join(runArgs, " ")
				for _, forbidden := range []string{"seccomp=unconfined", "apparmor=unconfined", "--device-cgroup-rule", "b 7:* rwm", "c 10:237 rwm"} {
					if strings.Contains(joined, forbidden) {
						t.Fatalf("sysbox must omit %q: %v", forbidden, runArgs)
					}
				}
			}
		})
	}

	t.Run("precedence", func(t *testing.T) {
		cases := []struct {
			name        string
			client      *CLIDockerClient
			specProfile config.RuntimeProfile
			specRuntime string
			wantProfile config.RuntimeProfile
			wantRuntime string
		}{
			{
				name:        "zero client defaults to kata-dragonball",
				client:      &CLIDockerClient{},
				wantProfile: config.RuntimeKataDragonball,
				wantRuntime: DefaultKataRuntime,
			},
			{
				name:        "client profile and runtime used when spec empty",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataVZ)),
				wantProfile: config.RuntimeKataVZ,
				wantRuntime: DefaultKataVZRuntime,
			},
			{
				name:        "client custom runtime preserved when spec empty",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataVZ), WithRuntime("custom-client-oci")),
				wantProfile: config.RuntimeKataVZ,
				wantRuntime: "custom-client-oci",
			},
			{
				name:        "spec profile overrides client profile and client runtime",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataDragonball), WithRuntime("custom-client-oci")),
				specProfile: config.RuntimeSysbox,
				wantProfile: config.RuntimeSysbox,
				wantRuntime: DefaultSysboxRuntime,
			},
			{
				name:        "spec runtime overrides spec profile runtime",
				client:      NewCLIDockerClient(WithDockerRuntimeProfile(config.RuntimeKataDragonball)),
				specProfile: config.RuntimeSysbox,
				specRuntime: "custom-spec-oci",
				wantProfile: config.RuntimeSysbox,
				wantRuntime: "custom-spec-oci",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				spec := baseSpec(tc.specProfile)
				spec.Runtime = tc.specRuntime
				args, err := tc.client.BuildRunArgs(spec)
				if err != nil {
					t.Fatalf("BuildRunArgs() error = %v", err)
				}
				if !hasArgPair(args, "--runtime", tc.wantRuntime) {
					t.Fatalf("--runtime = want %q in %v", tc.wantRuntime, args)
				}
				if !hasArgPair(args, "--env", "CI_RUNTIME_PROFILE="+string(tc.wantProfile)) {
					t.Fatalf("CI_RUNTIME_PROFILE = want %q in %v", tc.wantProfile, args)
				}
			})
		}
	})
}

func TestDaemonRuntimeProfileDefaultsAndRunOncePropagation(t *testing.T) {
	cases := []struct {
		name        string
		cfgProfile  config.RuntimeProfile
		opts        []Option
		wantProfile config.RuntimeProfile
	}{
		{
			name:        "empty config defaults to kata-dragonball",
			cfgProfile:  "",
			wantProfile: config.RuntimeKataDragonball,
		},
		{
			name:        "kata-vz from config",
			cfgProfile:  config.RuntimeKataVZ,
			wantProfile: config.RuntimeKataVZ,
		},
		{
			name:        "sysbox from config",
			cfgProfile:  config.RuntimeSysbox,
			wantProfile: config.RuntimeSysbox,
		},
		{
			name:        "WithRuntimeProfile option overrides config",
			cfgProfile:  config.RuntimeKataDragonball,
			opts:        []Option{WithRuntimeProfile(config.RuntimeSysbox)},
			wantProfile: config.RuntimeSysbox,
		},
		{
			name:        "invalid WithRuntimeProfile option ignored",
			cfgProfile:  config.RuntimeKataVZ,
			opts:        []Option{WithRuntimeProfile(config.RuntimeProfile("invalid"))},
			wantProfile: config.RuntimeKataVZ,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := daemonTestConfig(t)
			cfg.RuntimeProfile = tc.cfgProfile
			t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

			fg := newFakeForge()
			fg.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
			fg.jobs[10] = []forge.WorkflowJob{{
				ID: 101, RunID: 10, Repo: "org/app", Name: "build", Status: "queued",
				Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
			}}
			dk := &fakeDocker{}
			opts := append([]Option{WithClock(func() time.Time { return t0 })}, tc.opts...)
			d, err := NewDaemon(cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}}, opts...)
			if err != nil {
				t.Fatalf("NewDaemon() error = %v", err)
			}
			if d.runtimeProfile != tc.wantProfile {
				t.Fatalf("d.runtimeProfile = %q, want %q", d.runtimeProfile, tc.wantProfile)
			}

			if _, err := d.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce() error = %v", err)
			}
			if len(dk.runCalls) != 1 {
				t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
			}
			if dk.runCalls[0].RuntimeProfile != tc.wantProfile {
				t.Fatalf("RunPodSpec.RuntimeProfile = %q, want %q", dk.runCalls[0].RuntimeProfile, tc.wantProfile)
			}
		})
	}
}

func TestCLIDockerClientBuildRunArgsEgressMode(t *testing.T) {
	cli := NewCLIDockerClient()
	hasArgPair := func(args []string, flag, value string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag && args[i+1] == value {
				return true
			}
		}
		return false
	}

	t.Run("direct mode attaches cidirect0 and omits proxy envs", func(t *testing.T) {
		args, err := cli.BuildRunArgs(RunPodSpec{
			Name:           "box-org-app-direct01",
			RuntimeProfile: config.RuntimeKataDragonball,
			JITConfig:      "jit-secret",
			Repo:           "org/app",
			JobID:          101,
			SlotClass:      config.SlotLittle,
			CPUs:           2,
			MemoryMiB:      2048,
			EgressMode:     config.EgressModeDirect,
			EgressProxy:    "http://10.249.0.2:3128",
		})
		if err != nil {
			t.Fatalf("BuildRunArgs(direct) error = %v", err)
		}
		if !hasArgPair(args, "--network", "cidirect0") {
			t.Fatalf("direct mode missing --network cidirect0 in %v", args)
		}
		if !hasArgPair(args, "--env", "EGRESS_MODE=direct") {
			t.Fatalf("direct mode missing --env EGRESS_MODE=direct in %v", args)
		}
		for _, a := range args {
			for _, forbidden := range []string{"CI_EGRESS_PROXY=", "HTTP_PROXY=", "HTTPS_PROXY=", "http_proxy=", "https_proxy="} {
				if strings.HasPrefix(a, forbidden) {
					t.Fatalf("direct mode must omit %s, got %q in %v", forbidden, a, args)
				}
			}
		}
	})

	t.Run("allowlist mode preserves network, proxy, and EGRESS_MODE=allowlist", func(t *testing.T) {
		args, err := cli.BuildRunArgs(RunPodSpec{
			Name:           "box-org-app-allow01",
			RuntimeProfile: config.RuntimeKataDragonball,
			JITConfig:      "jit-secret",
			Repo:           "org/app",
			JobID:          102,
			SlotClass:      config.SlotLittle,
			CPUs:           2,
			MemoryMiB:      2048,
			Network:        "ciegress0",
			EgressMode:     config.EgressModeAllowlist,
			EgressProxy:    "http://10.249.0.2:3128",
		})
		if err != nil {
			t.Fatalf("BuildRunArgs(allowlist) error = %v", err)
		}
		if !hasArgPair(args, "--network", "ciegress0") {
			t.Fatalf("allowlist mode missing --network ciegress0 in %v", args)
		}
		if !hasArgPair(args, "--env", "CI_EGRESS_PROXY=http://10.249.0.2:3128") {
			t.Fatalf("allowlist mode missing CI_EGRESS_PROXY in %v", args)
		}
		if !hasArgPair(args, "--env", "EGRESS_MODE=allowlist") {
			t.Fatalf("allowlist mode missing EGRESS_MODE=allowlist in %v", args)
		}
	})
}

func TestCheckDirectEgressReady(t *testing.T) {
	validIPv4Input := strings.Join([]string{
		"-N CI-GATE-INPUT",
		"-A CI-GATE-INPUT -i cidirect0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
		"-A CI-GATE-INPUT -i cidirect0 -j DROP",
		"-A CI-GATE-INPUT -j RETURN",
	}, "\n")
	validIPv4User := strings.Join([]string{
		"-N DOCKER-USER",
		"-A DOCKER-USER -i cidirect0 -m addrtype --dst-type LOCAL -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 10.0.0.0/8 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 172.16.0.0/12 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 192.168.0.0/16 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 100.64.0.0/10 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 169.254.0.0/16 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 127.0.0.0/8 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d 224.0.0.0/4 -j DROP",
		"-A DOCKER-USER -i cidirect0 -o eth0 -j RETURN",
		"-A DOCKER-USER -i cidirect0 -j DROP",
		"-A DOCKER-USER -j RETURN",
	}, "\n")
	validIPv6Input := strings.Join([]string{
		"-N CI-GATE-INPUT",
		"-A CI-GATE-INPUT -i cidirect0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
		"-A CI-GATE-INPUT -i cidirect0 -j DROP",
		"-A CI-GATE-INPUT -j RETURN",
	}, "\n")
	validIPv6User := strings.Join([]string{
		"-N DOCKER-USER",
		"-A DOCKER-USER -i cidirect0 -m addrtype --dst-type LOCAL -j DROP",
		"-A DOCKER-USER -i cidirect0 -d fc00::/7 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d fe80::/10 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d ::1/128 -j DROP",
		"-A DOCKER-USER -i cidirect0 -d ff00::/8 -j DROP",
		"-A DOCKER-USER -i cidirect0 -o eth0 -j RETURN",
		"-A DOCKER-USER -i cidirect0 -j DROP",
		"-A DOCKER-USER -j RETURN",
	}, "\n")

	makeRunner := func(netErr error, v4In, v4User, v6In, v6User string) CommandRunner {
		return func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "docker" && slices.Contains(args, "network") && slices.Contains(args, "inspect") {
				if netErr != nil {
					return []byte("Error: No such network: cidirect0"), netErr
				}
				return []byte("cidirect0\n"), nil
			}
			if name == "iptables" && slices.Contains(args, "CI-GATE-INPUT") {
				return []byte(v4In), nil
			}
			if name == "iptables" && slices.Contains(args, "DOCKER-USER") {
				return []byte(v4User), nil
			}
			if name == "ip6tables" && slices.Contains(args, "CI-GATE-INPUT") {
				return []byte(v6In), nil
			}
			if name == "ip6tables" && slices.Contains(args, "DOCKER-USER") {
				return []byte(v6User), nil
			}
			return nil, fmt.Errorf("unexpected command: %s %v", name, args)
		}
	}

	t.Run("succeeds when cidirect0 network and IPv4/IPv6 firewall rules exist", func(t *testing.T) {
		err := CheckDirectEgressReady(context.Background(), makeRunner(nil, validIPv4Input, validIPv4User, validIPv6Input, validIPv6User))
		if err != nil {
			t.Fatalf("CheckDirectEgressReady() unexpected error = %v", err)
		}
	})

	t.Run("fails closed when cidirect0 docker network is missing", func(t *testing.T) {
		err := CheckDirectEgressReady(context.Background(), makeRunner(errors.New("not found"), validIPv4Input, validIPv4User, validIPv6Input, validIPv6User))
		if err == nil {
			t.Fatalf("expected error when cidirect0 network is missing")
		}
		if !strings.Contains(err.Error(), "cidirect0") || !strings.Contains(err.Error(), "ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want actionable mention of cidirect0 and ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("fails closed when IPv4 firewall rules are missing", func(t *testing.T) {
		err := CheckDirectEgressReady(context.Background(), makeRunner(nil, validIPv4Input, "-N DOCKER-USER\n", validIPv6Input, validIPv6User))
		if err == nil {
			t.Fatalf("expected error when IPv4 DOCKER-USER rules are missing")
		}
		if !strings.Contains(err.Error(), "cidirect0") || !strings.Contains(err.Error(), "ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want actionable mention of cidirect0 and ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("fails closed when IPv6 firewall rules are missing", func(t *testing.T) {
		err := CheckDirectEgressReady(context.Background(), makeRunner(nil, validIPv4Input, validIPv4User, "-N CI-GATE-INPUT\n", validIPv6User))
		if err == nil {
			t.Fatalf("expected error when IPv6 CI-GATE-INPUT rules are missing")
		}
		if !strings.Contains(err.Error(), "cidirect0") || !strings.Contains(err.Error(), "ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want actionable mention of cidirect0 and ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("default ready marker path", func(t *testing.T) {
		if DirectFirewallReadyPath != "/run/ci-gate-firewall/cidirect0.ready" {
			t.Fatalf("DirectFirewallReadyPath = %q, want /run/ci-gate-firewall/cidirect0.ready", DirectFirewallReadyPath)
		}
	})

	withReadyMarker := func(t *testing.T, path string) {
		t.Helper()
		orig := DirectFirewallReadyPath
		DirectFirewallReadyPath = path
		t.Cleanup(func() { DirectFirewallReadyPath = orig })
	}

	makeIptablesFallbackRunner := func(iptOut string, iptErr error) CommandRunner {
		return func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "docker" && slices.Contains(args, "network") && slices.Contains(args, "inspect") {
				return []byte("cidirect0\n"), nil
			}
			if name == "iptables" || name == "ip6tables" {
				return []byte(iptOut), iptErr
			}
			return nil, fmt.Errorf("unexpected command: %s %v", name, args)
		}
	}

	freshMarker := fmt.Sprintf("cidirect0=ready\ntimestamp=%d\n", time.Now().Unix())

	t.Run("falls back to ready marker when iptables is missing", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "cidirect0.ready")
		if err := os.WriteFile(markerPath, []byte(freshMarker), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		withReadyMarker(t, markerPath)

		runner := makeIptablesFallbackRunner("", &exec.Error{Name: "iptables", Err: exec.ErrNotFound})
		if err := CheckDirectEgressReady(context.Background(), runner); err != nil {
			t.Fatalf("CheckDirectEgressReady() unexpected error = %v", err)
		}
	})

	t.Run("falls back to ready marker when iptables returns permission denied", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "cidirect0.ready")
		if err := os.WriteFile(markerPath, []byte(freshMarker), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		withReadyMarker(t, markerPath)

		runner := makeIptablesFallbackRunner(
			"iptables v1.8.9 (nf_tables): Could not fetch rule set generation id: Permission denied (you must be root)",
			errors.New("exit status 4"),
		)
		if err := CheckDirectEgressReady(context.Background(), runner); err != nil {
			t.Fatalf("CheckDirectEgressReady() unexpected error = %v", err)
		}
	})

	t.Run("fails closed when iptables is missing and marker is missing", func(t *testing.T) {
		withReadyMarker(t, filepath.Join(t.TempDir(), "cidirect0.ready"))

		runner := makeIptablesFallbackRunner("", &exec.Error{Name: "iptables", Err: exec.ErrNotFound})
		err := CheckDirectEgressReady(context.Background(), runner)
		if err == nil {
			t.Fatalf("expected error when ready marker is missing")
		}
		if !strings.Contains(err.Error(), "sudo ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want mention of sudo ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("fails closed when iptables is missing and marker is empty", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "cidirect0.ready")
		if err := os.WriteFile(markerPath, []byte(""), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		withReadyMarker(t, markerPath)

		runner := makeIptablesFallbackRunner("", &exec.Error{Name: "iptables", Err: exec.ErrNotFound})
		err := CheckDirectEgressReady(context.Background(), runner)
		if err == nil {
			t.Fatalf("expected error when ready marker is empty")
		}
		if !strings.Contains(err.Error(), "sudo ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want mention of sudo ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("fails closed when iptables returns permission denied and marker is invalid", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "cidirect0.ready")
		if err := os.WriteFile(markerPath, []byte("cidirect0=not-ready\n"), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		withReadyMarker(t, markerPath)

		runner := makeIptablesFallbackRunner(
			"iptables: Permission denied (you must be root)",
			errors.New("exit status 4"),
		)
		err := CheckDirectEgressReady(context.Background(), runner)
		if err == nil {
			t.Fatalf("expected error when ready marker has invalid content")
		}
		if !strings.Contains(err.Error(), "sudo ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want mention of sudo ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("fails closed when marker is missing timestamp", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "cidirect0.ready")
		if err := os.WriteFile(markerPath, []byte("cidirect0=ready\n"), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		withReadyMarker(t, markerPath)

		runner := makeIptablesFallbackRunner("", &exec.Error{Name: "iptables", Err: exec.ErrNotFound})
		err := CheckDirectEgressReady(context.Background(), runner)
		if err == nil {
			t.Fatalf("expected error when ready marker lacks timestamp")
		}
		if !strings.Contains(err.Error(), "sudo ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want mention of sudo ci-gate setup --install-firewall", err.Error())
		}
	})

	t.Run("fails closed when marker timestamp is stale", func(t *testing.T) {
		markerPath := filepath.Join(t.TempDir(), "cidirect0.ready")
		stale := fmt.Sprintf("cidirect0=ready\ntimestamp=%d\n", time.Now().Add(-5*time.Minute).Unix())
		if err := os.WriteFile(markerPath, []byte(stale), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		withReadyMarker(t, markerPath)

		runner := makeIptablesFallbackRunner("", &exec.Error{Name: "iptables", Err: exec.ErrNotFound})
		err := CheckDirectEgressReady(context.Background(), runner)
		if err == nil {
			t.Fatalf("expected error when ready marker timestamp is stale")
		}
		if !strings.Contains(err.Error(), "stale") || !strings.Contains(err.Error(), "sudo ci-gate setup --install-firewall") {
			t.Fatalf("error = %q, want mention of stale and sudo ci-gate setup --install-firewall", err.Error())
		}
	})
}

func TestDaemonRunOnceDirectEgressGating(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("direct repo fails closed without spawning when checker fails", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.RepoEgressModes = map[string]config.EgressMode{
			"org/app": config.EgressModeDirect,
		}
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 50, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[50] = []forge.WorkflowJob{{
			ID: 501, RunID: 50, Repo: "org/app", Name: "e2e", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}
		dk := &fakeDocker{}
		planner := scheduler.NewPlanner(scheduler.WithIDGenerator(func() string { return "d1e2f3a4" }))
		checkerCalls := 0
		var logs []string

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPlanner(planner),
			WithLogger(func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}),
			WithDirectEgressChecker(func(context.Context) error {
				checkerCalls++
				return errors.New("cidirect0 firewall rules missing; run ci-gate setup --install-firewall")
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if checkerCalls != 1 {
			t.Fatalf("direct checker calls = %d, want 1", checkerCalls)
		}
		if len(dk.runCalls) != 0 {
			t.Fatalf("expected 0 RunPod calls on failed direct check, got %d", len(dk.runCalls))
		}
		if _, exists := planner.State.Issued[501]; exists {
			t.Fatalf("expected Issued[501] to be cleared when direct check fails")
		}
		joinedLogs := strings.Join(logs, "\n")
		if !strings.Contains(joinedLogs, "cidirect0") || !strings.Contains(joinedLogs, "ci-gate setup --install-firewall") {
			t.Fatalf("expected actionable direct-egress error in logs, got %v", logs)
		}
	})

	t.Run("direct repo spawns on cidirect0 with empty EgressProxy when checker passes", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.RepoEgressModes = map[string]config.EgressMode{
			"org/app": config.EgressModeDirect,
		}
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 51, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[51] = []forge.WorkflowJob{{
			ID: 502, RunID: 51, Repo: "org/app", Name: "e2e", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}
		dk := &fakeDocker{}
		podNet := &fakePodNetwork{}
		checkerCalls := 0

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithPodNetwork(podNet),
			WithDirectEgressChecker(func(context.Context) error {
				checkerCalls++
				return nil
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if checkerCalls != 1 {
			t.Fatalf("direct checker calls = %d, want 1", checkerCalls)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
		}
		spec := dk.runCalls[0]
		if spec.EgressMode != config.EgressModeDirect {
			t.Fatalf("RunPodSpec.EgressMode = %q, want direct", spec.EgressMode)
		}
		if spec.Network != "cidirect0" {
			t.Fatalf("RunPodSpec.Network = %q, want cidirect0", spec.Network)
		}
		if spec.EgressProxy != "" {
			t.Fatalf("RunPodSpec.EgressProxy = %q, want empty in direct mode", spec.EgressProxy)
		}
		if len(podNet.allocateCalls) != 0 {
			t.Fatalf("direct mode should not allocate allowlist per-pod network, got %v", podNet.allocateCalls)
		}
	})

	t.Run("allowlist repo spawns with EgressMode=allowlist without calling direct checker", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.EgressMode = config.EgressModeAllowlist
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{{ID: 52, Name: "CI", HeadBranch: "main", Status: "queued", CreatedAt: t0}}
		fg.jobs[52] = []forge.WorkflowJob{{
			ID: 503, RunID: 52, Repo: "org/app", Name: "unit", Status: "queued",
			Labels: []string{"self-hosted", "Linux", "little"}, CreatedAt: t0,
		}}
		dk := &fakeDocker{}
		checkerCalls := 0

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return t0 }),
			WithDirectEgressChecker(func(context.Context) error {
				checkerCalls++
				return errors.New("direct checker must not run for allowlist repo")
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("RunOnce() error = %v", err)
		}
		if checkerCalls != 0 {
			t.Fatalf("direct checker calls = %d, want 0 for allowlist repo", checkerCalls)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("expected 1 RunPod call, got %d", len(dk.runCalls))
		}
		if dk.runCalls[0].EgressMode != config.EgressModeAllowlist {
			t.Fatalf("RunPodSpec.EgressMode = %q, want allowlist", dk.runCalls[0].EgressMode)
		}
	})
}
