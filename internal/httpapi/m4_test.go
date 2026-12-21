package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
)

func TestM4RoutesRequireAuthAndStayReadOnly(t *testing.T) {
	srv := httptest.NewServer(New(&fakeAgentClient{}, "/ws", "test-secret"))
	defer srv.Close()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{"GET", "/api/agents/alpha/scratchpads"},
		{"GET", "/api/agents/alpha/scratchpads/abcd"},
		{"GET", "/api/agents/alpha/scratchpads/abcd/search?q=hi"},
		{"POST", "/api/agents/alpha/media"},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s unauth status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Scratchpad surface is strictly read-only: write/delete methods are not registered.
	client := newTestClient(t, srv, "test-secret")
	for _, tc := range []struct {
		method string
		path   string
	}{
		{"POST", "/api/agents/alpha/scratchpads"},
		{"DELETE", "/api/agents/alpha/scratchpads/abcd"},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s status = %d, want 405/404", tc.method, tc.path, resp.StatusCode)
		}
	}
}

func TestScratchpadListGetAndSearch(t *testing.T) {
	var gotSkip, gotNum *int32
	var gotSearchReq *agentv1.SearchScratchpadRequest

	fake := &fakeAgentClient{
		listScratchpadsFn: func(ctx context.Context, req *agentv1.ListScratchpadsRequest) (*agentv1.ListScratchpadsResponse, error) {
			if req.GetAgentId() != "alpha" || req.GetWorkspaceDir() != "/ws" {
				return nil, errors.New("unexpected list request")
			}
			return &agentv1.ListScratchpadsResponse{
				Entries: []*agentv1.ScratchpadEntry{
					{EntryId: "note1", Size: 42, Lines: 3, CreatedBy: "tool"},
					{EntryId: "bin1", Size: 128, IsBinary: true, MimeType: "image/png"},
				},
				TotalEntries: 2,
				MaxCapacity:  100,
			}, nil
		},
		getScratchpadFn: func(ctx context.Context, req *agentv1.GetScratchpadRequest) (*agentv1.GetScratchpadResponse, error) {
			if req.GetEntryId() == "missing" {
				return nil, errors.New("scratchpad entry not found")
			}
			if req.GetEntryId() == "bin1" {
				return nil, errors.New("cannot read binary entry as text")
			}
			gotSkip = req.SkipLines
			gotNum = req.NumLines
			return &agentv1.GetScratchpadResponse{Text: "line two\nline three"}, nil
		},
		searchScratchpadFn: func(ctx context.Context, req *agentv1.SearchScratchpadRequest) (*agentv1.SearchScratchpadResponse, error) {
			gotSearchReq = req
			return &agentv1.SearchScratchpadResponse{
				EntryId:      req.GetEntryId(),
				Query:        req.GetQuery(),
				TotalMatches: 1,
				MaxResults:   5,
				Matches: []*agentv1.ScratchpadMatch{
					{Line: 2, SkipLines: 1, Text: "line two"},
				},
			}, nil
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	// List
	resp, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("list status=%d cc=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	var list scratchpadListResponse
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if list.TotalEntries != 2 || list.MaxCapacity != 100 || len(list.Entries) != 2 || !list.Entries[1].IsBinary {
		t.Fatalf("unexpected list: %+v", list)
	}

	// Get with pagination
	resp2, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/note1?skip_lines=1&num_lines=2")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("get status=%d, want 200", resp2.StatusCode)
	}
	var content scratchpadContentResponse
	if err := json.NewDecoder(resp2.Body).Decode(&content); err != nil {
		t.Fatal(err)
	}
	if content.Text != "line two\nline three" || gotSkip == nil || *gotSkip != 1 || gotNum == nil || *gotNum != 2 {
		t.Fatalf("unexpected get: content=%+v skip=%v num=%v", content, gotSkip, gotNum)
	}

	// Error mappings: bad pagination -> 400, not found -> 404, binary -> 415.
	for _, tc := range []struct {
		url  string
		want int
	}{
		{"/api/agents/alpha/scratchpads/note1?skip_lines=-1", http.StatusBadRequest},
		{"/api/agents/alpha/scratchpads/note1?num_lines=nope", http.StatusBadRequest},
		{"/api/agents/alpha/scratchpads/missing", http.StatusNotFound},
		{"/api/agents/alpha/scratchpads/bin1", http.StatusUnsupportedMediaType},
		{"/api/agents/alpha/scratchpads/note1/search", http.StatusBadRequest},
		{"/api/agents/alpha/scratchpads/note1/search?q=x&case_sensitive=maybe", http.StatusBadRequest},
		{"/api/agents/alpha/scratchpads/note1/search?q=x&max_results=-5", http.StatusBadRequest},
	} {
		r, err := client.Get(srv.URL + tc.url)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != tc.want {
			t.Fatalf("GET %s status = %d, want %d", tc.url, r.StatusCode, tc.want)
		}
	}

	// Search
	resp3, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/note1/search?q=two&case_sensitive=false&regex=true&max_results=5")
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("search status = %d, want 200", resp3.StatusCode)
	}
	var sr scratchpadSearchResponse
	if err := json.NewDecoder(resp3.Body).Decode(&sr); err != nil {
		t.Fatal(err)
	}
	if sr.TotalMatches != 1 || len(sr.Matches) != 1 || sr.Matches[0].Line != 2 {
		t.Fatalf("unexpected search response: %+v", sr)
	}
	if gotSearchReq == nil || gotSearchReq.CaseSensitive == nil || *gotSearchReq.CaseSensitive != false || !gotSearchReq.GetUseRegex() || gotSearchReq.GetMaxResults() != 5 {
		t.Fatalf("unexpected SearchScratchpadRequest: %+v", gotSearchReq)
	}
}

func makeMultipartUpload(t *testing.T, fieldName, filename, contentType string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="`+fieldName+`"; filename="`+filename+`"`)
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func TestAddMediaUploadAndSizeCap(t *testing.T) {
	called := false
	var gotBytes []byte
	var gotMime string
	fake := &fakeAgentClient{
		addMediaFn: func(ctx context.Context, req *agentv1.AddMediaRequest) (*agentv1.AddMediaResponse, error) {
			called = true
			gotBytes = append([]byte(nil), req.GetMediaData()...)
			gotMime = req.GetMimeType()
			return &agentv1.AddMediaResponse{
				Turn: &agentv1.SessionTurn{
					Seq:         7,
					Role:        "user",
					ContentJson: `{"parts":[{"inlineData":{"mimeType":"image/jpeg"}}]}`,
				},
				MimeType: "image/jpeg",
				RawSize:  int64(len(req.GetMediaData())),
			}, nil
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	// Oversized upload (> 10 MiB) must be rejected with 413 before reaching AddMedia.
	oversized := make([]byte, MaxMediaBytes+1)
	bodyOver, ctOver := makeMultipartUpload(t, "file", "huge.png", "image/png", oversized)
	respOver, err := client.Post(srv.URL+"/api/agents/alpha/media", ctOver, bodyOver)
	if err != nil {
		t.Fatal(err)
	}
	respOver.Body.Close()
	if respOver.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", respOver.StatusCode)
	}
	if called {
		t.Fatal("AddMedia was called for oversized upload")
	}

	// Empty file -> 400.
	bodyEmpty, ctEmpty := makeMultipartUpload(t, "file", "empty.png", "image/png", nil)
	respEmpty, err := client.Post(srv.URL+"/api/agents/alpha/media", ctEmpty, bodyEmpty)
	if err != nil {
		t.Fatal(err)
	}
	respEmpty.Body.Close()
	if respEmpty.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty file status = %d, want 400", respEmpty.StatusCode)
	}

	// Non-multipart -> 400.
	respBad, err := client.Post(srv.URL+"/api/agents/alpha/media", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-multipart status = %d, want 400", respBad.StatusCode)
	}

	// Valid upload -> 201 Created.
	payload := []byte("fake-png-payload")
	bodyOK, ctOK := makeMultipartUpload(t, "file", "pic.png", "image/png", payload)
	respOK, err := client.Post(srv.URL+"/api/agents/alpha/media", ctOK, bodyOK)
	if err != nil {
		t.Fatal(err)
	}
	defer respOK.Body.Close()
	if respOK.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(respOK.Body)
		t.Fatalf("valid upload status = %d (%s), want 201", respOK.StatusCode, b)
	}
	var out mediaUploadResponse
	if err := json.NewDecoder(respOK.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !called || !bytes.Equal(gotBytes, payload) || gotMime != "image/png" {
		t.Fatalf("AddMedia got bytes=%q mime=%q", gotBytes, gotMime)
	}
	if out.Seq != 7 || out.Role != "user" || out.Text != "[attachment: image/jpeg]" || out.MimeType != "image/jpeg" {
		t.Fatalf("unexpected upload response: %+v", out)
	}
}
