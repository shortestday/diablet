package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// A ticket observes a standard scout run. The authorization record lives in
// server memory, never in JSONL traces that Bash can edit.
type taskTicket struct {
	owner      string
	ID         string `json:"id"`
	Status     string `json:"status"`
	StartedAt  string `json:"started_at"`
	Steps      int    `json:"steps"`
	DurationMS int64  `json:"duration_ms"`
	Response   string `json:"response,omitempty"`
}

func (r *scoutActiveRun) ticket() taskTicket {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := taskTicket{owner: r.taskOwner, ID: r.ID, Status: r.status, StartedAt: r.StartedAt.UTC().Format(time.RFC3339), Steps: r.steps, DurationMS: r.durationMS, Response: r.response}
	if r.status == "running" {
		t.DurationMS = time.Since(r.StartedAt).Milliseconds()
	}
	return t
}

func (s *Server) deviceTasks(d *device) []taskTicket {
	s.scoutMu.Lock()
	defer s.scoutMu.Unlock()
	out := []taskTicket{}
	for _, run := range s.scoutActive {
		if run.taskOwner == d.ID {
			out = append(out, run.ticket())
		}
	}
	for i := len(s.recentTasks) - 1; i >= 0; i-- {
		if t := s.recentTasks[i]; t.owner == d.ID {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	d := s.requestDevice(r)
	if d == nil {
		writeJSON(w, 401, map[string]string{"error": "device key required"})
		return
	}
	if d.Scope != "tasks" {
		writeJSON(w, 403, map[string]string{"error": "tasks scope required"})
		return
	}
	if r.URL.Path == "/api/tasks" {
		switch r.Method {
		case "GET":
			writeJSON(w, 200, map[string]any{"tasks": s.deviceTasks(d)})
		case "POST":
			s.submitTask(w, r, d)
		default:
			writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
		return
	}
	id, stop := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/tasks/"), "/stop")
	for _, t := range s.deviceTasks(d) {
		if t.ID != id {
			continue
		}
		if stop && r.Method == "POST" {
			stopped, _ := s.stopScoutRun(id)
			writeJSON(w, 200, map[string]bool{"stopped": stopped})
		} else if !stop && r.Method == "GET" {
			writeJSON(w, 200, t)
		} else {
			writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		}
		return
	}
	writeJSON(w, 404, map[string]string{"error": "task not found or expired"})
}

func (s *Server) submitTask(w http.ResponseWriter, r *http.Request, d *device) {
	var body struct {
		Prompt     string `json:"prompt"`
		MaxSteps   int    `json:"max_steps"`
		TimeoutSec int    `json:"timeout_sec"`
	}
	if !decodeClientJSON(w, r, 1<<20, &body) {
		return
	}
	maxTimeout := configuredScoutMaxTimeoutSec()
	if strings.TrimSpace(body.Prompt) == "" || body.MaxSteps < 0 || body.MaxSteps > scoutMaxStepsLimit || body.TimeoutSec < 0 || body.TimeoutSec > maxTimeout {
		writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("provide a prompt and valid limits (max %d steps and %d seconds)", scoutMaxStepsLimit, maxTimeout)})
		return
	}
	project, err := s.resolveProject(d.Project)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": "project unavailable"})
		return
	}
	// Return 202 only once the engine has reserved a slot. If full,
	// preserve 429 with no hidden queue or retries on disconnect.
	accepted := make(chan taskTicket, 1)
	rejected := make(chan int, 1)
	req := scoutRequest{Prompt: body.Prompt, ProjectPath: project.Path, MaxSteps: body.MaxSteps, TimeoutSec: body.TimeoutSec, taskDevice: d, accepted: accepted}
	go func() {
		result, status, _ := s.executeScout(context.Background(), req, nil)
		if result.ID == "" {
			rejected <- status
		}
	}()
	select {
	case task := <-accepted:
		w.Header().Set("Location", "/api/tasks/"+task.ID)
		writeJSON(w, 202, task)
	case status := <-rejected:
		writeJSON(w, status, map[string]string{"error": "could not start task"})
	}
}
