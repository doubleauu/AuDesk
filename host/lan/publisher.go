package lan

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"audesk/protocol"
)

const (
	RequestTag       = "APQ1"
	ReplyTag         = "APR1"
	ProbePrefixSize  = 20
	ProbeMessageSize = ProbePrefixSize + sha256.Size // 52 bytes
	ScanInterval     = 5 * time.Second
	PublishInterval  = 20 * time.Second
	DefaultKeyTTL    = 30 * time.Minute
)

var excludedAdapterTokens = []string{
	"wireguard", "wg-audesk", "apollo-", "tailscale", "vethernet", "virtualbox",
	"vmware", "docker", "wsl", "tun", "tap", "wintun", "clash",
	"hyper-v", "bluetooth", "npcap", "zerotier", "loopback", "teredo",
}

type InterfaceCandidate struct {
	Name   string
	IP     netip.Addr
	Prefix netip.Prefix
	IPv6   string
}

type Status struct {
	Active        bool   `json:"active"`
	InterfaceName string `json:"interface_name,omitempty"`
	IPv4          string `json:"ipv4,omitempty"`
	Prefix        int    `json:"prefix,omitempty"`
	UDPPort       int    `json:"udp_port,omitempty"`
	LastPublished int64  `json:"last_published,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

// ComputeProbeReply validates a 52-byte APQ1 request and produces the 52-byte APR1 reply.
func ComputeProbeReply(request, key []byte) ([]byte, bool) {
	if len(request) != ProbeMessageSize || len(key) < 16 || string(request[:4]) != RequestTag {
		return nil, false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(request[:ProbePrefixSize])
	if !hmac.Equal(mac.Sum(nil), request[ProbePrefixSize:]) {
		return nil, false
	}
	reply := make([]byte, ProbeMessageSize)
	copy(reply[:4], ReplyTag)
	copy(reply[4:ProbePrefixSize], request[4:ProbePrefixSize])
	rmac := hmac.New(sha256.New, key)
	rmac.Write(reply[:ProbePrefixSize])
	copy(reply[ProbePrefixSize:], rmac.Sum(nil))
	return reply, true
}

func BuildProbeRequest(nonce16, key []byte) []byte {
	req := make([]byte, ProbeMessageSize)
	copy(req[:4], RequestTag)
	copy(req[4:ProbePrefixSize], nonce16[:16])
	mac := hmac.New(sha256.New, key)
	mac.Write(req[:ProbePrefixSize])
	copy(req[ProbePrefixSize:], mac.Sum(nil))
	return req
}

func IsRFC1918(addr netip.Addr) bool {
	if !addr.Is4() {
		return false
	}
	b := addr.As4()
	return b[0] == 10 || (b[0] == 172 && b[1] >= 16 && b[1] <= 31) || (b[0] == 192 && b[1] == 168)
}

func isExcludedInterface(name string) bool {
	lower := strings.ToLower(name)
	for _, tok := range excludedAdapterTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

// ListCandidates enumerates active physical LAN/Wi-Fi RFC1918 IPv4 interfaces natively via Go.
func ListCandidates() ([]InterfaceCandidate, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []InterfaceCandidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isExcludedInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		var v4s []netip.Prefix
		var v6 string
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			ones, _ := ipNet.Mask.Size()
			if addr.Is4() && IsRFC1918(addr) && ones >= 8 && ones <= 32 {
				v4s = append(v4s, netip.PrefixFrom(addr, ones))
			} else if addr.Is6() && v6 == "" && addr.IsGlobalUnicast() {
				v6 = addr.String()
			}
		}
		for _, p := range v4s {
			out = append(out, InterfaceCandidate{
				Name:   iface.Name,
				IP:     p.Addr(),
				Prefix: p,
				IPv6:   v6,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		// Prefer WLAN/Wi-Fi interfaces by default, then deterministic IP order.
		wi := isWifiLike(out[i].Name)
		wj := isWifiLike(out[j].Name)
		if wi != wj {
			return wi
		}
		return bytes.Compare(out[i].IP.AsSlice(), out[j].IP.AsSlice()) < 0
	})
	return out, nil
}

func isWifiLike(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "wlan") || strings.Contains(lower, "wi-fi") || strings.Contains(lower, "wifi") || strings.Contains(lower, "wireless")
}

func SelectCandidate(preferredAlias string) (*InterfaceCandidate, error) {
	candidates, err := ListCandidates()
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	alias := strings.TrimSpace(preferredAlias)
	if alias != "" {
		for _, c := range candidates {
			if strings.EqualFold(c.Name, alias) {
				cp := c
				return &cp, nil
			}
		}
		return nil, nil
	}
	cp := candidates[0]
	return &cp, nil
}

type PublishFunc func(ctx context.Context, req protocol.LanRoutePublish) error

// Publisher watches the active LAN interface, runs the authenticated UDP 49017
// probe responder (and optional LAN cursor channel), and publishes updates to audesk-server.
type Publisher struct {
	udpPort int
	keyTTL  time.Duration
	publish PublishFunc
	logFn   func(level, msg string)
	cursor  CursorConfig

	mu            sync.RWMutex
	preferredName string
	status        Status
	binding       *activeBinding
}

type activeBinding struct {
	candidate    InterfaceCandidate
	key          []byte
	keyB64       string
	keyCreatedAt time.Time
	conn         *net.UDPConn
	done         chan struct{}
	cursorCh     chan lanCursorPacket
	cursorDone   chan struct{}
}

func NewPublisher(udpPort int, preferredAlias string, publish PublishFunc, logFn func(level, msg string)) *Publisher {
	return NewPublisherWithCursor(udpPort, preferredAlias, publish, logFn, CursorConfig{})
}

func NewPublisherWithCursor(udpPort int, preferredAlias string, publish PublishFunc, logFn func(level, msg string), cursor CursorConfig) *Publisher {
	if udpPort <= 0 {
		udpPort = protocol.DefaultProbePort
	}
	return &Publisher{
		udpPort:       udpPort,
		keyTTL:        DefaultKeyTTL,
		preferredName: preferredAlias,
		publish:       publish,
		logFn:         logFn,
		cursor:        cursor,
	}
}

func (p *Publisher) SetPreferredAlias(alias string) {
	p.mu.Lock()
	p.preferredName = strings.TrimSpace(alias)
	p.mu.Unlock()
}

func (p *Publisher) Status() Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.status
}

func (p *Publisher) Run(ctx context.Context) {
	scanTicker := time.NewTicker(ScanInterval)
	defer scanTicker.Stop()
	var lastPublish time.Time

	p.syncOnce(ctx, &lastPublish)
	for {
		select {
		case <-ctx.Done():
			p.closeBinding()
			return
		case <-scanTicker.C:
			p.syncOnce(ctx, &lastPublish)
		}
	}
}

func (p *Publisher) syncOnce(ctx context.Context, lastPublish *time.Time) {
	p.mu.RLock()
	alias := p.preferredName
	cur := p.binding
	p.mu.RUnlock()

	cand, err := SelectCandidate(alias)
	if err != nil {
		p.setError(err.Error())
		return
	}
	if cand == nil {
		if cur != nil {
			p.closeBinding()
			p.log("INFO", "No active LAN interface found; UDP probe listener stopped")
		}
		return
	}

	rebound := false
	ipv6Changed := false
	keyExpired := cur != nil && p.keyTTL > 0 && time.Since(cur.keyCreatedAt) >= p.keyTTL
	if cur == nil || keyExpired || cur.candidate.IP != cand.IP || cur.candidate.Prefix != cand.Prefix || cur.candidate.Name != cand.Name {
		p.closeBinding()
		b, err := p.startBinding(*cand)
		if err != nil {
			p.setError("bind UDP probe failed: " + err.Error())
			return
		}
		p.mu.Lock()
		prevPublished := p.status.LastPublished
		p.binding = b
		p.status = Status{
			Active:        true,
			InterfaceName: cand.Name,
			IPv4:          cand.IP.String(),
			Prefix:        cand.Prefix.Bits(),
			UDPPort:       b.conn.LocalAddr().(*net.UDPAddr).Port,
			LastPublished: prevPublished,
		}
		p.mu.Unlock()
		cur = b
		rebound = true
		p.log("INFO", "LAN UDP probe ready on "+cand.Name+" ("+cand.IP.String()+")")
	} else if cur.candidate.IPv6 != cand.IPv6 {
		p.mu.Lock()
		cur.candidate.IPv6 = cand.IPv6
		p.mu.Unlock()
		ipv6Changed = true
	}

	if p.publish != nil && (rebound || ipv6Changed || time.Since(*lastPublish) >= PublishInterval) {
		pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := p.publish(pubCtx, protocol.LanRoutePublish{
			IPv4:     cur.candidate.IP.String(),
			Prefix:   cur.candidate.Prefix.Bits(),
			UDPPort:  cur.conn.LocalAddr().(*net.UDPAddr).Port,
			ProbeKey: cur.keyB64,
			IPv6:     cur.candidate.IPv6,
		})
		cancel()
		if err != nil {
			p.setError(err.Error())
		} else {
			*lastPublish = time.Now()
			p.mu.Lock()
			p.status.LastPublished = lastPublish.Unix()
			p.status.LastError = ""
			p.mu.Unlock()
		}
	}
}

func (p *Publisher) startBinding(cand InterfaceCandidate) (*activeBinding, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: cand.IP.AsSlice(), Port: p.udpPort})
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		_ = conn.Close()
		return nil, err
	}
	b := &activeBinding{
		candidate:    cand,
		key:          key,
		keyB64:       base64.RawURLEncoding.EncodeToString(key),
		keyCreatedAt: time.Now(),
		conn:         conn,
		done:         make(chan struct{}),
	}
	if p.cursor.enabled() {
		if keys, err := protocol.DeriveLanCursorKeys(key); err == nil {
			b.cursorCh = make(chan lanCursorPacket, lanCursorPacketQueueSize)
			b.cursorDone = make(chan struct{})
			go serveLANCursor(conn, keys, p.cursor, b.cursorCh, b.cursorDone)
		}
	}
	go serveLANProbes(b)
	return b, nil
}

func (p *Publisher) closeBinding() {
	p.mu.Lock()
	b := p.binding
	p.binding = nil
	p.status.Active = false
	p.mu.Unlock()
	if b != nil {
		_ = b.conn.Close()
		<-b.done
		if b.cursorCh != nil {
			close(b.cursorCh)
			<-b.cursorDone
		}
	}
}

func (p *Publisher) setError(msg string) {
	p.mu.Lock()
	p.status.LastError = msg
	p.mu.Unlock()
}

func (p *Publisher) log(level, msg string) {
	if p.logFn != nil {
		p.logFn(level, msg)
	}
}

func serveLANProbes(b *activeBinding) {
	defer close(b.done)
	buf := make([]byte, 65535)
	subnet := b.candidate.Prefix.Masked()
	lastReply := make(map[netip.Addr]time.Time)

	for {
		n, src, err := b.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if src == nil || src.Port == 0 || (n != ProbeMessageSize && n != protocol.LanCursorControlSize) {
			continue
		}
		peerAddr, ok := netip.AddrFromSlice(src.IP)
		if !ok {
			continue
		}
		peerAddr = peerAddr.Unmap()
		if !peerAddr.Is4() || !IsRFC1918(peerAddr) || peerAddr == b.candidate.IP || !subnet.Contains(peerAddr) {
			continue
		}
		if n == protocol.LanCursorControlSize {
			if b.cursorCh != nil && protocol.IsLanCursorClientHeader(buf[:n]) {
				var pkt lanCursorPacket
				pkt.src = *src
				pkt.peerIP = peerAddr
				copy(pkt.data[:], buf[:n])
				// Non-blocking handoff ensures LAN cursor traffic can never stall APQ1/APR1 probing.
				select {
				case b.cursorCh <- pkt:
				default:
				}
			}
			continue
		}
		reply, valid := ComputeProbeReply(buf[:n], b.key)
		if !valid {
			continue
		}
		now := time.Now()
		if prev, exists := lastReply[peerAddr]; exists && now.Sub(prev) < 100*time.Millisecond {
			continue
		}
		if len(lastReply) >= 128 {
			for k, t := range lastReply {
				if now.Sub(t) >= 100*time.Millisecond {
					delete(lastReply, k)
				}
			}
		}
		lastReply[peerAddr] = now
		_, _ = b.conn.WriteToUDP(reply, src)
	}
}
