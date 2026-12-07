package core

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"audesk/protocol"
	"audesk/transport"
)

func (a *Agent) runP2P(ctx context.Context, cfg HostConfig) {
	endpoint := cfg.ServerURL + "/api/v2/hosts/" + cfg.HostID + "/p2p"
	sessions := make(map[string]context.CancelFunc)
	var work sync.WaitGroup
	defer func() {
		for _, cancel := range sessions {
			cancel()
		}
		work.Wait()
	}()
	var revision uint64
	for ctx.Err() == nil {
		var inbox protocol.P2PInbox
		url := endpoint + "/inbox?after=" + strconv.FormatUint(revision, 10)
		if err := a.doJSON(ctx, a.httpClient, http.MethodGet, url, cfg.HostToken, nil, &inbox); err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}
		revision = inbox.Revision
		current := make(map[string]bool, len(inbox.Sessions))
		for _, item := range inbox.Sessions {
			if !protocol.IsHexID(item.ID, 32) || item.Rejected {
				continue
			}
			current[item.ID] = true
			if _, known := sessions[item.ID]; known || item.Offer == nil || item.Answer != nil {
				continue
			}
			sessionCtx, cancel := context.WithCancel(ctx)
			sessions[item.ID] = cancel
			work.Go(func() {
				defer cancel()
				a.serveP2P(sessionCtx, cfg, endpoint+"/"+item.ID+"/answer", inbox.STUN, *item.Offer)
			})
		}
		for id, cancel := range sessions {
			if !current[id] {
				cancel()
				delete(sessions, id)
			}
		}
	}
}

func (a *Agent) serveP2P(ctx context.Context, cfg HostConfig, answerURL string, stun []string, offer protocol.P2POffer) {
	port := cfg.ApolloHTTPPort
	if _, err := protocol.ApolloPorts(port); err != nil {
		return
	}
	budget := 3 * time.Second
	if offer.Deep {
		budget = 30 * time.Second
	}
	deadline := time.Now().Add(budget)
	peer, err := transport.NewP2PPeer(ctx, stun)
	if err != nil {
		_ = a.doJSON(ctx, a.httpClient, http.MethodPost, answerURL, cfg.HostToken, protocol.ICEDescription{}, nil)
		return
	}
	defer peer.Close()
	answer, err := peer.Gather(time.Until(deadline))
	if err != nil {
		_ = a.doJSON(ctx, a.httpClient, http.MethodPost, answerURL, cfg.HostToken, protocol.ICEDescription{}, nil)
		return
	}
	signalCtx, cancel := context.WithDeadline(ctx, deadline)
	err = a.doJSON(signalCtx, a.httpClient, http.MethodPost, answerURL, cfg.HostToken, answer, nil)
	cancel()
	if err != nil {
		return
	}
	quic, err := peer.Connect(answer, offer.Description, false, offer.Deep, time.Until(deadline))
	if err != nil {
		a.logs.Info("p2p", "Direct session unavailable")
		return
	}
	a.logs.Info("p2p", "Direct session authenticated")
	_ = transport.ServeHostForPortWithCursor(quic, port, a.opts.CursorSource)
}
