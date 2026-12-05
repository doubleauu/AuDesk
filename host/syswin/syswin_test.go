//go:build windows

package syswin

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestDetectApolloAndSessionLockReadOnly(t *testing.T) {
	st := DetectApolloStatus(false)
	if st.WebUIURL != ApolloWebUIURL(st.HTTPPort) {
		t.Fatalf("unexpected WebUIURL: %q", st.WebUIURL)
	}
	if st.ServiceState == "" {
		t.Fatal("empty service state")
	}
	if st.Installed && st.CertSHA256 != "" && len(st.CertSHA256) != 64 {
		t.Fatalf("invalid Apollo cert SHA-256 length: %d", len(st.CertSHA256))
	}

	lockInfo, err := QueryCurrentSessionLock()
	if err != nil {
		t.Fatalf("QueryCurrentSessionLock failed: %v", err)
	}
	t.Logf("Apollo installed=%v service=%s streamActive=%v session=%d locked=%v",
		st.Installed, st.ServiceState, st.StreamActive, lockInfo.SessionID, lockInfo.Locked)
}

func TestApolloCertLoopbackRequiresSandbox(t *testing.T) {
	read := func(string) ([]byte, error) { return nil, os.ErrPermission }
	probes := 0
	probe := func() (string, error) {
		probes++
		return "sandbox-fingerprint", nil
	}
	if fingerprint, err := readApolloCertFingerprint(t.TempDir(), false, read, probe); fingerprint != "" || err == nil || probes != 0 {
		t.Fatalf("production read returned %q, %v after %d loopback probes", fingerprint, err, probes)
	}
	if fingerprint, err := readApolloCertFingerprint(t.TempDir(), true, read, probe); fingerprint != "sandbox-fingerprint" || err != nil || probes != 1 {
		t.Fatalf("sandbox read returned %q, %v after %d loopback probes", fingerprint, err, probes)
	}
}

func TestApolloCustomPort(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	if err := os.Mkdir(config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "sunshine.conf"), []byte("# port = 47001\nport = 49000 # custom\nport = 99999\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ApolloHTTPPort(dir); got != 49000 || ApolloWebUIURL(got) != "https://localhost:49001" {
		t.Fatalf("unexpected Apollo port %d", got)
	}
}

func TestVerifyApolloLoopbackListener(t *testing.T) {
	const servicePID = 123
	listener := func(address [4]byte, port uint16, pid uint32) []byte {
		row := make([]byte, 24)
		copy(row[4:8], address[:])
		binary.BigEndian.PutUint16(row[8:10], port)
		binary.LittleEndian.PutUint32(row[20:24], pid)
		return row
	}
	loopback := [4]byte{127, 0, 0, 1}
	for _, tc := range []struct {
		name string
		rows [][]byte
		ok   bool
	}{
		{"service owns loopback", [][]byte{listener(loopback, 47984, servicePID)}, true},
		{"service owns wildcard", [][]byte{listener([4]byte{}, 47984, servicePID)}, true},
		{"unrelated process owns loopback", [][]byte{listener(loopback, 47984, 456)}, false},
		{"conflicting wildcard ownership", [][]byte{listener(loopback, 47984, servicePID), listener([4]byte{}, 47984, 456)}, false},
		{"listener uses another port", [][]byte{listener(loopback, 47985, servicePID)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := binary.LittleEndian.AppendUint32(nil, uint32(len(tc.rows)))
			for _, row := range tc.rows {
				table = append(table, row...)
			}
			if err := verifyApolloLoopbackListener(table, servicePID, 47984); (err == nil) != tc.ok {
				t.Fatalf("verify listener: %v, want success=%v", err, tc.ok)
			}
			if err := verifyApolloLoopbackListener(table[:len(table)-1], servicePID, 47984); err == nil {
				t.Fatal("accepted a truncated TCP listener table")
			}
		})
	}
}

func TestSudoVDAHardwareIdentification(t *testing.T) {
	if !isSudoVDAID([]string{`ROOT\SuDoMaKeR\SudoVDA`}) {
		t.Fatal("did not match the installed SudoMaker hardware ID")
	}
	if isSudoVDAID([]string{`ROOT\DISPLAY\0002`, "SudoMaker Virtual Display Adapter"}) {
		t.Fatal("matched display description or instance ID")
	}
}

func TestApolloSessionSafety(t *testing.T) {
	idle, active := 0, 1
	for _, test := range []struct {
		name    string
		service string
		api     *int
		media   bool
		foreign bool
		want    StreamActivity
	}{
		{"API active with no sockets", "running", &active, false, false, StreamActive},
		{"unverified idle", "running", nil, false, false, StreamUnknown},
		{"verified idle", "running", &idle, false, false, StreamIdle},
		{"ports left open", "running", &idle, true, false, StreamActive},
		{"foreign ports", "running", &idle, false, true, StreamUnknown},
		{"service stopped", "stopped", nil, false, false, StreamIdle},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got, _ := reconcileApolloSessions(test.service, test.api, test.media, test.foreign); got != test.want {
				t.Fatalf("state = %s, want %s", got, test.want)
			}
		})
	}
}

func TestApolloDiagnosticLogAllowlist(t *testing.T) {
	raw := `[2026-01-02 03:04:05.123]: Info: Virtual Display created at \\.\DISPLAY20
[2026-01-02 03:04:06.123]: Info: Session resuming for app [private app].
[2026-01-02 03:04:07.123]: Debug: Cookie -- auth=private
[2026-01-02 03:04:08.123]: Error: token=private-value
[2026-01-02 03:04:09.123]: Warning: Virtual Display creation failed, client private-name
`
	entries := parseApolloLogs(raw)
	if len(entries) != 3 || entries[0].Message != `Virtual Display created at \\.\DISPLAY20` ||
		entries[1].Message != "Apollo session resuming" || entries[2].Message != "Apollo could not create or enumerate the virtual display" {
		t.Fatalf("unexpected sanitized entries: %+v", entries)
	}
}

func TestApolloPairingRequiresMatchingLiveAndStoredIDs(t *testing.T) {
	index := map[string][]string{"fingerprint": {"first-id"}}
	if !sameClientPairs(index, map[string]bool{"first-id": true}) {
		t.Fatal("matching Apollo identities were rejected")
	}
	if sameClientPairs(index, map[string]bool{"second-id": true}) ||
		sameClientPairs(index, map[string]bool{"first-id": true, "second-id": true}) {
		t.Fatal("an unknown live UUID was treated as a verified pairing")
	}
}
