package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/colinrgodsey/wackyweb/internal/config"
	"github.com/colinrgodsey/wackyweb/internal/push"
)

const maxPushBody = 16 << 10

func (s *Server) handlePushConfig(w http.ResponseWriter, _ *http.Request) {
	resp := struct {
		Enabled         bool   `json:"enabled"`
		VAPIDPublicKey  string `json:"vapidPublicKey,omitempty"`
		SubscribedCount int    `json:"subscribedCount"`
	}{}
	if s.pushSender != nil && s.pushSender.PublicKey() != "" && s.pushSender.Subject != "" {
		resp.Enabled = true
		resp.VAPIDPublicKey = s.pushSender.PublicKey()
		if s.pushSender.Store != nil {
			resp.SubscribedCount = s.pushSender.Store.Count()
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.pushSender == nil || s.pushSender.Store == nil {
		http.Error(w, "push notifications are not enabled", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256DH string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxPushBody)).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	sub := push.Subscription{
		Endpoint: body.Endpoint,
		Keys: push.Keys{
			P256DH: body.Keys.P256DH,
			Auth:   body.Keys.Auth,
		},
		Label: body.Label,
	}
	if err := s.pushSender.Store.Upsert(sub); err != nil {
		http.Error(w, "invalid subscription: "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if s.pushSender == nil || s.pushSender.Store == nil {
		http.Error(w, "push notifications are not enabled", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxPushBody)).Decode(&body); err != nil || strings.TrimSpace(body.Endpoint) == "" {
		http.Error(w, "bad request: endpoint is required", http.StatusBadRequest)
		return
	}
	if err := s.pushSender.Store.Delete(body.Endpoint); err != nil {
		http.Error(w, "unsubscribe failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if s.pushSender == nil || s.pushSender.Store == nil {
		http.Error(w, "push notifications are not enabled", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Endpoint string `json:"endpoint"`
		AgentID  string `json:"agentId"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, maxPushBody)).Decode(&body)

	title := s.appName
	if title == "" {
		title = config.DefaultAppName
	}
	targetURL := "/"
	agentID := strings.TrimSpace(body.AgentID)
	if agentID != "" {
		title = agentID
		targetURL = "/?agent=" + url.QueryEscape(agentID)
	}
	notif := push.Notification{
		Title:   title,
		Body:    "Test notification from " + title + ".",
		AgentID: agentID,
		Tag:     "wacky-web-test",
		URL:     targetURL,
	}

	var res push.DeliveryResult
	ep := strings.TrimSpace(body.Endpoint)
	if ep != "" {
		var err error
		res, err = s.pushSender.SendToEndpoint(r.Context(), notif, ep)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
	} else {
		res = s.pushSender.SendToAll(r.Context(), notif, nil)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(res)
}
