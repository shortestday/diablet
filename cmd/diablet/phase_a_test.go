package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func testServer(t testing.TB, baseURL string) *Server {
	t.Helper()
	root := t.TempDir()
	ws, models := filepath.Join(root, "work"), filepath.Join(root, "private", "models.json")
	projects := filepath.Join(root, "projects")
	s := newServer(Config{WorkspaceAbs: ws, WorkspaceDir: ws, ModelsFileAbs: models, ModelsFile: models,
		ProjectsAbs: projects, ProjectsDir: projects, PromptFile: "../../prompt.txt", PromptIntenseFile: "../../prompt-b.txt",
		APIBaseURL: baseURL, Model: "test", APIKey: "test-key"})
	t.Cleanup(s.httpClient.CloseIdleConnections)
	for _, init := range []func() error{s.ensureWorkspace, s.initModels, s.initSessions} {
		if err := init(); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func testRequest(t *testing.T, handler http.HandlerFunc, method, path string, body any, status int) string {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(method, path, bytes.NewReader(data)))
	if w.Code != status {
		t.Fatalf("%s %s: HTTP %d, esperaba %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w.Body.String()
}

func testCapture(t *testing.T, s *Server) HistoryMessage {
	t.Helper()
	var contents bytes.Buffer
	if err := png.Encode(&contents, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.mediaDir(), "test.png"), contents.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return HistoryMessage{Role: "tool", Images: []MediaAttachment{{MediaFile: "test.png", MimeType: "image/png"}}}
}

func TestVisionCountsUserTurns(t *testing.T) {
	s := testServer(t, "")
	capture := testCapture(t, s)
	var history []HistoryMessage
	for i := 1; i <= 3; i++ {
		history = append(history, HistoryMessage{Role: "user"}, capture)
		for j := 0; j < 5; j++ {
			history = append(history, HistoryMessage{Role: "assistant"}, HistoryMessage{Role: "tool"})
		}
		msgs, used := s.toAPIMessages("", history, true)
		encoded, err := json.Marshal(msgs)
		if err != nil || !used || bytes.Count(encoded, []byte("data:image/png;base64,")) != min(i, 2) {
			t.Fatalf("turno %d: imágenes incorrectas: %s", i, encoded)
		}
	}
}

func TestImageMarkerAfterTruncation(t *testing.T) {
	s := testServer(t, "")
	ctx, run, err := s.startRun("test", s.cfg.WorkspaceAbs, ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.finishRun(run)
	result := s.runBash(ctx, run, s.cfg.WorkspaceAbs, "head -c 70000 /dev/zero; printf '\\nDIABLET_IMAGE:test.png'", 5, nil, nil)
	if result.ExitCode != 0 || result.TruncatedBytes == 0 || result.ImageRefs != "DIABLET_IMAGE:test.png\n" || strings.Contains(result.Output, "DIABLET_IMAGE") {
		t.Fatalf("exit=%d, bytes truncados=%d, marcadores=%q", result.ExitCode, result.TruncatedBytes, result.ImageRefs)
	}
	testCapture(t, s)
	if imgs := s.extractBashImages(s.mediaDir(), result.ImageRefs); len(imgs) != 1 || imgs[0].MimeType != "image/png" {
		t.Fatalf("no se capturó el PNG tras truncar el texto: %v", imgs)
	}
	var markers imageMarkers
	markers.feed([]byte("texto\nDIABLET_IM"))
	markers.feed([]byte("AGE:test.png\r\n"))
	if markers.refs.String() != result.ImageRefs {
		t.Fatal("marcador partido perdido")
	}
}

func TestVisionFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		status  int
		reason  string
		calls   int32
		warn    bool
	}{
		{"normal", true, 200, "", 1, false},
		{"desactivada", false, 200, "", 1, true},
		{"rechazo", true, 400, "model does not support image inputs", 2, true},
		{"formato", true, 422, "invalid_image", 2, true},
		{"stream", true, 200, "unsupported image", 2, true},
		{"contexto", true, 400, "context length exceeded for image input", 1, false},
		{"esquema", true, 422, "invalid tool_call", 1, false},
		{"tipo", true, 400, "Invalid content type. image_url is only supported by certain models.", 2, true},
		{"eco", true, 400, `{"error":{"message":"unsupported temperature"},"input":{"type":"image_url"}}`, 1, false},
		{"parcial", true, 200, "unsupported image", 1, false},
		{"servidor", true, 500, "invalid_image", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				body, _ := io.ReadAll(r.Body)
				if bytes.Contains(body, []byte("data:image/")) != (tc.enabled && n == 1) {
					t.Errorf("imagen inesperada o ausente en petición %d", n)
				}
				if n == 1 && tc.reason != "" {
					if tc.name == "parcial" {
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"unfinished\"}]}}]}\n\n")
					}
					if tc.status == 200 {
						fmt.Fprintf(w, "data: {\"error\":{\"message\":%q}}\n\n", tc.reason)
					} else {
						http.Error(w, tc.reason, tc.status)
					}
					return
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer provider.Close()
			s := testServer(t, provider.URL)
			s.inventory.Models[0].Vision = &tc.enabled
			session := newTestSession(t, s, createSessionRequest{})
			for _, msg := range []HistoryMessage{{Role: "user", Content: "captura"}, testCapture(t, s)} {
				if _, err := s.appendSessionHistory(session.ID, msg); err != nil {
					t.Fatal(err)
				}
			}
			events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: session.ID, Message: "describe"}, 200)
			wantWarnings := 0
			if tc.warn {
				wantWarnings = 1
			}
			if calls.Load() != tc.calls || strings.Count(events, "event: vision_warning") != wantWarnings || strings.Contains(events, "event: error") != (tc.reason != "" && !tc.warn) {
				t.Fatalf("peticiones=%d, eventos=%s", calls.Load(), events)
			}
			if tc.warn {
				msgs, err := s.readSessionHistory(session.ID)
				if err != nil {
					t.Fatal(err)
				}
				last := msgs[len(msgs)-1]
				if last.Content != "ok" || last.Meta == nil || last.Meta.VisionWarning == "" {
					t.Fatal("falta la respuesta o el aviso en el historial")
				}
			}
		})
	}
}

func TestProviderKeyOrigin(t *testing.T) {
	var received, leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer other.Close()
	var authorized atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, other.URL, http.StatusFound)
			return
		}
		if r.Header.Get("Authorization") == "Bearer test-key" {
			authorized.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer origin.Close()
	s := testServer(t, origin.URL)
	probe := probeModelRequest{ID: "default", BaseURL: origin.URL + "/v1", Model: "test"}
	testRequest(t, s.handleModelsProbe, "POST", "/api/models/probe", probe, 200)
	if authorized.Load() == 0 {
		t.Fatal("la detección en el mismo origen debe conservar la clave")
	}
	probe.BaseURL = other.URL
	testRequest(t, s.handleModelsProbe, "POST", "/api/models/probe", probe, 200)
	if received.Load() == 0 || leaked.Load() != 0 {
		t.Fatal("la detección en un puerto distinto debe ser anónima")
	}
	before := received.Load()
	if resp, err := s.httpClient.Get(origin.URL + "/redirect"); err == nil {
		resp.Body.Close()
		t.Fatal("se siguió una redirección entre orígenes")
	}
	if received.Load() != before {
		t.Fatal("la redirección llegó al otro origen")
	}
	edit := saveModelRequest{ID: "default", Name: "test", BaseURL: other.URL, Model: "test"}
	testRequest(t, s.handleModels, "POST", "/api/models", edit, 400)
	if s.activeModelProfile().BaseURL != origin.URL || s.activeModelProfile().APIKey != "test-key" {
		t.Fatal("se modificó el perfil tras rechazar la edición")
	}
	edit.ClearAPIKey = true
	testRequest(t, s.handleModels, "POST", "/api/models", edit, 200)
	if s.activeModelProfile().APIKey != "" || s.activeModelProfile().BaseURL != other.URL || leaked.Load() != 0 {
		t.Fatal("se conservó o se envió la clave anterior")
	}
}

func newTestSession(t testing.TB, s *Server, req createSessionRequest) SessionMeta {
	t.Helper()
	meta, err := s.createSession(req)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestSessionSelectionAndFork(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "submodel" || r.Header.Get("Authorization") != "Bearer key-two" {
			t.Errorf("selección de sesión incorrecta en %s, modelo %q", r.URL.Path, req.Model)
		}
		calls.Add(1)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer api.Close()
	s := testServer(t, api.URL)
	vision := false
	s.inventory.Models = append(s.inventory.Models, ModelProfile{ID: "two", BaseURL: api.URL, Model: "other", APIKey: "key-two",
		AvailableModels: []DiscoveredModel{{ID: "submodel", ContextWindow: 32768, Vision: &vision}}})
	a := newTestSession(t, s, createSessionRequest{PromptMode: "intense"})
	b := newTestSession(t, s, createSessionRequest{})
	path := "/api/sessions/" + a.ID
	testRequest(t, s.handleSessionByID, "PATCH", path, map[string]string{"provider_id": "two"}, 400)
	testRequest(t, s.handleSessionByID, "PATCH", path, map[string]string{"provider_id": "two", "model": "submodel"}, 200)
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}
	meta, _ := s.getSessionMeta(a.ID)
	model, err := s.sessionProfile(meta.ProviderID, meta.Model)
	if err != nil || model.ID != "two" || model.Model != "submodel" || model.VisionEnabled() || model.ContextWindowTokens() != 32768 {
		t.Fatalf("selección persistida incorrecta: %s %s, %v", model.ID, model.Model, err)
	}
	if other, _ := s.getSessionMeta(b.ID); other.ProviderID != "default" || other.Model != "test" || s.activeModelProfile().ID != "default" || s.inventory.Models[1].Model != "other" {
		t.Fatal("cambio propagado a otro chat o proveedor")
	}
	// Una pestaña con el modelo anterior debe recargar antes de enviar el historial.
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: a.ID, ProviderID: "default", Model: "test", Message: "obsoleto"}, 409)
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: a.ID, ProjectID: "other", Message: "obsoleto"}, 409)
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: a.ID, Message: "hola"}, 200)
	var fork struct {
		Session SessionMeta
		Context SessionContextInfo
	}
	resp := testRequest(t, s.handleSessionByID, "POST", path+"/fork", map[string]int{"up_to_index": 1}, 201)
	if err := json.Unmarshal([]byte(resp), &fork); err != nil {
		t.Fatal(err)
	}
	child := fork.Session
	if child.ForkedFrom != a.ID || child.PromptMode != "intense" || child.ProviderID != "two" || child.Model != "submodel" || fork.Context.Window != 32768 {
		t.Fatalf("fork no heredó la configuración: %+v", fork)
	}
	testRequest(t, s.handleSessionByID, "POST", path+"/compact", map[string]string{"model": "test"}, 409)
	testRequest(t, s.handleSessionByID, "POST", path+"/compact", nil, 200)
	if calls.Load() != 2 {
		t.Fatalf("esperaba solo chat y compactación, llamadas=%d", calls.Load())
	}
	testRequest(t, s.handleModelsByID, "DELETE", "/api/models/two", nil, 200)
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: a.ID, Message: "sin proveedor"}, 409)
	testRequest(t, s.handleSessionByID, "POST", path+"/compact", nil, 409)
	testRequest(t, s.handleSessionByID, "GET", path, nil, 200)
	if calls.Load() != 2 {
		t.Fatal("se usó otro proveedor al borrar el seleccionado")
	}
}

func TestMissingProjectPreservesHistory(t *testing.T) {
	s := testServer(t, "")
	dir := filepath.Join(s.cfg.ProjectsAbs, "mi proyecto")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	meta := newTestSession(t, s, createSessionRequest{ProjectID: "mi proyecto"})
	if _, err := s.appendSessionHistory(meta.ID, HistoryMessage{Role: "user", Content: "previo"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-movido"); err != nil {
		t.Fatal(err)
	}
	path := "/api/sessions/" + meta.ID
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: meta.ID, Message: "nuevo", PromptMode: "intense"}, 409)
	testRequest(t, s.handleSessionByID, "POST", path+"/compact", nil, 409)
	data := testRequest(t, s.handleSessionByID, "GET", path, nil, 200)
	current, _ := s.getSessionMeta(meta.ID)
	if !strings.Contains(data, "previo") || strings.Contains(data, "nuevo") || current.ProjectID != meta.ProjectID || current.PromptMode != meta.PromptMode || s.isSessionRunning(meta.ID) {
		t.Fatalf("se modificó la sesión sin proyecto: %s", data)
	}
}

func TestPinLegacySessionOnce(t *testing.T) {
	s := testServer(t, "")
	b, err := json.Marshal(SessionsIndex{Sessions: []SessionMeta{{ID: "old", ProjectID: "workspace", PromptMode: "intense"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.sessionsIndexPath(), b, 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}
	s.inventory.Models[0].Model = "changed"
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}
	meta, ok := s.getSessionMeta("old")
	if !ok || meta.ProviderID != "default" || meta.Model != "test" || meta.PromptMode != "intense" {
		t.Fatalf("la migración no fijó la selección inicial: %+v", meta)
	}
}

func TestSharedProjectAndScoutSelection(t *testing.T) {
	s := testServer(t, "")
	meta := newTestSession(t, s, createSessionRequest{ProviderID: "default", Model: "session-model"})
	profile, err := s.sessionProfile(meta.ProviderID, meta.Model)
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := s.startRun(meta.ID, meta.ProjectPath, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer s.finishRun(run)
	testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+meta.ID, map[string]string{"provider_id": "default", "model": "other"}, 409)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(meta.ProjectPath, alias); err != nil {
		t.Fatal(err)
	}
	_, peer, err := s.startRun("peer", alias, profile)
	if err != nil {
		t.Fatal(err)
	}
	defer s.finishRun(peer)
	_, other, err := s.startRun("other", t.TempDir(), profile)
	if err != nil {
		t.Fatal(err)
	}
	defer s.finishRun(other)
	if run.sharedProject || !peer.sharedProject || other.sharedProject {
		t.Fatal("aviso de carpeta incorrecto")
	}
	run.pid = 12345 // PID simulado, sin lanzar procesos externos.
	parent := s.parentChatProfile(run.pid)
	s.clearRunPID(run)
	if parent == nil || parent.Model != "session-model" {
		t.Fatal("modelo del chat llamante perdido")
	}
	assertModel := func(requested string, p *ModelProfile, want string) {
		t.Helper()
		got, err := s.resolveScoutModel(requested, p)
		if err != nil || got.Model != want {
			t.Fatalf("scout: %s, quería %s, err=%v", got.Model, want, err)
		}
	}
	assertModel("", nil, "test")
	assertModel("", parent, "session-model")
	s.inventory.ScoutProfileID = "default"
	s.inventory.ScoutModel = "dedicated"
	assertModel("", parent, "dedicated")
	assertModel("default:explicit", parent, "explicit")
}
