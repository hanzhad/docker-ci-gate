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
