package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGetScratchpadRaw_AuthAndValidation(t *testing.T) {
	var calls atomic.Int32
	fake := &fakeAgentClient{
		getScratchpadDataFn: func(_ context.Context, _ *agentv1.GetScratchpadDataRequest) (*agentv1.GetScratchpadDataResponse, error) {
			calls.Add(1)
			return &agentv1.GetScratchpadDataResponse{
				Data:     []byte("%PDF-1.4\n"),
				MimeType: "application/pdf",
				Size:     9,
			}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()

	// Unauthenticated request must return 401 and never reach the backend.
	unauthResp, err := http.Get(srv.URL + "/api/agents/alpha/scratchpads/doc1/raw")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}
	if calls.Load() != 0 {
		t.Fatalf("unauth request called GetScratchpadData %d times, want 0", calls.Load())
	}

	// Authenticated invalid IDs must return 400 and never reach the backend.
	client := newTestClient(t, srv, "test-secret")
	for _, path := range []string{
		"/api/agents/alpha/scratchpads/bad..id/raw",
		"/api/agents/alpha/scratchpads/-leadingdash/raw",
		"/api/agents/bad..agent/scratchpads/doc1/raw",
	} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400", path, resp.StatusCode)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid-id requests called GetScratchpadData %d times, want 0", calls.Load())
	}
}

func TestGetScratchpadRaw_HeadersInlineAllowlistAndSecurity(t *testing.T) {
	pngBytes := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
	}
	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	webpBytes := []byte("RIFF\x1a\x00\x00\x00WEBPVP8 \x0e\x00\x00\x000\x01\x00\x9d\x01*\x01\x00\x01\x00")
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	pdfBytes := []byte("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n1 0 obj\n<<>>\nendobj\n")
	htmlBytes := []byte("<!doctype html><script>alert(1)</script>")
	binBytes := []byte{0x00, 0x01, 0x02, 0x03, 0xff}

	entries := map[string]struct {
		data []byte
		mime string
	}{
		"imgpng":  {data: pngBytes, mime: "image/png"},
		"imgjpg":  {data: jpegBytes, mime: "image/jpeg; charset=binary"},
		"imggif":  {data: gifBytes, mime: "image/gif"},
		"imgwebp": {data: webpBytes, mime: "image/webp"},
		"vecsvg":  {data: svgBytes, mime: "image/svg+xml"},
		"spoof":   {data: svgBytes, mime: "image/png"},
		"docpdf":  {data: pdfBytes, mime: "application/pdf"},
		"dochtml": {data: htmlBytes, mime: "text/html; charset=utf-8"},
		"rawbin":  {data: binBytes, mime: "application/octet-stream"},
	}

	fake := &fakeAgentClient{
		getScratchpadDataFn: func(_ context.Context, req *agentv1.GetScratchpadDataRequest) (*agentv1.GetScratchpadDataResponse, error) {
			if req.GetAgentId() != "alpha" || req.GetWorkspaceDir() != "/ws" {
				t.Errorf("unexpected request: %+v", req)
			}
			e, ok := entries[req.GetEntryId()]
			if !ok {
				return nil, status.Error(codes.NotFound, "not found")
			}
			return &agentv1.GetScratchpadDataResponse{
				Data:     e.data,
				MimeType: e.mime,
				Size:     int64(len(e.data)),
			}, nil
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	tests := []struct {
		name            string
		path            string
		wantContentType string
		wantDisposition string
		wantBody        []byte
	}{
		{
			name:            "inline png",
			path:            "/api/agents/alpha/scratchpads/imgpng/raw",
			wantContentType: "image/png",
			wantDisposition: "",
			wantBody:        pngBytes,
		},
		{
			name:            "forced download png",
			path:            "/api/agents/alpha/scratchpads/imgpng/raw?download=1",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename=imgpng.png`,
			wantBody:        pngBytes,
		},
		{
			name:            "inline jpeg strips params",
			path:            "/api/agents/alpha/scratchpads/imgjpg/raw",
			wantContentType: "image/jpeg",
			wantDisposition: "",
			wantBody:        jpegBytes,
		},
		{
			name:            "inline gif",
			path:            "/api/agents/alpha/scratchpads/imggif/raw",
			wantContentType: "image/gif",
			wantDisposition: "",
			wantBody:        gifBytes,
		},
		{
			name:            "inline webp",
			path:            "/api/agents/alpha/scratchpads/imgwebp/raw",
			wantContentType: "image/webp",
			wantDisposition: "",
			wantBody:        webpBytes,
		},
		{
			name:            "svg never inline",
			path:            "/api/agents/alpha/scratchpads/vecsvg/raw",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename=vecsvg.svg`,
			wantBody:        svgBytes,
		},
		{
			name:            "mislabeled svg claiming png refused inline",
			path:            "/api/agents/alpha/scratchpads/spoof/raw",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename=spoof.png`,
			wantBody:        svgBytes,
		},
		{
			name:            "pdf served as attachment",
			path:            "/api/agents/alpha/scratchpads/docpdf/raw",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename=docpdf.pdf`,
			wantBody:        pdfBytes,
		},
		{
			name:            "html forced to octet-stream attachment",
			path:            "/api/agents/alpha/scratchpads/dochtml/raw",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename=dochtml.bin`,
			wantBody:        htmlBytes,
		},
		{
			name:            "generic binary attachment",
			path:            "/api/agents/alpha/scratchpads/rawbin/raw",
			wantContentType: "application/octet-stream",
			wantDisposition: `attachment; filename=rawbin.bin`,
			wantBody:        binBytes,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := client.Get(srv.URL + tc.path)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.path, err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := resp.Header.Get("Cache-Control"); got != "private, max-age=300" {
				t.Errorf("Cache-Control = %q, want private, max-age=300", got)
			}
			if got := resp.Header.Get("Content-Type"); got != tc.wantContentType {
				t.Errorf("Content-Type = %q, want %q", got, tc.wantContentType)
			}
			if got := resp.Header.Get("Content-Disposition"); got != tc.wantDisposition {
				t.Errorf("Content-Disposition = %q, want %q", got, tc.wantDisposition)
			}
			if csp := resp.Header.Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
				t.Errorf("Content-Security-Policy = %q, want %q", csp, "default-src 'none'; sandbox")
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body, tc.wantBody) {
				t.Errorf("body mismatch: got %d bytes, want %d bytes", len(body), len(tc.wantBody))
			}
		})
	}
}

func TestGetScratchpadRaw_ErrorMapping(t *testing.T) {
	errs := map[string]error{
		"missing":  status.Error(codes.NotFound, "entry missing"),
		"toolarge": status.Error(codes.ResourceExhausted, "over 25 MiB cap"),
		"unimpl":   status.Error(codes.Unimplemented, "unknown method GetScratchpadData"),
		"badarg":   status.Error(codes.InvalidArgument, "bad arg"),
		"boom":     errors.New("transport failed"),
	}
	fake := &fakeAgentClient{
		getScratchpadDataFn: func(_ context.Context, req *agentv1.GetScratchpadDataRequest) (*agentv1.GetScratchpadDataResponse, error) {
			return nil, errs[req.GetEntryId()]
		},
	}
	srv := httptest.NewServer(New(fake, "/ws", "test-secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "test-secret")

	cases := []struct {
		id         string
		wantStatus int
	}{
		{"missing", http.StatusNotFound},
		{"toolarge", http.StatusRequestEntityTooLarge},
		{"unimpl", http.StatusNotImplemented},
		{"badarg", http.StatusBadRequest},
		{"boom", http.StatusBadGateway},
	}
	for _, tc := range cases {
		resp, err := client.Get(srv.URL + "/api/agents/alpha/scratchpads/" + tc.id + "/raw")
		if err != nil {
			t.Fatalf("GET %s: %v", tc.id, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.wantStatus {
			t.Errorf("%s: status = %d, want %d", tc.id, resp.StatusCode, tc.wantStatus)
		}
	}
}
