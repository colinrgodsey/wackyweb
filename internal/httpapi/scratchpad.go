package httpapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

type scratchpadSummary struct {
	ID        string `json:"id"`
	Size      int64  `json:"size"`
	Lines     int32  `json:"lines"`
	CreatedBy string `json:"createdBy,omitempty"`
	IsBinary  bool   `json:"isBinary,omitempty"`
	MimeType  string `json:"mimeType,omitempty"`
}

type scratchpadListResponse struct {
	Entries      []scratchpadSummary `json:"entries"`
	TotalEntries int32               `json:"totalEntries"`
	MaxCapacity  int32               `json:"maxCapacity"`
}

type scratchpadContentResponse struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type scratchpadMatch struct {
	Line      int32  `json:"line"`
	SkipLines int32  `json:"skipLines"`
	Text      string `json:"text"`
}

type scratchpadSearchResponse struct {
	EntryID      string            `json:"entryId"`
	Query        string            `json:"query"`
	TotalMatches int32             `json:"totalMatches"`
	MaxResults   int32             `json:"maxResults"`
	Matches      []scratchpadMatch `json:"matches"`
}

// handleListScratchpads lists metadata for one agent's scratchpad store (read-only).
func (s *Server) handleListScratchpads(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), agentCallTimeout)
	defer cancel()

	resp, err := s.agents.ListScratchpads(ctx, &agentv1.ListScratchpadsRequest{
		AgentId:      id,
		WorkspaceDir: s.wsDir,
	})
	if err != nil {
		http.Error(w, "listing scratchpads: "+err.Error(), http.StatusBadGateway)
		return
	}

	entries := make([]scratchpadSummary, 0, len(resp.GetEntries()))
	for _, e := range resp.GetEntries() {
		entries = append(entries, scratchpadSummary{
			ID:        e.GetEntryId(),
			Size:      e.GetSize(),
			Lines:     e.GetLines(),
			CreatedBy: e.GetCreatedBy(),
			IsBinary:  e.GetIsBinary(),
			MimeType:  e.GetMimeType(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(scratchpadListResponse{
		Entries:      entries,
		TotalEntries: resp.GetTotalEntries(),
		MaxCapacity:  resp.GetMaxCapacity(),
	})
}

// handleGetScratchpad reads one scratchpad entry's text content, optionally paginated via
// ?skip_lines and ?num_lines. Read-only: binary entries cannot be read back as text.
func (s *Server) handleGetScratchpad(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry := r.PathValue("entry")

	skipLines, err := parseOptionalNonNegInt32(r, "skip_lines")
	if err != nil {
		http.Error(w, "bad skip_lines", http.StatusBadRequest)
		return
	}
	numLines, err := parseOptionalNonNegInt32(r, "num_lines")
	if err != nil {
		http.Error(w, "bad num_lines", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), agentCallTimeout)
	defer cancel()

	resp, err := s.agents.GetScratchpad(ctx, &agentv1.GetScratchpadRequest{
		AgentId:      id,
		EntryId:      entry,
		SkipLines:    skipLines,
		NumLines:     numLines,
		WorkspaceDir: s.wsDir,
	})
	if err != nil {
		writeScratchpadError(w, "reading scratchpad", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(scratchpadContentResponse{
		ID:   entry,
		Text: resp.GetText(),
	})
}

// handleSearchScratchpad searches lines of one scratchpad entry via ?q=... (required),
// with optional ?case_sensitive=true|false, ?regex=true|false, and ?max_results=N.
func (s *Server) handleSearchScratchpad(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry := r.PathValue("entry")
	q := r.URL.Query().Get("q")
	if q == "" {
		http.Error(w, "q is required", http.StatusBadRequest)
		return
	}

	var caseSensitive *bool
	if raw := r.URL.Query().Get("case_sensitive"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, "bad case_sensitive", http.StatusBadRequest)
			return
		}
		caseSensitive = &v
	}

	useRegex := false
	if raw := r.URL.Query().Get("regex"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, "bad regex", http.StatusBadRequest)
			return
		}
		useRegex = v
	}

	maxResultsPtr, err := parseOptionalNonNegInt32(r, "max_results")
	if err != nil {
		http.Error(w, "bad max_results", http.StatusBadRequest)
		return
	}
	var maxResults int32
	if maxResultsPtr != nil {
		maxResults = *maxResultsPtr
	}

	ctx, cancel := context.WithTimeout(r.Context(), agentCallTimeout)
	defer cancel()

	resp, err := s.agents.SearchScratchpad(ctx, &agentv1.SearchScratchpadRequest{
		AgentId:       id,
		EntryId:       entry,
		Query:         q,
		CaseSensitive: caseSensitive,
		UseRegex:      useRegex,
		MaxResults:    maxResults,
		WorkspaceDir:  s.wsDir,
	})
	if err != nil {
		writeScratchpadError(w, "searching scratchpad", err)
		return
	}

	matches := make([]scratchpadMatch, 0, len(resp.GetMatches()))
	for _, m := range resp.GetMatches() {
		matches = append(matches, scratchpadMatch{
			Line:      m.GetLine(),
			SkipLines: m.GetSkipLines(),
			Text:      m.GetText(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(scratchpadSearchResponse{
		EntryID:      resp.GetEntryId(),
		Query:        resp.GetQuery(),
		TotalMatches: resp.GetTotalMatches(),
		MaxResults:   resp.GetMaxResults(),
		Matches:      matches,
	})
}

func parseOptionalNonNegInt32(r *http.Request, name string) (*int32, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt32 {
		return nil, strconv.ErrSyntax
	}
	out := int32(n)
	return &out, nil
}

func writeScratchpadError(w http.ResponseWriter, op string, err error) {
	msg := err.Error()
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "not found"):
		http.Error(w, op+": "+msg, http.StatusNotFound)
	case strings.Contains(low, "binary"):
		http.Error(w, op+": "+msg, http.StatusUnsupportedMediaType)
	case strings.Contains(low, "invalid regex"), strings.Contains(low, "invalid entry"):
		http.Error(w, op+": "+msg, http.StatusBadRequest)
	default:
		http.Error(w, op+": "+msg, http.StatusBadGateway)
	}
}
