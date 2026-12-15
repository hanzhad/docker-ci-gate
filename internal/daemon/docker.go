package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/network"
	"github.com/hanzhad/docker-ci-gate/internal/scheduler"
)

const (
	// Container labels attached to every spawned ci-gate runner pod.
	LabelRunnerID  = "ci-gate.runner-id"
	LabelSlotClass = "ci-gate.slot-class"
	LabelJobClass  = "ci-gate.job-class"
	LabelRepo      = "ci-gate.repo"
	LabelJobID     = "ci-gate.job-id"

	// DefaultStopTimeoutSeconds is the SIGTERM grace window before SIGKILL.
	DefaultStopTimeoutSeconds = 30
	// DefaultRunnerImage is the default Docker image for spawned runner containers.
	DefaultRunnerImage = "ci-runner:latest"
	// DefaultKataRuntime is the containerd Kata 4.4+ Dragonball runtime name.
	DefaultKataRuntime = "io.containerd.kata-rs.v2"
	// DefaultKataVZRuntime is the macOS Apple Virtualization Kata runtime name.
	DefaultKataVZRuntime = "io.containerd.kata.v2"
	// DefaultSysboxRuntime is the Sysbox unprivileged container runtime name.
	DefaultSysboxRuntime = "sysbox-runc"
	// DefaultSeedVolume is the read-only Docker volume seeded with Node and Playwright.
	DefaultSeedVolume = "ci-runner-seed"
	// DefaultEphemeralSizeGB is the sparse ext4 disk size allocated inside each Kata pod.
	DefaultEphemeralSizeGB = 32
)

// RunPodSpec describes the Kata micro-VM container configuration for one spawned runner pod.
type RunPodSpec struct {
	Name            string
	Image           string
	RuntimeProfile  config.RuntimeProfile
	Runtime         string
	JITConfig       string
	Repo            string
	JobID           int64
	RunnerID        string
	SlotClass       config.SlotClass
	JobClass        config.SlotClass
	CPUs            int
	MemoryMiB       int
	AutoRemove      bool
	StopTimeout     int
	SeedVolume      string
	ScratchDir      string
	Network         string
	IPv4            string
	EgressMode      config.EgressMode
	EgressProxy     string
	RegistryMirror  string
	EphemeralSizeGB int
}

// DockerClient defines the container lifecycle operations required by the daemon.
type DockerClient interface {
	ListPods(ctx context.Context) ([]scheduler.PodState, error)
	CleanupExitedPods(ctx context.Context) error
	RunPod(ctx context.Context, spec RunPodSpec) error
	StopPod(ctx context.Context, podName string) error
	ForceRemovePod(ctx context.Context, podName string) error
}

// CommandRunner executes an external command and returns combined stdout/stderr output.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// CLIDockerClient implements DockerClient via the docker CLI.
type CLIDockerClient struct {
	Image          string
	RuntimeProfile config.RuntimeProfile
	Runtime        string
	StopTimeout    int
	runCmd         CommandRunner
}

// CLIDockerOption configures a CLIDockerClient.
type CLIDockerOption func(*CLIDockerClient)

// WithDockerImage overrides the Docker image used for newly spawned runners.
func WithDockerImage(image string) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if strings.TrimSpace(image) != "" {
			c.Image = strings.TrimSpace(image)
		}
	}
}

// WithDockerRuntimeProfile sets the runtime profile and its default OCI runtime.
func WithDockerRuntimeProfile(profile config.RuntimeProfile) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if profile.IsValid() {
			c.RuntimeProfile = profile
			c.Runtime = profile.OCIRuntime()
		}
	}
}

// WithRuntime overrides the OCI runtime (default: io.containerd.kata-rs.v2).
func WithRuntime(runtime string) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if strings.TrimSpace(runtime) != "" {
			c.Runtime = strings.TrimSpace(runtime)
		}
	}
}

// WithStopTimeout overrides the container stop timeout in seconds.
func WithStopTimeout(seconds int) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if seconds > 0 {
			c.StopTimeout = seconds
		}
	}
}

// WithCommandRunner overrides command execution (intended for unit tests).
func WithCommandRunner(fn CommandRunner) CLIDockerOption {
	return func(c *CLIDockerClient) {
		if fn != nil {
			c.runCmd = fn
		}
	}
}

// NewCLIDockerClient constructs a CLIDockerClient with Kata 4.4 defaults.
func NewCLIDockerClient(opts ...CLIDockerOption) *CLIDockerClient {
	c := &CLIDockerClient{
		Image:          DefaultRunnerImage,
		RuntimeProfile: config.RuntimeKataDragonball,
		Runtime:        DefaultKataRuntime,
		StopTimeout:    DefaultStopTimeoutSeconds,
		runCmd:         defaultCommandRunner,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = DefaultStopTimeoutSeconds
	}
	if strings.TrimSpace(c.Image) == "" {
		c.Image = DefaultRunnerImage
	}
	if !c.RuntimeProfile.IsValid() {
		c.RuntimeProfile = config.RuntimeKataDragonball
	}
	if strings.TrimSpace(c.Runtime) == "" {
		c.Runtime = c.RuntimeProfile.OCIRuntime()
	}
	if c.runCmd == nil {
		c.runCmd = defaultCommandRunner
	}
	return c
}

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// BuildRunArgs constructs docker run CLI arguments enforcing AutoRemove=false,
// StopTimeout=30, CI_CPUS, and all five ci-gate container labels.
func (c *CLIDockerClient) BuildRunArgs(spec RunPodSpec) ([]string, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return nil, errors.New("pod name must not be empty")
	}
	if strings.TrimSpace(spec.Repo) == "" {
		return nil, errors.New("pod repo must not be empty")
	}
	if strings.TrimSpace(spec.JITConfig) == "" {
		return nil, errors.New("jitconfig must not be empty")
	}

	if strings.TrimSpace(spec.IPv4) != "" && strings.TrimSpace(spec.Network) == "" {
		return nil, errors.New("pod IPv4 requires a user-defined Network")
	}

	image := strings.TrimSpace(spec.Image)
	if image == "" {
		image = c.Image
	}
	if image == "" {
		image = DefaultRunnerImage
	}

	stopTimeout := spec.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = c.StopTimeout
	}
	if stopTimeout <= 0 {
		stopTimeout = DefaultStopTimeoutSeconds
	}

	runnerID := strings.TrimSpace(spec.RunnerID)
	if runnerID == "" {
		runnerID = spec.Name
	}

	jobClass := spec.JobClass
	if jobClass == "" {
		jobClass = spec.SlotClass
	}

	profile := spec.RuntimeProfile
	if profile == "" {
		profile = c.RuntimeProfile
	}
	if profile == "" {
		profile = config.RuntimeKataDragonball
	}
	if !profile.IsValid() {
		return nil, fmt.Errorf("invalid runtime profile %q", profile)
	}

	clientProfile := c.RuntimeProfile
	if clientProfile == "" {
		clientProfile = config.RuntimeKataDragonball
	}

	runtimeName := strings.TrimSpace(spec.Runtime)
	if runtimeName == "" {
		if spec.RuntimeProfile != "" && spec.RuntimeProfile != clientProfile {
			runtimeName = spec.RuntimeProfile.OCIRuntime()
		} else if strings.TrimSpace(c.Runtime) != "" {
			runtimeName = strings.TrimSpace(c.Runtime)
		} else {
			runtimeName = profile.OCIRuntime()
		}
	}

	seedVolume := strings.TrimSpace(spec.SeedVolume)
	if seedVolume == "" {
		seedVolume = DefaultSeedVolume
	}

	ephemeralGB := spec.EphemeralSizeGB
	if ephemeralGB <= 0 {
		ephemeralGB = DefaultEphemeralSizeGB
	}

	args := []string{
		"run",
		"--detach",
		"--runtime", runtimeName,
		"--name", spec.Name,
		"--stop-timeout", strconv.Itoa(stopTimeout),
	}
	if profile != config.RuntimeSysbox {
		args = append(args,
			"--cap-add=ALL",
			"--security-opt", "seccomp=unconfined",
			"--security-opt", "apparmor=unconfined",
			"--device-cgroup-rule", "b 7:* rwm",
			"--device-cgroup-rule", "c 10:237 rwm",
		)
	}
	args = append(args, "--sysctl", "net.ipv4.ip_forward=1")
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if spec.MemoryMiB > 0 {
		args = append(args, "--memory", fmt.Sprintf("%dm", spec.MemoryMiB))
	}
	egressMode := spec.EgressMode
	if egressMode == "" {
		egressMode = config.EgressModeAllowlist
	}
	netName := strings.TrimSpace(spec.Network)
	if egressMode == config.EgressModeDirect && netName == "" {
		netName = network.DirectBridgeName
	}
	if netName != "" {
		args = append(args, "--network", netName)
	}
	if ip := strings.TrimSpace(spec.IPv4); ip != "" {
		args = append(args, "--ip", ip)
	}

	args = append(args,
		"--label", fmt.Sprintf("%s=%s", LabelRunnerID, runnerID),
		"--label", fmt.Sprintf("%s=%s", LabelSlotClass, spec.SlotClass),
		"--label", fmt.Sprintf("%s=%s", LabelJobClass, jobClass),
		"--label", fmt.Sprintf("%s=%s", LabelRepo, spec.Repo),
		"--label", fmt.Sprintf("%s=%d", LabelJobID, spec.JobID),
		"--env", fmt.Sprintf("CI_RUNTIME_PROFILE=%s", profile),
		"--env", fmt.Sprintf("JITCONFIG=%s", spec.JITConfig),
		"--env", fmt.Sprintf("CI_CPUS=%d", spec.CPUs),
		"--env", fmt.Sprintf("CI_REPO=%s", spec.Repo),
		"--env", fmt.Sprintf("EPHEMERAL_SIZE_GB=%d", ephemeralGB),
		"--env", fmt.Sprintf("EGRESS_MODE=%s", egressMode),
	)
	if egressMode != config.EgressModeDirect {
		if proxy := strings.TrimSpace(spec.EgressProxy); proxy != "" {
			args = append(args, "--env", fmt.Sprintf("CI_EGRESS_PROXY=%s", proxy))
		}
	}
	if mirror := strings.TrimSpace(spec.RegistryMirror); mirror != "" {
		args = append(args, "--env", fmt.Sprintf("CI_REGISTRY_MIRROR=%s", mirror))
	}
	args = append(args,
		"--volume", fmt.Sprintf("%s:/mnt/seed:ro", seedVolume),
	)
	if scratch := strings.TrimSpace(spec.ScratchDir); scratch != "" {
		args = append(args, "--volume", fmt.Sprintf("%s:/mnt/pod-scratch:rw", scratch))
	}
	args = append(args, image)
	return args, nil
}

// DirectFirewallReadyPath is the tmpfs readiness marker written by ci-gate-firewall.service
// after installing all cidirect0 IPv4 and IPv6 firewall rules.
var DirectFirewallReadyPath = "/run/ci-gate-firewall/cidirect0.ready"

// DirectFirewallReadyMaxAge is the maximum allowed age of the tmpfs readiness marker
// refreshed every 60s by ci-gate-firewall.timer.
var DirectFirewallReadyMaxAge = 3 * time.Minute

func isIptablesUnavailable(out []byte, err error) bool {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrPermission) {
		return true
	}
	combined := strings.ToLower(strings.TrimSpace(string(out)) + " " + err.Error())
	return strings.Contains(combined, "executable file not found") ||
		strings.Contains(combined, "permission denied") ||
		strings.Contains(combined, "you must be root") ||
		strings.Contains(combined, "operation not permitted")
}

func verifyDirectFirewallReadyMarker(markerPath string) error {
	return verifyDirectFirewallReadyMarkerAt(markerPath, time.Now())
}

func verifyDirectFirewallReadyMarkerAt(markerPath string, now time.Time) error {
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		return fmt.Errorf(
			"direct egress blocked: %s firewall readiness marker %s is unavailable (%v); run sudo ci-gate setup --install-firewall",
			network.DirectBridgeName,
			markerPath,
			err,
		)
	}
	hasReady := false
	var ts int64
	hasTS := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == "cidirect0=ready" {
			hasReady = true
			continue
		}
		if val, ok := strings.CutPrefix(trimmed, "timestamp="); ok {
			parsed, parseErr := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
			if parseErr != nil || parsed <= 0 {
				return fmt.Errorf(
					"direct egress blocked: %s firewall readiness marker %s has invalid timestamp; run sudo ci-gate setup --install-firewall",
					network.DirectBridgeName,
					markerPath,
				)
			}
			ts = parsed
			hasTS = true
		}
	}
	if !hasReady || !hasTS {
		return fmt.Errorf(
			"direct egress blocked: %s firewall readiness marker %s has invalid content; run sudo ci-gate setup --install-firewall",
			network.DirectBridgeName,
			markerPath,
		)
	}
	age := now.Sub(time.Unix(ts, 0))
	if age > DirectFirewallReadyMaxAge || age < -time.Minute {
		return fmt.Errorf(
			"direct egress blocked: %s firewall readiness marker %s is stale (age=%s, max=%s); run sudo ci-gate setup --install-firewall",
			network.DirectBridgeName,
			markerPath,
			age.Round(time.Second),
			DirectFirewallReadyMaxAge,
		)
	}
	return nil
}

// CheckDirectEgressReady verifies that the cidirect0 Docker network and active
// IPv4/IPv6 firewall rules exist before spawning a pod in direct egress mode.
// Because ci-gate runs unprivileged without CAP_NET_ADMIN or host networking,
// when iptables is unavailable or lacks privileges it falls back to verifying
// DirectFirewallReadyPath (managed by ci-gate-firewall.service with PartOf=docker.service).
func CheckDirectEgressReady(ctx context.Context, runCmd CommandRunner) error {
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	if out, err := runCmd(ctx, "docker", "network", "inspect", network.DirectBridgeName); err != nil {
		return fmt.Errorf(
			"direct egress requires Docker network %s; create it via docker compose and run ci-gate setup --install-firewall: %w (%s)",
			network.DirectBridgeName,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	v4In, err := runCmd(ctx, "iptables", "-S", "CI-GATE-INPUT")
	if err != nil {
		if isIptablesUnavailable(v4In, err) {
			return verifyDirectFirewallReadyMarker(DirectFirewallReadyPath)
		}
		return fmt.Errorf("inspect IPv4 CI-GATE-INPUT for %s failed; run ci-gate setup --install-firewall: %w (%s)", network.DirectBridgeName, err, strings.TrimSpace(string(v4In)))
	}
	v4User, err := runCmd(ctx, "iptables", "-S", "DOCKER-USER")
	if err != nil {
		if isIptablesUnavailable(v4User, err) {
			return verifyDirectFirewallReadyMarker(DirectFirewallReadyPath)
		}
		return fmt.Errorf("inspect IPv4 DOCKER-USER for %s failed; run ci-gate setup --install-firewall: %w (%s)", network.DirectBridgeName, err, strings.TrimSpace(string(v4User)))
	}
	v6In, err := runCmd(ctx, "ip6tables", "-S", "CI-GATE-INPUT")
	if err != nil {
		if isIptablesUnavailable(v6In, err) {
			return verifyDirectFirewallReadyMarker(DirectFirewallReadyPath)
		}
		return fmt.Errorf("inspect IPv6 CI-GATE-INPUT for %s failed; run ci-gate setup --install-firewall: %w (%s)", network.DirectBridgeName, err, strings.TrimSpace(string(v6In)))
	}
	v6User, err := runCmd(ctx, "ip6tables", "-S", "DOCKER-USER")
	if err != nil {
		if isIptablesUnavailable(v6User, err) {
			return verifyDirectFirewallReadyMarker(DirectFirewallReadyPath)
		}
		return fmt.Errorf("inspect IPv6 DOCKER-USER for %s failed; run ci-gate setup --install-firewall: %w (%s)", network.DirectBridgeName, err, strings.TrimSpace(string(v6User)))
	}

	if err := network.ValidateDirectFirewallRules(string(v4In), string(v4User), string(v6In), string(v6User)); err != nil {
		return fmt.Errorf("direct egress blocked (%v); run ci-gate setup --install-firewall to install %s firewall rules", err, network.DirectBridgeName)
	}
	return nil
}

// RunPod starts a runner container with AutoRemove disabled.
func (c *CLIDockerClient) RunPod(ctx context.Context, spec RunPodSpec) error {
	spec.AutoRemove = false
	args, err := c.BuildRunArgs(spec)
	if err != nil {
		return err
	}
	out, err := c.runCmd(ctx, "docker", args...)
	if err != nil {
		return fmt.Errorf("docker run %q: %w (%s)", spec.Name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ListPods lists currently running ci-gate containers, excluding exited containers.
func (c *CLIDockerClient) ListPods(ctx context.Context) ([]scheduler.PodState, error) {
	args := []string{
		"ps",
		"--no-trunc",
		"--filter", "status=running",
		"--filter", fmt.Sprintf("label=%s", LabelSlotClass),
		"--format", "{{json .}}",
	}
	out, err := c.runCmd(ctx, "docker", args...)
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return parseDockerPSLines(out)
}

// StopPod sends SIGTERM with the configured StopTimeout (30s) and removes the stopped container.
func (c *CLIDockerClient) StopPod(ctx context.Context, podName string) error {
	if strings.TrimSpace(podName) == "" {
		return errors.New("pod name must not be empty")
	}
	stopTimeout := c.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = DefaultStopTimeoutSeconds
	}
	out, err := c.runCmd(ctx, "docker", "stop", "--time", strconv.Itoa(stopTimeout), podName)
	if err != nil && !isNoSuchContainer(string(out), err) {
		return fmt.Errorf("docker stop %q: %w (%s)", podName, err, strings.TrimSpace(string(out)))
	}

	rmOut, rmErr := c.runCmd(ctx, "docker", "rm", "--force", podName)
	if rmErr != nil && !isNoSuchContainer(string(rmOut), rmErr) {
		return fmt.Errorf("docker rm %q: %w (%s)", podName, rmErr, strings.TrimSpace(string(rmOut)))
	}
	return nil
}

// ForceRemovePod forcefully removes a hung runner container.
func (c *CLIDockerClient) ForceRemovePod(ctx context.Context, podName string) error {
	if strings.TrimSpace(podName) == "" {
		return errors.New("pod name must not be empty")
	}
	out, err := c.runCmd(ctx, "docker", "rm", "--force", podName)
	if err != nil && !isNoSuchContainer(string(out), err) {
		return fmt.Errorf("docker rm -f %q: %w (%s)", podName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CleanupExitedPods removes stopped (exited or dead) ci-gate runner containers
// along with their anonymous volumes.
func (c *CLIDockerClient) CleanupExitedPods(ctx context.Context) error {
	args := []string{
		"ps",
		"--all",
		"--no-trunc",
		"--filter", "status=exited",
		"--filter", "status=dead",
		"--filter", fmt.Sprintf("label=%s", LabelSlotClass),
		"--format", "{{json .}}",
	}
	out, err := c.runCmd(ctx, "docker", args...)
	if err != nil {
		return fmt.Errorf("docker ps exited: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	names, err := parseStoppedContainerNames(out)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		rmOut, rmErr := c.runCmd(ctx, "docker", "rm", "--volumes", name)
		if rmErr != nil && !isNoSuchContainer(string(rmOut), rmErr) {
			errs = append(errs, fmt.Errorf("docker rm --volumes %q: %w (%s)", name, rmErr, strings.TrimSpace(string(rmOut))))
		}
	}
	return errors.Join(errs...)
}

type dockerPSLine struct {
	Names     string `json:"Names"`
	State     string `json:"State"`
	Status    string `json:"Status"`
	CreatedAt string `json:"CreatedAt"`
	Labels    string `json:"Labels"`
}

func parseDockerPSLines(raw []byte) ([]scheduler.PodState, error) {
	pods := make([]scheduler.PodState, 0)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var item dockerPSLine
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			return nil, fmt.Errorf("parse docker ps json line: %w", err)
		}
		if !isRunningState(item.State, item.Status) {
			continue
		}

		labels := parseDockerLabels(item.Labels)
		name := strings.TrimPrefix(strings.Split(item.Names, ",")[0], "/")
		if name == "" {
			continue
		}

		runnerName := labels[LabelRunnerID]
		if runnerName == "" {
			runnerName = name
		}

		jobID, _ := strconv.ParseInt(labels[LabelJobID], 10, 64)
		slotClass := config.SlotClass(labels[LabelSlotClass])
		jobClass := config.SlotClass(labels[LabelJobClass])
		if jobClass == "" {
			jobClass = slotClass
		}

		createdAt := parseDockerTime(item.CreatedAt)

		pods = append(pods, scheduler.PodState{
			Name:       name,
			Repo:       labels[LabelRepo],
			RunnerName: runnerName,
			JobID:      jobID,
			SlotClass:  slotClass,
			JobClass:   jobClass,
			CreatedAt:  createdAt,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan docker ps output: %w", err)
	}
	return pods, nil
}

func isRunningState(state, status string) bool {
	if strings.TrimSpace(state) != "" {
		return strings.EqualFold(strings.TrimSpace(state), "running")
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(status)), "up ")
}

func isStoppedState(state, status string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	if s != "" {
		return s == "exited" || s == "dead"
	}
	st := strings.ToLower(strings.TrimSpace(status))
	return strings.HasPrefix(st, "exited") || strings.HasPrefix(st, "dead")
}

func parseStoppedContainerNames(raw []byte) ([]string, error) {
	names := make([]string, 0)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var item dockerPSLine
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			return nil, fmt.Errorf("parse docker ps json line: %w", err)
		}
		if !isStoppedState(item.State, item.Status) {
			continue
		}
		name := strings.TrimPrefix(strings.Split(item.Names, ",")[0], "/")
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan docker ps output: %w", err)
	}
	return names, nil
}

func parseDockerLabels(raw string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func parseDockerTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700 -0700",
		"2006-01-02 15:04:05 +0000 UTC",
		time.RFC3339Nano,
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func isNoSuchContainer(output string, err error) bool {
	msg := strings.ToLower(output + " " + err.Error())
	return strings.Contains(msg, "no such container") || strings.Contains(msg, "is not running")
}

func repoSlug(repo string) string {
	return strings.ReplaceAll(strings.TrimSpace(repo), "/", "-")
}
