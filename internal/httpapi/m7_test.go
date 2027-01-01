package httpapi

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"

	"github.com/colinrgodsey/wackyweb/internal/auth"
	"github.com/colinrgodsey/wackyweb/internal/push"
	"github.com/colinrgodsey/wackyweb/internal/webassets"
)

func TestManifestAndServiceWorkerAndCSP(t *testing.T) {
	srv := httptest.NewServer(NewWithOptions(&fakeAgentClient{}, "/ws", Options{
		Token:   "secret",
		AppName: "my-agents",
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/manifest+json") {
		t.Fatalf("manifest Content-Type = %q", ct)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "manifest-src 'self'", "worker-src 'self'", "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP missing %q: %q", want, csp)
		}
	}
	var m webManifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if m.Name != "my-agents" || m.ShortName != "my-agents" || m.Display != "standalone" || len(m.Icons) != 3 {
		t.Fatalf("unexpected manifest: %+v", m)
	}

	swResp, err := http.Get(srv.URL + "/sw.js")
	if err != nil {
		t.Fatal(err)
	}
	defer swResp.Body.Close()
	if swResp.StatusCode != http.StatusOK {
		t.Fatalf("sw.js status = %d, want 200", swResp.StatusCode)
	}
	if swResp.Header.Get("Cache-Control") != "no-cache" || swResp.Header.Get("Service-Worker-Allowed") != "/" {
		t.Fatalf("unexpected sw.js headers: cc=%q swa=%q", swResp.Header.Get("Cache-Control"), swResp.Header.Get("Service-Worker-Allowed"))
	}
	swBytes, err := io.ReadAll(swResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	swBody := string(swBytes)
	if !strings.Contains(swBody, `!u.startsWith("//")`) {
		t.Fatalf("sw.js must reject protocol-relative URLs (//...)")
	}
	wantCache := `const CACHE_NAME = "wackyweb-shell-` + webassets.BuildHash() + `";`
	if !strings.Contains(swBody, wantCache) {
		t.Fatalf("sw.js missing build-tied cache name %q", wantCache)
	}

	for _, iconPath := range []string{"/icons/icon-192.png", "/icons/icon-512.png", "/icons/icon-512-maskable.png", "/icons/apple-touch-icon.png"} {
		ir, err := http.Get(srv.URL + iconPath)
		if err != nil {
			t.Fatal(err)
		}
		ir.Body.Close()
		if ir.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", iconPath, ir.StatusCode)
		}
	}
}

func TestTokenFileRotationRevokesActiveSessions(t *testing.T) {
	dir := t.TempDir()
	tokPath := filepath.Join(dir, "token")
	tok1 := strings.Repeat("a", auth.MinTokenLength)
	tok2 := strings.Repeat("b", auth.MinTokenLength+8)
	if err := os.WriteFile(tokPath, []byte(tok1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts, err := auth.NewFileTokenStore(tokPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewWithOptions(&fakeAgentClient{}, "/ws", Options{TokenStore: ts}))
	defer srv.Close()

	client := newTestClient(t, srv, tok1)
	r1, err := client.Get(srv.URL + "/api/agents")
	if err != nil {
		t.Fatal(err)
	}
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("before rotation /api/agents = %d, want 200", r1.StatusCode)
	}

	if err := os.WriteFile(tokPath, []byte(tok2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r2, err := client.Get(srv.URL + "/api/agents")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after rotation /api/agents = %d, want 401", r2.StatusCode)
	}
}

func TestPushRoutesAndEndToEndDelivery(t *testing.T) {
	dir := t.TempDir()
	vapid, err := push.LoadOrGenerateVAPID(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := push.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.AllowPrivateEndpoints = true
	sender := push.NewSenderWithOptions(vapid, store, "mailto:ops@example.test", push.SenderOptions{AllowPrivateEndpoints: true})

	var (
		mu      sync.Mutex
		gotBody []byte
	)
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = b
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()
	sender.Client = pushSrv.Client()

	srv := httptest.NewServer(NewWithOptions(&fakeAgentClient{}, "", Options{
		Token:      "secret",
		PushSender: sender,
	}))
	defer srv.Close()

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/push/config"},
		{http.MethodPost, "/api/push/subscribe"},
		{http.MethodDelete, "/api/push/subscribe"},
		{http.MethodPost, "/api/push/test"},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	client := newTestClient(t, srv, "secret")

	cfgResp, err := client.Get(srv.URL + "/api/push/config")
	if err != nil {
		t.Fatal(err)
	}
	var pcfg struct {
		Enabled        bool   `json:"enabled"`
		VAPIDPublicKey string `json:"vapidPublicKey"`
	}
	_ = json.NewDecoder(cfgResp.Body).Decode(&pcfg)
	cfgResp.Body.Close()
	if !pcfg.Enabled || pcfg.VAPIDPublicKey != vapid.PublicKey {
		t.Fatalf("unexpected /api/push/config: %+v", pcfg)
	}

	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	subBody, _ := json.Marshal(map[string]any{
		"endpoint": pushSrv.URL + "/sub1",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
		},
		"label": "Test Device",
	})
	subResp, err := client.Post(srv.URL+"/api/push/subscribe", "application/json", bytes.NewReader(subBody))
	if err != nil {
		t.Fatal(err)
	}
	subResp.Body.Close()
	if subResp.StatusCode != http.StatusNoContent {
		t.Fatalf("subscribe status = %d, want 204", subResp.StatusCode)
	}

	testResp, err := client.Post(srv.URL+"/api/push/test", "application/json", strings.NewReader(`{"agentId":"alpha"}`))
	if err != nil {
		t.Fatal(err)
	}
	var delRes push.DeliveryResult
	_ = json.NewDecoder(testResp.Body).Decode(&delRes)
	testResp.Body.Close()
	if testResp.StatusCode != http.StatusOK || delRes.Sent != 1 {
		t.Fatalf("push test status=%d res=%+v", testResp.StatusCode, delRes)
	}
	mu.Lock()
	plain, err := push.DecryptAES128GCM(gotBody, uaPriv, authSecret)
	mu.Unlock()
	if err != nil {
		t.Fatalf("decrypt test push: %v", err)
	}
	var notif push.Notification
	if err := json.Unmarshal(plain, &notif); err != nil {
		t.Fatalf("unmarshal notif: %v", err)
	}
	if notif.Title != "alpha" || notif.AgentID != "alpha" || notif.URL != "/?agent=alpha" {
		t.Fatalf("unexpected decrypted test notification: %+v", notif)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/push/subscribe", strings.NewReader(`{"endpoint":"`+pushSrv.URL+`/sub1"}`))
	delReq.Header.Set("Content-Type", "application/json")
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent || store.Count() != 0 {
		t.Fatalf("unsubscribe status=%d count=%d, want 204 and 0", delResp.StatusCode, store.Count())
	}
}

func TestPushSSRFRefusedViaHTTPAPI(t *testing.T) {
	dir := t.TempDir()
	vapid, err := push.LoadOrGenerateVAPID(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := push.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	var pushHits atomic.Int32
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pushHits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	_, port, err := net.SplitHostPort(pushSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	certPool := x509.NewCertPool()
	certPool.AddCert(pushSrv.Certificate())

	configureMappedTransport := func(s *push.Sender, allowPrivate bool) {
		tr := push.NewTransport(allowPrivate)
		tr.TLSClientConfig = &tls.Config{RootCAs: certPool, MinVersion: tls.VersionTLS12}
		dialer := push.NewDialer(allowPrivate)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "push.example.com:"+port {
				addr = pushSrv.Listener.Addr().String()
			}
			return dialer.DialContext(ctx, network, addr)
		}
		s.Client.Transport = tr
	}

	sender := push.NewSender(vapid, store, "mailto:ops@example.test")
	configureMappedTransport(sender, false)

	srv := httptest.NewServer(NewWithOptions(&fakeAgentClient{}, "", Options{
		Token:      "secret",
		PushSender: sender,
	}))
	defer srv.Close()

	client := newTestClient(t, srv, "secret")

	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)
	makeSubJSON := func(ep string) []byte {
		b, _ := json.Marshal(map[string]any{
			"endpoint": ep,
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
			},
			"label": "Test Device",
		})
		return b
	}

	// Subscribing directly to loopback or RFC 1918 endpoints must be rejected with 400.
	for _, badEP := range []string{pushSrv.URL + "/sub", "https://10.0.0.1/sub"} {
		resp, err := client.Post(srv.URL+"/api/push/subscribe", "application/json", bytes.NewReader(makeSubJSON(badEP)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /api/push/subscribe (%s) = %d, want 400", badEP, resp.StatusCode)
		}
	}

	// Subscribing a public-looking endpoint succeeds, but /api/push/test refuses delivery when
	// DNS/dial resolves to loopback and opt-out is OFF.
	pubEP := "https://push.example.com:" + port + "/sub"
	subResp, err := client.Post(srv.URL+"/api/push/subscribe", "application/json", bytes.NewReader(makeSubJSON(pubEP)))
	if err != nil {
		t.Fatal(err)
	}
	subResp.Body.Close()
	if subResp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /api/push/subscribe (%s) = %d, want 204", pubEP, subResp.StatusCode)
	}

	testResp, err := client.Post(srv.URL+"/api/push/test", "application/json", strings.NewReader(`{"endpoint":"`+pubEP+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var blockedRes push.DeliveryResult
	_ = json.NewDecoder(testResp.Body).Decode(&blockedRes)
	testResp.Body.Close()
	if testResp.StatusCode != http.StatusOK || blockedRes.Sent != 0 || len(blockedRes.Errors) != 1 {
		t.Fatalf("push test with opt-out OFF: status=%d res=%+v, want sent=0 errors=1", testResp.StatusCode, blockedRes)
	}
	if pushHits.Load() != 0 {
		t.Fatalf("pushSrv hits = %d with opt-out OFF, want 0", pushHits.Load())
	}

	// Enabling the opt-out allows the public-looking httptest endpoint to succeed.
	configureMappedTransport(sender, true)
	testResp2, err := client.Post(srv.URL+"/api/push/test", "application/json", strings.NewReader(`{"endpoint":"`+pubEP+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var allowedRes push.DeliveryResult
	_ = json.NewDecoder(testResp2.Body).Decode(&allowedRes)
	testResp2.Body.Close()
	if testResp2.StatusCode != http.StatusOK || allowedRes.Sent != 1 || len(allowedRes.Errors) != 0 {
		t.Fatalf("push test with opt-out ON: status=%d res=%+v, want sent=1 errors=0", testResp2.StatusCode, allowedRes)
	}
	if pushHits.Load() != 1 {
		t.Fatalf("pushSrv hits = %d with opt-out ON, want 1", pushHits.Load())
	}
}

func TestSSEHeartbeatDuringQuietStream(t *testing.T) {
	prev := sseHeartbeatInterval
	sseHeartbeatInterval = 25 * time.Millisecond
	t.Cleanup(func() { sseHeartbeatInterval = prev })

	fake := &fakeAgentClient{
		streamFn: func(ctx context.Context, _ *agentv1.AddAndGenerateTurnStreamRequest) (agentv1.AgentService_AddAndGenerateTurnStreamClient, error) {
			step := 0
			return &fakeTurnStream{
				ctx: ctx,
				recvFn: func() (*agentv1.AddAndGenerateTurnStreamResponse, error) {
					step++
					if step == 1 {
						select {
						case <-time.After(80 * time.Millisecond):
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						return &agentv1.AddAndGenerateTurnStreamResponse{Text: "after pause"}, nil
					}
					return nil, io.EOF
				},
			}, nil
		},
	}

	srv := httptest.NewServer(New(fake, "/ws", "secret"))
	defer srv.Close()
	client := newTestClient(t, srv, "secret")

	resp, err := client.Post(srv.URL+"/api/agents/alpha/turns", "application/json", strings.NewReader(`{"message":"slow"}`))
	if err != nil {
		t.Fatal(err)
	}
	var ack struct {
		JobID string `json:"job_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ack); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	resp, err = client.Get(srv.URL + "/api/agents/alpha/turns/" + ack.JobID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	body := string(raw)
	if !strings.Contains(body, ": keepalive\n\n") {
		t.Fatalf("expected SSE keepalive heartbeat in stream, got:\n%s", body)
	}
	if !strings.Contains(body, `"after pause"`) || !strings.Contains(body, `"done"`) {
		t.Fatalf("expected text and done events after heartbeat, got:\n%s", body)
	}
}
