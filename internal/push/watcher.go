package push

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"

	"github.com/colinrgodsey/wackyweb/internal/sessionview"
	"github.com/colinrgodsey/wackyweb/internal/wackyclient"
)

const (
	defaultRefreshInterval = 30 * time.Second
	defaultReconnectDelay  = 2 * time.Second
	localTurnGraceWindow   = 6 * time.Second
	maxBodyRunes           = 120
)

// LocalTurnToken represents an in-flight turn originated by a specific subscribed device.
type LocalTurnToken struct {
	agentID  string
	endpoint string
	id       uint64
}

type localTurnEntry struct {
	endpoint string
	active   bool
	consumed bool
	expires  time.Time
}

// Watcher subscribes to live session events for every agent in the workspace via
// AgentService.SubscribeSession and dispatches Web Push notifications when a final model
// reply is persisted, suppressing delivery to the device that initiated the prompt.
type Watcher struct {
	agents          wackyclient.AgentClient
	wsDir           string
	sender          *Sender
	refreshInterval time.Duration
	reconnectDelay  time.Duration

	mu       sync.Mutex
	nextID   uint64
	local    map[string]map[uint64]*localTurnEntry // agentID -> tokenID -> entry
	watching map[string]context.CancelFunc
	wg       sync.WaitGroup
}

// NewWatcher builds a session watcher backed by agents and sender.
func NewWatcher(agents wackyclient.AgentClient, wsDir string, sender *Sender) *Watcher {
	return &Watcher{
		agents:          agents,
		wsDir:           wsDir,
		sender:          sender,
		refreshInterval: defaultRefreshInterval,
		reconnectDelay:  defaultReconnectDelay,
		local:           make(map[string]map[uint64]*localTurnEntry),
		watching:        make(map[string]context.CancelFunc),
	}
}

// BeginLocalTurn records that endpoint started an in-flight prompt for agentID so the
// resulting final reply does not push back to that same device.
func (w *Watcher) BeginLocalTurn(agentID, endpoint string) LocalTurnToken {
	if w == nil || endpoint == "" || agentID == "" {
		return LocalTurnToken{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextID++
	id := w.nextID
	if w.local[agentID] == nil {
		w.local[agentID] = make(map[uint64]*localTurnEntry)
	}
	w.local[agentID][id] = &localTurnEntry{
		endpoint: endpoint,
		active:   true,
	}
	return LocalTurnToken{agentID: agentID, endpoint: endpoint, id: id}
}

// EndLocalTurn marks a local turn finished, retaining a short grace window to cover the
// asynchronous SubscribeSession persistence event for that turn.
func (w *Watcher) EndLocalTurn(tok LocalTurnToken) {
	if w == nil || tok.id == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if m := w.local[tok.agentID]; m != nil {
		if entry, ok := m[tok.id]; ok {
			if entry.consumed {
				delete(m, tok.id)
				if len(m) == 0 {
					delete(w.local, tok.agentID)
				}
				return
			}
			entry.active = false
			entry.expires = time.Now().Add(localTurnGraceWindow)
		}
	}
}

// excludedEndpoints returns endpoints that initiated the currently finishing turn for
// agentID, consuming each local turn entry at most once regardless of whether the
// SubscribeSession event arrives before or after EndLocalTurn.
func (w *Watcher) excludedEndpoints(agentID string) map[string]struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.local[agentID]
	if len(m) == 0 {
		return nil
	}
	now := time.Now()
	var excluded map[string]struct{}
	for id, entry := range m {
		if !entry.active && now.After(entry.expires) {
			delete(m, id)
			continue
		}
		if entry.consumed {
			if !entry.active {
				delete(m, id)
			}
			continue
		}
		if excluded == nil {
			excluded = make(map[string]struct{})
		}
		excluded[entry.endpoint] = struct{}{}
		entry.consumed = true
		if !entry.active {
			delete(m, id)
		}
	}
	if len(m) == 0 {
		delete(w.local, agentID)
	}
	return excluded
}

// Start runs background agent discovery and SubscribeSession loops until ctx is cancelled.
func (w *Watcher) Start(ctx context.Context) {
	if w == nil || w.agents == nil || w.sender == nil {
		return
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.syncAgents(ctx)
		t := time.NewTicker(w.refreshInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				w.stopAllWatchers()
				return
			case <-t.C:
				w.syncAgents(ctx)
			}
		}
	}()
}

// Wait blocks until all watcher goroutines have exited after ctx cancellation.
func (w *Watcher) Wait() {
	if w == nil {
		return
	}
	w.wg.Wait()
}

func (w *Watcher) stopAllWatchers() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, cancel := range w.watching {
		cancel()
		delete(w.watching, id)
	}
}

func (w *Watcher) syncAgents(ctx context.Context) {
	lctx, lcancel := context.WithTimeout(ctx, 10*time.Second)
	defer lcancel()
	list, err := w.agents.ListAgents(lctx, &agentv1.ListAgentsRequest{WorkspaceDir: w.wsDir})
	if err != nil {
		return
	}
	current := make(map[string]struct{}, len(list.GetAgentIds()))
	for _, id := range list.GetAgentIds() {
		current[id] = struct{}{}
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	// Stop watchers for removed agents.
	for id, cancel := range w.watching {
		if _, ok := current[id]; !ok {
			cancel()
			delete(w.watching, id)
		}
	}
	// Start watchers for newly discovered agents.
	for id := range current {
		if _, exists := w.watching[id]; exists {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		actx, acancel := context.WithCancel(ctx)
		w.watching[id] = acancel
		w.wg.Add(1)
		go func(agentID string) {
			defer w.wg.Done()
			w.watchAgent(actx, agentID)
		}(id)
	}
}

func (w *Watcher) watchAgent(ctx context.Context, agentID string) {
	for {
		if ctx.Err() != nil {
			return
		}
		stream, err := w.agents.SubscribeSession(ctx, &agentv1.SubscribeSessionRequest{
			AgentId:      agentID,
			WorkspaceDir: w.wsDir,
			Cursor:       &agentv1.SubscribeSessionRequest_LiveOnly{LiveOnly: true},
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(w.reconnectDelay):
				continue
			}
		}

		for {
			resp, err := stream.Recv()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				break
			}
			ev := resp.GetEvent()
			if ev == nil {
				continue
			}
			turn := ev.GetTurn()
			if turn == nil {
				continue
			}
			w.handleCompletedTurn(ctx, agentID, turn)
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(w.reconnectDelay):
		}
	}
}

func (w *Watcher) handleCompletedTurn(ctx context.Context, agentID string, turn *agentv1.SessionTurn) {
	if turn.GetRole() != "model" {
		return
	}
	body, ok := finalReplySummary(turn)
	if !ok {
		return
	}
	// Always consume any pending local-turn exclusion for this agent, even if no devices
	// are subscribed yet, so stale entries don't linger.
	excluded := w.excludedEndpoints(agentID)
	if w.sender.Store.Count() == 0 {
		return
	}
	notif := Notification{
		Title:   agentID,
		Body:    body,
		AgentID: agentID,
		Tag:     "agent-" + agentID,
		URL:     "/?agent=" + url.QueryEscape(agentID),
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res := w.sender.SendToAll(pctx, notif, excluded)
	if len(res.Errors) > 0 {
		fmt.Fprintf(os.Stderr, "wacky-web: push delivery for %s: sent=%d pruned=%d errors=%d\n", agentID, res.Sent, res.Pruned, len(res.Errors))
	}
}

// finalReplySummary returns the first non-empty line of a finished model turn (trimmed
// to ~120 runes). Returns (_, false) for intermediate tool-calling turns or empty turns.
func finalReplySummary(turn *agentv1.SessionTurn) (string, bool) {
	parts := sessionview.Parts(turn)
	if len(parts) > 0 {
		var textBits []string
		for _, p := range parts {
			if p.Type == "tool_call" {
				// Intermediate tool-calling turn, not the finished reply.
				return "", false
			}
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				textBits = append(textBits, p.Text)
			}
		}
		if len(textBits) == 0 {
			return "", false
		}
		return firstLineTrimmed(strings.Join(textBits, "\n"), maxBodyRunes), true
	}
	fallback := strings.TrimSpace(sessionview.Text(turn))
	if fallback == "" {
		return "", false
	}
	return firstLineTrimmed(fallback, maxBodyRunes), true
}

func firstLineTrimmed(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var line string
	for _, raw := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			line = trimmed
			break
		}
	}
	if line == "" {
		return ""
	}
	if utf8.RuneCountInString(line) <= maxRunes {
		return line
	}
	runes := []rune(line)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
