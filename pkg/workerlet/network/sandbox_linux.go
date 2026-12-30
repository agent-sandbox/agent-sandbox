package network

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

func (s *Sandbox) netnsDir() string { return filepath.Join(s.RunDir, "netns") }
func (s *Sandbox) filesDir() string { return filepath.Join(s.RunDir, "net") }

// Init removes leftovers of a previous Workerlet process and installs the
// nftables table. It must run once at startup, before Setup.
func (s *Sandbox) Init(ctx context.Context) error {
	if s.Subnet == "" {
		s.Subnet = DefaultSubnet
	}
	pool, err := newIPPool(s.Subnet, s.MaxSandboxes)
	if err != nil {
		return err
	}
	s.pool = pool
	if len(s.DNS) == 0 {
		if s.DNS, err = podNameservers("/etc/resolv.conf"); err != nil {
			return fmt.Errorf("read pod nameservers: %w", err)
		}
		if len(s.DNS) == 0 {
			slog.Warn("no IPv4 nameserver in the Pod's resolv.conf: sandboxes get no DNS (set sandboxDNS)")
		}
	}
	addrs := podAddrs()
	if err := checkSubnet(s.Subnet, s.DNS, addrs); err != nil {
		return err
	}
	hostIP := os.Getenv("HOST_IP")
	allowed, err := s.privateTCP(hostIP, addrs)
	if err != nil {
		return fmt.Errorf("SANDBOX_ALLOWED_PRIVATE_TCP: %w", err)
	}
	// Egress is forwarded by the Pod kernel. /proc/sys is read-only in a
	// container, so this cannot be fixed here: a new netns inherits the IPv4
	// setting from the node, and Kubernetes nodes need ip_forward=1 anyway.
	if v, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err != nil || strings.TrimSpace(string(v)) != "1" {
		return fmt.Errorf("net.ipv4.ip_forward is not 1 in the Worker Pod (got %q, err %v): enable it on the node "+
			"or allow it as a Pod sysctl (kubelet --allowed-unsafe-sysctls)", strings.TrimSpace(string(v)), err)
	}
	s.mtu = uplinkMTU()

	// Leftovers: veths (deleting one side removes its peer and the sandbox
	// netns loses its last link), netns mounts, generated files.
	links, err := netlink.LinkList()
	if err != nil {
		return fmt.Errorf("list links: %w", err)
	}
	staleLinks := 0
	for _, l := range links {
		if name := l.Attrs().Name; strings.HasPrefix(name, LinkPrefix) {
			staleLinks++
			if err := netlink.LinkDel(l); err != nil {
				slog.Warn("cleanup: delete link", "link", name, "err", err)
			}
		}
	}
	entries, _ := os.ReadDir(s.netnsDir())
	for _, e := range entries {
		removeNetNS(filepath.Join(s.netnsDir(), e.Name()))
	}
	slog.Info("sandbox network cleanup", "staleLinks", staleLinks, "staleNetns", len(entries))
	if err := os.RemoveAll(s.filesDir()); err != nil {
		return err
	}
	if err := sharedMountDir(s.netnsDir()); err != nil {
		return fmt.Errorf("prepare %s: %w", s.netnsDir(), err)
	}

	// The node's own address may be public (not in the private ranges):
	// deny it too, so sandboxes cannot reach kubelet or NodePorts.
	denied := append(append([]string{}, DefaultDeniedCIDRs...), s.DeniedCIDRs...)
	if hostIP != "" {
		if a, err := netip.ParseAddr(hostIP); err == nil && a.Is4() {
			denied = append(denied, a.String()+"/32")
		}
	}
	subnet := netip.MustParsePrefix(s.Subnet).Masked().String()
	var rules string
	var feat nftFeatures
	var lastErr error
	// Best first; fall back when the kernel lacks a module (the ruleset is
	// one transaction: a failed attempt changes nothing).
	for _, f := range []nftFeatures{{fib: true, reject: true}, {reject: true}, {}} {
		rules, feat = ruleset(subnet, denied, allowed, f), f
		cmd := exec.CommandContext(ctx, "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(rules)
		out, err := cmd.CombinedOutput()
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = fmt.Errorf("nft: %w: %s", err, bytes.TrimSpace(out))
		slog.Warn("nft ruleset not supported by this kernel, trying a simpler one", "fib", f.fib, "reject", f.reject, "err", firstLine(out))
	}
	if lastErr != nil {
		return lastErr
	}
	// Sandboxes resolve through Workerlet (docs/04-network.md §5). Runs for
	// the life of the process, as the sandboxes it serves do not outlive it.
	if len(s.DNS) > 0 {
		relay := newDNSRelay(s.DNS, netip.MustParsePrefix(subnet))
		if _, err := relay.listen(net.JoinHostPort("0.0.0.0", strconv.Itoa(dnsPort))); err != nil {
			return fmt.Errorf("DNS relay: %w (port 53 needs the NET_BIND_SERVICE capability)", err)
		}
		s.relay, s.relayDNS = relay, true
	}
	slog.Info("sandbox network ready", "subnet", s.Subnet, "dnsUpstreams", s.DNS, "mtu", s.mtu, "denied", denied, "maxSandboxes", s.MaxSandboxes,
		"privateTCPEndpoints", len(allowed), "antiSpoofFib", feat.fib, "rejectDenied", feat.reject)
	slog.Debug("nft ruleset applied", "rules", rules)
	return nil
}

func (s *Sandbox) Setup(_ context.Context, id string, lim Limits) (_ Endpoint, err error) {
	if s.pool == nil {
		return nil, errors.New("sandbox network: Init not called")
	}
	idx, err := s.pool.alloc()
	if err != nil {
		return nil, err
	}
	gw, ip := s.pool.addrs(idx)
	t0 := time.Now()
	ep := &sandboxEndpoint{
		s:     s,
		idx:   idx,
		link:  LinkPrefix + strconv.Itoa(idx),
		ip:    ip,
		files: filepath.Join(s.filesDir(), id),
	}
	defer func() {
		if err != nil {
			slog.Warn("sandbox network setup failed, rolled back", "sandboxID", id, "link", ep.link, "err", err)
			_ = ep.Close()
		}
	}()
	nsPath := filepath.Join(s.netnsDir(), id)

	if err := newNetNS(nsPath); err != nil {
		return nil, fmt.Errorf("create netns: %w", err)
	}
	ep.nsPath = nsPath // only now ours to remove on rollback
	ns, err := netns.GetFromPath(ep.nsPath)
	if err != nil {
		return nil, err
	}
	defer ns.Close()

	// Create the peer directly in the sandbox netns: moving it afterwards is
	// slower and holds the RTNL lock longer (substrate actornet).
	veth := &netlink.Veth{
		LinkAttrs:     netlink.LinkAttrs{Name: ep.link, MTU: s.mtu},
		PeerName:      GuestLink,
		PeerNamespace: netlink.NsFd(int(ns)),
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return nil, fmt.Errorf("add veth %s: %w", ep.link, err)
	}
	host, err := netlink.LinkByName(ep.link)
	if err != nil {
		return nil, err
	}
	if err := netlink.AddrAdd(host, &netlink.Addr{IPNet: ipNet(gw)}); err != nil {
		return nil, fmt.Errorf("address %s: %w", ep.link, err)
	}
	if err := netlink.LinkSetUp(host); err != nil {
		return nil, err
	}

	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	if err := configureGuest(h, ip, gw, s.mtu); err != nil {
		return nil, fmt.Errorf("configure sandbox netns: %w", err)
	}
	if err := limitBandwidth(host, h, lim); err != nil {
		return nil, fmt.Errorf("bandwidth %s: %w", ep.link, err)
	}

	if err := os.MkdirAll(ep.files, 0o755); err != nil {
		return nil, err
	}
	var nameservers []string
	if s.relayDNS {
		s.relay.own(ip, id)
		ep.owned = true
		nameservers = []string{gw.String()}
	}
	if err := os.WriteFile(filepath.Join(ep.files, "resolv.conf"), resolvConf(nameservers), 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(ep.files, "hosts"), hostsFile(id, ip), 0o644); err != nil {
		return nil, err
	}
	slog.Debug("sandbox network up", "sandboxID", id, "link", ep.link, "ip", ip, "gw", gw, "mtu", s.mtu,
		"ingressBps", lim.IngressBps, "egressBps", lim.EgressBps, "took", time.Since(t0).String())
	return ep, nil
}

func configureGuest(h *netlink.Handle, ip, gw netip.Addr, mtu int) error {
	lo, err := h.LinkByName("lo")
	if err != nil {
		return err
	}
	if err := h.LinkSetUp(lo); err != nil {
		return err
	}
	eth, err := h.LinkByName(GuestLink)
	if err != nil {
		return err
	}
	if mtu > 0 {
		if err := h.LinkSetMTU(eth, mtu); err != nil {
			return err
		}
	}
	if err := h.AddrAdd(eth, &netlink.Addr{IPNet: ipNet(ip)}); err != nil {
		return err
	}
	if err := h.LinkSetUp(eth); err != nil {
		return err
	}
	// runsc --network=sandbox copies addresses and routes from this netns.
	return h.RouteAdd(&netlink.Route{LinkIndex: eth.Attrs().Index, Gw: net.IP(gw.AsSlice())})
}

func ipNet(a netip.Addr) *net.IPNet {
	return &net.IPNet{IP: net.IP(a.AsSlice()), Mask: net.CIDRMask(30, 32)}
}

type sandboxEndpoint struct {
	s      *Sandbox
	idx    int
	link   string
	ip     netip.Addr
	nsPath string
	files  string
	owned  bool // registered with the DNS relay
	once   sync.Once
}

func (e *sandboxEndpoint) NetNSPath() string { return e.nsPath }
func (e *sandboxEndpoint) IP() string        { return e.ip.String() }
func (e *sandboxEndpoint) Link() string      { return e.link }

func (e *sandboxEndpoint) Files() map[string]string {
	return map[string]string{
		"/etc/resolv.conf": filepath.Join(e.files, "resolv.conf"),
		"/etc/hosts":       filepath.Join(e.files, "hosts"),
	}
}

func (e *sandboxEndpoint) DialSandbox(ctx context.Context, port int) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", net.JoinHostPort(e.ip.String(), strconv.Itoa(port)))
}

// Close is best effort and idempotent: the veth (and its peer), the netns
// mount, the generated files, then the IP block.
// Close tears the network down. The address block goes back to the pool
// only once its veth is gone: a block whose link could not be deleted is
// kept out (quarantined) rather than handed to the next sandbox.
func (e *sandboxEndpoint) Close() error {
	var errs []error
	e.once.Do(func() {
		linkGone := true
		l, err := netlink.LinkByName(e.link)
		switch {
		case err == nil:
			if err := netlink.LinkDel(l); err != nil {
				linkGone = false
				errs = append(errs, fmt.Errorf("delete %s: %w", e.link, err))
			}
		case !isLinkNotFound(err):
			linkGone = false
			errs = append(errs, fmt.Errorf("lookup %s: %w", e.link, err))
		}
		if e.nsPath != "" {
			removeNetNS(e.nsPath)
		}
		if err := os.RemoveAll(e.files); err != nil {
			errs = append(errs, err)
		}
		if e.owned {
			e.s.relay.disown(e.ip)
		}
		if linkGone {
			e.s.pool.release(e.idx)
		} else {
			slog.Error("sandbox address block quarantined: its veth could not be removed", "link", e.link, "idx", e.idx, "err", errors.Join(errs...))
		}
	})
	return errors.Join(errs...)
}

func isLinkNotFound(err error) bool {
	var nf netlink.LinkNotFoundError
	return errors.As(err, &nf)
}

// podAddrs lists the Pod's own IPv4 interface prefixes (not sandbox veths).
func podAddrs() []string {
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		if a.IP.IsLoopback() || strings.HasPrefix(a.Label, LinkPrefix) {
			continue
		}
		out = append(out, a.IPNet.String())
	}
	return out
}

// newNetNS creates a network namespace and pins it with a bind mount at path.
// The unshare happens on a dedicated, locked OS thread that is never
// unlocked: when the goroutine returns, Go discards the thread together with
// its namespace, so no other goroutine can ever run in it.
func newNetNS(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return err
	}
	f.Close()
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			errc <- fmt.Errorf("unshare: %w", err)
			return
		}
		src := fmt.Sprintf("/proc/self/task/%d/ns/net", unix.Gettid())
		if err := unix.Mount(src, path, "none", unix.MS_BIND, ""); err != nil {
			errc <- fmt.Errorf("bind mount: %w", err)
			return
		}
		errc <- nil
	}()
	if err := <-errc; err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func removeNetNS(path string) {
	if err := unix.Unmount(path, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		slog.Warn("unmount netns", "path", path, "err", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("remove netns", "path", path, "err", err)
	}
}

// sharedMountDir makes dir a shared mount point, as `ip netns` does for
// /run/netns, so netns mounts below it propagate to mount namespaces created
// later (runsc gofer/sandbox).
func sharedMountDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	err := unix.Mount("", dir, "none", unix.MS_SHARED|unix.MS_REC, "")
	if errors.Is(err, unix.EINVAL) { // not a mount point yet
		if err := unix.Mount(dir, dir, "none", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return err
		}
		err = unix.Mount("", dir, "none", unix.MS_SHARED|unix.MS_REC, "")
	}
	return err
}

// uplinkMTU is the MTU of the Pod's default route link (overlay CNIs often
// use less than 1500). Sandbox veths use the same, so egress never exceeds it.
// uplinkMTU: the MTU of the Pod's route to the outside, else of eth0,
// else 1500 (logged: an overlay CNI may need less).
func uplinkMTU() int {
	routes, err := netlink.RouteGet(net.ParseIP("1.1.1.1"))
	if err == nil && len(routes) > 0 {
		if l, err := netlink.LinkByIndex(routes[0].LinkIndex); err == nil && l.Attrs().MTU > 0 {
			return l.Attrs().MTU
		}
	}
	if l, err := netlink.LinkByName("eth0"); err == nil && l.Attrs().MTU > 0 {
		slog.Warn("no default route; using eth0's MTU for sandboxes", "mtu", l.Attrs().MTU, "err", err)
		return l.Attrs().MTU
	}
	slog.Warn("cannot determine the Pod MTU; using 1500", "err", err)
	return 1500
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return line
}
