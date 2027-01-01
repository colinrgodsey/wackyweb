package httpapi

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

// turnJournal is an append-only JSONL record of every queued turn. It
// exists so a wackyweb restart with messages waiting is visible
// afterwards: on startup, entries whose last state is "waiting" are
// reported as lost through GET /api/agents/{id}/turns/lost instead of
// vanishing silently.
type journalEntry struct {
	JobID   string `json:"job_id"`
	AgentID string `json:"agent_id"`
	Message string `json:"message"`
	State   string `json:"state"`
	Unix    int64  `json:"unix"`
}

type turnJournal struct {
	mu       sync.Mutex
	path     string
	lost     []journalEntry
	lostSeen map[string]bool
}

func newTurnJournal(path string) *turnJournal {
	j := &turnJournal{path: path, lostSeen: make(map[string]bool)}
	if path == "" {
		return j
	}
	if err := j.recover(); err != nil {
		log.Printf("wackyweb: queue journal recovery: %v", err)
	}
	return j
}

func (j *turnJournal) note(job *turnJob, state string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.path == "" {
		return
	}
	line, err := json.Marshal(journalEntry{JobID: job.id, AgentID: job.agentID, Message: job.message, State: state, Unix: time.Now().Unix()})
	if err != nil {
		return
	}
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		log.Printf("wackyweb: queue journal write: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("wackyweb: queue journal write: %v", err)
	}
}

// recover scans the journal for jobs whose last recorded state is
// "waiting" (enqueued but never terminal) and marks them lost.
func (j *turnJournal) recover() error {
	f, err := os.Open(j.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	last := make(map[string]journalEntry)
	dec := json.NewDecoder(f)
	for {
		var e journalEntry
		if err := dec.Decode(&e); err != nil {
			break
		}
		last[e.JobID] = e
	}
	for _, e := range last {
		if e.State == "waiting" {
			j.lost = append(j.lost, e)
			j.lostSeen[e.JobID] = true
			log.Printf("wackyweb: queued turn %s for agent %q was lost in a restart", e.JobID, e.AgentID)
		}
	}
	return nil
}

func (j *turnJournal) lostFor(agentID string) []journalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []journalEntry
	for _, e := range j.lost {
		if e.AgentID == agentID {
			out = append(out, e)
		}
	}
	return out
}
