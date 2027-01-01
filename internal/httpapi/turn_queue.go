package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/colinrgodsey/wackypub/pkg/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// turnJob is one browser message with its own detached stream. There is
// no wackyweb-side queue or worker: every job opens its stream right
// away and wackypub's wait-ticket line keeps the order. The job is
// "waiting" until its started signal arrives; taking it back cancels
// its own context, allowed until then.
type turnJob struct {
	id           string
	agentID      string
	message      string
	pushEndpoint string
	enqueuedAt   time.Time
	mu           sync.Mutex
	events       []turnEvent
	started      bool
	terminal     bool
	withdrawn    bool
	doneCh       chan struct{}
	notify       chan struct{} // closed and replaced on publish (broadcast)
	ctx          context.Context
	cancel       context.CancelFunc
}

// jobStore holds live and recently finished jobs by id, in arrival
// order, so the waiting list can be rebuilt after a reload.
type jobStore struct {
	mu       sync.Mutex
	jobs     map[string]*turnJob
	order    []string
	signalOK map[string]bool // agentID -> a waiting/started signal has been seen
}

func newJobStore() *jobStore {
	return &jobStore{jobs: make(map[string]*turnJob), signalOK: make(map[string]bool)}
}

const maxFinishedJobs = 50

func (js *jobStore) add(job *turnJob) {
	js.mu.Lock()
	defer js.mu.Unlock()
	js.jobs[job.id] = job
	js.order = append(js.order, job.id)
}

func (js *jobStore) get(id string) *turnJob {
	js.mu.Lock()
	defer js.mu.Unlock()
	return js.jobs[id]
}

// pruneFinished drops the oldest finished jobs while more than
// maxFinishedJobs are retained, preserving non-terminal entries.
func (js *jobStore) pruneFinished() {
	js.mu.Lock()
	defer js.mu.Unlock()
	finished := 0
	for _, id := range js.order {
		if j, ok := js.jobs[id]; ok && j.isTerminal() {
			finished++
		}
	}
	if finished <= maxFinishedJobs {
		return
	}
	kept := js.order[:0]
	for _, id := range js.order {
		j, ok := js.jobs[id]
		if ok && j.isTerminal() && finished > maxFinishedJobs {
			delete(js.jobs, id)
			finished--
			continue
		}
		kept = append(kept, id)
	}
	js.order = kept
}

func (js *jobStore) noteSignal(agentID string) {
	js.mu.Lock()
	defer js.mu.Unlock()
	js.signalOK[agentID] = true
}

func (js *jobStore) signalSupported(agentID string) bool {
	js.mu.Lock()
	defer js.mu.Unlock()
	return js.signalOK[agentID]
}

type waitingJobView struct {
	JobID      string `json:"job_id"`
	Message    string `json:"message"`
	State      string `json:"state"` // "waiting" | "running"
	Ahead      int    `json:"ahead"` // live jobs ahead of this one
	EnqueuedAt string `json:"enqueued_at"`
}

func (js *jobStore) waitingFor(agentID string) []waitingJobView {
	js.mu.Lock()
	defer js.mu.Unlock()
	var out []waitingJobView
	ahead := 0
	for _, id := range js.order {
		j, ok := js.jobs[id]
		if !ok || j.agentID != agentID || j.isTerminal() {
			continue
		}
		state := "waiting"
		if j.isStarted() {
			state = "running"
		}
		out = append(out, waitingJobView{JobID: j.id, Message: j.message, State: state, Ahead: ahead, EnqueuedAt: j.enqueuedAt.Format(time.RFC3339)})
		if state == "waiting" {
			ahead++
		}
	}
	return out
}

func (j *turnJob) isTerminal() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.terminal
}

func (j *turnJob) isStarted() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.started
}

func (j *turnJob) publish(ev turnEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events = append(j.events, ev)
	close(j.notify)
	j.notify = make(chan struct{})
	if ev.Type == "done" || ev.Type == "cancelled" || ev.Type == "error" || ev.Type == "withdrawn" {
		if !j.terminal {
			j.terminal = true
			close(j.doneCh)
		}
	}
}

func (j *turnJob) snapshot() ([]turnEvent, bool, <-chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]turnEvent, len(j.events))
	copy(out, j.events)
	return out, j.terminal, j.notify
}

// runTurnJob opens the stream for one job on a detached context, so
// closing the browser page does not take the message out of the line.
func (s *Server) runTurnJob(job *turnJob) {
	defer s.jobs.pruneFinished()
	if s.pushWatcher != nil && strings.TrimSpace(job.pushEndpoint) != "" {
		tok := s.pushWatcher.BeginLocalTurn(job.agentID, strings.TrimSpace(job.pushEndpoint))
		defer s.pushWatcher.EndLocalTurn(tok)
	}
	ctx := job.ctx
	defer job.cancel()
	stream, err := s.agents.AddAndGenerateTurnStream(ctx, &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId:       job.agentID,
		UserMessage:   job.message,
		WorkspaceDir:  s.wsDir,
		ReportWaiting: true,
	})
	if err != nil {
		job.publish(turnEvent{Type: "error", Error: "starting turn: " + err.Error()})
		s.journalRemove(job)
		return
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			job.mu.Lock()
			withdrawn := job.withdrawn
			job.mu.Unlock()
			switch {
			case errors.Is(err, io.EOF):
				job.publish(turnEvent{Type: "done"})
				s.journalRemove(job)
			case withdrawn:
				job.publish(turnEvent{Type: "withdrawn"})
				s.journalRemove(job)
			case status.Code(err) == codes.Canceled || errors.Is(err, context.Canceled):
				job.publish(turnEvent{Type: "cancelled"})
				s.journalRemove(job)
			default:
				job.publish(turnEvent{Type: "error", Error: err.Error()})
				s.journalRemove(job)
			}
			return
		}
		if ev, ok := eventFromChunk(resp); ok {
			if resp.GetWaiting() || resp.GetStarted() {
				s.jobs.noteSignal(job.agentID)
			}
			// Any non-waiting frame means the turn has begun, even
			// when the backend sends no started signal.
			if !resp.GetWaiting() {
				job.mu.Lock()
				job.started = true
				job.mu.Unlock()
				s.journalRemove(job)
			}
			job.publish(ev)
		}
	}
}

// enqueueTurn creates a job and starts its detached stream immediately.
func (s *Server) enqueueTurn(agentID, message, pushEndpoint string) *turnJob {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(context.Background()))
	job := &turnJob{
		id:           fmt.Sprintf("%d-%s", time.Now().UnixNano(), hex.EncodeToString(suffix)),
		agentID:      agentID,
		message:      message,
		pushEndpoint: pushEndpoint,
		enqueuedAt:   time.Now(),
		doneCh:       make(chan struct{}),
		notify:       make(chan struct{}),
		ctx:          ctx,
		cancel:       cancel,
	}
	s.jobs.add(job)
	s.journalAdd(job)
	go s.runTurnJob(job)
	return job
}

// withdrawTurn cancels a job's own context, allowed until its started
// signal arrives. It refuses when the server has never seen a signal
// for the agent (an older wackypub cannot tell waiting from running).
func (s *Server) withdrawTurn(jobID string) bool {
	job := s.jobs.get(jobID)
	if job == nil {
		return false
	}
	if !s.jobs.signalSupported(job.agentID) {
		return false
	}
	job.mu.Lock()
	if job.terminal || job.started || job.withdrawn {
		job.mu.Unlock()
		return false
	}
	job.withdrawn = true
	cancel := job.cancel
	job.mu.Unlock()
	cancel()
	return true
}

// --- Handlers ---

func (s *Server) handleEnqueueTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Message      string `json:"message"`
		PushEndpoint string `json:"pushEndpoint,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTurnBody)).Decode(&body); err != nil || strings.TrimSpace(body.Message) == "" {
		http.Error(w, "bad request: message is required", http.StatusBadRequest)
		return
	}
	job := s.enqueueTurn(id, body.Message, strings.TrimSpace(body.PushEndpoint))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"job_id": job.id})
}

func (s *Server) handleWithdrawTurn(w http.ResponseWriter, r *http.Request) {
	if job := s.jobs.get(r.PathValue("job")); job == nil || job.agentID != r.PathValue("id") {
		http.Error(w, "no such job", http.StatusNotFound)
		return
	}
	if !s.withdrawTurn(r.PathValue("job")) {
		http.Error(w, "no waiting turn with that id", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWaitingList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jobs":            s.jobs.waitingFor(r.PathValue("id")),
		"signalSupported": s.jobs.signalSupported(r.PathValue("id")),
	})
}

// handleTurnEvents streams a job's events as SSE, replaying buffered
// events first so a browser that closed and reopened picks up where it
// left off. The stream wakes on publish, not on a poll timer.
func (s *Server) handleTurnEvents(w http.ResponseWriter, r *http.Request) {
	job := s.jobs.get(r.PathValue("job"))
	if job == nil || job.agentID != r.PathValue("id") {
		http.Error(w, "unknown job", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}
	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()
	sent := 0
	for {
		events, terminal, notifyCh := job.snapshot()
		for ; sent < len(events); sent++ {
			if !writeEvent(w, flusher, canFlush, events[sent]) {
				return
			}
		}
		if terminal {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-notifyCh:
		case <-job.doneCh:
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) handleLostTurns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"lost": s.journalLostFor(r.PathValue("id"))})
}

func (s *Server) handleDismissLost(w http.ResponseWriter, r *http.Request) {
	if !s.journalDismiss(r.PathValue("job"), r.PathValue("id")) {
		http.Error(w, "no lost turn with that id", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
