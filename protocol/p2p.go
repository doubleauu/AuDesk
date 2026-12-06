package protocol

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const MaxP2PDescriptionBytes = 7500

type ICEDescription struct {
	Username    string       `json:"username"`
	Password    string       `json:"password"`
	Candidates  []string     `json:"candidates"`
	Fingerprint string       `json:"fingerprint"`
	Mappings    []ICEMapping `json:"mappings,omitempty"`
}

type ICEMapping struct {
	Base    netip.AddrPort   `json:"base"`
	Samples []netip.AddrPort `json:"samples"`
}

func (d ICEDescription) Valid() bool {
	if !IsBase64URL(d.Username, 4, 64) || !IsBase64URL(d.Password, 22, 128) ||
		!IsHexID(d.Fingerprint, 64) || len(d.Candidates) == 0 || len(d.Candidates) > 64 || len(d.Mappings) > 8 {
		return false
	}
	for _, candidate := range d.Candidates {
		if len(candidate) == 0 || len(candidate) > 512 {
			return false
		}
	}
	for _, mapping := range d.Mappings {
		if !mapping.Base.IsValid() || mapping.Base.Port() == 0 || len(mapping.Samples) != 2 {
			return false
		}
		for _, sample := range mapping.Samples {
			if !sample.IsValid() || sample.Port() == 0 || !sample.Addr().Is4() {
				return false
			}
		}
	}
	return true
}

type P2POffer struct {
	Description ICEDescription `json:"description"`
	Deep        bool           `json:"deep,omitempty"`
}

type P2PSession struct {
	ID       string          `json:"id"`
	Offer    *P2POffer       `json:"offer,omitempty"`
	Answer   *ICEDescription `json:"answer,omitempty"`
	Active   bool            `json:"active,omitempty"`
	Rejected bool            `json:"rejected,omitempty"`
}

type P2PInbox struct {
	Revision uint64       `json:"revision"`
	STUN     []string     `json:"stun"`
	Sessions []P2PSession `json:"sessions"`
}

// ParseP2PSTUN accepts two operator-supplied, distinct UDP STUN destinations.
func ParseP2PSTUN(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	values := strings.Split(value, ",")
	if len(values) != 2 {
		return nil, errors.New("P2P requires two distinct UDP STUN destinations")
	}
	for i, value := range values {
		authority, ok := strings.CutPrefix(strings.TrimSpace(value), "stun:")
		host, portText, err := net.SplitHostPort(authority)
		port, portErr := strconv.Atoi(portText)
		if !ok || err != nil || portErr != nil || port < 1 || port > 65535 ||
			host == "" || strings.ContainsAny(host, " /?#@%\\") || strings.ContainsAny(authority, "\r\n\t") {
			return nil, errors.New("invalid P2P STUN destination")
		}
		if _, err := url.Parse("udp://" + authority); err != nil {
			return nil, errors.New("invalid P2P STUN destination")
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			host = addr.Unmap().String()
		}
		values[i] = "stun:" + net.JoinHostPort(strings.ToLower(host), strconv.Itoa(port))
	}
	if values[0] == values[1] {
		return nil, errors.New("P2P STUN destinations must be distinct")
	}
	return values, nil
}
