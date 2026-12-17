package setup

import (
	"context"
	"fmt"
	"strings"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

func runVMChecks(ctx context.Context, fsys FS, runCmd CommandRunner, goos, goarch string, profile config.RuntimeProfile, cfg *config.Config, kvmPath string) Report {
	bin := ""
	if cfg != nil {
		bin = strings.TrimSpace(cfg.VM.Binary)
	}
	var checks []CheckResult
	switch profile {
	case config.RuntimeTart:
		if goos != "darwin" {
			return BuildReport([]CheckResult{{Name: "host_os", Status: StatusFail, Detail: fmt.Sprintf("tart requires darwin (got %q)", goos), Remediation: "Run tart on Apple Silicon macOS."}})
		}
		if goarch != "arm64" {
			checks = append(checks, CheckResult{Name: "host_arch", Status: StatusFail, Detail: fmt.Sprintf("tart requires arm64 (got %q)", goarch), Remediation: "Use an Apple Silicon (arm64) Mac."})
		} else {
			checks = append(checks, CheckResult{Name: "host_arch", Status: StatusPass, Detail: "darwin/arm64"})
		}
		if out, err := runCmd(ctx, "sysctl", "-n", "kern.hv_support"); err != nil || strings.TrimSpace(string(out)) != "1" {
			checks = append(checks, CheckResult{Name: "kern_hv_support", Status: StatusFail, Detail: fmt.Sprintf("kern.hv_support=%q (%v)", strings.TrimSpace(string(out)), err), Remediation: "Enable macOS Hypervisor.framework (kern.hv_support=1)."})
		} else {
			checks = append(checks, CheckResult{Name: "kern_hv_support", Status: StatusPass, Detail: "kern.hv_support=1"})
		}
		checks = append(checks, checkVMCommand(ctx, runCmd, "tart_cli", "Install Tart: brew install cirruslabs/cli/tart.", vmBin(bin, "tart"), "--version"))
	case config.RuntimeQEMU:
		if goos != "linux" {
			return BuildReport([]CheckResult{{Name: "host_os", Status: StatusFail, Detail: fmt.Sprintf("qemu requires linux (got %q)", goos), Remediation: "Run qemu on Linux with KVM."}})
		}
		qemuBin := "qemu-system-x86_64"
		if goarch == "arm64" {
			qemuBin = "qemu-system-aarch64"
		}
		qemuBin = vmBin(bin, qemuBin)
		checks = append(checks, checkKVM(fsys, kvmPath), checkVMCommand(ctx, runCmd, "qemu_img", "Install qemu-utils (qemu-img).", "qemu-img", "--version"), checkVMCommand(ctx, runCmd, "qemu_system", "Install "+qemuBin+".", qemuBin, "--version"))
	case config.RuntimeHyperV:
		if goos != "windows" {
			return BuildReport([]CheckResult{{Name: "host_os", Status: StatusFail, Detail: fmt.Sprintf("hyperv requires windows (got %q)", goos), Remediation: "Run hyperv on Windows with Hyper-V enabled."}})
		}
		checks = append(checks, checkVMCommand(ctx, runCmd, "hyperv_host", "Enable Hyper-V and the PowerShell Hyper-V module.", vmBin(bin, "powershell.exe"), "-NoProfile", "-NonInteractive", "-Command", "Get-VMHost | Out-Null"))
	}
	if cfg == nil || strings.TrimSpace(cfg.VM.BaseImage) == "" {
		checks = append(checks, CheckResult{Name: "vm_base_image", Status: StatusFail, Detail: "vm.base_image is not configured", Remediation: "Set vm.base_image in config.yaml and pass --config to ci-runners setup."})
	} else {
		checks = append(checks, CheckResult{Name: "vm_base_image", Status: StatusPass, Detail: "vm.base_image=" + cfg.VM.BaseImage})
	}
	return BuildReport(checks)
}

func checkVMCommand(ctx context.Context, runCmd CommandRunner, name, remediation, bin string, args ...string) CheckResult {
	out, err := runCmd(ctx, bin, args...)
	if err != nil {
		return CheckResult{Name: name, Status: StatusFail, Detail: fmt.Sprintf("%s %s failed: %s", bin, strings.Join(args, " "), vmBin(strings.TrimSpace(string(out)), err.Error())), Remediation: remediation}
	}
	return CheckResult{Name: name, Status: StatusPass, Detail: vmBin(strings.TrimSpace(string(out)), bin+" ready")}
}

func vmBin(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}
