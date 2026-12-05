//go:build windows

package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"audesk/host/syswin"
)

type RestartStatus struct {
	ID      uint64 `json:"id"`
	State   string `json:"state,omitempty"`
	Message string `json:"message,omitempty"`
}

func (s *Server) restartSnapshot() RestartStatus {
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	return s.restart
}

func (s *Server) cancelPendingRestart() bool {
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	if s.restart.State != "waiting" {
		return false
	}
	s.cancelRestart()
	s.cancelRestart = nil
	s.restart.State = "cancelled"
	return true
}

func decodeAction(w http.ResponseWriter, r *http.Request, opt *ActionOptions) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(opt); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid Apollo action request")
		return false
	}
	return true
}

func writeApolloActionError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if errors.Is(err, syswin.ErrStreamActive) || errors.Is(err, syswin.ErrStreamStateUnknown) {
		code = http.StatusConflict
	}
	writeErr(w, code, err.Error())
}

func (s *Server) handleRestartApollo(w http.ResponseWriter, r *http.Request) {
	if s.agent.Snapshot().SandboxMode {
		writeErr(w, http.StatusForbidden, "Apollo actions are disabled in sandbox mode")
		return
	}
	var opt ActionOptions
	if !decodeAction(w, r, &opt) {
		return
	}
	if opt.WaitIdle && opt.Force {
		writeErr(w, http.StatusBadRequest, "scheduled restart requires confirmed idle")
		return
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	if s.restart.State == "waiting" || s.restart.State == "running" {
		if opt.WaitIdle && s.restart.State == "waiting" {
			writeJSON(w, http.StatusAccepted, s.restart)
			return
		}
		writeErr(w, http.StatusConflict, "an Apollo restart is already pending")
		return
	}

	job := RestartStatus{ID: s.restart.ID + 1}
	if opt.WaitIdle {
		job.State = "waiting"
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		s.cancelRestart = cancel
		s.restart = job
		go s.waitForApolloIdle(ctx, cancel, job.ID)
	} else {
		if err := syswin.CheckApolloAction(r.Context(), &s.apollo, opt.Force); err != nil {
			writeApolloActionError(w, err)
			return
		}
		job.State = "running"
		s.restart = job
		go s.runApolloRestart(job.ID, opt.Force)
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) waitForApolloIdle(ctx context.Context, cancel context.CancelFunc, id uint64) {
	defer cancel()
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	idle := 0
	for {
		select {
		case <-ctx.Done():
			s.actionMu.Lock()
			if s.restart.ID == id && s.restart.State == "waiting" {
				s.restart.State = "failed"
				s.restart.Message = "Apollo idle state could not be confirmed before the deadline"
				s.cancelRestart = nil
			}
			s.actionMu.Unlock()
			return
		case <-timer.C:
			if syswin.ApolloActionState(ctx, &s.apollo) == syswin.StreamIdle {
				idle++
			} else {
				idle = 0
			}
			if idle < 3 {
				continue
			}
			s.actionMu.Lock()
			if s.restart.ID != id || s.restart.State != "waiting" {
				s.actionMu.Unlock()
				return
			}
			if ctx.Err() != nil {
				s.actionMu.Unlock()
				continue
			}
			s.restart.State = "running"
			s.cancelRestart = nil
			s.actionMu.Unlock()
			s.runApolloRestart(id, false)
			return
		}
	}
}

func (s *Server) runApolloRestart(id uint64, force bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	err := syswin.RestartApolloService(ctx, &s.apollo, force)
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	if s.restart.ID != id {
		return
	}
	if err != nil {
		s.restart.State = "failed"
		s.restart.Message = err.Error()
		s.agent.LogBuffer().Warn("apollo", "Apollo restart failed: %v", err)
		return
	}
	s.restart.State = "succeeded"
	s.agent.LogBuffer().Info("apollo", "ApolloService restarted")
}

func (s *Server) handleCancelApolloRestart(w http.ResponseWriter, _ *http.Request) {
	if !s.cancelPendingRestart() {
		writeErr(w, http.StatusConflict, "no waiting Apollo restart can be cancelled")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
}

type apolloLoginPayload struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleApolloLogin(w http.ResponseWriter, r *http.Request) {
	if s.agent.Snapshot().SandboxMode {
		writeErr(w, http.StatusForbidden, "Apollo management login is disabled in sandbox mode")
		return
	}
	var payload apolloLoginPayload
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&payload); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid Apollo management login")
		return
	}
	if err := s.apollo.SignIn(r.Context(), payload.Username, payload.Password); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"connected": true})
}

func (s *Server) handleApolloLogout(w http.ResponseWriter, _ *http.Request) {
	if err := s.apollo.SignOut(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"connected": false})
}

func (c *Client) LoginApollo(ctx context.Context, username, password string) error {
	return c.Do(ctx, http.MethodPost, "/apollo/session", apolloLoginPayload{Username: username, Password: password}, nil)
}

func (c *Client) LogoutApollo(ctx context.Context) error {
	return c.Do(ctx, http.MethodDelete, "/apollo/session", nil, nil)
}

func (c *Client) CancelApolloRestart(ctx context.Context) error {
	return c.Do(ctx, http.MethodDelete, "/actions/restart-apollo", nil, nil)
}
