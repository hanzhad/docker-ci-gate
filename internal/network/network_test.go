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
	if len(cmds) < 4 {
		t.Fatalf("expected create, connect, disconnect, rm; got %v", cmds)
	}
	if !strings.Contains(cmds[2], "network disconnect --force cipod-11111111 ci-egress") ||
		!strings.Contains(cmds[3], "network rm cipod-11111111") {
		t.Fatalf("disconnect --force must run BEFORE network rm; got %v", cmds[2:4])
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
	if len(rollbackCmds) != 3 || !strings.Contains(rollbackCmds[2], "network rm cipod-33333333") {
		t.Fatalf("expected rollback network rm, got %v", rollbackCmds)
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
}
