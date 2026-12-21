package network

import (
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"
)

var loopback = netip.MustParsePrefix("127.0.0.0/8")

// fakeUpstream answers every query with the given rcode, over UDP and TCP on
// the same port. It returns that port.
func fakeUpstream(t *testing.T, rcode byte) string {
	t.Helper()
	answer := func(q []byte) []byte {
		a := append([]byte(nil), q...)
		a[2] |= 0x80                 // QR
		a[3] = a[3]&0xf0 | rcode     // RCODE
		return append(a, 0xde, 0xad) // marks the answer as coming from upstream
	}
	uc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := uc.LocalAddr().(*net.UDPAddr).Port
	tl, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Skipf("TCP port %d busy: %v", port, err)
	}
	t.Cleanup(func() { uc.Close(); tl.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := uc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			uc.WriteToUDP(answer(buf[:n]), from)
		}
	}()
	go func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					q, err := readTCPMsg(c)
					if err != nil {
						return
					}
					writeTCPMsg(c, answer(q))
				}
			}()
		}
	}()
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func readTCPMsg(c net.Conn) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	m := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err := io.ReadFull(c, m)
	return m, err
}

func writeTCPMsg(c net.Conn, m []byte) {
	c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(m))), m...))
}

func query(id uint16) []byte {
	q := make([]byte, dnsHeaderLen)
	binary.BigEndian.PutUint16(q, id)
	q[5] = 1 // QDCOUNT (content does not matter to the relay)
	return q
}

func startRelay(t *testing.T, allow netip.Prefix, upstreams ...string) string {
	t.Helper()
	r := &dnsRelay{upstreams: upstreams, allow: allow, timeout: 300 * time.Millisecond, idle: time.Second, perSource: 4, inFlight: map[netip.Addr]int{}}
	// Pick a free port usable for both UDP and TCP.
	for i := 0; i < 10; i++ {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()
		if closeFn, err := r.listen(addr); err == nil {
			t.Cleanup(closeFn)
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

func askRelayUDP(t *testing.T, relay string, q []byte) ([]byte, error) {
	t.Helper()
	c, err := net.Dial("udp4", relay)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	c.Write(q)
	buf := make([]byte, 65535)
	n, err := c.Read(buf)
	return buf[:n], err
}

func TestDNSRelayUDP(t *testing.T) {
	relay := startRelay(t, loopback, fakeUpstream(t, 0))
	a, err := askRelayUDP(t, relay, query(0x1234))
	if err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint16(a) != 0x1234 || a[2]&0x80 == 0 || a[len(a)-1] != 0xad {
		t.Fatalf("bad answer % x", a)
	}
}

func TestDNSRelayUDPFailover(t *testing.T) {
	// A dead upstream (nothing listening) and a SERVFAIL one come first.
	relay := startRelay(t, loopback, "127.0.0.1:1", fakeUpstream(t, 2), fakeUpstream(t, 0))
	a, err := askRelayUDP(t, relay, query(7))
	if err != nil {
		t.Fatal(err)
	}
	if a[3]&0x0f != 0 {
		t.Fatalf("want NOERROR from the third upstream, got rcode %d", a[3]&0x0f)
	}

	// All upstreams fail: the last failure answer is passed back.
	relay = startRelay(t, loopback, fakeUpstream(t, 5), fakeUpstream(t, 2))
	a, err = askRelayUDP(t, relay, query(8))
	if err != nil {
		t.Fatal(err)
	}
	if a[3]&0x0f != 2 {
		t.Fatalf("want SERVFAIL, got rcode %d", a[3]&0x0f)
	}
}

func TestDNSRelayTCP(t *testing.T) {
	relay := startRelay(t, loopback, "127.0.0.1:1", fakeUpstream(t, 0))
	c, err := net.Dial("tcp4", relay)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	// Two pipelined queries, then a half-close: both answers still arrive.
	writeTCPMsg(c, query(1))
	writeTCPMsg(c, query(2))
	c.(*net.TCPConn).CloseWrite()
	for _, id := range []uint16{1, 2} {
		a, err := readTCPMsg(c)
		if err != nil {
			t.Fatal(err)
		}
		if binary.BigEndian.Uint16(a) != id || a[len(a)-1] != 0xad {
			t.Fatalf("bad answer % x", a)
		}
	}
}

func TestDNSRelaySourceNotAllowed(t *testing.T) {
	relay := startRelay(t, netip.MustParsePrefix("10.250.0.0/16"), fakeUpstream(t, 0))
	if _, err := askRelayUDP(t, relay, query(1)); err == nil {
		t.Fatal("a source outside the sandbox subnet must get no answer")
	}
	c, err := net.Dial("tcp4", relay)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	writeTCPMsg(c, query(1))
	if _, err := readTCPMsg(c); err == nil {
		t.Fatal("TCP from outside the sandbox subnet must be closed")
	}
}

func TestDNSRelayPerSourceLimit(t *testing.T) {
	r := &dnsRelay{allow: loopback, perSource: 2, inFlight: map[netip.Addr]int{}}
	a := netip.MustParseAddr("127.0.0.2")
	if !r.admit(a) || !r.admit(a) {
		t.Fatal("first two must be admitted")
	}
	if r.admit(a) {
		t.Fatal("third must be refused")
	}
	if !r.admit(netip.MustParseAddr("127.0.0.3")) {
		t.Fatal("other sources have their own limit")
	}
	r.release(a)
	if !r.admit(a) {
		t.Fatal("a released slot must be reusable")
	}
	r.release(a)
	r.release(a)
	if len(r.inFlight) != 1 {
		t.Fatalf("idle sources must be forgotten: %v", r.inFlight)
	}
}

func TestQnameAndOwner(t *testing.T) {
	q := append(make([]byte, dnsHeaderLen), 3, 'w', 'w', 'w', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1)
	if got := qname(q); got != "www.example.com" {
		t.Fatalf("qname %q", got)
	}
	if qname(q[:dnsHeaderLen+3]) != "" {
		t.Fatal("truncated question must give empty name")
	}
	r := &dnsRelay{}
	a := netip.MustParseAddr("10.250.0.2")
	r.own(a, "sbx-1")
	if v, _ := r.owners.Load(a); v != "sbx-1" {
		t.Fatal("owner not registered")
	}
	r.disown(a)
	if _, ok := r.owners.Load(a); ok {
		t.Fatal("owner not forgotten")
	}
}

// Queries in flight together each get their own answer (the read buffers
// are pooled and reused).
func TestDNSRelayUDPConcurrent(t *testing.T) {
	relay := startRelay(t, loopback, fakeUpstream(t, 0))
	// Two per round: with the previous round's two not yet released, still
	// within perSource (4).
	for round := 0; round < 40; round++ {
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			id := uint16(round*2 + i + 1)
			go func() {
				a, err := askRelayUDP(t, relay, query(id))
				if err == nil && (len(a) < dnsHeaderLen || binary.BigEndian.Uint16(a) != id) {
					err = io.ErrUnexpectedEOF
				}
				errs <- err
			}()
		}
		for i := 0; i < 2; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}
