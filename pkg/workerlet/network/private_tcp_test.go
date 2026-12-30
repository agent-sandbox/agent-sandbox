package network

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestPrivateTCP(t *testing.T) {
	s := Sandbox{Subnet: DefaultSubnet}
	// Existing deployments need no additional environment or Pod information.
	if got, err := s.privateTCP("", nil); err != nil || len(got) != 0 {
		t.Fatalf("unexpected default: %v, %v", got, err)
	}

	s.AllowedPrivateTCP = "10.20.30.40:443, 172.20.1.2:8443,192.168.5.7:65535"
	s.DeniedCIDRs = []string{"10.21.0.0/16"}
	got, err := s.privateTCP("10.20.30.1", []string{"10.20.30.2/24"})
	want := []netip.AddrPort{netip.MustParseAddrPort("10.20.30.40:443"),
		netip.MustParseAddrPort("172.20.1.2:8443"), netip.MustParseAddrPort("192.168.5.7:65535")}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v, want %v", got, err, want)
	}
}

func TestPrivateTCPRejectsInvalidOrProtectedDestinations(t *testing.T) {
	const node = "10.0.0.1"
	pod := []string{"10.0.0.2/24"}
	s := Sandbox{Subnet: DefaultSubnet, DeniedCIDRs: []string{"172.17.0.0/16", "10.0.0.3/32"}}
	for _, dst := range []string{
		"git.example.org:443", "10.1.2.0/24:443", "10.1.2.3", "10.1.2.3:0",
		"10.1.2.3:65536", "10.1.2.3:443,", "10.1.2.3:443 udp", "0.0.0.0:443",
		"[fd00::1]:443", "[::ffff:10.0.0.4]:443", "127.0.0.1:443", "100.64.1.1:443",
		"169.254.169.254:80", "192.0.2.1:443", "10.0.0.1:443", "10.0.0.2:443",
		"10.250.0.2:443", "172.17.1.1:443", "10.0.0.3:443",
	} {
		s.AllowedPrivateTCP = "10.4.5.6:443," + dst
		if got, err := s.privateTCP(node, pod); err == nil || got != nil {
			t.Errorf("accepted a policy containing %q: %v", dst, got)
		}
	}
	s.AllowedPrivateTCP = "10.4.5.6:443"
	for _, host := range []string{"", "bad", "0.0.0.0", "::1"} {
		if _, err := s.privateTCP(host, pod); err == nil {
			t.Errorf("accepted HOST_IP %q", host)
		}
	}
	if _, err := s.privateTCP(node, nil); err == nil {
		t.Error("accepted missing Worker addresses")
	}
	s.DeniedCIDRs = []string{"invalid"}
	if _, err := s.privateTCP(node, pod); err == nil {
		t.Error("accepted unparseable deny list")
	}
}

func TestPrivateTCPRuleset(t *testing.T) {
	dst := netip.MustParseAddrPort("10.20.30.40:443")
	const rule = "    iifname \"asb*\" ip daddr 10.20.30.40 tcp dport 443 counter accept\n"
	for _, f := range []nftFeatures{{fib: true, reject: true}, {reject: true}, {}} {
		base := ruleset(DefaultSubnet, DefaultDeniedCIDRs, nil, f)
		r := ruleset(DefaultSubnet, DefaultDeniedCIDRs, []netip.AddrPort{dst}, f)
		if strings.Count(r, rule) != 1 || strings.Replace(r, rule, "", 1) != base {
			t.Fatal("only the exact TCP exception should change")
		}
		i := strings.Index(r, rule)
		for _, prev := range []string{`oifname "asb*" counter drop`, "ct state invalid", "ip saddr !="} {
			if !strings.Contains(r[:i], prev) {
				t.Errorf("missing %q before exception", prev)
			}
		}
		if f.fib && !strings.Contains(r[:i], "fib saddr") {
			t.Error("missing source check before exception")
		}
		if !strings.Contains(r[i:], "ip daddr { ") || !strings.Contains(r[i:], "chain input") {
			t.Error("expected destination denies and input chain after exception")
		}
	}
}
