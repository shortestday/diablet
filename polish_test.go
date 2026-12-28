package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestFinishReasonLengthPreservesText(t *testing.T) {
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w,
			`data: {"choices":[{"delta":{"content":"Parte inicial larga de la respuesta."}}]}`+"\n\n"+
				`data: {"choices":[{"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":20,"completion_tokens":50,"total_tokens":70}}`+"\n\n"+
				"data: [DONE]\n\n",
		)
	})
	events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "escribe mucho"}, 200)
	if strings.Contains(events, "event: error") {
		t.Fatalf("no debía emitir error en length con texto: %s", events)
	}
	if !strings.Contains(events, "event: turn_done") || !strings.Contains(events, "finish_reason=length") {
		t.Fatalf("faltan turn_done o aviso de corte: %s", events)
	}
	hist, err := s.readSessionHistory(m.ID)
	if err != nil || len(hist) != 2 {
		t.Fatalf("historial inesperado (%v): %+v", err, hist)
	}
	if hist[1].Role != "assistant" || !strings.Contains(hist[1].Content, "Parte inicial larga de la respuesta.") || !strings.Contains(hist[1].Content, "finish_reason=length") {
		t.Fatalf("respuesta parcial no preservada en JSONL: %q", hist[1].Content)
	}
}

func TestFinishReasonLengthEmptyAndCompactRejected(t *testing.T) {
	t.Run("solo thinking sin contenido", func(t *testing.T) {
		s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w,
				`data: {"choices":[{"delta":{"reasoning_content":"pensando mucho..."}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{},"finish_reason":"length"}]}`+"\n\n"+
					"data: [DONE]\n\n",
			)
		})
		events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "hola"}, 200)
		if !strings.Contains(events, "event: error") {
			t.Fatalf("debía fallar si length llega sin texto visible: %s", events)
		}
		hist, _ := s.readSessionHistory(m.ID)
		if len(hist) != 1 {
			t.Fatalf("no debía guardar respuesta vacía: %+v", hist)
		}
	})

	t.Run("compactación cortada preserva historial", func(t *testing.T) {
		s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w,
				`data: {"choices":[{"delta":{"content":"Resumen a medias..."}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{},"finish_reason":"length"}]}`+"\n\n"+
					"data: [DONE]\n\n",
			)
		})
		if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: "hola"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "assistant", Content: "respuesta original"}); err != nil {
			t.Fatal(err)
		}
		body := testRequest(t, s.handleSessionByID, "POST", "/api/sessions/"+m.ID+"/compact", map[string]string{}, 502)
		var res map[string]string
		_ = json.Unmarshal([]byte(body), &res)
		if !strings.Contains(res["error"], "length") {
			t.Fatalf("error esperado de length en compactación: %s", body)
		}
		hist, _ := s.readSessionHistory(m.ID)
		if len(hist) != 2 || hist[1].Content != "respuesta original" {
			t.Fatalf("el historial original debía quedar intacto: %+v", hist)
		}
	})
}

func TestScanLogReferencesBoundary(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "bash-boundary.log")
	target := "captura-frontera-64k.png"
	var buf bytes.Buffer
	buf.Write(bytes.Repeat([]byte("A"), 64*1024-8))
	buf.WriteString(target)
	buf.Write(bytes.Repeat([]byte("B"), 64*1024))
	if err := os.WriteFile(logPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	names := map[string]bool{
		target:        true,
		"no-esta.png": true,
	}
	if err := scanLogReferences(logPath, names); err != nil {
		t.Fatalf("scanLogReferences falló: %v", err)
	}
	if names[target] {
		t.Fatalf("no detectó %q cruzando el bloque de 64 KiB", target)
	}
	if !names["no-esta.png"] {
		t.Fatalf("borró falsamente un archivo ausente")
	}
}

func TestPhoenixTracerUnixSocket(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "diab-phx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "phoenix.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	gotPath := make(chan string, 1)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath <- r.Method + " " + r.URL.Path
			w.WriteHeader(http.StatusAccepted)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	tr := newPhoenixTracer("unix://"+sock, "diablet-unix", nil)
	if !tr.Enabled() {
		t.Fatal("esperaba tracer habilitado para unix://")
	}
	tr.SendSpansAsync([]PhoenixSpan{{
		Name:     "diablet.turn",
		SpanKind: "AGENT",
		Context:  PhoenixSpanContext{TraceID: newHexID(16), SpanID: newHexID(8)},
	}})

	select {
	case got := <-gotPath:
		if got != "POST /v1/projects/diablet-unix/spans" {
			t.Fatalf("ruta inesperada por socket Unix: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout esperando envío de span por socket Unix")
	}
}

func TestRunBashBackgroundSubshellDoesNotHangOrKillChild(t *testing.T) {
	s := testServer(t, "")
	ctx, run, err := s.startRun("bg-test", s.cfg.WorkspaceAbs, ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.finishRun(run)
	pidFile := filepath.Join(t.TempDir(), "bg.pid")

	// Reproduce el patrón exacto `cd dir && nohup ... &` donde el subshell conserva abierto
	// el descriptor del pipe tras terminar `bash -c`. Antes colgaba hasta timeout y mataba el hijo.
	cmd := fmt.Sprintf("cd %s && nohup bash -c 'echo $$ > %s; sleep 20' >/dev/null 2>&1 & sleep 0.2; echo READY", s.cfg.WorkspaceAbs, pidFile)
	start := time.Now()
	res := s.runBash(ctx, run, s.cfg.WorkspaceAbs, cmd, 5, nil, nil)
	elapsed := time.Since(start)

	rawPID, err := os.ReadFile(pidFile)
	if err == nil {
		if bgPID, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); convErr == nil && bgPID > 0 {
			t.Cleanup(func() { _ = syscall.Kill(bgPID, syscall.SIGKILL) })
			if err := syscall.Kill(bgPID, 0); err != nil {
				t.Fatalf("el proceso en segundo plano (pid=%d) fue matado inesperadamente: %v", bgPID, err)
			}
		} else {
			t.Fatalf("PID inválido en %s: %q", pidFile, string(rawPID))
		}
	} else {
		t.Fatalf("el proceso en segundo plano no llegó a escribir %s: %v (output=%q)", pidFile, err, res.Output)
	}

	if res.TimedOut || res.Killed || res.ExitCode != 0 {
		t.Fatalf("resultado inesperado: exit=%d timedOut=%v killed=%v output=%q", res.ExitCode, res.TimedOut, res.Killed, res.Output)
	}
	if !strings.Contains(res.Output, "READY") {
		t.Fatalf("falta salida READY: %q", res.Output)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("runBash tardó demasiado (%v); parece bloqueado esperando EOF del pipe", elapsed)
	}
}

func TestRunBashStopAndTimeoutStillKillForegroundProcessGroup(t *testing.T) {
	s := testServer(t, "")

	t.Run("STOP por cancelación de contexto", func(t *testing.T) {
		runCtx, run, err := s.startRun("stop-test", s.cfg.WorkspaceAbs, ModelProfile{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.finishRun(run)
		pidFile := filepath.Join(t.TempDir(), "fg-stop.pid")
		ctx, cancel := context.WithCancel(runCtx)
		go func() {
			time.Sleep(250 * time.Millisecond)
			cancel()
		}()
		res := s.runBash(ctx, run, s.cfg.WorkspaceAbs, fmt.Sprintf("sleep 20 & echo $! > %s; wait", pidFile), 10, nil, nil)
		if !res.Killed || res.TimedOut {
			t.Fatalf("esperaba Killed=true TimedOut=false, obtenido: %+v", res)
		}
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				time.Sleep(50 * time.Millisecond)
				if syscall.Kill(pid, 0) == nil {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Fatalf("proceso hijo pid=%d quedó huérfano tras STOP", pid)
				}
			}
		}
	})

	t.Run("timeout mata el grupo en primer plano", func(t *testing.T) {
		ctx, run, err := s.startRun("timeout-test", s.cfg.WorkspaceAbs, ModelProfile{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.finishRun(run)
		pidFile := filepath.Join(t.TempDir(), "fg-to.pid")
		res := s.runBash(ctx, run, s.cfg.WorkspaceAbs, fmt.Sprintf("sleep 20 & echo $! > %s; wait", pidFile), 1, nil, nil)
		if !res.TimedOut || res.Killed {
			t.Fatalf("esperaba TimedOut=true Killed=false, obtenido: %+v", res)
		}
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				time.Sleep(50 * time.Millisecond)
				if syscall.Kill(pid, 0) == nil {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Fatalf("proceso hijo pid=%d quedó huérfano tras timeout", pid)
				}
			}
		}
	})
}

func TestToolboxIndexInjectionAndSymlinkSafety(t *testing.T) {
	s := testServer(t, "")
	proj := ProjectInfo{ID: "workspace", Name: "workspace", Path: filepath.Join(s.cfg.WorkspaceAbs, "work")}
	sess := SessionMeta{ID: "s_toolbox_test", PromptMode: "normal"}
	recDir := filepath.Join(s.cfg.WorkspaceAbs, ".toolbox")
	indexPath := filepath.Join(recDir, "INDEX.md")

	// 1) Sin INDEX.md: no se inyecta ninguna sección.
	_ = os.Remove(indexPath)
	p0, err := s.buildSystemPrompt(sess, proj)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p0, "## .toolbox/INDEX.md") {
		t.Fatalf("no debía inyectarse .toolbox/INDEX.md cuando no existe")
	}

	// 2) Con archivo regular: se inyecta en chat principal y scout.
	if err := os.WriteFile(indexPath, []byte("- `cdp.py`: cliente CDP stdlib"), 0o644); err != nil {
		t.Fatal(err)
	}
	p1, err := s.buildSystemPrompt(sess, proj)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p1, "## .toolbox/INDEX.md") || !strings.Contains(p1, "cdp.py") {
		t.Fatalf("faltaba .toolbox/INDEX.md en buildSystemPrompt")
	}
	po1, err := s.buildScoutSystemPrompt(proj.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(po1, "## .toolbox/INDEX.md") || !strings.Contains(po1, "cdp.py") {
		t.Fatalf("faltaba .toolbox/INDEX.md en buildScoutSystemPrompt")
	}

	// 3) Truncado a 4 KiB si supera maxToolboxIndexBytes.
	big := strings.Repeat("x", maxToolboxIndexBytes+128)
	if err := os.WriteFile(indexPath, []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	pBig, err := s.buildSystemPrompt(sess, proj)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pBig, "[... truncated to 4 KiB ...]") {
		t.Fatalf("esperaba marca de truncado a 4 KiB")
	}

	// 4) Symlink a secreto externo: debe rechazarse por O_NOFOLLOW.
	secretFile := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secretFile, []byte(`{"api_key":"SUPER_SECRET_DO_NOT_LEAK"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(indexPath)
	if err := os.Symlink(secretFile, indexPath); err != nil {
		t.Fatal(err)
	}
	pSym, err := s.buildSystemPrompt(sess, proj)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pSym, "SUPER_SECRET_DO_NOT_LEAK") || strings.Contains(pSym, "## .toolbox/INDEX.md") {
		t.Fatalf("un symlink en .toolbox/INDEX.md filtró contenido externo al system prompt")
	}
}

func TestThinkingLevelWireAndSessionLifecycle(t *testing.T) {
	// 1) Normalización de niveles de razonamiento admitidos; todo lo demás -> "" (auto).
	for raw, want := range map[string]string{
		"":           "",
		"auto":       "",
		"AUTO":       "",
		"none":       "none",
		"minimal":    "minimal",
		"low":        "low",
		"medium":     "medium",
		" HIGH ":     "high",
		"xhigh":      "xhigh",
		"Max":        "max",
		"ultra":      "ultra",
		"persistent": "persistent",
		"bogus":      "",
	} {
		if got := normalizeThinkingLevel(raw); got != want {
			t.Fatalf("normalizeThinkingLevel(%q) = %q, esperaba %q", raw, got, want)
		}
	}

	var seenPayloads []map[string]any
	rejectNext := false
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("JSON inválido hacia el proveedor: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seenPayloads = append(seenPayloads, body)
		if rejectNext {
			rejectNext = false
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"level not supported"}}`)
			return
		}
		fmt.Fprint(w,
			`data: {"choices":[{"delta":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`+"\n\n"+
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n",
		)
	})

	// 2) Auto por defecto: no envía reasoning_effort en el cable.
	ev0 := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "hola auto"}, 200)
	if !strings.Contains(ev0, `"thinking_level":"auto"`) {
		t.Fatalf("turn_start debía reportar thinking_level=auto: %s", ev0)
	}
	if _, has := seenPayloads[0]["reasoning_effort"]; has {
		t.Fatalf("en Auto no debía enviarse reasoning_effort, recibido: %v", seenPayloads[0]["reasoning_effort"])
	}

	// 3) PATCH a "low" persiste y envía reasoning_effort="low".
	low := "low"
	patchBody := testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+m.ID, patchSessionRequest{ThinkingLevel: &low}, 200)
	if !strings.Contains(patchBody, `"thinking_level":"low"`) {
		t.Fatalf("PATCH no devolvió thinking_level=low: %s", patchBody)
	}
	ev1 := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "hola low"}, 200)
	if !strings.Contains(ev1, `"thinking_level":"low"`) {
		t.Fatalf("turn_start/turn_done debía incluir thinking_level=low: %s", ev1)
	}
	if got := seenPayloads[1]["reasoning_effort"]; got != "low" {
		t.Fatalf("esperaba reasoning_effort=low en el cable, obtenido: %#v", got)
	}

	// 4) Fork hereda thinking_level="low".
	idx := 1
	forkBody := testRequest(t, s.handleSessionByID, "POST", "/api/sessions/"+m.ID+"/fork", forkSessionRequest{UpToIndex: &idx}, 201)
	var forkResp struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(forkBody), &forkResp); err != nil {
		t.Fatal(err)
	}
	if forkResp.Session.ThinkingLevel != "low" {
		t.Fatalf("el fork debía heredar thinking_level=low, obtenido %q", forkResp.Session.ThinkingLevel)
	}

	// 5) Chat con thinking_level="auto" devuelve la sesión a Auto (omite reasoning_effort).
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ThinkingLevel: "auto", Message: "vuelve a auto"}, 200)
	if _, has := seenPayloads[2]["reasoning_effort"]; has {
		t.Fatalf("tras volver a auto no debía enviarse reasoning_effort, recibido: %#v", seenPayloads[2]["reasoning_effort"])
	}
	metaNow, ok := s.getSessionMeta(m.ID)
	if !ok || metaNow.ThinkingLevel != "" {
		t.Fatalf("SessionMeta debía quedar en auto (vacío), obtenido: %+v", metaNow)
	}

	// 6) Error 400 del proveedor se reporta transparente (sin clampeo ni reintento silencioso).
	rejectNext = true
	evErr := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, ThinkingLevel: "max", Message: "hola max"}, 200)
	if !strings.Contains(evErr, "event: error") || !strings.Contains(evErr, "level not supported") {
		t.Fatalf("el error HTTP 400 debía propagarse transparente: %s", evErr)
	}
	if len(seenPayloads) != 4 || seenPayloads[3]["reasoning_effort"] != "max" {
		t.Fatalf("no debía reintentar silenciosamente otro nivel; payloads=%d last=%#v", len(seenPayloads), seenPayloads[len(seenPayloads)-1]["reasoning_effort"])
	}
}

func TestWave2CompactionAndUTF8Safety(t *testing.T) {
	// 1) Recorte UTF-8 seguro sin corromper runas multibyte.
	sample := strings.Repeat("acción—ñ🔥", 200)
	for _, lim := range []int{1, 2, 3, 7, 15, 31, 64, 127} {
		h := trimUTF8Head(sample, lim)
		tl := trimUTF8Tail(sample, lim)
		if !strings.HasPrefix(sample, h) || !strings.HasSuffix(sample, tl) {
			t.Fatalf("recorte incoherente para lim=%d", lim)
		}
		if len(h) > lim || len(tl) > lim {
			t.Fatalf("recorte excedió lim=%d: head=%d tail=%d", lim, len(h), len(tl))
		}
		if !json.Valid([]byte(fmt.Sprintf("%q", h))) || !json.Valid([]byte(fmt.Sprintf("%q", tl))) {
			t.Fatalf("UTF-8 inválido tras recorte lim=%d", lim)
		}
	}

	// 2) Clasificación de errores de desbordamiento de contexto (sin falsos positivos).
	if !isContextOverflowErr(&apiHTTPError{StatusCode: 400, Body: `{"error":{"code":"context_length_exceeded","message":"maximum context length is 32768 tokens"}}`}) {
		t.Fatal("debía detectar context_length_exceeded")
	}
	if !isContextOverflowErr(&apiHTTPError{StatusCode: 400, Body: `{"error":{"type":"exceed_context_size_error","message":"request exceeds the available context size"}}`}) {
		t.Fatal("debía detectar exceed_context_size_error de llama-server")
	}
	if isContextOverflowErr(&apiHTTPError{StatusCode: 400, Body: `{"error":{"message":"invalid_image format"}}`}) {
		t.Fatal("error de imagen no debía clasificarse como overflow")
	}
	if isContextOverflowErr(&apiHTTPError{StatusCode: 429, Body: `{"error":{"message":"rate limit: too many tokens per minute"}}`}) {
		t.Fatal("HTTP 429 no debía clasificarse como overflow de contexto")
	}

	// 3) splitHistoryForCompaction respeta lotes atómicos assistant+tool y mantiene cola reciente.
	mkToolBatch := func(id, out string) []HistoryMessage {
		return []HistoryMessage{
			{Role: "assistant", ToolCalls: []ToolCall{{ID: id, Type: "function", Function: FunctionCall{Name: "bash", Arguments: `{"command":"echo ok"}`}}}},
			{Role: "tool", ToolCallID: id, Name: "bash", Content: out},
		}
	}
	var hist []HistoryMessage
	hist = append(hist, HistoryMessage{Role: "user", Content: "tarea inicial " + strings.Repeat("a", 8000)})
	hist = append(hist, mkToolBatch("tc1", strings.Repeat("old_data ", 1200))...)
	hist = append(hist, mkToolBatch("tc2", strings.Repeat("mid_data ", 1200))...)
	hist = append(hist, mkToolBatch("tc3", "recent_output_ok")...)

	older, recent := splitHistoryForCompaction(hist, 32000, true)
	if len(older) == 0 || len(recent) == 0 {
		t.Fatalf("esperaba división no vacía: older=%d recent=%d", len(older), len(recent))
	}
	if recent[0].Role == "tool" {
		t.Fatalf("recent jamás debe empezar con role=tool: %+v", recent[0])
	}
	if recent[len(recent)-1].Content != "recent_output_ok" {
		t.Fatalf("faltaba el resultado más reciente intacto: %+v", recent)
	}
	// Verifica que toAPIMessages apunta al archivo de backup.
	s := testServer(t, "")
	apiMsgs, _ := s.toAPIMessages("sys", []HistoryMessage{{
		Role:    "compact",
		Content: "resumen breve",
		Compact: &CompactMeta{BackupFile: "s_1-20261214.jsonl"},
	}}, false)
	if len(apiMsgs) != 2 || !strings.Contains(fmt.Sprint(apiMsgs[1].Content), "archive/s_1-20261214.jsonl") {
		t.Fatalf("toAPIMessages debía incluir la ruta del backup: %+v", apiMsgs)
	}
}

func TestWave2EmergencyRescueOnContextOverflow(t *testing.T) {
	t.Run("rescata turno en vivo, preserva cola reciente y permite deshacer", func(t *testing.T) {
		var calls int
		var sawCompactInRetry bool
		var sawRecentInRetry bool
		s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content any    `json:"content"`
				} `json:"messages"`
				Tools []any `json:"tools"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)

			// Llamada 1 (chat): demasiado grande -> 400 context_length_exceeded.
			if calls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 32768 tokens"}}`)
				return
			}
			// Llamada 2 (compactación de emergencia, sin tools): devuelve resumen preservando dato temprano.
			if calls == 2 {
				if len(body.Tools) != 0 {
					t.Errorf("la compactación de emergencia no debía enviar tools")
				}
				fmt.Fprint(w,
					`data: {"choices":[{"delta":{"content":"1. **Objetivo**: finalizar análisis\n2. **Decisiones**: clave temprana ALPHA-99 verificada"}}],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}}`+"\n\n"+
						`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
						"data: [DONE]\n\n",
				)
				return
			}
			// Llamada 3 (reintento del paso rescatado): verifica resumen + mensaje reciente intacto.
			for _, msg := range body.Messages {
				txt := fmt.Sprint(msg.Content)
				if strings.Contains(txt, "ALPHA-99") && strings.Contains(txt, "archive/") {
					sawCompactInRetry = true
				}
				if strings.Contains(txt, "pregunta final reciente") {
					sawRecentInRetry = true
				}
			}
			fmt.Fprint(w,
				`data: {"choices":[{"delta":{"content":"Rescatado con ALPHA-99 y contexto reciente."}}],"usage":{"prompt_tokens":200,"completion_tokens":20,"total_tokens":220}}`+"\n\n"+
					`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
					"data: [DONE]\n\n",
			)
		})

		// Sembrar historial previo largo en la sesión antes del turno que desborda.
		for i := 0; i < 4; i++ {
			if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: fmt.Sprintf("bloque antiguo %d %s", i, strings.Repeat("x", 3000))}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "assistant", Content: fmt.Sprintf("respuesta antigua %d %s", i, strings.Repeat("y", 3000))}); err != nil {
				t.Fatal(err)
			}
		}

		events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "pregunta final reciente"}, 200)
		if strings.Contains(events, "event: error") {
			t.Fatalf("el rescate debía completar sin error: %s", events)
		}
		if !strings.Contains(events, "event: memory_change") || !strings.Contains(events, "Automatic rescue") {
			t.Fatalf("faltaba aviso memory_change de rescate: %s", events)
		}
		if !strings.Contains(events, "Rescatado con ALPHA-99") {
			t.Fatalf("faltaba respuesta rescatada: %s", events)
		}
		if !sawCompactInRetry || !sawRecentInRetry {
			t.Fatalf("el reintento debía llevar resumen+archivo (%v) y mensaje reciente intacto (%v)", sawCompactInRetry, sawRecentInRetry)
		}

		// El historial visible sigue intacto y la memoria anterior puede restaurarse.
		visible, err := s.readSessionHistory(m.ID)
		if err != nil || len(visible) != 10 {
			t.Fatalf("historial visible alterado (%v): len=%d", err, len(visible))
		}
		testRequest(t, s.handleSessionByID, "POST", "/api/sessions/"+m.ID+"/memory/restore", nil, 200)
		restored, err := s.syncMemory(m.ID, false, nil)
		if err != nil || len(restored) < 9 {
			t.Fatalf("la restauración debía recuperar la memoria previa al rescate (%v): len=%d", err, len(restored))
		}
	})

	t.Run("si falla la compactación de emergencia preserva historial intacto", func(t *testing.T) {
		var calls int
		s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"prompt is too long"}}`)
				return
			}
			// Compactación devuelve resumen vacío -> debe abortar rescate sin tocar memoria.
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		})
		if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: "mensaje previo valioso " + strings.Repeat("z", 3000)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "assistant", Content: "respuesta previa valiosa " + strings.Repeat("w", 3000)}); err != nil {
			t.Fatal(err)
		}

		events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "nuevo turno"}, 200)
		if !strings.Contains(events, "event: error") || !strings.Contains(events, "original history preserved") {
			t.Fatalf("esperaba error claro preservando historial: %s", events)
		}
		work, err := s.syncMemory(m.ID, false, nil)
		if err != nil || len(work) != 3 || !strings.HasPrefix(work[0].Content, "mensaje previo valioso") {
			t.Fatalf("la memoria original no debía haberse alterado (%v): %+v", err, work)
		}
	})
}

func TestWave3MarkdownCommandsAndSymlinkSafety(t *testing.T) {
	var seenUserMsg string
	var seenSysMsg string
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, msg := range body.Messages {
			if msg.Role == "system" {
				seenSysMsg = fmt.Sprint(msg.Content)
			}
			if msg.Role == "user" {
				seenUserMsg = fmt.Sprint(msg.Content)
			}
		}
		fmt.Fprint(w,
			`data: {"choices":[{"delta":{"content":"hecho"}}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`+"\n\n"+
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n",
		)
	})

	// 1) Sin directorio comandos/: GET /api/commands devuelve [] y rutas tipo /etc/hosts pasan intactas.
	emptyResp := testRequest(t, s.handleCommands, "GET", "/api/commands", nil, 200)
	if !strings.Contains(emptyResp, `"commands":[]`) {
		t.Fatalf("esperaba commands vacío, recibido: %s", emptyResp)
	}
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "/etc/hosts"}, 200)
	if !strings.Contains(seenUserMsg, "/etc/hosts") {
		t.Fatalf("una ruta Unix inexistente como comando debía pasar intacta: %q", seenUserMsg)
	}

	// 2) Crear comando válido + symlink malicioso a secreto externo + nombre reservado compact.md.
	cmdDir := filepath.Join(s.cfg.WorkspaceAbs, ".toolbox", "commands")
	if err := os.MkdirAll(cmdDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "audit.md"), []byte("# Auditoría rápida\nRevisa seguridad y pruebas del objetivo indicado."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdDir, "compact.md"), []byte("no debe sobreescribir /compact"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secretFile, []byte("SECRET_TOKEN_XYZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(cmdDir, "leak.md")); err != nil {
		t.Fatal(err)
	}

	listResp := testRequest(t, s.handleCommands, "GET", "/api/commands", nil, 200)
	if !strings.Contains(listResp, `"name":"audit"`) || strings.Contains(listResp, "leak") || strings.Contains(listResp, `"compact"`) {
		t.Fatalf("listado de comandos inesperado: %s", listResp)
	}

	// 3) Expandir /audit con argumentos: va al mensaje user y 0 tokens extra al system prompt.
	ev := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "/audit modulo auth"}, 200)
	if !strings.Contains(ev, `"command":"audit"`) {
		t.Fatalf("turn_start debía reportar command=audit: %s", ev)
	}
	if !strings.Contains(seenUserMsg, "Revisa seguridad y pruebas") || !strings.Contains(seenUserMsg, "modulo auth") {
		t.Fatalf("el mensaje user debía expandirse con el .md + argumentos: %q", seenUserMsg)
	}
	if strings.Contains(seenSysMsg, "Revisa seguridad y pruebas") {
		t.Fatalf("el comando Markdown no debe inyectarse en el system prompt")
	}

	// 4) Symlink /leak no se expande nunca.
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "/leak"}, 200)
	if strings.Contains(seenUserMsg, "SECRET_TOKEN_XYZ") {
		t.Fatalf("un symlink en .toolbox/commands/ filtró contenido externo")
	}
}

func TestDynamicThinkingDiscoveryAndAutoReset(t *testing.T) {
	s, _ := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// 1) llama-server /props with chat_template_caps (explicit levels + rejected + non-thinking)
	llamaMode := "qwen"
	llamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch llamaMode {
		case "qwen":
			fmt.Fprint(w, `{
				"default_generation_settings": {"n_ctx": 32768},
				"modalities": {"vision": true},
				"model_alias": "Qwen4-35B-A3B-Cyber-Q6_K.gguf",
				"chat_template_caps": {
					"supports_reasoning_effort": true,
					"reasoning_effort_levels": ["low", "high", "xhigh"],
					"reasoning_effort_rejected": ["max"]
				}
			}`)
		case "no_think":
			fmt.Fprint(w, `{
				"default_generation_settings": {"n_ctx": 16384},
				"model_alias": "Mistral-7B-Instruct.gguf",
				"chat_template_caps": {
					"supports_reasoning_effort": false
				}
			}`)
		case "rejected_only":
			fmt.Fprint(w, `{
				"default_generation_settings": {"n_ctx": 32768},
				"model_alias": "Partial-Model.gguf",
				"chat_template_caps": {
					"reasoning_effort_rejected": ["max", "none"]
				}
			}`)
		}
	}))
	defer llamaSrv.Close()

	resQwen := s.probeModelCapabilities(context.Background(), llamaSrv.URL+"/v1", "local-alias", "")
	if resQwen.Source != "llama-server:/props" || resQwen.ContextWindow != 32768 || len(resQwen.AvailableModels) != 1 {
		t.Fatalf("unexpected llama-server qwen probe: %+v", resQwen)
	}
	dmQwen := resQwen.AvailableModels[0]
	if dmQwen.ReasoningSupported == nil || !*dmQwen.ReasoningSupported {
		t.Fatalf("expected reasoning_supported=true for qwen: %+v", dmQwen)
	}
	if strings.Join(dmQwen.ReasoningLevels, ",") != "low,high,xhigh" {
		t.Fatalf("unexpected llama-server reasoning levels: %v", dmQwen.ReasoningLevels)
	}
	qwenProf := ModelProfile{ID: "llama", Model: "local-alias", AvailableModels: resQwen.AvailableModels}
	if qwenProf.SupportsThinkingLevel("max") || !qwenProf.SupportsThinkingLevel("low") || !qwenProf.SupportsThinkingLevel("") {
		t.Fatalf("single-model alias mismatch should still enforce llama-server levels")
	}

	llamaMode = "no_think"
	resNoThink := s.probeModelCapabilities(context.Background(), llamaSrv.URL+"/v1", "mistral", "")
	if len(resNoThink.AvailableModels) != 1 || resNoThink.AvailableModels[0].ReasoningSupported == nil || *resNoThink.AvailableModels[0].ReasoningSupported {
		t.Fatalf("expected reasoning_supported=false for non-thinking llama-server model: %+v", resNoThink)
	}

	llamaMode = "rejected_only"
	resRej := s.probeModelCapabilities(context.Background(), llamaSrv.URL+"/v1", "partial", "")
	if len(resRej.AvailableModels) != 1 || strings.Contains(strings.Join(resRej.AvailableModels[0].ReasoningLevels, ","), "max") || strings.Contains(strings.Join(resRej.AvailableModels[0].ReasoningLevels, ","), "none") {
		t.Fatalf("expected rejected levels filtered out: %+v", resRej.AvailableModels)
	}

	// 2) Ollama (/v1/models + /api/show): tiered, binary [false,true], and non-thinking
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-oss:20b"},{"id":"qwen3:8b"},{"id":"llama3.2:3b"}]}`)
		case "/api/show":
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Model {
			case "gpt-oss:20b":
				fmt.Fprint(w, `{"capabilities":["completion","thinking"],"model_info":{"gptoss.context_length":131072},"thinking":{"values":["low","medium","high"],"default":"medium"}}`)
			case "qwen3:8b":
				fmt.Fprint(w, `{"capabilities":["completion","vision","thinking"],"model_info":{"qwen3.context_length":40960},"thinking":{"values":[false,true],"default":true}}`)
			case "llama3.2:3b":
				fmt.Fprint(w, `{"capabilities":["completion"],"model_info":{"llama.context_length":8192}}`)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	resOss := s.probeModelCapabilities(context.Background(), ollamaSrv.URL+"/v1", "gpt-oss:20b", "")
	if resOss.Source != "ollama:/api/show" || resOss.ContextWindow != 131072 {
		t.Fatalf("unexpected ollama tiered probe: %+v", resOss)
	}
	ossProf := ModelProfile{ID: "ollama", Model: "gpt-oss:20b", AvailableModels: resOss.AvailableModels}
	if !ossProf.SupportsThinkingLevel("medium") || ossProf.SupportsThinkingLevel("max") {
		t.Fatalf("ollama tiered levels not enforced: %+v", resOss.AvailableModels)
	}

	resQ3 := s.probeModelCapabilities(context.Background(), ollamaSrv.URL+"/v1", "qwen3:8b", "")
	if resQ3.ContextWindow != 40960 || resQ3.Vision == nil || !*resQ3.Vision {
		t.Fatalf("unexpected ollama binary probe: %+v", resQ3)
	}
	q3Prof := ModelProfile{ID: "ollama", Model: "qwen3:8b", AvailableModels: resQ3.AvailableModels}
	if !q3Prof.SupportsThinkingLevel("none") || !q3Prof.SupportsThinkingLevel("high") || q3Prof.SupportsThinkingLevel("ultra") {
		t.Fatalf("ollama binary levels unexpected: %+v", resQ3.AvailableModels)
	}

	resL3 := s.probeModelCapabilities(context.Background(), ollamaSrv.URL+"/v1", "llama3.2:3b", "")
	l3Prof := ModelProfile{ID: "ollama", Model: "llama3.2:3b", AvailableModels: resL3.AvailableModels}
	if l3Prof.SupportsThinkingLevel("low") || !l3Prof.SupportsThinkingLevel("") {
		t.Fatalf("ollama non-thinking model should only allow auto: %+v", resL3.AvailableModels)
	}

	// 3) OpenRouter + LM Studio + vLLM (/v1/models parsing)
	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[
			{"id":"vllm/qwen3-coder","max_model_len":65536},
			{"id":"or/reasoner","context_length":128000,"supported_parameters":["temperature","reasoning","reasoning_effort"]},
			{"id":"or/plain","context_length":32768,"supported_parameters":["temperature","top_p"]},
			{"id":"lms/oss","context_length":65536,"reasoning":{"allowed_options":["off","low","medium","high"]}}
		]}`)
	}))
	defer vllmSrv.Close()

	resVllm := s.probeModelCapabilities(context.Background(), vllmSrv.URL+"/v1", "vllm/qwen3-coder", "")
	if resVllm.ContextWindow != 65536 || len(resVllm.AvailableModels) != 4 {
		t.Fatalf("unexpected vllm/catalog probe: %+v", resVllm)
	}
	vllmProf := ModelProfile{ID: "vllm", Model: "vllm/qwen3-coder", AvailableModels: resVllm.AvailableModels}
	if !vllmProf.SupportsThinkingLevel("high") || !vllmProf.SupportsThinkingLevel("xhigh") {
		t.Fatalf("opaque vLLM model should allow standard reasoning_effort levels")
	}
	orReasonProf := ModelProfile{ID: "vllm", Model: "or/reasoner", AvailableModels: resVllm.AvailableModels}
	if !orReasonProf.SupportsThinkingLevel("high") {
		t.Fatalf("OpenRouter reasoning model should allow reasoning_effort")
	}
	orPlainProf := ModelProfile{ID: "vllm", Model: "or/plain", AvailableModels: resVllm.AvailableModels}
	if orPlainProf.SupportsThinkingLevel("low") {
		t.Fatalf("OpenRouter non-reasoning model should reject explicit effort levels")
	}
	lmsProf := ModelProfile{ID: "vllm", Model: "lms/oss", AvailableModels: resVllm.AvailableModels}
	if !lmsProf.SupportsThinkingLevel("none") || !lmsProf.SupportsThinkingLevel("medium") || lmsProf.SupportsThinkingLevel("max") {
		t.Fatalf("LM Studio allowed_options not enforced: %+v", resVllm.AvailableModels)
	}

	// 4) Session auto-reset on model switch (PATCH) and session creation (POST)
	fBool := false
	tBool := true
	s.modelsMu.Lock()
	s.inventory.Models = append(s.inventory.Models,
		ModelProfile{
			ID:      "p-qwen",
			Name:    "Qwen Local",
			BaseURL: llamaSrv.URL + "/v1",
			Model:   "qwen4-cyber",
			AvailableModels: []DiscoveredModel{{
				ID:                 "qwen4-cyber",
				ContextWindow:      32768,
				ReasoningSupported: &tBool,
				ReasoningLevels:    []string{"low", "high", "xhigh"},
			}},
		},
		ModelProfile{
			ID:      "p-plain",
			Name:    "Plain Local",
			BaseURL: vllmSrv.URL + "/v1",
			Model:   "plain-7b",
			AvailableModels: []DiscoveredModel{{
				ID:                 "plain-7b",
				ContextWindow:      32768,
				ReasoningSupported: &fBool,
			}},
		},
		ModelProfile{
			ID:      "p-vllm",
			Name:    "vLLM Opaque",
			BaseURL: vllmSrv.URL + "/v1",
			Model:   "vllm/qwen3-coder",
			AvailableModels: []DiscoveredModel{{
				ID:            "vllm/qwen3-coder",
				ContextWindow: 65536,
			}},
		},
	)
	s.modelsMu.Unlock()

	// Creating a session on qwen4-cyber with unsupported "max" resets to Auto ("").
	createdBody := testRequest(t, s.handleSessions, "POST", "/api/sessions", createSessionRequest{
		ProviderID:    "p-qwen",
		Model:         "qwen4-cyber",
		ThinkingLevel: "max",
	}, 201)
	var createdResp struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(createdBody), &createdResp); err != nil {
		t.Fatal(err)
	}
	if createdResp.Session.ThinkingLevel != "" {
		t.Fatalf("expected incompatible initial thinking_level=max to reset to auto, got %q", createdResp.Session.ThinkingLevel)
	}

	// Set to "high" on p-vllm (opaque), then switch to p-qwen (supports "high") -> stays "high".
	sid := createdResp.Session.ID
	pVllm, mVllm, highLvl := "p-vllm", "vllm/qwen3-coder", "high"
	testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+sid, patchSessionRequest{
		ProviderID: &pVllm, Model: &mVllm, ThinkingLevel: &highLvl,
	}, 200)
	pQwen, mQwen := "p-qwen", "qwen4-cyber"
	stayBody := testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+sid, patchSessionRequest{
		ProviderID: &pQwen, Model: &mQwen,
	}, 200)
	if !strings.Contains(stayBody, `"thinking_level":"high"`) {
		t.Fatalf("compatible level high should be preserved across model switch: %s", stayBody)
	}

	// Switch to p-vllm with "max", then switch to p-qwen (does NOT support "max") -> auto-resets to "".
	maxLvl := "max"
	testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+sid, patchSessionRequest{
		ProviderID: &pVllm, Model: &mVllm, ThinkingLevel: &maxLvl,
	}, 200)
	resetBody := testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+sid, patchSessionRequest{
		ProviderID: &pQwen, Model: &mQwen,
	}, 200)
	var resetResp struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(resetBody), &resetResp); err != nil {
		t.Fatal(err)
	}
	if resetResp.Session.ThinkingLevel != "" {
		t.Fatalf("expected thinking_level=max to auto-reset on switch to qwen4-cyber, got %q", resetResp.Session.ThinkingLevel)
	}

	// Set "low" on p-qwen, then switch to p-plain (non-thinking) -> auto-resets to "".
	lowLvl := "low"
	testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+sid, patchSessionRequest{
		ThinkingLevel: &lowLvl,
	}, 200)
	pPlain, mPlain := "p-plain", "plain-7b"
	plainBody := testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+sid, patchSessionRequest{
		ProviderID: &pPlain, Model: &mPlain,
	}, 200)
	var plainResp struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(plainBody), &plainResp); err != nil {
		t.Fatal(err)
	}
	if plainResp.Session.ThinkingLevel != "" {
		t.Fatalf("expected thinking_level=low to auto-reset on switch to non-thinking model, got %q", plainResp.Session.ThinkingLevel)
	}
}

func TestDefaultThinkingAndScoutThinking(t *testing.T) {
	var mu sync.Mutex
	var gotEfforts []string
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		effort, _ := body["reasoning_effort"].(string)
		mu.Lock()
		gotEfforts = append(gotEfforts, effort)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer llm.Close()

	s, _ := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	noThink := false
	s.modelsMu.Lock()
	s.inventory.Models = []ModelProfile{
		{
			ID:                   "p-zai",
			Name:                 "Z.ai",
			BaseURL:              llm.URL,
			Model:                "glm-5.4",
			DefaultThinkingLevel: "high",
			AvailableModels: []DiscoveredModel{
				{ID: "glm-5.4"},
				{ID: "glm-5.3-flash"},
			},
		},
		{
			ID:      "p-plain",
			Name:    "Plain",
			BaseURL: llm.URL,
			Model:   "plain-7b",
			AvailableModels: []DiscoveredModel{
				{ID: "plain-7b", ReasoningSupported: &noThink},
			},
		},
	}
	s.inventory.ActiveID = "p-zai"
	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		t.Fatal(err)
	}
	s.modelsMu.Unlock()

	// 1. New session omitting thinking_level inherits provider's default_thinking_level ("high").
	bodyDef := testRequest(t, s.handleSessions, "POST", "/api/sessions", createSessionRequest{
		ProjectID: "workspace",
	}, 201)
	var defResp struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(bodyDef), &defResp); err != nil {
		t.Fatal(err)
	}
	if defResp.Session.ThinkingLevel != "high" {
		t.Fatalf("expected new session to inherit default_thinking_level=high, got %q", defResp.Session.ThinkingLevel)
	}

	// 2. Explicit thinking_level="auto" overrides provider's default_thinking_level.
	bodyAuto := testRequest(t, s.handleSessions, "POST", "/api/sessions", createSessionRequest{
		ProjectID:     "workspace",
		ThinkingLevel: "auto",
	}, 201)
	var autoResp struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(bodyAuto), &autoResp); err != nil {
		t.Fatal(err)
	}
	if autoResp.Session.ThinkingLevel != "" {
		t.Fatalf("expected explicit auto to override default_thinking_level, got %q", autoResp.Session.ThinkingLevel)
	}

	// 3. Configure scout model + scout_thinking_level="low", verify wire reasoning_effort="low".
	low := "low"
	scoutCfgBody := testRequest(t, s.handleModelsScout, "POST", "/api/models/scout", selectScoutModelRequest{
		ProfileID:     "p-zai",
		Model:         "glm-5.3-flash",
		ThinkingLevel: &low,
	}, 200)
	if !strings.Contains(scoutCfgBody, `"scout_thinking_level":"low"`) {
		t.Fatalf("expected scout_thinking_level=low in response: %s", scoutCfgBody)
	}

	// 3a. Default scout call uses configured scout_thinking_level ("low").
	res1, code1, err1 := s.executeScout(context.Background(), scoutRequest{Prompt: "ping"}, nil)
	if err1 != nil || code1 != 200 || res1.Response != "ok" {
		t.Fatalf("scout default thinking failed: code=%d err=%v resp=%+v", code1, err1, res1)
	}
	// 3b. Explicit scout request ThinkingLevel="auto" omits reasoning_effort.
	res2, code2, err2 := s.executeScout(context.Background(), scoutRequest{Prompt: "ping", ThinkingLevel: "auto"}, nil)
	if err2 != nil || code2 != 200 || res2.Response != "ok" {
		t.Fatalf("scout explicit auto failed: code=%d err=%v resp=%+v", code2, err2, res2)
	}
	// 3c. Explicit scout request ThinkingLevel="medium" overrides scout_thinking_level.
	res3, code3, err3 := s.executeScout(context.Background(), scoutRequest{Prompt: "ping", ThinkingLevel: "medium"}, nil)
	if err3 != nil || code3 != 200 || res3.Response != "ok" {
		t.Fatalf("scout explicit medium failed: code=%d err=%v resp=%+v", code3, err3, res3)
	}

	mu.Lock()
	efforts := append([]string(nil), gotEfforts...)
	mu.Unlock()
	if len(efforts) != 3 || efforts[0] != "low" || efforts[1] != "" || efforts[2] != "medium" {
		t.Fatalf("unexpected scout reasoning_effort sequence: %#v (want [low, \"\", medium])", efforts)
	}

	// 4. Switching scout model to a non-thinking model auto-resets scout_thinking_level to "".
	resetScoutBody := testRequest(t, s.handleModelsScout, "POST", "/api/models/scout", selectScoutModelRequest{
		ProfileID: "p-plain",
		Model:     "plain-7b",
	}, 200)
	if !strings.Contains(resetScoutBody, `"scout_thinking_level":""`) {
		t.Fatalf("expected scout_thinking_level to auto-reset on non-thinking model: %s", resetScoutBody)
	}
}

func TestScoutModelsDiscoveryAndOfflineFiltering(t *testing.T) {
	// Online local server reporting its currently loaded model.
	onlineLocal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"Qwen4-35B-A3B-Cyber-Q6_K"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer onlineLocal.Close()

	// Closed local server (offline).
	offlineLocal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	offlineURL := offlineLocal.URL + "/v1"
	offlineLocal.Close()

	s, _ := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	s.modelsMu.Lock()
	s.inventory = ModelsInventory{
		ActiveID:           "p-zai",
		ScoutProfileID:     "p-zai",
		ScoutModel:         "glm-5.3-flash",
		ScoutThinkingLevel: "low",
		Favorites:          []string{"p-zai::glm-5.4", "p-qwen::Qwen4-35B-A3B-Cyber-Q6_K"},
		Models: []ModelProfile{
			{
				ID:      "p-zai",
				Name:    "Z.ai",
				BaseURL: "https://api.z.ai/api/coding/paas/v4",
				APIKey:  "sk-super-secret-never-leak",
				Model:   "glm-5.4",
				AvailableModels: []DiscoveredModel{
					{ID: "glm-5.4", ContextWindow: 1000000},
					{ID: "glm-5.3-flash", ContextWindow: 200000},
					{ID: "glm-4.5", ContextWindow: 128000},
				},
			},
			{
				ID:      "p-qwen",
				Name:    "Local Online",
				BaseURL: onlineLocal.URL + "/v1",
				Model:   "Qwen4-35B-A3B-Cyber-Q6_K",
				AvailableModels: []DiscoveredModel{
					{ID: "Qwen4-35B-A3B-Cyber-Q6_K", ContextWindow: 32768, ReasoningLevels: []string{"low", "high", "xhigh"}},
				},
			},
			{
				ID:      "p-offline",
				Name:    "Local Offline",
				BaseURL: offlineURL,
				Model:   "Offline-Model-99B",
			},
			{
				ID:       "p-oauth-off",
				Name:     "Disconnected OAuth",
				BaseURL:  "https://api.openai.com/v1",
				AuthMode: authModeOpenAIOAuth,
				Model:    "gpt-6.3-astra",
			},
		},
	}
	s.modelsMu.Unlock()

	res := s.collectScoutModels(context.Background(), nil, false)
	raw, _ := json.Marshal(res)
	rawStr := string(raw)

	// Must never leak secrets, URLs, or offline/disconnected models.
	for _, forbidden := range []string{"sk-super-secret", "api.z.ai", onlineLocal.URL, offlineURL, "Offline-Model-99B", "gpt-6.3-astra"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("scout models response must not contain %q: %s", forbidden, rawStr)
		}
	}
	if res.DefaultModel != "glm-5.3-flash" || res.DefaultThinking != "low" {
		t.Fatalf("unexpected default scout: %+v", res)
	}
	byID := make(map[string]scoutModelEntry)
	for _, m := range res.Models {
		byID[m.Model] = m
	}
	if _, ok := byID["glm-5.3-flash"]; !ok || !byID["glm-5.3-flash"].Default {
		t.Fatalf("expected glm-5.3-flash marked default: %+v", res.Models)
	}
	if _, ok := byID["glm-5.4"]; !ok {
		t.Fatalf("expected active/favorite glm-5.4: %+v", res.Models)
	}
	if _, ok := byID["glm-4.5"]; ok {
		t.Fatalf("non-favorite non-active glm-4.5 should be omitted unless includeAll=true: %+v", res.Models)
	}
	qwen, ok := byID["Qwen4-35B-A3B-Cyber-Q6_K"]
	if !ok {
		t.Fatalf("expected online local Qwen4 model: %+v", res.Models)
	}
	if strings.Join(qwen.ThinkingLevels, ",") != "low,high,xhigh" {
		t.Fatalf("unexpected Qwen4 thinking levels: %v", qwen.ThinkingLevels)
	}

	// includeAll=true includes the full catalog of online providers (e.g. glm-4.5), still excluding offline ones.
	resAll := s.collectScoutModels(context.Background(), nil, true)
	found45 := false
	for _, m := range resAll.Models {
		if m.Model == "glm-4.5" {
			found45 = true
		}
		if m.Model == "Offline-Model-99B" {
			t.Fatalf("offline model must remain excluded even with includeAll=true")
		}
	}
	if !found45 {
		t.Fatalf("expected glm-4.5 when includeAll=true: %+v", resAll.Models)
	}
}

func TestSessionPurgeExclusiveAndProtectsSharedFork(t *testing.T) {
	s, _ := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	s1, err := s.createSession(createSessionRequest{Title: "Sensitive"})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s2, err := s.createSession(createSessionRequest{Title: "Forked"})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}

	mustWrite := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	// Exclusive artifacts for s1 (fresh files, well within the 30-day retentionAge).
	exclBackup := filepath.Join(s.sessionsArchiveDir(), s1.ID+"-20261228-111130.jsonl")
	exclLog := filepath.Join(s.outputDir(), "bash-only-s1.log")
	exclImg := filepath.Join(s.mediaDir(), "only-s1.png")
	exclLogImg := filepath.Join(s.mediaDir(), "from-log-only-s1.png")
	exclUpload := filepath.Join(s.cfg.WorkspaceAbs, "uploads", "only-s1.txt")
	exclScoutUpload := filepath.Join(s.cfg.WorkspaceAbs, "uploads", "from-scout-s1.txt")
	exclScout := filepath.Join(s.scoutDir(), "sc_1798000001_aaaaaaaaaaaa.jsonl")

	// Shared artifacts referenced by s2 (must survive s1 purge).
	sharedBackup := filepath.Join(s.sessionsArchiveDir(), s1.ID+"-20261228-100000.jsonl")
	sharedLog := filepath.Join(s.outputDir(), "bash-shared.log")
	sharedImg := filepath.Join(s.mediaDir(), "shared-fork.png")
	sharedUpload := filepath.Join(s.cfg.WorkspaceAbs, "uploads", "shared-fork.txt")
	otherScout := filepath.Join(s.scoutDir(), "sc_1798000002_bbbbbbbbbbbb.jsonl")

	mustWrite(exclBackup, `{"role":"user","content":"backup with only-s1.txt"}`+"\n")
	mustWrite(exclLog, "full output referencing DIABLET_IMAGE:/workspace/.diablet/media/from-log-only-s1.png\n")
	mustWrite(exclImg, "png-bytes-1")
	mustWrite(exclLogImg, "png-bytes-2")
	mustWrite(exclUpload, "secret-upload")
	mustWrite(exclScoutUpload, "scout-upload")
	mustWrite(exclScout, fmt.Sprintf(`{"seq":1,"type":"start","id":"sc_1798000001_aaaaaaaaaaaa","session_id":%q,"prompt":"read from-scout-s1.txt"}`+"\n", s1.ID))

	mustWrite(sharedBackup, `{"role":"user","content":"shared backup"}`+"\n")
	mustWrite(sharedLog, "shared log content\n")
	mustWrite(sharedImg, "shared-png")
	mustWrite(sharedUpload, "shared-upload")
	mustWrite(otherScout, fmt.Sprintf(`{"seq":1,"type":"start","id":"sc_1798000002_bbbbbbbbbbbb","session_id":%q,"prompt":"other scout"}`+"\n", s2.ID))

	// Populate s1 history, memory, and state referencing both exclusive and shared files.
	if _, err := s.appendSessionHistory(s1.ID, HistoryMessage{
		Role:    "user",
		Content: "Check only-s1.txt, shared-fork.txt, bash-only-s1.log, bash-shared.log",
		Images: []MediaAttachment{
			{MediaFile: "only-s1.png", URL: "/api/media/only-s1.png"},
			{MediaFile: "shared-fork.png", URL: "/api/media/shared-fork.png"},
		},
	}); err != nil {
		t.Fatalf("append s1: %v", err)
	}
	mustWrite(s.memoryPath(s1.ID), `{"role":"user","content":"memory copy"}`+"\n")
	mustWrite(s.statePath(s1.ID, "usage"), `{"tokens":123}`)

	// Populate s2 referencing all shared artifacts (including sharedBackup).
	if _, err := s.appendSessionHistory(s2.ID, HistoryMessage{
		Role:    "compact",
		Content: "fork summary using shared-fork.txt and bash-shared.log",
		Compact: &CompactMeta{BackupFile: filepath.Base(sharedBackup)},
		Images:  []MediaAttachment{{MediaFile: "shared-fork.png", URL: "/api/media/shared-fork.png"}},
	}); err != nil {
		t.Fatalf("append s2: %v", err)
	}

	// While any active run exists, purge must refuse with 409 Conflict and delete nothing.
	s.runMu.Lock()
	s.activeRuns[s2.ID] = &ActiveRun{sessionID: s2.ID}
	s.runMu.Unlock()
	testRequest(t, s.handleSessionByID, http.MethodDelete, "/api/sessions/"+s1.ID+"?purge=1", nil, http.StatusConflict)
	if _, err := os.Stat(exclBackup); err != nil {
		t.Fatalf("expected exclBackup preserved on 409: %v", err)
	}
	s.runMu.Lock()
	delete(s.activeRuns, s2.ID)
	s.runMu.Unlock()

	// Purge s1 while idle.
	raw := testRequest(t, s.handleSessionByID, http.MethodDelete, "/api/sessions/"+s1.ID+"?purge=1", nil, http.StatusOK)
	var resp struct {
		DeletedID string             `json:"deleted_id"`
		Purged    sessionPurgeReport `json:"purged"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("decode purge response: %v", err)
	}
	if resp.DeletedID != s1.ID {
		t.Fatalf("unexpected deleted_id: %q", resp.DeletedID)
	}
	if resp.Purged.Backups != 1 || resp.Purged.Outputs != 1 || resp.Purged.Images != 2 || resp.Purged.Uploads != 2 || resp.Purged.Scouts != 1 || resp.Purged.TotalFiles != 7 {
		t.Fatalf("unexpected purge report: %+v", resp.Purged)
	}

	// All s1 files + exclusive artifacts must be gone.
	for _, gone := range []string{
		s.sessionFilePath(s1.ID), s.memoryPath(s1.ID), s.statePath(s1.ID, "usage"),
		exclBackup, exclLog, exclImg, exclLogImg, exclUpload, exclScoutUpload, exclScout,
	} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be deleted, stat err=%v", gone, err)
		}
	}

	// All s2 files + shared artifacts must remain intact.
	for _, kept := range []string{
		s.sessionFilePath(s2.ID), sharedBackup, sharedLog, sharedImg, sharedUpload, otherScout,
	} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected shared/other file %s to be preserved: %v", kept, err)
		}
	}
}

func TestSessionNoTraceSkipsPhoenixAndScoutPersistence(t *testing.T) {
	var phoenixMu sync.Mutex
	phoenixBatches := 0
	phoenixSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		phoenixMu.Lock()
		phoenixBatches++
		phoenixMu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer phoenixSrv.Close()

	s, _ := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
	})
	s.tracer = newPhoenixTracer(phoenixSrv.URL, "diablet-test", phoenixSrv.Client().Transport)

	// 1. Create session with no_trace=true and verify fork inherits no_trace=true.
	bodyCreate := testRequest(t, s.handleSessions, http.MethodPost, "/api/sessions", createSessionRequest{
		Title:   "Private",
		NoTrace: true,
	}, http.StatusCreated)
	var created struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(bodyCreate), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if !created.Session.NoTrace {
		t.Fatalf("expected no_trace=true on created session")
	}

	// Run a chat turn on no_trace=true session -> 0 Phoenix spans.
	testRequest(t, s.handleChat, http.MethodPost, "/api/chat", chatRequest{
		SessionID: created.Session.ID,
		Message:   "hello private",
	}, http.StatusOK)

	// Fork inherits no_trace=true.
	upTo := 0
	bodyFork := testRequest(t, s.handleSessionByID, http.MethodPost, "/api/sessions/"+created.Session.ID+"/fork", forkSessionRequest{
		UpToIndex: &upTo,
	}, http.StatusCreated)
	var forked struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(bodyFork), &forked); err != nil {
		t.Fatalf("decode fork: %v", err)
	}
	if !forked.Session.NoTrace {
		t.Fatalf("expected forked session to inherit no_trace=true")
	}

	// 2. Scout invoked with noTrace=true -> 0 Phoenix spans AND 0 scout .jsonl files on disk.
	if _, status, err := s.executeScout(context.Background(), scoutRequest{
		Prompt:          "private scout check",
		parentSessionID: created.Session.ID,
		noTrace:         true,
	}, nil); err != nil || status != http.StatusOK {
		t.Fatalf("private scout failed: status=%d err=%v", status, err)
	}
	time.Sleep(150 * time.Millisecond)
	phoenixMu.Lock()
	gotPrivateBatches := phoenixBatches
	phoenixMu.Unlock()
	if gotPrivateBatches != 0 {
		t.Fatalf("expected 0 Phoenix batches for no_trace session + scout, got %d", gotPrivateBatches)
	}
	if entries, err := os.ReadDir(s.scoutDir()); err == nil && len(entries) != 0 {
		t.Fatalf("expected 0 scout files persisted for noTrace scout, got %d", len(entries))
	}

	// 3. Toggle no_trace=false via PATCH, run normal scout with parentSessionID -> persists session_id and traces to Phoenix.
	noTraceFalse := false
	bodyPatch := testRequest(t, s.handleSessionByID, http.MethodPatch, "/api/sessions/"+created.Session.ID, patchSessionRequest{
		NoTrace: &noTraceFalse,
	}, http.StatusOK)
	var patched struct {
		Session SessionMeta `json:"session"`
	}
	if err := json.Unmarshal([]byte(bodyPatch), &patched); err != nil || patched.Session.NoTrace {
		t.Fatalf("expected no_trace=false after PATCH: %s err=%v", bodyPatch, err)
	}

	scResp, status, err := s.executeScout(context.Background(), scoutRequest{
		Prompt:          "normal scout check",
		parentSessionID: created.Session.ID,
		noTrace:         false,
	}, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("normal scout failed: status=%d err=%v", status, err)
	}
	okOwner, err := scoutBelongsToSession(s.scoutFilePath(scResp.ID), created.Session.ID)
	if err != nil || !okOwner {
		t.Fatalf("expected scout file to record parent session_id=%s (ok=%v err=%v)", created.Session.ID, okOwner, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		phoenixMu.Lock()
		n := phoenixBatches
		phoenixMu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected Phoenix batch for normal scout, got 0")
}
