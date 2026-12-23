package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestE2EAuthCookieCSWSHAndPWA(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "auth.token")
	const masterToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(tokenFile, []byte(masterToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		WorkspaceDir:      filepath.Join(dir, "ws"),
		WorkspaceAbs:      filepath.Join(dir, "ws"),
		ModelsFile:        filepath.Join(dir, "models.json"),
		ModelsFileAbs:     filepath.Join(dir, "models.json"),
		AuthTokenFile:     tokenFile,
		AuthTokenFileAbs:  tokenFile,
		PromptFile:        filepath.Join(dir, "prompt.txt"),
		PromptIntenseFile: filepath.Join(dir, "prompt-b.txt"),
		APIBaseURL:        "http://127.0.0.1:9999/v1",
		Model:             "test-model",
		Chat:              chatLimits{Steps: 5, Idle: 5 * time.Second},
	}
	_ = os.WriteFile(cfg.PromptFile, []byte("prompt normal"), 0o600)
	_ = os.WriteFile(cfg.PromptIntenseFile, []byte("prompt intenso"), 0o600)

	s := newServer(cfg)
	if err := s.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if err := s.initAuth(); err != nil {
		t.Fatal(err)
	}
	if err := s.initModels(); err != nil {
		t.Fatal(err)
	}
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}

	// 1. Sin cookie -> 401 en rutas protegidas.
	rec := httptest.NewRecorder()
	s.requireAuth(s.handleModels)(rec, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("esperaba 401 sin cookie, obtuvo %d", rec.Code)
	}

	// 2. Login inválido -> 401; login válido -> 200 + cookie HttpOnly/SameSite=Strict.
	recBad := httptest.NewRecorder()
	s.handleAuthLogin(recBad, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"token":"wrong"}`)))
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("esperaba 401 con token incorrecto, obtuvo %d", recBad.Code)
	}

	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"token":"`+masterToken+`"}`))
	reqOK.Header.Set("X-Forwarded-Proto", "https")
	s.handleAuthLogin(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("esperaba 200 en login válido, obtuvo %d: %s", recOK.Code, recOK.Body.String())
	}
	cookies := recOK.Result().Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie de sesión con atributos inválidos: %+v", sessCookie)
	}

	// 3. Con cookie -> 200 en /api/models.
	recAuth := httptest.NewRecorder()
	reqAuth := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	reqAuth.AddCookie(sessCookie)
	s.requireAuth(s.handleModels)(recAuth, reqAuth)
	if recAuth.Code != http.StatusOK {
		t.Fatalf("esperaba 200 con cookie válida, obtuvo %d", recAuth.Code)
	}

	// 4. WebSocket CSWSH: Origin cruzado debe devolver 403 aunque tenga cookie válida.
	wsProtected := s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if isWebSocketUpgrade(r) && !isValidWebSocketOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin no permitido"})
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	recCSWSH := httptest.NewRecorder()
	reqCSWSH := httptest.NewRequest(http.MethodGet, "https://diablet.example/vnc/websockify", nil)
	reqCSWSH.Host = "diablet.example"
	reqCSWSH.Header.Set("Connection", "Upgrade")
	reqCSWSH.Header.Set("Upgrade", "websocket")
	reqCSWSH.Header.Set("Origin", "https://evil.example")
	reqCSWSH.AddCookie(sessCookie)
	wsProtected(recCSWSH, reqCSWSH)
	if recCSWSH.Code != http.StatusForbidden {
		t.Fatalf("esperaba 403 ante Origin cruzado CSWSH, obtuvo %d", recCSWSH.Code)
	}

	// 5. Rutas PWA públicas.
	for _, tc := range []struct {
		fn   http.HandlerFunc
		path string
		want string
	}{
		{s.handleIconSVG, "/icon.svg", "<svg"},
		{s.handleManifestJSON, "/manifest.json", `"standalone"`},
		{s.handleServiceWorkerJS, "/sw.js", "self.addEventListener"},
	} {
		r := httptest.NewRecorder()
		tc.fn(r, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), tc.want) {
			t.Fatalf("ruta PWA %s falló: code=%d", tc.path, r.Code)
		}
	}

	// 6. Logout limpia la cookie.
	recOut := httptest.NewRecorder()
	s.handleAuthLogout(recOut, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	if recOut.Code != http.StatusOK {
		t.Fatalf("esperaba 200 en logout, obtuvo %d", recOut.Code)
	}
}

func TestE2ESearchActiveAndArchived(t *testing.T) {
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {})
	if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: "hallazgo_unico_activo en el repo"}); err != nil {
		t.Fatal(err)
	}
	// Crear un respaldo archivado con una frase distinta.
	archPath := filepath.Join(s.sessionsArchiveDir(), m.ID+"-20261213-120000.jsonl")
	archLine, _ := json.Marshal(HistoryMessage{Role: "assistant", Content: "hallazgo_unico_archivado en backup"})
	if err := os.WriteFile(archPath, append(archLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	bodyAll := testRequest(t, s.handleSessionsSearch, http.MethodGet, "/api/sessions/search?q=hallazgo_unico&include_archived=true", nil, 200)
	var resAll struct {
		Results []searchResultItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(bodyAll), &resAll); err != nil {
		t.Fatal(err)
	}
	if len(resAll.Results) != 2 {
		t.Fatalf("esperaba 2 resultados (activo + archivado), obtuvo %d: %s", len(resAll.Results), bodyAll)
	}

	bodyActive := testRequest(t, s.handleSessionsSearch, http.MethodGet, "/api/sessions/search?q=hallazgo_unico&include_archived=false", nil, 200)
	var resActive struct {
		Results []searchResultItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(bodyActive), &resActive); err != nil {
		t.Fatal(err)
	}
	if len(resActive.Results) != 1 || resActive.Results[0].Archived {
		t.Fatalf("esperaba solo 1 resultado activo, obtuvo: %+v", resActive.Results)
	}
}

func TestE2EParallelSessionsLimitAndPromptMode(t *testing.T) {
	gate := make(chan struct{})
	var mu sync.Mutex
	var sysPrompts []string

	s, _ := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 {
			if txt, ok := req.Messages[0].Content.(string); ok {
				mu.Lock()
				sysPrompts = append(sysPrompts, txt)
				mu.Unlock()
			}
		}
		last := ""
		if len(req.Messages) > 0 {
			if txt, ok := req.Messages[len(req.Messages)-1].Content.(string); ok {
				last = txt
			}
		}
		if strings.Contains(last, "HOLD") {
			<-gate
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	})
	// Los archivos del repositorio también pueden estar montados en Diablet.
	// Comprobar los dos prompts reales sin modificar ninguno de ellos.
	readTemplate := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("$DIABLET_MEMORY")) || !bytes.Contains(data, []byte("DIABLET_IMAGE:")) {
			t.Fatalf("%s no contiene las instrucciones de memoria y visión", path)
		}
		return strings.TrimSpace(string(data))
	}
	normal, intense := readTemplate(s.cfg.PromptFile), readTemplate(s.cfg.PromptIntenseFile)
	if normal == intense {
		t.Fatal("los modos Normal e Intenso tienen el mismo prompt")
	}

	// Crear 4 sesiones.
	var sids []string
	for i := 0; i < 4; i++ {
		meta, err := s.createSession(createSessionRequest{ProjectID: "workspace"})
		if err != nil {
			t.Fatal(err)
		}
		sids = append(sids, meta.ID)
	}

	// Lanzar 3 sesiones simultáneas (límite = 3).
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			testRequest(t, s.handleChat, http.MethodPost, "/api/chat", chatRequest{SessionID: id, Message: "HOLD"}, 200)
		}(sids[i])
	}

	// Esperar hasta que las 3 estén activas.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.runningSessionIDs()) == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := len(s.runningSessionIDs()); got != 3 {
		close(gate)
		t.Fatalf("esperaba 3 sesiones activas en paralelo, obtuvo %d", got)
	}

	// Misma sesión -> 409; 4ª sesión simultánea -> 429.
	testRequest(t, s.handleChat, http.MethodPost, "/api/chat", chatRequest{SessionID: sids[0], Message: "dup"}, http.StatusConflict)
	testRequest(t, s.handleChat, http.MethodPost, "/api/chat", chatRequest{SessionID: sids[3], Message: "cuarta"}, http.StatusTooManyRequests)

	close(gate)
	wg.Wait()

	// Conmutación Normal / Intenso en caliente sobre sids[3].
	testRequest(t, s.handleSessionByID, http.MethodPatch, "/api/sessions/"+sids[3], map[string]string{"prompt_mode": "intense"}, 200)
	testRequest(t, s.handleChat, http.MethodPost, "/api/chat", chatRequest{SessionID: sids[3], Message: "ping intenso"}, 200)
	testRequest(t, s.handleSessionByID, http.MethodPatch, "/api/sessions/"+sids[3], map[string]string{"prompt_mode": "normal"}, 200)
	testRequest(t, s.handleChat, http.MethodPost, "/api/chat", chatRequest{SessionID: sids[3], Message: "ping normal"}, 200)

	mu.Lock()
	defer mu.Unlock()
	if len(sysPrompts) < 2 {
		t.Fatalf("faltan prompts registrados: %d", len(sysPrompts))
	}
	if !strings.HasPrefix(sysPrompts[len(sysPrompts)-2], intense+"\n\n---\n") {
		t.Fatal("el proveedor no recibió el prompt Intenso")
	}
	if !strings.HasPrefix(sysPrompts[len(sysPrompts)-1], normal+"\n\n---\n") {
		t.Fatal("el proveedor no recibió el prompt Normal")
	}
}

func TestE2EScoutBearerModelSelectorAndUnixSocket(t *testing.T) {
	var mu sync.Mutex
	var seenModels []string
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		seenModels = append(seenModels, req.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK:%s\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", req.Model)
	}))
	defer mockLLM.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "auth.token")
	const masterToken = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	_ = os.WriteFile(tokenFile, []byte(masterToken+"\n"), 0o600)
	sockDir, err := os.MkdirTemp("/tmp", "diab-os-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "scout.sock")

	cfg := Config{
		WorkspaceDir:      filepath.Join(dir, "ws"),
		WorkspaceAbs:      filepath.Join(dir, "ws"),
		ModelsFile:        filepath.Join(dir, "models.json"),
		ModelsFileAbs:     filepath.Join(dir, "models.json"),
		AuthTokenFile:     tokenFile,
		AuthTokenFileAbs:  tokenFile,
		PromptFile:        filepath.Join(dir, "prompt.txt"),
		PromptIntenseFile: filepath.Join(dir, "prompt-b.txt"),
		ScoutSockPath:     sockPath,
		APIBaseURL:        mockLLM.URL + "/v1",
		Model:             "main-model",
		Chat:              chatLimits{Steps: 5, Idle: 5 * time.Second},
	}
	_ = os.WriteFile(cfg.PromptFile, []byte("prompt base"), 0o600)
	_ = os.WriteFile(cfg.PromptIntenseFile, []byte("prompt b"), 0o600)

	s := newServer(cfg)
	if err := s.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if err := s.initAuth(); err != nil {
		t.Fatal(err)
	}
	if err := s.initModels(); err != nil {
		t.Fatal(err)
	}
	if err := s.initSessions(); err != nil {
		t.Fatal(err)
	}
	// Añadir perfil secundario para scout.
	s.modelsMu.Lock()
	s.inventory.Models = append(s.inventory.Models, ModelProfile{
		ID:      "flash",
		Name:    "Flash",
		BaseURL: mockLLM.URL + "/v1",
		Model:   "flash-model",
	})
	_ = s.saveModelsLocked()
	s.modelsMu.Unlock()

	// 1. Sin auth -> 401.
	recNoAuth := httptest.NewRecorder()
	s.requireAuthOrBearer(s.handleScout)(recNoAuth, httptest.NewRequest(http.MethodPost, "/api/scout", strings.NewReader(`{"prompt":"hola"}`)))
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("esperaba 401 en /api/scout sin Bearer, obtuvo %d", recNoAuth.Code)
	}

	// 2. Configurar modelo por defecto de scout y lanzar por Bearer.
	testRequest(t, s.handleModelsScout, http.MethodPost, "/api/models/scout", map[string]string{
		"profile_id": "flash",
		"model":      "flash-model",
	}, 200)

	reqBearer := httptest.NewRequest(http.MethodPost, "/api/scout", strings.NewReader(`{"prompt":"di hola","max_steps":2,"timeout_sec":15}`))
	reqBearer.Header.Set("Authorization", "Bearer "+masterToken)
	recBearer := httptest.NewRecorder()
	s.requireAuthOrBearer(s.handleScout)(recBearer, reqBearer)
	if recBearer.Code != http.StatusOK {
		t.Fatalf("esperaba 200 con Bearer, obtuvo %d: %s", recBearer.Code, recBearer.Body.String())
	}
	var scResp scoutResponse
	if err := json.Unmarshal(recBearer.Body.Bytes(), &scResp); err != nil {
		t.Fatal(err)
	}
	if scResp.Model != "flash-model" || scResp.Response != "OK:flash-model" {
		t.Fatalf("respuesta scout inesperada: %+v", scResp)
	}
	// No debe contaminar sesiones principales.
	if len(s.listSessionsSorted("")) != 0 {
		t.Fatalf("scout no debía crear sesiones principales")
	}

	// 3. Socket Unix interno + bloqueo de recursión SO_PEERCRED.
	unixSrv, unixLn, err := s.startScoutUnixSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer unixSrv.Close()
	defer unixLn.Close()

	dialer := &net.Dialer{Timeout: 2 * time.Second}
	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// Llamada normal por socket Unix -> 200.
	resp, err := unixClient.Post("http://unix/scout", "application/json", bytes.NewBufferString(`{"prompt":"desde unix","max_steps":2,"timeout_sec":15}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("esperaba 200 por socket Unix, obtuvo %d", resp.StatusCode)
	}

	// Registrar nuestro propio PID como worker activo -> SO_PEERCRED debe bloquear recursión (403).
	s.scoutMu.Lock()
	s.scoutPIDs[os.Getpid()] = "fake-active-run"
	s.scoutMu.Unlock()
	defer func() {
		s.scoutMu.Lock()
		delete(s.scoutPIDs, os.Getpid())
		s.scoutMu.Unlock()
	}()

	respRec, err := unixClient.Post("http://unix/scout", "application/json", bytes.NewBufferString(`{"prompt":"recursivo","max_steps":2,"timeout_sec":15}`))
	if err != nil {
		t.Fatal(err)
	}
	respRec.Body.Close()
	if respRec.StatusCode != http.StatusForbidden {
		t.Fatalf("esperaba 403 por bloqueo de recursión SO_PEERCRED, obtuvo %d", respRec.StatusCode)
	}
}

func TestProjectGitBranchDetection(t *testing.T) {
	root := t.TempDir()

	// 1. Repo normal con rama main
	pMain := filepath.Join(root, "repo-main")
	if err := os.MkdirAll(filepath.Join(pMain, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pMain, ".git", "HEAD"), []byte("ref: refs/heads/feat/orca-tree\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Detached HEAD (40 hex)
	pDet := filepath.Join(root, "repo-detached")
	_ = os.MkdirAll(filepath.Join(pDet, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(pDet, ".git", "HEAD"), []byte("a2a620201234567890abcdef1234567890abcdef\n"), 0o600)

	// 3. Worktree (.git como archivo gitdir:)
	wtMeta := filepath.Join(root, ".wt-meta")
	_ = os.MkdirAll(wtMeta, 0o755)
	_ = os.WriteFile(filepath.Join(wtMeta, "HEAD"), []byte("ref: refs/heads/wt-branch\n"), 0o600)
	pWt := filepath.Join(root, "repo-wt")
	_ = os.MkdirAll(pWt, 0o755)
	_ = os.WriteFile(filepath.Join(pWt, ".git"), []byte("gitdir: "+wtMeta+"\n"), 0o600)

	// 4. Carpeta sin Git
	pPlain := filepath.Join(root, "carpeta-plana")
	_ = os.MkdirAll(pPlain, 0o755)

	if got := detectGitBranch(pMain); got != "feat/orca-tree" {
		t.Fatalf("rama esperada feat/orca-tree, obtuvo %q", got)
	}
	if got := detectGitBranch(pDet); got != "a2a6202" {
		t.Fatalf("detached HEAD esperado a2a6202, obtuvo %q", got)
	}
	if got := detectGitBranch(pWt); got != "wt-branch" {
		t.Fatalf("worktree branch esperado wt-branch, obtuvo %q", got)
	}
	if got := detectGitBranch(pPlain); got != "" {
		t.Fatalf("carpeta sin git debía devolver vacío, obtuvo %q", got)
	}
}
