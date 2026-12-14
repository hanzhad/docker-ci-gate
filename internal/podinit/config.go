package podinit

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultNoProxy bypasses the egress proxy for loopback and pod/inner-docker CIDRs.
	DefaultNoProxy = "localhost,127.0.0.1,::1,.localhost,10.249.0.0/16,10.250.0.0/16"

	DefaultEphemeralSizeGB   = 32
	DefaultRunnerUID         = 1001
	DefaultRunnerGID         = 1001
	DefaultScratchDir        = "/mnt/pod-scratch"
	DefaultEphemeralDir      = "/mnt/ephemeral"
	DefaultSeedDir           = "/mnt/seed"
	DefaultToolcacheDir      = "/opt/hostedtoolcache"
	DefaultPlaywrightDir     = "/opt/ms-playwright"
	DefaultDockerPublicSock  = "/var/run/docker.sock"
	DefaultDockerInternalDir = "/run/docker-internal"
	DefaultRunnerHome        = "/home/runner"
	DefaultRunnerBin         = "/home/runner/actions-runner/bin/Runner.Listener"
)

// PodConfig holds runtime settings for ci-pod-init inside a runner pod.
type PodConfig struct {
	RuntimeProfile    string
	EgressProxy       string
	RegistryMirror    string
	NoProxy           string
	EphemeralSizeGB   int
	CPUs              int
	Repo              string
	JITConfig         string
	RunnerUID         int
	RunnerGID         int
	ScratchDir        string
	EphemeralDir      string
	SeedDir           string
	ToolcacheDir      string
	PlaywrightDir     string
	DockerPublicSock  string
	DockerInternalDir string
	RunnerHome        string
	RunnerBin         string
}

// ConfigFromEnv builds PodConfig from environment variables with v2 defaults.
func ConfigFromEnv(getenv func(string) string) PodConfig {
	ephemeralGB := DefaultEphemeralSizeGB
	if raw := strings.TrimSpace(getenv("EPHEMERAL_SIZE_GB")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 && v <= 512 {
			ephemeralGB = v
		}
	}
	cpus := 2
	if raw := strings.TrimSpace(getenv("CI_CPUS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 1 {
			cpus = v
		}
	}
	noProxy := strings.TrimSpace(getenv("NO_PROXY"))
	if noProxy == "" {
		noProxy = DefaultNoProxy
	}
	runtimeProfile := strings.TrimSpace(getenv("CI_RUNTIME_PROFILE"))
	if runtimeProfile == "" {
		runtimeProfile = "kata-dragonball"
	}
	return PodConfig{
		RuntimeProfile:    runtimeProfile,
		EgressProxy:       strings.TrimSpace(getenv("CI_EGRESS_PROXY")),
		RegistryMirror:    strings.TrimSpace(getenv("CI_REGISTRY_MIRROR")),
		NoProxy:           noProxy,
		EphemeralSizeGB:   ephemeralGB,
		CPUs:              cpus,
		Repo:              strings.TrimSpace(getenv("CI_REPO")),
		JITConfig:         strings.TrimSpace(getenv("JITCONFIG")),
		RunnerUID:         DefaultRunnerUID,
		RunnerGID:         DefaultRunnerGID,
		ScratchDir:        DefaultScratchDir,
		EphemeralDir:      DefaultEphemeralDir,
		SeedDir:           DefaultSeedDir,
		ToolcacheDir:      DefaultToolcacheDir,
		PlaywrightDir:     DefaultPlaywrightDir,
		DockerPublicSock:  DefaultDockerPublicSock,
		DockerInternalDir: DefaultDockerInternalDir,
		RunnerHome:        DefaultRunnerHome,
		RunnerBin:         DefaultRunnerBin,
	}
}

// DockerInternalSock returns the private root-only dockerd socket path.
func (c PodConfig) DockerInternalSock() string {
	dir := c.DockerInternalDir
	if dir == "" {
		dir = DefaultDockerInternalDir
	}
	return filepath.Join(dir, "docker.sock")
}

// ProxyEnv returns proxy environment variables for the runner and child jobs.
func ProxyEnv(cfg PodConfig) []string {
	if cfg.EgressProxy == "" {
		return nil
	}
	noProxy := cfg.NoProxy
	if noProxy == "" {
		noProxy = DefaultNoProxy
	}
	return []string{
		"HTTP_PROXY=" + cfg.EgressProxy,
		"HTTPS_PROXY=" + cfg.EgressProxy,
		"http_proxy=" + cfg.EgressProxy,
		"https_proxy=" + cfg.EgressProxy,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
		"NODE_USE_ENV_PROXY=1",
	}
}

type daemonAddrPool struct {
	Base string `json:"base"`
	Size int    `json:"size"`
}

type daemonProxies struct {
	HTTPProxy  string `json:"http-proxy,omitempty"`
	HTTPSProxy string `json:"https-proxy,omitempty"`
	NoProxy    string `json:"no-proxy,omitempty"`
}

type dockerDaemonConfig struct {
	DataRoot            string           `json:"data-root"`
	ExecOpts            []string         `json:"exec-opts"`
	BIP                 string           `json:"bip"`
	DefaultAddressPools []daemonAddrPool `json:"default-address-pools"`
	Proxies             *daemonProxies   `json:"proxies,omitempty"`
	RegistryMirrors     []string         `json:"registry-mirrors,omitempty"`
}

// RenderDockerDaemonJSON builds /etc/docker/daemon.json for inner dockerd
// with cgroupfs driver, isolated 10.250.0.0/16 IPAM, hyphenated proxy keys,
// and optional pull-through registry mirror.
func RenderDockerDaemonJSON(cfg PodConfig) ([]byte, error) {
	eph := cfg.EphemeralDir
	if eph == "" {
		eph = DefaultEphemeralDir
	}
	dc := dockerDaemonConfig{
		DataRoot: filepath.Join(eph, "docker"),
		ExecOpts: []string{"native.cgroupdriver=cgroupfs"},
		BIP:      "10.250.0.1/24",
		DefaultAddressPools: []daemonAddrPool{
			{Base: "10.250.128.0/17", Size: 24},
		},
	}
	if cfg.EgressProxy != "" {
		noProxy := cfg.NoProxy
		if noProxy == "" {
			noProxy = DefaultNoProxy
		}
		dc.Proxies = &daemonProxies{
			HTTPProxy:  cfg.EgressProxy,
			HTTPSProxy: cfg.EgressProxy,
			NoProxy:    noProxy,
		}
	}
	if cfg.RegistryMirror != "" {
		dc.RegistryMirrors = []string{cfg.RegistryMirror}
	}
	raw, err := json.MarshalIndent(dc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// RenderDockerClientConfigJSON builds ~/.docker/config.json proxy settings for builds and containers.
func RenderDockerClientConfigJSON(cfg PodConfig) ([]byte, error) {
	doc := map[string]any{}
	if cfg.EgressProxy != "" {
		noProxy := cfg.NoProxy
		if noProxy == "" {
			noProxy = DefaultNoProxy
		}
		doc["proxies"] = map[string]any{
			"default": map[string]string{
				"httpProxy":  cfg.EgressProxy,
				"httpsProxy": cfg.EgressProxy,
				"noProxy":    noProxy,
			},
		}
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// RenderAptProxyConf builds /etc/apt/apt.conf.d/99proxy.
func RenderAptProxyConf(proxyURL string) string {
	p := strings.TrimSpace(proxyURL)
	if p == "" {
		return ""
	}
	return fmt.Sprintf("Acquire::http::Proxy %q;\nAcquire::https::Proxy %q;\n", p, p)
}

// RenderSudoersProxyConf preserves proxy variables across sudo apt-get invocations.
func RenderSudoersProxyConf() string {
	return "Defaults env_keep += \"HTTP_PROXY HTTPS_PROXY http_proxy https_proxy NO_PROXY no_proxy NODE_USE_ENV_PROXY\"\n"
}
