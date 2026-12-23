package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHardeningProjectDocsRejectSymlinks(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	proj := filepath.Join(dir, "proj")
	secretDir := filepath.Join(dir, "secret")
	for _, d := range []string{ws, proj, secretDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	promptFile := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(promptFile, []byte("base physics prompt"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(secretDir, "models.json")
	if err := os.WriteFile(secretFile, []byte("TOP_SECRET_API_KEY_DO_NOT_LEAK"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(proj, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "DIABLET.md"), []byte("legit project instructions"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newServer(Config{
		WorkspaceAbs: ws,
		WorkspaceDir: ws,
		PromptFile:   promptFile,
	})
	if err := s.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}

	mainPrompt, err := s.buildSystemPrompt(SessionMeta{ID: "s_test"}, ProjectInfo{ID: "proj", Name: "proj", Path: proj})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mainPrompt, "TOP_SECRET_API_KEY_DO_NOT_LEAK") {
		t.Fatal("buildSystemPrompt leaked symlinked AGENTS.md secret")
	}
	if !strings.Contains(mainPrompt, "legit project instructions") {
		t.Fatal("buildSystemPrompt dropped regular DIABLET.md")
	}

	scoutPrompt, err := s.buildScoutSystemPrompt(proj)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scoutPrompt, "TOP_SECRET_API_KEY_DO_NOT_LEAK") {
		t.Fatal("buildScoutSystemPrompt leaked symlinked AGENTS.md secret")
	}
	if !strings.Contains(scoutPrompt, "legit project instructions") {
		t.Fatal("buildScoutSystemPrompt dropped regular DIABLET.md")
	}
}

func TestHardeningWorkspaceAndProjectSymlinkContainment(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	projectsDir := filepath.Join(dir, "projects")
	ws := filepath.Join(dir, "ws")
	for _, d := range []string{outside, projectsDir, ws} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(projectsDir, "escape")); err != nil {
		t.Fatal(err)
	}
	legitProj := filepath.Join(projectsDir, "legit")
	if err := os.MkdirAll(legitProj, 0o755); err != nil {
		t.Fatal(err)
	}

	s := newServer(Config{
		WorkspaceAbs: ws,
		WorkspaceDir: ws,
		ProjectsAbs:  projectsDir,
		ProjectsDir:  projectsDir,
	})
	if err := s.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}

	if _, err := s.resolveProject("escape"); err == nil {
		t.Fatal("resolveProject allowed symlink escaping PROJECTS_DIR")
	}
	if _, err := s.resolveScoutProjectPath("escape"); err == nil {
		t.Fatal("resolveScoutProjectPath allowed symlink escaping PROJECTS_DIR")
	}
	projs, err := s.listProjects()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projs {
		if p.ID == "escape" {
			t.Fatal("listProjects exposed symlink escaping PROJECTS_DIR")
		}
	}
	if p, err := s.resolveProject("legit"); err != nil || p.ID != "legit" {
		t.Fatalf("resolveProject rejected legit project: %+v err=%v", p, err)
	}

	// ensureWorkspace must refuse symlinked .diablet
	badWS := filepath.Join(dir, "badws")
	if err := os.MkdirAll(badWS, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(badWS, ".diablet")); err != nil {
		t.Fatal(err)
	}
	badSrv := newServer(Config{WorkspaceAbs: badWS, WorkspaceDir: badWS})
	if err := badSrv.ensureWorkspace(); err == nil {
		t.Fatal("ensureWorkspace allowed symlinked .diablet directory")
	}

	// detectGitBranch must reject symlinked .git
	symGitProj := filepath.Join(dir, "symgit")
	if err := os.MkdirAll(symGitProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(symGitProj, ".git")); err != nil {
		t.Fatal(err)
	}
	if br := detectGitBranch(symGitProj); br != "" {
		t.Fatalf("detectGitBranch followed symlinked .git: %q", br)
	}
}

func TestHardeningSanitizeProviderErrorAndBaseURLQuery(t *testing.T) {
	raw := `{"error":{"code":"invalid_api_key","message":"Rejected Bearer sk-live-1234567890abcdef and my-secret-key-999"}}`
	got := sanitizeProviderErrorText(raw, "my-secret-key-999")
	if strings.Contains(got, "sk-live-1234567890abcdef") || strings.Contains(got, "my-secret-key-999") {
		t.Fatalf("credential leaked in sanitized error: %q", got)
	}
	if !strings.Contains(got, "invalid_api_key") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("expected structured error + [REDACTED], got: %q", got)
	}

	// Reject query string and fragment on model base_url
	dir := t.TempDir()
	s := newServer(Config{
		WorkspaceAbs:  filepath.Join(dir, "ws"),
		WorkspaceDir:  filepath.Join(dir, "ws"),
		ModelsFileAbs: filepath.Join(dir, "models.json"),
		ModelsFile:    filepath.Join(dir, "models.json"),
	})
	_ = s.ensureWorkspace()
	for _, badURL := range []string{
		"https://api.example.com/v1?api_key=secret",
		"https://api.example.com/v1#frag",
		"https://user:pass@api.example.com/v1",
	} {
		body, _ := json.Marshal(map[string]any{
			"name":     "bad",
			"base_url": badURL,
			"model":    "m1",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/models", bytes.NewReader(body))
		s.handleModels(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /api/models accepted %q with status %d", badURL, rec.Code)
		}
		recP := httptest.NewRecorder()
		reqP := httptest.NewRequest(http.MethodPost, "/api/models/probe", bytes.NewReader(body))
		s.handleModelsProbe(recP, reqP)
		if recP.Code != http.StatusBadRequest {
			t.Errorf("POST /api/models/probe accepted %q with status %d", badURL, recP.Code)
		}
	}
}

func TestHardeningUnsafeAgentIDConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		uid  string
		gid  string
	}{
		{"zero_uid", "0", "1000"},
		{"zero_gid", "1000", "0"},
		{"nobody_uid", "65534", "1000"},
		{"partial_uid_only", "1000", ""},
		{"partial_gid_only", "", "1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_UID", tc.uid)
			t.Setenv("AGENT_GID", tc.gid)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("loadConfig accepted unsafe AGENT_UID=%q AGENT_GID=%q", tc.uid, tc.gid)
			}
		})
	}
}

func TestHardeningMediaNoFollowAndHeadersAndIndexCSP(t *testing.T) {
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	idx := filepath.Join(dir, "index.html")
	if err := os.WriteFile(idx, []byte("<!doctype html><html></html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newServer(Config{
		WorkspaceAbs: ws,
		WorkspaceDir: ws,
		IndexFile:    idx,
	})
	if err := s.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}

	// Minimal valid 1x1 PNG
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	outsidePNG := filepath.Join(dir, "outside.png")
	if err := os.WriteFile(outsidePNG, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsidePNG, filepath.Join(s.mediaDir(), "link.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.mediaDir(), "real.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink in media dir must be denied (404)
	recLink := httptest.NewRecorder()
	s.handleMedia(recLink, httptest.NewRequest(http.MethodGet, "/api/media/link.png", nil))
	if recLink.Code != http.StatusNotFound {
		t.Fatalf("handleMedia served symlinked file: status=%d", recLink.Code)
	}

	// Regular image must be served with private, no-store
	recReal := httptest.NewRecorder()
	s.handleMedia(recReal, httptest.NewRequest(http.MethodGet, "/api/media/real.png", nil))
	if recReal.Code != http.StatusOK {
		t.Fatalf("handleMedia failed for regular PNG: status=%d", recReal.Code)
	}
	if cc := recReal.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("unexpected media Cache-Control: %q", cc)
	}

	// Top-level index.html must send frame-ancestors CSP and nosniff
	recIdx := httptest.NewRecorder()
	s.handleIndex(recIdx, httptest.NewRequest(http.MethodGet, "/", nil))
	if recIdx.Code != http.StatusOK {
		t.Fatalf("handleIndex failed: %d", recIdx.Code)
	}
	if !strings.Contains(recIdx.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("missing frame-ancestors CSP on /: %q", recIdx.Header().Get("Content-Security-Policy"))
	}
	if recIdx.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff on /")
	}
}

func TestHardeningWebSocketOriginStrictScheme(t *testing.T) {
	reqHTTP := httptest.NewRequest(http.MethodGet, "http://example.com/vnc/websockify", nil)
	reqHTTP.Host = "example.com"
	reqHTTP.Header.Set("Upgrade", "websocket")
	reqHTTP.Header.Set("Origin", "https://example.com")
	if isValidWebSocketOrigin(reqHTTP) {
		t.Fatal("accepted https Origin for http WebSocket request")
	}

	reqHTTPS := httptest.NewRequest(http.MethodGet, "http://example.com/vnc/websockify", nil)
	reqHTTPS.Host = "example.com"
	reqHTTPS.Header.Set("X-Forwarded-Proto", "https")
	reqHTTPS.Header.Set("Upgrade", "websocket")
	reqHTTPS.Header.Set("Origin", "http://example.com")
	if isValidWebSocketOrigin(reqHTTPS) {
		t.Fatal("accepted http Origin for https WebSocket request")
	}

	reqHTTPS.Header.Set("Origin", "https://example.com")
	if !isValidWebSocketOrigin(reqHTTPS) {
		t.Fatal("rejected matching https Origin")
	}
}

func TestHardeningOAuthScopeAndCallbackBinding(t *testing.T) {
	if hasOAuthScope("openid evilchatgpt.tokens.use.direct2", "chatgpt.tokens.use.direct") {
		t.Fatal("hasOAuthScope matched substring instead of space-delimited token")
	}
	if !hasOAuthScope("openid chatgpt.tokens.use.direct offline_access", "chatgpt.tokens.use.direct") {
		t.Fatal("hasOAuthScope missed valid scope token")
	}

	dir := t.TempDir()
	s := newServer(Config{WorkspaceAbs: filepath.Join(dir, "ws"), WorkspaceDir: filepath.Join(dir, "ws")})
	s.oauthPending = map[string]pendingOAuthFlow{
		"st1": {
			State:        "st1",
			CodeVerifier: "ver1",
			RedirectURI:  "http://127.0.0.1:1455/auth/callback",
			ClientID:     openAIDynamicClientID,
			CreatedAt:    time.Now(),
		},
	}

	// Mismatched callback host/path must be rejected
	body, _ := json.Marshal(map[string]string{
		"callback_url": "https://evil.example/other?code=abc&state=st1",
	})
	rec := httptest.NewRecorder()
	s.handleOpenAIOAuthExchange(rec, httptest.NewRequest(http.MethodPost, "/api/oauth/openai/exchange", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched callback URL, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Duplicate code parameter must be rejected
	bodyDup, _ := json.Marshal(map[string]string{
		"callback_url": "http://127.0.0.1:1455/auth/callback?code=a&code=b&state=st2",
	})
	recDup := httptest.NewRecorder()
	s.handleOpenAIOAuthExchange(recDup, httptest.NewRequest(http.MethodPost, "/api/oauth/openai/exchange", bytes.NewReader(bodyDup)))
	if recDup.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for duplicate callback parameters, got %d", recDup.Code)
	}
}

func TestHardeningBoundedSSELineAndScoutTimeoutAndGitExclusion(t *testing.T) {
	r := bufio.NewReader(strings.NewReader(strings.Repeat("a", 200) + "\n"))
	if _, err := readBoundedLine(r, 64); err == nil {
		t.Fatal("readBoundedLine allowed line exceeding cap")
	}
	rOK := bufio.NewReader(strings.NewReader("data: ok\n"))
	line, err := readBoundedLine(rOK, 64)
	if err != nil || line != "data: ok" {
		t.Fatalf("readBoundedLine failed on valid line: %q err=%v", line, err)
	}

	// Scout configurable max timeout
	t.Setenv("SCOUT_MAX_TIMEOUT_SEC", "1200")
	if got := configuredScoutMaxTimeoutSec(); got != 1200 {
		t.Fatalf("configuredScoutMaxTimeoutSec = %d, want 1200", got)
	}
	t.Setenv("SCOUT_MAX_TIMEOUT_SEC", "99999")
	if got := configuredScoutMaxTimeoutSec(); got != scoutHardMaxTimeoutSec {
		t.Fatalf("configuredScoutMaxTimeoutSec cap = %d, want %d", got, scoutHardMaxTimeoutSec)
	}

	// Git writer exclusion against active scout run
	dir := t.TempDir()
	proj := filepath.Join(dir, "proj")
	ws := filepath.Join(dir, "ws")
	_ = os.MkdirAll(proj, 0o755)
	_ = os.MkdirAll(ws, 0o755)
	s := newServer(Config{WorkspaceAbs: ws, WorkspaceDir: ws, ProjectsAbs: dir, ProjectsDir: dir})
	s.scoutActive["sc_busy"] = &scoutActiveRun{ID: "sc_busy", ProjectPath: proj}
	g := projectGit{s: s, proj: ProjectInfo{ID: "proj", Path: proj}}
	if _, err := g.reserve(); err == nil {
		t.Fatal("projectGit.reserve succeeded while scout was active on same project")
	}
	delete(s.scoutActive, "sc_busy")

	// Scout admission blocked while gitWriter holds same project
	promptFile := filepath.Join(dir, "prompt.txt")
	_ = os.WriteFile(promptFile, []byte("p"), 0o644)
	s.cfg.PromptFile = promptFile
	s.gitWriter = proj
	_, status, err := s.executeScout(context.Background(), scoutRequest{Prompt: "check", ProjectPath: proj}, nil)
	if err == nil || status != http.StatusConflict {
		t.Fatalf("executeScout should return 409 during active gitWriter, got status=%d err=%v", status, err)
	}
}

func TestHardeningVNCProxyStripsAuthHeaders(t *testing.T) {
	var seenCookie, seenAuth, seenProxyAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookie = r.Header.Get("Cookie")
		seenAuth = r.Header.Get("Authorization")
		seenProxyAuth = r.Header.Get("Proxy-Authorization")
		w.Header().Set("Set-Cookie", "evil=1; Path=/")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	handler, err := newVNCProxy(upstream.URL)
	if err != nil {
		t.Fatalf("newVNCProxy: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/vnc/vnc.html", nil)
	req.Header.Set("Cookie", "diablet_session=secret-hmac-cookie")
	req.Header.Set("Authorization", "Bearer secret-master-token")
	req.Header.Set("Proxy-Authorization", "Basic secret-proxy")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if seenCookie != "" || seenAuth != "" || seenProxyAuth != "" {
		t.Fatalf("VNC proxy leaked auth headers to agent websockify: cookie=%q auth=%q proxy=%q", seenCookie, seenAuth, seenProxyAuth)
	}
	if got := rec.Header().Get("Set-Cookie"); got != "" {
		t.Fatalf("VNC proxy failed to strip Set-Cookie from upstream: %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on .html, got %q", got)
	}
}
