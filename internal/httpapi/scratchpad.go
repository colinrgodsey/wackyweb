package httpapi

import (
	"container/list"
	"context"
	"encoding/json"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"github.com/colinrgodsey/wackyweb/internal/sessionview"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	scratchpadTextCacheMaxEntries = 128
	scratchpadTextCacheMaxBytes   = 1 << 20 // 1 MiB cap per cached text entry
	scratchpadRawCallTimeout      = 30 * time.Second
)

var (
	scratchpadTextCacheMaxTotalBytes = 16 << 20 // 16 MiB aggregate byte budget across all cached text entries
	scratchpadTextCacheTTL           = 60 * time.Second
	scratchpadNow                    = time.Now
)

type cachedScratchpadText struct {
	key       string
	text      string
	expiresAt time.Time
	elem      *list.Element
}

type scratchpadTextCache struct {
	mu         sync.Mutex
	entries    map[string]*cachedScratchpadText
	order      *list.List // front = least recently used, back = most recently used
	totalBytes int
}

func (c *scratchpadTextCache) removeLocked(e *cachedScratchpadText) {
	delete(c.entries, e.key)
	if c.order != nil && e.elem != nil {
		c.order.Remove(e.elem)
	}
	c.totalBytes -= len(e.text)
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func (c *scratchpadTextCache) get(agentID, entryID string) (string, bool) {
	now := scratchpadNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return "", false
	}
	key := agentID + "\x00" + entryID
	e, ok := c.entries[key]
	if !ok {
		return "", false
	}
	if !now.Before(e.expiresAt) {
		c.removeLocked(e)
		return "", false
	}
	if c.order != nil && e.elem != nil {
		c.order.MoveToBack(e.elem)
	}
	return e.text, true
}

func (c *scratchpadTextCache) set(agentID, entryID, text string) {
	if len(text) > scratchpadTextCacheMaxBytes || len(text) > scratchpadTextCacheMaxTotalBytes {
		return
	}
	now := scratchpadNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*cachedScratchpadText)
		c.order = list.New()
	}
	key := agentID + "\x00" + entryID
	if existing, ok := c.entries[key]; ok {
		c.removeLocked(existing)
	}
	// Sweep expired entries before evicting live entries when approaching count or byte limits.
	if len(c.entries) >= scratchpadTextCacheMaxEntries || c.totalBytes+len(text) > scratchpadTextCacheMaxTotalBytes {
		for el := c.order.Front(); el != nil; {
			next := el.Next()
			ev := el.Value.(*cachedScratchpadText)
			if !now.Before(ev.expiresAt) {
				c.removeLocked(ev)
			}
			el = next
		}
	}
	// Evict least-recently-used entries until both entry-count and aggregate byte budgets fit.
	for (len(c.entries) >= scratchpadTextCacheMaxEntries || c.totalBytes+len(text) > scratchpadTextCacheMaxTotalBytes) && c.order.Len() > 0 {
		oldest := c.order.Front().Value.(*cachedScratchpadText)
		c.removeLocked(oldest)
	}
	entry := &cachedScratchpadText{
		key:       key,
		text:      text,
		expiresAt: now.Add(scratchpadTextCacheTTL),
	}
	entry.elem = c.order.PushBack(entry)
	c.entries[key] = entry
	c.totalBytes += len(text)
}

// canonicalInlineImageMIME normalizes mimeType and reports whether it is in the strict
// allowlist of raster image formats safe to render inline via <img>. SVG (image/svg+xml)
// is explicitly excluded because SVG can embed script (XSS risk) and must always be
// served as an attachment download.
func canonicalInlineImageMIME(mimeType string) (string, bool) {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(mimeType))
	if err != nil {
		return "", false
	}
	switch strings.ToLower(mt) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return strings.ToLower(mt), true
	default:
		return "", false
	}
}

// IsInlineImageMIME reports whether mimeType is in the strict allowlist of raster image
// formats safe to render inline via <img>. SVG (image/svg+xml) is explicitly excluded
// because SVG can embed script (XSS risk) and must always be served as a download.
func IsInlineImageMIME(mimeType string) bool {
	_, ok := canonicalInlineImageMIME(mimeType)
	return ok
}

func downloadExtensionForMIME(mimeType string) string {
	mt, _, err := mime.ParseMediaType(strings.TrimSpace(mimeType))
	if err != nil {
		return ".bin"
	}
	switch strings.ToLower(mt) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/svg+xml":
		return ".svg"
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/csv":
		return ".csv"
	case "application/json":
		return ".json"
	case "application/zip":
		return ".zip"
	case "application/gzip":
		return ".gz"
	case "application/x-tar":
		return ".tar"
	default:
		return ".bin"
	}
}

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
// ?skip_lines and ?num_lines. Full-entry text reads (immutable entries) are cached briefly
// server-side per (agent, entry) to avoid redundant RPCs during inline sentinel expansion.
func (s *Server) handleGetScratchpad(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry := r.PathValue("entry")
	if !sessionview.IsValidSentinelID(id) || !sessionview.IsValidSentinelID(entry) {
		http.Error(w, "invalid agent or entry id", http.StatusBadRequest)
		return
	}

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

	cacheable := skipLines == nil && numLines == nil
	if cacheable {
		if text, ok := s.spTextCache.get(id, entry); ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(scratchpadContentResponse{
				ID:   entry,
				Text: text,
			})
			return
		}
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

	text := resp.GetText()
	if cacheable {
		s.spTextCache.set(id, entry, text)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(scratchpadContentResponse{
		ID:   entry,
		Text: text,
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

// handleGetScratchpadRaw retrieves the raw bytes of a scratchpad entry via
// GetScratchpadData (D125). Allowlisted raster images (png, jpeg, gif, webp) whose bytes
// match their declared type are served inline unless ?download=1 is set; every other
// type (including SVG, PDF, HTML, and arbitrary binaries) is forced to
// application/octet-stream with Content-Disposition: attachment.
func (s *Server) handleGetScratchpadRaw(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	entry := r.PathValue("entry")
	if !sessionview.IsValidSentinelID(id) || !sessionview.IsValidSentinelID(entry) {
		http.Error(w, "invalid agent or entry id", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), scratchpadRawCallTimeout)
	defer cancel()

	resp, err := s.agents.GetScratchpadData(ctx, &agentv1.GetScratchpadDataRequest{
		AgentId:      id,
		EntryId:      entry,
		WorkspaceDir: s.wsDir,
	})
	if err != nil {
		writeScratchpadError(w, "reading scratchpad data", err)
		return
	}

	data := resp.GetData()
	rawMIME := resp.GetMimeType()
	qDownload := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("download")))
	forceDownload := qDownload == "1" || qDownload == "true"

	inlineCT, allowInline := canonicalInlineImageMIME(rawMIME)
	if allowInline && !forceDownload {
		// Defense in depth: confirm actual payload magic bytes match the allowlisted
		// raster image type so mislabeled SVG/HTML can never be served inline.
		sniffCT, sniffOK := canonicalInlineImageMIME(http.DetectContentType(data))
		if len(data) == 0 || !sniffOK || sniffCT != inlineCT {
			allowInline = false
		}
	}

	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=300")
	if allowInline && !forceDownload {
		w.Header().Set("Content-Type", inlineCT)
	} else {
		filename := entry + downloadExtensionForMIME(rawMIME)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": filename,
		}))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeScratchpadError(w http.ResponseWriter, op string, err error) {
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.NotFound:
			http.Error(w, op+": "+st.Message(), http.StatusNotFound)
			return
		case codes.ResourceExhausted:
			http.Error(w, op+": "+st.Message(), http.StatusRequestEntityTooLarge)
			return
		case codes.InvalidArgument:
			http.Error(w, op+": "+st.Message(), http.StatusBadRequest)
			return
		case codes.Unimplemented:
			http.Error(w, op+": "+st.Message(), http.StatusNotImplemented)
			return
		}
	}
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
