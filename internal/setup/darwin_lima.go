package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"gopkg.in/yaml.v3"
)

const DefaultLimaInstance = "ci-runners"

var appleSiliconGenRe = regexp.MustCompile(`\bApple\s+M(\d+)\b`)

type limaInstanceConfig struct {
	Mounts []any `json:"mounts" yaml:"mounts"`
}

type limaInstanceRecord struct {
	Name   string              `json:"name"`
	Status string              `json:"status"`
	VMType string              `json:"vmType"`
	Config *limaInstanceConfig `json:"config"`
}

func darwinPass(name, detail string) CheckResult {
	return CheckResult{Name: name, Status: StatusPass, Detail: detail}
}

func darwinFail(name, detail, remediation string) CheckResult {
	return CheckResult{Name: name, Status: StatusFail, Detail: detail, Remediation: remediation}
}

func resolveLimaInstance(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("CI_RUNNERS_LIMA_INSTANCE")); s != "" {
		return s
	}
	return DefaultLimaInstance
}

func runDarwinChecks(
	ctx context.Context,
	fsys FS,
	runCmd CommandRunner,
	goarch string,
	requested config.RuntimeProfile,
	instance string,
	wslConfPath string,
	keepaliveTask string,
) Report {
	checks := []CheckResult{
		checkWSLSystemd(fsys, false, wslConfPath),
		checkWindowsKeepaliveTask(ctx, false, runCmd, keepaliveTask),
	}

	limaCLI := checkLimaCLI(ctx, runCmd)
	checks = append(checks, limaCLI)

	chipCheck, effectiveProfile := checkMacOSChipProfile(ctx, runCmd, goarch, requested)
	checks = append(checks, chipCheck)

	if limaCLI.Status != StatusPass {
		return BuildReport(checks)
	}

	instCheck, rec := checkLimaInstance(ctx, runCmd, instance)
	checks = append(checks, instCheck)
	if rec != nil {
		checks = append(checks, checkLimaNoMounts(fsys, instance, rec))
	}
	if instCheck.Status == StatusPass && effectiveProfile.IsValid() {
		checks = append(checks, checkLimaGuestRuntime(ctx, runCmd, instance, effectiveProfile))
	}
	return BuildReport(checks)
}

func checkLimaCLI(ctx context.Context, runCmd CommandRunner) CheckResult {
	const name = "lima_cli"
	out, err := runCmd(ctx, "limactl", "--version")
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return darwinFail(name, fmt.Sprintf("limactl --version failed: %s", detail), "Install Lima via Homebrew: brew install lima.")
	}
	return darwinPass(name, strings.TrimSpace(string(out)))
}

func checkMacOSChipProfile(
	ctx context.Context,
	runCmd CommandRunner,
	goarch string,
	requested config.RuntimeProfile,
) (CheckResult, config.RuntimeProfile) {
	const name = "macos_chip_profile"

	if goarch != "arm64" {
		return darwinFail(name, fmt.Sprintf("unsupported macOS architecture %q", goarch), "Use an Apple Silicon (arm64) Mac to run ci-runners."), ""
	}
	brandOut, err := runCmd(ctx, "sysctl", "-n", "machdep.cpu.brand_string")
	brand := strings.TrimSpace(string(brandOut))
	if err != nil || brand == "" {
		return darwinFail(name, fmt.Sprintf("read CPU brand string failed: %v", err), "Verify Apple Silicon hardware with sysctl -n machdep.cpu.brand_string."), ""
	}
	if strings.Contains(strings.ToLower(brand), "intel") {
		return darwinFail(name, fmt.Sprintf("unsupported CPU %q", brand), "Use an Apple Silicon (arm64) Mac to run ci-runners."), ""
	}
	hvOut, hvErr := runCmd(ctx, "sysctl", "-n", "kern.hv_support")
	if hvErr != nil || strings.TrimSpace(string(hvOut)) != "1" {
		return darwinFail(name, fmt.Sprintf("Apple Hypervisor.framework unavailable (kern.hv_support=%q)", strings.TrimSpace(string(hvOut))), "Ensure macOS Hypervisor.framework is enabled (kern.hv_support=1)."), ""
	}

	supportsNested := supportsAppleNestedVirt(brand)
	switch requested {
	case config.RuntimeKataDragonball:
		return darwinFail(name, "kata-dragonball is not supported on macOS", "Select runtime_profile kata-vz (Apple M3/M4) or sysbox (Apple M1/M2)."), ""
	case config.RuntimeKataVZ:
		if !supportsNested {
			return darwinFail(name, fmt.Sprintf("%s does not support nested virtualization required by kata-vz", brand), "Use runtime_profile sysbox with lima/ci-runners-sysbox.yaml on Apple M1/M2."), ""
		}
		return darwinPass(name, fmt.Sprintf("%s supports kata-vz", brand)), config.RuntimeKataVZ
	case config.RuntimeSysbox:
		return darwinPass(name, fmt.Sprintf("%s supports sysbox", brand)), config.RuntimeSysbox
	default:
		if supportsNested {
			return darwinPass(name, fmt.Sprintf("%s auto-selected kata-vz", brand)), config.RuntimeKataVZ
		}
		return darwinPass(name, fmt.Sprintf("%s auto-selected sysbox", brand)), config.RuntimeSysbox
	}
}

func supportsAppleNestedVirt(brand string) bool {
	m := appleSiliconGenRe.FindStringSubmatch(brand)
	if len(m) != 2 {
		return false
	}
	gen, err := strconv.Atoi(m[1])
	return err == nil && gen >= 3
}

func checkLimaInstance(ctx context.Context, runCmd CommandRunner, instance string) (CheckResult, *limaInstanceRecord) {
	const name = "lima_instance"

	out, err := runCmd(ctx, "limactl", "list", "--json")
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return darwinFail(name, fmt.Sprintf("limactl list --json failed: %s", detail), "Ensure Lima is installed and run limactl list --json."), nil
	}

	var matched *limaInstanceRecord
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var rec limaInstanceRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return darwinFail(name, fmt.Sprintf("malformed JSON line in limactl list --json: %v", err), "Upgrade Lima and verify limactl list --json emits valid NDJSON."), nil
		}
		if rec.Name == instance {
			copyRec := rec
			matched = &copyRec
		}
	}

	if matched == nil {
		return darwinFail(name, fmt.Sprintf("Lima instance %q not found", instance), fmt.Sprintf("Create the Lima VM: limactl start --name=%s lima/ci-runners-kata-vz.yaml (M3/M4) or lima/ci-runners-sysbox.yaml (M1/M2).", instance)), nil
	}
	if matched.Status != "Running" {
		return darwinFail(name, fmt.Sprintf("Lima instance %q status is %q, want Running", instance, matched.Status), fmt.Sprintf("Start the Lima instance: limactl start %s", instance)), matched
	}
	if matched.VMType != "vz" {
		return darwinFail(name, fmt.Sprintf("Lima instance %q vmType is %q, want vz", instance, matched.VMType), fmt.Sprintf("Recreate %s with vmType: \"vz\" from lima/ci-runners-kata-vz.yaml or lima/ci-runners-sysbox.yaml.", instance)), matched
	}
	return darwinPass(name, fmt.Sprintf("Lima instance %q is Running with vmType vz", instance)), matched
}

func checkLimaNoMounts(fsys FS, instance string, rec *limaInstanceRecord) CheckResult {
	const name = "lima_no_mounts"
	const remediation = "Configure mounts: [] in Lima config and recreate the instance to block host filesystem sharing."

	if rec != nil && rec.Config != nil && rec.Config.Mounts != nil {
		if len(rec.Config.Mounts) > 0 {
			return darwinFail(name, fmt.Sprintf("Lima instance %q has %d active host mount(s)", instance, len(rec.Config.Mounts)), remediation)
		}
		return darwinPass(name, fmt.Sprintf("Lima instance %q has zero host mounts (mounts: [])", instance))
	}

	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	yamlPath := filepath.Join(home, ".lima", instance, "lima.yaml")
	data, err := fsys.ReadFile(yamlPath)
	if err != nil {
		return darwinFail(name, fmt.Sprintf("cannot verify mounts: %s unreadable (%v)", yamlPath, err), remediation)
	}
	var cfg limaInstanceConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return darwinFail(name, fmt.Sprintf("parse %s: %v", yamlPath, err), remediation)
	}
	if cfg.Mounts == nil {
		return darwinFail(name, fmt.Sprintf("%s omits mounts; explicit mounts: [] is required", yamlPath), remediation)
	}
	if len(cfg.Mounts) > 0 {
		return darwinFail(name, fmt.Sprintf("%s defines %d host mount(s); mounts: [] is required", yamlPath, len(cfg.Mounts)), remediation)
	}
	return darwinPass(name, fmt.Sprintf("%s enforces zero host mounts (mounts: [])", yamlPath))
}

func checkLimaGuestRuntime(ctx context.Context, runCmd CommandRunner, instance string, profile config.RuntimeProfile) CheckResult {
	const name = "lima_guest_runtime"

	if out, err := runCmd(ctx, "limactl", "shell", instance, "--", "sh", "-c", "test -x /usr/local/bin/ci-runners || command -v ci-runners"); err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return darwinFail(name, fmt.Sprintf("guest ci-runners binary missing in %s: %s", instance, detail), "Install the Linux arm64 ci-runners binary at /usr/local/bin/ci-runners inside the Lima VM.")
	}

	dockerOut, err := runCmd(ctx, "limactl", "shell", instance, "--", "docker", "info", "--format", "{{json .Runtimes}}")
	if err != nil {
		detail := strings.TrimSpace(string(dockerOut))
		if detail == "" {
			detail = err.Error()
		}
		return darwinFail(name, fmt.Sprintf("Docker unreachable inside Lima VM %s: %s", instance, detail), "Ensure Docker is running inside the Lima VM and reachable by the Lima user.")
	}

	var runtimes map[string]struct {
		RuntimeType string `json:"runtimeType"`
		Path        string `json:"path"`
	}
	if err := json.Unmarshal(dockerOut, &runtimes); err != nil {
		return darwinFail(name, fmt.Sprintf("parse guest Docker runtimes JSON: %v", err), "Verify docker info --format '{{json .Runtimes}}' inside the Lima VM.")
	}

	if profile == config.RuntimeKataVZ {
		for rtName, rt := range runtimes {
			if strings.TrimSpace(rtName) == config.OCIRuntimeKataVZ ||
				strings.TrimSpace(rt.RuntimeType) == config.OCIRuntimeKataVZ ||
				path.Base(strings.TrimSpace(rt.Path)) == config.OCIRuntimeKataVZ {
				return darwinPass(name, fmt.Sprintf("Lima VM %s provides ci-runners, Docker, and %s", instance, config.OCIRuntimeKataVZ))
			}
		}
		return darwinFail(name, fmt.Sprintf("guest Docker missing runtime %s", config.OCIRuntimeKataVZ), "Register io.containerd.kata.v2 in guest /etc/docker/daemon.json and restart docker.")
	}

	foundSysbox := false
	for rtName, rt := range runtimes {
		if isSysboxRuntimeEntry(rtName, rt.RuntimeType, rt.Path) {
			foundSysbox = true
			break
		}
	}
	if !foundSysbox {
		return darwinFail(name, fmt.Sprintf("guest Docker missing runtime %s", config.OCIRuntimeSysbox), "Register sysbox-runc in guest /etc/docker/daemon.json and restart docker.")
	}

	sysboxOut, err := runCmd(ctx, "limactl", "shell", instance, "--", "sysbox-runc", "--version")
	if err != nil {
		detail := strings.TrimSpace(string(sysboxOut))
		if detail == "" {
			detail = err.Error()
		}
		return darwinFail(name, fmt.Sprintf("guest sysbox-runc --version failed: %s", detail), "Install Sysbox >= 0.7.2 inside the Lima VM.")
	}
	maj, min, pat, ok := parseFirstSemver(string(sysboxOut))
	if !ok || !isSemverAtLeast(maj, min, pat, 0, 7, 2) {
		return darwinFail(name, fmt.Sprintf("guest sysbox-runc version %q is older than 0.7.2", strings.TrimSpace(string(sysboxOut))), "Upgrade Sysbox to 0.7.2 or newer inside the Lima VM.")
	}

	unameOut, err := runCmd(ctx, "limactl", "shell", instance, "--", "uname", "-r")
	if err != nil {
		return darwinFail(name, fmt.Sprintf("guest uname -r failed: %v", err), "Ensure the Lima VM runs Linux kernel 6.3 or newer.")
	}
	kmaj, kmin, ok := parseKernelMajorMinor(strings.TrimSpace(string(unameOut)))
	if !ok || kmaj < 6 || (kmaj == 6 && kmin < 3) {
		return darwinFail(name, fmt.Sprintf("guest kernel %q is older than 6.3", strings.TrimSpace(string(unameOut))), "Use Ubuntu 24.04 (kernel >= 6.3) inside the Lima VM.")
	}

	return darwinPass(name, fmt.Sprintf("Lima VM %s provides ci-runners, Docker, sysbox-runc %d.%d.%d, and kernel %s", instance, maj, min, pat, strings.TrimSpace(string(unameOut))))
}
