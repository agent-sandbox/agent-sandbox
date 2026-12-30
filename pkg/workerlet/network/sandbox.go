package network

import (
	"bufio"
	"bytes"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync"
)

// Per-sandbox IP networking (docs/04-network.md):
//
//	Pod netns                               sandbox netns (taken over by gVisor)
//	asb<n> 10.250.x.(4n+1)/30  <== veth ==> eth0 10.250.x.(4n+2)/30, default via .1
//
// Every sandbox gets its own /30 out of Subnet. Egress is forwarded by the Pod
// kernel and masqueraded to the Pod IP; one nftables table drops traffic from
// sandboxes to private, link-local and Pod-local addresses. DNS: Workerlet
// relays queries sent to the gateway (dnsrelay.go). Ingress: Workerlet dials
// the sandbox IP directly from the Pod netns.
const (
	// LinkPrefix names the Pod-side veth of every sandbox (asb0, asb1, ...).
	LinkPrefix = "asb"
	// GuestLink is the sandbox-side veth, created directly in the sandbox netns.
	GuestLink = "eth0"
	// NFTable is the nftables table (family inet) owned by Workerlet.
	NFTable = "agent_sandbox"
	// DefaultSubnet holds one /30 per sandbox (16384 blocks).
	DefaultSubnet = "10.250.0.0/16"
)

// DefaultDeniedCIDRs block sandbox egress by default: private networks
// (VPC, Pods, Services, other sandboxes), loopback, link-local (cloud
// metadata), CGNAT, multicast and reserved ranges.
var DefaultDeniedCIDRs = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
}

// Sandbox is the production network. Init must run once before Setup.
type Sandbox struct {
	RunDir            string   // netns mounts and per-sandbox resolv.conf/hosts live below it
	Subnet            string   // split into /30 blocks; DefaultSubnet if empty
	MaxSandboxes      int      // caps the number of blocks in use
	DeniedCIDRs       []string // added to DefaultDeniedCIDRs (e.g. a public K8s API address)
	AllowedPrivateTCP string   // optional comma-separated private IPv4:port pairs
	DNS               []string // upstreams of the DNS relay; default: the Pod's /etc/resolv.conf

	pool     *ipPool
	mtu      int
	relay    *dnsRelay
	relayDNS bool // the DNS relay runs: sandboxes use their gateway as nameserver
}

// ipPool hands out /30 blocks of a subnet by index.
type ipPool struct {
	base netip.Addr
	mu   sync.Mutex
	free []int // LIFO of free indexes
	used map[int]bool
}

func newIPPool(subnet string, max int) (*ipPool, error) {
	p, err := netip.ParsePrefix(subnet)
	if err != nil {
		return nil, fmt.Errorf("subnet %q: %w", subnet, err)
	}
	if !p.Addr().Is4() || p.Bits() > 30 {
		return nil, fmt.Errorf("subnet %q: need an IPv4 prefix of /30 or larger", subnet)
	}
	p = p.Masked()
	blocks := 1 << (30 - p.Bits())
	if max <= 0 || max > blocks {
		max = blocks
	}
	pool := &ipPool{base: p.Addr(), used: map[int]bool{}}
	for i := max - 1; i >= 0; i-- { // pop order: 0, 1, 2, ...
		pool.free = append(pool.free, i)
	}
	return pool, nil
}

func (p *ipPool) alloc() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.free) == 0 {
		slog.Warn("sandbox subnet exhausted", "inUse", len(p.used))
		return 0, fmt.Errorf("sandbox subnet exhausted (%d in use)", len(p.used))
	}
	i := p.free[len(p.free)-1]
	p.free = p.free[:len(p.free)-1]
	p.used[i] = true
	return i, nil
}

func (p *ipPool) release(i int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used[i] {
		delete(p.used, i)
		p.free = append(p.free, i)
	}
}

// addrs returns the gateway (Pod side) and sandbox addresses of block i.
func (p *ipPool) addrs(i int) (gw, sb netip.Addr) {
	b := p.base.As4()
	n := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	n += uint32(i) * 4
	at := func(off uint32) netip.Addr {
		v := n + off
		return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	}
	return at(1), at(2)
}

// ruleset is applied atomically with `nft -f -`; it replaces any previous copy
// of the tables. Only traffic on asb* links is touched, everything else in the
// Pod is left alone (policy accept). Filtering uses an inet table (kernel
// >= 3.14); NAT uses an ip table because NAT in inet tables needs kernel 5.2.
// nftFeatures are rule types that need kernel modules some nodes lack
// (seen: a 5.4 kernel without nft_fib). Init tries them and falls back.
type nftFeatures struct {
	fib    bool // per-sandbox anti-spoofing (nft_fib_inet)
	reject bool // reject instead of drop for denied ranges (nft_reject_inet)
}

func ruleset(subnet string, denied []string, allowed []netip.AddrPort, feat nftFeatures) string {
	var b strings.Builder
	for _, fam := range []string{"inet", "ip"} {
		fmt.Fprintf(&b, "add table %s %s\ndelete table %s %s\n", fam, NFTable, fam, NFTable)
	}
	fmt.Fprintf(&b, "table inet %s {\n", NFTable)
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy accept;\n")
	fmt.Fprintf(&b, "    oifname %q ct state established,related accept\n", LinkPrefix+"*")
	fmt.Fprintf(&b, "    oifname %q counter drop\n", LinkPrefix+"*")
	// Anti-spoofing: a sandbox may only send from the sandbox subnet
	// (spoofed sources would escape the masquerade below) and, with fib, only
	// from its own address (the reverse route of the source must leave
	// through the veth it came in on).
	fmt.Fprintf(&b, "    iifname %q ct state invalid counter drop\n", LinkPrefix+"*")
	fmt.Fprintf(&b, "    iifname %q ip saddr != %s counter drop\n", LinkPrefix+"*", subnet)
	if feat.fib {
		fmt.Fprintf(&b, "    iifname %q fib saddr . iif oif missing counter drop\n", LinkPrefix+"*")
	}
	// Only validated TCP tuples can precede the private-range deny. Keep
	// sandbox isolation and source checks ahead of every exception.
	for _, dst := range allowed {
		fmt.Fprintf(&b, "    iifname %q ip daddr %s tcp dport %d counter accept\n", LinkPrefix+"*", dst.Addr(), dst.Port())
	}
	// Denied ranges are rejected, not dropped: a client inside the sandbox
	// fails at once ("connection refused"/"administratively prohibited")
	// instead of waiting for a timeout (as substrate does).
	verdict := "drop"
	if feat.reject {
		verdict = "reject with icmpx type admin-prohibited"
	}
	fmt.Fprintf(&b, "    iifname %q ip daddr { %s } counter %s\n", LinkPrefix+"*", strings.Join(denied, ", "), verdict)
	fmt.Fprintf(&b, "    iifname %q meta nfproto ipv4 accept\n", LinkPrefix+"*")
	fmt.Fprintf(&b, "    iifname %q counter drop\n", LinkPrefix+"*")
	b.WriteString("  }\n")
	// Sandboxes must not reach the Pod itself: Workerlet :9090, the Pod IP,
	// the gateway addresses. Replies to Workerlet's own connections pass, and
	// so does DNS to the relay on port 53; the relay is for sandboxes only,
	// not an open resolver for the rest of the network.
	b.WriteString("  chain input {\n    type filter hook input priority filter; policy accept;\n")
	fmt.Fprintf(&b, "    iifname %q ct state established,related accept\n", LinkPrefix+"*")
	fmt.Fprintf(&b, "    iifname %q meta l4proto { tcp, udp } th dport %d accept\n", LinkPrefix+"*", dnsPort)
	fmt.Fprintf(&b, "    iifname %q counter drop\n", LinkPrefix+"*")
	fmt.Fprintf(&b, "    meta l4proto { tcp, udp } th dport %d counter drop\n", dnsPort)
	b.WriteString("  }\n}\n")
	fmt.Fprintf(&b, "table ip %s {\n", NFTable)
	// Kernels before 4.18 only de-NAT replies when a NAT chain is registered
	// at prerouting too; empty, but required for kernel >= 4.15.
	b.WriteString("  chain prerouting {\n    type nat hook prerouting priority dstnat;\n  }\n")
	b.WriteString("  chain postrouting {\n    type nat hook postrouting priority srcnat;\n")
	fmt.Fprintf(&b, "    ip saddr %s oifname != %q masquerade\n", subnet, LinkPrefix+"*")
	b.WriteString("  }\n}\n")
	return b.String()
}

// checkSubnet rejects a sandbox subnet that overlaps addresses the Pod
// needs: the DNS relay's upstreams (they would be routed to a sandbox veth)
// and its own interface addresses.
func checkSubnet(subnet string, dns, podAddrs []string) error {
	p, err := netip.ParsePrefix(subnet)
	if err != nil {
		return err
	}
	for _, s := range dns {
		if a, err := netip.ParseAddr(s); err == nil && p.Contains(a) {
			return fmt.Errorf("sandbox subnet %s contains DNS server %s; choose another sandboxSubnet", subnet, s)
		}
	}
	for _, s := range podAddrs {
		if a, err := netip.ParsePrefix(s); err == nil && p.Overlaps(a.Masked()) {
			return fmt.Errorf("sandbox subnet %s overlaps Pod address %s; choose another sandboxSubnet", subnet, s)
		}
	}
	return nil
}

// podNameservers reads the IPv4 nameservers of the Pod's resolv.conf.
func podNameservers(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "nameserver" {
			if a, err := netip.ParseAddr(f[1]); err == nil && a.Is4() {
				out = append(out, a.String())
			}
		}
	}
	return out, nil
}

// resolvConf has nameservers only: the Pod's search domains would leak
// cluster names and, with ndots:5, slow down every public lookup.
func resolvConf(dns []string) []byte {
	var b strings.Builder
	for _, s := range dns {
		fmt.Fprintf(&b, "nameserver %s\n", s)
	}
	return []byte(b.String())
}

func hostsFile(id string, ip netip.Addr) []byte {
	return []byte(fmt.Sprintf("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n%s\t%s\n", ip, id))
}
