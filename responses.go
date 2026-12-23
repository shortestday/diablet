package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- Cliente nativo OpenAI Responses API (Streaming SSE, 0 dependencias) ----------

const (
	apiStyleChatCompletions  = "chat_completions"
	apiStyleResponses        = "responses"
	maxPromptCacheKeyLen     = 64
	responsesSessionIDHeader = "session-id"
	responsesThreadIDHeader  = "thread-id"
	responsesTurnStateHeader = "x-codex-turn-state"
)

type promptCacheKeyCtxKey struct{}
type responsesTurnStateCtxKey struct{}
type responsesStepNoteCtxKey struct{}

func withResponsesStepNote(ctx context.Context, note string) context.Context {
	note = strings.TrimSpace(note)
	if note == "" {
		return ctx
	}
	return context.WithValue(ctx, responsesStepNoteCtxKey{}, note)
}

func responsesStepNoteFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(responsesStepNoteCtxKey{}).(string)
	return strings.TrimSpace(v)
}

// responsesTurnState conserva durante un único turno lógico el token opaco
// x-codex-turn-state devuelto por el servidor para mantener afinidad de réplica.
type responsesTurnState struct {
	mu    sync.Mutex
	token string
}

func (s *responsesTurnState) Get() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

func (s *responsesTurnState) Set(tok string) {
	if s == nil {
		return
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return
	}
	s.mu.Lock()
	s.token = tok
	s.mu.Unlock()
}

func (s *responsesTurnState) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.token = ""
	s.mu.Unlock()
}

func withResponsesTurnState(ctx context.Context) context.Context {
	return context.WithValue(ctx, responsesTurnStateCtxKey{}, &responsesTurnState{})
}

func responsesTurnStateFromContext(ctx context.Context) *responsesTurnState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(responsesTurnStateCtxKey{}).(*responsesTurnState)
	return st
}

func normalizePromptCacheKey(raw string) string {
	k := strings.TrimSpace(raw)
	if k == "" {
		return ""
	}
	if len(k) <= maxPromptCacheKeyLen {
		return k
	}
	sum := sha256.Sum256([]byte(k))
	return "diablet_" + hex.EncodeToString(sum[:24])
}

func withPromptCacheKey(ctx context.Context, raw string) context.Context {
	k := normalizePromptCacheKey(raw)
	if k == "" {
		return ctx
	}
	return context.WithValue(ctx, promptCacheKeyCtxKey{}, k)
}

func promptCacheKeyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(promptCacheKeyCtxKey{}).(string)
	return normalizePromptCacheKey(v)
}

func normalizeAPIStyle(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "responses":
		return apiStyleResponses
	default:
		return ""
	}
}

func (m ModelProfile) UsesResponsesAPI() bool {
	return normalizeAPIStyle(m.APIStyle) == apiStyleResponses || m.IsOpenAIOAuth()
}

func responsesEndpointURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	b = strings.TrimSuffix(b, "/chat/completions")
	if strings.HasSuffix(b, "/responses") {
		return b
	}
	return b + "/responses"
}

func bashResponsesToolDefinition() []map[string]any {
	return []map[string]any{
		{
			"type":        "function",
			"name":        "bash",
			"description": "Execute a bash command inside the active project directory in an isolated environment without access to API keys or parent credentials. Returns combined stdout and stderr along with the exit code.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Bash command to execute.",
					},
					"timeout_seconds": map[string]any{
						"type":        "integer",
						"description": "Timeout in seconds for this command (optional, default 60, max 3600).",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

func convertUserContentForResponses(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []map[string]any:
		parts := make([]map[string]any, 0, len(c))
		for _, part := range c {
			ptype, _ := part["type"].(string)
			switch ptype {
			case "text", "input_text":
				if txt, ok := part["text"].(string); ok && txt != "" {
					parts = append(parts, map[string]any{
						"type": "input_text",
						"text": txt,
					})
				}
			case "image_url", "input_image":
				var imgURL string
				switch iv := part["image_url"].(type) {
				case string:
					imgURL = iv
				case map[string]any:
					imgURL, _ = iv["url"].(string)
				case map[string]string:
					imgURL = iv["url"]
				}
				if imgURL != "" {
					parts = append(parts, map[string]any{
						"type":      "input_image",
						"image_url": imgURL,
					})
				}
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return parts
	default:
		return fmt.Sprint(content)
	}
}

type responsesReasoning struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary,omitempty"`
}

// responsesPayload mantiene los campos de enrutado al principio del JSON:
// Go serializa los campos de struct en orden de declaración (a diferencia de map),
// evitando que prompt_cache_key quede enterrado tras cientos de KB de input.
// El prompt de sistema estático va como primer mensaje developer en input (cacheable
// en GPT-6.2/6.3), mientras que instructions se reserva únicamente para la nota
// efímera por paso (dejando input 100 % append-only e inmutable).
type responsesPayload struct {
	Model          string              `json:"model"`
	Stream         bool                `json:"stream"`
	Store          bool                `json:"store"`
	PromptCacheKey string              `json:"prompt_cache_key,omitempty"`
	Input          []any               `json:"input"`
	Tools          []map[string]any    `json:"tools,omitempty"`
	ToolChoice     string              `json:"tool_choice,omitempty"`
	Reasoning      *responsesReasoning `json:"reasoning,omitempty"`
	Instructions   string              `json:"instructions,omitempty"`
}

func buildResponsesPayload(
	profile ModelProfile,
	messages []APIMessage,
	includeTools bool,
	thinkingLevel string,
	cacheKey string,
	stepNote string,
) responsesPayload {
	var sysParts []string
	for _, msg := range messages {
		if msg.Role == "system" {
			if txt := strings.TrimSpace(fmt.Sprint(msg.Content)); txt != "" {
				sysParts = append(sysParts, txt)
			}
		}
	}

	inputItems := make([]any, 0, len(messages)+1)
	if len(sysParts) > 0 {
		inputItems = append(inputItems, map[string]any{
			"role": "developer",
			"content": []map[string]any{
				{
					"type": "input_text",
					"text": strings.Join(sysParts, "\n\n"),
				},
			},
		})
	}

	for idx, msg := range messages {
		switch msg.Role {
		case "system":
			continue
		case "user":
			inputItems = append(inputItems, map[string]any{
				"role":    "user",
				"content": convertUserContentForResponses(msg.Content),
			})
		case "assistant":
			if txt, ok := msg.Content.(string); ok && txt != "" {
				inputItems = append(inputItems, map[string]any{
					"role":    "assistant",
					"content": txt,
				})
			}
			for j, tc := range msg.ToolCalls {
				callID := strings.TrimSpace(tc.ID)
				if callID == "" {
					callID = fmt.Sprintf("call_%d_%d", idx, j)
				}
				args := strings.TrimSpace(tc.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				inputItems = append(inputItems, map[string]any{
					"type":      "function_call",
					"call_id":   callID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}
		case "tool":
			callID := strings.TrimSpace(msg.ToolCallID)
			if callID == "" {
				callID = fmt.Sprintf("call_%d_0", idx)
			}
			output := ""
			if msg.Content != nil {
				if s, ok := msg.Content.(string); ok {
					output = s
				} else {
					output = fmt.Sprint(msg.Content)
				}
			}
			inputItems = append(inputItems, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  output,
			})
		}
	}

	payload := responsesPayload{
		Model:          profile.Model,
		Stream:         true,
		Store:          false,
		PromptCacheKey: normalizePromptCacheKey(cacheKey),
		Input:          inputItems,
		Instructions:   strings.TrimSpace(stepNote),
	}
	if includeTools {
		payload.Tools = bashResponsesToolDefinition()
		payload.ToolChoice = "auto"
	}
	if level := normalizeThinkingLevel(thinkingLevel); level != "" {
		payload.Reasoning = &responsesReasoning{
			Effort:  level,
			Summary: "auto",
		}
	}
	return payload
}

func (s *Server) callResponsesStreamCore(
	ctx context.Context,
	profile ModelProfile,
	messages []APIMessage,
	step int,
	includeTools bool,
	thinkingLevel string,
	onDelta func(string),
	onThinking func(string),
	authRetried bool,
) (result llmStreamResult, streamErr error) {
	cacheKey := promptCacheKeyFromContext(ctx)
	turnState := responsesTurnStateFromContext(ctx)
	stepNote := responsesStepNoteFromContext(ctx)
	payload := buildResponsesPayload(profile, messages, includeTools, thinkingLevel, cacheKey, stepNote)
	reqBody, err := json.Marshal(payload)
	if err != nil {
		return llmStreamResult{}, err
	}

	attempt, cancel := context.WithCancelCause(ctx)
	idle := time.AfterFunc(s.cfg.Chat.Idle, func() { cancel(errLLMIdle) })
	var contentBuf, thinkingBuf strings.Builder
	fcMap := make(map[string]*ToolCall)
	var fcOrder []string
	defer func() {
		idle.Stop()
		if errors.Is(context.Cause(attempt), errLLMIdle) {
			streamErr = fmt.Errorf("%w for %s", errLLMIdle, s.cfg.Chat.Idle)
		}
		cancel(nil)
		if streamErr != nil && !result.partial {
			result.Content = contentBuf.String()
			result.Thinking = thinkingBuf.String()
			result.partial = result.Content != "" || result.Thinking != "" || len(fcMap) > 0
			result.ToolCalls = nil
		}
	}()

	bearer, err := s.resolveProfileBearer(attempt, profile, false)
	if err != nil {
		return llmStreamResult{}, err
	}

	endpoint := responsesEndpointURL(profile.BaseURL)
	req, err := http.NewRequestWithContext(attempt, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return llmStreamResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cacheKey != "" {
		req.Header.Set(responsesSessionIDHeader, cacheKey)
		req.Header.Set(responsesThreadIDHeader, cacheKey)
	}
	if tok := turnState.Get(); tok != "" {
		req.Header.Set(responsesTurnStateHeader, tok)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return llmStreamResult{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized && profile.IsOpenAIOAuth() && !authRetried {
		idle.Stop()
		cancel(nil)
		turnState.Clear()
		if _, refErr := s.resolveProfileBearer(ctx, profile, true); refErr == nil {
			if fresh, ok := s.getModelProfileByID(profile.ID); ok {
				profile = fresh.withModel(profile.Model)
			}
			return s.callResponsesStreamCore(ctx, profile, messages, step, includeTools, thinkingLevel, onDelta, onThinking, true)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		safeErr := sanitizeProviderErrorText(string(errBody), bearer, profile.APIKey, profile.OAuthAccessToken, profile.OAuthRefreshToken)
		return llmStreamResult{}, &apiHTTPError{StatusCode: resp.StatusCode, Body: safeErr, RetryAfter: resp.Header.Get("Retry-After")}
	}

	if tok := strings.TrimSpace(resp.Header.Get(responsesTurnStateHeader)); tok != "" {
		turnState.Set(tok)
	}

	type responsesUsage struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		TotalTokens        int `json:"total_tokens"`
		InputTokensDetails *struct {
			CachedTokens *int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	}
	type responsesItem struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type responsesErrObj struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
		Type    string `json:"type"`
	}
	type responsesEvent struct {
		Type      string           `json:"type"`
		Delta     string           `json:"delta"`
		Text      string           `json:"text"`
		ItemID    string           `json:"item_id"`
		CallID    string           `json:"call_id"`
		Name      string           `json:"name"`
		Arguments string           `json:"arguments"`
		Item      *responsesItem   `json:"item"`
		Error     *responsesErrObj `json:"error"`
		Response  *struct {
			Status            string           `json:"status"`
			Usage             *responsesUsage  `json:"usage"`
			Error             *responsesErrObj `json:"error"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		} `json:"response"`
	}

	ensureFC := func(key string) *ToolCall {
		if key == "" {
			key = fmt.Sprintf("fc_%d", len(fcOrder))
		}
		if entry, ok := fcMap[key]; ok {
			return entry
		}
		entry := &ToolCall{Type: "function"}
		fcMap[key] = entry
		fcOrder = append(fcOrder, key)
		return entry
	}

	applyUsage := func(u *responsesUsage) {
		if u == nil || (u.InputTokens == 0 && u.OutputTokens == 0 && u.TotalTokens == 0) {
			return
		}
		result.PromptTokens = u.InputTokens
		result.CompletionTokens = u.OutputTokens
		result.TotalTokens = u.TotalTokens
		if result.TotalTokens == 0 {
			result.TotalTokens = result.PromptTokens + result.CompletionTokens
		}
		if u.InputTokensDetails != nil && u.InputTokensDetails.CachedTokens != nil {
			result.HasCache = true
			result.CacheReadTokens = *u.InputTokensDetails.CachedTokens
		}
		result.HasUsage = true
	}

	finished := false
	totalAccum := 0
	reader := bufio.NewReader(resp.Body)
	for {
		line, readErr := readBoundedLine(reader, maxSSELineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return result, readErr
		}
		if len(line) == 0 && readErr != nil {
			if finished {
				break
			}
			return result, fmt.Errorf("incomplete provider stream: %w", io.ErrUnexpectedEOF)
		}
		raw, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		data := strings.TrimSpace(raw)
		if !ok || data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var ev responsesEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return result, fmt.Errorf("invalid SSE event from provider: %w", err)
		}

		switch ev.Type {
		case "response.output_text.delta":
			if ev.Delta != "" {
				totalAccum += len(ev.Delta)
				if totalAccum > maxLLMResponseBytes {
					return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
				}
				idle.Reset(s.cfg.Chat.Idle)
				contentBuf.WriteString(ev.Delta)
				if onDelta != nil {
					onDelta(ev.Delta)
				}
			}
		case "response.output_text.done":
			// Solo usar como respaldo si no llegaron deltas previos.
			if contentBuf.Len() == 0 && ev.Text != "" {
				totalAccum += len(ev.Text)
				if totalAccum > maxLLMResponseBytes {
					return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
				}
				idle.Reset(s.cfg.Chat.Idle)
				contentBuf.WriteString(ev.Text)
				if onDelta != nil {
					onDelta(ev.Text)
				}
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if ev.Delta != "" {
				totalAccum += len(ev.Delta)
				if totalAccum > maxLLMResponseBytes {
					return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
				}
				idle.Reset(s.cfg.Chat.Idle)
				thinkingBuf.WriteString(ev.Delta)
				if onThinking != nil {
					onThinking(ev.Delta)
				}
			}
		case "response.output_item.added":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				idle.Reset(s.cfg.Chat.Idle)
				key := ev.Item.ID
				if key == "" {
					key = ev.Item.CallID
				}
				entry := ensureFC(key)
				if ev.Item.CallID != "" {
					entry.ID = ev.Item.CallID
				}
				if ev.Item.Name != "" {
					entry.Function.Name = ev.Item.Name
				}
				if ev.Item.Arguments != "" && entry.Function.Arguments == "" {
					entry.Function.Arguments = ev.Item.Arguments
				}
			}
		case "response.function_call_arguments.delta":
			if ev.Delta != "" {
				totalAccum += len(ev.Delta)
				if totalAccum > maxLLMResponseBytes {
					return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
				}
				idle.Reset(s.cfg.Chat.Idle)
				key := ev.ItemID
				if key == "" {
					key = ev.CallID
				}
				entry := ensureFC(key)
				if ev.CallID != "" && entry.ID == "" {
					entry.ID = ev.CallID
				}
				if ev.Name != "" && entry.Function.Name == "" {
					entry.Function.Name = ev.Name
				}
				entry.Function.Arguments += ev.Delta
			}
		case "response.function_call_arguments.done":
			key := ev.ItemID
			if key == "" {
				key = ev.CallID
			}
			entry := ensureFC(key)
			if ev.CallID != "" && entry.ID == "" {
				entry.ID = ev.CallID
			}
			if ev.Name != "" && entry.Function.Name == "" {
				entry.Function.Name = ev.Name
			}
			if ev.Arguments != "" {
				entry.Function.Arguments = ev.Arguments
			}
		case "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				key := ev.Item.ID
				if key == "" {
					key = ev.Item.CallID
				}
				entry := ensureFC(key)
				if ev.Item.CallID != "" {
					entry.ID = ev.Item.CallID
				}
				if ev.Item.Name != "" {
					entry.Function.Name = ev.Item.Name
				}
				if ev.Item.Arguments != "" {
					entry.Function.Arguments = ev.Item.Arguments
				}
			}
		case "response.completed":
			finished = true
			if ev.Response != nil {
				applyUsage(ev.Response.Usage)
			}
		case "response.incomplete":
			finished = true
			reason := ""
			if ev.Response != nil {
				applyUsage(ev.Response.Usage)
				if ev.Response.IncompleteDetails != nil {
					reason = strings.TrimSpace(ev.Response.IncompleteDetails.Reason)
				}
			}
			if reason == "max_output_tokens" || reason == "" {
				result.TruncatedLength = true
			} else {
				return result, fmt.Errorf("provider interrupted response (%s)", reason)
			}
		case "response.failed", "error":
			errObj := ev.Error
			if errObj == nil && ev.Response != nil {
				errObj = ev.Response.Error
			}
			msg := "provider error in Responses API"
			codeStr := ""
			if errObj != nil {
				if errObj.Message != "" {
					msg = errObj.Message
				}
				if errObj.Code != nil {
					codeStr = strings.TrimSpace(fmt.Sprint(errObj.Code))
					if codeStr != "" {
						msg = strings.TrimSpace(codeStr + " " + msg)
					}
				}
			}
			result.Content = contentBuf.String()
			result.Thinking = thinkingBuf.String()
			if result.Content != "" || result.Thinking != "" || len(fcMap) > 0 {
				return result, fmt.Errorf("provider error after partial response: %s", msg)
			}
			if codeNum, err := strconv.Atoi(codeStr); err == nil && temporaryStatus(codeNum) {
				return result, &apiHTTPError{StatusCode: codeNum, Body: msg}
			}
			return result, &apiHTTPError{StatusCode: resp.StatusCode, Body: msg}
		}

		if readErr != nil {
			if finished {
				break
			}
			return result, fmt.Errorf("incomplete provider stream: %w", io.ErrUnexpectedEOF)
		}
	}

	result.Content = contentBuf.String()
	result.Thinking = thinkingBuf.String()
	if len(fcOrder) > 0 {
		result.ToolCalls = make([]ToolCall, 0, len(fcOrder))
		for i, k := range fcOrder {
			tc := *fcMap[k]
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d_%d", step, i)
			}
			if tc.Type == "" {
				tc.Type = "function"
			}
			result.ToolCalls = append(result.ToolCalls, tc)
		}
	}
	return result, nil
}
