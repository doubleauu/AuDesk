package api

import (
	"context"
	"testing"
	"time"

	"audesk/protocol"
	"audesk/server/store"
	"audesk/server/wg"
)

func TestHistoryAggregationAndRetention(t *testing.T) {
	dir := t.TempDir()
	open := func() *History {
		h, err := OpenHistory(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.Close() })
		return h
	}
	h := open()
	// 23:59:50 Beijing time, just before a new month.
	now := time.Date(2026, 4, 30, 15, 59, 50, 0, time.UTC).Unix()
	rtt, loss := 16, 35
	report := &protocol.ClientStreamReport{Route: "relay_ipv6", ObservedAt: now, ControlRTTMS: &rtt, FrameLossBP: &loss}
	snaps := []store.AdminHostSnapshot{{Host: store.HostRecord{HostID: "A", WGPublicKey: "key"}, Clients: []protocol.ClientSummary{{ClientCertSHA256: "client", Stream: report}}}}
	sampleAt := func(at int64, rx, tx uint64) {
		if err := h.record(at, snaps, map[string]wg.PeerStats{"key": {LatestHandshake: time.Unix(at, 0), RxBytes: rx, TxBytes: tx}}, true, 7); err != nil {
			t.Fatal(err)
		}
	}
	query := func(at int64, host, span string) summary {
		s, err := h.query(context.Background(), at, host, span)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	h.signal("A", now, false)
	sampleAt(now, 10000, 6000)
	report.ObservedAt += 5
	rtt = 24
	sampleAt(now+5, 10500, 6100)
	s := query(now+5, "A", "24h")
	p := s.Series[23]
	if s.Today != 600 || s.Month != 600 || p.V6 != 5 || p.Online != 5 || *p.RTT != 20 || *p.Loss != 0.35 || s.Live.RxRate != 100 || s.Live.TxRate != 20 {
		t.Fatalf("invalid aggregate %+v %+v", p, s.Live)
	}
	// Reset counters, do not count the same client report twice.
	h.signal("A", now, true)
	h.signal("B", now+10, false)
	sampleAt(now+10, 7, 9)
	s = query(now+10, "", "7d")
	if len(s.Series) != 7 || s.Today != 16 || s.Month != 16 || s.Series[5].Success != 1 || s.Series[6].V6 != 0 || s.Series[6].RTT != nil || s.Series[6].Attempts != 1 {
		t.Fatalf("rollover %+v", s)
	}
	if query(now+10, "A", "30d").Series[29].Attempts != 0 {
		t.Fatal("host filter")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h = open()
	sampleAt(now+20, 1000, 1000)
	if query(now+20, "A", "24h").Today != 16 {
		t.Fatal("restart added cumulative totals")
	}
	h.audit(t.Context(), now, "PUT /admin/api/runtime-config", 200)
	for i := 0; i < 12; i++ {
		if _, err := h.save(t.Context(), now, store.RuntimeConfig{HistoryDays: 10 + i}, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.record(now+8*day, nil, nil, false, 7); err != nil {
		t.Fatal(err)
	}
	a, b, err := h.maintenance(t.Context())
	if err != nil || len(a) != 0 || len(b) != 10 || b[0].ID != 12 || query(now+8*day, "", "30d").Since != nil {
		t.Fatalf("retention %v %v %v", a, b, err)
	}
}

func TestRetryAcrossHourAndFreshness(t *testing.T) {
	h, err := OpenHistory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var timeout int
	if err := h.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("timeout %d %v", timeout, err)
	}
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Unix()
	h.signal("A", at-2, false)
	if _, err = h.db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	if err = h.record(at+1, nil, nil, false, 30); err == nil {
		t.Fatal("write should have failed")
	}
	if _, err = h.db.Exec("PRAGMA query_only=OFF"); err != nil {
		t.Fatal(err)
	}
	h.signal("A", at-2, true)
	if err = h.record(at+6, nil, nil, false, 30); err != nil {
		t.Fatal(err)
	}
	for _, dt := range []int64{0, 29, 30, 60} {
		out, err := h.query(t.Context(), at+6+dt, "A", "24h")
		if err != nil {
			t.Fatal(err)
		}
		prev := out.Series[22]
		if prev.Attempts != 1 || prev.Success != 1 || out.Fresh != (dt < 30) {
			t.Fatalf("retry/fresh %+v %v", prev, out.Fresh)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err = h.maintenance(ctx); err != context.Canceled {
		t.Fatalf("cancelled query: %v", err)
	}
}

func TestStreamGapAndMissingSamples(t *testing.T) {
	var s sample
	r := protocol.ClientStreamReport{ObservedAt: 100, Route: "direct"}
	s.stream(&r, 84)
	if s.direct != 0 || s.nrtt != 0 || s.nloss != 0 {
		t.Fatal("counted missing samples")
	}
	s.stream(&r, 85)
	s.stream(&r, 95)
	if s.direct != 20 {
		t.Fatal("concurrent durations")
	}
}
