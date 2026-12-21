package network

import (
	"fmt"
	"math"
	"time"

	"github.com/vishvananda/netlink"
)

const (
	// shapeLatency bounds the tbf queue (as the CNI bandwidth plugin's latency).
	shapeLatency = 25 * time.Millisecond
	// minBurst must exceed a GSO packet (gVisor sends ~64KiB ones): a larger
	// packet would never fit the bucket and always be dropped.
	minBurst = 256 << 10
)

// limitBandwidth shapes the sandbox's traffic with a tbf qdisc on each end of
// its veth pair, where that traffic leaves (docs/04-network.md §2):
//
//	ingress (into the sandbox): Pod-side veth asb<n>
//	egress (out of the sandbox): sandbox-side eth0, in the sandbox netns
//
// Shaping queues packets; policing (dropping above the rate on the Pod side)
// was tried first and is unusable: gVisor's TCP recovers so slowly from the
// drops that a 100M cap yielded 1.3 Mbit/s (8 Gbit/s without it).
// The qdiscs live in the kernel, out of the sandbox's reach (its netstack is
// gVisor's), and go away with the veth. Needs only sch_tbf.
func limitBandwidth(host netlink.Link, guest *netlink.Handle, lim Limits) error {
	if lim.IngressBps > 0 {
		if err := netlink.QdiscAdd(tbf(host, lim.IngressBps)); err != nil {
			return fmt.Errorf("ingress tbf: %w", err)
		}
	}
	if lim.EgressBps > 0 {
		eth, err := guest.LinkByName(GuestLink)
		if err != nil {
			return err
		}
		if err := guest.QdiscAdd(tbf(eth, lim.EgressBps)); err != nil {
			return fmt.Errorf("egress tbf: %w", err)
		}
	}
	return nil
}

func tbf(link netlink.Link, bitsPerSec int64) *netlink.Tbf {
	rate := uint64(bitsPerSec / 8)
	burst := uint32(min(max(rate/100, minBurst), math.MaxUint32/2)) // 10ms, at least minBurst
	return &netlink.Tbf{
		QdiscAttrs: netlink.QdiscAttrs{LinkIndex: link.Attrs().Index, Handle: netlink.MakeHandle(1, 0), Parent: netlink.HANDLE_ROOT},
		Rate:       rate,
		Buffer:     netlink.Xmittime(rate, burst),
		Limit:      uint32(min(rate*uint64(shapeLatency)/uint64(time.Second)+uint64(burst), math.MaxUint32)),
	}
}
