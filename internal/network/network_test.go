package network

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAllocateSubnetAndBridgeName(t *testing.T) {
	pn, err := AllocateSubnet(0, "a1b2c3d4")
	if err != nil {
		t.Fatalf("AllocateSubnet(0): %v", err)
	}
	if pn.BridgeName != "cipod-a1b2c3d4" || len(pn.BridgeName) > 15 {
		t.Fatalf("invalid bridge name: %q", pn.BridgeName)
	}
	if pn.Subnet != "10.249.0.0/29" || pn.Gateway != "10.249.0.1" || pn.EgressIP != "10.249.0.2" || pn.PodIP != "10.249.0.3" {
		t.Fatalf("unexpected /29 allocation: %+v", pn)
	}

	pn2, err := AllocateSubnet(33, "deadbeef")
	if err != nil {
		t.Fatalf("AllocateSubnet(33): %v", err)
	}
	// 33 * 8 = 264 -> 10.249.1.8/29
	if pn2.Subnet != "10.249.1.8/29" || pn2.EgressIP != "10.249.1.10" || pn2.PodIP != "10.249.1.11" {
		t.Fatalf("unexpected index 33 allocation: %+v", pn2)
	}

	if _, err := BridgeName("not-hex!"); err == nil {
		t.Fatalf("expected error for invalid hex8")
	}
}

func TestManagerDisconnectBeforeRemoveAndRollback(t *testing.T) {
	var cmds []string
	mgr := NewManager(func(_ context.Context, name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		cmds = append(cmds, line)
		if strings.Contains(line, "network ls") {
			return []byte("cipod-11111111\ncipod-22222222\n"), nil
		}
		return nil, nil
	})

	pn, err := mgr.CreatePodNet(context.Background(), "11111111", "ci-egress")
	if err != nil {
		t.Fatalf("CreatePodNet: %v", err)
	}
	if err := mgr.RemovePodNet(context.Background(), pn.Name, "ci-egress"); err != nil {
		t.Fatalf("RemovePodNet: %v", err)
	}
	joinedInit := strings.Join(cmds, "\n")
	discPos := strings.Index(joinedInit, "network disconnect --force cipod-11111111 ci-egress")
	rmPos := strings.Index(joinedInit, "network rm cipod-11111111")
	if discPos < 0 || rmPos < 0 || discPos > rmPos {
		t.Fatalf("disconnect --force must run BEFORE network rm; got %v", cmds)
	}

	// SweepOrphans should remove cipod-22222222 and keep cipod-11111111.
	cmds = nil
	if err := mgr.SweepOrphans(context.Background(), map[string]bool{"cipod-11111111": true}, "ci-egress"); err != nil {
		t.Fatalf("SweepOrphans: %v", err)
	}
	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "network disconnect --force cipod-22222222 ci-egress") ||
		!strings.Contains(joined, "network rm cipod-22222222") {
		t.Fatalf("SweepOrphans missed orphan network: %v", cmds)
	}

	// Connect failure must roll back by removing the created network.
	var rollbackCmds []string
	failMgr := NewManager(func(_ context.Context, name string, args ...string) ([]byte, error) {
		line := name + " " + strings.Join(args, " ")
		rollbackCmds = append(rollbackCmds, line)
		if strings.Contains(line, "network connect") {
			return []byte("connect boom"), errors.New("exit 1")
		}
		return nil, nil
	})
	if _, err := failMgr.CreatePodNet(context.Background(), "33333333", "ci-egress"); err == nil {
		t.Fatalf("expected CreatePodNet to fail when connect fails")
	}
	if !strings.Contains(strings.Join(rollbackCmds, "\n"), "network rm cipod-33333333") {
		t.Fatalf("expected rollback network rm, got %v", rollbackCmds)
	}
}

func TestManagerReconcilesExistingSubnetAndRetainsFailedRollbackIndex(t *testing.T) {
	// 1. Existing cipod-aaaaaaaa occupies 10.249.0.0/29 -> CreatePodNet must pick index 1 (10.249.0.8/29).
	reconcileMgr := NewManager(func(_ context.Context, _ string, args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		switch {
		case strings.Contains(line, "network ls"):
			return []byte("cipod-aaaaaaaa\n"), nil
		case strings.Contains(line, "network inspect"):
			return []byte("cipod-aaaaaaaa 10.249.0.0/29\n"), nil
		case strings.Contains(line, "network create") && strings.Contains(line, "10.249.0.0/29"):
			return []byte("Error response from daemon: Pool overlaps with other one on this address space"), errors.New("exit 1")
		default:
			return nil, nil
		}
	})
	pn, err := reconcileMgr.CreatePodNet(context.Background(), "bbbbbbbb", "ci-egress")
	if err != nil {
		t.Fatalf("CreatePodNet with existing subnet failed: %v", err)
	}
	if pn.Index != 1 || pn.Subnet != "10.249.0.8/29" {
		t.Fatalf("expected index 1 (10.249.0.8/29), got %+v", pn)
	}

	// 2. Rollback network rm fails -> index 0 must NOT be reused by the next CreatePodNet.
	var firstCall = true
	leakMgr := NewManager(func(_ context.Context, _ string, args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		if firstCall && strings.Contains(line, "network connect") {
			return []byte("connect failed"), errors.New("exit 1")
		}
		if firstCall && strings.Contains(line, "network rm") {
			firstCall = false
			return []byte("daemon busy"), errors.New("exit 1")
		}
		return nil, nil
	})
	if _, err := leakMgr.CreatePodNet(context.Background(), "cccccccc", "ci-egress"); err == nil {
		t.Fatalf("expected first CreatePodNet to fail")
	}
	pn2, err := leakMgr.CreatePodNet(context.Background(), "dddddddd", "ci-egress")
	if err != nil {
		t.Fatalf("second CreatePodNet failed: %v", err)
	}
	if pn2.Index == 0 {
		t.Fatalf("index 0 must not be reused after failed rollback rm; got %+v", pn2)
	}

	// 3. Exhausting all overlap retries must return an allocation error and NEVER issue network connect.
	var exhaustedCmds []string
	exhaustMgr := NewManager(func(_ context.Context, _ string, args ...string) ([]byte, error) {
		line := strings.Join(args, " ")
		exhaustedCmds = append(exhaustedCmds, line)
		if strings.Contains(line, "network create") {
			return []byte("Pool overlaps with other one on this address space"), errors.New("exit 1")
		}
		return nil, nil
	})
	if _, err := exhaustMgr.CreatePodNet(context.Background(), "eeeeeeee", "ci-egress"); err == nil || !strings.Contains(err.Error(), "allocate") {
		t.Fatalf("expected allocation error on exhausted overlap retries, got %v", err)
	}
	for _, cmd := range exhaustedCmds {
		if strings.Contains(cmd, "network connect") {
			t.Fatalf("network connect must never run when network create did not succeed: %v", exhaustedCmds)
		}
	}
}

func TestFirewallPrereqsAndScriptRules(t *testing.T) {
	ok := FirewallPrereqs{DockerFirewallBackend: "iptables", HasXTPhysdev: true}
	if err := ValidateFirewallPrereqs(ok); err != nil {
		t.Fatalf("expected valid prereqs, got %v", err)
	}
	if err := ValidateFirewallPrereqs(FirewallPrereqs{DockerFirewallBackend: "nftables", HasXTPhysdev: true}); err == nil {
		t.Fatalf("must reject Docker nftables backend")
	}
	if err := ValidateFirewallPrereqs(FirewallPrereqs{UFWActive: true, HasXTPhysdev: true}); err == nil {
		t.Fatalf("must reject active ufw")
	}
	if err := ValidateFirewallPrereqs(FirewallPrereqs{FirewalldActive: true, HasXTPhysdev: true}); err == nil {
		t.Fatalf("must reject active firewalld")
	}
	if err := ValidateFirewallPrereqs(FirewallPrereqs{HasXTPhysdev: false}); err == nil {
		t.Fatalf("must reject missing xt_physdev")
	}

	script := RenderFirewallScript()
	for _, want := range []string{
		"iptables -I INPUT 1 -j CI-GATE-INPUT",
		"ip6tables -I INPUT 1 -j CI-GATE-INPUT",
		"iptables -I FORWARD 1 -j DOCKER-USER",
		"ip6tables -I FORWARD 1 -j DOCKER-USER",
		"-i cipod-+ -m physdev --physdev-is-bridged -j RETURN",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("firewall script missing %q", want)
		}
	}
}

func TestDirectBridgeFirewallScriptRules(t *testing.T) {
	if DirectBridgeName != "cidirect0" {
		t.Fatalf("DirectBridgeName = %q, want cidirect0", DirectBridgeName)
	}

	script := RenderFirewallScript()

	// Existing ciegress0 and cipod-+ rules must remain intact in both iptables and ip6tables.
	preserved := []string{
		"iptables -A CI-GATE-INPUT -i cipod-+ -j DROP",
		"iptables -A CI-GATE-INPUT -i ciegress0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"iptables -A CI-GATE-INPUT -i ciegress0 -j DROP",
		"ip6tables -A CI-GATE-INPUT -i cipod-+ -j DROP",
		"ip6tables -A CI-GATE-INPUT -i ciegress0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"ip6tables -A CI-GATE-INPUT -i ciegress0 -j DROP",
		"iptables -A DOCKER-USER -i cipod-+ -m physdev --physdev-is-bridged -j RETURN",
		"iptables -A DOCKER-USER -i cipod-+ -j DROP",
		"iptables -A DOCKER-USER -o cipod-+ -j DROP",
		"ip6tables -A DOCKER-USER -i cipod-+ -j DROP",
		"ip6tables -A DOCKER-USER -o cipod-+ -j DROP",
	}
	for _, want := range preserved {
		if !strings.Contains(script, want) {
			t.Fatalf("firewall script missing preserved rule %q", want)
		}
	}

	// Local host drop for cidirect0.
	if !strings.Contains(script, "cidirect0") {
		t.Fatalf("firewall script missing cidirect0 rules")
	}
	if !strings.Contains(script, "--dst-type LOCAL") && !strings.Contains(script, "fib daddr type local drop") {
		t.Fatalf("firewall script missing local host drop (--dst-type LOCAL or fib daddr type local drop)")
	}

	// Dynamic default WAN interface detection via ip route default.
	hasDefaultRouteLookup := false
	hasIPv4DirectDrop := false
	hasIPv6DirectDrop := false
	for _, rawLine := range strings.Split(script, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "ip") && strings.Contains(line, "route") && strings.Contains(line, "default") {
			hasDefaultRouteLookup = true
		}
		if strings.Contains(line, "iptables ") && strings.Contains(line, "DOCKER-USER") &&
			strings.Contains(line, "-i cidirect0") && strings.Contains(line, "-j DROP") {
			hasIPv4DirectDrop = true
		}
		if strings.Contains(line, "ip6tables ") && strings.Contains(line, "DOCKER-USER") &&
			strings.Contains(line, "-i cidirect0") && strings.Contains(line, "-j DROP") {
			hasIPv6DirectDrop = true
		}
	}
	if !hasDefaultRouteLookup {
		t.Fatalf("firewall script missing dynamic default WAN interface detection (ip + route + default)")
	}
	if !hasIPv4DirectDrop {
		t.Fatalf("firewall script missing fail-closed IPv4 DOCKER-USER drop for -i cidirect0")
	}
	if !hasIPv6DirectDrop {
		t.Fatalf("firewall script missing fail-closed IPv6 DOCKER-USER drop for -i cidirect0")
	}

	// All IANA non-routable IPv4 CIDRs must be blocked.
	for _, cidr := range []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"100.64.0.0/10",
		"169.254.0.0/16",
		"127.0.0.0/8",
		"224.0.0.0/4",
	} {
		if !strings.Contains(script, cidr) {
			t.Fatalf("firewall script missing non-routable IPv4 CIDR drop %q", cidr)
		}
	}

	// All IANA non-routable IPv6 CIDRs must be blocked.
	for _, cidr := range []string{
		"fc00::/7",
		"fe80::/10",
		"::1/128",
		"ff00::/8",
	} {
		if !strings.Contains(script, cidr) {
			t.Fatalf("firewall script missing non-routable IPv6 CIDR drop %q", cidr)
		}
	}
}

func TestDirectBridgeFirewallReadyMarker(t *testing.T) {
	script := RenderFirewallScript()

	const (
		readyDir  = "/run/ci-gate-firewall"
		readyFile = "/run/ci-gate-firewall/cidirect0.ready"
	)
	for _, want := range []string{
		"mkdir -p " + readyDir,
		readyFile,
		"cidirect0=ready",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("firewall script missing ready marker directive %q", want)
		}
	}

	lastIPv6RuleIdx := strings.LastIndex(script, "ip6tables -C FORWARD -j DOCKER-USER")
	if lastIPv6RuleIdx < 0 {
		t.Fatalf("firewall script missing final ip6tables FORWARD rule")
	}
	markerIdx := strings.Index(script, readyFile)
	readyContentIdx := strings.Index(script, "cidirect0=ready")
	if markerIdx <= lastIPv6RuleIdx || readyContentIdx <= lastIPv6RuleIdx {
		t.Fatalf("ready marker must be created only after all cidirect0 IPv4/IPv6 rules succeed")
	}
	markerSection := script[lastIPv6RuleIdx:]
	if !strings.Contains(markerSection, "0755") || !strings.Contains(markerSection, "0644") {
		t.Fatalf("ready marker section must set directory mode 0755 and file mode 0644:\n%s", markerSection)
	}
	if !strings.Contains(markerSection, "timestamp=") || !strings.Contains(markerSection, "date +%s") {
		t.Fatalf("ready marker section must write epoch timestamp via date +%%s:\n%s", markerSection)
	}

	unit := RenderFirewallSystemdUnit("/usr/local/sbin/ci-gate-firewall.sh")
	wantExecStop := "ExecStop=/bin/rm -f " + readyFile
	if !strings.Contains(unit, wantExecStop) {
		t.Fatalf("systemd unit missing %q:\n%s", wantExecStop, unit)
	}
	if !strings.Contains(unit, "RemainAfterExit=no") {
		t.Fatalf("systemd unit must set RemainAfterExit=no so the timer re-runs ExecStart:\n%s", unit)
	}
	if !strings.Contains(unit, "PartOf=docker.service") {
		t.Fatalf("systemd unit missing PartOf=docker.service:\n%s", unit)
	}
	if !strings.Contains(unit, "WantedBy=multi-user.target docker.service") {
		t.Fatalf("systemd unit missing docker.service in WantedBy:\n%s", unit)
	}

	timer := RenderFirewallTimerUnit("ci-gate-firewall.service")
	for _, want := range []string{
		"OnBootSec=60s",
		"OnUnitActiveSec=60s",
		"AccuracySec=5s",
		"Unit=ci-gate-firewall.service",
		"WantedBy=timers.target",
	} {
		if !strings.Contains(timer, want) {
			t.Fatalf("timer unit missing %q:\n%s", want, timer)
		}
	}
}

func TestRunCanaryChecksVerifiesDenials(t *testing.T) {
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Upstream-Https-Proxy") != "" {
			http.Error(w, "forbidden header", http.StatusForbidden)
			return
		}
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer proxySrv.Close()

	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			http.Error(w, "read-only mirror", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer regSrv.Close()

	// Allocate a closed local port so direct dial fails deterministically without network access.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	cfg := DefaultCanaryConfig(proxySrv.URL, regSrv.URL)
	cfg.DirectProbeTargets = []string{closedAddr}
	cfg.DialTimeout = 500 * time.Millisecond

	if err := RunCanaryChecks(context.Background(), cfg); err != nil {
		t.Fatalf("RunCanaryChecks failed: %v", err)
	}

	// Unreachable proxy must FAIL the canary (never falsely pass as "denied").
	badCfg := DefaultCanaryConfig("http://"+closedAddr, "")
	badCfg.DirectProbeTargets = nil
	badCfg.DialTimeout = 500 * time.Millisecond
	if err := RunCanaryChecks(context.Background(), badCfg); err == nil {
		t.Fatalf("RunCanaryChecks must fail when proxy is unreachable")
	}
}
