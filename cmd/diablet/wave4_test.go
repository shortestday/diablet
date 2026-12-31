package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWave4Restart(t *testing.T) {
	var calls atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if bytes.Count(body, []byte("\"role\":\"user\"")) != 1 || !bytes.Contains(body, []byte("Result unknown")) {
			t.Errorf("no se recibió el lote recuperado: %s", body)
		}
		fmt.Fprint(w, answerSSE)
	})
	id := randomHex(16)
	if err := s.setTurnStatus(m.ID, &turnStatus{id, "running"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []HistoryMessage{
		{Role: "user", Content: "prueba"},
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "a", Type: "function", Function: FunctionCall{Name: "bash", Arguments: "{\"command\":\"touch efecto\"}"}},
			{ID: "b", Type: "function", Function: FunctionCall{Name: "bash", Arguments: "{\"command\":\"touch efecto\"}"}},
		}},
		{Role: "tool", Name: "bash", ToolCallID: "a", Content: "ya guardado"},
	} {
		if _, err := s.appendSessionHistory(m.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.initSessions(); err != nil {
			t.Fatal(err)
		}
		hist, err := s.readSessionHistory(m.ID)
		if err != nil || len(hist) != 4 || hist[2].Content != "ya guardado" || hist[3].ToolCallID != "b" || calls.Load() != 0 {
			t.Fatalf("recuperación %d: %+v, %v", i, hist, err)
		}
		data, _ := memoryJSONL(hist)
		if _, err = parseMemory(data); err != nil {
			t.Fatal(err)
		}
	}
	recovered, _ := s.getSessionMeta(m.ID)
	if recovered.Pause == nil || recovered.Pause.RunID != id || recovered.LastTurn.State != "interrupted" {
		t.Fatal(recovered)
	}
	req := chatRequest{SessionID: m.ID, ContinueFrom: id, RunID: randomHex(16)}
	// Dos pestañas reanudan la misma pausa con identificadores de turno distintos.
	status := make(chan int, 2)
	for i := 0; i < 2; i++ {
		req.RunID = randomHex(16)
		data, _ := json.Marshal(req)
		go func() {
			w := httptest.NewRecorder()
			s.handleChat(w, httptest.NewRequest("POST", "/api/chat", bytes.NewReader(data)))
			status <- w.Code
		}()
	}
	first, second := <-status, <-status
	if min(first, second) != 200 || max(first, second) != 409 {
		t.Fatalf("reanudaciones simultáneas: %d y %d", first, second)
	}
	if _, err := os.Stat(filepath.Join(m.ProjectPath, "efecto")); !os.IsNotExist(err) || calls.Load() != 1 {
		t.Fatal("se repitió la herramienta o el turno")
	}
	finished, _ := s.getSessionMeta(m.ID)
	if finished.LastTurn.State != "done" || finished.Pause != nil {
		t.Fatal(finished)
	}
	// Un corte tras la respuesta y antes de marcar el fin tampoco reabre la pausa.
	doneID := finished.LastTurn.ID
	if err := s.setTurnStatus(m.ID, &turnStatus{doneID, "running"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}
	latest, _ := s.getSessionMeta(m.ID)
	if latest.Pause != nil || latest.LastTurn.State != "done" {
		t.Fatal(latest)
	}
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, RunID: doneID, Message: "repetido"}, 409)
}

func TestWave4Intervention(t *testing.T) {
	for _, mode := range []string{"deliver", "stop", "pause", "final", "error"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			release := make(chan struct{})
			s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					<-release
					switch mode {
					case "final":
						fmt.Fprint(w, answerSSE)
					case "error":
						http.Error(w, "prueba", 400)
					default:
						second := strings.Replace(bashFrame("b", "echo segundo"), `"index":0`, `"index":1`, 1)
						fmt.Fprint(w, bashFrame("a", "echo primero"), second, "data: [DONE]\n\n")
					}
					return
				}
				var req struct{ Messages []APIMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				msgs := req.Messages
				n := len(msgs)
				if n < 4 || msgs[n-3].ToolCallID != "a" || msgs[n-2].ToolCallID != "b" ||
					msgs[n-1].Role != "user" || !strings.HasPrefix(fmt.Sprint(msgs[n-1].Content), "corrección\n") {
					t.Errorf("orden incorrecto: %+v", msgs)
				}
				fmt.Fprint(w, answerSSE)
			})
			if mode == "pause" {
				s.cfg.Chat.Steps = 1
			}
			base := chatEndpoint(t, s)
			resp := postChat(t, base, m.ID)
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			id := resp.Header.Get("X-Run-ID")
			path := "/api/sessions/" + m.ID + "/intervention"
			note := intervention{randomHex(16), randomHex(16), "retirar"}
			testRequest(t, s.handleSessionByID, "POST", path, note, 409)
			note.RunID = id
			testRequest(t, s.handleSessionByID, "POST", path, note, 204)
			testRequest(t, s.handleSessionByID, "POST", path, note, 409)
			testRequest(t, s.handleSessionByID, "DELETE", path, note, 204)
			testRequest(t, s.handleSessionByID, "DELETE", path, note, 409)
			testRequest(t, s.handleSessionByID, "POST", path, note, 409)
			note.ID, note.Message = randomHex(16), "corrección"
			testRequest(t, s.handleSessionByID, "POST", path, note, 204)
			if _, cursor := s.chatCursor(m.ID); cursor == nil || cursor.Pending == nil || *cursor.Pending != note {
				t.Fatal("la reconexión no conserva la nota pendiente")
			}
			if mode == "stop" {
				s.stopSessionRun(m.ID, id)
			}
			close(release)
			result, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			hist, _ := s.readSessionHistory(m.ID)
			meta, _ := s.getSessionMeta(m.ID)
			if mode == "deliver" {
				if len(hist) != 6 || hist[4].InterventionID != note.ID || hist[4].Content != note.Message || calls.Load() != 2 ||
					bytes.Count(result, []byte("event: intervention\n")) != 1 || !bytes.Contains(result, []byte("\"steps\":2")) {
					t.Fatalf("%+v %s", hist, result)
				}
			} else {
				if bytes.Count(result, []byte("event: intervention_cancelled\n")) != 2 || calls.Load() > 1 {
					t.Fatalf("%+v %s", hist, result)
				}
				for _, item := range hist {
					if item.InterventionID != "" {
						t.Fatal("intervención consumida fuera del turno")
					}
				}
			}
			want := map[string]string{"deliver": "done", "final": "done", "stop": "stopped", "pause": "paused", "error": "error"}[mode]
			if meta.LastTurn.State != want || meta.LastTurn.ID != id {
				t.Fatalf("estado final: %+v", meta.LastTurn)
			}
			testRequest(t, s.handleSessionByID, "POST", path, note, 409)
		})
	}
}

func TestWave4Preview(t *testing.T) {
	s := testServer(t, "")
	s.authEnabled, s.authToken = true, []byte("local-test")
	s.cfg.Port = "8989"
	cookies := httptest.NewRecorder()
	s.issueSessionCookie(cookies, httptest.NewRequest("GET", "/", nil))
	handler := s.routes().ServeHTTP
	testRequest(t, handler, "GET", "/preview/18765/", nil, 401)
	do := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/preview/"+path, nil)
		r.AddCookie(cookies.Result().Cookies()[0])
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("Proxy-Authorization", "Basic test")
		r.Header.Set("X-Forwarded-For", "test")
		r.Header.Set("Referer", "http://example.test/")
		handler(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return w
	}
	for _, port := range []string{"8080", "9222", "8989"} {
		do(port+"/", 403)
	}
	for _, bad := range []string{"80/", "0/", "-12/", "65536/", "8080", "08080/", "host/", "127.0.0.1:8080/"} {
		do(bad, 400)
	}
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range []string{"Authorization", "Proxy-Authorization", "Cookie", "X-Forwarded-For", "Referer"} {
			if r.Header.Get(name) != "" {
				t.Errorf("cabecera privada: %s", name)
			}
		}
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "/api/chat", 302)
			return
		}
		w.Header().Set("Set-Cookie", "diablet_session=wrong")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, r.RequestURI)
	}))
	defer app.Close()
	port := strings.TrimPrefix(app.URL, "http://127.0.0.1:")
	w := do(port+"/api/item%2Fname?x=a%20b", 200)
	if w.Body.String() != "/api/item%2Fname?x=a%20b" || w.Header().Get("Set-Cookie") != "" ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("%v %v", w.Header(), w.Body)
	}
	do(port+"/redir", 502)
}
