package httpapi

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// turnJournal tracks the jobs that are waiting (not yet started) in a
// small JSON file, rewritten atomically on change. A message is written
// only while it waits and removed at started, so a restart mid-turn
// does not report a delivered message as lost. Entries still present
// when the server starts are the ones lost in the previous run: they
// stay in the file until dismissed or resent, and are shown once on
// that agent's page.
type journalEntry struct {
	JobID      string `json:"job_id"`
	AgentID    string `json:"agent_id"`
	Message    string `json:"message"`
	EnqueuedAt string `json:"enqueued_at"`
}

type turnJournal struct {
	mu   sync.Mutex
	path string
	// lost holds entries still present when the server started: they
	// were waiting when the previous run stopped. Returned only by
	// journalLostFor and removed only by journalDismiss.
	lost map[string]journalEntry
	// waiting holds live jobs of the current run, removed at started.
	waiting map[string]journalEntry
}

func newTurnJournal(path string) *turnJournal {
	j := &turnJournal{path: path, lost: make(map[string]journalEntry), waiting: make(map[string]journalEntry)}
	if path == "" {
		return j
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("wackyweb: queue journal read: %v", err)
		}
		return j
	}
	if err := json.Unmarshal(data, &j.lost); err != nil {
		log.Printf("wackyweb: queue journal parse: %v", err)
		j.lost = make(map[string]journalEntry)
	}
	for _, e := range j.lost {
		log.Printf("wackyweb: queued turn %s for agent %q was lost in a restart", e.JobID, e.AgentID)
	}
	return j
}

func (j *turnJournal) saveLocked() {
	if j.path == "" {
		return
	}
	union := make(map[string]journalEntry, len(j.lost)+len(j.waiting))
	for k, v := range j.lost {
		union[k] = v
	}
	for k, v := range j.waiting {
		union[k] = v
	}
	data, err := json.Marshal(union)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(j.path), 0700); err != nil {
		log.Printf("wackyweb: queue journal write: %v", err)
		return
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		log.Printf("wackyweb: queue journal write: %v", err)
		return
	}
	if err := os.Rename(tmp, j.path); err != nil {
		log.Printf("wackyweb: queue journal write: %v", err)
	}
}

func (s *Server) journalAdd(job *turnJob) {
	if s.journal == nil || s.journal.path == "" {
		return
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	s.journal.waiting[job.id] = journalEntry{JobID: job.id, AgentID: job.agentID, Message: job.message, EnqueuedAt: job.enqueuedAt.Format(time.RFC3339)}
	s.journal.saveLocked()
}

func (s *Server) journalRemove(job *turnJob) {
	if s.journal == nil || s.journal.path == "" {
		return
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	if _, ok := s.journal.waiting[job.id]; ok {
		delete(s.journal.waiting, job.id)
		s.journal.saveLocked()
	}
}

func (s *Server) journalDismiss(jobID, agentID string) bool {
	if s.journal == nil {
		return false
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	e, ok := s.journal.lost[jobID]
	if !ok || e.AgentID != agentID {
		return false
	}
	delete(s.journal.lost, jobID)
	s.journal.saveLocked()
	return true
}

func (s *Server) journalLostFor(agentID string) []journalEntry {
	if s.journal == nil {
		return nil
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	var out []journalEntry
	for _, e := range s.journal.lost {
		if e.AgentID == agentID {
			out = append(out, e)
		}
	}
	return out
}
