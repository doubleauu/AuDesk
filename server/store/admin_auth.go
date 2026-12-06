package store

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"audesk/protocol"

	"golang.org/x/crypto/scrypt"
)

const (
	adminAuthFormatVersion = 1
	minAdminPasswordLen    = 8
	maxAdminSessions       = 64
	scryptN                = 32768
	scryptR                = 8
	scryptP                = 1
	scryptKeyLen           = 32
)

type adminAuthDisk struct {
	Version     int    `json:"version"`
	Algorithm   string `json:"algorithm"`
	SaltHex     string `json:"salt_hex"`
	HashHex     string `json:"hash_hex"`
	UpdatedAt   int64  `json:"updated_at"`
	InitialFile bool   `json:"initial_file"`
}

type adminSessionsDisk struct {
	Version  int              `json:"version"`
	Sessions map[string]int64 `json:"sessions"` // tokenSHA256 -> expiresAt unix
}

type AdminAuth struct {
	mu           sync.RWMutex
	dataDir      string
	authPath     string
	initialPath  string
	sessionsPath string
	envOverride  bool
	envPassword  string
	disk         adminAuthDisk
	sessions     map[string]int64
	generated    bool
}

func OpenAdminAuth(dataDir, envPassword string) (*AdminAuth, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("create admin auth dir: %w", err)
	}
	a := &AdminAuth{
		dataDir:      dataDir,
		authPath:     filepath.Join(dataDir, "admin.json"),
		initialPath:  filepath.Join(dataDir, "admin-password.txt"),
		sessionsPath: filepath.Join(dataDir, "admin-sessions.json"),
		sessions:     make(map[string]int64),
	}
	a.loadSessionsLocked()

	envPassword = strings.TrimSpace(envPassword)
	if envPassword != "" {
		if len(envPassword) < minAdminPasswordLen {
			return nil, fmt.Errorf("AUDESK_ADMIN_PASSWORD must be at least %d characters", minAdminPasswordLen)
		}
		a.envOverride = true
		a.envPassword = envPassword
		return a, nil
	}

	raw, err := os.ReadFile(a.authPath)
	if err == nil {
		var disk adminAuthDisk
		if err := json.Unmarshal(raw, &disk); err != nil {
			return nil, fmt.Errorf("parse admin.json: %w", err)
		}
		if disk.Version != adminAuthFormatVersion || disk.Algorithm != "scrypt" ||
			len(disk.SaltHex) != 32 || len(disk.HashHex) != scryptKeyLen*2 {
			return nil, errors.New("corrupt admin.json")
		}
		if _, err := hex.DecodeString(disk.SaltHex); err != nil {
			return nil, errors.New("corrupt admin.json salt")
		}
		if _, err := hex.DecodeString(disk.HashHex); err != nil {
			return nil, errors.New("corrupt admin.json hash")
		}
		a.disk = disk
		return a, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read admin.json: %w", err)
	}

	// First startup: generate an initial high-entropy password and write admin-password.txt (0600).
	if _, err := a.ResetPassword(""); err != nil {
		return nil, err
	}
	a.generated = true
	return a, nil
}

func (a *AdminAuth) loadSessionsLocked() {
	raw, err := os.ReadFile(a.sessionsPath)
	if err != nil {
		return
	}
	var disk adminSessionsDisk
	if json.Unmarshal(raw, &disk) != nil || disk.Version != adminAuthFormatVersion || disk.Sessions == nil {
		return
	}
	now := time.Now().Unix()
	for hash, exp := range disk.Sessions {
		if protocol.IsHexID(hash, 64) && exp > now {
			a.sessions[hash] = exp
		}
	}
}

func (a *AdminAuth) saveSessionsLocked() error {
	encoded, err := json.MarshalIndent(adminSessionsDisk{
		Version:  adminAuthFormatVersion,
		Sessions: a.sessions,
	}, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFileWithOwner(a.sessionsPath, encoded, 0600, a.dataDir)
}

func (a *AdminAuth) CreateSession(now time.Time, ttl time.Duration) (string, error) {
	token, err := protocol.RandomToken(32)
	if err != nil {
		return "", err
	}
	hash := protocol.HashSecret(token)
	nowUnix := now.Unix()
	expUnix := now.Add(ttl).Unix()

	a.mu.Lock()
	defer a.mu.Unlock()
	for k, exp := range a.sessions {
		if exp <= nowUnix {
			delete(a.sessions, k)
		}
	}
	for len(a.sessions) >= maxAdminSessions {
		var oldestKey string
		var oldestExp int64
		for k, exp := range a.sessions {
			if oldestKey == "" || exp < oldestExp {
				oldestKey = k
				oldestExp = exp
			}
		}
		if oldestKey == "" {
			break
		}
		delete(a.sessions, oldestKey)
	}
	a.sessions[hash] = expUnix
	if err := a.saveSessionsLocked(); err != nil {
		delete(a.sessions, hash)
		return "", err
	}
	return token, nil
}

func (a *AdminAuth) VerifySession(token string, now time.Time, ttl time.Duration) bool {
	if token == "" {
		return false
	}
	hash := protocol.HashSecret(token)
	nowUnix := now.Unix()

	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[hash]
	if !ok {
		return false
	}
	if exp <= nowUnix {
		delete(a.sessions, hash)
		_ = a.saveSessionsLocked()
		return false
	}
	nextExp := now.Add(ttl).Unix()
	// Refresh on disk at most every 10 minutes to avoid write amplification during polling.
	if nextExp-exp >= 600 {
		a.sessions[hash] = nextExp
		_ = a.saveSessionsLocked()
	}
	return true
}

func (a *AdminAuth) DeleteSession(token string) {
	if token == "" {
		return
	}
	hash := protocol.HashSecret(token)
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.sessions[hash]; ok {
		delete(a.sessions, hash)
		_ = a.saveSessionsLocked()
	}
}

func (a *AdminAuth) RevokeOtherSessions(keepToken string) {
	keepHash := ""
	if keepToken != "" {
		keepHash = protocol.HashSecret(keepToken)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	changed := false
	for k := range a.sessions {
		if k != keepHash {
			delete(a.sessions, k)
			changed = true
		}
	}
	if changed {
		_ = a.saveSessionsLocked()
	}
}

func (a *AdminAuth) GeneratedInitialPassword() bool {
	return a.generated
}

func (a *AdminAuth) EnvOverride() bool {
	return a.envOverride
}

func (a *AdminAuth) InitialPasswordPath() string {
	return a.initialPath
}

func (a *AdminAuth) HasInitialPasswordFile() bool {
	if a.envOverride {
		return false
	}
	_, err := os.Stat(a.initialPath)
	return err == nil
}

func (a *AdminAuth) Verify(password string) bool {
	if password == "" {
		return false
	}
	a.mu.RLock()
	envOverride := a.envOverride
	envPassword := a.envPassword
	saltHex := a.disk.SaltHex
	hashHex := a.disk.HashHex
	a.mu.RUnlock()

	if envOverride {
		return subtle.ConstantTimeCompare([]byte(password), []byte(envPassword)) == 1
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return false
	}
	expected, err := hex.DecodeString(hashHex)
	if err != nil {
		return false
	}
	derived, err := scrypt.Key([]byte(password), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

func (a *AdminAuth) ChangePassword(currentPassword, newPassword string) error {
	if a.envOverride {
		return errors.New("AUDESK_ADMIN_PASSWORD environment variable overrides stored admin password")
	}
	newPassword = strings.TrimSpace(newPassword)
	if len(newPassword) < minAdminPasswordLen || len(newPassword) > 128 {
		return fmt.Errorf("password must be between %d and 128 characters", minAdminPasswordLen)
	}
	if !a.Verify(currentPassword) {
		return ErrUnauthorized
	}
	disk, err := hashAdminPassword(newPassword, false)
	if err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := atomicWriteFileWithOwner(a.authPath, encoded, 0600, a.dataDir); err != nil {
		return fmt.Errorf("write admin.json: %w", err)
	}
	a.disk = disk
	_ = os.Remove(a.initialPath)
	return nil
}

func (a *AdminAuth) ResetPassword(newPassword string) (string, error) {
	if a.envOverride {
		return "", errors.New("AUDESK_ADMIN_PASSWORD environment variable overrides stored admin password")
	}
	password := strings.TrimSpace(newPassword)
	if password == "" {
		var err error
		password, err = generateReadablePassword(20)
		if err != nil {
			return "", err
		}
	} else if len(password) < minAdminPasswordLen || len(password) > 128 {
		return "", fmt.Errorf("password must be between %d and 128 characters", minAdminPasswordLen)
	}
	disk, err := hashAdminPassword(password, true)
	if err != nil {
		return "", err
	}
	encoded, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := atomicWriteFileWithOwner(a.authPath, encoded, 0600, a.dataDir); err != nil {
		return "", fmt.Errorf("write admin.json: %w", err)
	}
	if err := atomicWriteFileWithOwner(a.initialPath, []byte(password+"\n"), 0600, a.dataDir); err != nil {
		return "", fmt.Errorf("write admin-password.txt: %w", err)
	}
	a.disk = disk
	clear(a.sessions)
	_ = a.saveSessionsLocked()
	return password, nil
}

func hashAdminPassword(password string, initialFile bool) (adminAuthDisk, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return adminAuthDisk{}, fmt.Errorf("generate salt: %w", err)
	}
	derived, err := scrypt.Key([]byte(password), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return adminAuthDisk{}, fmt.Errorf("derive password hash: %w", err)
	}
	return adminAuthDisk{
		Version:     adminAuthFormatVersion,
		Algorithm:   "scrypt",
		SaltHex:     hex.EncodeToString(salt),
		HashHex:     hex.EncodeToString(derived),
		UpdatedAt:   time.Now().Unix(),
		InitialFile: initialFile,
	}, nil
}

func generateReadablePassword(length int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	buf := make([]byte, length)
	raw := make([]byte, length)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	for i, b := range raw {
		buf[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(buf), nil
}
