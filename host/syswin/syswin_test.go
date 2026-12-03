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

func TestFindSudoMakerInstances(t *testing.T) {
	sample := `
Instance ID:                PCI\VEN_10DE&DEV_2820\4&1234
Device Description:         NVIDIA GeForce RTX 4070

Instance ID:                ROOT\DISPLAY\0002
Device Description:         Other Vendor Virtual Display Adapter

Instance ID:                ROOT\DISPLAY\0001
Device Description:         SudoMaker Virtual Display Adapter
`
	ids := findSudoMakerInstances(sample)
	if len(ids) != 1 || ids[0] != `ROOT\DISPLAY\0001` {
		t.Fatalf("expected strictly SudoMaker VDD only, got: %+v", ids)
	}
}
