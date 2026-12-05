//go:build windows

package syswin

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApolloSessionRestoresAndForgetsProtectedToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), ApolloSessionFile)
	token := strings.Repeat("a!%&()=-", 8)
	saved := apolloSession{
		Token: token, ExpiresAt: time.Now().Add(time.Hour),
		Origin:   apolloOrigin{Port: 47990, Fingerprint: strings.Repeat("ab", 32)},
		Username: "test-user", Password: "test-only-apollo-password", Engine: 1234,
	}
	if err := saveApolloSession(path, saved); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte(token)) || bytes.Contains(raw, []byte(saved.Password)) {
		t.Fatal("session file was not protected by DPAPI")
	}
	var restored ApolloWebSession
	if err := restored.Restore(path); err != nil || !restored.SignedIn() ||
		restored.session.Token != saved.Token || restored.session.Origin != saved.Origin ||
		restored.session.Password != saved.Password || restored.session.Username != saved.Username || !restored.HasSavedCredentials() {
		t.Fatal("valid session was not restored")
	}
	saved.ExpiresAt = time.Now().Add(-time.Hour)
	if err := saveApolloSession(path, saved); err != nil {
		t.Fatal(err)
	}
	var expired ApolloWebSession
	if err := expired.Restore(path); err != nil || expired.SignedIn() || !expired.HasSavedCredentials() {
		t.Fatal("expired token should retain credentials only for reconnect")
	}
	if err := restored.SignOut(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); restored.SignedIn() || !errors.Is(err, os.ErrNotExist) {
		t.Fatal("saved session survived sign-out")
	}
}

func TestApolloAutomaticReconnectRequiresNewEngine(t *testing.T) {
	engine := time.Unix(1700000000, 0)
	if apolloEngineChanged(0, engine) || apolloEngineChanged(engine.UnixNano(), engine) ||
		apolloEngineChanged(engine.UnixNano(), time.Time{}) {
		t.Fatal("unknown or unchanged engine should not trigger a login")
	}
	if !apolloEngineChanged(engine.UnixNano(), engine.Add(time.Second)) {
		t.Fatal("new engine should trigger reconnect")
	}
}
