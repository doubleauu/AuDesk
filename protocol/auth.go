package protocol

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SignatureDomain = "audesk-v2"

	HeaderClient    = "X-Audesk-Client"
	HeaderTime      = "X-Audesk-Time"
	HeaderNonce     = "X-Audesk-Nonce"
	HeaderSignature = "X-Audesk-Signature"

	TimeWindowSeconds = 45
	MaxReplayEntries  = 16384
)

func RandomToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func RandomHex(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func ConstantTimeSecretMatch(secret, expectedHashHex string) bool {
	actual := HashSecret(secret)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(strings.ToLower(expectedHashHex))) == 1
}

func ParseCertificatePEM(pemText string) (*x509.Certificate, string, error) {
	if len(pemText) == 0 || len(pemText) > 16384 {
		return nil, "", errors.New("invalid certificate PEM size")
	}
	block, rest := pem.Decode([]byte(strings.TrimSpace(pemText)))
	if block == nil || block.Type != "CERTIFICATE" || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, "", errors.New("expected a single PEM CERTIFICATE block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, "", fmt.Errorf("parse X.509 certificate: %w", err)
	}
	switch pub := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		if pub.N.BitLen() < 2048 {
			return nil, "", errors.New("RSA client key must be at least 2048 bits")
		}
	case *ecdsa.PublicKey:
		if pub.Curve.Params().BitSize < 256 {
			return nil, "", errors.New("ECDSA client key must be at least 256 bits")
		}
	default:
		return nil, "", errors.New("unsupported client certificate public key type")
	}
	sum := sha256.Sum256(cert.Raw)
	return cert, hex.EncodeToString(sum[:]), nil
}

func CanonicalSigningPayload(method, path, timestamp, nonce string, body []byte) []byte {
	bodyHash := sha256.Sum256(body)
	payload := SignatureDomain + "\n" +
		method + "\n" +
		path + "\n" +
		timestamp + "\n" +
		nonce + "\n" +
		hex.EncodeToString(bodyHash[:])
	return []byte(payload)
}

func SignRequest(signer crypto.Signer, method, path, timestamp, nonce string, body []byte) (string, error) {
	payload := CanonicalSigningPayload(method, path, timestamp, nonce, body)
	digest := sha256.Sum256(payload)
	sig, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sig), nil
}

func VerifyRequest(cert *x509.Certificate, method, path, timestamp, nonce, signatureB64 string, body []byte) error {
	if cert == nil {
		return errors.New("missing client certificate")
	}
	if !IsBase64URL(nonce, 16, 64) {
		return errors.New("invalid request nonce")
	}
	if !IsBase64URL(signatureB64, 32, 1400) {
		return errors.New("invalid request signature encoding")
	}
	sig, err := base64.RawURLEncoding.DecodeString(signatureB64)
	if err != nil {
		return errors.New("invalid request signature base64url")
	}
	payload := CanonicalSigningPayload(method, path, timestamp, nonce, body)
	digest := sha256.Sum256(payload)
	switch pub := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
			return errors.New("RSA signature verification failed")
		}
		return nil
	case *ecdsa.PublicKey:
		if !ecdsa.VerifyASN1(pub, digest[:], sig) {
			return errors.New("ECDSA signature verification failed")
		}
		return nil
	default:
		return errors.New("unsupported public key type")
	}
}

func ParseAndCheckTimestamp(ts string, now time.Time) error {
	if len(ts) == 0 || len(ts) > 12 {
		return errors.New("invalid timestamp")
	}
	epoch, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return errors.New("invalid timestamp")
	}
	delta := now.Unix() - epoch
	if delta < -TimeWindowSeconds || delta > TimeWindowSeconds {
		return errors.New("timestamp outside allowed window")
	}
	return nil
}

type ReplayStatus int

const (
	ReplayAccepted ReplayStatus = iota
	ReplayDuplicate
	ReplayCapacityFull
)

type ReplayCache struct {
	mu           sync.Mutex
	entries      map[string]replayEntry
	perOwnerCnt  map[string]int
	order        []string
	maxSize      int
	maxPerOwner  int
	ttlSecs      int64
}

type replayEntry struct {
	owner string
	ts    int64
}

func NewReplayCache(maxSize int, ttlSecs int64) *ReplayCache {
	if maxSize <= 0 {
		maxSize = MaxReplayEntries
	}
	if ttlSecs <= 0 {
		ttlSecs = 2*TimeWindowSeconds + 1
	}
	perOwner := maxSize / 8
	if perOwner < 64 {
		perOwner = maxSize
	}
	return &ReplayCache{
		entries:     make(map[string]replayEntry, 256),
		perOwnerCnt: make(map[string]int, 32),
		maxSize:     maxSize,
		maxPerOwner: perOwner,
		ttlSecs:     ttlSecs,
	}
}

// CheckAndMark returns false if key was already seen or capacity is saturated.
// Unexpired entries are NEVER evicted early.
func (c *ReplayCache) CheckAndMark(key string, now time.Time) bool {
	return c.CheckAndMarkForOwner("", key, now) == ReplayAccepted
}

// CheckAndMarkForOwner enforces replay protection without ever evicting unexpired nonces.
func (c *ReplayCache) CheckAndMarkForOwner(owner, key string, now time.Time) ReplayStatus {
	nowUnix := now.Unix()
	cutoff := nowUnix - c.ttlSecs
	c.mu.Lock()
	defer c.mu.Unlock()

	// Evict ONLY expired entries from the front of the time-ordered queue.
	evictIdx := 0
	for evictIdx < len(c.order) {
		k := c.order[evictIdx]
		if entry, ok := c.entries[k]; !ok || entry.ts < cutoff {
			if ok {
				delete(c.entries, k)
				if entry.owner != "" {
					if c.perOwnerCnt[entry.owner] <= 1 {
						delete(c.perOwnerCnt, entry.owner)
					} else {
						c.perOwnerCnt[entry.owner]--
					}
				}
			}
			evictIdx++
		} else {
			break
		}
	}
	if evictIdx > 0 {
		c.order = append(c.order[:0], c.order[evictIdx:]...)
	}

	if entry, exists := c.entries[key]; exists && entry.ts >= cutoff {
		return ReplayDuplicate
	}

	// Refuse new entries if unexpired cache capacity is full (never forget live nonces).
	if len(c.entries) >= c.maxSize {
		return ReplayCapacityFull
	}
	if owner != "" && c.perOwnerCnt[owner] >= c.maxPerOwner {
		return ReplayCapacityFull
	}

	c.entries[key] = replayEntry{owner: owner, ts: nowUnix}
	if owner != "" {
		c.perOwnerCnt[owner]++
	}
	c.order = append(c.order, key)
	return ReplayAccepted
}
