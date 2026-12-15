package podinit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// PrepareRuntime prepares pod filesystems, seed overlays, and cgroups for the configured profile.
var PrepareRuntime = defaultPrepareRuntime

// EnsureEphemeralDir creates cfg.EphemeralDir without mounting an ext4 loopback image.
func EnsureEphemeralDir(cfg PodConfig) error {
	if err := os.MkdirAll(cfg.EphemeralDir, 0o755); err != nil {
		return fmt.Errorf("mkdir ephemeral dir: %w", err)
	}
	return nil
}

func validateRuntimeProfile(profile string) error {
	switch profile {
	case "", "kata-dragonball", "kata-vz", "sysbox":
		return nil
	default:
		return fmt.Errorf("unknown runtime profile %q", profile)
	}
}

func defaultPrepareRuntime(_ context.Context, cfg PodConfig) error {
	return prepareRuntimeWith(
		cfg,
		PrepareKataFS,
		SetupEphemeralExt4,
		EnsureEphemeralDir,
		MountSeedOverlays,
		EvacuateCgroupsForProfile,
	)
}

func prepareRuntimeWith(
	cfg PodConfig,
	prepareKataFS func() error,
	setupEphemeralExt4 func(PodConfig) error,
	ensureEphemeralDir func(PodConfig) error,
	mountSeedOverlays func(PodConfig) error,
	evacuateCgroups func(string) error,
) error {
	if err := validateRuntimeProfile(cfg.RuntimeProfile); err != nil {
		return err
	}
	if cfg.RuntimeProfile == "sysbox" {
		if err := ensureEphemeralDir(cfg); err != nil {
			return fmt.Errorf("ensure ephemeral dir: %w", err)
		}
	} else {
		if err := prepareKataFS(); err != nil {
			return fmt.Errorf("prepare kata fs: %w", err)
		}
		if err := setupEphemeralExt4(cfg); err != nil {
			return fmt.Errorf("setup ephemeral ext4: %w", err)
		}
	}
	if err := mountSeedOverlays(cfg); err != nil {
		return fmt.Errorf("mount seed overlays: %w", err)
	}
	if err := evacuateCgroups(cfg.RuntimeProfile); err != nil {
		return fmt.Errorf("evacuate cgroups: %w", err)
	}
	return nil
}

// Run prepares the runner pod under tini PID 1, opens the lazy
// docker.sock proxy, and runs Runner.Listener as the unprivileged runner user.
func Run(ctx context.Context, cfg PodConfig) error {
	if strings.TrimSpace(cfg.JITConfig) == "" {
		return errors.New("JITCONFIG must not be empty")
	}
	if err := validateRuntimeProfile(cfg.RuntimeProfile); err != nil {
		return err
	}

	if err := PrepareRuntime(ctx, cfg); err != nil {
		return err
	}
	if err := WriteProxyConfigs(cfg); err != nil {
		return fmt.Errorf("write proxy configs: %w", err)
	}

	stopDNS, err := configurePodDNS(ctx, cfg, "/etc/resolv.conf", startLocalNXDomainDNS)
	if err != nil {
		return fmt.Errorf("configure pod DNS: %w", err)
	}
	defer stopDNS()

	fmt.Fprint(os.Stderr, StartupBanner(cfg))

	proxy := &LazyDockerProxy{
		PublicSock:   cfg.DockerPublicSock,
		InternalSock: cfg.DockerInternalSock(),
		OwnerUID:     0,
		OwnerGID:     cfg.RunnerGID,
	}
	if err := proxy.Start(ctx); err != nil {
		return fmt.Errorf("start lazy docker proxy: %w", err)
	}
	defer func() { _ = proxy.Close() }()

	if err := stageGitSeed(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "ci-pod-init: warning: stage git-seed: %v\n", err)
	}

	return runRunnerListener(ctx, cfg)
}

// WriteProxyConfigs writes daemon.json, apt proxy config, sudoers env_keep,
// and the runner's ~/.docker/config.json.
func WriteProxyConfigs(cfg PodConfig) error {
	daemonJSON, err := RenderDockerDaemonJSON(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll("/etc/docker", 0o755); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/docker/daemon.json", daemonJSON, 0o644); err != nil {
		return err
	}

	if !cfg.isDirectEgress() && cfg.EgressProxy != "" {
		if err := os.MkdirAll("/etc/apt/apt.conf.d", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile("/etc/apt/apt.conf.d/99proxy", []byte(RenderAptProxyConf(cfg.EgressProxy)), 0o644); err != nil {
			return err
		}
		if err := os.MkdirAll("/etc/sudoers.d", 0o750); err == nil {
			_ = os.WriteFile("/etc/sudoers.d/ci-proxy", []byte(RenderSudoersProxyConf()), 0o440)
		}
	}

	clientJSON, err := RenderDockerClientConfigJSON(cfg)
	if err != nil {
		return err
	}
	dockerDir := filepath.Join(cfg.RunnerHome, ".docker")
	if err := os.MkdirAll(dockerDir, 0o755); err != nil {
		return err
	}
	cfgPath := filepath.Join(dockerDir, "config.json")
	if err := os.WriteFile(cfgPath, clientJSON, 0o644); err != nil {
		return err
	}
	_ = ChownSocket(dockerDir, cfg.RunnerUID, cfg.RunnerGID)
	_ = ChownSocket(cfgPath, cfg.RunnerUID, cfg.RunnerGID)
	return nil
}

func configurePodDNS(
	ctx context.Context,
	cfg PodConfig,
	resolvPath string,
	startDNS func(context.Context) func(),
) (func(), error) {
	if cfg.isDirectEgress() {
		if err := os.WriteFile(resolvPath, []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0o644); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if startDNS == nil {
		startDNS = startLocalNXDomainDNS
	}
	stop := startDNS(ctx)
	if stop == nil {
		stop = func() {}
	}
	if err := os.WriteFile(resolvPath, []byte("nameserver 127.0.0.1\n"), 0o644); err != nil {
		stop()
		return nil, err
	}
	return stop, nil
}

func startLocalNXDomainDNS(ctx context.Context) func() {
	if _, err := exec.LookPath("dnsmasq"); err != nil {
		return func() {}
	}
	cmd := exec.CommandContext(ctx, "dnsmasq",
		"--no-resolv",
		"--address=/#/",
		"--listen-address=127.0.0.1",
		"--bind-interfaces",
		"--keep-in-foreground",
	)
	if err := cmd.Start(); err != nil {
		return func() {}
	}
	_ = os.WriteFile("/etc/resolv.conf", []byte("nameserver 127.0.0.1\n"), 0o644)
	return func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		_ = cmd.Wait()
	}
}

func stageGitSeed(cfg PodConfig) error {
	seedSrc := filepath.Join(cfg.ScratchDir, "git-seed")
	if _, err := os.Stat(filepath.Join(seedSrc, "HEAD")); err != nil {
		return nil
	}
	_, repoName, ok := strings.Cut(cfg.Repo, "/")
	if !ok || repoName == "" || strings.Contains(repoName, "/") || repoName == ".." || repoName == "." {
		return nil
	}
	workGit := filepath.Join(cfg.RunnerHome, "actions-runner", "_work", repoName, repoName, ".git")
	if err := os.MkdirAll(filepath.Dir(workGit), 0o755); err != nil {
		return err
	}
	if out, err := exec.Command("cp", "-a", seedSrc, workGit).CombinedOutput(); err != nil {
		return fmt.Errorf("copy git-seed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	_ = exec.Command("git", "-C", filepath.Dir(workGit), "config", "--bool", "core.bare", "false").Run()
	_ = exec.Command("chown", "-R", fmt.Sprintf("%d:%d", cfg.RunnerUID, cfg.RunnerGID), filepath.Join(cfg.RunnerHome, "actions-runner", "_work")).Run()
	return nil
}

func runRunnerListener(ctx context.Context, cfg PodConfig) error {
	cmd := exec.Command(cfg.RunnerBin, "run", "--jitconfig", cfg.JITConfig)
	cmd.Dir = filepath.Dir(filepath.Dir(cfg.RunnerBin))
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = RunnerCredential(cfg.RunnerUID, cfg.RunnerGID)

	cmd.Env = RunnerEnv(cfg, os.Environ())

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Runner.Listener: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		return <-done
	}
}
