package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/vm"
)

func newVMTestSysInfo(t *testing.T, cfg config.Config) *SysInfoReader {
	t.Helper()
	dir := t.TempDir()
	memFile := filepath.Join(dir, "meminfo")
	loadFile := filepath.Join(dir, "loadavg")
	if err := os.WriteFile(memFile, []byte("MemAvailable:   33554432 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loadFile, []byte("0.50 0.50 0.50 1/100 123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewSysInfoReader(cfg, nil)
	r.MemInfoPath = memFile
	r.LoadAvgPath = loadFile
	return r
}

type fakeVMDriver struct {
	mu           sync.Mutex
	instances    []vm.Instance
	started      []vm.Spec
	stopped      []string
	deleted      []string
	cleanupCalls int
}

func (f *fakeVMDriver) CreateAndStart(_ context.Context, spec vm.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, spec)
	f.instances = append(f.instances, vm.Instance{
		Name:    spec.Name,
		Running: true,
		Managed: false,
	})
	return nil
}

func (f *fakeVMDriver) Stop(_ context.Context, name string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, name)
	for i := range f.instances {
		if f.instances[i].Name == name {
			f.instances[i].Running = false
		}
	}
	return nil
}

func (f *fakeVMDriver) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, name)
	kept := f.instances[:0]
	for _, inst := range f.instances {
		if inst.Name != name {
			kept = append(kept, inst)
		}
	}
	f.instances = kept
	return nil
}

func (f *fakeVMDriver) List(_ context.Context) ([]vm.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]vm.Instance, len(f.instances))
	copy(out, f.instances)
	return out, nil
}

func (f *fakeVMDriver) CleanupExited(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanupCalls++
	return nil
}

type forbiddenPodNet struct {
	mu    sync.Mutex
	calls []string
}

func (p *forbiddenPodNet) Reconcile(context.Context) error {
	p.mu.Lock()
	p.calls = append(p.calls, "reconcile")
	p.mu.Unlock()
	return errors.New("podNet.Reconcile must not be called for VM profiles")
}

func (p *forbiddenPodNet) Allocate(context.Context, string) (PodNetworkAllocation, error) {
	p.mu.Lock()
	p.calls = append(p.calls, "allocate")
	p.mu.Unlock()
	return PodNetworkAllocation{}, errors.New("podNet.Allocate must not be called for VM profiles")
}

func (p *forbiddenPodNet) Release(context.Context, string) error {
	p.mu.Lock()
	p.calls = append(p.calls, "release")
	p.mu.Unlock()
	return errors.New("podNet.Release must not be called for VM profiles")
}

func (p *forbiddenPodNet) SweepOrphans(context.Context, map[string]bool) error {
	p.mu.Lock()
	p.calls = append(p.calls, "sweep")
	p.mu.Unlock()
	return errors.New("podNet.SweepOrphans must not be called for VM profiles")
}

func TestVMPodClientSpecMergeAndListMapping(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	drv := &fakeVMDriver{
		instances: []vm.Instance{
			{Name: "external-running", Running: true, Managed: false},
			{Name: "managed-stopped", Running: false, Managed: false},
		},
	}
	mgr, err := vm.NewManager(config.RuntimeQEMU, drv, workDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	headlessFalse := false
	vmCfg := config.VMConfig{
		BaseImage:  "/images/win11.qcow2",
		WorkDir:    workDir,
		Binary:     "/usr/local/bin/qemu-custom",
		SwitchName: "br-win",
		Headless:   &headlessFalse,
		SSHUser:    "runner",
		SSHKeyPath: "/keys/id_ed25519",
	}
	client := NewVMPodClient(mgr, vmCfg)

	// Nil manager fails closed cleanly.
	nilClient := NewVMPodClient(nil, vmCfg)
	if _, err := nilClient.ListPods(ctx); err == nil {
		t.Fatal("expected error from nil-manager ListPods")
	}
	if err := nilClient.RunPod(ctx, RunPodSpec{}); err == nil {
		t.Fatal("expected error from nil-manager RunPod")
	}

	spec := RunPodSpec{
		Name:        "pod-win-1",
		Repo:        "org/app",
		JobID:       42,
		RunnerID:    "runner-42",
		SlotClass:   config.SlotBig,
		JobClass:    config.SlotLittle,
		CPUs:        4,
		MemoryMiB:   8192,
		JITConfig:   "jit-secret",
		EgressMode:  config.EgressModeAllowlist,
		EgressProxy: "http://127.0.0.1:3128",
	}
	if err := client.RunPod(ctx, spec); err != nil {
		t.Fatalf("RunPod: %v", err)
	}

	drv.mu.Lock()
	if len(drv.started) != 1 {
		drv.mu.Unlock()
		t.Fatalf("started count = %d, want 1", len(drv.started))
	}
	gotSpec := drv.started[0]
	drv.mu.Unlock()

	if gotSpec.BaseImage != vmCfg.BaseImage || gotSpec.WorkDir != vmCfg.WorkDir ||
		gotSpec.Binary != vmCfg.Binary || gotSpec.SwitchName != vmCfg.SwitchName ||
		gotSpec.SSHUser != vmCfg.SSHUser || gotSpec.SSHKeyPath != vmCfg.SSHKeyPath ||
		gotSpec.Headless != false {
		t.Fatalf("merged vmCfg fields mismatch: %+v", gotSpec)
	}
	if gotSpec.Name != spec.Name || gotSpec.Repo != spec.Repo || gotSpec.JobID != spec.JobID ||
		gotSpec.RunnerID != spec.RunnerID || gotSpec.SlotClass != spec.SlotClass ||
		gotSpec.JobClass != spec.JobClass || gotSpec.CPUs != spec.CPUs ||
		gotSpec.MemoryMiB != spec.MemoryMiB || gotSpec.JITConfig != spec.JITConfig ||
		gotSpec.EgressMode != spec.EgressMode || gotSpec.EgressProxy != spec.EgressProxy {
		t.Fatalf("merged RunPodSpec fields mismatch: %+v", gotSpec)
	}

	// Default Headless when nil must be true.
	clientDefaultHeadless := NewVMPodClient(mgr, config.VMConfig{BaseImage: "/images/win11.qcow2", WorkDir: workDir})
	spec2 := spec
	spec2.Name = "pod-win-2"
	spec2.JobID = 43
	spec2.RunnerID = "runner-43"
	if err := clientDefaultHeadless.RunPod(ctx, spec2); err != nil {
		t.Fatalf("RunPod default headless: %v", err)
	}
	drv.mu.Lock()
	if !drv.started[1].Headless {
		drv.mu.Unlock()
		t.Fatal("expected Headless=true when vmCfg.Headless is nil")
	}
	drv.mu.Unlock()

	// Create a state file for managed-stopped so Manager marks it Managed=true,
	// confirming ListPods still excludes stopped VMs and unmanaged external VMs.
	if err := os.WriteFile(filepath.Join(workDir, "state", "managed-stopped.json"), []byte(`{"Name":"managed-stopped","Repo":"org/app","SlotClass":"big"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	pods, err := client.ListPods(ctx)
	if err != nil {
		t.Fatalf("ListPods: %v", err)
	}
	if len(pods) != 2 {
		t.Fatalf("ListPods len = %d, want 2 (running managed VMs only): %+v", len(pods), pods)
	}
	if pods[0].Name != "pod-win-1" || pods[0].RunnerName != "runner-42" || pods[0].JobID != 42 ||
		pods[0].SlotClass != config.SlotBig || pods[0].JobClass != config.SlotLittle || pods[0].Repo != "org/app" {
		t.Fatalf("unexpected mapped PodState[0]: %+v", pods[0])
	}

	if err := client.CleanupExitedPods(ctx); err != nil {
		t.Fatalf("CleanupExitedPods: %v", err)
	}
	if err := client.StopPod(ctx, "pod-win-1"); err != nil {
		t.Fatalf("StopPod: %v", err)
	}
	if err := client.ForceRemovePod(ctx, "pod-win-2"); err != nil {
		t.Fatalf("ForceRemovePod: %v", err)
	}
}

func TestDaemonVMProfileSkipsDockerChecksAndNetworks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		cfgProfile config.RuntimeProfile
		optProfile config.RuntimeProfile
		jobLabels  []string
	}{
		{
			name:       "tart_from_config",
			cfgProfile: config.RuntimeTart,
			jobLabels:  []string{"self-hosted", "macOS"},
		},
		{
			name:       "hyperv_via_WithRuntimeProfile",
			cfgProfile: config.RuntimeHyperV,
			optProfile: config.RuntimeHyperV,
			jobLabels:  []string{"self-hosted", "Windows"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := daemonTestConfig(t)
			cfg.RuntimeProfile = tc.cfgProfile
			cfg.EgressMode = config.EgressModeDirect
			cfg.VM.BaseImage = "ghcr.io/cirruslabs/macos-sequoia-base:latest"
			cfg.VM.WorkDir = t.TempDir()

			drv := &fakeVMDriver{}
			mgr, err := vm.NewManager(tc.cfgProfile, drv, cfg.VM.WorkDir)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			vmClient := NewVMPodClient(mgr, cfg.VM)

			ff := newFakeForge()
			ff.runs["org/app"] = []forge.WorkflowRun{{ID: 10, Name: "CI", HeadBranch: "main"}}
			ff.jobs[10] = []forge.WorkflowJob{{
				ID:        101,
				RunID:     10,
				Repo:      "org/app",
				Status:    "queued",
				Labels:    tc.jobLabels,
				CreatedAt: now.Add(-time.Minute),
			}}
			tokens := fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}}

			directCalled := false
			podNet := &forbiddenPodNet{}

			opts := []Option{
				WithClock(func() time.Time { return now }),
				WithSysInfoReader(newVMTestSysInfo(t, cfg)),
				WithDirectEgressChecker(func(context.Context) error {
					directCalled = true
					return errors.New("directEgressCheck must not be called for VM profiles")
				}),
				WithPodNetwork(podNet),
			}

			d, err := NewDaemon(cfg, ff, vmClient, tokens, opts...)
			if err != nil {
				t.Fatalf("NewDaemon: %v", err)
			}

			if _, err := d.RunOnce(ctx); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}

			// Run() with pre-canceled context checks podNet.Reconcile is skipped.
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			_ = d.Run(canceledCtx)

			if directCalled {
				t.Fatal("directEgressCheck was called for VM profile")
			}
			podNet.mu.Lock()
			netCalls := len(podNet.calls)
			podNet.mu.Unlock()
			if netCalls != 0 {
				t.Fatalf("podNet was called for VM profile: %v", podNet.calls)
			}

			drv.mu.Lock()
			startedLen := len(drv.started)
			drv.mu.Unlock()
			if startedLen != 1 {
				t.Fatalf("started VMs = %d, want 1", startedLen)
			}

			snap := d.Snapshot()
			if len(snap.Pods) != 1 || snap.Pods[0].SlotClass != config.SlotBig {
				t.Fatalf("unexpected snapshot pods: %+v", snap.Pods)
			}
			rawJSON, err := json.Marshal(snap)
			if err != nil {
				t.Fatalf("marshal StatusSnapshot: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(rawJSON, &decoded); err != nil {
				t.Fatalf("unmarshal StatusSnapshot: %v", err)
			}
			if _, hasExtra := decoded["vm"]; hasExtra {
				t.Fatalf("StatusSnapshot must not add unrequested vm field: %s", rawJSON)
			}
		})
	}

	// Verify WithRuntimeProfile(RuntimeQEMU) skips Docker checks even when cfg.RuntimeProfile is empty.
	t.Run("WithRuntimeProfile_overrides_empty_config_profile", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.RuntimeProfile = ""
		cfg.EgressMode = config.EgressModeDirect
		ff := newFakeForge()
		ff.runs["org/app"] = []forge.WorkflowRun{{ID: 20}}
		ff.jobs[20] = []forge.WorkflowJob{{
			ID: 202, RunID: 20, Repo: "org/app", Status: "queued",
			Labels: []string{"self-hosted", "Linux"}, CreatedAt: now,
		}}
		fd := &fakeDocker{}
		podNet := &forbiddenPodNet{}
		directCalled := false
		d, err := NewDaemon(cfg, ff, fd, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithRuntimeProfile(config.RuntimeQEMU),
			WithSysInfoReader(newVMTestSysInfo(t, cfg)),
			WithDirectEgressChecker(func(context.Context) error {
				directCalled = true
				return errors.New("should not be called")
			}),
			WithPodNetwork(podNet),
		)
		if err != nil {
			t.Fatalf("NewDaemon: %v", err)
		}
		if _, err := d.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if directCalled || len(podNet.calls) != 0 {
			t.Fatalf("expected directEgressCheck and podNet skipped when WithRuntimeProfile is VM (direct=%v podNet=%v)", directCalled, podNet.calls)
		}
		if len(fd.runCalls) != 1 {
			t.Fatalf("expected 1 RunPod call, got %d", len(fd.runCalls))
		}
	})
}

func TestDaemonVMCapacityReachedSetsWaitingSlotsAndClearsIssued(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 5, 0, 0, time.UTC)

	cfg := daemonTestConfig(t)
	cfg.RuntimeProfile = config.RuntimeTart
	cfg.VM.BaseImage = "macos-base"
	cfg.VM.WorkDir = t.TempDir()

	// Two external running tart VMs occupy Apple's 2-VM cap without local state files.
	drv := &fakeVMDriver{
		instances: []vm.Instance{
			{Name: "external-1", Running: true, Managed: false},
			{Name: "external-2", Running: true, Managed: false},
		},
	}
	mgr, err := vm.NewManager(config.RuntimeTart, drv, cfg.VM.WorkDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	vmClient := NewVMPodClient(mgr, cfg.VM)

	ff := newFakeForge()
	ff.runs["org/app"] = []forge.WorkflowRun{{ID: 30}}
	ff.jobs[30] = []forge.WorkflowJob{{
		ID: 303, RunID: 30, Repo: "org/app", Status: "queued",
		Labels: []string{"self-hosted", "macOS"}, CreatedAt: now.Add(-time.Minute),
	}}

	d, err := NewDaemon(cfg, ff, vmClient, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return now }),
		WithSysInfoReader(newVMTestSysInfo(t, cfg)),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	if _, err := d.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	snap := d.Snapshot()
	if snap.Waiting == nil || *snap.Waiting != "slots" {
		t.Fatalf("Snapshot.Waiting = %v, want \"slots\"", snap.Waiting)
	}
	if _, stillIssued := d.planner.State.Issued[303]; stillIssued {
		t.Fatal("expected job 303 removed from Issued after vm.ErrCapacityReached")
	}

	// Once one external VM stops, the next tick retries and spawns job 303.
	drv.mu.Lock()
	drv.instances = drv.instances[:1]
	drv.mu.Unlock()

	if _, err := d.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce after capacity freed: %v", err)
	}
	if snap := d.Snapshot(); len(snap.Pods) != 1 || len(drv.started) != 1 {
		t.Fatalf("expected job 303 spawned once capacity freed, snap.Pods=%+v started=%d", snap.Pods, len(drv.started))
	}
}

func TestDaemonVMHotReloadDeepClonesHeadlessAndComparesVM(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	initialYAML := `
runtime_profile: qemu
vm:
  base_image: /images/win11.qcow2
  headless: true
repos:
  - org/app
poll_interval_seconds: 20
`
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg.Paths.PauseFile = filepath.Join(dir, "paused")
	cfg.Paths.MachineLimitsDir = filepath.Join(dir, "limits")

	var mu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	d, err := NewDaemon(cfg, newFakeForge(), &fakeDocker{}, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithLogger(logf),
		WithConfigReload(cfgPath),
		WithSysInfoReader(newVMTestSysInfo(t, cfg)),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	// Verify cloneConfig deep-clones Headless pointer.
	cloned := cloneConfig(cfg)
	if cloned.VM.Headless == nil || cloned.VM.Headless == cfg.VM.Headless || *cloned.VM.Headless != *cfg.VM.Headless {
		t.Fatalf("cloneConfig did not deep-clone VM.Headless")
	}
	*cloned.VM.Headless = false
	if !*cfg.VM.Headless {
		t.Fatal("mutating cloned VM.Headless mutated original config")
	}

	// Reload with identical vm.headless: true (different *bool pointer) and changed poll_interval_seconds.
	sameVMYAML := strings.Replace(initialYAML, "poll_interval_seconds: 20", "poll_interval_seconds: 15", 1)
	if err := os.WriteFile(cfgPath, []byte(sameVMYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce reload 1: %v", err)
	}
	mu.Lock()
	for _, entry := range logs {
		if strings.Contains(entry, "startup-bound") {
			mu.Unlock()
			t.Fatalf("unexpected startup-bound warning when VM config is equal: %s", entry)
		}
	}
	mu.Unlock()

	if got := d.currentConfig(); got.PollIntervalSeconds != 15 {
		t.Fatalf("PollIntervalSeconds = %d, want 15", got.PollIntervalSeconds)
	}

	// Reload changing vm.headless: false must trigger startup-bound (vm) warning and keep original VM config.
	changedVMYAML := strings.Replace(sameVMYAML, "headless: true", "headless: false", 1)
	if err := os.WriteFile(cfgPath, []byte(changedVMYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce reload 2: %v", err)
	}

	mu.Lock()
	sawStartupVM := false
	for _, entry := range logs {
		if strings.Contains(entry, "startup-bound") && strings.Contains(entry, "vm") {
			sawStartupVM = true
		}
	}
	mu.Unlock()
	if !sawStartupVM {
		t.Fatalf("expected startup-bound warning mentioning vm, got logs: %v", logs)
	}

	active := d.currentConfig()
	if !reflect.DeepEqual(active.VM, cfg.VM) || active.VM.Headless == nil || !*active.VM.Headless {
		t.Fatalf("active VM config was unexpectedly mutated on reload: got=%+v want=%+v", active.VM, cfg.VM)
	}
}

func TestDaemonTartPartialTickCapacityReachedRollback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 10, 0, 0, time.UTC)

	cfg := daemonTestConfig(t)
	cfg.RuntimeProfile = config.RuntimeTart
	cfg.VM.BaseImage = "macos-base"
	cfg.VM.WorkDir = t.TempDir()
	cfg.Slots.Big.Count = 2

	// 1 external tart VM is running (unmanaged, invisible to Planner): 1 slot remains on the host.
	drv := &fakeVMDriver{
		instances: []vm.Instance{{Name: "external-1", Running: true, Managed: false}},
	}
	mgr, err := vm.NewManager(config.RuntimeTart, drv, cfg.VM.WorkDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	vmClient := NewVMPodClient(mgr, cfg.VM)

	ff := newFakeForge()
	ff.runs["org/app"] = []forge.WorkflowRun{{ID: 40, Name: "CI", HeadBranch: "main"}}
	ff.jobs[40] = []forge.WorkflowJob{
		{ID: 401, RunID: 40, Repo: "org/app", Name: "first", Status: "queued", Labels: []string{"self-hosted", "macOS"}, CreatedAt: now.Add(-2 * time.Minute)},
		{ID: 402, RunID: 40, Repo: "org/app", Name: "second", Status: "queued", Labels: []string{"self-hosted", "macOS"}, CreatedAt: now.Add(-time.Minute)},
	}

	d, err := NewDaemon(cfg, ff, vmClient, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
		WithClock(func() time.Time { return now }),
		WithSysInfoReader(newVMTestSysInfo(t, cfg)),
	)
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	if _, err := d.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	snap := d.Snapshot()
	if len(snap.Pods) != 1 {
		t.Fatalf("snap.Pods len = %d, want 1 (%+v)", len(snap.Pods), snap.Pods)
	}
	if len(snap.Queue) != 1 || snap.Queue[0].JobID != 402 {
		t.Fatalf("snap.Queue = %+v, want remaining job 402", snap.Queue)
	}
	if snap.Waiting == nil || *snap.Waiting != "slots" {
		t.Fatalf("snap.Waiting = %v, want \"slots\"", snap.Waiting)
	}
	if _, ok := d.planner.State.Issued[401]; !ok {
		t.Fatal("expected job 401 to remain in Issued")
	}
	if _, ok := d.planner.State.Issued[402]; ok {
		t.Fatal("expected job 402 rolled back from Issued after ErrCapacityReached")
	}
}
