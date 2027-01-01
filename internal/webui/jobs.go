package webui

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Job mirrors the Python job dict: id/kind/state/started_at always, and
// ended_at/output/error only once present.
type Job struct {
	ID        string
	Kind      string
	State     string
	StartedAt time.Time
	EndedAt   time.Time
	Output    string
	Error     string
}

func (j Job) MarshalJSON() ([]byte, error) {
	obj := map[string]any{
		"id":         j.ID,
		"kind":       j.Kind,
		"state":      j.State,
		"started_at": pythonTimestamp(j.StartedAt),
	}
	if !j.EndedAt.IsZero() {
		obj["ended_at"] = pythonTimestamp(j.EndedAt)
	}
	if j.Output != "" {
		obj["output"] = j.Output
	}
	if j.Error != "" {
		obj["error"] = j.Error
	}
	return json.Marshal(obj)
}

// jobStore mirrors Backend.start_job: one administrative job at a time,
// the last 40 jobs are retained.
type jobStore struct {
	mu     sync.Mutex
	active bool
	jobs   map[string]Job
	order  []string
}

func newJobStore() *jobStore { return &jobStore{jobs: make(map[string]Job)} }

func (s *jobStore) start(kind string, fn func() (string, error)) (Job, error) {
	s.mu.Lock()
	if s.active {
		s.mu.Unlock()
		return Job{}, errors.New("another administrative job is running")
	}
	s.active = true
	j := Job{ID: randomID(), Kind: kind, State: "running", StartedAt: time.Now().UTC()}
	s.jobs[j.ID] = j
	s.order = append(s.order, j.ID)
	for len(s.order) > 40 {
		old := s.order[0]
		s.order = s.order[1:]
		if old != j.ID {
			delete(s.jobs, old)
		}
	}
	s.mu.Unlock()
	go func() {
		out, err := fn()
		s.mu.Lock()
		defer s.mu.Unlock()
		current := s.jobs[j.ID]
		current.EndedAt = time.Now().UTC()
		if err != nil {
			current.State = "failed"
			current.Output = ""
			current.Error = truncateChars(err.Error(), 1200)
		} else {
			current.State = "completed"
			if len(out) > 65536 {
				out = out[len(out)-65536:]
			}
			current.Output = out
			current.Error = ""
		}
		s.jobs[j.ID] = current
		s.active = false
	}()
	return j, nil
}

func truncateChars(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func (s *jobStore) get(id string) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	return j, ok
}

var jobIDPattern = regexp.MustCompile(`^[A-Fa-f0-9]+$`)

// handleJobGet mirrors Python job_get().
func (a *App) handleJobGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	if id == "" || strings.Contains(id, "/") || !jobIDPattern.MatchString(id) {
		writeError(w, http.StatusBadRequest, "Invalid job ID")
		return
	}
	job, ok := a.jobs.get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "Job not found")
		return
	}
	writeJSON(w, http.StatusOK, job)
}
