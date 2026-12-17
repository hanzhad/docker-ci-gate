package vm

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

type fakeProc struct {
	pid    int
	done   chan error
	killed atomic.Bool
}

func newFakeProc(pid int) *fakeProc {
	return &fakeProc{pid: pid, done: make(chan error, 1)}
}
func (p *fakeProc) PID() int           { return p.pid }
func (p *fakeProc) Done() <-chan error { return p.done }
func (p *fakeProc) Kill() error        { p.killed.Store(true); return nil }

type stubDriver struct {
	mu           sync.Mutex
	instances    []Instance
	startErr     error
	startHook    func(ctx context.Context, spec Spec) error
	stopCalls    []string
	deleteCalls  []string
	stopCtxAlive bool
	delCtxAlive  bool
	activeNow    int
	maxActive    int
}

func (d *stubDriver) CreateAndStart(ctx context.Context, spec Spec) error {
	d.mu.Lock()
	d.activeNow++
	if d.activeNow > d.maxActive {
		d.maxActive = d.activeNow
	}
	hook := d.startHook
	serr := d.startErr
	d.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, spec); err != nil {
			d.mu.Lock()
			d.activeNow--
			d.mu.Unlock()
			return err
		}
	}
	d.mu.Lock()
	if serr == nil {
		d.instances = append(d.instances, Instance{Name: spec.Name, Running: true, Managed: true})
	}
	d.activeNow--
	d.mu.Unlock()
	return serr
}

func (d *stubDriver) Stop(ctx context.Context, name string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopCalls = append(d.stopCalls, name)
	d.stopCtxAlive = ctx.Err() == nil
	for i := range d.instances {
		if d.instances[i].Name == name {
			d.instances[i].Running = false
		}
	}
	return nil
}

func (d *stubDriver) Delete(ctx context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleteCalls = append(d.deleteCalls, name)
	d.delCtxAlive = ctx.Err() == nil
	d.instances = slices.DeleteFunc(d.instances, func(inst Instance) bool { return inst.Name == name })
	return nil
}

func (d *stubDriver) List(context.Context) ([]Instance, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.instances), nil
}

func (d *stubDriver) CleanupExited(context.Context) error { return nil }

func validSpec(name string) Spec {
	return Spec{
		Name:        name,
		Repo:        "hanzhad/self-hosted-ci-runners",
		RunnerID:    "runner-" + name,
		JITConfig:   "super-secret-jit-token-value",
		BaseImage:   "ghcr.io/cirruslabs/macos-sequoia-base:latest",
		JobID:       101,
		SlotClass:   config.SlotBig,
		CPUs:        4,
		MemoryMiB:   8192,
		EgressMode:  config.EgressModeAllowlist,
		EgressProxy: "http://127.0.0.1:3128",
		Headless:    true,
	}
}

func TestManagerValidationAndSecretSafety(t *testing.T) {
	if _, err := NewManager(config.RuntimeKataDragonball, &stubDriver{}, t.TempDir()); err == nil {
		t.Fatal("expected error for non-VM profile")
	}
	if _, err := NewManager(config.RuntimeTart, nil, t.TempDir()); err == nil {
		t.Fatal("expected error for nil driver")
	}
	wd := t.TempDir()
	mgr, err := NewManager(config.RuntimeTart, &stubDriver{}, wd)
	if err != nil {
		t.Fatalf("NewManager error = %v", err)
	}
	bad := []Spec{
		validSpec(""),
		validSpec("-bad"),
		validSpec("bad/name"),
		validSpec(strings.Repeat("a", 65)),
		func() Spec { s := validSpec("ok-1"); s.Repo = ""; return s }(),
		func() Spec { s := validSpec("ok-2"); s.JITConfig = ""; return s }(),
		func() Spec { s := validSpec("ok-3"); s.BaseImage = ""; return s }(),
	}
	for i, sp := range bad {
		if err := mgr.Start(context.Background(), sp); err == nil {
			t.Fatalf("case %d: expected validation error", i)
		}
	}

	sp := validSpec("runner-vm-1")
	if err := mgr.Start(context.Background(), sp); err != nil {
		t.Fatalf("Start error = %v", err)
	}
	stFile := filepath.Join(wd, "state", sp.Name+".json")
	raw, err := os.ReadFile(stFile)
	if err != nil {
		t.Fatalf("ReadFile state error = %v", err)
	}
	if strings.Contains(string(raw), sp.JITConfig) {
		t.Fatalf("state file leaked JITConfig: %s", string(raw))
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(stFile)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("state file mode = %o, want 0600", info.Mode().Perm())
		}
	}
}

func TestManagerTartConcurrencyAndExternalReconciliation(t *testing.T) {
	t.Run("max 2 concurrent tart spawns under race", func(t *testing.T) {
		drv := &stubDriver{
			startHook: func(_ context.Context, _ Spec) error {
				time.Sleep(15 * time.Millisecond)
				return nil
			},
		}
		mgr, err := NewManager(config.RuntimeTart, drv, t.TempDir())
		if err != nil {
			t.Fatalf("NewManager error = %v", err)
		}
		var okCount, capCount atomic.Int32
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				err := mgr.Start(context.Background(), validSpec("vm-"+strconv.Itoa(idx)))
				if err == nil {
					okCount.Add(1)
				} else if errors.Is(err, ErrCapacityReached) {
					capCount.Add(1)
				} else {
					t.Errorf("unexpected Start error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		if okCount.Load() != 2 || capCount.Load() != 8 {
			t.Fatalf("ok=%d cap=%d, want ok=2 cap=8", okCount.Load(), capCount.Load())
		}
		if drv.maxActive > 2 {
			t.Fatalf("maxActive = %d, want <= 2", drv.maxActive)
		}
	})

	t.Run("startup reconciliation counts external VMs and never mutates them", func(t *testing.T) {
		drv := &stubDriver{
			instances: []Instance{
				{Name: "ext-dev-1", Running: true, Managed: false},
				{Name: "ext-dev-2", Running: true, Managed: false},
			},
		}
		mgr, err := NewManager(config.RuntimeTart, drv, t.TempDir())
		if err != nil {
			t.Fatalf("NewManager error = %v", err)
		}
		if err := mgr.Start(context.Background(), validSpec("ci-1")); !errors.Is(err, ErrCapacityReached) {
			t.Fatalf("Start err = %v, want ErrCapacityReached", err)
		}
		if err := mgr.Stop(context.Background(), "ext-dev-1"); err == nil {
			t.Fatal("expected Stop on unmanaged external VM to fail")
		}
		if err := mgr.ForceRemove(context.Background(), "ext-dev-1"); err == nil {
			t.Fatal("expected ForceRemove on unmanaged external VM to fail")
		}
		if len(drv.stopCalls) != 0 || len(drv.deleteCalls) != 0 {
			t.Fatalf("external VM mutated: stop=%v delete=%v", drv.stopCalls, drv.deleteCalls)
		}

		// Stop one external VM -> 1 slot opens.
		drv.mu.Lock()
		drv.instances[1].Running = false
		drv.mu.Unlock()
		if err := mgr.Start(context.Background(), validSpec("ci-1")); err != nil {
			t.Fatalf("Start after external VM stopped error = %v", err)
		}
		if err := mgr.Start(context.Background(), validSpec("ci-2")); !errors.Is(err, ErrCapacityReached) {
			t.Fatalf("second Start err = %v, want ErrCapacityReached (1 ext + 1 managed)", err)
		}
	})
}

func TestManagerCleanupOnFailureCancelAndExited(t *testing.T) {
	t.Run("cleanup on Start error and ctx cancellation", func(t *testing.T) {
		wd := t.TempDir()
		drv := &stubDriver{startErr: errors.New("boot failed")}
		mgr, _ := NewManager(config.RuntimeTart, drv, wd)
		if err := mgr.Start(context.Background(), validSpec("fail-vm")); err == nil {
			t.Fatal("expected Start error")
		}
		if !slices.Equal(drv.stopCalls, []string{"fail-vm"}) || !slices.Equal(drv.deleteCalls, []string{"fail-vm"}) {
			t.Fatalf("cleanup calls stop=%v delete=%v", drv.stopCalls, drv.deleteCalls)
		}
		if _, err := os.Stat(filepath.Join(wd, "state", "fail-vm.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("expected state file removed on failure")
		}

		// Cancelled context during Start must still run cleanup with fresh bounded context.
		drv2 := &stubDriver{}
		mgr2, _ := NewManager(config.RuntimeTart, drv2, wd)
		ctx, cancel := context.WithCancel(context.Background())
		drv2.startHook = func(context.Context, Spec) error {
			cancel()
			return nil
		}
		if err := mgr2.Start(ctx, validSpec("cancel-vm")); !errors.Is(err, context.Canceled) {
			t.Fatalf("Start err = %v, want context.Canceled", err)
		}
		if !drv2.stopCtxAlive || !drv2.delCtxAlive {
			t.Fatalf("expected non-cancelled cleanup ctx, got stop=%v del=%v", drv2.stopCtxAlive, drv2.delCtxAlive)
		}
		// Slot released so 2 VMs can still run.
		drv2.startHook = nil
		if err := mgr2.Start(context.Background(), validSpec("ok-1")); err != nil {
			t.Fatalf("slot not released after cancel: %v", err)
		}
	})

	t.Run("CleanupExited deletes tracked stopped VMs and orphan dirs only", func(t *testing.T) {
		wd := t.TempDir()
		drv := &stubDriver{}
		mgr, _ := NewManager(config.RuntimeTart, drv, wd)
		if err := mgr.Start(context.Background(), validSpec("run-vm")); err != nil {
			t.Fatal(err)
		}
		if err := mgr.Start(context.Background(), validSpec("done-vm")); err != nil {
			t.Fatal(err)
		}
		drv.mu.Lock()
		drv.instances = append(drv.instances, Instance{Name: "ext-stopped", Running: false, Managed: false})
		for i := range drv.instances {
			if drv.instances[i].Name == "done-vm" {
				drv.instances[i].Running = false
			}
		}
		drv.mu.Unlock()
		orphan := filepath.Join(wd, "orphan-dir")
		_ = os.MkdirAll(orphan, 0o700)

		if err := mgr.CleanupExited(context.Background()); err != nil {
			t.Fatalf("CleanupExited error = %v", err)
		}
		if !slices.Equal(drv.deleteCalls, []string{"done-vm"}) {
			t.Fatalf("deleteCalls = %v, want [done-vm]", drv.deleteCalls)
		}
		if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("expected orphan dir removed")
		}
		// run-vm remains managed and running.
		insts, err := mgr.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var foundRun bool
		for _, inst := range insts {
			if inst.Name == "run-vm" && inst.Managed && inst.Running && inst.Repo == "hanzhad/self-hosted-ci-runners" {
				foundRun = true
			}
		}
		if !foundRun {
			t.Fatalf("expected run-vm managed in List, got %+v", insts)
		}
	})
}

func TestTartDriver(t *testing.T) {
	var cmds [][]string
	var stdinScript string
	var execArgs []string
	proc := newFakeProc(4242)

	drv := NewTartDriver(
		func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if len(args) >= 2 && args[0] == "list" {
				return []byte(`[{"Name":"ci-1","State":"running"},{"Name":"ext","State":"stopped"}]`), nil
			}
			return nil, nil
		},
		func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
			stdinScript = string(stdin)
			execArgs = append([]string{name}, args...)
			return nil, nil
		},
		func(_ context.Context, name string, args ...string) (Process, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return proc, nil
		},
	)

	sp := validSpec("ci-1")
	if err := drv.CreateAndStart(context.Background(), sp); err != nil {
		t.Fatalf("CreateAndStart error = %v", err)
	}
	for _, c := range cmds {
		joined := strings.Join(c, " ")
		if strings.Contains(joined, "--dir") {
			t.Fatalf("tart must never mount host --dir: %s", joined)
		}
		if strings.Contains(joined, sp.JITConfig) {
			t.Fatalf("JITConfig leaked in argv: %s", joined)
		}
	}
	if strings.Contains(strings.Join(execArgs, " "), sp.JITConfig) {
		t.Fatalf("JITConfig leaked in exec argv: %v", execArgs)
	}
	if !strings.Contains(stdinScript, sp.JITConfig) || !strings.Contains(stdinScript, "nohup") || !strings.Contains(stdinScript, "sudo shutdown -h now") {
		t.Fatalf("unexpected stdin script: %s", stdinScript)
	}

	insts, err := drv.List(context.Background())
	if err != nil || len(insts) != 2 || !insts[0].Running || insts[1].Running {
		t.Fatalf("List = %+v, err=%v", insts, err)
	}
	if err := drv.Stop(context.Background(), "ci-1", true); err != nil || !proc.killed.Load() {
		t.Fatalf("Stop force error=%v killed=%v", err, proc.killed.Load())
	}

	// Early exit during tart ip --wait 30 fails fast.
	earlyProc := newFakeProc(99)
	drvEarly := NewTartDriver(
		func(ctx context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "ip" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, nil
		},
		nil,
		func(context.Context, string, ...string) (Process, error) {
			earlyProc.done <- errors.New("crash")
			return earlyProc, nil
		},
	)
	if err := drvEarly.CreateAndStart(context.Background(), sp); err == nil || !strings.Contains(err.Error(), "exited early") {
		t.Fatalf("expected early exit error, got %v", err)
	}

	// Idempotent Delete ignores not found.
	drvDel := NewTartDriver(func(context.Context, string, ...string) ([]byte, error) {
		return []byte("vm does not exist"), errors.New("exit 1")
	}, nil, nil)
	if err := drvDel.Delete(context.Background(), "gone"); err != nil {
		t.Fatalf("expected idempotent Delete, got %v", err)
	}
}

func TestQEMUDriver(t *testing.T) {
	wd := t.TempDir()
	sd := filepath.Join(t.TempDir(), "s")
	var cmds [][]string
	var gxSock, gxPath string
	var gxArgs []string
	var gxStdin []byte

	drv := NewQEMUDriver(
		func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return nil, nil
		},
		func(_ context.Context, sock, path string, args []string, stdin []byte) error {
			gxSock, gxPath, gxArgs, gxStdin = sock, path, args, stdin
			return nil
		},
		wd, sd,
	)

	longName := strings.Repeat("w", 64)
	qmp, qga, err := drv.socks(longName)
	if err != nil {
		t.Fatalf("socks error = %v", err)
	}
	if len(qmp) > 104 || len(qga) > 104 {
		t.Fatalf("socket path > 104 bytes: qmp=%d qga=%d", len(qmp), len(qga))
	}

	sp := validSpec("win-vm-1")
	sp.BaseImage = "/images/win2025.qcow2"
	sp.WorkDir = wd
	if err := drv.CreateAndStart(context.Background(), sp); err != nil {
		t.Fatalf("CreateAndStart error = %v", err)
	}
	if len(cmds) != 2 || cmds[0][0] != "qemu-img" {
		t.Fatalf("unexpected cmds: %+v", cmds)
	}
	qemuLine := strings.Join(cmds[1], " ")
	if strings.Contains(qemuLine, "-virtfs") || strings.Contains(qemuLine, sp.JITConfig) {
		t.Fatalf("forbidden flag or secret in qemu argv: %s", qemuLine)
	}
	if !strings.Contains(qemuLine, "-netdev user,id=net0,restrict=on,guestfwd=tcp:10.0.2.250:3128-tcp:127.0.0.1:3128") {
		t.Fatalf("missing allowlist restricted netdev: %s", qemuLine)
	}
	if gxSock != qga && !strings.HasSuffix(gxSock, "-qga.sock") {
		t.Fatalf("unexpected gxSock = %s", gxSock)
	}
	if gxPath != "powershell.exe" || strings.Contains(strings.Join(gxArgs, " "), sp.JITConfig) {
		t.Fatalf("unexpected gxPath=%s args=%v", gxPath, gxArgs)
	}
	if !strings.Contains(string(gxStdin), sp.JITConfig) || !strings.Contains(string(gxStdin), "shutdown /s /t 0") {
		t.Fatalf("missing JITConfig or shutdown in QGA stdin: %s", string(gxStdin))
	}

	// Direct mode uses bridge when SwitchName set.
	cmds = nil
	spDirect := validSpec("win-direct")
	spDirect.EgressMode = config.EgressModeDirect
	spDirect.SwitchName = "br-ci"
	spDirect.WorkDir = wd
	if err := drv.CreateAndStart(context.Background(), spDirect); err != nil {
		t.Fatalf("CreateAndStart direct error = %v", err)
	}
	if !strings.Contains(strings.Join(cmds[1], " "), "-netdev bridge,id=net0,br=br-ci") {
		t.Fatalf("missing direct bridge netdev: %v", cmds[1])
	}

	// List detects live process PID.
	_ = os.WriteFile(filepath.Join(wd, "win-vm-1", "qemu.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	_ = os.WriteFile(filepath.Join(wd, "win-direct", "qemu.pid"), []byte("99999999"), 0o600)
	insts, err := drv.List(context.Background())
	if err != nil || len(insts) != 2 {
		t.Fatalf("List = %+v, err=%v", insts, err)
	}
	for _, inst := range insts {
		if inst.Name == "win-vm-1" && !inst.Running {
			t.Fatal("expected current PID to be alive")
		}
		if inst.Name == "win-direct" && inst.Running {
			t.Fatal("expected dead PID to be not running")
		}
	}

	// Idempotent Delete removes VM dir.
	if err := drv.Delete(context.Background(), "win-vm-1"); err != nil {
		t.Fatalf("Delete error = %v", err)
	}
	if err := drv.Delete(context.Background(), "win-vm-1"); err != nil {
		t.Fatalf("second Delete error = %v", err)
	}

	// Real Unix socket test for defaultQEMUGuestExec on non-Windows.
	if runtime.GOOS != "windows" {
		sock := filepath.Join("/tmp", "test-qga-"+strconv.Itoa(os.Getpid())+".sock")
		_ = os.Remove(sock)
		ln, lerr := net.Listen("unix", sock)
		if lerr != nil {
			t.Fatalf("listen unix error = %v", lerr)
		}
		defer func() { _ = ln.Close(); _ = os.Remove(sock) }()
		var gotReq map[string]any
		done := make(chan struct{})
		go func() {
			defer close(done)
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			_ = json.Unmarshal(line, &gotReq)
			_, _ = c.Write([]byte(`{"return":{"pid":123}}` + "\n"))
		}()
		if err := defaultQEMUGuestExec(context.Background(), sock, "powershell.exe", []string{"-Command", "-"}, []byte("jit-payload")); err != nil {
			t.Fatalf("defaultQEMUGuestExec error = %v", err)
		}
		<-done
		argsMap := gotReq["arguments"].(map[string]any)
		decoded, _ := base64.StdEncoding.DecodeString(argsMap["input-data"].(string))
		if string(decoded) != "jit-payload" {
			t.Fatalf("decoded QGA input-data = %q, want jit-payload", string(decoded))
		}
	}
}

func TestHyperVDriver(t *testing.T) {
	wd := t.TempDir()
	var calls [][]string
	var stdins []string

	drv := NewHyperVDriver(func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		stdins = append(stdins, string(stdin))
		if strings.Contains(string(stdin), "Get-VM|Select-Object") {
			if len(calls) == 2 {
				return []byte(`{"Name":"hv-one","State":2}`), nil
			}
			return []byte(`[{"Name":"hv-one","State":"Running"},{"Name":"hv-two","State":"Off"}]`), nil
		}
		return nil, nil
	}, wd, "")

	sp := validSpec("hv-one")
	sp.SwitchName = "Default Switch"
	sp.WorkDir = wd
	if err := drv.CreateAndStart(context.Background(), sp); err != nil {
		t.Fatalf("CreateAndStart error = %v", err)
	}
	if calls[0][0] != "powershell.exe" || !slices.Equal(calls[0][1:], []string{"-NoProfile", "-NonInteractive", "-Command", "-"}) {
		t.Fatalf("unexpected powershell argv: %v", calls[0])
	}
	if strings.Contains(strings.Join(calls[0], " "), sp.JITConfig) || strings.Contains(strings.Join(calls[0], " "), "Default Switch") {
		t.Fatalf("params leaked into argv: %v", calls[0])
	}
	ps := stdins[0]
	for _, want := range []string{"Default Switch", sp.JITConfig, "New-VHD", "-Differencing", "New-VM", "Generation=2", "Set-VMProcessor", "Guest Service Interface", "Start-VM", "Invoke-Command", "Stop-Computer -Force"} {
		if !strings.Contains(ps, want) {
			t.Fatalf("Hyper-V stdin missing %q in:\n%s", want, ps)
		}
	}

	// Single-object Get-VM JSON.
	insts, err := drv.List(context.Background())
	if err != nil || len(insts) != 1 || insts[0].Name != "hv-one" || !insts[0].Running {
		t.Fatalf("single List = %+v, err=%v", insts, err)
	}
	// Array Get-VM JSON.
	insts, err = drv.List(context.Background())
	if err != nil || len(insts) != 2 || !insts[0].Running || insts[1].Running {
		t.Fatalf("array List = %+v, err=%v", insts, err)
	}

	if err := drv.Stop(context.Background(), "hv-one", true); err != nil {
		t.Fatalf("Stop error = %v", err)
	}
	if !strings.Contains(stdins[len(stdins)-1], "-TurnOff") {
		t.Fatalf("expected -TurnOff on force stop: %s", stdins[len(stdins)-1])
	}
	if err := drv.Delete(context.Background(), "hv-one"); err != nil {
		t.Fatalf("Delete error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(wd, "hv-one")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected Hyper-V dir removed on Delete")
	}
}

func TestTartStressConcurrencyExternalAndCancel(t *testing.T) {
	wd := t.TempDir()
	var active atomic.Int32
	var maxObserved atomic.Int32
	var seq atomic.Int64

	drv := &stubDriver{
		instances: []Instance{{Name: "ext-1", Running: true, Managed: false}},
		startHook: func(ctx context.Context, spec Spec) error {
			n := active.Add(1)
			for {
				cur := maxObserved.Load()
				if n <= cur || maxObserved.CompareAndSwap(cur, n) {
					break
				}
			}
			defer active.Add(-1)
			time.Sleep(5 * time.Millisecond)
			if strings.Contains(spec.Name, "fail") {
				return errors.New("simulated boot failure")
			}
			return ctx.Err()
		},
	}
	mgr, err := NewManager(config.RuntimeTart, drv, wd)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := seq.Add(1)
			name := "vm-stress-" + strconv.FormatInt(id, 10)
			ctx := context.Background()
			if idx%5 == 0 {
				name = "vm-fail-" + strconv.FormatInt(id, 10)
			} else if idx%7 == 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := mgr.Start(ctx, validSpec(name))
			if err != nil && !errors.Is(err, ErrCapacityReached) && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "simulated boot failure") {
				t.Errorf("unexpected Start error for %s: %v", name, err)
			}
		}(i)
	}
	wg.Wait()

	if maxObserved.Load() > 1 {
		// With 1 external running VM, at most 1 managed VM may start concurrently.
		t.Fatalf("maxObserved concurrent managed starts = %d, want <= 1", maxObserved.Load())
	}
	insts, err := mgr.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	runningCount := 0
	for _, inst := range insts {
		if inst.Running {
			runningCount++
		}
	}
	if runningCount > 2 {
		t.Fatalf("total running VMs = %d, want <= 2: %+v", runningCount, insts)
	}
}

func TestQEMUDeepWorkDirAnd64CharRunnerNameSocketLimit(t *testing.T) {
	deepWorkDir := filepath.Join(t.TempDir(), strings.Repeat("nested-dir-", 14)+"end")
	if len(deepWorkDir) < 160 {
		t.Fatalf("expected deepWorkDir >= 160 bytes, got %d", len(deepWorkDir))
	}
	shortSockDir := filepath.Join(os.TempDir(), "ci-vm-test")
	defer os.RemoveAll(shortSockDir)

	var cmds [][]string
	drv := NewQEMUDriver(
		func(_ context.Context, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			return nil, nil
		},
		func(_ context.Context, _ string, _ string, _ []string, _ []byte) error { return nil },
		deepWorkDir, shortSockDir,
	)

	maxName := strings.Repeat("r", 64)
	sp := validSpec(maxName)
	sp.BaseImage = "/images/win.qcow2"
	sp.WorkDir = deepWorkDir
	if err := drv.CreateAndStart(context.Background(), sp); err != nil {
		t.Fatalf("CreateAndStart with 64-char name and deep work_dir failed: %v", err)
	}
	qmp, qga, err := drv.socks(maxName)
	if err != nil || len(qmp) > 104 || len(qga) > 104 {
		t.Fatalf("socks(%q) = (%q, %q, %v), want <= 104 bytes", maxName, qmp, qga, err)
	}
	if err := drv.Delete(context.Background(), maxName); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Over-limit socketDir fails closed before invoking qemu-img or qemu-system and Manager cleans vmDir.
	longSockDir := filepath.Join(t.TempDir(), strings.Repeat("sockdir-", 13))
	drvTooLong := NewQEMUDriver(
		func(_ context.Context, name string, args ...string) ([]byte, error) {
			t.Fatalf("command %s %v must not run when socket path > 104 bytes", name, args)
			return nil, nil
		},
		nil,
		deepWorkDir, longSockDir,
	)
	mgr, err := NewManager(config.RuntimeQEMU, drvTooLong, deepWorkDir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Start(context.Background(), sp); err == nil || !strings.Contains(err.Error(), "104") {
		t.Fatalf("expected >104 byte socket path error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(deepWorkDir, maxName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected vm dir cleaned up after socket limit failure, stat err = %v", err)
	}
}

func TestRegressionPowerShellSmartQuoteInjectionAndJITLeak(t *testing.T) {
	// PowerShell 5.1 treats Unicode curly single quotes (\u2018..\u201b) as single-quote delimiters.
	// Unescaped curly quotes in SwitchName or JITConfig break out of $c='...'|ConvertFrom-Json
	// and $in='...', enabling PowerShell injection and leaking JITConfig in parser stderr.
	curlyQuotes := []rune{'\u2018', '\u2019', '\u201a', '\u201b'}
	for _, q := range curlyQuotes {
		var hvStdin string
		hv := NewHyperVDriver(func(_ context.Context, stdin []byte, _ string, _ ...string) ([]byte, error) {
			hvStdin = string(stdin)
			return nil, nil
		}, t.TempDir(), "")

		sp := validSpec("hv-quote-test")
		sp.SwitchName = "Default" + string(q) + ";Write-Output INJECTED;" + string(q)
		sp.JITConfig = "jit" + string(q) + "secret"
		if err := hv.CreateAndStart(context.Background(), sp); err != nil {
			t.Fatalf("HyperV CreateAndStart: %v", err)
		}
		if strings.ContainsRune(hvStdin, q) {
			t.Fatalf("HyperV stdin contains raw PowerShell smart-quote %U inside single-quoted literal:\n%s", q, hvStdin)
		}

		var qgaStdin string
		qd := NewQEMUDriver(
			func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
			func(_ context.Context, _ string, _ string, _ []string, stdin []byte) error {
				qgaStdin = string(stdin)
				return nil
			},
			t.TempDir(), filepath.Join(os.TempDir(), "ci-vm-qtest"),
		)
		if err := qd.CreateAndStart(context.Background(), sp); err != nil {
			t.Fatalf("QEMU CreateAndStart: %v", err)
		}
		if strings.ContainsRune(qgaStdin, q) {
			t.Fatalf("QEMU QGA stdin contains raw PowerShell smart-quote %U inside single-quoted literal:\n%s", q, qgaStdin)
		}
	}
}

func TestRegressionManagerCleanupExitedDeletesLiveStartingVM(t *testing.T) {
	// Reproduces TOCTOU race between Start and CleanupExited:
	// CleanupExited snapshots List() while vm-live is still in CreateAndStart (not yet listed),
	// then Start finishes CreateAndStart and clears busy (slot=2) before CleanupExited checks isBusy().
	wd := t.TempDir()
	listCalled := make(chan struct{})
	startFinished := make(chan struct{})

	drv := &toctouDriver{}
	mgr, err := NewManager(config.RuntimeQEMU, drv, wd)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	drv.mu.Lock()
	drv.onList = func() {
		close(listCalled)
		<-startFinished
	}
	drv.mu.Unlock()

	cleanupDone := make(chan error, 1)
	go func() {
		cleanupDone <- mgr.CleanupExited(context.Background())
	}()

	<-listCalled
	// Start writes state/<name>.json and completes CreateAndStart while CleanupExited holds stale List().
	if err := mgr.Start(context.Background(), validSpec("vm-live")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	close(startFinished)

	if err := <-cleanupDone; err != nil {
		t.Fatalf("CleanupExited: %v", err)
	}
	drv.mu.Lock()
	deleted := slices.Clone(drv.deleted)
	drv.mu.Unlock()
	if slices.Contains(deleted, "vm-live") {
		t.Fatalf("CleanupExited deleted live running VM vm-live: deleted=%v", deleted)
	}
}

type toctouDriver struct {
	mu        sync.Mutex
	instances []Instance
	deleted   []string
	onList    func()
	listOnce  sync.Once
}

func (d *toctouDriver) CreateAndStart(_ context.Context, spec Spec) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.instances = append(d.instances, Instance{Name: spec.Name, Running: true, Managed: true})
	return nil
}
func (d *toctouDriver) Stop(_ context.Context, _ string, _ bool) error { return nil }
func (d *toctouDriver) Delete(_ context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleted = append(d.deleted, name)
	return nil
}
func (d *toctouDriver) List(context.Context) ([]Instance, error) {
	d.mu.Lock()
	out := slices.Clone(d.instances)
	onList := d.onList
	d.mu.Unlock()
	if onList != nil {
		d.listOnce.Do(onList)
	}
	return out, nil
}
func (d *toctouDriver) CleanupExited(context.Context) error { return nil }

func TestRegressionDriverSpecWorkDirMismatch(t *testing.T) {
	defaultDir := t.TempDir()
	overrideDir := t.TempDir()
	sockDir := filepath.Join(os.TempDir(), "ci-vm-wdtest")
	defer os.RemoveAll(sockDir)

	qd := NewQEMUDriver(
		func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
		func(context.Context, string, string, []string, []byte) error { return nil },
		defaultDir, sockDir,
	)
	sp := validSpec("qemu-wd")
	sp.WorkDir = overrideDir
	if err := qd.CreateAndStart(context.Background(), sp); err != nil {
		t.Fatalf("QEMU CreateAndStart: %v", err)
	}
	if err := os.WriteFile(filepath.Join(overrideDir, sp.Name, "qemu.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	insts, err := qd.List(context.Background())
	if err != nil {
		t.Fatalf("QEMU List: %v", err)
	}
	if len(insts) != 1 || insts[0].Name != sp.Name {
		t.Fatalf("QEMU List = %+v, want [%s] from Spec.WorkDir", insts, sp.Name)
	}
	if err := qd.Delete(context.Background(), sp.Name); err != nil {
		t.Fatalf("QEMU Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(overrideDir, sp.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("QEMU Delete left Spec.WorkDir/%s behind: %v", sp.Name, err)
	}
}

func TestManagerSlotGenBoundedAfterTeardown(t *testing.T) {
	wd := t.TempDir()
	drv := &stubDriver{}
	mgr, err := NewManager(config.RuntimeTart, drv, wd)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Start(context.Background(), validSpec("vm-stop")); err != nil {
		t.Fatalf("Start vm-stop: %v", err)
	}
	if err := mgr.Stop(context.Background(), "vm-stop"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := mgr.Start(context.Background(), validSpec("vm-force")); err != nil {
		t.Fatalf("Start vm-force: %v", err)
	}
	if err := mgr.ForceRemove(context.Background(), "vm-force"); err != nil {
		t.Fatalf("ForceRemove: %v", err)
	}
	drv.mu.Lock()
	drv.startErr = errors.New("boot failed")
	drv.mu.Unlock()
	if err := mgr.Start(context.Background(), validSpec("vm-fail")); err == nil {
		t.Fatal("expected Start error")
	}
	mgr.mu.Lock()
	slotsLen, slotGenLen := len(mgr.slots), len(mgr.slotGen)
	mgr.mu.Unlock()
	if slotsLen != 0 || slotGenLen != 0 {
		t.Fatalf("expected bounded empty maps after teardown, got slots=%d slotGen=%d", slotsLen, slotGenLen)
	}
}
