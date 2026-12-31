package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultPhoenixProject = "diablet"
	phoenixSendTimeout    = 3 * time.Second
	maxTraceOutputBytes   = 16 * 1024 // 16 KB to keep SQLite compact
)

type PhoenixSpanContext struct {
	TraceID string `json:"trace_id"`
	SpanID  string `json:"span_id"`
}

type PhoenixSpan struct {
	Name          string             `json:"name"`
	SpanKind      string             `json:"span_kind"`
	Context       PhoenixSpanContext `json:"context"`
	ParentID      *string            `json:"parent_id"`
	StatusCode    string             `json:"status_code"`
	StatusMessage string             `json:"status_message,omitempty"`
	StartTime     string             `json:"start_time"`
	EndTime       string             `json:"end_time"`
	Attributes    map[string]any     `json:"attributes"`
}

type traceLink struct {
	TraceID string
	SpanID  string
}

// PhoenixTracer sends spans asynchronously (fire-and-forget) to the Arize Phoenix REST API.
// If baseURL is empty, all operations are zero-cost no-ops.
type PhoenixTracer struct {
	baseURL    string
	project    string
	endpoint   string
	httpClient *http.Client
}

func newPhoenixTracer(rawURL, project string, transport http.RoundTripper) *PhoenixTracer {
	u := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if u == "" {
		return &PhoenixTracer{}
	}
	proj := strings.TrimSpace(project)
	if proj == "" {
		proj = defaultPhoenixProject
	}
	endpointBase := u
	if sockPath, ok := parsePhoenixUnixSocket(u); ok {
		dialer := &net.Dialer{Timeout: phoenixSendTimeout}
		transport = &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
			MaxIdleConns:    4,
			IdleConnTimeout: 60 * time.Second,
		}
		endpointBase = "http://phoenix.local"
	} else if transport == nil {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		}
	}
	return &PhoenixTracer{
		baseURL:  u,
		project:  proj,
		endpoint: fmt.Sprintf("%s/v1/projects/%s/spans", endpointBase, url.PathEscape(proj)),
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   phoenixSendTimeout,
		},
	}
}

func parsePhoenixUnixSocket(raw string) (string, bool) {
	if p, ok := strings.CutPrefix(raw, "unix://"); ok && strings.HasPrefix(p, "/") {
		return p, true
	}
	if p, ok := strings.CutPrefix(raw, "unix:"); ok && strings.HasPrefix(p, "/") {
		return p, true
	}
	return "", false
}

func (t *PhoenixTracer) Enabled() bool {
	return t != nil && t.baseURL != ""
}

func (t *PhoenixTracer) SendSpansAsync(spans []PhoenixSpan) {
	if !t.Enabled() || len(spans) == 0 {
		return
	}
	cloned := make([]PhoenixSpan, len(spans))
	copy(cloned, spans)

	go func() {
		payload, err := json.Marshal(map[string]any{"data": cloned})
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), phoenixSendTimeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := t.httpClient.Do(req)
		if err != nil {
			// Silent diagnostic on server stderr only (never shown in UI or blocking chat).
			log.Printf("[phoenix] error sending %d spans to %s: %v", len(cloned), t.endpoint, err)
			return
		}
		defer resp.Body.Close()
		bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			log.Printf("[phoenix] HTTP %d error sending %d spans to %s: %s", resp.StatusCode, len(cloned), t.endpoint, strings.TrimSpace(string(bodySnippet)))
		}
	}()
}

// traceBatch buffers spans for a chat turn or scout run and flushes them on completion.
// All methods accept a nil receiver for a clean no-op when PHOENIX_URL is empty.
type traceBatch struct {
	tracer   *PhoenixTracer
	traceID  string
	rootSpan string
	parentID *string

	mu      sync.Mutex
	spans   []PhoenixSpan
	flushed bool
}

func newTraceBatch(tracer *PhoenixTracer, parent *traceLink) *traceBatch {
	if !tracer.Enabled() {
		return nil
	}
	traceID := newHexID(16) // 32 hex chars
	var parentID *string
	if parent != nil && parent.TraceID != "" {
		traceID = parent.TraceID
		if parent.SpanID != "" {
			pid := parent.SpanID
			parentID = &pid
		}
	}
	return &traceBatch{
		tracer:   tracer,
		traceID:  traceID,
		rootSpan: newHexID(8), // 16 hex chars
		parentID: parentID,
	}
}

func (b *traceBatch) TraceID() string {
	if b == nil {
		return ""
	}
	return b.traceID
}

func (b *traceBatch) RootSpanID() string {
	if b == nil {
		return ""
	}
	return b.rootSpan
}

func (b *traceBatch) NewChildSpanID() string {
	if b == nil {
		return ""
	}
	return newHexID(8)
}

func (b *traceBatch) Add(span PhoenixSpan) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.spans = append(b.spans, span)
	b.mu.Unlock()
}

func (b *traceBatch) RecordLLM(
	spanID string,
	start, end time.Time,
	modelName string,
	step int,
	res llmStreamResult,
	promptTok, completionTok int,
	callErr error,
) {
	if b == nil {
		return
	}
	if spanID == "" {
		spanID = newHexID(8)
	}
	parent := b.rootSpan
	status := "OK"
	statusMsg := ""
	if callErr != nil {
		status = "ERROR"
		statusMsg = callErr.Error()
	}

	totalTok := promptTok + completionTok
	if res.HasUsage && res.TotalTokens > 0 {
		totalTok = res.TotalTokens
	}

	outVal := res.Content
	if outVal == "" && len(res.ToolCalls) > 0 {
		var cmds []string
		for _, tc := range res.ToolCalls {
			cmds = append(cmds, fmt.Sprintf("%s(%s)", tc.Function.Name, tc.Function.Arguments))
		}
		outVal = "[tool_calls] " + strings.Join(cmds, "; ")
	}

	attrs := map[string]any{
		"openinference.span.kind":    "LLM",
		"llm.model_name":             modelName,
		"llm.token_count.prompt":     promptTok,
		"llm.token_count.completion": completionTok,
		"llm.token_count.total":      totalTok,
		"output.value":               truncateTraceText(outVal, maxTraceOutputBytes),
	}
	if res.CacheReadTokens > 0 {
		attrs["llm.token_count.prompt_details.cache_read"] = res.CacheReadTokens
	}
	meta := map[string]any{
		"step":       step,
		"tool_calls": len(res.ToolCalls),
		"has_usage":  res.HasUsage,
	}
	if strings.TrimSpace(res.Thinking) != "" {
		meta["thinking"] = truncateTraceText(res.Thinking, maxTraceOutputBytes)
	}
	attrs["metadata"] = meta

	b.Add(PhoenixSpan{
		Name:          "llm.call",
		SpanKind:      "LLM",
		Context:       PhoenixSpanContext{TraceID: b.traceID, SpanID: spanID},
		ParentID:      &parent,
		StatusCode:    status,
		StatusMessage: statusMsg,
		StartTime:     start.UTC().Format(time.RFC3339Nano),
		EndTime:       end.UTC().Format(time.RFC3339Nano),
		Attributes:    attrs,
	})
}

func (b *traceBatch) RecordBash(
	spanID string,
	start, end time.Time,
	command string,
	res bashResult,
) {
	if b == nil {
		return
	}
	if spanID == "" {
		spanID = newHexID(8)
	}
	parent := b.rootSpan
	status := "OK"
	statusMsg := ""
	if res.ExitCode != 0 || res.TimedOut || res.Killed {
		status = "ERROR"
		switch {
		case res.Killed:
			statusMsg = "killed (SIGKILL)"
		case res.TimedOut:
			statusMsg = "timeout"
		default:
			statusMsg = fmt.Sprintf("exit_code=%d", res.ExitCode)
		}
	}

	attrs := map[string]any{
		"openinference.span.kind": "TOOL",
		"tool.name":               "bash",
		"input.value":             truncateTraceText(command, maxTraceOutputBytes),
		"output.value":            truncateTraceText(res.Output, maxTraceOutputBytes),
		"metadata": map[string]any{
			"exit_code":   res.ExitCode,
			"duration_ms": res.DurationMS,
			"timed_out":   res.TimedOut,
			"killed":      res.Killed,
		},
	}

	b.Add(PhoenixSpan{
		Name:          "bash",
		SpanKind:      "TOOL",
		Context:       PhoenixSpanContext{TraceID: b.traceID, SpanID: spanID},
		ParentID:      &parent,
		StatusCode:    status,
		StatusMessage: statusMsg,
		StartTime:     start.UTC().Format(time.RFC3339Nano),
		EndTime:       end.UTC().Format(time.RFC3339Nano),
		Attributes:    attrs,
	})
}

func (b *traceBatch) FinishAgentAndFlush(
	name string,
	start, end time.Time,
	sessionID string,
	inputVal, outputVal string,
	promptSHA, projectPath, modelName string,
	extraMeta map[string]any,
	statusCode, statusMsg string,
) {
	if b == nil {
		return
	}
	if statusCode == "" {
		statusCode = "OK"
	}
	meta := map[string]any{
		"prompt_sha":   promptSHA,
		"project_path": projectPath,
	}
	if modelName != "" {
		meta["model"] = modelName
	}
	for k, v := range extraMeta {
		meta[k] = v
	}
	attrs := map[string]any{
		"openinference.span.kind": "AGENT",
		"input.value":             truncateTraceText(inputVal, maxTraceOutputBytes),
		"output.value":            truncateTraceText(outputVal, maxTraceOutputBytes),
		"metadata":                meta,
	}
	if sessionID != "" {
		attrs["session.id"] = sessionID
	}

	root := PhoenixSpan{
		Name:          name,
		SpanKind:      "AGENT",
		Context:       PhoenixSpanContext{TraceID: b.traceID, SpanID: b.rootSpan},
		ParentID:      b.parentID,
		StatusCode:    statusCode,
		StatusMessage: statusMsg,
		StartTime:     start.UTC().Format(time.RFC3339Nano),
		EndTime:       end.UTC().Format(time.RFC3339Nano),
		Attributes:    attrs,
	}

	b.mu.Lock()
	if b.flushed {
		b.mu.Unlock()
		return
	}
	b.flushed = true
	// Send root span first, followed by child spans.
	all := make([]PhoenixSpan, 0, 1+len(b.spans))
	all = append(all, root)
	all = append(all, b.spans...)
	b.mu.Unlock()

	b.tracer.SendSpansAsync(all)
}

func newHexID(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func promptSHA8(promptText string) string {
	sum := sha256.Sum256([]byte(promptText))
	return hex.EncodeToString(sum[:])[:8]
}

func truncateTraceText(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n[... truncated to 16 KB for trace ...]"
}

// ---------- Parent-child bash -> scout link via PID / SO_PEERCRED (no env vars in agent) ----------

func (s *Server) registerBashTrace(pid int, link traceLink) {
	if pid <= 0 || link.TraceID == "" || link.SpanID == "" {
		return
	}
	s.bashTraceMu.Lock()
	s.activeBashTraces[pid] = link
	s.bashTraceMu.Unlock()
}

func (s *Server) unregisterBashTrace(pid int) {
	if pid <= 0 {
		return
	}
	s.bashTraceMu.Lock()
	delete(s.activeBashTraces, pid)
	s.bashTraceMu.Unlock()
}

func (s *Server) lookupParentTraceForPID(startPID int) (traceLink, bool) {
	if startPID <= 1 || !s.tracer.Enabled() {
		return traceLink{}, false
	}
	s.bashTraceMu.Lock()
	if len(s.activeBashTraces) == 0 {
		s.bashTraceMu.Unlock()
		return traceLink{}, false
	}
	snapshot := make(map[int]traceLink, len(s.activeBashTraces))
	for k, v := range s.activeBashTraces {
		snapshot[k] = v
	}
	s.bashTraceMu.Unlock()

	visited := make(map[int]bool, 64)
	cur := startPID
	for cur > 1 && !visited[cur] {
		visited[cur] = true
		if link, ok := snapshot[cur]; ok {
			return link, true
		}
		ppid, err := readProcPPID(cur)
		if err != nil || ppid <= 1 || ppid == cur {
			break
		}
		cur = ppid
	}
	return traceLink{}, false
}
