package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// TestEncryptAES128GCM_RFC8291AppendixA validates our RFC 8291 implementation byte-for-byte
// against the official test vector in RFC 8291 Appendix A.
func TestEncryptAES128GCM_RFC8291AppendixA(t *testing.T) {
	dec := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatalf("decode %q: %v", s, err)
		}
		return b
	}

	uaPub := dec("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	asPrivBytes := dec("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	authSecret := dec("BTBZMqHH6r4Tts7J_aSIgg")
	salt := dec("DGv6ra1nlYgDCS1FRnbzlw")
	plaintext := []byte("When I grow up, I want to be a watermelon")

	wantBody := dec(
		"DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
			"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
			"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN",
	)

	asPriv, err := ecdh.P256().NewPrivateKey(asPrivBytes)
	if err != nil {
		t.Fatalf("parse asPriv: %v", err)
	}
	gotBody, err := encryptAES128GCMWith(plaintext, uaPub, authSecret, salt, asPriv, 4096)
	if err != nil {
		t.Fatalf("encryptAES128GCMWith: %v", err)
	}
	if !bytes.Equal(gotBody, wantBody) {
		t.Fatalf("RFC 8291 Appendix A mismatch:\ngot:  %s\nwant: %s",
			base64.RawURLEncoding.EncodeToString(gotBody),
			base64.RawURLEncoding.EncodeToString(wantBody))
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	plaintext := []byte(`{"title":"alpha","body":"All tests passed."}`)
	body, err := EncryptAES128GCM(plaintext, uaPriv.PublicKey().Bytes(), authSecret)
	if err != nil {
		t.Fatalf("EncryptAES128GCM: %v", err)
	}
	got, err := DecryptAES128GCM(body, uaPriv, authSecret)
	if err != nil {
		t.Fatalf("DecryptAES128GCM: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("round-trip = %q, want %q", got, plaintext)
	}
}

func TestVAPIDGenerateLoadAndVerifyJWT(t *testing.T) {
	dir := t.TempDir()
	keys, err := LoadOrGenerateVAPID(dir)
	if err != nil {
		t.Fatalf("LoadOrGenerateVAPID(create): %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, vapidFilename))
	if err != nil {
		t.Fatalf("stat vapid.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("vapid.json perm = %04o, want 0600", fi.Mode().Perm())
	}

	reloaded, err := LoadOrGenerateVAPID(dir)
	if err != nil {
		t.Fatalf("LoadOrGenerateVAPID(reload): %v", err)
	}
	if reloaded.PublicKey != keys.PublicKey || reloaded.PrivateKey != keys.PrivateKey {
		t.Fatalf("reloaded keys differ from generated keys")
	}

	hdr, err := reloaded.AuthorizationHeader("https://push.example.test/v1/abc", "mailto:ops@example.test", time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("AuthorizationHeader: %v", err)
	}
	if !strings.HasPrefix(hdr, "vapid t=") || !strings.Contains(hdr, ", k="+reloaded.PublicKey) {
		t.Fatalf("unexpected Authorization header: %q", hdr)
	}
	jwtPart := strings.TrimPrefix(strings.Split(hdr, ", k=")[0], "vapid t=")
	segs := strings.Split(jwtPart, ".")
	if len(segs) != 3 {
		t.Fatalf("JWT has %d segments, want 3", len(segs))
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(segs[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("unexpected JWT signature len=%d err=%v", len(sigBytes), err)
	}
	pubBytes, _ := base64.RawURLEncoding.DecodeString(reloaded.PublicKey)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubBytes)
	if err != nil {
		t.Fatalf("ParseUncompressedPublicKey: %v", err)
	}
	digest := sha256.Sum256([]byte(segs[0] + "." + segs[1]))
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("VAPID JWT signature failed ECDSA verification")
	}

	// Refuse overly broad permissions on vapid.json.
	if err := os.Chmod(filepath.Join(dir, vapidFilename), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrGenerateVAPID(dir); err == nil {
		t.Fatal("expected error for mode 0644 vapid.json")
	}
}

func makeTestSub(t *testing.T, endpoint, label string) (Subscription, *ecdh.PrivateKey, []byte) {
	t.Helper()
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	sub := Subscription{
		Endpoint: endpoint,
		Keys: Keys{
			P256DH: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
		Label: label,
	}
	return sub, uaPriv, authSecret
}

func TestSenderDeliveryAndPruneOn404And410(t *testing.T) {
	dir := t.TempDir()
	vapid, err := LoadOrGenerateVAPID(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.allowHTTPURL = true

	var (
		mu      sync.Mutex
		gotBody []byte
		gotEnc  string
		gotAuth string
		gotTTL  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotBody = b
			gotEnc = r.Header.Get("Content-Encoding")
			gotAuth = r.Header.Get("Authorization")
			gotTTL = r.Header.Get("TTL")
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	okSub, okPriv, okAuth := makeTestSub(t, srv.URL+"/ok", "phone")
	goneSub, _, _ := makeTestSub(t, srv.URL+"/gone", "old-laptop")
	missSub, _, _ := makeTestSub(t, srv.URL+"/missing", "old-tablet")

	for _, s := range []Subscription{okSub, goneSub, missSub} {
		if err := store.Upsert(s); err != nil {
			t.Fatalf("Upsert(%s): %v", s.Label, err)
		}
	}

	sender := NewSender(vapid, store, "mailto:ops@example.test")
	wantNotif := Notification{
		Title:   "alpha",
		Body:    "Build completed cleanly.",
		AgentID: "alpha",
		Tag:     "agent-alpha",
		URL:     "/?agent=alpha",
	}
	res := sender.SendToAll(context.Background(), wantNotif, nil)
	if res.Sent != 1 || res.Pruned != 2 || len(res.Errors) != 0 {
		t.Fatalf("SendToAll result = %+v, want sent=1 pruned=2 errors=0", res)
	}
	if store.Count() != 1 || store.List()[0].Endpoint != okSub.Endpoint {
		t.Fatalf("remaining subs = %+v, want only /ok", store.List())
	}

	mu.Lock()
	defer mu.Unlock()
	if gotEnc != "aes128gcm" || !strings.HasPrefix(gotAuth, "vapid t=") || gotTTL != "60" {
		t.Fatalf("unexpected push headers: enc=%q auth=%q ttl=%q", gotEnc, gotAuth, gotTTL)
	}
	plain, err := DecryptAES128GCM(gotBody, okPriv, okAuth)
	if err != nil {
		t.Fatalf("DecryptAES128GCM: %v", err)
	}
	var gotNotif Notification
	if err := json.Unmarshal(plain, &gotNotif); err != nil {
		t.Fatalf("unmarshal decrypted notification: %v", err)
	}
	if gotNotif != wantNotif {
		t.Fatalf("decrypted notification = %+v, want %+v", gotNotif, wantNotif)
	}
}

type fakeSubscribeStream struct {
	ctx context.Context
	ch  chan *agentv1.SubscribeSessionResponse
}

func (s *fakeSubscribeStream) Recv() (*agentv1.SubscribeSessionResponse, error) {
	select {
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case resp, ok := <-s.ch:
		if !ok {
			return nil, io.EOF
		}
		return resp, nil
	}
}
func (s *fakeSubscribeStream) Header() (metadata.MD, error) { return nil, nil }
func (s *fakeSubscribeStream) Trailer() metadata.MD         { return nil }
func (s *fakeSubscribeStream) CloseSend() error             { return nil }
func (s *fakeSubscribeStream) Context() context.Context     { return s.ctx }
func (s *fakeSubscribeStream) SendMsg(any) error            { return nil }
func (s *fakeSubscribeStream) RecvMsg(any) error            { return nil }

type fakeWatchClient struct {
	agentv1.AgentServiceClient
	ids    []string
	stream *fakeSubscribeStream
}

func (f *fakeWatchClient) ListAgents(_ context.Context, _ *agentv1.ListAgentsRequest, _ ...grpc.CallOption) (*agentv1.ListAgentsResponse, error) {
	return &agentv1.ListAgentsResponse{AgentIds: f.ids}, nil
}

func (f *fakeWatchClient) SubscribeSession(ctx context.Context, _ *agentv1.SubscribeSessionRequest, _ ...grpc.CallOption) (agentv1.AgentService_SubscribeSessionClient, error) {
	f.stream.ctx = ctx
	return f.stream, nil
}

func TestWatcherNotifiesExternalAndSuppressesOriginatingDevice(t *testing.T) {
	dir := t.TempDir()
	vapid, err := LoadOrGenerateVAPID(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.allowHTTPURL = true

	var (
		mu         sync.Mutex
		deliveries = make(map[string][]Notification)
		delivered  = make(chan string, 10)
	)
	var privA, privB *ecdh.PrivateKey
	var authA, authB []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var priv *ecdh.PrivateKey
		var authS []byte
		if r.URL.Path == "/devA" {
			priv, authS = privA, authA
		} else {
			priv, authS = privB, authB
		}
		plain, err := DecryptAES128GCM(b, priv, authS)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var n Notification
		_ = json.Unmarshal(plain, &n)
		mu.Lock()
		deliveries[r.URL.Path] = append(deliveries[r.URL.Path], n)
		mu.Unlock()
		delivered <- r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	var subA, subB Subscription
	subA, privA, authA = makeTestSub(t, srv.URL+"/devA", "phoneA")
	subB, privB, authB = makeTestSub(t, srv.URL+"/devB", "phoneB")
	_ = store.Upsert(subA)
	_ = store.Upsert(subB)

	sender := NewSender(vapid, store, "mailto:ops@example.test")
	streamCh := make(chan *agentv1.SubscribeSessionResponse, 8)
	fake := &fakeWatchClient{ids: []string{"alpha"}, stream: &fakeSubscribeStream{ch: streamCh}}

	watcher := NewWatcher(fake, "/ws", sender)
	watcher.refreshInterval = time.Hour
	watcher.reconnectDelay = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		watcher.Wait()
	}()
	watcher.Start(ctx)

	// 1. Intermediate tool-call turn must NOT notify.
	streamCh <- &agentv1.SubscribeSessionResponse{
		Event: &agentv1.SessionEvent{
			Seq: 1,
			Event: &agentv1.SessionEvent_Turn{
				Turn: &agentv1.SessionTurn{
					Role:        "model",
					ContentJson: `{"parts":[{"functionCall":{"id":"c1","name":"run_tests"}}]}`,
				},
			},
		},
	}

	// 2. Local turn from devA: devA must be suppressed, devB MUST be notified.
	tok := watcher.BeginLocalTurn("alpha", subA.Endpoint)
	streamCh <- &agentv1.SubscribeSessionResponse{
		Event: &agentv1.SessionEvent{
			Seq: 2,
			Event: &agentv1.SessionEvent_Turn{
				Turn: &agentv1.SessionTurn{
					Role:        "model",
					ContentJson: `{"parts":[{"text":"Reply to local prompt.\nSecond line."}]}`,
				},
			},
		},
	}
	watcher.EndLocalTurn(tok)

	select {
	case who := <-delivered:
		if who != "/devB" {
			t.Fatalf("expected /devB delivery, got %s", who)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /devB notification")
	}

	// 3. External turn (job wake / A2A): BOTH devA and devB must be notified.
	longLine := strings.Repeat("a", 150)
	streamCh <- &agentv1.SubscribeSessionResponse{
		Event: &agentv1.SessionEvent{
			Seq: 3,
			Event: &agentv1.SessionEvent_Turn{
				Turn: &agentv1.SessionTurn{
					Role:        "model",
					ContentJson: `{"parts":[{"text":"` + longLine + `\nDetails below."}]}`,
				},
			},
		},
	}

	gotBoth := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case who := <-delivered:
			gotBoth[who] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for external notification %d", i+1)
		}
	}
	if !gotBoth["/devA"] || !gotBoth["/devB"] {
		t.Fatalf("expected both /devA and /devB notified, got %v", gotBoth)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(deliveries["/devA"]) != 1 {
		t.Fatalf("/devA got %d notifications, want 1 (local turn suppressed)", len(deliveries["/devA"]))
	}
	if len(deliveries["/devB"]) != 2 {
		t.Fatalf("/devB got %d notifications, want 2", len(deliveries["/devB"]))
	}
	n := deliveries["/devA"][0]
	if n.Title != "alpha" || n.Tag != "agent-alpha" || n.URL != "/?agent=alpha" || !strings.HasSuffix(n.Body, "…") || len([]rune(n.Body)) != maxBodyRunes {
		t.Fatalf("unexpected trimmed notification: %+v (runes=%d)", n, len([]rune(n.Body)))
	}
}
