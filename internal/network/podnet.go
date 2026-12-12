package network

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
)

const (
	// LabelPodNet marks per-pod isolated Docker bridge networks for orphan sweeping.
	LabelPodNet = "ci-gate.pod-net"
	// MaxPodSubnets is the number of /29 blocks inside 10.249.0.0/16 (65536 / 8).
	MaxPodSubnets = 8192
)

var hex8RE = regexp.MustCompile(`^[0-9a-f]{8}$`)

// PodNet describes an isolated /29 pod bridge network in 10.249.0.0/16.
type PodNet struct {
	Index      uint16
	Name       string
	BridgeName string
	Subnet     string
	Gateway    string
	EgressIP   string
	PodIP      string
}

// CommandRunner executes external CLI commands and returns combined output.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// BridgeName builds a Linux-safe bridge name "cipod-<8hex>" (14 chars <= IFNAMSIZ 15).
func BridgeName(hex8 string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(hex8))
	if !hex8RE.MatchString(id) {
		return "", fmt.Errorf("pod network id %q must be 8 lowercase hex characters", hex8)
	}
	return "cipod-" + id, nil
}

// AllocateSubnet computes the /29 network parameters for index in 10.249.0.0/16.
func AllocateSubnet(index uint16, hex8 string) (PodNet, error) {
	if int(index) >= MaxPodSubnets {
		return PodNet{}, fmt.Errorf("subnet index %d out of range [0, %d)", index, MaxPodSubnets)
	}
	br, err := BridgeName(hex8)
	if err != nil {
		return PodNet{}, err
	}
	base := int(index) * 8
	octet3 := base / 256
	octet4 := base % 256
	return PodNet{
		Index:      index,
		Name:       br,
		BridgeName: br,
		Subnet:     fmt.Sprintf("10.249.%d.%d/29", octet3, octet4),
		Gateway:    fmt.Sprintf("10.249.%d.%d", octet3, octet4+1),
		EgressIP:   fmt.Sprintf("10.249.%d.%d", octet3, octet4+2),
		PodIP:      fmt.Sprintf("10.249.%d.%d", octet3, octet4+3),
	}, nil
}

// Manager creates, connects, disconnects, and sweeps per-pod /29 networks.
type Manager struct {
	runCmd CommandRunner

	mu        sync.Mutex
	inUse     map[uint16]bool
	byNetName map[string]uint16
}

// NewManager constructs a pod network Manager.
func NewManager(runCmd CommandRunner) *Manager {
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	return &Manager{
		runCmd:    runCmd,
		inUse:     make(map[uint16]bool),
		byNetName: make(map[string]uint16),
	}
}

func (m *Manager) reserveNextIndex() (uint16, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := uint16(0); i < MaxPodSubnets; i++ {
		if !m.inUse[i] {
			m.inUse[i] = true
			return i, nil
		}
	}
	return 0, errors.New("exhausted all 8192 /29 subnets in 10.249.0.0/16")
}

func (m *Manager) releaseIndex(index uint16, netName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.inUse, index)
	if netName != "" {
		delete(m.byNetName, netName)
	}
}

// CreatePodNet creates an internal /29 bridge network and attaches egressContainer at EgressIP.
// If attaching egressContainer fails, the newly created network is removed immediately.
func (m *Manager) CreatePodNet(ctx context.Context, hex8, egressContainer string) (PodNet, error) {
	if strings.TrimSpace(egressContainer) == "" {
		return PodNet{}, errors.New("egressContainer must not be empty")
	}
	idx, err := m.reserveNextIndex()
	if err != nil {
		return PodNet{}, err
	}
	pn, err := AllocateSubnet(idx, hex8)
	if err != nil {
		m.releaseIndex(idx, "")
		return PodNet{}, err
	}

	out, err := m.runCmd(ctx, "docker",
		"network", "create",
		"--driver", "bridge",
		"--internal",
		"--subnet", pn.Subnet,
		"--gateway", pn.Gateway,
		"--opt", "com.docker.network.bridge.name="+pn.BridgeName,
		"--label", LabelPodNet+"=true",
		pn.Name,
	)
	if err != nil {
		m.releaseIndex(idx, "")
		return PodNet{}, fmt.Errorf("docker network create %s: %w (%s)", pn.Name, err, strings.TrimSpace(string(out)))
	}

	out, err = m.runCmd(ctx, "docker",
		"network", "connect",
		"--ip", pn.EgressIP,
		pn.Name,
		egressContainer,
	)
	if err != nil {
		_, _ = m.runCmd(ctx, "docker", "network", "rm", pn.Name)
		m.releaseIndex(idx, "")
		return PodNet{}, fmt.Errorf("docker network connect %s %s: %w (%s)", pn.Name, egressContainer, err, strings.TrimSpace(string(out)))
	}

	m.mu.Lock()
	m.byNetName[pn.Name] = idx
	m.mu.Unlock()
	return pn, nil
}

// RemovePodNet disconnects egressContainer with --force BEFORE removing netName.
func (m *Manager) RemovePodNet(ctx context.Context, netName, egressContainer string) error {
	name := strings.TrimSpace(netName)
	if name == "" {
		return errors.New("netName must not be empty")
	}
	if eg := strings.TrimSpace(egressContainer); eg != "" {
		out, err := m.runCmd(ctx, "docker", "network", "disconnect", "--force", name, eg)
		if err != nil && !isIgnorableNetworkErr(string(out), err) {
			return fmt.Errorf("docker network disconnect %s %s: %w (%s)", name, eg, err, strings.TrimSpace(string(out)))
		}
	}
	out, err := m.runCmd(ctx, "docker", "network", "rm", name)
	if err != nil && !isIgnorableNetworkErr(string(out), err) {
		return fmt.Errorf("docker network rm %s: %w (%s)", name, err, strings.TrimSpace(string(out)))
	}

	m.mu.Lock()
	if idx, ok := m.byNetName[name]; ok {
		delete(m.inUse, idx)
		delete(m.byNetName, name)
	}
	m.mu.Unlock()
	return nil
}

// SweepOrphans disconnects egressContainer and removes any ci-gate.pod-net=true
// networks not present in activeNets.
func (m *Manager) SweepOrphans(ctx context.Context, activeNets map[string]bool, egressContainer string) error {
	out, err := m.runCmd(ctx, "docker",
		"network", "ls",
		"--filter", "label="+LabelPodNet+"=true",
		"--format", "{{.Name}}",
	)
	if err != nil {
		return fmt.Errorf("docker network ls pod-nets: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var errs []error
	for _, line := range strings.Split(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || activeNets[name] {
			continue
		}
		if err := m.RemovePodNet(ctx, name, egressContainer); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func isIgnorableNetworkErr(output string, err error) bool {
	msg := strings.ToLower(output + " " + err.Error())
	return strings.Contains(msg, "no such network") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "is not connected")
}
