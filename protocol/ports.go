package protocol

import (
	"encoding/base64"
	"errors"
)

const (
	DefaultWGPort         = 51820
	DefaultWGMTU          = 1380
	DefaultApolloHTTPPort = 47989
	PortSlotStride        = 100
	MaxRelayPort          = 65000
)

func ValidateWGPublicKey(key string) error {
	decoded, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil || len(decoded) != 32 || base64.StdEncoding.EncodeToString(decoded) != key || string(decoded) == string(make([]byte, 32)) {
		return errors.New("invalid WireGuard key")
	}
	return nil
}

type ApolloPort struct {
	Name    string
	Network string
	Port    int
}

func ApolloPorts(httpPort int) ([6]ApolloPort, error) {
	if httpPort < 1029 || httpPort > 65535-21 {
		return [6]ApolloPort{}, errors.New("invalid Apollo HTTP port")
	}
	ports := [6]ApolloPort{
		{"https", "tcp", httpPort - 5}, {"http", "tcp", httpPort}, {"rtsp", "tcp", httpPort + 21},
		{"video", "udp", httpPort + 9}, {"control", "udp", httpPort + 10}, {"audio", "udp", httpPort + 11},
	}
	for _, port := range ports {
		if port.Port == httpPort+1 || port.Port == DefaultApolloHTTPPort+1 {
			return [6]ApolloPort{}, errors.New("Apollo management port is reserved")
		}
	}
	return ports, nil
}

func RelayPorts(httpPort, slot int) ([6]ApolloPort, error) {
	ports, err := ApolloPorts(httpPort)
	if err != nil {
		return ports, err
	}
	if slot < 0 || slot > MaxRelayPort/PortSlotStride {
		return ports, errors.New("invalid relay slot")
	}
	for i := range ports {
		ports[i].Port += slot * PortSlotStride
		if ports[i].Port > MaxRelayPort || ports[i].Port == DefaultApolloHTTPPort+1 || ports[i].Port == httpPort+1 {
			return ports, errors.New("relay port is out of range or reserved")
		}
	}
	return ports, nil
}
