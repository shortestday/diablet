package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type deviceTest struct {
	t     *testing.T
	s     *Server
	mux   http.Handler
	admin string
}

func serviceTest(t *testing.T, provider http.HandlerFunc) *deviceTest {
	t.Helper()
	api := httptest.NewServer(provider)
	t.Cleanup(api.Close)
	s := testServer(t, api.URL)
	s.cfg.AuthTokenFileAbs = filepath.Join(filepath.Dir(s.cfg.ModelsFileAbs), "auth.token")
	if err := s.initAuth(); err != nil {
		t.Fatal(err)
	}
	f := &deviceTest{t: t, s: s, mux: s.routes()}
	f.admin = f.login(string(s.authToken))
	return f
}

func (f *deviceTest) request(method, path, auth string, body any, code int) *httptest.ResponseRecorder {
	f.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	if strings.HasPrefix(auth, "Bearer ") {
		r.Header.Set("Authorization", auth)
	} else if auth != "" {
		r.Header.Set("Cookie", auth)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	if rec.Code != code {
		f.t.Fatalf("%s %s: %d, esperaba %d", method, path, rec.Code, code)
	}
	return rec
}

func (f *deviceTest) login(key string) string {
	rec := f.request("POST", "/api/auth/login", "", map[string]string{"token": key}, 200)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].Name != sessionCookieName {
		f.t.Fatal("falta cookie de sesión")
	}
	return cookies[0].Name + "=" + cookies[0].Value
}

func (f *deviceTest) issue(scope string) (string, string) {
	rec := f.request("POST", "/api/devices", f.admin, map[string]string{"name": "cliente", "project_id": "workspace", "scope": scope}, 201)
	var got struct {
		Device deviceInfo
		Token  string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Device.ID == "" || got.Token == "" || rec.Header().Get("Cache-Control") != "no-store" {
		f.t.Fatal("alta inválida")
	}
	return got.Device.ID, got.Token
}

func (f *deviceTest) session(auth string) string {
	rec := f.request("POST", "/api/sessions", auth, map[string]string{"project_id": "workspace", "title": "del cliente"}, 201)
	var got struct{ Session SessionMeta }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Session.ID == "" || got.Session.Model != "" || strings.Contains(rec.Body.String(), "sessions") {
		f.t.Fatal("respuesta de alta")
	}
	return got.Session.ID
}

func TestDevicePermissions(t *testing.T) {
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, answerSSE) })
	owner := newTestSession(t, f.s, createSessionRequest{Title: "privado"})
	_, key := f.issue("chat")
	cookie := f.login(key)
	sid := f.session(cookie)
	_, other := f.issue("chat")
	otherID := f.session("Bearer " + other)
	for _, auth := range []string{"Bearer " + key, cookie} {
		for _, url := range []string{"/api/models", "/api/config", "/api/devices", "/api/projects", "/api/scout/runs", "/api/git", "/api/sessions/search", "/api/stats", "/api/history", "/api/media/test", "/preview/9999/", "/api/desktop/status"} {
			f.request("GET", url, auth, nil, 401)
		}
		f.request("POST", "/api/scout", auth, nil, 401)
		f.request("POST", "/api/devices", auth, nil, 401)
		f.request("POST", "/api/sessions/import", auth, nil, 401)
		for _, route := range []string{"context", "export", "fork", "stream", "compact", "intervention"} {
			f.request("GET", "/api/sessions/"+sid+"/"+route, auth, nil, 403)
		}
		f.request("PATCH", "/api/sessions/"+sid, auth, nil, 403)
		f.request("DELETE", "/api/sessions/"+sid, auth, nil, 403)
		for _, foreign := range []string{owner.ID, otherID} {
			f.request("GET", "/api/sessions/"+foreign, auth, nil, 404)
			f.request("POST", "/api/chat", auth, chatRequest{Message: "prueba", SessionID: foreign}, 404)
			f.request("POST", "/api/stop", auth, map[string]string{"session_id": foreign}, 404)
		}
		list := f.request("GET", "/api/sessions", auth, nil, 200).Body.String()
		if !strings.Contains(list, sid) || strings.Contains(list, owner.ID) || strings.Contains(list, otherID) || strings.Contains(list, "provider_id") {
			t.Fatal("filtrado de sesiones")
		}
		f.request("POST", "/api/sessions", auth, map[string]string{"project_id": "otro"}, 403)
		f.request("POST", "/api/sessions", auth, map[string]string{"model": "otro"}, 400)
		f.request("POST", "/api/chat", auth, chatRequest{SessionID: sid, Message: "prueba", Model: "otro"}, 403)
		f.request("POST", "/api/chat", auth, chatRequest{SessionID: sid, Message: "prueba", ProjectID: "otro"}, 403)
		f.request("POST", "/api/chat", auth, chatRequest{SessionID: sid, Attachments: []string{"uploads/otro.png"}}, 403)
		answer := f.request("POST", "/api/chat", auth, chatRequest{SessionID: sid, Message: "hola"}, 200).Body.String()
		if !strings.Contains(answer, "listo") || !strings.Contains(answer, "turn_done") || strings.Contains(answer, "model") {
			t.Fatal("respuesta SSE incorrecta")
		}
		history := f.request("GET", "/api/sessions/"+sid, auth, nil, 200).Body.String()
		if !strings.Contains(history, "listo") || strings.Contains(history, "model") || strings.Contains(history, "_meta") {
			t.Fatal("historial de dispositivo")
		}
	}
}

func TestDeviceRevocation(t *testing.T) {
	f := serviceTest(t, http.NotFound)
	id, key := f.issue("chat")
	_, other := f.issue("chat")
	cookie := f.login(key)
	sid := f.session(cookie)
	reg := f.s.devicesPath()
	raw, err := os.ReadFile(reg)
	if err != nil || bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(other)) {
		t.Fatal("secreto persistido o registro ausente")
	}
	if fi, err := os.Stat(reg); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("permisos del registro")
	}
	list := f.request("GET", "/api/devices", f.admin, nil, 200).Body.String()
	if strings.Contains(list, "digest") || strings.Contains(list, key) || !strings.Contains(list, id) {
		t.Fatal("inventario de dispositivos")
	}
	restart := func() {
		s := newServer(f.s.cfg)
		if err := s.initAuth(); err != nil {
			t.Fatal(err)
		}
		if err := s.initModels(); err != nil {
			t.Fatal(err)
		}
		if err := s.initSessions(); err != nil {
			t.Fatal(err)
		}
		f.s = s
		f.mux = s.routes()
	}
	restart()
	f.request("GET", "/api/sessions/"+sid, cookie, nil, 200)
	f.request("GET", "/api/sessions/"+sid, "Bearer "+key, nil, 200)
	f.request("DELETE", "/api/devices?id="+id, cookie, nil, 401)
	f.request("DELETE", "/api/devices?id="+id, f.admin, nil, 204)
	for i := 0; i < 2; i++ {
		f.request("GET", "/api/sessions", cookie, nil, 401)
		f.request("GET", "/api/sessions", "Bearer "+key, nil, 401)
		f.request("GET", "/api/sessions", "Bearer "+other, nil, 200)
		f.request("GET", "/api/sessions/"+sid, f.admin, nil, 200)
		restart()
	}
	f.request("POST", "/api/auth/login", "", map[string]string{"token": key}, 401)
}

func TestDeviceRevokeChat(t *testing.T) {
	entered := make(chan struct{})
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(entered)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	id, key := f.issue("chat")
	auth := "Bearer " + key
	sid := f.session(auth)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := httptest.NewRequest("POST", "/api/chat", strings.NewReader(`{"message":"prueba","session_id":"`+sid+`"}`))
		r.Header.Set("Authorization", auth)
		f.mux.ServeHTTP(httptest.NewRecorder(), r)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("el turno no arrancó")
	}
	f.request("DELETE", "/api/devices?id="+id, f.admin, nil, 204)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("el lector no se cerró")
	}
	for i := 0; i < 200 && f.s.isSessionRunning(sid); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if m, _ := f.s.getSessionMeta(sid); m.LastTurn == nil || m.LastTurn.State != "stopped" {
		t.Fatal("el turno no se detuvo")
	}
}

func (f *deviceTest) submit(key, prompt string) string {
	f.t.Helper()
	rec := f.request("POST", "/api/tasks", "Bearer "+key, map[string]string{"prompt": prompt}, 202)
	var result taskTicket
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ID == "" || result.Status != "running" || rec.Header().Get("Location") != "/api/tasks/"+result.ID {
		f.t.Fatal("no se pudo recuperar el ticket de la tarea")
	}
	return result.ID
}

func (f *deviceTest) waitTask(key, id, state string) taskTicket {
	f.t.Helper()
	for i := 0; i < 200; i++ {
		rec := f.request("GET", "/api/tasks/"+id, "Bearer "+key, nil, 200)
		var result taskTicket
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ID != id {
			f.t.Fatal("ticket inválido")
		}
		if result.Status == state {
			return result
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatal("la tarea no llegó a " + state)
	return taskTicket{}
}

func TestTasksScope(t *testing.T) {
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, answerSSE) })
	_, key := f.issue("tasks")
	_, other := f.issue("tasks")
	_, chat := f.issue("chat")
	auth := "Bearer " + key
	f.request("GET", "/api/tasks", f.admin, nil, 401)
	f.request("POST", "/api/tasks", "Bearer "+chat, nil, 403)
	f.request("GET", "/api/sessions", auth, nil, 403)
	f.request("POST", "/api/upload", auth, nil, 403)
	f.request("POST", "/api/scout", auth, nil, 401)
	f.request("GET", "/api/scout/runs", auth, nil, 401)
	f.request("GET", "/api/config", auth, nil, 401)
	f.request("GET", "/api/models", auth, nil, 401)
	f.request("POST", "/api/auth/login", "", map[string]string{"token": key}, 401)
	for _, body := range []map[string]any{
		{"prompt": "hola", "model": "test"}, {"prompt": "hola", "project_path": "otro"},
		{"prompt": "hola", "project_id": "otro"}, {"prompt": "hola", "timeout_sec": scoutMaxTimeoutSec + 1},
		{"prompt": "hola", "max_steps": 16}, {"prompt": ""},
	} {
		f.request("POST", "/api/tasks", auth, body, 400)
	}
	id := f.submit(key, "consulta privada")
	if result := f.waitTask(key, id, "completed"); result.Response != "listo" || result.Steps != 1 {
		t.Fatal("respuesta incorrecta")
	}
	tasks := f.request("GET", "/api/tasks", auth, nil, 200).Body.String()
	if strings.Contains(tasks, "privada") || strings.Contains(tasks, "model") || !strings.Contains(tasks, id) {
		t.Fatal("lista inválida")
	}
	if strings.Contains(f.request("GET", "/api/tasks", "Bearer "+other, nil, 200).Body.String(), id) {
		t.Fatal("tarea ajena")
	}
	f.request("GET", "/api/tasks/"+id, "Bearer "+other, nil, 404)
	f.request("POST", "/api/tasks/"+id+"/stop", "Bearer "+other, nil, 404)
	if len(f.s.listSessionsSorted("")) != 0 {
		t.Fatal("la tarea creó un chat")
	}
}

func TestTasksRevokeAndStop(t *testing.T) {
	entered := make(chan struct{}, 2)
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		entered <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	clientA, a := f.issue("tasks")
	_, b := f.issue("tasks")
	idA := f.submit(a, "a")
	idB := f.submit(b, "b")
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("el proveedor no recibió ambas solicitudes")
		}
	}
	f.request("POST", "/api/tasks", "Bearer "+a, map[string]string{"prompt": "tercera"}, 429)
	f.request("POST", "/api/tasks/"+idB+"/stop", "Bearer "+a, nil, 404)
	f.request("DELETE", "/api/devices?id="+clientA, f.admin, nil, 204)
	f.request("GET", "/api/tasks/"+idA, "Bearer "+a, nil, 401)
	f.waitTask(b, idB, "running")
	f.request("POST", "/api/tasks/"+idB+"/stop", "Bearer "+b, nil, 200)
	f.waitTask(b, idB, "stopped")
	for i := 0; i < 200; i++ {
		f.s.scoutMu.Lock()
		stopped := len(f.s.scoutActive) == 0 && len(f.s.recentTasks) == 2 && f.s.recentTasks[0].Status == "stopped" && f.s.recentTasks[1].Status == "stopped"
		f.s.scoutMu.Unlock()
		if stopped {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no se cancelaron las tareas")
}

func TestDeviceMixedCredentials(t *testing.T) {
	f := serviceTest(t, http.NotFound)
	id, key := f.issue("chat")
	for _, path := range []string{"/api/models", "/api/config", "/api/scout/runs", "/api/devices"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Cookie", f.admin)
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatal("el token heredó los permisos de la cookie", path)
		}
	}
	f.request("DELETE", "/api/devices?id=missing", f.admin, nil, 404)
	f.request("DELETE", "/api/devices?id="+id, f.admin, nil, 204)
}

func TestDeviceScopeAfterOperatorChangesProject(t *testing.T) {
	f := serviceTest(t, http.NotFound)
	_, key := f.issue("chat")
	token := "Bearer " + key
	sid := f.session(token)
	dir := testProject(t, f.s)
	path := "/api/sessions/" + sid
	move := map[string]string{"project_id": "demo"}
	f.request("PATCH", path, token, move, 403)
	_, run, err := f.s.startRun(sid, f.s.cfg.WorkspaceAbs, ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	f.request("PATCH", path, f.admin, move, 409)
	f.s.finishRun(run)
	if m, _ := f.s.getSessionMeta(sid); m.ProjectID != "workspace" || m.ProjectPath != f.s.cfg.WorkspaceAbs {
		t.Fatal("rejected move changed the session project")
	}

	const oldUpdatedAt = "2025-01-01T00:00:00Z"
	f.s.sessionsMu.Lock()
	for i := range f.s.sessions.Sessions {
		if f.s.sessions.Sessions[i].ID == sid {
			f.s.sessions.Sessions[i].UpdatedAt = oldUpdatedAt
		}
	}
	f.s.sessionsMu.Unlock()

	f.request("PATCH", path, f.admin, move, 200)
	reloaded := newServer(f.s.cfg)
	if err := reloaded.initSessions(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Server{f.s, reloaded} {
		if m, _ := s.getSessionMeta(sid); m.ProjectID != "demo" || m.ProjectPath != dir || m.UpdatedAt != oldUpdatedAt {
			t.Fatalf("moved session project = %q, path = %q, updated_at = %q", m.ProjectID, m.ProjectPath, m.UpdatedAt)
		}
	}
	f.request("GET", path, token, nil, 404)
	f.request("POST", "/api/chat", token, chatRequest{SessionID: sid, Message: "texto"}, 404)
}

func TestDeviceTaskErrorsAndExpiry(t *testing.T) {
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "diagnóstico privado", 401) })
	_, key := f.issue("tasks")
	id := f.submit(key, "consulta")
	result := f.waitTask(key, id, "error")
	if result.Response != "" {
		t.Fatal("respuesta inesperada")
	}
	s := f.s
	// Al reiniciar siguen los permisos. Los tickets caducan y no se leen
	// credenciales o respuestas desde las trazas editables por Bash.
	restart := newServer(s.cfg)
	if err := restart.initAuth(); err != nil {
		t.Fatal(err)
	}
	f.mux = restart.routes()
	f.request("GET", "/api/tasks/"+id, "Bearer "+key, nil, 404)
}

// El cliente desplegado negocia una cookie, usa rutas de adjuntos relativas
// y necesita ver los eventos delta y turn_done, sin acceder a /api/config.
func TestDeviceChatUpload(t *testing.T) {
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, answerSSE) })
	name := "Proyecto con espacio"
	if err := os.MkdirAll(filepath.Join(f.s.cfg.ProjectsAbs, name), 0755); err != nil {
		t.Fatal(err)
	}
	issue := func() string {
		rec := f.request("POST", "/api/devices", f.admin, map[string]string{"name": "cliente", "scope": "chat", "project_id": name}, 201)
		var device struct{ Token string }
		if err := json.Unmarshal(rec.Body.Bytes(), &device); err != nil {
			t.Fatal(err)
		}
		return f.login(device.Token)
	}
	owner, other := issue(), issue()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", "captura.png")
	if err != nil {
		t.Fatal(err)
	}
	pic, _ := f.s.readMedia(testCapture(t, f.s).Images[0])
	if _, err = part.Write(pic); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/upload", &buf)
	req.Header.Set("Cookie", owner)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var upload struct{ Files []uploadedFile }
	if err = json.Unmarshal(rec.Body.Bytes(), &upload); rec.Code != 200 || err != nil || len(upload.Files) != 1 {
		t.Fatal("falló la subida")
	}
	file := upload.Files[0]
	if b, err := os.ReadFile(file.AbsPath); err != nil || !bytes.Equal(b, pic) {
		t.Fatal("captura alterada")
	}
	for _, auth := range []string{owner, other} {
		res := f.request("POST", "/api/sessions", auth, map[string]string{"title": "Imagen", "project_id": name}, 201)
		var created struct{ Session SessionMeta }
		if err = json.Unmarshal(res.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		msg := chatRequest{ProjectID: name, SessionID: created.Session.ID, Message: "mira", Attachments: []string{file.Path}}
		if auth == other {
			f.request("POST", "/api/chat", auth, msg, 403)
			continue
		}
		response := f.request("POST", "/api/chat", auth, msg, 200)
		if !strings.Contains(response.Body.String(), "event: delta") || !strings.Contains(response.Body.String(), "event: turn_done") {
			t.Fatal("SSE incompleto")
		}
		f.request("GET", "/api/sessions?project=Proyecto%20con%20espacio", auth, nil, 200)
	}
}
