package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// Notification is the JSON payload encrypted and delivered to the service worker.
type Notification struct {
	Title   string `json:"title"`
	Body    string `json:"body"`
	AgentID string `json:"agentId,omitempty"`
	Tag     string `json:"tag,omitempty"`
	URL     string `json:"url,omitempty"`
}

// DeliveryResult summarizes a push dispatch batch.
type DeliveryResult struct {
	Sent   int      `json:"sent"`
	Pruned int      `json:"pruned"`
	Errors []string `json:"errors,omitempty"`
}

// Sender encrypts and posts Web Push messages to subscribed endpoints, pruning stale
// endpoints when the push service returns 404 or 410.
type Sender struct {
	VAPID   *VAPIDKeys
	Store   *Store
	Subject string
	Client  *http.Client
	Now     func() time.Time
}

// SenderOptions configures optional Web Push sender behavior.
type SenderOptions struct {
	// AllowPrivateEndpoints disables the dial-time private/loopback IP guard.
	// Intended for local testing only; must remain false in production.
	AllowPrivateEndpoints bool
}

// NewSender builds a push Sender with a bounded, non-redirecting, proxy-ignoring HTTP
// client that refuses private/loopback/internal addresses at dial time.
func NewSender(vapid *VAPIDKeys, store *Store, subject string) *Sender {
	return NewSenderWithOptions(vapid, store, subject, SenderOptions{})
}

// NewSenderWithOptions builds a push Sender with explicit options.
func NewSenderWithOptions(vapid *VAPIDKeys, store *Store, subject string, opts SenderOptions) *Sender {
	return &Sender{
		VAPID:   vapid,
		Store:   store,
		Subject: subject,
		Client:  NewHTTPClient(opts.AllowPrivateEndpoints),
		Now:     time.Now,
	}
}

// PublicKey returns the base64url-encoded uncompressed VAPID P-256 public key.
func (s *Sender) PublicKey() string {
	if s == nil || s.VAPID == nil {
		return ""
	}
	return s.VAPID.PublicKey
}

// SendToAll delivers notif to every stored subscription except any endpoint in exclude.
func (s *Sender) SendToAll(ctx context.Context, notif Notification, exclude map[string]struct{}) DeliveryResult {
	if s == nil || s.Store == nil || s.VAPID == nil {
		return DeliveryResult{}
	}
	subs := s.Store.List()
	var targets []Subscription
	for _, sub := range subs {
		if _, skip := exclude[sub.Endpoint]; skip {
			continue
		}
		targets = append(targets, sub)
	}
	return s.deliverBatch(ctx, notif, targets)
}

// SendToEndpoint delivers notif to a single stored subscription matching endpoint.
func (s *Sender) SendToEndpoint(ctx context.Context, notif Notification, endpoint string) (DeliveryResult, error) {
	if s == nil || s.Store == nil || s.VAPID == nil {
		return DeliveryResult{}, errors.New("push notifications are not configured")
	}
	for _, sub := range s.Store.List() {
		if sub.Endpoint == endpoint {
			return s.deliverBatch(ctx, notif, []Subscription{sub}), nil
		}
	}
	return DeliveryResult{}, errors.New("subscription not found")
}

func (s *Sender) deliverBatch(ctx context.Context, notif Notification, targets []Subscription) DeliveryResult {
	var res DeliveryResult
	if len(targets) == 0 {
		return res
	}
	payload, err := json.Marshal(notif)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res
	}
	nowFn := s.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var toPrune []string
	for _, sub := range targets {
		status, err := s.sendOne(ctx, sub, payload, nowFn())
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}
		if status == http.StatusNotFound || status == http.StatusGone {
			toPrune = append(toPrune, sub.Endpoint)
			continue
		}
		if status >= 200 && status < 300 {
			res.Sent++
			continue
		}
		res.Errors = append(res.Errors, fmt.Sprintf("push service returned HTTP %d", status))
	}

	if len(toPrune) > 0 {
		pruned, err := s.Store.Prune(toPrune)
		if err != nil {
			fmt.Fprintf(os.Stderr, "wacky-web: push prune error: %v\n", err)
		}
		res.Pruned = pruned
	}
	return res
}

func (s *Sender) sendOne(ctx context.Context, sub Subscription, payload []byte, now time.Time) (int, error) {
	uaPub, err := DecodeBase64URL(sub.Keys.P256DH)
	if err != nil {
		return 0, fmt.Errorf("decode p256dh: %w", err)
	}
	authSecret, err := DecodeBase64URL(sub.Keys.Auth)
	if err != nil {
		return 0, fmt.Errorf("decode auth: %w", err)
	}
	body, err := EncryptAES128GCM(payload, uaPub, authSecret)
	if err != nil {
		return 0, fmt.Errorf("encrypt push payload: %w", err)
	}
	authHdr, err := s.VAPID.AuthorizationHeader(sub.Endpoint, s.Subject, now)
	if err != nil {
		return 0, fmt.Errorf("sign VAPID header: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build push request: %w", err)
	}
	req.Header.Set("Authorization", authHdr)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", "60")
	req.Header.Set("Urgency", "normal")

	client := s.Client
	if client == nil {
		client = NewHTTPClient(false)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("push request failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}
