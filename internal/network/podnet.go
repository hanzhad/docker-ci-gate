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
	LabelPodNet = "ci-runners.pod-net"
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

	mu         sync.Mutex
	reconciled bool
	inUse      map[uint16]bool
	byNetName  map[string]uint16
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

func parseSubnetIndex(subnet string) (uint16, bool) {
	s := strings.TrimSpace(subnet)
	if !strings.HasPrefix(s, "10.249.") || !strings.HasSuffix(s, "/29") {
		return 0, false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(s, "10.249."), "/29")
	o3Str, o4Str, ok := strings.Cut(mid, ".")
	if !ok {
		return 0, false
	}
	var o3, o4 int
	if _, err := fmt.Sscanf(o3Str+" "+o4Str, "%d %d", &o3, &o4); err != nil {
		return 0, false
	}
	if o3 < 0 || o3 > 255 || o4 < 0 || o4 > 255 || o4%8 != 0 {
		return 0, false
	}
	idx := (o3*256 + o4) / 8
	if idx < 0 || idx >= MaxPodSubnets {
		return 0, false
	}
	return uint16(idx), true
}

// Reconcile seeds inUse and byNetName from existing Docker ci-runners.pod-net=true networks.
func (m *Manager) Reconcile(ctx context.Context) error {
	lsOut, err := m.runCmd(ctx, "docker",
		"network", "ls",
		"--filter", "label="+LabelPodNet+"=true",
		"--format", "{{.Name}}",
	)
	if err != nil {
		return fmt.Errorf("docker network ls pod-nets: %w (%s)", err, strings.TrimSpace(string(lsOut)))
	}
	var names []string
	for _, line := range strings.Split(string(lsOut), "\n") {
		if n := strings.TrimSpace(line); n != "" {
			names = append(names, n)
		}
	}
	if len(names) > 0 {
		args := append([]string{"network", "inspect", "--format", "{{.Name}} {{range .IPAM.Config}}{{.Subnet}}{{end}}"}, names...)
		inspOut, err := m.runCmd(ctx, "docker", args...)
		if err == nil {
			m.mu.Lock()
			for _, line := range strings.Split(string(inspOut), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if idx, ok := parseSubnetIndex(fields[1]); ok {
						m.inUse[idx] = true
						m.byNetName[fields[0]] = idx
					}
				}
			}
			m.mu.Unlock()
		}
	}
	m.mu.Lock()
	m.reconciled = true
	m.mu.Unlock()
	return nil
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
// It reconciles existing pod networks once, retries on pool overlap, and retains the subnet
// index if a rollback network rm fails so leaked subnets are never reused.
func (m *Manager) CreatePodNet(ctx context.Context, hex8, egressContainer string) (PodNet, error) {
	if strings.TrimSpace(egressContainer) == "" {
		return PodNet{}, errors.New("egressContainer must not be empty")
	}
	m.mu.Lock()
	needReconcile := !m.reconciled
	m.mu.Unlock()
	if needReconcile {
		_ = m.Reconcile(ctx)
	}

	var pn PodNet
	var idx uint16
	created := false
	var overlapIndices []uint16
	for attempt := 0; attempt < 32; attempt++ {
		var err error
		idx, err = m.reserveNextIndex()
		if err != nil {
			break
		}
		pn, err = AllocateSubnet(idx, hex8)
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
		if err == nil {
			created = true
			break
		}
		if isOverlapErr(string(out), err) {
			overlapIndices = append(overlapIndices, idx)
			continue
		}
		m.releaseIndex(idx, "")
		for _, ov := range overlapIndices {
			m.releaseIndex(ov, "")
		}
		return PodNet{}, fmt.Errorf("docker network create %s: %w (%s)", pn.Name, err, strings.TrimSpace(string(out)))
	}
	if !created {
		for _, ov := range overlapIndices {
			m.releaseIndex(ov, "")
		}
		return PodNet{}, errors.New("failed to allocate non-overlapping /29 subnet")
	}

	out, err := m.runCmd(ctx, "docker",
		"network", "connect",
		"--ip", pn.EgressIP,
		pn.Name,
		egressContainer,
	)
	if err != nil {
		rmOut, rmErr := m.runCmd(ctx, "docker", "network", "rm", pn.Name)
		if rmErr == nil || isIgnorableNetworkErr(string(rmOut), rmErr) {
			m.releaseIndex(idx, "")
		} else {
			m.mu.Lock()
			m.byNetName[pn.Name] = idx
			m.mu.Unlock()
		}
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

// SweepOrphans disconnects egressContainer and removes any ci-runners.pod-net=true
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

func isOverlapErr(output string, err error) bool {
	msg := strings.ToLower(output + " " + err.Error())
	return strings.Contains(msg, "pool overlaps") || strings.Contains(msg, "subnet") && strings.Contains(msg, "overlap")
}
