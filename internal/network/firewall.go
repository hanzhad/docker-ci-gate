package network

import (
	"errors"
	"fmt"
	"strings"
)

// FirewallPrereqs captures host firewall inspection inputs for setup and doctor.
type FirewallPrereqs struct {
	DockerFirewallBackend string
	UFWActive             bool
	FirewalldActive       bool
	HasXTPhysdev          bool
}

// ValidateFirewallPrereqs blocks incompatible Docker nftables backends,
// unmanaged ufw/firewalld services, and missing xt_physdev kernel support.
func ValidateFirewallPrereqs(p FirewallPrereqs) error {
	if strings.EqualFold(strings.TrimSpace(p.DockerFirewallBackend), "nftables") {
		return errors.New("Docker nftables firewall-backend is unsupported; configure iptables backend for DOCKER-USER/CI-GATE-INPUT")
	}
	if p.UFWActive {
		return errors.New("unmanaged ufw is active and conflicts with CI-GATE-INPUT/DOCKER-USER rules")
	}
	if p.FirewalldActive {
		return errors.New("unmanaged firewalld is active and conflicts with CI-GATE-INPUT/DOCKER-USER rules")
	}
	if !p.HasXTPhysdev {
		return errors.New("kernel module xt_physdev is missing; required for cipod-+ bridged RETURN rule")
	}
	return nil
}

// RenderFirewallScript returns the idempotent iptables/ip6tables setup script
// executed by ci-gate-firewall.service.
func RenderFirewallScript() string {
	return `#!/usr/bin/env bash
set -euo pipefail

# IPv4 CI-GATE-INPUT
iptables -N CI-GATE-INPUT 2>/dev/null || true
iptables -F CI-GATE-INPUT
iptables -A CI-GATE-INPUT -i cipod-+ -j DROP
iptables -A CI-GATE-INPUT -i ciegress0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A CI-GATE-INPUT -i ciegress0 -j DROP
iptables -A CI-GATE-INPUT -j RETURN
iptables -C INPUT -j CI-GATE-INPUT 2>/dev/null || iptables -I INPUT 1 -j CI-GATE-INPUT

# IPv6 CI-GATE-INPUT
ip6tables -N CI-GATE-INPUT 2>/dev/null || true
ip6tables -F CI-GATE-INPUT
ip6tables -A CI-GATE-INPUT -i cipod-+ -j DROP
ip6tables -A CI-GATE-INPUT -i ciegress0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
ip6tables -A CI-GATE-INPUT -i ciegress0 -j DROP
ip6tables -A CI-GATE-INPUT -j RETURN
ip6tables -C INPUT -j CI-GATE-INPUT 2>/dev/null || ip6tables -I INPUT 1 -j CI-GATE-INPUT

# IPv4 DOCKER-USER (allow intra-bridge pod<->ci-egress, drop all other forwarding)
iptables -N DOCKER-USER 2>/dev/null || true
iptables -F DOCKER-USER
iptables -A DOCKER-USER -i cipod-+ -m physdev --physdev-is-bridged -j RETURN
iptables -A DOCKER-USER -i cipod-+ -j DROP
iptables -A DOCKER-USER -o cipod-+ -j DROP
iptables -A DOCKER-USER -j RETURN
iptables -C FORWARD -j DOCKER-USER 2>/dev/null || iptables -I FORWARD 1 -j DOCKER-USER

# IPv6 DOCKER-USER (block all pod IPv6 forwarding)
ip6tables -N DOCKER-USER 2>/dev/null || true
ip6tables -F DOCKER-USER
ip6tables -A DOCKER-USER -i cipod-+ -j DROP
ip6tables -A DOCKER-USER -o cipod-+ -j DROP
ip6tables -A DOCKER-USER -j RETURN
ip6tables -C FORWARD -j DOCKER-USER 2>/dev/null || ip6tables -I FORWARD 1 -j DOCKER-USER
`
}

// RenderFirewallSystemdUnit returns the systemd unit for ci-gate-firewall.service.
func RenderFirewallSystemdUnit(scriptPath string) string {
	if strings.TrimSpace(scriptPath) == "" {
		scriptPath = "/usr/local/sbin/ci-gate-firewall.sh"
	}
	return fmt.Sprintf(`[Unit]
Description=ci-gate pod isolation firewall rules (CI-GATE-INPUT and DOCKER-USER)
After=network-online.target docker.service
Wants=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=%s

[Install]
WantedBy=multi-user.target
`, scriptPath)
}
