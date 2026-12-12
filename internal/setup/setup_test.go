package setup

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

type fakeFileInfo struct {
	name string
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return 0o660 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeFS struct {
	files   map[string]string
	stats   map[string]os.FileInfo
	openErr map[string]error
}

func newReadyFakeFS() *fakeFS {
	return &fakeFS{
		files: map[string]string{
			DefaultWSLConfPath: "[boot]\nsystemd=true\n",
			DefaultDockerDaemonJSONPath: `{
  "runtimes": {
    "kata": {
      "runtimeType": "io.containerd.kata-rs.v2"
    }
  }
}`,
			DefaultKataConfigPaths[0]: `
[hypervisor.dragonball]
default_maxmemory = 0
default_maxvcpus = 0
`,
			"/proc/modules": "xt_physdev 16384 1 - Live 0x0000000000000000\n",
		},
		stats: map[string]os.FileInfo{
			DefaultKVMPath:          fakeFileInfo{name: "kvm"},
			"/sys/module/xt_physdev": fakeFileInfo{name: "xt_physdev", dir: true},
		},
		openErr: map[string]error{},
	}
}

func (f *fakeFS) ReadFile(path string) ([]byte, error) {
	if s, ok := f.files[path]; ok {
		return []byte(s), nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeFS) Stat(path string) (os.FileInfo, error) {
	if info, ok := f.stats[path]; ok {
		return info, nil
	}
	if _, ok := f.files[path]; ok {
		return fakeFileInfo{name: path}, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeFS) OpenRW(path string) error {
	if err, ok := f.openErr[path]; ok {
		return err
	}
	if _, ok := f.stats[path]; ok {
		return nil
	}
	return os.ErrNotExist
}

func readyRunner(_ context.Context, name string, args ...string) ([]byte, error) {
	switch name {
	case "docker":
		return []byte("iptables\n"), nil
	case "systemctl":
		return []byte("inactive\n"), errors.New("exit status 3")
	case "schtasks.exe":
		return []byte("TaskName: ci-runner keepalive\nStatus: Ready\n"), nil
	default:
		return nil, errors.New("unexpected command: " + name + " " + strings.Join(args, " "))
	}
}

func findCheck(t *testing.T, r Report, name string) CheckResult {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q not found in report %+v", name, r)
	return CheckResult{}
}

func TestRunAllReadyWSL(t *testing.T) {
	r := Run(context.Background(), Options{
		FS:     newReadyFakeFS(),
		RunCmd: readyRunner,
		IsWSL:  func() bool { return true },
	})
	if !r.OK {
		t.Fatalf("expected OK=true, got report: %+v", r)
	}
	for _, c := range r.Checks {
		if c.Status != StatusPass {
			t.Fatalf("expected pass for %s, got %s (%s)", c.Name, c.Status, c.Detail)
		}
	}

	var buf bytes.Buffer
	FormatReport(&buf, r)
	if !strings.Contains(buf.String(), "overall: READY") {
		t.Fatalf("expected READY in formatted report, got:\n%s", buf.String())
	}
}

func TestRunNonWSLSkipsKeepaliveTask(t *testing.T) {
	r := Run(context.Background(), Options{
		FS:     newReadyFakeFS(),
		RunCmd: readyRunner,
		IsWSL:  func() bool { return false },
	})
	if !r.OK {
		t.Fatalf("expected OK=true on non-WSL host, got %+v", r)
	}
	c := findCheck(t, r, "windows_keepalive_task")
	if c.Status != StatusSkip {
		t.Fatalf("expected skip on non-WSL, got %s", c.Status)
	}
	if !strings.Contains(c.Remediation, "install-tasks.ps1") {
		t.Fatalf("expected install-tasks.ps1 remediation hint, got %q", c.Remediation)
	}
}

func TestRunKVMFailures(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, DefaultKVMPath)
		r := Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
		if r.OK {
			t.Fatal("expected OK=false when /dev/kvm is missing")
		}
		c := findCheck(t, r, "kvm")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "not found") {
			t.Fatalf("unexpected kvm check: %+v", c)
		}
	})

	t.Run("permission_denied", func(t *testing.T) {
		fsys := newReadyFakeFS()
		fsys.openErr[DefaultKVMPath] = os.ErrPermission
		r := Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
		if r.OK {
			t.Fatal("expected OK=false when /dev/kvm is not rw")
		}
		c := findCheck(t, r, "kvm")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "not readable and writable") {
			t.Fatalf("unexpected kvm check: %+v", c)
		}
	})
}

func TestRunWSLConfChecks(t *testing.T) {
	fsys := newReadyFakeFS()
	fsys.files[DefaultWSLConfPath] = "[automount]\nsystemd=true\n[boot]\nsystemd=false\n"
	r := Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	if r.OK {
		t.Fatal("expected OK=false when [boot] systemd=false")
	}
	c := findCheck(t, r, "wsl_systemd")
	if c.Status != StatusFail {
		t.Fatalf("expected fail for wsl_systemd, got %+v", c)
	}

	fsys.files[DefaultWSLConfPath] = "[boot]\nsystemd = true # enabled\n"
	r = Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	c = findCheck(t, r, "wsl_systemd")
	if c.Status != StatusPass {
		t.Fatalf("expected pass for inline-commented systemd=true, got %+v", c)
	}
}

func TestRunDockerDaemonJSONChecks(t *testing.T) {
	fsys := newReadyFakeFS()
	fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"runc":{"path":"/usr/bin/runc"}}}`
	r := Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	if r.OK {
		t.Fatal("expected OK=false when kata runtime is absent")
	}
	c := findCheck(t, r, "docker_kata_runtime")
	if c.Status != StatusFail {
		t.Fatalf("expected fail for docker_kata_runtime, got %+v", c)
	}

	// Runtime keyed directly on shim name should also pass.
	fsys.files[DefaultDockerDaemonJSONPath] = `{"runtimes":{"io.containerd.kata-rs.v2":{}}}`
	r = Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	c = findCheck(t, r, "docker_kata_runtime")
	if c.Status != StatusPass {
		t.Fatalf("expected pass when shim name is key, got %+v", c)
	}
}

func TestRunKataDragonballConfigChecks(t *testing.T) {
	fsys := newReadyFakeFS()
	fsys.files[DefaultKataConfigPaths[0]] = `
[hypervisor.qemu]
default_maxmemory = 0
default_maxvcpus = 0

[hypervisor.dragonball]
default_maxmemory = 4096
default_maxvcpus = 0
`
	r := Run(context.Background(), Options{FS: fsys, RunCmd: readyRunner, IsWSL: func() bool { return false }})
	if r.OK {
		t.Fatal("expected OK=false when default_maxmemory != 0")
	}
	c := findCheck(t, r, "kata_dragonball_config")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "default_maxmemory=4096") {
		t.Fatalf("unexpected kata_dragonball_config check: %+v", c)
	}
}

func TestRunFirewallPrereqChecks(t *testing.T) {
	t.Run("nftables_blocked", func(t *testing.T) {
		r := Run(context.Background(), Options{
			FS: newReadyFakeFS(),
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "docker" {
					return []byte("nftables\n"), nil
				}
				return readyRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		if r.OK {
			t.Fatal("expected OK=false for nftables backend")
		}
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "nftables") {
			t.Fatalf("unexpected firewall check: %+v", c)
		}
	})

	t.Run("ufw_active_blocked", func(t *testing.T) {
		r := Run(context.Background(), Options{
			FS: newReadyFakeFS(),
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "systemctl" && len(args) >= 2 && args[1] == "ufw" {
					return []byte("active\n"), nil
				}
				return readyRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "ufw") {
			t.Fatalf("unexpected firewall check: %+v", c)
		}
	})

	t.Run("missing_xt_physdev_blocked", func(t *testing.T) {
		fsys := newReadyFakeFS()
		delete(fsys.stats, "/sys/module/xt_physdev")
		fsys.files["/proc/modules"] = "overlay 16384 1 - Live 0x0\n"
		r := Run(context.Background(), Options{
			FS: fsys,
			RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if name == "modprobe" {
					return []byte("modprobe: FATAL: Module xt_physdev not found"), errors.New("exit status 1")
				}
				return readyRunner(ctx, name, args...)
			},
			IsWSL: func() bool { return false },
		})
		c := findCheck(t, r, "firewall_prereqs")
		if c.Status != StatusFail || !strings.Contains(c.Detail, "xt_physdev") {
			t.Fatalf("unexpected firewall check: %+v", c)
		}
	})
}

func TestRunWindowsKeepaliveTaskMissingOnWSL(t *testing.T) {
	r := Run(context.Background(), Options{
		FS: newReadyFakeFS(),
		RunCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == "schtasks.exe" {
				return []byte("ERROR: The system cannot find the file specified."), errors.New("exit status 1")
			}
			return readyRunner(ctx, name, args...)
		},
		IsWSL: func() bool { return true },
	})
	if r.OK {
		t.Fatal("expected OK=false when keepalive task is missing on WSL")
	}
	c := findCheck(t, r, "windows_keepalive_task")
	if c.Status != StatusFail || !strings.Contains(c.Remediation, "install-tasks.ps1") {
		t.Fatalf("unexpected keepalive check: %+v", c)
	}

	var buf bytes.Buffer
	FormatReport(&buf, r)
	if !strings.Contains(buf.String(), "overall: NOT READY") || !strings.Contains(buf.String(), "remediation:") {
		t.Fatalf("expected NOT READY and remediation in formatted report:\n%s", buf.String())
	}
}
