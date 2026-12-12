package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ClassLittle = "little"
	ClassBig    = "big"
	ClassMega   = "mega"
)

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// Paths holds XDG directories for ci-gate configuration, state, cache, and data.
type Paths struct {
	ConfigDir    string
	StateDir     string
	CacheDir     string
	DataDir      string
	ConfigFile   string
	APITokenFile string
}

// ResolvePaths computes XDG paths from environment variables and user home.
func ResolvePaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return ResolvePathsFrom(home, os.Getenv), nil
}

// ResolvePathsFrom computes XDG paths using an explicit home directory and env lookup.
func ResolvePathsFrom(home string, getenv func(string) string) Paths {
	xdgOr := func(key string, parts ...string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return filepath.Join(v, "ci-gate")
		}
		all := append([]string{home}, parts...)
		all = append(all, "ci-gate")
		return filepath.Join(all...)
	}

	cfgDir := xdgOr("XDG_CONFIG_HOME", ".config")
	stateDir := xdgOr("XDG_STATE_HOME", ".local", "state")
	cacheDir := xdgOr("XDG_CACHE_HOME", ".cache")
	dataDir := xdgOr("XDG_DATA_HOME", ".local", "share")

	cfgFile := strings.TrimSpace(getenv("CI_GATE_CONFIG"))
	if cfgFile == "" {
		cfgFile = filepath.Join(cfgDir, "config.yaml")
	}

	return Paths{
		ConfigDir:    cfgDir,
		StateDir:     stateDir,
		CacheDir:     cacheDir,
		DataDir:      dataDir,
		ConfigFile:   cfgFile,
		APITokenFile: filepath.Join(stateDir, "api.token"),
	}
}

// SlotClassConfig describes capacity and limits for one runner slot class.
type SlotClassConfig struct {
	Count          int `yaml:"count"`
	MemoryMiB      int `yaml:"memory_mib"`
	CPUs           int `yaml:"cpus"`
	MaxBusySeconds int `yaml:"max_busy_seconds"`
}

// SlotsConfig holds the three fixed runner classes.
type SlotsConfig struct {
	Little SlotClassConfig `yaml:"little"`
	Big    SlotClassConfig `yaml:"big"`
	Mega   SlotClassConfig `yaml:"mega"`
}

// BudgetConfig defines daily job limits.
type BudgetConfig struct {
	DailyJobs int `yaml:"daily_jobs"`
}

// Config is the root configuration for ci-gate v2.
type Config struct {
	HostName           string            `yaml:"host_name"`
	Repos              []string          `yaml:"repos"`
	Slots              SlotsConfig       `yaml:"slots"`
	LabelAliases       map[string]string `yaml:"label_aliases"`
	ExtraLabels        []string          `yaml:"extra_labels"`
	MemoryFloorMiB     int               `yaml:"memory_floor_mb"`
	MaxLoadAvg         float64           `yaml:"max_loadavg"`
	PollIntervalSec    int               `yaml:"poll_interval_seconds"`
	StealAfterSec      int               `yaml:"steal_after_seconds"`
	BootGraceSec       int               `yaml:"boot_grace_seconds"`
	ClaimTimeoutSec    int               `yaml:"claim_timeout_seconds"`
	RegistryCacheCapGB int               `yaml:"registry_cache_cap_gb"`
	Budget             BudgetConfig      `yaml:"budget"`
	TCPListenAddr      string            `yaml:"tcp_listen_addr"`
	UnixSocketPath     string            `yaml:"unix_socket_path"`
	PATDir             string            `yaml:"pat_dir"`
}

// DefaultLabelAliases returns the built-in v1 compatibility label map.
func DefaultLabelAliases() map[string]string {
	return map[string]string{
		"local-docker-light": ClassLittle,
		"local-docker":       ClassBig,
		"local-docker-mega":  ClassMega,
	}
}

// Default returns a valid baseline configuration for WSL2 Kata MVP.
func Default() Config {
	return Config{
		HostName: "local",
		Slots: SlotsConfig{
			Little: SlotClassConfig{
				Count:          2,
				MemoryMiB:      4096,
				CPUs:           2,
				MaxBusySeconds: 3600,
			},
			Big: SlotClassConfig{
				Count:          1,
				MemoryMiB:      8192,
				CPUs:           4,
				MaxBusySeconds: 7200,
			},
			Mega: SlotClassConfig{
				Count:          0,
				MemoryMiB:      16384,
				CPUs:           6,
				MaxBusySeconds: 21600,
			},
		},
		LabelAliases:       DefaultLabelAliases(),
		MemoryFloorMiB:     4096,
		MaxLoadAvg:         12.0,
		PollIntervalSec:    15,
		StealAfterSec:      30,
		BootGraceSec:       90,
		ClaimTimeoutSec:    120,
		RegistryCacheCapGB: 5,
		Budget: BudgetConfig{
			DailyJobs: 200,
		},
		TCPListenAddr:  "127.0.0.1:47291",
		UnixSocketPath: "/run/gate/api.sock",
		PATDir:         "/run/gate/pat.d",
	}
}

// Load reads YAML configuration from path and applies defaults.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	return Parse(data)
}

// Parse decodes YAML bytes over Default() and validates the result.
func Parse(data []byte) (Config, error) {
	cfg := Default()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config yaml: %w", err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ApplyDefaults fills omitted alias entries and empty runtime paths.
func (c *Config) ApplyDefaults() {
	def := Default()
	if c.HostName == "" {
		c.HostName = def.HostName
	}
	if c.LabelAliases == nil {
		c.LabelAliases = DefaultLabelAliases()
	} else {
		for k, v := range DefaultLabelAliases() {
			if _, exists := c.LabelAliases[k]; !exists {
				c.LabelAliases[k] = v
			}
		}
	}
	if c.Slots.Little.MemoryMiB == 0 {
		c.Slots.Little.MemoryMiB = def.Slots.Little.MemoryMiB
	}
	if c.Slots.Little.CPUs == 0 {
		c.Slots.Little.CPUs = def.Slots.Little.CPUs
	}
	if c.Slots.Little.MaxBusySeconds == 0 {
		c.Slots.Little.MaxBusySeconds = def.Slots.Little.MaxBusySeconds
	}
	if c.Slots.Big.MemoryMiB == 0 {
		c.Slots.Big.MemoryMiB = def.Slots.Big.MemoryMiB
	}
	if c.Slots.Big.CPUs == 0 {
		c.Slots.Big.CPUs = def.Slots.Big.CPUs
	}
	if c.Slots.Big.MaxBusySeconds == 0 {
		c.Slots.Big.MaxBusySeconds = def.Slots.Big.MaxBusySeconds
	}
	if c.Slots.Mega.MemoryMiB == 0 {
		c.Slots.Mega.MemoryMiB = def.Slots.Mega.MemoryMiB
	}
	if c.Slots.Mega.CPUs == 0 {
		c.Slots.Mega.CPUs = def.Slots.Mega.CPUs
	}
	if c.Slots.Mega.MaxBusySeconds == 0 {
		c.Slots.Mega.MaxBusySeconds = def.Slots.Mega.MaxBusySeconds
	}
	if c.PollIntervalSec == 0 {
		c.PollIntervalSec = def.PollIntervalSec
	}
	if c.StealAfterSec == 0 {
		c.StealAfterSec = def.StealAfterSec
	}
	if c.BootGraceSec == 0 {
		c.BootGraceSec = def.BootGraceSec
	}
	if c.ClaimTimeoutSec == 0 {
		c.ClaimTimeoutSec = def.ClaimTimeoutSec
	}
	if c.RegistryCacheCapGB == 0 {
		c.RegistryCacheCapGB = def.RegistryCacheCapGB
	}
	if c.TCPListenAddr == "" {
		c.TCPListenAddr = def.TCPListenAddr
	}
	if c.UnixSocketPath == "" {
		c.UnixSocketPath = def.UnixSocketPath
	}
	if c.PATDir == "" {
		c.PATDir = def.PATDir
	}
}

// Validate enforces all v2 configuration invariants.
func (c Config) Validate() error {
	if c.Slots.Big.Count < 1 {
		return errors.New("slots.big.count must be >= 1")
	}
	if c.Slots.Little.Count < 0 || c.Slots.Mega.Count < 0 {
		return errors.New("slot counts must be >= 0")
	}
	for name, sc := range map[string]SlotClassConfig{
		ClassLittle: c.Slots.Little,
		ClassBig:    c.Slots.Big,
		ClassMega:   c.Slots.Mega,
	} {
		if sc.MemoryMiB < 256 {
			return fmt.Errorf("slots.%s.memory_mib must be >= 256", name)
		}
		if sc.CPUs < 1 {
			return fmt.Errorf("slots.%s.cpus must be >= 1", name)
		}
		if sc.MaxBusySeconds < 60 {
			return fmt.Errorf("slots.%s.max_busy_seconds must be >= 60", name)
		}
	}
	for alias, target := range c.LabelAliases {
		if strings.TrimSpace(alias) == "" {
			return errors.New("label_aliases cannot contain empty key")
		}
		if !IsValidClass(target) {
			return fmt.Errorf("label_aliases[%q] targets unknown class %q", alias, target)
		}
	}
	for _, repo := range c.Repos {
		if !repoNameRE.MatchString(repo) {
			return fmt.Errorf("invalid repo %q: expected owner/name", repo)
		}
	}
	if c.MemoryFloorMiB < 0 {
		return errors.New("memory_floor_mb must be >= 0")
	}
	if c.MaxLoadAvg <= 0 {
		return errors.New("max_loadavg must be > 0")
	}
	if c.PollIntervalSec < 1 {
		return errors.New("poll_interval_seconds must be >= 1")
	}
	if c.StealAfterSec < 0 {
		return errors.New("steal_after_seconds must be >= 0")
	}
	if c.BootGraceSec < 1 {
		return errors.New("boot_grace_seconds must be >= 1")
	}
	if c.ClaimTimeoutSec < 1 {
		return errors.New("claim_timeout_seconds must be >= 1")
	}
	if c.RegistryCacheCapGB < 1 {
		return errors.New("registry_cache_cap_gb must be >= 1")
	}
	if c.Budget.DailyJobs < 0 {
		return errors.New("budget.daily_jobs must be >= 0")
	}
	return nil
}

// IsValidClass reports whether name is one of little, big, or mega.
func IsValidClass(name string) bool {
	return name == ClassLittle || name == ClassBig || name == ClassMega
}

// ClassConfig returns the SlotClassConfig for a canonical class name.
func (c Config) ClassConfig(class string) (SlotClassConfig, bool) {
	switch class {
	case ClassLittle:
		return c.Slots.Little, true
	case ClassBig:
		return c.Slots.Big, true
	case ClassMega:
		return c.Slots.Mega, true
	default:
		return SlotClassConfig{}, false
	}
}

// ClassEnabled reports whether this node accepts jobs for the given canonical class.
func (c Config) ClassEnabled(class string) bool {
	switch class {
	case ClassLittle:
		return c.Slots.Little.Count > 0 || c.Slots.Big.Count > 0
	case ClassBig:
		return c.Slots.Big.Count > 0
	case ClassMega:
		return c.Slots.Mega.Count > 0
	default:
		return false
	}
}

// NodeLabels returns the exact set of runner labels this node can satisfy.
// It omits mega (and its aliases) when slots.mega.count == 0.
func (c Config) NodeLabels() map[string]struct{} {
	labels := map[string]struct{}{
		"self-hosted": {},
		"Linux":       {},
		"linux":       {},
	}
	for _, class := range []string{ClassLittle, ClassBig, ClassMega} {
		if c.ClassEnabled(class) {
			labels[class] = struct{}{}
		}
	}
	for alias, target := range c.LabelAliases {
		if c.ClassEnabled(target) {
			labels[alias] = struct{}{}
		}
	}
	for _, extra := range c.ExtraLabels {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			labels[trimmed] = struct{}{}
		}
	}
	return labels
}

// SortedNodeLabels returns NodeLabels as a deterministic sorted slice.
func (c Config) SortedNodeLabels() []string {
	m := c.NodeLabels()
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PollInterval returns PollIntervalSec as a time.Duration.
func (c Config) PollInterval() time.Duration {
	return time.Duration(c.PollIntervalSec) * time.Second
}

// StealAfter returns StealAfterSec as a time.Duration.
func (c Config) StealAfter() time.Duration {
	return time.Duration(c.StealAfterSec) * time.Second
}

// BootGrace returns BootGraceSec as a time.Duration.
func (c Config) BootGrace() time.Duration {
	return time.Duration(c.BootGraceSec) * time.Second
}

// ClaimTimeout returns ClaimTimeoutSec as a time.Duration.
func (c Config) ClaimTimeout() time.Duration {
	return time.Duration(c.ClaimTimeoutSec) * time.Second
}
