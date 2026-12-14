package api

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/server/store"
	"audesk/server/wg"
	_ "modernc.org/sqlite"
)

// All buckets use a fixed UTC+8 calendar, independent of the VPS timezone.
const day = 86400
const zone = 8 * 3600

func bucket(t, step int64) int64 { return (t+zone)/step*step - zone }

type hourHost struct {
	at   int64
	host string
}

type counts struct{ attempts, success int }

type baseline struct {
	at      int64
	rx, tx  uint64
	streams map[string]int64
}

type sample struct {
	rx, tx                                              uint64
	online, direct, p2p, v4, v6, rtt, nrtt, loss, nloss int64
	counts
}

type History struct {
	db  *sql.DB
	dir string
	// The sampler is the sole owner of these baselines.
	prev        map[string]baseline
	cpu         cpuTimes
	lastCleanup int64
	mu          sync.Mutex
	pending     map[hourHost]counts
	live        liveStats
	lastWarning time.Time
}

type liveStats struct {
	At             int64
	WG             bool
	RxRate, TxRate float64
	RatesKnown     bool
	Resources      resources
}

type resources struct{ CPU, Memory, Disk *float64 }

func OpenHistory(dir string) (*History, error) {
	path := filepath.Join(dir, "admin-history.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA journal_mode=WAL;
 PRAGMA synchronous=NORMAL;
 CREATE TABLE IF NOT EXISTS hourly(
 at INTEGER,host TEXT,rx INTEGER,tx INTEGER,online INTEGER,direct INTEGER,p2p INTEGER,v4 INTEGER,v6 INTEGER,
 rtt INTEGER,nrtt INTEGER,loss INTEGER,nloss INTEGER,attempts INTEGER,success INTEGER,PRIMARY KEY(at,host)) WITHOUT ROWID;
 CREATE TABLE IF NOT EXISTS actions(at INTEGER,operation TEXT,status INTEGER);
 CREATE TABLE IF NOT EXISTS snapshots(id INTEGER PRIMARY KEY AUTOINCREMENT,at INTEGER,config BLOB);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &History{db: db, dir: dir, pending: make(map[hourHost]counts)}, nil
}

// HistoryErrorKind omits paths, SQL text and user data from diagnostics.
func HistoryErrorKind(err error) string {
	var sqliteErr interface{ Code() int }
	switch {
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.As(err, &sqliteErr):
		switch sqliteErr.Code() & 255 {
		case 5, 6:
			return "database busy"
		case 8:
			return "read only"
		case 10:
			return "I/O error"
		case 11, 26:
			return "invalid database"
		case 13:
			return "disk full"
		case 14:
			return "cannot open database"
		}
		return "SQLite error"
	default:
		return "storage unavailable"
	}
}

func (h *History) warn(op string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	h.mu.Lock()
	if time.Since(h.lastWarning) < time.Minute {
		h.mu.Unlock()
		return
	}
	h.lastWarning = time.Now()
	h.mu.Unlock()
	log.Printf("Admin history %s failed: %s", op, HistoryErrorKind(err))
}

func (h *History) Close() error { return h.db.Close() }

// Never perform I/O under the signaling lock. Credit the first activation to
// the offer's hour, even when negotiation straddles an hour boundary.
func (h *History) signal(id string, at int64, active bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	k := hourHost{bucket(at, 3600), id}
	c := h.pending[k]
	if active {
		c.success++
	} else {
		c.attempts++
	}
	h.pending[k] = c
}

func (s *Server) RunHistory(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		peers, err := s.wg.PeerStats()
		h := s.cfg.History
		if err != nil {
			peers = nil
		}
		if err := h.record(s.nowFunc().Unix(), s.store.ListAdminHosts(), peers, err == nil, s.store.RuntimeConfig().RetentionDays()); err != nil {
			h.warn("sample", err)
			h.mu.Lock()
			h.live = liveStats{}
			h.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func delta(v, old uint64) uint64 {
	if v < old {
		return v
	}
	return v - old
}

func (m *sample) stream(report *protocol.ClientStreamReport, previous int64) {
	if report.ObservedAt <= previous {
		return
	}
	dt := report.ObservedAt - previous
	if previous == 0 || dt > 15 {
		dt = 0
	}
	switch report.Route {
	case "direct":
		m.direct += dt
	case "p2p":
		m.p2p += dt
	case "relay_ipv4":
		m.v4 += dt
	case "relay_ipv6":
		m.v6 += dt
	}
	if report.ControlRTTMS != nil {
		m.rtt += int64(*report.ControlRTTMS)
		m.nrtt++
	}
	if report.FrameLossBP != nil {
		m.loss += int64(*report.FrameLossBP)
		m.nloss++
	}
}

func (h *History) record(now int64, hosts []store.AdminHostSnapshot, peers map[string]wg.PeerStats, ok bool, days int) error {
	live := liveStats{At: now, WG: ok, Resources: readResources(h.dir, &h.cpu)}
	rows := make(map[hourHost]sample)
	next := make(map[string]baseline)
	for _, snap := range hosts {
		id := snap.Host.HostID
		last := h.prev[id]
		cur := baseline{streams: make(map[string]int64)}
		var m sample
		if p, found := peers[snap.Host.WGPublicKey]; ok && found {
			cur.at, cur.rx, cur.tx = now, p.RxBytes, p.TxBytes
			if dt := now - last.at; last.at > 0 && dt > 0 && dt <= 15 {
				m.rx = delta(cur.rx, last.rx)
				m.tx = delta(cur.tx, last.tx)
				live.RatesKnown = true
				live.RxRate += float64(m.rx) / float64(dt)
				live.TxRate += float64(m.tx) / float64(dt)
				if !p.LatestHandshake.IsZero() && now-p.LatestHandshake.Unix() < 180 {
					m.online = dt
				}
			}
		}
		for _, c := range snap.Clients {
			if c.Stream == nil {
				continue
			}
			cur.streams[c.ClientCertSHA256] = c.Stream.ObservedAt
			m.stream(c.Stream, last.streams[c.ClientCertSHA256])
		}
		next[id] = cur
		if m != (sample{}) {
			rows[hourHost{bucket(now, 3600), id}] = m
		}
	}
	h.mu.Lock()
	pending := h.pending
	h.pending = make(map[hourHost]counts)
	h.mu.Unlock()
	for key, c := range pending {
		m := rows[key]
		m.counts = c
		rows[key] = m
	}
	if err := h.flush(now, rows, days); err != nil {
		h.mu.Lock()
		for key, c := range pending {
			if key.at >= bucket(now, 3600)-3600 {
				v := h.pending[key]
				v.attempts += c.attempts
				v.success += c.success
				h.pending[key] = v
			}
		}
		h.mu.Unlock()
		return err
	}
	h.mu.Lock()
	h.prev = next
	h.live = live
	h.mu.Unlock()
	return nil
}

func (h *History) flush(now int64, rows map[hourHost]sample, days int) error {
	clean := bucket(now, 3600) != h.lastCleanup
	if !clean && len(rows) == 0 {
		return nil
	}
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, m := range rows {
		_, err = tx.Exec(`INSERT INTO hourly VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(at,host) DO UPDATE SET rx=rx+excluded.rx,tx=tx+excluded.tx,online=online+excluded.online,
 direct=direct+excluded.direct,p2p=p2p+excluded.p2p,v4=v4+excluded.v4,v6=v6+excluded.v6,
 rtt=rtt+excluded.rtt,nrtt=nrtt+excluded.nrtt,loss=loss+excluded.loss,nloss=nloss+excluded.nloss,
 attempts=attempts+excluded.attempts,success=success+excluded.success`,
			k.at, k.host, m.rx, m.tx, m.online, m.direct, m.p2p, m.v4, m.v6, m.rtt, m.nrtt, m.loss, m.nloss, m.attempts, m.success)
		if err != nil {
			return err
		}
	}
	if clean {
		cutoff := bucket(now, day) - int64(days-1)*day
		for _, q := range []string{"DELETE FROM hourly WHERE at < ?", "DELETE FROM actions WHERE at < ?"} {
			if _, err = tx.Exec(q, cutoff); err != nil {
				return err
			}
		}
	}
	if err = tx.Commit(); err == nil {
		h.lastCleanup = bucket(now, 3600)
	}
	return err
}

type point struct {
	At, Rx, Tx, Online, Direct, P2P, V4, V6, Attempts, Success int64
	RTT, Loss                                                  *float64
}

type summary struct {
	Live         liveStats
	Fresh        bool
	Today, Month int64
	Since        *int64
	Series       []point
	Days         int
}

func (h *History) query(ctx context.Context, now int64, host, span string) (summary, error) {
	var out summary
	h.mu.Lock()
	out.Live = h.live
	out.Fresh = out.Live.At > 0 && now >= out.Live.At && now-out.Live.At < 30
	h.mu.Unlock()
	step, n := int64(3600), 24
	switch span {
	case "", "24h":
	case "7d":
		step, n = day, 7
	case "30d":
		step, n = day, 30
	default:
		return out, errors.New("invalid span")
	}
	start := bucket(now, step) - int64(n-1)*step
	today := bucket(now, day)
	month := today - int64(time.Unix(now+zone, 0).UTC().Day()-1)*day
	err := h.db.QueryRowContext(ctx, `SELECT
 (SELECT min(at) FROM hourly WHERE (?='' OR host=?) AND at<=?),
 coalesce(sum(CASE WHEN at>=? THEN rx+tx ELSE 0 END),0),
 coalesce(sum(rx+tx),0) FROM hourly WHERE at BETWEEN ? AND ? AND (?='' OR host=?)`,
		host, host, now, today, month, now, host, host).Scan(&out.Since, &out.Today, &out.Month)
	if err != nil {
		return out, err
	}
	rows, err := h.db.QueryContext(ctx, `SELECT ((at+28800)/?)*?-28800 AS stamp,sum(rx),sum(tx),sum(online),sum(direct),sum(p2p),sum(v4),sum(v6),
 sum(attempts),sum(success),1.0*sum(rtt)/nullif(sum(nrtt),0),sum(loss)/nullif(100.0*sum(nloss),0)
 FROM hourly WHERE at BETWEEN ? AND ? AND (?='' OR host=?) GROUP BY stamp ORDER BY stamp`, step, step, start, now, host, host)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Series = make([]point, n)
	for i := range out.Series {
		out.Series[i].At = start + int64(i)*step
	}
	for rows.Next() {
		var p point
		if err = rows.Scan(&p.At, &p.Rx, &p.Tx, &p.Online, &p.Direct, &p.P2P, &p.V4, &p.V6, &p.Attempts, &p.Success, &p.RTT, &p.Loss); err != nil {
			return out, err
		}
		out.Series[(p.At-start)/step] = p
	}
	return out, rows.Err()
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	h := s.cfg.History
	if h == nil {
		writeError(w, 503, "历史数据库不可用")
		return
	}
	q := r.URL.Query()
	host, span := q.Get("host"), q.Get("span")
	if host != "" && !protocol.IsHexID(host, 16) || span != "" && span != "24h" && span != "7d" && span != "30d" {
		writeError(w, 400, "筛选参数无效")
		return
	}
	out, err := h.query(r.Context(), s.nowFunc().Unix(), host, span)
	if err != nil {
		h.warn("query", err)
		writeError(w, 503, "历史查询失败")
		return
	}
	out.Days = s.store.RuntimeConfig().RetentionDays()
	writeJSON(w, 200, out)
}
