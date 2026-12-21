package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"

	"github.com/colinrgodsey/wackyweb/internal/sessionview"
)

// MaxMediaBytes matches wackypub's 10 MiB media payload ceiling (MaxMediaPayloadBytes).
// Checked in the browser before upload and enforced here before forwarding to AddMedia.
const MaxMediaBytes = 10 * 1024 * 1024

// multipartOverhead leaves room for multipart form boundaries and headers around a
// maximum-size file upload without letting an unbounded request body exhaust memory.
const multipartOverhead = 64 << 10

// mediaCallTimeout allows extra headroom beyond agentCallTimeout because AddMedia
// acquires the session lock and normalizes/resizes large images.
const mediaCallTimeout = 30 * time.Second

type mediaUploadResponse struct {
	Seq      int64  `json:"seq"`
	Role     string `json:"role"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
	RawSize  int64  `json:"rawSize"`
}

// handleAddMedia accepts a multipart/form-data image upload (field "file") up to
// MaxMediaBytes and forwards it to wackypub's AddMedia RPC.
func (s *Server) handleAddMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	r.Body = http.MaxBytesReader(w, r.Body, MaxMediaBytes+multipartOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "media file exceeds 10 MB limit", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request: expected multipart/form-data", http.StatusBadRequest)
		return
	}

	var (
		data     []byte
		mimeType string
		found    bool
	)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "media file exceeds 10 MB limit", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "reading upload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		found = true
		mimeType = strings.TrimSpace(part.Header.Get("Content-Type"))
		if mimeType == "application/octet-stream" {
			// Let wackypub sniff the image format from the payload header.
			mimeType = ""
		}
		data, err = io.ReadAll(io.LimitReader(part, MaxMediaBytes+1))
		_ = part.Close()
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "media file exceeds 10 MB limit", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "reading uploaded file: "+err.Error(), http.StatusBadRequest)
			return
		}
		break
	}

	if !found || len(data) == 0 {
		http.Error(w, "bad request: file is required", http.StatusBadRequest)
		return
	}
	if len(data) > MaxMediaBytes {
		http.Error(w, "media file exceeds 10 MB limit", http.StatusRequestEntityTooLarge)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), mediaCallTimeout)
	defer cancel()

	resp, err := s.agents.AddMedia(ctx, &agentv1.AddMediaRequest{
		AgentId:      id,
		MediaData:    data,
		MimeType:     mimeType,
		WorkspaceDir: s.wsDir,
	})
	if err != nil {
		msg := err.Error()
		low := strings.ToLower(msg)
		switch {
		case strings.Contains(low, "exceeds 10mb"):
			http.Error(w, "media file exceeds 10 MB limit", http.StatusRequestEntityTooLarge)
		case strings.Contains(low, "unsupported"), strings.Contains(low, "invalid image"), strings.Contains(low, "decode"):
			http.Error(w, "unsupported image: "+msg, http.StatusUnsupportedMediaType)
		default:
			http.Error(w, "attaching media: "+msg, http.StatusBadGateway)
		}
		return
	}

	out := mediaUploadResponse{
		MimeType: resp.GetMimeType(),
		RawSize:  resp.GetRawSize(),
	}
	if t := resp.GetTurn(); t != nil {
		out.Seq = t.GetSeq()
		out.Role = t.GetRole()
		out.Text = sessionview.Text(t)
	}
	if out.Role == "" {
		out.Role = "user"
	}
	if out.Text == "" {
		out.Text = "[attachment: " + out.MimeType + "]"
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}
