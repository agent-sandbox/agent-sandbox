package network

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"
)

// dnsRelay answers the sandboxes' DNS queries on port 53 of the Pod netns,
// over UDP and TCP, by asking the upstream nameservers itself. The queries
// then leave from the Pod and resolve exactly as the Pod's own do: on eklet
// (TKE serverless nodes) a Service ClusterIP such as kube-dns is translated
// only for connections the Pod opens, not for sandbox packets the Pod
// forwards (docs/04-network.md §5).
//
// Messages pass through unparsed; only the header is checked, as a stub
// resolver would. A sandbox's resolv.conf names its own gateway address.
type dnsRelay struct {
	upstreams []string      // host:port, tried in order
	allow     netip.Prefix  // only sources in it are answered: the sandbox subnet
	timeout   time.Duration // per upstream attempt (UDP), dial timeout (TCP)
	idle      time.Duration // a TCP connection is closed after this long without data
	perSource int           // in-flight UDP queries plus open TCP connections per sandbox

	mu       sync.Mutex
	inFlight map[netip.Addr]int

	owners sync.Map // netip.Addr -> sandbox ID: who a source address belongs to (audit log)
}

// own and disown keep the address-to-sandbox map the query log reads.
func (r *dnsRelay) own(a netip.Addr, id string) { r.owners.Store(a, id) }
func (r *dnsRelay) disown(a netip.Addr)         { r.owners.Delete(a) }

// logQuery is the audit record of one answered UDP query (Debug): type=network,
// the sandbox behind the source address (empty if unknown), the name asked, and
// how long the upstreams took. TCP is a raw pipe and not logged.
func (r *dnsRelay) logQuery(from netip.Addr, q []byte, took time.Duration) {
	if !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	id, _ := r.owners.Load(from)
	sid, _ := id.(string)
	slog.Debug("request", "type", "network", "sandboxID", sid, "ip", from.String(), "qname", qname(q),
		"took", took.Round(time.Millisecond).String())
}

// qname returns the question name of a DNS query ("example.com"; "." for the
// root), or "" if the message is malformed. The question is never compressed.
func qname(q []byte) string {
	var b []byte
	for i := dnsHeaderLen; i < len(q); {
		n := int(q[i])
		if n == 0 {
			if len(b) == 0 {
				return "."
			}
			return string(b[:len(b)-1])
		}
		if n&0xc0 != 0 || i+1+n > len(q) {
			return ""
		}
		b = append(b, q[i+1:i+1+n]...)
		b = append(b, '.')
		i += 1 + n
	}
	return ""
}

const (
	dnsHeaderLen = 12
	dnsPort      = 53
)

func newDNSRelay(upstreams []string, allow netip.Prefix) *dnsRelay {
	ups := make([]string, len(upstreams))
	for i, u := range upstreams {
		ups[i] = net.JoinHostPort(u, "53")
	}
	return &dnsRelay{
		upstreams: ups,
		allow:     allow,
		timeout:   2 * time.Second,
		idle:      10 * time.Second,
		perSource: 64,
		inFlight:  map[netip.Addr]int{},
	}
}

// listen binds addr ("host:port") for UDP and TCP and serves both until the
// returned function closes them.
func (r *dnsRelay) listen(addr string) (closeFn func(), err error) {
	uaddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	uc, err := net.ListenUDP("udp4", uaddr)
	if err != nil {
		return nil, err
	}
	tl, err := net.Listen("tcp4", addr)
	if err != nil {
		uc.Close()
		return nil, err
	}
	go r.serveUDP(uc)
	go r.serveTCP(tl)
	return func() { uc.Close(); tl.Close() }, nil
}

// admit checks the source and takes one of its slots; release returns it.
func (r *dnsRelay) admit(a netip.Addr) bool {
	a = a.Unmap()
	if !r.allow.Contains(a) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight[a] >= r.perSource {
		return false
	}
	r.inFlight[a]++
	return true
}

func (r *dnsRelay) release(a netip.Addr) {
	a = a.Unmap()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight[a]--; r.inFlight[a] <= 0 {
		delete(r.inFlight, a)
	}
}

func (r *dnsRelay) serveUDP(c *net.UDPConn) {
	buf := make([]byte, 65535)
	for {
		n, from, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("dns relay: udp read", "err", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if n < dnsHeaderLen || buf[2]&0x80 != 0 { // too short, or a response
			continue
		}
		if !r.admit(from.Addr()) {
			slog.Debug("dns relay: query dropped (source not allowed or too many in flight)", "from", from)
			continue
		}
		q := append([]byte(nil), buf[:n]...)
		go func() {
			defer r.release(from.Addr())
			start := time.Now()
			if resp := r.exchangeUDP(q); resp != nil {
				_, _ = c.WriteToUDPAddrPort(resp, from)
				r.logQuery(from.Addr(), q, time.Since(start))
			}
		}()
	}
}

// exchangeUDP asks the upstreams in order and returns the first good answer.
// SERVFAIL, NOTIMP and REFUSED move on to the next upstream; if all fail, the
// last such answer is returned so the client gets a reply, not a timeout.
func (r *dnsRelay) exchangeUDP(q []byte) []byte {
	var last []byte
	for _, up := range r.upstreams {
		resp, err := r.askUDP(up, q)
		if err != nil {
			slog.Debug("dns relay: upstream failed", "upstream", up, "err", err)
			continue
		}
		switch resp[3] & 0x0f {
		case 2, 4, 5: // SERVFAIL, NOTIMP, REFUSED
			last = resp
			continue
		}
		return resp
	}
	return last
}

func (r *dnsRelay) askUDP(up string, q []byte) ([]byte, error) {
	c, err := net.DialTimeout("udp", up, r.timeout)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(r.timeout)); err != nil {
		return nil, err
	}
	if _, err := c.Write(q); err != nil {
		return nil, err
	}
	bp := udpBufs.Get().(*[]byte)
	defer udpBufs.Put(bp)
	buf := *bp
	for { // a connected socket gets only this upstream's datagrams; skip strays
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		if n >= dnsHeaderLen && buf[0] == q[0] && buf[1] == q[1] && buf[2]&0x80 != 0 {
			return append([]byte(nil), buf[:n]...), nil // the buffer goes back to the pool
		}
	}
}

// udpBufs holds read buffers for upstream answers (the largest UDP
// datagram): one per query in flight, reused instead of allocated per query.
var udpBufs = sync.Pool{New: func() any { b := make([]byte, 65535); return &b }}

func (r *dnsRelay) serveTCP(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("dns relay: tcp accept", "err", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		src := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()
		if !r.admit(src) {
			slog.Debug("dns relay: connection refused (source not allowed or too many open)", "from", c.RemoteAddr())
			c.Close()
			continue
		}
		go func() {
			defer r.release(src)
			r.relayTCP(c)
		}()
	}
}

// relayTCP pipes one client connection to one upstream connection. DNS over
// TCP is length-prefixed messages (RFC 1035 §4.2.2), so the byte stream is
// passed through as is, pipelined queries included. The client half-closing
// is passed on; the connection ends when the upstream side ends or idles out.
func (r *dnsRelay) relayTCP(c net.Conn) {
	defer c.Close()
	var up net.Conn
	for _, u := range r.upstreams {
		var err error
		if up, err = net.DialTimeout("tcp", u, r.timeout); err == nil {
			break
		}
		slog.Debug("dns relay: upstream failed", "upstream", u, "err", err)
	}
	if up == nil {
		return
	}
	defer up.Close()
	go func() {
		copyIdle(up, c, r.idle)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	copyIdle(c, up, r.idle)
}

// copyIdle copies src to dst until EOF, an error, or idle without data.
func copyIdle(dst, src net.Conn, idle time.Duration) {
	buf := make([]byte, 4096)
	for {
		_ = src.SetReadDeadline(time.Now().Add(idle))
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
