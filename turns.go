package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Los límites se renuevan solo al enviar un mensaje o pulsar Continuar.
type chatLimits struct {
	Steps    int
	Duration time.Duration
	Tokens   int
	CostUSD  float64
	Idle     time.Duration
}

func loadChatLimits() (chatLimits, error) {
	var l chatLimits
	var seconds, idle int
	for _, v := range []struct {
		name               string
		dst                *int
		min, max, fallback int
	}{
		{"CHAT_MAX_STEPS", &l.Steps, 1, 10000, 100},
		{"CHAT_MAX_SECONDS", &seconds, 0, 604800, 0},
		{"CHAT_MAX_TOKENS", &l.Tokens, 0, 1<<31 - 1, 0},
		{"LLM_IDLE_SECONDS", &idle, 1, 86400, 120},
	} {
		*v.dst = v.fallback
		if raw := strings.TrimSpace(os.Getenv(v.name)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < v.min || n > v.max {
				return l, fmt.Errorf("%s must be an integer between %d and %d", v.name, v.min, v.max)
			}
			*v.dst = n
		}
	}
	l.Duration = time.Duration(seconds) * time.Second
	l.Idle = time.Duration(idle) * time.Second
	if raw := strings.TrimSpace(os.Getenv("CHAT_MAX_COST_USD")); raw != "" {
		cost, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return l, errors.New("CHAT_MAX_COST_USD must be a finite non-negative amount")
		}
		l.CostUSD = cost
	}
	return l, nil
}

func (l chatLimits) reached(meta TurnMeta) string {
	switch {
	case l.Tokens > 0 && meta.TotalTokens >= l.Tokens:
		return fmt.Sprintf("Token budget of %d reached", l.Tokens)
	case l.CostUSD > 0 && meta.CostUSD >= l.CostUSD:
		return fmt.Sprintf("Estimated budget of %g USD reached", l.CostUSD)
	case meta.Steps >= l.Steps:
		if l.Steps == 1 {
			return "Step limit of 1 reached"
		}
		return fmt.Sprintf("Step limit of %d reached", l.Steps)
	}
	return ""
}

// Cada lector tiene su propio cursor. Escribir un evento nunca espera a la red.
// El JSONL sigue siendo la fuente de verdad cuando caduca la ventana de eventos.
const (
	maxReplayBytes   = 4 << 20
	maxReplayEvents  = 32768
	maxRecentStreams = 8
)

type turnStream struct {
	id, sessionID string
	mu            sync.Mutex
	frames        []string
	size, seq     int
	changed       chan struct{}
	done          bool
	// Frontera entre el historial consolidado y los eventos que aún hay que pintar.
	historyLen, after int
}

type streamCursor struct {
	Pending    *intervention `json:"pending,omitempty"`
	ID         string        `json:"id"`
	HistoryLen int           `json:"history_len"`
	After      int           `json:"after"`
}

func (s *Server) attachStream(run *ActiveRun, runID string, historyLen int) *turnStream {
	if runID == "" {
		runID = randomHex(16)
	}
	st := &turnStream{id: runID, sessionID: run.sessionID, historyLen: historyLen, changed: make(chan struct{})}
	s.runMu.Lock()
	run.stream = st
	s.runMu.Unlock()
	return st
}

func (st *turnStream) emit(event string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.seq++
	frame := fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", st.seq, event, data)
	st.frames = append(st.frames, frame)
	st.size += len(frame)
	for len(st.frames) > 1 && (st.size > maxReplayBytes || len(st.frames) > maxReplayEvents) {
		st.size -= len(st.frames[0])
		st.frames[0] = ""
		st.frames = st.frames[1:]
	}
	st.done = event == "turn_done"
	close(st.changed)
	if !st.done {
		st.changed = make(chan struct{})
	}
}

func (st *turnStream) checkpoint(historyLen int) {
	st.mu.Lock()
	st.historyLen, st.after = historyLen, st.seq
	st.mu.Unlock()
}

// Tomar el cursor antes de leer el JSONL. Un lote guardado durante la lectura
// aparecerá por SSE, nunca a la vez en la parte visible del historial.
func (s *Server) chatCursor(id string) (bool, *streamCursor) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	run := s.activeRuns[id]
	if run == nil || run.stream == nil {
		return run != nil, nil
	}
	st := run.stream
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.after < st.seq-len(st.frames) {
		return true, nil // Esperar al siguiente lote consolidado.
	}
	return true, &streamCursor{ID: st.id, HistoryLen: st.historyLen, After: st.after, Pending: run.pending}
}

// Una sola nota de texto por frontera entre pasos. La cola de turnos completos
// sigue en el navegador. Solo runChat incorpora mensajes al JSONL.
type intervention struct {
	RunID   string `json:"run_id"`
	ID      string `json:"id"`
	Message string `json:"message"`
}

func (s *Server) handleIntervention(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var note intervention
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&note)
	note.Message = strings.TrimSpace(note.Message)
	if err != nil || note.RunID == "" || len(note.ID) != 32 || !isHexString(note.ID) ||
		r.Method == http.MethodPost && note.Message == "" {
		writeJSON(w, 400, map[string]string{"error": "a run ID, intervention ID, and short text are required"})
		return
	}
	s.runMu.Lock()
	run := s.activeRuns[id]
	var conflict string
	switch {
	case run == nil || run.stream == nil || run.stream.id != note.RunID || run.stopped || run.closing:
		conflict = "This turn no longer accepts interventions."
	case r.Method == http.MethodDelete:
		if run.pending == nil || run.pending.ID != note.ID {
			conflict = "This intervention is no longer pending."
		} else {
			run.stream.emit("intervention_cancelled", run.pending)
			run.pending = nil
		}
	case run.pending != nil || run.interventions[note.ID]:
		conflict = "An intervention is already pending or this ID was already used."
	default:
		if run.interventions == nil {
			run.interventions = make(map[string]bool)
		}
		run.interventions[note.ID] = true
		run.pending = &note
		run.stream.emit("intervention_pending", note)
	}
	s.runMu.Unlock()
	if conflict != "" {
		writeJSON(w, 409, map[string]string{"error": conflict})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) takeIntervention(run *ActiveRun, closing bool) *intervention {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if !closing && run.stopped {
		return nil
	}
	note := run.pending
	run.pending, run.closing = nil, closing
	return note
}

func (s *Server) finishChat(run *ActiveRun, meta TurnMeta) {
	st := run.stream
	if note := s.takeIntervention(run, true); note != nil {
		st.emit("intervention_cancelled", note)
	}
	if err := s.recordUsage(run.sessionID, run.profile, meta, false); err != nil {
		meta.Failed = true
		st.emit("error", map[string]string{"message": "Error saving usage stats: " + err.Error()})
	}
	if _, err := s.syncMemory(run.sessionID, false, st); err != nil {
		meta.Failed = true
		st.emit("error", map[string]string{"message": "Error updating working memory: " + err.Error()})
	}
	var pause *TurnMeta
	state := "done"
	switch {
	case meta.PauseReason != "":
		state = "paused"
		copy := meta
		pause = &copy
	case meta.Stopped:
		state = "stopped"
	case meta.Failed:
		state = "error"
	}
	if err := s.setTurnStatus(run.sessionID, &turnStatus{st.id, state}, pause); err != nil {
		meta.Failed = true
		meta.PauseReason = ""
		st.emit("error", map[string]string{"message": "Error saving turn status: " + err.Error()})
	} else if pause != nil {
		st.emit("paused", meta)
	}
	s.runMu.Lock()
	if len(s.recentStreams) >= maxRecentStreams {
		s.recentStreams[0] = nil
		s.recentStreams = s.recentStreams[1:]
	}
	s.recentStreams = append(s.recentStreams, st)
	delete(s.activeRuns, run.sessionID)
	s.runMu.Unlock()
	run.cancel()
	st.emit("turn_done", meta)
}

func (s *Server) forgetStreamsLocked(id string) {
	for i, st := range s.recentStreams {
		if st != nil && st.sessionID == id {
			s.recentStreams[i] = nil
		}
	}
}

func (s *Server) forgetStreams(id string) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.forgetStreamsLocked(id)
}

func (s *Server) findStream(id, runID string) *turnStream {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if run := s.activeRuns[id]; run != nil && run.stream != nil && run.stream.id == runID {
		return run.stream
	}
	for _, st := range s.recentStreams {
		if st != nil && st.sessionID == id && st.id == runID {
			return st
		}
	}
	return nil
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()
	after := 0
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = q.Get("after")
	}
	if raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cursor"})
			return
		}
		after = n
	}
	st := s.findStream(id, q.Get("run_id"))
	if st == nil {
		writeJSON(w, http.StatusGone, map[string]string{"error": "stream expired; reload the session"})
		return
	}
	st.serve(w, r, after)
}

func (st *turnStream) serve(w http.ResponseWriter, r *http.Request, after int) {
	rc := http.NewResponseController(w)
	started := false
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	defer rc.SetWriteDeadline(time.Time{})
	for {
		st.mu.Lock()
		base := st.seq - len(st.frames)
		idx := after - base
		if idx < 0 || idx > len(st.frames) {
			st.mu.Unlock()
			if !started {
				writeJSON(w, http.StatusGone, map[string]string{"error": "cursor outside replay window; reload the session"})
			}
			return
		}
		done, changed := st.done, st.changed
		// Copia acotada de cabeceras de string, sin retener la cola bajo el bloqueo.
		frames := append([]string(nil), st.frames[idx:min(idx+256, len(st.frames))]...)
		st.mu.Unlock()
		if !started {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store, no-transform")
			w.Header().Set("X-Accel-Buffering", "no")
			w.Header().Set("X-Run-ID", st.id)
			w.Header().Set("X-Session-ID", st.sessionID)
			w.WriteHeader(http.StatusOK)
			started = true
		}
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		for _, frame := range frames {
			if d := chatDevice(r); d != nil {
				if d.ctx.Err() != nil {
					return
				}
				frame = deviceFrame(frame)
				if frame == "" {
					continue
				}
			}
			if _, err := io.WriteString(w, frame); err != nil {
				return
			}
		}
		if err := rc.Flush(); err != nil {
			return
		}
		after += len(frames)
		if len(frames) == 256 {
			continue
		}
		if done {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
				return
			}
		}
	}
}

// El último estado sirve tanto para recuperar los avisos al volver a abrir la
// PWA como para distinguir un reinicio de un STOP o de un error del proveedor.
type turnStatus struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// Consume the previous continuation and record its successor in one index update.
func (s *Server) setTurnStatus(id string, status *turnStatus, pause *TurnMeta) error {
	var hash string
	if pause != nil || status != nil && status.State == "error" {
		hash = s.resumeHash(id)
	}
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	for i := range s.sessions.Sessions {
		meta := &s.sessions.Sessions[i]
		if meta.ID != id {
			continue
		}
		prev := *meta
		meta.LastTurn, meta.Pause, meta.ResumeHash = status, pause, hash
		if err := s.saveSessionsIndexLocked(); err != nil {
			*meta = prev
			return err
		}
		return nil
	}
	return errors.New("session not found")
}

var errLLMIdle = errors.New("provider sent no content")

// Reintentar solo un paso sin respuesta. Nunca repetir un lote de herramientas,
// una respuesta parcial ni los efectos de un paso anterior.
func (s *Server) callChatStep(ctx context.Context, profile ModelProfile, messages []APIMessage, step int, thinkingLevel string, st *turnStream) (llmStreamResult, error) {
	for attempt := 0; ; attempt++ {
		res, err := s.callLLMStream(ctx, profile, messages, step, thinkingLevel, false,
			func(text string) { st.emit("delta", map[string]string{"text": text}) },
			func(text string) { st.emit("thinking", map[string]string{"text": text}) })
		res.retried = attempt > 0
		if err == nil || ctx.Err() != nil || res.partial || attempt >= 2 {
			return res, err
		}
		wait, ok := retryDelay(err, attempt)
		if !ok {
			return res, err
		}
		st.emit("retry", map[string]any{"attempt": attempt + 1, "delay_ms": wait.Milliseconds()})
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return res, ctx.Err()
		case <-timer.C:
		}
	}
}

func retryDelay(err error, attempt int) (time.Duration, bool) {
	wait := 500 * time.Millisecond << attempt
	var apiErr *apiHTTPError
	var netErr net.Error
	if errors.As(err, &apiErr) {
		if !temporaryStatus(apiErr.StatusCode) {
			return 0, false
		}
		// A 503 can also wrap a permanent overflow, but shouldn't trigger automatic compaction.
		if isContextOverflowErr(apiErr) || (apiErr.StatusCode == http.StatusServiceUnavailable && contextOverflowBody(apiErr.Body)) {
			return 0, false
		}
		body := strings.ToLower(apiErr.Body)
		for _, code := range []string{
			"credit_balance_exhausted", "insufficient_quota", "insufficient_balance",
			"billing_hard_limit_reached", "subscription_sharing_usage_limit_exceeded",
		} {
			if strings.Contains(body, code) {
				return 0, false
			}
		}
		if raw := apiErr.RetryAfter; raw != "" {
			if seconds, err := strconv.ParseUint(raw, 10, 64); err == nil {
				if seconds > 30 {
					return 0, false
				}
				wait = max(wait, time.Duration(seconds)*time.Second)
			} else if t, err := http.ParseTime(raw); err == nil {
				wait = max(wait, time.Until(t))
			}
		}
		return wait, wait <= 30*time.Second
	}
	return wait, errors.Is(err, errLLMIdle) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &netErr) && netErr.Timeout()
}

func temporaryStatus(code int) bool {
	switch code {
	case 408, 429, 502, 503, 504:
		return true
	}
	return false
}

// Comparar identidad y argumentos en el turno del usuario. Dos órdenes
// iguales con identificadores distintos siguen siendo llamadas independientes.
func repeatedToolCall(history []HistoryMessage, calls []ToolCall) bool {
	seen := make(map[ToolCall]bool, len(calls))
	for _, call := range calls {
		seen[call] = true
	}
	for i := len(history) - 1; i >= 0 && history[i].Role != "user"; i-- {
		for _, call := range history[i].ToolCalls {
			if seen[call] {
				return true
			}
		}
	}
	return false
}
