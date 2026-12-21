package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// agentCallTimeout bounds each RPC this gateway makes on a request's behalf, so a stuck
// child process surfaces as a slow page, not a hung request forever.
const agentCallTimeout = 10 * time.Second

// inspectAgentTimeout bounds each per-agent InspectAgent call so a single busy or locked
// agent cannot starve or stall metadata for the rest of the sidebar.
var inspectAgentTimeout = 2 * time.Second

const maxInspectConcurrency = 8

// agentSummary is the subset of InspectAgentResponse this UI shows in the agent picker.
// Deliberately narrow: no filesystem paths, no allowed_agents roster, nothing beyond
// what helps someone choose an agent to talk to.
type agentSummary struct {
	ID           string   `json:"id"`
	RuntimeValid bool     `json:"runtimeValid"`
	SessionTurns int32    `json:"sessionTurns"`
	Skills       []string `json:"skills"`
}

// handleAgents lists every agent in the workspace (ListAgents) and enriches each with a
// few InspectAgent fields for the picker. One route, mapping onto exactly the two RPCs
// it needs - not a generic proxy.
func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), agentCallTimeout)
	defer cancel()

	list, err := s.agents.ListAgents(ctx, &agentv1.ListAgentsRequest{WorkspaceDir: s.wsDir})
	if err != nil {
		http.Error(w, "listing agents: "+err.Error(), http.StatusBadGateway)
		return
	}

	ids := list.GetAgentIds()
	out := make([]agentSummary, len(ids))
	sem := make(chan struct{}, maxInspectConcurrency)
	var wg sync.WaitGroup

	for i, id := range ids {
		out[i] = agentSummary{ID: id}
		wg.Add(1)
		go func(idx int, agentID string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			ictx, icancel := context.WithTimeout(ctx, inspectAgentTimeout)
			defer icancel()
			if info, err := s.agents.InspectAgent(ictx, &agentv1.InspectAgentRequest{AgentId: agentID, WorkspaceDir: s.wsDir}); err == nil {
				out[idx].RuntimeValid = info.GetRuntimeJsonValid()
				out[idx].SessionTurns = info.GetSessionTurnCount()
				out[idx].Skills = info.GetDiscoveredSkills()
			}
		}(i, id)
	}
	wg.Wait()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}
