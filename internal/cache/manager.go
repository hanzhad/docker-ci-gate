package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

const (
	// DefaultVolumeName is the shared Docker cache volume mounted at /mnt/cache in runner pods.
	DefaultVolumeName = "ci-runner-cache"
	// DefaultHelperImage is the fallback orchestrator image used to run cache-prune-helper.
	DefaultHelperImage = "ghcr.io/hanzhad/self-hosted-ci-runners/orchestrator:latest"
	defaultDockerBin   = "docker"
)

// CommandRunner executes external CLI commands for volume inspection and pruning.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout string, stderr string, err error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// Config configures isolated host cache volume pruning.
type Config struct {
	VolumeName  string
	MaxBytes    int64
	HelperImage string
	DockerBin   string
	Runner      CommandRunner
	Logf        func(string, ...any)
}

// Manager coordinates single-flight async pruning of the shared host cache volume
// via an isolated helper container.
type Manager struct {
	cfg Config

	mu        sync.Mutex
	running   bool
	lastBytes int64

	execMu sync.Mutex
	wg     sync.WaitGroup
}

// New constructs a cache Manager.
func New(cfg Config) *Manager {
	cfg.VolumeName = strings.TrimSpace(cfg.VolumeName)
	if cfg.VolumeName == "" {
		cfg.VolumeName = DefaultVolumeName
	}
	cfg.HelperImage = strings.TrimSpace(cfg.HelperImage)
	if cfg.HelperImage == "" {
		cfg.HelperImage = DefaultHelperImage
	}
	cfg.DockerBin = strings.TrimSpace(cfg.DockerBin)
	if cfg.DockerBin == "" {
		cfg.DockerBin = defaultDockerBin
	}
	if cfg.MaxBytes < 0 {
		cfg.MaxBytes = 0
	}
	if cfg.Runner == nil {
		cfg.Runner = execRunner{}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Manager{cfg: cfg}
}

// TriggerAsync launches a non-blocking background prune pass, coalescing
// concurrent triggers with a single-flight guard.
func (m *Manager) TriggerAsync(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return
	}
	m.running = true
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			m.running = false
			m.mu.Unlock()
		}()
		if err := m.executePrune(ctx); err != nil {
			var logged loggedError
			if !errors.As(err, &logged) {
				m.cfg.Logf("host cache prune failed: %v", err)
			}
		}
	}()
}

// WaitAsync blocks until any active async prune pass exits.
func (m *Manager) WaitAsync() {
	m.wg.Wait()
}

// CachedBytes returns the latest observed host cache volume usage in bytes.
func (m *Manager) CachedBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastBytes
}

// MaxBytes returns the configured host cache size limit in bytes.
func (m *Manager) MaxBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.MaxBytes
}

// SetMaxBytes updates the configured host cache size limit in bytes, clamping negative values to 0.
func (m *Manager) SetMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	m.mu.Lock()
	m.cfg.MaxBytes = maxBytes
	m.mu.Unlock()
}

type loggedError struct {
	err error
}

func (e loggedError) Error() string {
	return e.err.Error()
}

func (e loggedError) Unwrap() error {
	return e.err
}

func (m *Manager) executePrune(ctx context.Context) error {
	m.execMu.Lock()
	defer m.execMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	maxBytes := m.MaxBytes()

	inspectOut, inspectStderr, inspectErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "volume", "inspect", m.cfg.VolumeName)
	if inspectErr != nil {
		combined := strings.ToLower(inspectOut + " " + inspectStderr + " " + inspectErr.Error())
		if strings.Contains(combined, "no such volume") {
			m.mu.Lock()
			m.lastBytes = 0
			m.mu.Unlock()
			return nil
		}
		err := fmt.Errorf("inspect cache volume %q (%s): %w", m.cfg.VolumeName, strings.TrimSpace(inspectStderr), inspectErr)
		m.cfg.Logf("%v", err)
		return loggedError{err: err}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	out, stderr, runErr := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
		"run", "--rm", "--network", "none", "--user", "0:0",
		"-v", fmt.Sprintf("%s:/mnt/cache:rw", m.cfg.VolumeName),
		m.cfg.HelperImage,
		"cache-prune-helper",
		"--dir", "/mnt/cache",
		"--max-bytes", strconv.FormatInt(maxBytes, 10),
	)
	if runErr != nil {
		return fmt.Errorf("prune cache volume %q (%s): %w", m.cfg.VolumeName, strings.TrimSpace(stderr), runErr)
	}

	stats, parseErr := parseHelperOutput(out)
	if parseErr != nil {
		return fmt.Errorf("parse cache-prune-helper output for %q: %w", m.cfg.VolumeName, parseErr)
	}

	m.mu.Lock()
	m.lastBytes = stats.RemainingBytes
	m.mu.Unlock()

	if stats.ReclaimedBytes > 0 {
		m.cfg.Logf("pruned host cache volume %q: reclaimed=%d remaining=%d max=%d",
			m.cfg.VolumeName, stats.ReclaimedBytes, stats.RemainingBytes, maxBytes)
	}
	return nil
}

type helperPruneOutput struct {
	ReclaimedBytes int64 `json:"reclaimed_bytes"`
	RemainingBytes int64 `json:"remaining_bytes"`
}

func parseHelperOutput(out string) (helperPruneOutput, error) {
	s := strings.TrimSpace(out)
	if s == "" {
		return helperPruneOutput{}, errors.New("empty output")
	}
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var parsed helperPruneOutput
		if err := json.Unmarshal([]byte(line), &parsed); err == nil {
			if parsed.ReclaimedBytes < 0 || parsed.RemainingBytes < 0 {
				return helperPruneOutput{}, errors.New("negative byte count in JSON stats")
			}
			return parsed, nil
		}
	}
	return helperPruneOutput{}, errors.New("missing JSON stats line")
}
