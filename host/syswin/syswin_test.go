//go:build windows

package syswin

import (
	"testing"
)

func TestDetectApolloAndSessionLockReadOnly(t *testing.T) {
	st := DetectApolloStatus()
	if st.WebUIURL != ApolloWebUIURL {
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
