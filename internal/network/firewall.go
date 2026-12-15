package network

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// EgressBridgeName is the Docker bridge used for allowlist-only egress.
	EgressBridgeName = "ciegress0"
	// DirectBridgeName is the Docker bridge used for direct WAN egress.
	DirectBridgeName = "cidirect0"
)

var (
	directNonRoutableIPv4CIDRs = []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"100.64.0.0/10",
		"169.254.0.0/16",
		"127.0.0.0/8",
		"224.0.0.0/4",
	}
	directNonRoutableIPv6CIDRs = []string{
		"fc00::/7",
		"fe80::/10",
		"::1/128",
		"ff00::/8",
	}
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

# Detect default IPv4 and IPv6 WAN interfaces dynamically (fail-closed if unset)
DEFAULT_WAN_IF="$(ip -4 route show default 2>/dev/null | awk '/^default/ {for (i=1; i<=NF; i++) if ($i=="dev") {print $(i+1); exit}}')"
DEFAULT_WAN_IF6="$(ip -6 route show default 2>/dev/null | awk '/^default/ {for (i=1; i<=NF; i++) if ($i=="dev") {print $(i+1); exit}}')"

# IPv4 CI-GATE-INPUT
iptables -N CI-GATE-INPUT 2>/dev/null || true
iptables -F CI-GATE-INPUT
iptables -A CI-GATE-INPUT -i cipod-+ -j DROP
iptables -A CI-GATE-INPUT -i ciegress0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A CI-GATE-INPUT -i ciegress0 -j DROP
iptables -A CI-GATE-INPUT -i cidirect0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A CI-GATE-INPUT -i cidirect0 -j DROP
iptables -A CI-GATE-INPUT -j RETURN
iptables -C INPUT -j CI-GATE-INPUT 2>/dev/null || iptables -I INPUT 1 -j CI-GATE-INPUT

# IPv6 CI-GATE-INPUT
ip6tables -N CI-GATE-INPUT 2>/dev/null || true
ip6tables -F CI-GATE-INPUT
ip6tables -A CI-GATE-INPUT -i cipod-+ -j DROP
ip6tables -A CI-GATE-INPUT -i ciegress0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
ip6tables -A CI-GATE-INPUT -i ciegress0 -j DROP
ip6tables -A CI-GATE-INPUT -i cidirect0 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
ip6tables -A CI-GATE-INPUT -i cidirect0 -j DROP
ip6tables -A CI-GATE-INPUT -j RETURN
ip6tables -C INPUT -j CI-GATE-INPUT 2>/dev/null || ip6tables -I INPUT 1 -j CI-GATE-INPUT

# IPv4 DOCKER-USER (allow intra-bridge pod<->ci-egress; allow cidirect0 only to WAN public IPs)
iptables -N DOCKER-USER 2>/dev/null || true
iptables -F DOCKER-USER
iptables -A DOCKER-USER -i cipod-+ -m physdev --physdev-is-bridged -j RETURN
iptables -A DOCKER-USER -i cipod-+ -j DROP
iptables -A DOCKER-USER -o cipod-+ -j DROP
iptables -A DOCKER-USER -i cidirect0 -m addrtype --dst-type LOCAL -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 10.0.0.0/8 -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 172.16.0.0/12 -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 192.168.0.0/16 -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 100.64.0.0/10 -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 169.254.0.0/16 -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 127.0.0.0/8 -j DROP
iptables -A DOCKER-USER -i cidirect0 -d 224.0.0.0/4 -j DROP
if [ -n "$DEFAULT_WAN_IF" ]; then
  iptables -A DOCKER-USER -i cidirect0 -o "$DEFAULT_WAN_IF" -j RETURN
fi
iptables -A DOCKER-USER -i cidirect0 -j DROP
iptables -A DOCKER-USER -j RETURN
iptables -C FORWARD -j DOCKER-USER 2>/dev/null || iptables -I FORWARD 1 -j DOCKER-USER

# IPv6 DOCKER-USER (block all pod IPv6 forwarding; allow cidirect0 only to WAN public IPs)
ip6tables -N DOCKER-USER 2>/dev/null || true
ip6tables -F DOCKER-USER
ip6tables -A DOCKER-USER -i cipod-+ -j DROP
ip6tables -A DOCKER-USER -o cipod-+ -j DROP
ip6tables -A DOCKER-USER -i cidirect0 -m addrtype --dst-type LOCAL -j DROP
ip6tables -A DOCKER-USER -i cidirect0 -d fc00::/7 -j DROP
ip6tables -A DOCKER-USER -i cidirect0 -d fe80::/10 -j DROP
ip6tables -A DOCKER-USER -i cidirect0 -d ::1/128 -j DROP
ip6tables -A DOCKER-USER -i cidirect0 -d ff00::/8 -j DROP
if [ -n "$DEFAULT_WAN_IF6" ]; then
  ip6tables -A DOCKER-USER -i cidirect0 -o "$DEFAULT_WAN_IF6" -j RETURN
fi
ip6tables -A DOCKER-USER -i cidirect0 -j DROP
ip6tables -A DOCKER-USER -j RETURN
ip6tables -C FORWARD -j DOCKER-USER 2>/dev/null || ip6tables -I FORWARD 1 -j DOCKER-USER

# Write tmpfs readiness marker atomically for unprivileged containers (cleared on reboot or service stop)
mkdir -p /run/ci-gate-firewall
chmod 0755 /run/ci-gate-firewall
printf 'cidirect0=ready\ntimestamp=%s\n' "$(date +%s)" > /run/ci-gate-firewall/cidirect0.ready.tmp
chmod 0644 /run/ci-gate-firewall/cidirect0.ready.tmp
mv -f /run/ci-gate-firewall/cidirect0.ready.tmp /run/ci-gate-firewall/cidirect0.ready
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
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=no
ExecStart=%s
ExecStop=/bin/rm -f /run/ci-gate-firewall/cidirect0.ready

[Install]
WantedBy=multi-user.target docker.service
`, scriptPath)
}

// RenderFirewallTimerUnit returns the systemd timer unit that periodically
// re-asserts ci-gate-firewall.service every 60s to self-heal manual rule flushes
// and refresh the tmpfs readiness marker timestamp.
func RenderFirewallTimerUnit(unitName string) string {
	unitName = strings.TrimSpace(unitName)
	if unitName == "" {
		unitName = "ci-gate-firewall.service"
	}
	return fmt.Sprintf(`[Unit]
Description=Periodic re-assertion for %s

[Timer]
OnBootSec=60s
OnUnitActiveSec=60s
AccuracySec=5s
Unit=%s

[Install]
WantedBy=timers.target
`, unitName, unitName)
}

// ValidateDirectFirewallRules verifies that active IPv4 and IPv6 CI-GATE-INPUT
// and DOCKER-USER rule dumps enforce cidirect0 isolation.
func ValidateDirectFirewallRules(ipv4Input, ipv4User, ipv6Input, ipv6User string) error {
	var missing []string
	if !hasDirectInputDrop(ipv4Input) {
		missing = append(missing, "IPv4 CI-GATE-INPUT cidirect0 drop")
	}
	if !hasDirectLocalDrop(ipv4User) {
		missing = append(missing, "IPv4 DOCKER-USER cidirect0 local-host drop")
	}
	for _, cidr := range directNonRoutableIPv4CIDRs {
		if !hasDirectCIDRDrop(ipv4User, cidr) {
			missing = append(missing, "IPv4 DOCKER-USER cidirect0 drop "+cidr)
		}
	}
	if !hasDirectCatchAllDrop(ipv4User) {
		missing = append(missing, "IPv4 DOCKER-USER cidirect0 fail-closed drop")
	}
	if !hasDirectInputDrop(ipv6Input) {
		missing = append(missing, "IPv6 CI-GATE-INPUT cidirect0 drop")
	}
	if !hasDirectLocalDrop(ipv6User) {
		missing = append(missing, "IPv6 DOCKER-USER cidirect0 local-host drop")
	}
	for _, cidr := range directNonRoutableIPv6CIDRs {
		if !hasDirectCIDRDrop(ipv6User, cidr) {
			missing = append(missing, "IPv6 DOCKER-USER cidirect0 drop "+cidr)
		}
	}
	if !hasDirectCatchAllDrop(ipv6User) {
		missing = append(missing, "IPv6 DOCKER-USER cidirect0 fail-closed drop")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing cidirect0 firewall rules: %s", strings.Join(missing, ", "))
	}
	return nil
}

func hasDirectInputDrop(rules string) bool {
	for _, line := range strings.Split(rules, "\n") {
		if hasRuleTokens(strings.Fields(line), "-A", "CI-GATE-INPUT", "-i", DirectBridgeName, "-j", "DROP") {
			return true
		}
	}
	return false
}

func hasDirectLocalDrop(rules string) bool {
	for _, line := range strings.Split(rules, "\n") {
		if hasRuleTokens(strings.Fields(line), "-A", "DOCKER-USER", "-i", DirectBridgeName, "--dst-type", "LOCAL", "-j", "DROP") {
			return true
		}
	}
	return false
}

func hasDirectCIDRDrop(rules, cidr string) bool {
	for _, line := range strings.Split(rules, "\n") {
		if hasRuleTokens(strings.Fields(line), "-A", "DOCKER-USER", "-i", DirectBridgeName, "-d", cidr, "-j", "DROP") {
			return true
		}
	}
	return false
}

func hasDirectCatchAllDrop(rules string) bool {
	for _, line := range strings.Split(rules, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 6 &&
			fields[0] == "-A" && fields[1] == "DOCKER-USER" &&
			fields[2] == "-i" && fields[3] == DirectBridgeName &&
			fields[4] == "-j" && fields[5] == "DROP" {
			return true
		}
	}
	return false
}

func hasRuleTokens(fields []string, pairs ...string) bool {
	for i := 0; i+1 < len(pairs); i += 2 {
		flag, val := pairs[i], pairs[i+1]
		matched := false
		for j := 0; j+1 < len(fields); j++ {
			if fields[j] == flag && fields[j+1] == val {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
