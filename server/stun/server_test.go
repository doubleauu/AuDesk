package stun

import (
	"net"
	"testing"
	"time"

	pionstun "github.com/pion/stun/v4"
)

func TestSTUNBindingSuccessAndRFC5389Errors(t *testing.T) {
	srv, err := Start(0)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	addr4 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.Addr4().Port}
	conn, err := net.DialUDP("udp4", nil, addr4)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 1. Standard Binding Request + Fingerprint -> Binding Success with XOR-MAPPED-ADDRESS.
	req := pionstun.MustBuild(pionstun.TransactionID, pionstun.BindingRequest, pionstun.Fingerprint)
	if _, err := conn.Write(req.Raw); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	var resp pionstun.Message
	resp.Raw = buf[:n]
	if err := resp.Decode(); err != nil {
		t.Fatal(err)
	}
	if resp.Type != pionstun.BindingSuccess || resp.TransactionID != req.TransactionID {
		t.Fatalf("unexpected STUN response type=%v", resp.Type)
	}
	var mapped pionstun.XORMappedAddress
	if err := mapped.GetFrom(&resp); err != nil {
		t.Fatal(err)
	}
	local := conn.LocalAddr().(*net.UDPAddr)
	if !mapped.IP.Equal(net.IPv4(127, 0, 0, 1)) || mapped.Port != local.Port {
		t.Fatalf("mapped=%s:%d want 127.0.0.1:%d", mapped.IP, mapped.Port, local.Port)
	}

	// 2. Unknown comprehension-required attribute (< 0x8000) -> 420 Unknown Attribute (#33).
	unknownAttrType := pionstun.AttrType(0x1234)
	reqErr := pionstun.MustBuild(pionstun.TransactionID, pionstun.BindingRequest)
	reqErr.Add(unknownAttrType, []byte{1, 2, 3, 4})
	reqErr.Encode()
	if _, err := conn.Write(reqErr.Raw); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err = conn.Read(buf)
	if err != nil {
		t.Fatalf("expected 420 BindingError response: %v", err)
	}
	resp.Reset()
	resp.Raw = buf[:n]
	if err := resp.Decode(); err != nil {
		t.Fatal(err)
	}
	if resp.Type != pionstun.BindingError {
		t.Fatalf("expected BindingError, got %v", resp.Type)
	}
	var errCode pionstun.ErrorCodeAttribute
	if err := errCode.GetFrom(&resp); err != nil || errCode.Code != pionstun.CodeUnknownAttribute {
		t.Fatalf("expected 420 Unknown Attribute, got %+v err=%v", errCode, err)
	}
	var unknown pionstun.UnknownAttributes
	if err := unknown.GetFrom(&resp); err != nil || len(unknown) != 1 || unknown[0] != unknownAttrType {
		t.Fatalf("unexpected UNKNOWN-ATTRIBUTES: %+v err=%v", unknown, err)
	}

	// 3. Corrupted FINGERPRINT must be silently discarded.
	badFP := pionstun.MustBuild(pionstun.TransactionID, pionstun.BindingRequest, pionstun.Fingerprint)
	badFP.Raw[len(badFP.Raw)-1] ^= 0xff
	_, _ = conn.Write(badFP.Raw)
	_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("STUN request with invalid FINGERPRINT should be ignored")
	}
}
