package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	alpnProtocolV2 = "audesk-bridge-v2"
	alpnProtocolV1 = "apollo-ice-bridge-v1"
)

// MakeEphemeralCert generates an ephemeral ECDSA P-256 certificate and its
// lowercase 64-hex SHA-256 fingerprint for mutually pinned QUIC handshakes.
func MakeEphemeralCert() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, "", err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	encoded, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	sum := sha256.Sum256(encoded)
	cert := tls.Certificate{Certificate: [][]byte{encoded}, PrivateKey: key}
	return cert, hex.EncodeToString(sum[:]), nil
}

func connectPinnedQUIC(
	ctx context.Context,
	packet net.PacketConn,
	remoteAddr net.Addr,
	cert tls.Certificate,
	remoteFingerprintHex string,
	initiator bool,
) (*quic.Conn, *quic.Transport, error) {
	return connectPinnedQUICWithALPN(ctx, packet, remoteAddr, cert, remoteFingerprintHex,
		initiator, []string{alpnProtocolV2, alpnProtocolV1})
}

func connectPinnedQUICWithALPN(
	ctx context.Context,
	packet net.PacketConn,
	remoteAddr net.Addr,
	cert tls.Certificate,
	remoteFingerprintHex string,
	initiator bool,
	nextProtos []string,
) (*quic.Conn, *quic.Transport, error) {
	pin, err := hex.DecodeString(remoteFingerprintHex)
	if err != nil || len(pin) != sha256.Size {
		return nil, nil, errors.New("invalid remote QUIC certificate fingerprint")
	}
	mux := &muxPacketConn{PacketConn: packet}
	transport := &quic.Transport{Conn: mux, ConnectionIDLength: 8}
	config := &quic.Config{
		EnableDatagrams:         true,
		InitialPacketSize:       1200,
		DisablePathMTUDiscovery: true,
		MaxIncomingStreams:      24,
		MaxIncomingUniStreams:   -1,
		HandshakeIdleTimeout:    4 * time.Second,
		MaxIdleTimeout:          12 * time.Second,
		KeepAlivePeriod:         2 * time.Second,
	}
	tlsConfig := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		Certificates:       []tls.Certificate{cert},
		NextProtos:         nextProtos,
		InsecureSkipVerify: true, // Peer certificate is pinned strictly below.
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 {
				return errors.New("missing peer QUIC certificate")
			}
			actual := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(actual[:], pin) != 1 {
				return errors.New("peer QUIC certificate fingerprint mismatch")
			}
			return nil
		},
	}
	var connection *quic.Conn
	if initiator {
		connection, err = transport.Dial(ctx, remoteAddr, tlsConfig, config)
	} else {
		tlsConfig.ClientAuth = tls.RequireAnyClientCert
		var listener *quic.Listener
		listener, err = transport.Listen(tlsConfig, config)
		if err == nil {
			defer listener.Close()
			connection, err = listener.Accept(ctx)
		}
	}
	if err != nil {
		transport.Close()
		return nil, nil, fmt.Errorf("authenticated QUIC handshake: %w", err)
	}
	state := connection.ConnectionState().TLS
	if state.NegotiatedProtocol == alpnProtocolV2 {
		keys, err := state.ExportKeyingMaterial("audesk-media-aead-v1", nil, 64)
		if err != nil {
			_ = connection.CloseWithError(1, "media key derivation failed")
			_ = transport.Close()
			return nil, nil, fmt.Errorf("export direct media keys: %w", err)
		}
		media := newDirectMediaChannel(connection.Context(), packet, remoteAddr, keys, initiator)
		mux.media.Store(media)
		directMediaRegistry.Store(connection, media)
		context.AfterFunc(connection.Context(), func() {
			mux.media.Store(nil)
			directMediaRegistry.Delete(connection)
		})
	}
	return connection, transport, nil
}
