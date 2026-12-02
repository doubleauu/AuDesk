package stun

import (
	"net"
	"testing"
	"time"

	pionstun "github.com/pion/stun/v4"
)

func TestSTUNBindingResponse(t *testing.T) {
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

	req := pionstun.MustBuild(pionstun.TransactionID, pionstun.BindingRequest)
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
}
