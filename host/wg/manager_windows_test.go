//go:build windows

package wg

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestFirewallRulesBlockApolloWebManagement(t *testing.T) {
	for port, blocked := range map[int]string{47989: "47990", 47000: "47001,47990"} {
		script, err := firewallRules("10.78.0.1", port)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(script, "Action = 'Block'; InterfaceAlias = 'wg-audesk'; Protocol = 'TCP'; LocalPort = "+blocked+" }") {
			t.Fatalf("missing management block for Apollo base %d", port)
		}
		for _, line := range strings.Split(script, "\n") {
			if strings.Contains(line, "Action = 'Allow'") &&
				(strings.Contains(line, "47990") || !strings.Contains(line, "InterfaceAlias = 'wg-audesk'") ||
					!strings.Contains(line, "RemoteAddress = '10.78.0.1'")) {
				t.Fatalf("incorrect allow rule scope for Apollo base %d", port)
			}
		}
		if !strings.Contains(script, "-WithdrawOnFailure "+firewallAllowNames) ||
			!strings.Contains(script, "Protocol = 'ICMPv4'; IcmpType = 8") ||
			strings.Index(script, "Action = 'Block'") > strings.Index(script, "Action = 'Allow'") {
			t.Fatal("missing block-first, echo-only or failure withdrawal behavior")
		}
	}
}

func TestSecretsACLAndDumpParser(t *testing.T) {
	for _, sddl := range []string{secretDirSDDL, secretFileSDDL} {
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := sd.DACL()
		if err != nil || dacl.AceCount != 2 {
			t.Fatal("secrets must have exactly two allowed principals")
		}
		encoded := sd.String()
		if !strings.HasPrefix(encoded, "O:SYD:P") || !strings.Contains(encoded, ";;;SY)") || !strings.Contains(encoded, ";;;BA)") {
			t.Fatalf("unexpected secrets DACL: %s", encoded)
		}
	}
	dump := "IGNORED_PRIVATE\tPUBLIC\t1234\toff\nPEER\t(none)\t203.0.113.2:51820\t10.78.0.1/32\t12345\t100\t200\t25\n"
	status := parseDump(dump, time.Unix(12346, 0))
	if !status.Connected || status.LastHandshake != 12345 || status.RxBytes != 100 || status.TxBytes != 200 ||
		status.Endpoint != "203.0.113.2:51820" {
		t.Fatalf("unexpected tunnel status %+v", status)
	}
}

func TestSecretsDirectoryACLOnSandbox(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if user.User.Sid.String() != "S-1-5-18" {
		t.Skip("setting SYSTEM ownership requires the service identity")
	}
	dir := t.TempDir()
	original, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	originalDACL, _, err := original.DACL()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		flags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.UNPROTECTED_DACL_SECURITY_INFORMATION)
		if strings.Contains(original.String(), "D:P") {
			flags = windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION
		}
		if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, flags, nil, nil, originalDACL, nil); err != nil {
			t.Error(err)
		}
	})
	if err := ProtectSecrets(dir); err != nil {
		t.Fatal(err)
	}
	current, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	// NTFS preserves the auto-inheritance control bit when applying a protected ACL.
	if strings.Replace(current.String(), "D:PAI", "D:P", 1) != strings.TrimPrefix(secretDirSDDL, "O:SY") {
		t.Fatalf("secrets directory DACL = %s", current.String())
	}
}
