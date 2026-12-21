package network

import (
	"context"
	"net"
	"strconv"
)

// Dev provides no isolation: DialSandbox connects to Target (any port), or to
// 127.0.0.1:<port> when Target is empty. For control-plane development with
// the fake runtime, e.g. pointing Target at a locally running envd.
type Dev struct{ Target string }

func (d Dev) Setup(context.Context, string, Limits) (Endpoint, error) {
	return devEndpoint{d.Target}, nil
}
func (Dev) Init(context.Context) error { return nil }

type devEndpoint struct{ target string }

func (devEndpoint) NetNSPath() string        { return "" }
func (devEndpoint) IP() string               { return "" }
func (devEndpoint) Link() string             { return "" }
func (devEndpoint) Files() map[string]string { return nil }
func (devEndpoint) Close() error             { return nil }

func (e devEndpoint) DialSandbox(ctx context.Context, port int) (net.Conn, error) {
	addr := e.target
	if addr == "" {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}
