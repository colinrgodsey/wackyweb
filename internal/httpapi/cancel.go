package httpapi

import (
	"context"
	"net/http"
	"strings"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

// handleCancelTurn cancels the in-flight turn for one agent.
func (s *Server) handleCancelTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), agentCallTimeout)
	defer cancel()
	if _, err := s.agents.CancelTurn(ctx, &agentv1.CancelTurnRequest{AgentId: id, WorkspaceDir: s.wsDir}); err != nil {
		if strings.Contains(err.Error(), "no in-flight turn") {
			http.Error(w, "no in-flight turn", http.StatusConflict)
			return
		}
		http.Error(w, "cancel: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
