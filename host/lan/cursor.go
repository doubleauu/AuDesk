package lan

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"net/netip"
	"time"

	"audesk/protocol"
	"audesk/transport"
)

const (
	lanCursorMaxLeases          = 4
	lanCursorMaxLeasesPerIP     = 2
	lanCursorLeaseTTL           = 6 * time.Second
	lanCursorSweepInterval      = time.Second
	lanCursorMinPushInterval    = 16 * time.Millisecond
	lanCursorSubRateWindow      = time.Second
	lanCursorMaxSubPerSec       = 8
	lanCursorMaxPreAuthSubSec   = 1024
	lanCursorMaxConsumedCookies = 128
	lanCursorPacketQueueSize    = 32
	lanCursorCookieBucketSec    = 5
)

// CursorConfig wires the shared host CursorHub and local stream-activity probe
// into the existing UDP 49017 LAN listener without opening any new ports.
type CursorConfig struct {
	CursorSource    transport.CursorSource
	IsStreamActive  func() bool
	OnActiveChanged func(active bool)
	StreamChange    <-chan struct{}
	LeaseTTL        time.Duration
	SweepInterval   time.Duration
	MinPushInterval time.Duration
}

type lanCursorPacket struct {
	src    net.UDPAddr
	peerIP netip.Addr
	data   [protocol.LanCursorControlSize]byte
}

type lanCursorLease struct {
	leaseID       [8]byte
	src           net.UDPAddr
	peerIP        netip.Addr
	peerPort      uint16
	expiresAt     time.Time
	lastClientSeq uint64
}

func (c CursorConfig) enabled() bool {
	return c.CursorSource != nil && c.IsStreamActive != nil
}

func (c CursorConfig) leaseTTL() time.Duration {
	if c.LeaseTTL > 0 {
		return c.LeaseTTL
	}
	return lanCursorLeaseTTL
}

func (c CursorConfig) sweepInterval() time.Duration {
	if c.SweepInterval > 0 {
		return c.SweepInterval
	}
	return lanCursorSweepInterval
}

func (c CursorConfig) minPushInterval() time.Duration {
	if c.MinPushInterval > 0 {
		return c.MinPushInterval
	}
	return lanCursorMinPushInterval
}

func serveLANCursor(conn *net.UDPConn, keys protocol.LanCursorKeys, cfg CursorConfig, packets <-chan lanCursorPacket, done chan<- struct{}) {
	defer close(done)
	var cookieSecret [32]byte
	if _, err := rand.Read(cookieSecret[:]); err != nil {
		return
	}

	leaseTTL := cfg.leaseTTL()
	sweepEvery := cfg.sweepInterval()
	minPush := cfg.minPushInterval()

	leases := make(map[[8]byte]*lanCursorLease, lanCursorMaxLeases)
	consumedCookies := make(map[[8]byte]int64, 32)
	subTimes := make(map[netip.Addr][]time.Time, 16)
	var preAuthWindowStart time.Time
	var preAuthSubCount int

	var (
		updates      <-chan protocol.CursorSnapshot
		unsubscribe  func()
		activeState  bool
		latestSnap   *protocol.CursorSnapshot
		dirty        bool
		lastPushAt   time.Time
		pushTimer    *time.Timer
		pushTimerC   <-chan time.Time
		sweepTicker  *time.Ticker
		sweepTickerC <-chan time.Time
	)

	setActive := func(active bool) {
		if activeState == active {
			return
		}
		activeState = active
		if cfg.OnActiveChanged != nil {
			cfg.OnActiveChanged(active)
		}
	}

	stopPushTimer := func() {
		if pushTimer != nil {
			if !pushTimer.Stop() {
				select {
				case <-pushTimer.C:
				default:
				}
			}
		}
		pushTimerC = nil
	}

	armPushTimer := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if pushTimer == nil {
			pushTimer = time.NewTimer(d)
		} else {
			stopPushTimer()
			pushTimer.Reset(d)
		}
		pushTimerC = pushTimer.C
	}

	stopSubscription := func() {
		if unsubscribe != nil {
			unsubscribe()
			unsubscribe = nil
		}
		updates = nil
		latestSnap = nil
		dirty = false
		stopPushTimer()
		if sweepTicker != nil {
			sweepTicker.Stop()
			sweepTicker = nil
			sweepTickerC = nil
		}
		setActive(false)
	}
	defer stopSubscription()

	ensureSubscription := func() {
		if unsubscribe != nil {
			return
		}
		updates, unsubscribe = cfg.CursorSource.SubscribeCursor()
		sweepTicker = time.NewTicker(sweepEvery)
		sweepTickerC = sweepTicker.C
		setActive(true)
	}

	computeCookie := func(ip netip.Addr, port uint16, nonce [16]byte, bucket int64) [8]byte {
		var msg [4 + 2 + 8 + 16 + 8]byte
		ip4 := ip.As4()
		copy(msg[0:4], ip4[:])
		binary.BigEndian.PutUint16(msg[4:6], port)
		copy(msg[6:14], keys.KeyID[:])
		copy(msg[14:30], nonce[:])
		binary.BigEndian.PutUint64(msg[30:38], uint64(bucket))
		m := hmac.New(sha256.New, cookieSecret[:])
		m.Write(msg[:])
		var out [8]byte
		copy(out[:], m.Sum(nil)[:8])
		return out
	}

	allowPreAuthSub := func(now time.Time) bool {
		if preAuthWindowStart.IsZero() || now.Sub(preAuthWindowStart) >= lanCursorSubRateWindow {
			preAuthWindowStart = now
			preAuthSubCount = 1
			return true
		}
		if preAuthSubCount >= lanCursorMaxPreAuthSubSec {
			return false
		}
		preAuthSubCount++
		return true
	}

	allowSubRate := func(ip netip.Addr, now time.Time) bool {
		cutoff := now.Add(-lanCursorSubRateWindow)
		if len(subTimes) >= 64 {
			for k, ts := range subTimes {
				if len(ts) == 0 || !ts[len(ts)-1].After(cutoff) {
					delete(subTimes, k)
				}
			}
			if _, exists := subTimes[ip]; !exists && len(subTimes) >= 64 {
				return false
			}
		}
		list := subTimes[ip]
		kept := list[:0]
		for _, t := range list {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) >= lanCursorMaxSubPerSec {
			subTimes[ip] = kept
			return false
		}
		subTimes[ip] = append(kept, now)
		return true
	}

	pruneConsumedCookies := func(currentBucket int64) {
		for id, expiresBucket := range consumedCookies {
			if expiresBucket <= currentBucket {
				delete(consumedCookies, id)
			}
		}
	}

	sendSnapshotTo := func(lease *lanCursorLease, snap protocol.CursorSnapshot) {
		wire, err := protocol.EncodeLanCursorSnapshot(keys, lease.leaseID, snap)
		if err != nil {
			return
		}
		_, _ = conn.WriteToUDP(wire[:], &lease.src)
	}

	fanoutLatest := func(now time.Time) {
		if latestSnap == nil || len(leases) == 0 {
			dirty = false
			return
		}
		snap := *latestSnap
		for id, lease := range leases {
			if !lease.expiresAt.After(now) {
				delete(leases, id)
				continue
			}
			sendSnapshotTo(lease, snap)
		}
		lastPushAt = now
		dirty = false
		if len(leases) == 0 {
			stopSubscription()
		}
	}

	expireLeases := func(now time.Time) {
		pruneConsumedCookies(now.Unix() / lanCursorCookieBucketSec)
		if len(leases) == 0 {
			return
		}
		if !cfg.IsStreamActive() {
			clear(leases)
			stopSubscription()
			return
		}
		for id, lease := range leases {
			if !lease.expiresAt.After(now) {
				delete(leases, id)
			}
		}
		if len(leases) == 0 {
			stopSubscription()
		}
	}

	handlePacket := func(pkt lanCursorPacket) {
		now := time.Now()
		magic := string(pkt.data[0:4])
		port := uint16(pkt.src.Port)

		switch magic {
		case protocol.LanCursorMagicSub:
			// Cheap header + keyID pre-check and independent global CPU budget before MAC verification;
			// authenticated per-IP rate limiting runs ONLY after MAC succeeds so forged SUB packets
			// can never exhaust a legitimate client's quota.
			if pkt.data[4] != protocol.LanCursorVersion || !hmac.Equal(pkt.data[5:13], keys.KeyID[:]) {
				return
			}
			if !allowPreAuthSub(now) {
				return
			}
			nonce, err := protocol.DecodeLanCursorSub(pkt.data[:], keys)
			if err != nil {
				return
			}
			if !allowSubRate(pkt.peerIP, now) {
				return
			}
			// Stateless challenge (zero state allocated before return-routability proof; exact 69B -> 69B).
			cookie := computeCookie(pkt.peerIP, port, nonce, now.Unix()/lanCursorCookieBucketSec)
			challenge := protocol.EncodeLanCursorChallenge(keys, nonce, cookie)
			_, _ = conn.WriteToUDP(challenge[:], &pkt.src)

		case protocol.LanCursorMagicConfirm:
			nonce, leaseID, err := protocol.DecodeLanCursorConfirm(pkt.data[:], keys)
			if err != nil {
				return
			}
			bucket := now.Unix() / lanCursorCookieBucketSec
			curCookie := computeCookie(pkt.peerIP, port, nonce, bucket)
			prevCookie := computeCookie(pkt.peerIP, port, nonce, bucket-1)
			var matchedBucket int64
			switch {
			case hmac.Equal(leaseID[:], curCookie[:]):
				matchedBucket = bucket
			case hmac.Equal(leaseID[:], prevCookie[:]):
				matchedBucket = bucket - 1
			default:
				return
			}
			expireLeases(now)
			if !cfg.IsStreamActive() {
				return
			}
			if existing, ok := leases[leaseID]; ok {
				if existing.peerIP != pkt.peerIP || existing.peerPort != port {
					return
				}
				// Idempotent duplicate CONFIRM: never extend TTL or reset lastClientSeq.
				if latestSnap != nil {
					sendSnapshotTo(existing, *latestSnap)
				}
				return
			}
			// Reject replayed CONFIRM for any cookie already consumed during the active validity window
			// (prevents resurrecting a stopped or expired lease).
			if _, consumed := consumedCookies[leaseID]; consumed {
				return
			}
			if len(consumedCookies) >= lanCursorMaxConsumedCookies {
				pruneConsumedCookies(bucket)
				if len(consumedCookies) >= lanCursorMaxConsumedCookies {
					return
				}
			}
			if len(leases) >= lanCursorMaxLeases {
				return
			}
			perIP := 0
			for _, l := range leases {
				if l.peerIP == pkt.peerIP {
					perIP++
				}
			}
			if perIP >= lanCursorMaxLeasesPerIP {
				return
			}
			lease := &lanCursorLease{
				leaseID:   leaseID,
				src:       pkt.src,
				peerIP:    pkt.peerIP,
				peerPort:  port,
				expiresAt: now.Add(leaseTTL),
			}
			consumedCookies[leaseID] = matchedBucket + 2
			leases[leaseID] = lease
			ensureSubscription()
			if latestSnap != nil {
				sendSnapshotTo(lease, *latestSnap)
			}

		case protocol.LanCursorMagicRenew:
			leaseID, clientSeq, err := protocol.DecodeLanCursorLeaseControl(pkt.data[:], protocol.LanCursorMagicRenew, keys)
			if err != nil {
				return
			}
			lease, ok := leases[leaseID]
			if !ok || lease.peerIP != pkt.peerIP || lease.peerPort != port {
				return
			}
			if !lease.expiresAt.After(now) {
				delete(leases, leaseID)
				if len(leases) == 0 {
					stopSubscription()
				}
				return
			}
			if clientSeq <= lease.lastClientSeq {
				return
			}
			if !cfg.IsStreamActive() {
				delete(leases, leaseID)
				if len(leases) == 0 {
					stopSubscription()
				}
				return
			}
			lease.lastClientSeq = clientSeq
			lease.expiresAt = now.Add(leaseTTL)
			if latestSnap != nil {
				sendSnapshotTo(lease, *latestSnap)
			}

		case protocol.LanCursorMagicStop:
			leaseID, clientSeq, err := protocol.DecodeLanCursorLeaseControl(pkt.data[:], protocol.LanCursorMagicStop, keys)
			if err != nil {
				return
			}
			lease, ok := leases[leaseID]
			if !ok || lease.peerIP != pkt.peerIP || lease.peerPort != port {
				return
			}
			if !lease.expiresAt.After(now) {
				delete(leases, leaseID)
				if len(leases) == 0 {
					stopSubscription()
				}
				return
			}
			if clientSeq <= lease.lastClientSeq {
				return
			}
			delete(leases, leaseID)
			if len(leases) == 0 {
				stopSubscription()
			}
		}
	}

	for {
		select {
		case pkt, open := <-packets:
			if !open {
				return
			}
			handlePacket(pkt)

		case snap, open := <-updates:
			if !open {
				stopSubscription()
				clear(leases)
				continue
			}
			snapCopy := snap
			latestSnap = &snapCopy
			dirty = true
			now := time.Now()
			if lastPushAt.IsZero() || now.Sub(lastPushAt) >= minPush {
				stopPushTimer()
				fanoutLatest(now)
			} else if pushTimerC == nil {
				armPushTimer(minPush - now.Sub(lastPushAt))
			}

		case <-pushTimerC:
			pushTimerC = nil
			if dirty {
				fanoutLatest(time.Now())
			}

		case now := <-sweepTickerC:
			expireLeases(now)

		case <-cfg.StreamChange:
			expireLeases(time.Now())
		}
	}
}
