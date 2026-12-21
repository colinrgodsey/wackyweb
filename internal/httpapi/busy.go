package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

const (
	// busyCallTimeout bounds a single InspectAgentLocks RPC.
	busyCallTimeout = 5 * time.Second
)

// busyCacheTTL is the server-side cache lifetime for GET /api/agents/busy so multiple
// open browser tabs coalesce onto a single InspectAgentLocks RPC.
var (
	busyCacheTTL = 1500 * time.Millisecond
	busyNow      = time.Now
)

// busyAgentInfo is the sanitized per-agent busy payload returned to the browser.
// Deliberately omits holder_pid, holder_command, and agent_dir (host details).
type busyAgentInfo struct {
	Since string `json:"since,omitempty"`
}

type busyResponse struct {
	Busy map[string]busyAgentInfo `json:"busy"`
}

type busyInFlight struct {
	done    chan struct{}
	payload []byte
	err     error
}

type busyCache struct {
	mu        sync.Mutex
	payload   []byte
	expiresAt time.Time
	inFlight  *busyInFlight
}

// buildBusyResponse extracts the busy agent map from InspectAgentLocks observations.
// Lock files outlive release, so an agent is busy only when the lock file exists AND
// its recorded holder PID is valid and currently alive.
func buildBusyResponse(obs []*agentv1.AgentLockObservation) busyResponse {
	out := busyResponse{
		Busy: make(map[string]busyAgentInfo),
	}
	for _, o := range obs {
		if o == nil || o.GetAgentId() == "" {
			continue
		}
		if !o.GetLockExists() || !o.GetHolderPidValid() || !o.GetHolderAlive() {
			continue
		}
		var info busyAgentInfo
		if ts := o.GetLockHeldSince(); ts != nil && ts.IsValid() {
			info.Since = ts.AsTime().UTC().Format(time.RFC3339)
		}
		out.Busy[o.GetAgentId()] = info
	}
	return out
}

// handleAgentsBusy serves GET /api/agents/busy behind session auth. Results are cached
// server-side for busyCacheTTL and concurrent cache misses coalesce into a single RPC.
func (s *Server) handleAgentsBusy(w http.ResponseWriter, r *http.Request) {
	payload, err := s.getBusyPayload(r.Context())
	if err != nil {
		http.Error(w, "inspecting agent locks: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(payload)
}

func (s *Server) getBusyPayload(reqCtx context.Context) ([]byte, error) {
	now := busyNow()
	s.busy.mu.Lock()
	if len(s.busy.payload) > 0 && now.Before(s.busy.expiresAt) {
		cached := s.busy.payload
		s.busy.mu.Unlock()
		return cached, nil
	}
	if f := s.busy.inFlight; f != nil {
		s.busy.mu.Unlock()
		select {
		case <-f.done:
			return f.payload, f.err
		case <-reqCtx.Done():
			return nil, reqCtx.Err()
		}
	}
	f := &busyInFlight{done: make(chan struct{})}
	s.busy.inFlight = f
	s.busy.mu.Unlock()

	// Decouple the shared RPC from a single caller's cancellation while keeping a hard bound.
	rpcCtx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), busyCallTimeout)
	resp, rpcErr := s.agents.InspectAgentLocks(rpcCtx, &agentv1.InspectAgentLocksRequest{WorkspaceDir: s.wsDir})
	cancel()

	var (
		payload []byte
		err     error
	)
	if rpcErr != nil {
		err = rpcErr
	} else {
		body := buildBusyResponse(resp.GetObservations())
		payload, err = json.Marshal(body)
		if err == nil {
			payload = append(payload, '\n')
		}
	}

	f.payload = payload
	f.err = err

	s.busy.mu.Lock()
	if err == nil {
		s.busy.payload = payload
		s.busy.expiresAt = busyNow().Add(busyCacheTTL)
	}
	s.busy.inFlight = nil
	close(f.done)
	s.busy.mu.Unlock()

	if reqCtx.Err() != nil {
		return nil, reqCtx.Err()
	}
	return payload, err
}
