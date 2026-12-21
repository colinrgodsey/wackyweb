package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/colinrgodsey/wackyweb/internal/config"
)

// handleLinks returns the operator-configured external links list (empty array when
// none are configured). These are plain hyperlinks rendered in the UI; wacky-web never
// fetches them itself.
func (s *Server) handleLinks(w http.ResponseWriter, r *http.Request) {
	out := s.links
	if out == nil {
		out = []config.ExternalLink{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}
