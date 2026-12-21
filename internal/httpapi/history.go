package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"

	"github.com/colinrgodsey/wackyweb/internal/sessionview"
)

// historyTurn is one turn as shown in the chat transcript.
type historyTurn struct {
	Seq   int64              `json:"seq"`
	Role  string             `json:"role"`
	Text  string             `json:"text"`
	Parts []sessionview.Part `json:"parts,omitempty"`
}

// handleHistory returns an agent's session turns, optionally restricted to those with a
// seq strictly greater than ?after_seq (default 0, the whole session) - a direct mapping
// onto ReadSession's own cursor.
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		http.Error(w, "bad after_seq", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), agentCallTimeout)
	defer cancel()
	resp, err := s.agents.ReadSession(ctx, &agentv1.ReadSessionRequest{
		AgentId:      id,
		WorkspaceDir: s.wsDir,
		AfterSeq:     afterSeq,
	})
	if err != nil {
		http.Error(w, "reading session: "+err.Error(), http.StatusBadGateway)
		return
	}

	out := make([]historyTurn, 0, len(resp.GetTurns()))
	for _, t := range resp.GetTurns() {
		out = append(out, historyTurn{
			Seq:   t.GetSeq(),
			Role:  t.GetRole(),
			Text:  sessionview.Text(t),
			Parts: sessionview.Parts(t),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

func parseAfterSeq(r *http.Request) (int64, error) {
	v := r.URL.Query().Get("after_seq")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, strconv.ErrSyntax
	}
	return n, nil
}
