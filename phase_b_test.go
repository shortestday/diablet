package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const answerSSE = "data: {\"choices\":[{\"delta\":{\"content\":\"listo\"}}]}\n\ndata: [DONE]\n\n"

func bashFrame(id, command string) string {
	args, _ := json.Marshal(bashArgs{Command: command})
	return fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"function":{"name":"bash","arguments":%q}}]}}]}`+"\n\n", id, string(args))
}

func chatFixture(t *testing.T, handler http.HandlerFunc) (*Server, SessionMeta) {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	s := testServer(t, api.URL)
	return s, newTestSession(t, s, createSessionRequest{})
}

func chatEndpoint(t *testing.T, s *Server) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/chat", s.handleChat)
	mux.HandleFunc("/api/sessions/", s.handleSessionByID)
	app := httptest.NewServer(mux)
	t.Cleanup(app.Close)
	return app.URL
}

func postChat(t *testing.T, base, id string) *http.Response {
	t.Helper()
	body, _ := json.Marshal(chatRequest{SessionID: id, Message: "prueba"})
	r, err := (&http.Client{Timeout: 6 * time.Second}).Post(base+"/api/chat", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Body.Close() })
	if r.StatusCode != 200 || r.Header.Get("X-Run-ID") == "" || r.Header.Get("X-Session-ID") != id {
		t.Fatalf("HTTP %s, %v", r.Status, r.Header)
	}
	return r
}

func readUntil(t *testing.T, r io.Reader, event string) int {
	t.Helper()
	sc := bufio.NewScanner(r)
	seq := 0
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "id: "); ok {
			seq, _ = strconv.Atoi(v)
		}
		if sc.Text() == "event: "+event && seq > 0 {
			return seq
		}
	}
	t.Fatalf("no se recibió %s: %v", event, sc.Err())
	return 0
}

func TestBrowserDisconnectAndReplay(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			fmt.Fprint(w, bashFrame("a", "echo uno >> cuenta; echo inicio; while [ ! -f seguir ]; do sleep 0.02; done; echo fin"), "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, answerSSE)
	})
	base := chatEndpoint(t, s)
	resp := postChat(t, base, m.ID)
	runID := resp.Header.Get("X-Run-ID")
	seq := readUntil(t, resp.Body, "tool_output")
	resp.Body.Close()
	defer s.stopSessionRun(m.ID, runID)
	path := "/api/sessions/" + m.ID
	var snapshot struct {
		Active  *streamCursor `json:"active_turn"`
		Running bool
	}
	data := testRequest(t, s.handleSessionByID, "GET", path, nil, 200)
	if err := json.Unmarshal([]byte(data), &snapshot); err != nil || !snapshot.Running || snapshot.Active == nil || snapshot.Active.ID != runID || snapshot.Active.HistoryLen != 1 {
		t.Fatalf("instantánea: %s", data)
	}
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "duplicado"}, 409)
	url := path + "/stream?run_id=" + runID
	// Un segundo lector vuelve al mismo proceso usando el cursor de la conexión cortada.
	req, _ := http.NewRequest("GET", base+url, nil)
	req.Header.Set("Last-Event-ID", strconv.Itoa(seq))
	resumed, err := (&http.Client{Timeout: 6 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Body.Close()
	if err := os.WriteFile(filepath.Join(m.ProjectPath, "seguir"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	tail, err := io.ReadAll(resumed.Body)
	if err != nil || !bytes.HasPrefix(tail, []byte(fmt.Sprintf("id: %d\n", seq+1))) || bytes.Contains(tail, []byte("inicio")) || !bytes.Contains(tail, []byte("listo")) {
		t.Fatalf("recuperación: %s %v", tail, err)
	}
	all := testRequest(t, s.handleSessionByID, "GET", url, nil, 200)
	if strings.Count(all, "event: tool_start\n") != 1 || strings.Count(all, "event: turn_done\n") != 1 || !strings.HasSuffix(all, string(tail)) {
		t.Fatal(all)
	}
	if replay := testRequest(t, s.handleSessionByID, "GET", url+"&after="+strconv.Itoa(seq), nil, 200); replay != string(tail) {
		t.Fatalf("replay diferente: %s", replay)
	}
	b, err := os.ReadFile(filepath.Join(m.ProjectPath, "cuenta"))
	hist, _ := s.readSessionHistory(m.ID)
	if err != nil || string(b) != "uno\n" || len(hist) != 4 || calls.Load() != 2 || s.isSessionRunning(m.ID) {
		t.Fatalf("Bash %q, historial %d, llamadas %d", b, len(hist), calls.Load())
	}
	testRequest(t, s.handleSessionByID, "GET", url+"&after=-1", nil, 400)
	testRequest(t, s.handleSessionByID, "GET", url+"&after=999", nil, 410)
	testRequest(t, s.handleSessionByID, "GET", "/api/sessions/otra/stream?run_id="+runID, nil, 410)
	testRequest(t, s.handleSessionByID, "DELETE", path, nil, 200)
	testRequest(t, s.handleSessionByID, "GET", url, nil, 410)
}

func TestPauseContinueOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits chatLimits
		reason string
	}{
		{"pasos", chatLimits{Steps: 1}, "Step"},
		{"tokens", chatLimits{Steps: 10, Tokens: 22}, "Token"},
		{"coste", chatLimits{Steps: 10, CostUSD: 0.00001}, "USD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					fmt.Fprint(w, bashFrame("a", "echo uno >> cuenta"), `data: {"usage":{"prompt_tokens":20,"completion_tokens":2}}`+"\n\ndata: [DONE]\n\n")
					return
				}
				body, _ := io.ReadAll(r.Body)
				if bytes.Count(body, []byte(`"role":"user"`)) != 1 || !bytes.Contains(body, []byte(`"tool_call_id":"a"`)) {
					t.Errorf("continuación sin historial original: %s", body)
				}
				fmt.Fprint(w, answerSSE)
			})
			tc.limits.Idle = time.Second
			s.cfg.Chat = tc.limits
			price := 1.
			s.inventory.Models[0].InputCostPer1M = &price
			events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "prueba"}, 200)
			if !strings.Contains(events, "event: paused") || strings.Contains(events, "event: error") || s.isSessionRunning(m.ID) {
				t.Fatal(events)
			}
			if err := s.initSessions(); err != nil {
				t.Fatal(err)
			}
			paused, _ := s.getSessionMeta(m.ID)
			if paused.Pause == nil || !strings.Contains(paused.Pause.PauseReason, tc.reason) || paused.Pause.TotalTokens != 22 || paused.Pause.BashCalls != 1 {
				t.Fatal(events)
			}
			req := chatRequest{SessionID: m.ID, ContinueFrom: paused.Pause.RunID}
			testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ContinueFrom: "caducado"}, 409)
			testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ContinueFrom: req.ContinueFrom, Message: "otro"}, 400)
			next := testRequest(t, s.handleChat, "POST", "/api/chat", req, 200)
			testRequest(t, s.handleChat, "POST", "/api/chat", req, 409)
			latest, _ := s.getSessionMeta(m.ID)
			hist, _ := s.readSessionHistory(m.ID)
			b, _ := os.ReadFile(filepath.Join(m.ProjectPath, "cuenta"))
			if latest.Pause != nil || calls.Load() != 2 || len(hist) != 4 || string(b) != "uno\n" || !strings.Contains(next, "listo") || strings.Contains(next, "event: paused") {
				t.Fatal(next)
			}
		})
	}
}

func TestSelectiveStopAndTimeBudget(t *testing.T) {
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, bashFrame("slow", "echo inicio; sleep 20; touch tarde"), "data: [DONE]\n\n")
	})
	other := newTestSession(t, s, createSessionRequest{})
	s.cfg.Chat.Duration = 900 * time.Millisecond
	base := chatEndpoint(t, s)
	first := postChat(t, base, m.ID)
	second := postChat(t, base, other.ID)
	defer s.stopSessionRun(m.ID, "")
	defer s.stopSessionRun(other.ID, "")
	readUntil(t, first.Body, "tool_output")
	readUntil(t, second.Body, "tool_output")
	first.Body.Close()
	testRequest(t, s.handleStop, "POST", "/api/stop", nil, 400)
	wrong := testRequest(t, s.handleStop, "POST", "/api/stop", map[string]string{"session_id": m.ID, "run_id": second.Header.Get("X-Run-ID")}, 200)
	if !strings.Contains(wrong, `"stopped":false`) {
		t.Fatal(wrong)
	}
	id := first.Header.Get("X-Run-ID")
	stopped := testRequest(t, s.handleStop, "POST", "/api/stop", map[string]string{"session_id": m.ID, "run_id": id}, 200)
	replay := testRequest(t, s.handleSessionByID, "GET", "/api/sessions/"+m.ID+"/stream?run_id="+id, nil, 200)
	if !strings.Contains(stopped, `"stopped":true`) || !strings.Contains(replay, "event: stopped") || strings.Contains(replay, "event: paused") || !s.isSessionRunning(other.ID) {
		t.Fatal(replay)
	}
	rest, err := io.ReadAll(second.Body)
	hist, _ := s.readSessionHistory(other.ID)
	if err != nil || !bytes.Contains(rest, []byte("event: paused")) || bytes.Contains(rest, []byte("event: stopped")) || len(hist) != 3 || !strings.Contains(hist[2].Content, "TIME_BUDGET") || s.isRunning() {
		t.Fatalf("%v %s", err, rest)
	}
}

func TestInterruptedProviderNeverExecutes(t *testing.T) {
	frame := bashFrame("a", "touch efecto")
	for _, tc := range []struct {
		name, sse string
		stall     bool
	}{
		{"eof", frame, false},
		{"heartbeat", frame, true},
		{"parcial", frame + "data: {\"error\":{\"code\":503}}\n\n", false},
		{"corrupto", frame + "data: {\n\ndata: [DONE]\n\n", false},
		{"truncado", frame + `data: {"choices":[{"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n", false},
		{"id duplicado", frame + strings.Replace(frame, `"index":0`, `"index":1`, 1) + "data: [DONE]\n\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				fmt.Fprint(w, tc.sse)
				if tc.stall {
					for {
						fmt.Fprint(w, ": latido\n\ndata: {\"choices\":[]}\n\n")
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
							return
						case <-time.After(5 * time.Millisecond):
						}
					}
				}
			})
			s.cfg.Chat.Idle = 150 * time.Millisecond
			s.cfg.Chat.Duration = time.Second
			events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "prueba"}, 200)
			hist, _ := s.readSessionHistory(m.ID)
			if _, err := os.Stat(filepath.Join(m.ProjectPath, "efecto")); !os.IsNotExist(err) || calls.Load() != 1 || len(hist) != 1 || !strings.Contains(events, "event: error") || strings.Contains(events, "event: retry") || strings.Contains(events, "event: tool_start") {
				t.Fatal(events)
			}
		})
	}
}

func TestTransientRetryAfterBash(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, bashFrame("a", "echo uno >> cuenta"), "data: [DONE]\n\n")
		case 2:
			http.Error(w, "ocupado", 503)
		default:
			fmt.Fprint(w, answerSSE)
		}
	})
	events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "prueba"}, 200)
	b, _ := os.ReadFile(filepath.Join(m.ProjectPath, "cuenta"))
	if calls.Load() != 3 || string(b) != "uno\n" || strings.Count(events, "event: retry") != 1 || !strings.Contains(events, "listo") {
		t.Fatal(events)
	}
	if d, ok := retryDelay(&apiHTTPError{StatusCode: 429, RetryAfter: "3"}, 0); !ok || d != 3*time.Second {
		t.Fatal(d)
	}
	if _, ok := retryDelay(&apiHTTPError{StatusCode: 401}, 0); ok {
		t.Fatal("no reintentar errores de autenticación")
	}
}

func TestStopDuringRetry(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "10")
		http.Error(w, "ocupado", 429)
	})
	resp := postChat(t, chatEndpoint(t, s), m.ID)
	defer s.stopSessionRun(m.ID, "")
	readUntil(t, resp.Body, "retry")
	testRequest(t, s.handleStop, "POST", "/api/stop", map[string]string{"session_id": m.ID}, 200)
	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Contains(rest, []byte("event: stopped")) || calls.Load() != 1 {
		t.Fatalf("%v %s", err, rest)
	}
}

func TestClientRunIDAndEviction(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, answerSSE)
	})
	req := chatRequest{Message: "prueba", SessionID: m.ID, RunID: "inventado"}
	testRequest(t, s.handleChat, "POST", "/api/chat", req, 400)
	req.RunID = randomHex(16)
	events := testRequest(t, s.handleChat, "POST", "/api/chat", req, 200)
	testRequest(t, s.handleChat, "POST", "/api/chat", req, 409)
	url := "/api/sessions/" + m.ID + "/stream?run_id=" + req.RunID
	if got := testRequest(t, s.handleSessionByID, "GET", url, nil, 200); got != events || calls.Load() != 1 {
		t.Fatal(got)
	}
	for i := 0; i < maxRecentStreams; i++ {
		req.RunID = randomHex(16)
		testRequest(t, s.handleChat, "POST", "/api/chat", req, 200)
	}
	testRequest(t, s.handleSessionByID, "GET", url, nil, 410)
	hist, _ := s.readSessionHistory(m.ID)
	if len(hist) != 2*(maxRecentStreams+1) {
		t.Fatalf("historial: %d mensajes", len(hist))
	}
}

func TestReplayGapAndCheckpoint(t *testing.T) {
	s := testServer(t, "")
	m := newTestSession(t, s, createSessionRequest{})
	_, run, err := s.startRun(m.ID, m.ProjectPath, ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	st := s.attachStream(run, "", 1)
	chunk := strings.Repeat("x", maxLiveStreamBytes)
	for i := 0; i < maxReplayBytes/maxLiveStreamBytes+1; i++ {
		st.emit("tool_output", map[string]string{"text": chunk})
	}
	url := "/api/sessions/" + m.ID + "/stream?run_id=" + st.id
	testRequest(t, s.handleSessionByID, "GET", url, nil, 410)
	if running, cursor := s.chatCursor(m.ID); !running || cursor != nil {
		t.Fatal("cursor de reproducción incompleto")
	}
	st.checkpoint(3)
	st.emit("delta", map[string]string{"text": "listo"})
	_, cursor := s.chatCursor(m.ID)
	s.finishChat(run, TurnMeta{})
	if cursor == nil || cursor.HistoryLen != 3 || cursor.After == 0 {
		t.Fatal("sin punto de recuperación")
	}
	text := testRequest(t, s.handleSessionByID, "GET", url+"&after="+strconv.Itoa(cursor.After), nil, 200)
	if strings.Contains(text, "tool_output") || !strings.Contains(text, "listo") || !strings.Contains(text, "turn_done") {
		t.Fatal("se repitieron eventos ya consolidados")
	}
}

func TestIdleBeforeAnyContent(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case 2:
			fmt.Fprint(w, ": latido\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		default:
			fmt.Fprint(w, answerSSE)
		}
	})
	s.cfg.Chat.Idle = 150 * time.Millisecond
	events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "prueba"}, 200)
	if strings.Count(events, "event: retry") != 2 || calls.Load() != 3 || !strings.Contains(events, "listo") {
		t.Fatal(events)
	}
}

type chatTestTransport func(*http.Request) (*http.Response, error)

func (fn chatTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestZaiToolStreaming(t *testing.T) {
	for _, tc := range []struct {
		name         string
		baseURL      string
		streamTool   bool
		firstStatus  int
		firstErrBody string
		wantRequests int
		wantErr      bool
	}{
		{"Z.ai", "https://api.z.ai/api/coding/paas/v4", true, 200, "", 1, false},
		{"Z.ai rejects tool_stream", "https://api.z.ai/api/paas/v4", true, 400, `{"error":{"message":"tool_stream is unsupported"}}`, 2, false},
		{"Z.ai generic 400 on tool_stream", "https://api.z.ai/api/paas/v4", true, 400, `{"error":{"code":"1210","message":"The API calling parameters are incorrect"}}`, 2, false},
		{"Z.ai context overflow skips tool_stream retry", "https://api.z.ai/api/coding/paas/v4", true, 400, `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`, 1, true},
		{"other provider", "https://api.z.ai.example/v1", false, 200, "", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(Config{})
			requests := 0
			s.httpClient.Transport = chatTestTransport(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				requests++
				var payload map[string]any
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				_, hasToolStream := payload["tool_stream"]
				if (hasToolStream != (tc.streamTool && requests == 1)) || (hasToolStream && payload["tool_stream"] != true) {
					t.Fatalf("request %d: unexpected tool_stream: %v", requests, payload["tool_stream"])
				}
				if _, hasStreamOpts := payload["stream_options"]; !hasStreamOpts {
					t.Fatalf("request %d: expected stream_options to be preserved", requests)
				}
				if tc.firstStatus != 200 && requests == 1 {
					return &http.Response{StatusCode: tc.firstStatus, Body: io.NopCloser(strings.NewReader(tc.firstErrBody))}, nil
				}
				body := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"report","function":{"name":"bash","arguments":"{\"command\":\"write "}}]}}]}` + "\n\n" +
					`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"report\"}"}}]}}]}` + "\n\n" +
					`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			res, err := s.callLLMStream(context.Background(), ModelProfile{BaseURL: tc.baseURL, Model: "glm-5.4"}, nil, 1, "", false, nil, nil)
			if requests != tc.wantRequests {
				t.Fatalf("unexpected number of requests: got %d, want %d", requests, tc.wantRequests)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(res.ToolCalls) != 1 || res.ToolCalls[0].ID != "report" || res.ToolCalls[0].Function.Name != "bash" || res.ToolCalls[0].Function.Arguments != `{"command":"write report"}` {
				t.Fatalf("unexpected tool calls: %+v", res.ToolCalls)
			}
		})
	}
}

func TestChatLimitsEnv(t *testing.T) {
	for _, k := range []string{"CHAT_MAX_STEPS", "CHAT_MAX_SECONDS", "CHAT_MAX_TOKENS", "CHAT_MAX_COST_USD", "LLM_IDLE_SECONDS"} {
		t.Setenv(k, "")
	}
	if got, err := loadChatLimits(); err != nil || got != (chatLimits{Steps: 100, Idle: 120 * time.Second}) {
		t.Fatalf("valores por defecto: %+v, %v", got, err)
	}
	for k, raw := range map[string]string{"CHAT_MAX_STEPS": "0", "CHAT_MAX_SECONDS": "-1", "CHAT_MAX_TOKENS": "dos", "CHAT_MAX_COST_USD": "NaN", "LLM_IDLE_SECONDS": "0"} {
		t.Setenv(k, raw)
		if _, err := loadChatLimits(); err == nil || !strings.Contains(err.Error(), k) {
			t.Fatalf("no se rechazó %s=%s: %v", k, raw, err)
		}
		t.Setenv(k, "")
	}
	t.Setenv("CHAT_MAX_STEPS", "250")
	t.Setenv("CHAT_MAX_SECONDS", "900")
	t.Setenv("CHAT_MAX_TOKENS", "1000000")
	t.Setenv("CHAT_MAX_COST_USD", "0.25")
	t.Setenv("LLM_IDLE_SECONDS", "60")
	if got, err := loadChatLimits(); err != nil || got != (chatLimits{Steps: 250, Duration: 15 * time.Minute, Tokens: 1000000, CostUSD: 0.25, Idle: time.Minute}) {
		t.Fatalf("límites: %+v, %v", got, err)
	}
}

func TestProviderReplaysPreviousTool(t *testing.T) {
	for _, mode := range []string{"continuar", "reintento"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 2 && mode == "reintento" {
					http.Error(w, "ocupado", 503)
					return
				}
				fmt.Fprint(w, bashFrame("mismo-id", "echo uno >> cuenta"), "data: [DONE]\n\n")
			})
			s.cfg.Chat.Steps = 2
			if mode == "continuar" {
				s.cfg.Chat.Steps = 1
			}
			events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "prueba"}, 200)
			if mode == "continuar" {
				meta, _ := s.getSessionMeta(m.ID)
				if meta.Pause == nil {
					t.Fatal(events)
				}
				events += testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ContinueFrom: meta.Pause.RunID}, 200)
			}
			b, _ := os.ReadFile(filepath.Join(m.ProjectPath, "cuenta"))
			hist, _ := s.readSessionHistory(m.ID)
			if string(b) != "uno\n" || len(hist) != 3 || strings.Count(events, "event: tool_start\n") != 1 || !strings.Contains(events, "event: error") {
				t.Fatal(events)
			}
		})
	}
}

func TestStopProviderRequest(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(4 * time.Second):
		}
	})
	resp := postChat(t, chatEndpoint(t, s), m.ID)
	defer s.stopSessionRun(m.ID, "")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("el proveedor no recibió la petición")
	}
	testRequest(t, s.handleStop, "POST", "/api/stop", map[string]string{"session_id": m.ID, "run_id": resp.Header.Get("X-Run-ID")}, 200)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("STOP no canceló la petición al proveedor")
	}
	out, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Contains(out, []byte("event: stopped")) || bytes.Contains(out, []byte("event: retry")) || s.isSessionRunning(m.ID) {
		t.Fatalf("%v %s", err, out)
	}
}
