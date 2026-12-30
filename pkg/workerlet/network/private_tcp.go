package network

import (
	"fmt"
	"net/netip"
	"strings"
)

// privateTCP validates the whole Worker policy before installing any rules.
// Exceptions only apply to RFC 1918 destinations. The Worker, node, sandbox
// network and operator-supplied denies take precedence over every exception.
func (s *Sandbox) privateTCP(hostIP string, podAddrs []string) ([]netip.AddrPort, error) {
	if s.AllowedPrivateTCP == "" {
		return nil, nil
	}
	node, err := netip.ParseAddr(hostIP)
	if err != nil || !node.Is4() || node.IsUnspecified() {
		return nil, fmt.Errorf("a valid IPv4 HOST_IP is required")
	}
	if len(podAddrs) == 0 {
		return nil, fmt.Errorf("cannot determine Worker IPv4 addresses")
	}
	subnet, err := netip.ParsePrefix(s.Subnet)
	if err != nil {
		return nil, err
	}
	blocked := []netip.Prefix{subnet, netip.PrefixFrom(node, 32)}
	for _, raw := range podAddrs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, err
		}
		// Protect the Pod's address, not the entire interface prefix.
		blocked = append(blocked, netip.PrefixFrom(p.Addr(), 32))
	}
	for _, raw := range s.DeniedCIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid SANDBOX_DENIED_CIDRS entry: %w", err)
		}
		blocked = append(blocked, p)
	}

	var allowed []netip.AddrPort
	for entry := range strings.SplitSeq(s.AllowedPrivateTCP, ",") {
		dst, err := netip.ParseAddrPort(strings.TrimSpace(entry))
		if err != nil || !dst.Addr().Is4() || !dst.Addr().IsPrivate() || dst.Port() == 0 {
			return nil, fmt.Errorf("expected an RFC 1918 IPv4 address and TCP port (1-65535), got %q", entry)
		}
		for _, p := range blocked {
			if p.Contains(dst.Addr()) {
				return nil, fmt.Errorf("%s conflicts with protected range %s", dst, p)
			}
		}
		allowed = append(allowed, dst)
	}
	return allowed, nil
}
