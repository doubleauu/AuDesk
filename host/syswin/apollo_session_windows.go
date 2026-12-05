//go:build windows

package syswin

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"audesk/protocol"
	"golang.org/x/sys/windows"
)

const ApolloSessionFile = "apollo-session.dpapi"

func validApolloSessionToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	for _, ch := range token {
		// Match the alphabet used by Apollo's crypto::rand_alphabet.
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("!%&()=-", ch)) {
			return false
		}
	}
	return true
}

func (s *ApolloWebSession) clearSession() error {
	if s.sessionPath != "" {
		if err := os.Remove(s.sessionPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("could not remove the saved Apollo management session")
		}
	}
	s.session = nil
	s.rejected = false
	s.credentialsRejected = false
	s.nextRetry = time.Time{}
	return nil
}

func readApolloSession(path string) (*apolloSession, error) {
	item, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !item.Mode().IsRegular() || item.Size() > 16<<10 {
		return nil, errors.New("saved Apollo session is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	sealed, err := io.ReadAll(io.LimitReader(file, 16<<10))
	if err != nil || len(sealed) == 0 {
		return nil, errors.New("saved Apollo session is unreadable")
	}
	raw, err := transformApolloSession(sealed, false)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var session apolloSession
	if json.Unmarshal(raw, &session) != nil || !validApolloSessionToken(session.Token) ||
		(session.Username == "") != (session.Password == "") || len(session.Username) > 256 || len(session.Password) > 1024 ||
		session.Origin.Port == 0 || session.ExpiresAt.IsZero() {
		return nil, errors.New("saved Apollo session is invalid")
	}
	if _, err := protocol.NormalizeFingerprint(session.Origin.Fingerprint); err != nil {
		return nil, errors.New("saved Apollo session has an invalid host identity")
	}
	return &session, nil
}

func saveApolloSession(path string, session apolloSession) error {
	raw, err := json.Marshal(session)
	if err != nil {
		return err
	}
	defer clear(raw)
	sealed, err := transformApolloSession(raw, true)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".apollo-session-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(sealed)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// Current-user DPAPI binds the session to the AuDesk service identity. The
// service passes a path inside its existing SYSTEM/Administrators secrets ACL.
func transformApolloSession(input []byte, seal bool) ([]byte, error) {
	source := windows.DataBlob{Size: uint32(len(input)), Data: unsafe.SliceData(input)}
	var result windows.DataBlob
	var err error
	if seal {
		err = windows.CryptProtectData(&source, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &result)
	} else {
		err = windows.CryptUnprotectData(&source, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &result)
	}
	if err != nil {
		return nil, errors.New("Windows could not process the protected Apollo session")
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(result.Data))))
	data := unsafe.Slice(result.Data, result.Size)
	output := append([]byte(nil), data...)
	clear(data)
	return output, nil
}
