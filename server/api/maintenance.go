package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"audesk/server/store"
)

// Record the registered route pattern only, never path values, request bodies,
// credentials, headers or raw subprocess output.
type actionWriter struct {
	http.ResponseWriter
	status int
}

func (w *actionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *actionWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (h *History) audit(ctx context.Context, at int64, pattern string, status int) {
	if _, err := h.db.ExecContext(ctx, "INSERT INTO actions VALUES(?,?,?)", at, pattern, status); err != nil {
		h.warn("audit", err)
	}
}

type action struct {
	At        int64
	Operation string
	Status    int
}

type snapshot struct{ ID, At int64 }

func (h *History) maintenance(ctx context.Context) ([]action, []snapshot, error) {
	a := []action{}
	b := []snapshot{}
	rows, err := h.db.QueryContext(ctx, "SELECT at,operation,status FROM actions ORDER BY rowid DESC LIMIT 30")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v action
		if err = rows.Scan(&v.At, &v.Operation, &v.Status); err != nil {
			return nil, nil, err
		}
		a = append(a, v)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = h.db.QueryContext(ctx, "SELECT id,at FROM snapshots ORDER BY id DESC")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v snapshot
		if err = rows.Scan(&v.ID, &v.At); err != nil {
			return nil, nil, err
		}
		b = append(b, v)
	}
	return a, b, rows.Err()
}

const pruneSnapshots = "DELETE FROM snapshots WHERE id NOT IN (SELECT id FROM snapshots ORDER BY id DESC LIMIT 10)"

// Commit the safety copy before changing runtime.json. Delay eviction until
// the file update succeeds so a failed restore cannot displace an older copy.
func (h *History) save(ctx context.Context, at int64, cfg store.RuntimeConfig, restoring bool) (int64, error) {
	data, err := json.Marshal(cfg)
	if err != nil {
		return 0, err
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "INSERT INTO snapshots(at,config) VALUES(?,?)", at, data)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if !restoring {
		if _, err = tx.ExecContext(ctx, pruneSnapshots); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

func (s *Server) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	h := s.cfg.History
	if h == nil {
		writeError(w, 503, "历史数据库不可用")
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		a, b, err := h.maintenance(r.Context())
		if err != nil {
			h.warn("actions", err)
			writeError(w, 503, "无法读取操作记录")
			return
		}
		writeJSON(w, 200, map[string]any{"actions": a, "backups": b})
		return
	}
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	ctx := r.Context()
	var restore store.RuntimeConfig
	raw := r.PathValue("id")
	if raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, 400, "无效快照编号")
			return
		}
		var data []byte
		err = h.db.QueryRowContext(ctx, "SELECT config FROM snapshots WHERE id=?", id).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, 404, "快照不存在")
			return
		}
		if err != nil {
			h.warn("read snapshot", err)
			writeError(w, 503, "无法读取快照")
			return
		}
		var cfg *store.RuntimeConfig
		if json.Unmarshal(data, &cfg) != nil || cfg == nil || store.ValidateRuntimeConfig(*cfg) != nil {
			writeError(w, 422, "快照内容无效，未修改当前配置")
			return
		}
		restore = *cfg
	}
	id, err := h.save(ctx, s.nowFunc().Unix(), s.store.RuntimeConfig(), raw != "")
	if err != nil {
		h.warn("backup", err)
		writeError(w, 503, "当前配置备份失败")
		return
	}
	if raw != "" {
		ok := ctx.Err() == nil && s.applyRuntime(w, restore)
		// Finish cleanup even if the client disconnected after the file write.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if ok {
			_, err = h.db.ExecContext(cleanup, pruneSnapshots)
		} else {
			_, err = h.db.ExecContext(cleanup, "DELETE FROM snapshots WHERE id=?", id)
		}
		if err != nil {
			h.warn("prune snapshots", err)
		}
		return
	}
	writeJSON(w, 201, map[string]bool{"ok": true})
}
