package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/hanzhad/docker-ci-gate/internal/network"
)

func TestPrintFirewall(t *testing.T) {
	var buf bytes.Buffer
	if err := PrintFirewall(&buf, ""); err != nil {
		t.Fatalf("PrintFirewall returned error: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, DefaultFirewallScriptPath) {
		t.Fatalf("expected script path %q in output:\n%s", DefaultFirewallScriptPath, out)
	}
	if !strings.Contains(out, DefaultFirewallUnitPath) {
		t.Fatalf("expected unit path %q in output:\n%s", DefaultFirewallUnitPath, out)
	}
	if !strings.Contains(out, network.RenderFirewallScript()) {
		t.Fatalf("expected rendered firewall script in output")
	}
	if !strings.Contains(out, network.RenderFirewallSystemdUnit(DefaultFirewallScriptPath)) {
		t.Fatalf("expected rendered systemd unit in output")
	}
	if !strings.Contains(out, DefaultFirewallTimerPath) {
		t.Fatalf("expected timer path %q in output:\n%s", DefaultFirewallTimerPath, out)
	}
	if !strings.Contains(out, network.RenderFirewallTimerUnit(DefaultFirewallUnitName)) {
		t.Fatalf("expected rendered systemd timer unit in output")
	}
}

func TestInstallFirewallSuccess(t *testing.T) {
	tmp := t.TempDir()
	scriptPath := filepath.Join(tmp, "sbin", "ci-gate-firewall.sh")
	unitPath := filepath.Join(tmp, "systemd", "ci-gate-firewall.service")

	var calls [][]string
	err := InstallFirewall(context.Background(), FirewallInstallOptions{
		ScriptPath: scriptPath,
		UnitPath:   unitPath,
		GOOS:       "linux",
		GetEUID:    func() int { return 0 },
		RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("InstallFirewall returned error: %v", err)
	}

	gotScript, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read installed script: %v", err)
	}
	if string(gotScript) != network.RenderFirewallScript() {
		t.Fatalf("installed script content mismatch")
	}

	gotUnit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read installed unit: %v", err)
	}
	if string(gotUnit) != network.RenderFirewallSystemdUnit(scriptPath) {
		t.Fatalf("installed unit content mismatch:\ngot:\n%s\nwant:\n%s", string(gotUnit), network.RenderFirewallSystemdUnit(scriptPath))
	}

	timerPath := filepath.Join(tmp, "systemd", DefaultFirewallTimerName)
	gotTimer, err := os.ReadFile(timerPath)
	if err != nil {
		t.Fatalf("read installed timer: %v", err)
	}
	if string(gotTimer) != network.RenderFirewallTimerUnit(DefaultFirewallUnitName) {
		t.Fatalf("installed timer content mismatch:\ngot:\n%s\nwant:\n%s", string(gotTimer), network.RenderFirewallTimerUnit(DefaultFirewallUnitName))
	}

	if runtime.GOOS != "windows" {
		scriptInfo, err := os.Stat(scriptPath)
		if err != nil {
			t.Fatalf("stat script: %v", err)
		}
		if got := scriptInfo.Mode().Perm(); got != 0o755 {
			t.Fatalf("script mode = %04o, want 0755", got)
		}
		unitInfo, err := os.Stat(unitPath)
		if err != nil {
			t.Fatalf("stat unit: %v", err)
		}
		if got := unitInfo.Mode().Perm(); got != 0o644 {
			t.Fatalf("unit mode = %04o, want 0644", got)
		}
	}

	wantCalls := [][]string{
		{"systemctl", "daemon-reload"},
		{"systemctl", "enable", DefaultFirewallUnitName},
		{"systemctl", "restart", DefaultFirewallUnitName},
		{"systemctl", "enable", "--now", DefaultFirewallTimerName},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("systemctl calls = %v, want %v", calls, wantCalls)
	}
}

func TestInstallFirewallErrors(t *testing.T) {
	t.Run("non_root", func(t *testing.T) {
		tmp := t.TempDir()
		scriptPath := filepath.Join(tmp, "ci-gate-firewall.sh")
		unitPath := filepath.Join(tmp, "ci-gate-firewall.service")
		called := false
		err := InstallFirewall(context.Background(), FirewallInstallOptions{
			ScriptPath: scriptPath,
			UnitPath:   unitPath,
			GOOS:       "linux",
			GetEUID:    func() int { return 1000 },
			RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
				called = true
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "root") {
			t.Fatalf("expected root privilege error, got %v", err)
		}
		if called {
			t.Fatal("expected systemctl not to be called for non-root user")
		}
		if _, statErr := os.Stat(scriptPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected script not to be written on non-root error")
		}
	})

	t.Run("non_linux", func(t *testing.T) {
		err := InstallFirewall(context.Background(), FirewallInstallOptions{
			GOOS:    "windows",
			GetEUID: func() int { return 0 },
		})
		if err == nil || !strings.Contains(err.Error(), "Linux") {
			t.Fatalf("expected unsupported Linux-only error, got %v", err)
		}
	})

	t.Run("systemctl_failure", func(t *testing.T) {
		tmp := t.TempDir()
		err := InstallFirewall(context.Background(), FirewallInstallOptions{
			ScriptPath: filepath.Join(tmp, "ci-gate-firewall.sh"),
			UnitPath:   filepath.Join(tmp, "ci-gate-firewall.service"),
			GOOS:       "linux",
			GetEUID:    func() int { return 0 },
			RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "enable" {
					return []byte("System has not been booted with systemd"), errors.New("exit status 1")
				}
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "systemctl enable "+DefaultFirewallUnitName) || !strings.Contains(err.Error(), "systemd") {
			t.Fatalf("expected wrapped systemctl enable error, got %v", err)
		}
	})

	t.Run("systemctl_restart_failure", func(t *testing.T) {
		tmp := t.TempDir()
		err := InstallFirewall(context.Background(), FirewallInstallOptions{
			ScriptPath: filepath.Join(tmp, "ci-gate-firewall.sh"),
			UnitPath:   filepath.Join(tmp, "ci-gate-firewall.service"),
			GOOS:       "linux",
			GetEUID:    func() int { return 0 },
			RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "restart" {
					return []byte("Job for ci-gate-firewall.service failed"), errors.New("exit status 1")
				}
				return nil, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "systemctl restart "+DefaultFirewallUnitName) || !strings.Contains(err.Error(), "failed") {
			t.Fatalf("expected wrapped systemctl restart error, got %v", err)
		}
	})
}
