// Package network gives each sandbox its network and a way to dial into it.
// See docs/04-network.md.
package network

import (
	"context"
	"net"
)

// Endpoint is one sandbox's network.
type Endpoint interface {
	// NetNSPath is the runtime netns for the OCI spec ("" = none).
	NetNSPath() string
	// Files are bind-mounted read-only into the sandbox (guest path -> host path),
	// e.g. /etc/resolv.conf and /etc/hosts.
	Files() map[string]string
	// IP is the sandbox's address and Link the Pod-side veth ("" if none).
	// Both are local to the Worker Pod (docs/04-network.md §1): for display and
	// troubleshooting only; clients go through the Workerlet proxy.
	IP() string
	Link() string
	// DialSandbox connects to a TCP port inside the sandbox (ingress).
	DialSandbox(ctx context.Context, port int) (net.Conn, error)
	// Close tears the network down. Idempotent.
	Close() error
}

// Limits are a sandbox's network caps in bits/s (0 = none): ingress into
// the sandbox, egress out of it.
type Limits struct {
	IngressBps int64
	EgressBps  int64
}

type Network interface {
	Setup(ctx context.Context, sandboxID string, lim Limits) (Endpoint, error)
	// Init runs once at startup: removes leftovers of a previous Workerlet
	// process and prepares the Pod (e.g. firewall rules).
	Init(ctx context.Context) error
}
