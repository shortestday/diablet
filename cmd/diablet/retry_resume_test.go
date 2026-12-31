package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetryFailedTurn(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, bashFrame("a", "echo once >> count; echo saved-result"), "data: [DONE]\n\n")
		case 2:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "credit_balance_exhausted", 429)
		default:
			var req struct {
				Model    string
				Messages []APIMessage
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			msgs := req.Messages
			if req.Model != "backup-model" || len(msgs) != 4 || msgs[1].Role != "user" ||
				len(msgs[2].ToolCalls) != 1 || msgs[2].ToolCalls[0].ID != "a" || msgs[3].ToolCallID != "a" || !strings.Contains(fmt.Sprint(msgs[3].Content), "saved-result") {
				t.Errorf("unexpected retry payload: %+v", req)
			}
			fmt.Fprint(w, answerSSE)
		}
	})
	failed := randomHex(16)
	first := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "test", RunID: failed}, 200)
	if !strings.Contains(first, `"failed":true`) || calls.Load() != 2 {
		t.Fatal(first)
	}
	backup := s.activeModelProfile()
	backup.ID = "backup"
	s.inventory.Models = append(s.inventory.Models, backup)
	testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+m.ID, map[string]string{"provider_id": "backup", "model": "backup-model"}, 200)
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}
	meta, _ := s.getSessionMeta(m.ID)
	if meta.Pause != nil || meta.LastTurn == nil || *meta.LastTurn != (turnStatus{failed, "error"}) || meta.ProviderID != "backup" {
		t.Fatal(meta)
	}
	for _, req := range []chatRequest{{Message: "new"}, {Attachments: []string{"file"}}} {
		req.SessionID, req.ContinueFrom = m.ID, failed
		testRequest(t, s.handleChat, "POST", "/api/chat", req, 400)
	}
	retry := chatRequest{SessionID: m.ID, ContinueFrom: failed, RunID: failed}
	testRequest(t, s.handleChat, "POST", "/api/chat", retry, 409)
	retry.RunID = randomHex(16)
	events := testRequest(t, s.handleChat, "POST", "/api/chat", retry, 200)
	meta, _ = s.getSessionMeta(m.ID)
	if meta.LastTurn == nil || *meta.LastTurn != (turnStatus{retry.RunID, "done"}) || calls.Load() != 3 || strings.Contains(events, "event: tool_start") {
		t.Fatal(events)
	}
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ContinueFrom: failed}, 409)
	history, err := s.readSessionHistory(m.ID)
	if err != nil || len(history) != 4 || history[0].Role != "user" || history[0].Content != "test" ||
		history[1].Role != "assistant" || history[2].ToolCallID != "a" ||
		!strings.Contains(history[2].Content, "saved-result") || history[3].Content != "listo" {
		t.Fatal(history, err)
	}
	if b, err := os.ReadFile(filepath.Join(m.ProjectPath, "count")); err != nil || string(b) != "once\n" {
		t.Fatalf("bash executions: %q, %v", b, err)
	}
}

func TestRetryAfterHistoryChange(t *testing.T) {
	for _, action := range []string{"memory/restore", "compact", "edit", "rewind", "replace"} {
		t.Run(action, func(t *testing.T) {
			var calls atomic.Int32
			s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					fmt.Fprint(w, bashFrame("a", `sed -i s/before/edited/ "$DIABLET_MEMORY"`), "data: [DONE]\n\n")
				case 2:
					http.Error(w, "failed", 401)
				default:
					fmt.Fprint(w, answerSSE)
				}
			})
			failed := randomHex(16)
			testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "before", RunID: failed}, 200)
			if meta, _ := s.getSessionMeta(m.ID); meta.resumeID() != failed {
				t.Fatal(meta)
			}
			switch action {
			case "replace":
				path := s.sessionFilePath(m.ID)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "exit_code", "exit_CODE", 1)), 0644); err != nil {
					t.Fatal(err)
				}
			case "edit", "rewind":
				path := s.memoryPath(m.ID)
				if action == "rewind" {
					path = s.sessionFilePath(m.ID)
				}
				if err := os.WriteFile(path, []byte(`{"role":"user","content":"before"}`), 0644); err != nil {
					t.Fatal(err)
				}
			default:
				testRequest(t, s.handleSessionByID, "POST", "/api/sessions/"+m.ID+"/"+action, nil, 200)
				if meta, _ := s.getSessionMeta(m.ID); meta.LastTurn != nil || meta.Pause != nil {
					t.Fatal("history change left retry available", meta)
				}
			}
			testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ContinueFrom: failed}, 409)
			if meta, _ := s.getSessionMeta(m.ID); meta.LastTurn != nil || meta.Pause != nil {
				t.Fatal("stale continuation", meta)
			}
		})
	}
}

func TestRetryRejectsIncompleteHistory(t *testing.T) {
	s, m := chatFixture(t, http.NotFound)
	id := m.ID
	for _, msg := range []HistoryMessage{
		{},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "a"}, {ID: "b"}}},
		{Role: "tool", ToolCallID: "a"},
	} {
		if msg.Role != "" {
			if _, err := s.appendSessionHistory(id, msg); err != nil {
				t.Fatal(err)
			}
		}
		failed := randomHex(16)
		if err := s.setTurnStatus(id, &turnStatus{failed, "error"}, nil); err != nil {
			t.Fatal(err)
		}
		testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: id, ContinueFrom: failed}, 409)
	}
}

func TestDeviceCannotRetryFailedTurn(t *testing.T) {
	f := serviceTest(t, http.NotFound)
	_, key := f.issue("chat")
	auth := "Bearer " + key
	id := f.session(auth)
	f.request("POST", "/api/chat", auth, chatRequest{SessionID: id, Message: "test"}, 200)
	meta, _ := f.s.getSessionMeta(id)
	if meta.LastTurn == nil || meta.LastTurn.State != "error" {
		t.Fatal(meta)
	}
	f.request("POST", "/api/chat", auth, chatRequest{SessionID: id, ContinueFrom: meta.LastTurn.ID}, 403)
}

func TestRetryPermanentProviderErrors(t *testing.T) {
	const overflow = `{"error":{"code":"context_length_exceeded"}}`
	for _, status := range []int{500, 502} {
		if !isContextOverflowErr(&apiHTTPError{StatusCode: status, Body: overflow}) || isContextOverflowErr(&apiHTTPError{StatusCode: status, Body: "bad gateway"}) {
			t.Errorf("incorrect overflow detection for HTTP %d", status)
		}
	}
	for _, tc := range []struct {
		status int
		body   string
		retry  bool
	}{
		{502, overflow, false}, {503, overflow, false},
		{429, "credit_balance_exhausted", false}, {503, "CREDIT_BALANCE_EXHAUSTED", false},
		{429, "insufficient_quota", false}, {502, "insufficient_balance", false},
		{503, "billing_hard_limit_reached", false}, {503, "subscription_sharing_usage_limit_exceeded", false},
		{502, "bad gateway", true}, {429, "rate limit: too many tokens per minute", true}, {503, "busy", true},
	} {
		d, ok := retryDelay(&apiHTTPError{StatusCode: tc.status, Body: tc.body, RetryAfter: "1"}, 0)
		if ok != tc.retry || ok && d != time.Second || !ok && d != 0 {
			t.Errorf("HTTP %d %q: retry=%v, delay=%v", tc.status, tc.body, ok, d)
		}
	}
}
