package transport

import "sync/atomic"

// OuterTraffic counts UDP payload bytes and packets at the tunnel boundary.
// It includes encapsulation and control traffic, excluding IP/UDP headers and
// traffic on the local sockets that forward Apollo's ports.
type OuterTraffic struct {
	RxBytes, TxBytes     int64
	RxPackets, TxPackets int64
}

type outerTrafficCounters struct {
	outerRxBytes, outerTxBytes atomic.Int64
	rxPackets, txPackets       atomic.Int64
}

func (c *outerTrafficCounters) received(n int) {
	if n > 0 {
		c.outerRxBytes.Add(int64(n))
		c.rxPackets.Add(1)
	}
}

func (c *outerTrafficCounters) sent(n int) {
	if n > 0 {
		c.outerTxBytes.Add(int64(n))
		c.txPackets.Add(1)
	}
}

func (c *outerTrafficCounters) snapshot() OuterTraffic {
	return OuterTraffic{
		RxBytes: c.outerRxBytes.Load(), TxBytes: c.outerTxBytes.Load(),
		RxPackets: c.rxPackets.Load(), TxPackets: c.txPackets.Load(),
	}
}
