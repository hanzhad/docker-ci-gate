package setup

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/hanzhad/docker-ci-gate/internal/network"
)

const (
	// DefaultFirewallScriptPath is the default location for the firewall setup script.
	DefaultFirewallScriptPath = "/usr/local/sbin/ci-gate-firewall.sh"
	// DefaultFirewallUnitPath is the default location for the systemd unit file.
	DefaultFirewallUnitPath = "/etc/systemd/system/ci-gate-firewall.service"
	// DefaultFirewallUnitName is the systemd service name for pod firewall rules.
	DefaultFirewallUnitName = "ci-gate-firewall.service"
	// DefaultFirewallTimerPath is the default location for the firewall timer unit file.
	DefaultFirewallTimerPath = "/etc/systemd/system/ci-gate-firewall.timer"
	// DefaultFirewallTimerName is the systemd timer name that periodically refreshes firewall rules.
	DefaultFirewallTimerName = "ci-gate-firewall.timer"
)

// FirewallInstallOptions configures installation of ci-gate-firewall.service and its timer.
type FirewallInstallOptions struct {
	ScriptPath string
	UnitPath   string
	UnitName   string
	TimerPath  string
	TimerName  string
	GOOS       string
	GetEUID    func() int
	MkdirAll   func(path string, perm os.FileMode) error
	WriteFile  func(path string, data []byte, perm os.FileMode) error
	RunCmd     CommandRunner
}

// PrintFirewall writes the firewall script, systemd service unit, and timer unit to w.
func PrintFirewall(w io.Writer, scriptPath string) error {
	scriptPath = strings.TrimSpace(scriptPath)
	if scriptPath == "" {
		scriptPath = DefaultFirewallScriptPath
	}
	_, err := fmt.Fprintf(
		w,
		"# %s (mode 0755)\n%s\n# %s (mode 0644)\n%s\n# %s (mode 0644)\n%s",
		scriptPath,
		network.RenderFirewallScript(),
		DefaultFirewallUnitPath,
		network.RenderFirewallSystemdUnit(scriptPath),
		DefaultFirewallTimerPath,
		network.RenderFirewallTimerUnit(DefaultFirewallUnitName),
	)
	return err
}

func defaultWriteFileWithMode(path string, data []byte, perm os.FileMode) error {
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}

// InstallFirewall writes the firewall script and systemd unit, then enables the service.
func InstallFirewall(ctx context.Context, opts FirewallInstallOptions) error {
	unitName := strings.TrimSpace(opts.UnitName)
	if unitName == "" {
		unitName = DefaultFirewallUnitName
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	if goos != "linux" {
		return fmt.Errorf("installing %s is supported only on Linux (current OS: %s); run with --print-firewall to inspect the files", unitName, goos)
	}

	getEUID := opts.GetEUID
	if getEUID == nil {
		getEUID = os.Geteuid
	}
	if getEUID() != 0 {
		return fmt.Errorf("installing %s requires root privileges; re-run with sudo", unitName)
	}

	scriptPath := strings.TrimSpace(opts.ScriptPath)
	if scriptPath == "" {
		scriptPath = DefaultFirewallScriptPath
	}
	unitPath := strings.TrimSpace(opts.UnitPath)
	if unitPath == "" {
		unitPath = DefaultFirewallUnitPath
	}
	timerName := strings.TrimSpace(opts.TimerName)
	if timerName == "" {
		if strings.HasSuffix(unitName, ".service") {
			timerName = strings.TrimSuffix(unitName, ".service") + ".timer"
		} else {
			timerName = DefaultFirewallTimerName
		}
	}
	timerPath := strings.TrimSpace(opts.TimerPath)
	if timerPath == "" {
		timerPath = filepath.Join(filepath.Dir(unitPath), timerName)
	}

	mkdirAll := opts.MkdirAll
	if mkdirAll == nil {
		mkdirAll = os.MkdirAll
	}
	writeFile := opts.WriteFile
	if writeFile == nil {
		writeFile = defaultWriteFileWithMode
	}
	runCmd := opts.RunCmd
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}

	if err := mkdirAll(filepath.Dir(scriptPath), 0o755); err != nil {
		return fmt.Errorf("create script directory %s: %w", filepath.Dir(scriptPath), err)
	}
	if err := writeFile(scriptPath, []byte(network.RenderFirewallScript()), 0o755); err != nil {
		return fmt.Errorf("write firewall script %s: %w", scriptPath, err)
	}

	if err := mkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return fmt.Errorf("create unit directory %s: %w", filepath.Dir(unitPath), err)
	}
	if err := writeFile(unitPath, []byte(network.RenderFirewallSystemdUnit(scriptPath)), 0o644); err != nil {
		return fmt.Errorf("write systemd unit %s: %w", unitPath, err)
	}

	if err := mkdirAll(filepath.Dir(timerPath), 0o755); err != nil {
		return fmt.Errorf("create timer directory %s: %w", filepath.Dir(timerPath), err)
	}
	if err := writeFile(timerPath, []byte(network.RenderFirewallTimerUnit(unitName)), 0o644); err != nil {
		return fmt.Errorf("write systemd timer %s: %w", timerPath, err)
	}

	if out, err := runCmd(ctx, "systemctl", "daemon-reload"); err != nil {
		return formatCmdError("systemctl daemon-reload", out, err)
	}
	if out, err := runCmd(ctx, "systemctl", "enable", unitName); err != nil {
		return formatCmdError("systemctl enable "+unitName, out, err)
	}
	if out, err := runCmd(ctx, "systemctl", "restart", unitName); err != nil {
		return formatCmdError("systemctl restart "+unitName, out, err)
	}
	if out, err := runCmd(ctx, "systemctl", "enable", "--now", timerName); err != nil {
		return formatCmdError("systemctl enable --now "+timerName, out, err)
	}
	return nil
}

func formatCmdError(cmdDesc string, out []byte, err error) error {
	detail := strings.TrimSpace(string(out))
	if detail == "" {
		return fmt.Errorf("%s failed: %w", cmdDesc, err)
	}
	return fmt.Errorf("%s failed: %w (%s)", cmdDesc, err, detail)
}
