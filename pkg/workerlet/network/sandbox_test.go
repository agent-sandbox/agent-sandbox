package network

import (
	"strings"
	"testing"
)

func TestIPPool(t *testing.T) {
	p, err := newIPPool("10.250.0.0/16", 3)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for i := 0; i < 3; i++ {
		idx, err := p.alloc()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, idx)
	}
	if got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("allocation order %v", got)
	}
	if _, err := p.alloc(); err == nil {
		t.Fatal("want exhausted")
	}
	p.release(1)
	p.release(1) // double release is harmless
	if idx, _ := p.alloc(); idx != 1 {
		t.Fatalf("reuse: got %d", idx)
	}
	if _, err := p.alloc(); err == nil {
		t.Fatal("double release must not create a second free slot")
	}

	for _, c := range []struct {
		idx    int
		gw, sb string
	}{{0, "10.250.0.1", "10.250.0.2"}, {1, "10.250.0.5", "10.250.0.6"}, {64, "10.250.1.1", "10.250.1.2"}, {16383, "10.250.255.253", "10.250.255.254"}} {
		gw, sb := p.addrs(c.idx)
		if gw.String() != c.gw || sb.String() != c.sb {
			t.Errorf("block %d: %s %s, want %s %s", c.idx, gw, sb, c.gw, c.sb)
		}
	}
}

func TestIPPoolLimits(t *testing.T) {
	if _, err := newIPPool("10.250.0.0/31", 0); err == nil {
		t.Error("/31 must be rejected")
	}
	if _, err := newIPPool("fd00::/64", 0); err == nil {
		t.Error("IPv6 must be rejected")
	}
	p, _ := newIPPool("10.250.0.0/29", 100) // 2 blocks
	p.alloc()
	p.alloc()
	if _, err := p.alloc(); err == nil {
		t.Error("max must be capped by the subnet size")
	}
}

func TestRuleset(t *testing.T) {
	r := ruleset("10.250.0.0/16", DefaultDeniedCIDRs, nil, nftFeatures{fib: true, reject: true})
	for _, want := range []string{
		"delete table inet agent_sandbox",
		"delete table ip agent_sandbox",
		"table ip agent_sandbox {",
		`iifname "asb*" counter drop`,
		`ip saddr 10.250.0.0/16 oifname != "asb*" masquerade`,
	} {
		if !strings.Contains(r, want) {
			t.Errorf("missing %q", want)
		}
	}
	// DNS goes to the relay in the Pod (input chain), never forwarded.
	fwd := r[strings.Index(r, "chain forward"):strings.Index(r, "chain input")]
	if strings.Contains(fwd, "dport 53") {
		t.Errorf("forward chain must not accept DNS:\n%s", fwd)
	}
	in := r[strings.Index(r, "chain input"):]
	accept := strings.Index(in, `iifname "asb*" meta l4proto { tcp, udp } th dport 53 accept`)
	drop := strings.Index(in, `iifname "asb*" counter drop`)
	others := strings.Index(in, "    meta l4proto { tcp, udp } th dport 53 counter drop")
	if accept < 0 || drop < 0 || others < 0 || accept > drop || drop > others {
		t.Errorf("input chain: want DNS accept from sandboxes, then drop, then DNS drop for others:\n%s", in)
	}
}

func TestCheckSubnet(t *testing.T) {
	if err := checkSubnet("10.250.0.0/16", []string{"10.110.2.56"}, []string{"10.100.18.35/32"}); err != nil {
		t.Error(err)
	}
	if err := checkSubnet("10.0.0.0/8", []string{"10.110.2.56"}, nil); err == nil {
		t.Error("subnet containing the DNS server must be rejected")
	}
}

func TestDefaultCapacityFits1000(t *testing.T) {
	p, _ := newIPPool(DefaultSubnet, 1000)
	for i := 0; i < 1000; i++ {
		if _, err := p.alloc(); err != nil {
			t.Fatalf("sandbox %d: %v", i, err)
		}
	}
	gw, sb := p.addrs(999)
	if gw.String() != "10.250.15.157" || sb.String() != "10.250.15.158" {
		t.Fatalf("block 999: %s %s", gw, sb)
	}
}

func TestCheckSubnetPodOverlap(t *testing.T) {
	if err := checkSubnet("10.250.0.0/16", nil, []string{"10.250.3.4/24"}); err == nil {
		t.Fatal("overlap with a Pod address not detected")
	}
}
