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

// turnJob is one browser message waiting for, or running as, a turn. Jobs
// live in wackyweb's memory (one worker per agent) and are recorded in an
// append-only journal, so a restart can say which waiting messages were
// lost instead of dropping them silently.
type turnJob struct {
	id           string
	agentID      string
	message      string
	pushEndpoint string
	enqueuedAt   time.Time
	mu           sync.Mutex
	events       []turnEvent
	terminal     bool
	doneCh       chan struct{}
}

type agentQueue struct {
	mu       sync.Mutex
	pending  []*turnJob
	active   *turnJob
	finished map[string]*turnJob
	wake     chan struct{}
}

type turnQueues struct {
	mu     sync.Mutex
	queues map[string]*agentQueue
}

func newTurnQueues() *turnQueues { return &turnQueues{queues: make(map[string]*agentQueue)} }

func (s *Server) queueFor(agentID string) *agentQueue {
	s.turnQueues.mu.Lock()
	defer s.turnQueues.mu.Unlock()
	q, ok := s.turnQueues.queues[agentID]
	if !ok {
		q = &agentQueue{wake: make(chan struct{}, 1), finished: make(map[string]*turnJob)}
		s.turnQueues.queues[agentID] = q
		go s.queueWorker(q)
	}
	return q
}

func (j *turnJob) publish(ev turnEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.events = append(j.events, ev)
	if ev.Type == "done" || ev.Type == "cancelled" || ev.Type == "error" || ev.Type == "withdrawn" {
		if !j.terminal {
			j.terminal = true
			close(j.doneCh)
		}
	}
}

func (j *turnJob) snapshot() ([]turnEvent, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]turnEvent, len(j.events))
	copy(out, j.events)
	return out, j.terminal
}

// queueWorker drains one agent's queue one job at a time. Each job runs
// on a detached context, so closing the browser page does not take a
// waiting message out of the line.
func (s *Server) queueWorker(q *agentQueue) {
	for {
		<-q.wake
		for {
			q.mu.Lock()
			if q.active != nil || len(q.pending) == 0 {
				q.mu.Unlock()
				break
			}
			job := q.pending[0]
			q.pending = q.pending[1:]
			q.active = job
			q.mu.Unlock()
			s.runTurnJob(job)
			q.mu.Lock()
			q.active = nil
			q.finished[job.id] = job
			if len(q.finished) > 20 {
				for id := range q.finished {
					if id != job.id {
						delete(q.finished, id)
						break
					}
				}
			}
			q.mu.Unlock()
		}
	}
}

func (s *Server) runTurnJob(job *turnJob) {
	if s.pushWatcher != nil && strings.TrimSpace(job.pushEndpoint) != "" {
		tok := s.pushWatcher.BeginLocalTurn(job.agentID, strings.TrimSpace(job.pushEndpoint))
		defer s.pushWatcher.EndLocalTurn(tok)
	}
	req := &agentv1.AddAndGenerateTurnStreamRequest{
		AgentId:      job.agentID,
		UserMessage:  job.message,
		WorkspaceDir: s.wsDir,
	}
	setReportWaiting(req)
	stream, err := s.agents.AddAndGenerateTurnStream(context.WithoutCancel(context.Background()), req)
	if err != nil {
		job.publish(turnEvent{Type: "error", Error: "starting turn: " + err.Error()})
		s.journalNote(job, "error")
		return
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				job.publish(turnEvent{Type: "done"})
				s.journalNote(job, "done")
			} else if status.Code(err) == codes.Canceled || errors.Is(err, context.Canceled) {
				job.publish(turnEvent{Type: "cancelled"})
				s.journalNote(job, "cancelled")
			} else {
				job.publish(turnEvent{Type: "error", Error: err.Error()})
				s.journalNote(job, "error")
			}
			return
		}
		if ev, ok := eventFromChunk(resp); ok {
			job.publish(ev)
		}
	}
}

// enqueueTurn creates a job, appends it to the agent's queue, journals
// it, and wakes the worker. Returns the job and how many jobs are ahead
// (including an active one).
func (s *Server) enqueueTurn(agentID, message, pushEndpoint string) (*turnJob, int, bool) {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		panic(err)
	}
	job := &turnJob{
		id:           fmt.Sprintf("%d-%s", time.Now().UnixNano(), hex.EncodeToString(suffix)),
		agentID:      agentID,
		message:      message,
		pushEndpoint: pushEndpoint,
		enqueuedAt:   time.Now(),
		doneCh:       make(chan struct{}),
	}
	q := s.queueFor(agentID)
	q.mu.Lock()
	// ahead counts only waiting jobs: the turn currently running is
	// not a waiter and must not inflate the number.
	ahead := len(q.pending)
	queued := ahead > 0 || q.active != nil
	q.pending = append(q.pending, job)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	s.journalNote(job, "waiting")
	return job, ahead, queued
}

// withdrawTurn removes a waiting job (not the active one).
func (s *Server) withdrawTurn(agentID, jobID string) bool {
	s.turnQueues.mu.Lock()
	q, ok := s.turnQueues.queues[agentID]
	s.turnQueues.mu.Unlock()
	if !ok {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, j := range q.pending {
		if j.id == jobID {
			q.pending = append(q.pending[:i], q.pending[i+1:]...)
			j.publish(turnEvent{Type: "withdrawn"})
			s.journalNote(j, "withdrawn")
			return true
		}
	}
	return false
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
	job, ahead, queued := s.enqueueTurn(id, body.Message, strings.TrimSpace(body.PushEndpoint))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"job_id": job.id,
		"queued": queued,
		"ahead":  ahead,
	})
}

func (s *Server) handleWithdrawTurn(w http.ResponseWriter, r *http.Request) {
	if !s.withdrawTurn(r.PathValue("id"), r.PathValue("job")) {
		http.Error(w, "no waiting turn with that id", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleTurnEvents streams a job's events as SSE, replaying buffered
// events first so a browser that closed and reopened picks up where it
// left off.
func (s *Server) handleTurnEvents(w http.ResponseWriter, r *http.Request) {
	job := s.findJob(r.PathValue("id"), r.PathValue("job"))
	if job == nil {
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
	sent := 0
	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()
	for {
		events, terminal := job.snapshot()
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
		case <-job.doneCh:
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// findJob looks a job up across the agent's pending and active jobs.
func (s *Server) findJob(agentID, jobID string) *turnJob {
	s.turnQueues.mu.Lock()
	q, ok := s.turnQueues.queues[agentID]
	s.turnQueues.mu.Unlock()
	if !ok {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != nil && q.active.id == jobID {
		return q.active
	}
	for _, j := range q.pending {
		if j.id == jobID {
			return j
		}
	}
	if j, ok := q.finished[jobID]; ok {
		return j
	}
	return nil
}

func (s *Server) journalNote(job *turnJob, state string) {
	if s.journal != nil {
		s.journal.note(job, state)
	}
}

func (s *Server) handleLostTurns(w http.ResponseWriter, r *http.Request) {
	var lost []journalEntry
	if s.journal != nil {
		lost = s.journal.lostFor(r.PathValue("id"))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"lost": lost})
}
