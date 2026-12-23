package main

import (
	"fmt"
	"net/http"
	"sort"
	"time"
)

// formatTurnMeter builds the ephemeral step/context/cache/cost status note.
func formatTurnMeter(msgs []APIMessage, step int, l chatLimits, used TurnMeta) string {
	approx := ""
	if used.EstimatedTokens {
		approx = "~"
	}
	cache := "n/a"
	if used.CacheInput > 0 {
		cache = fmt.Sprintf("%d of %d reported input tokens", used.CacheRead, used.CacheInput)
	}
	extra := ""
	if l.Tokens > 0 {
		extra += fmt.Sprintf(" · limit %d tokens", l.Tokens)
	}
	if l.Duration > 0 {
		extra += " · deadline " + l.Duration.String()
	}
	if l.CostUSD > 0 {
		extra += fmt.Sprintf(" · limit %.6g USD", l.CostUSD)
	}
	return fmt.Sprintf("[Diablet · step %d/%d · context ~%d/%d tokens · turn %s%d in + %s%d out · cache %s · %.1f s · est. cost %.6g USD%s]",
		step, l.Steps, estimateTokensFromMessages(msgs), used.ContextWindow, approx, used.PromptTokens, approx, used.CompletionTokens, cache, float64(used.DurationMS)/1000, used.CostUSD, extra)
}

// The meter is ephemeral and appended at the end of the input so providers can
// reuse the stable prefix in KV cache.
func meterMessages(msgs []APIMessage, step int, l chatLimits, used TurnMeta) {
	if len(msgs) == 0 {
		return
	}
	note := formatTurnMeter(msgs, step, l, used)
	last := &msgs[len(msgs)-1]
	switch c := last.Content.(type) {
	case string:
		last.Content = c + "\n\n" + note
	case []map[string]any:
		last.Content = append(c, map[string]any{"type": "text", "text": note})
	}
}

type contextSnapshot struct {
	At       string       `json:"at"`
	Kind     string       `json:"kind"`
	Step     int          `json:"step"`
	Provider string       `json:"provider_id"`
	Model    string       `json:"model"`
	Tokens   int          `json:"estimated_tokens"`
	Messages []APIMessage `json:"messages"`
	Tools    any          `json:"tools,omitempty"`
}

// Store only the messages and the Bash tool schema—never headers,
// provider credentials, or duplicate base64 image payloads.
func (s *Server) captureContext(id string, profile ModelProfile, step int, msgs []APIMessage) error {
	snap := contextSnapshot{At: time.Now().UTC().Format(time.RFC3339), Kind: "chat", Step: step,
		Provider: profile.ID, Model: profile.Model, Tokens: estimateTokensFromMessages(msgs),
		Messages: append([]APIMessage(nil), msgs...)}
	if step == 0 {
		snap.Kind = "compact"
	} else {
		snap.Tools = bashToolDefinition()
	}
	for i, m := range snap.Messages {
		if parts, ok := m.Content.([]map[string]any); ok {
			safe := append([]map[string]any(nil), parts...)
			for j, part := range safe {
				if part["type"] == "image_url" {
					safe[j] = map[string]any{"type": "image_url", "image_url": map[string]string{"url": "[image sent, base64 omitted]"}}
				}
			}
			snap.Messages[i].Content = safe
		}
	}
	return writeState(s.statePath(id, "context"), snap)
}

func (s *Server) handleContext(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	if _, ok := s.getSessionMeta(id); !ok {
		writeJSON(w, 404, map[string]string{"error": "session not found"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var last *contextSnapshot
	if err := readState(s.statePath(id, "context"), &last); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	state, err := s.memoryState(id)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"last": last, "memory_path": s.memoryPath(id), "count": len(state.Current.Messages), "changes": state.Changes,
		"can_restore": state.Previous != nil && !s.isSessionRunning(id)})
}

type counters struct {
	Runs       int     `json:"runs"`
	Compacts   int     `json:"compacts"`
	Steps      int     `json:"steps"`
	Bash       int     `json:"bash_calls"`
	Prompt     int     `json:"prompt_tokens"`
	Completion int     `json:"completion_tokens"`
	Cached     int     `json:"cache_read_tokens"`
	CacheInput int     `json:"cache_input_tokens"`
	Duration   int64   `json:"duration_ms"`
	Cost       float64 `json:"cost_usd"`
	Estimated  bool    `json:"estimated_tokens"`
}

func (c *counters) add(other counters) {
	c.Runs += other.Runs
	c.Compacts += other.Compacts
	c.Steps += other.Steps
	c.Bash += other.Bash
	c.Prompt += other.Prompt
	c.Completion += other.Completion
	c.Cached += other.Cached
	c.CacheInput += other.CacheInput
	c.Duration += other.Duration
	c.Cost += other.Cost
	c.Estimated = c.Estimated || other.Estimated
}

type usageRow struct {
	Project  string `json:"project_id"`
	Provider string `json:"provider_id"`
	Model    string `json:"model"`
	counters
}

// Only new work is recorded. Forks and history reads never duplicate charges.
// Session reservation serializes writes.
func (s *Server) recordUsage(id string, profile ModelProfile, meta TurnMeta, compact bool) error {
	session, ok := s.getSessionMeta(id)
	if !ok {
		return fmt.Errorf("unknown session")
	}
	path := s.statePath(id, "usage")
	var rows []usageRow
	if err := readState(path, &rows); err != nil {
		return err
	}
	delta := counters{Runs: 1, Steps: meta.Steps, Bash: meta.BashCalls, Prompt: meta.PromptTokens, Completion: meta.CompletionTokens,
		Cached: meta.CacheRead, CacheInput: meta.CacheInput, Duration: meta.DurationMS, Cost: meta.CostUSD, Estimated: meta.EstimatedTokens}
	if compact {
		delta.Compacts = 1
		delta.Runs = 0
	}
	for i, row := range rows {
		if row.Project == session.ProjectID && row.Provider == profile.ID && row.Model == profile.Model {
			rows[i].add(delta)
			return writeState(path, rows)
		}
	}
	return writeState(path, append(rows, usageRow{session.ProjectID, profile.ID, profile.Model, delta}))
}

type usageGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	counters
}
type usageGroups map[string]*usageGroup

func (g usageGroups) include(id, name string, c counters) {
	if g[id] == nil {
		g[id] = &usageGroup{ID: id, Name: name}
	}
	g[id].add(c)
}
func (g usageGroups) sorted() []*usageGroup {
	rows := make([]*usageGroup, 0, len(g))
	for _, row := range g {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		ta, tb := a.Prompt+a.Completion, b.Prompt+b.Completion
		if ta == tb {
			return a.ID < b.ID
		}
		return ta > tb
	})
	return rows
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	sessions, projects, models := usageGroups{}, usageGroups{}, usageGroups{}
	var total counters
	for _, session := range s.listSessionsSorted("") {
		var rows []usageRow
		if err := readState(s.statePath(session.ID, "usage"), &rows); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		for _, row := range rows {
			total.add(row.counters)
			sessions.include(session.ID, session.Title, row.counters)
			projects.include(row.Project, row.Project, row.counters)
			models.include(row.Provider+"::"+row.Model, row.Model+" · "+row.Provider, row.counters)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"total": total, "sessions": sessions.sorted(), "projects": projects.sorted(), "models": models.sorted()})
}

func (s *Server) countStep(profile ModelProfile, msgs []APIMessage, res llmStreamResult, total *TurnMeta) (int, int) {
	in, out := res.PromptTokens, res.CompletionTokens
	if in <= 0 {
		in = estimateTokensFromMessages(msgs)
		total.EstimatedTokens = true
	}
	if !res.HasUsage {
		out = estimateTokensFromText(res.Content+res.Thinking, res.ToolCalls)
		total.EstimatedTokens = true
	}
	if res.TotalTokens > in+out {
		out = res.TotalTokens - in
		total.EstimatedTokens = true
	}
	total.PromptTokens += in
	total.CompletionTokens += out
	total.TotalTokens = total.PromptTokens + total.CompletionTokens
	total.CostUSD = s.estimateCostUSD(profile, total.PromptTokens, total.CompletionTokens)
	if res.HasCache {
		total.CacheInput += in
		total.CacheRead += min(in, max(0, res.CacheReadTokens))
	}
	return in, out
}
