package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkingMemoryAndInspector(t *testing.T) {
	var count atomic.Int32
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		text := string(raw)
		n := count.Add(1)
		if !strings.Contains(text, "Diablet · step") || !strings.Contains(text, "context ~") || !strings.Contains(text, "est. cost") || !strings.Contains(text, "DIABLET_MEMORY") {
			t.Errorf("falta indicador o ruta en paso %d", n)
		}
		switch n {
		case 1:
			// El primer par de mensajes desaparece de la memoria durante Bash.
			fmt.Fprint(w, bashFrame("edicion", `tail -n 1 "$DIABLET_MEMORY" > "$DIABLET_MEMORY.tmp" && mv "$DIABLET_MEMORY.tmp" "$DIABLET_MEMORY"`), `data: {"usage":{"prompt_tokens":70,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":30}}}`+"\n\ndata: [DONE]\n\n")
		case 2:
			if strings.Contains(text, "mensaje antiguo") || !strings.Contains(text, "cache 30 of 70") || !strings.Contains(text, "edicion") {
				t.Errorf("poda o uso no aplicado en paso %d", n)
			}
			fmt.Fprint(w, bashFrame("danio", `printf 'incompleto\n' > "$DIABLET_MEMORY"`), `data: {"usage":{"prompt_tokens":50,"completion_tokens":4,"cache_read_input_tokens":0}}`+"\n\ndata: [DONE]\n\n")
		case 3:
			if strings.Contains(text, "mensaje antiguo") || !strings.Contains(text, "mensaje actual") || !strings.Contains(text, "cache 30 of 120") {
				t.Errorf("no se recuperó la última versión válida")
			}
			fmt.Fprint(w, answerSSE)
		default:
			t.Errorf("petición extra: %d", n)
		}
	})
	for _, h := range []HistoryMessage{{Role: "user", Content: "mensaje antiguo"}, {Role: "assistant", Content: "anterior"}} {
		if _, err := s.appendSessionHistory(m.ID, h); err != nil {
			t.Fatal(err)
		}
	}
	events := testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "mensaje actual"}, 200)
	if count.Load() != 3 || !strings.Contains(events, `"kind":"prune"`) || !strings.Contains(events, `"kind":"recover"`) || !strings.Contains(events, `"cache_read_tokens":30`) || strings.Contains(events, "event: error") {
		t.Fatal(events)
	}
	visible, _ := s.readSessionHistory(m.ID)
	if len(visible) != 8 || visible[0].Content != "mensaje antiguo" {
		t.Fatalf("conversación alterada: %+v", visible)
	}
	state, err := s.memoryState(m.ID)
	if err != nil || state.Current.Through != 8 || len(state.Current.Messages) != 6 || state.Previous == nil || len(state.Changes) != 2 {
		t.Fatalf("estado: %+v %v", state, err)
	}
	path := "/api/sessions/" + m.ID
	inspection := testRequest(t, s.handleSessionByID, "GET", path+"/context", nil, 200)
	if strings.Contains(inspection, "test-key") || strings.Contains(inspection, "mensaje antiguo") || !strings.Contains(inspection, `"step":3`) || !strings.Contains(inspection, `"can_restore":true`) {
		t.Fatal(inspection)
	}
	testRequest(t, s.handleSessionByID, "POST", path+"/memory/restore", nil, 200)
	testRequest(t, s.handleSessionByID, "POST", path+"/memory/restore", nil, 409)
	restored, err := s.syncMemory(m.ID, false, nil)
	if err != nil || len(restored) != len(visible) || restored[0].Content != "mensaje antiguo" || restored[len(restored)-1].Content != "listo" {
		t.Fatalf("recuperación: %v %v", restored, err)
	}
}

func TestInvalidMemoryEdits(t *testing.T) {
	for _, raw := range []string{"", "no es JSON", `{"role":"system","content":"ajeno"}`, `{"role":"tool","tool_call_id":"sin-llamada"}`, `{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"bash","arguments":"{}"}}]}`} {
		if _, err := parseMemory([]byte(raw)); err == nil {
			t.Errorf("edición inválida aceptada: %q", raw)
		}
	}
	s := testServer(t, "")
	m := newTestSession(t, s, createSessionRequest{})
	if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: "original"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.syncMemory(m.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.memoryPath(m.ID)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(s.cfg.ModelsFileAbs, s.memoryPath(m.ID)); err != nil {
		t.Fatal(err)
	}
	state, err := s.syncMemory(m.ID, false, nil)
	if err != nil || len(state) != 1 || state[0].Content != "original" {
		t.Fatal(err, state)
	}
	data, _ := os.ReadFile(s.cfg.ModelsFileAbs)
	if !bytes.Contains(data, []byte("test-key")) {
		t.Fatal("cambió el inventario")
	}
}

func TestCompactKeepsChatAndCountsOnce(t *testing.T) {
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"resumen"}}],"usage":{"prompt_tokens":150,"completion_tokens":8,"cached_tokens":100}}`+"\n\ndata: [DONE]\n\n")
	})
	path := "/api/sessions/" + m.ID
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "texto original"}, 200)
	testRequest(t, s.handleSessionByID, "POST", path+"/fork", map[string]int{"up_to_index": 1}, 201)
	result := testRequest(t, s.handleSessionByID, "POST", path+"/compact", nil, 200)
	if !strings.Contains(result, "texto original") {
		t.Fatal("se perdió el historial tras compactar")
	}
	work, err := s.syncMemory(m.ID, false, nil)
	if err != nil || len(work) != 1 || work[0].Role != "compact" {
		t.Fatal(err, work)
	}
	var stats struct {
		Total                      counters
		Sessions, Projects, Models []usageGroup
	}
	raw := testRequest(t, s.handleUsage, "GET", "/api/stats", nil, 200)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil || stats.Total.Compacts != 1 || stats.Total.Runs != 1 || stats.Total.Cached != 200 || stats.Total.CacheInput != 300 || len(stats.Sessions) != 1 || len(stats.Projects) != 1 || len(stats.Models) != 1 {
		t.Fatal(raw)
	}
}

func TestInspectorOmitsImage(t *testing.T) {
	s := testServer(t, "")
	m := newTestSession(t, s, createSessionRequest{})
	api, has := s.toAPIMessages("instrucciones", []HistoryMessage{{Role: "user", Content: "foto"}, testCapture(t, s)}, true)
	if !has {
		t.Fatal("falta imagen")
	}
	if err := s.captureContext(m.ID, s.activeModelProfile(), 1, api); err != nil {
		t.Fatal(err)
	}
	j, _ := json.Marshal(api)
	snapshot := testRequest(t, s.handleSessionByID, "GET", "/api/sessions/"+m.ID+"/context", nil, 200)
	if !bytes.Contains(j, []byte("data:image/")) || strings.Contains(snapshot, "data:image/") || !strings.Contains(snapshot, "base64 omitted") || strings.Contains(snapshot, "test-key") || !strings.Contains(snapshot, "instrucciones") {
		t.Fatal(snapshot)
	}
}

func TestBoundedBashOutput(t *testing.T) {
	for _, n := range []int{20, maxToolOutputBytes, maxToolOutputBytes + 1, 200000, maxBashLog + 1000} {
		s := testServer(t, "")
		raw := []byte("INICIO" + strings.Repeat("X", n-10) + "-FIN")
		var c bashCapture
		for i := 0; i < len(raw); i += 501 {
			c.write(s.outputDir(), raw[i:min(i+501, len(raw))])
		}
		text, omitted := s.finishOutput(&c)
		entries, err := os.ReadDir(s.outputDir())
		if err != nil {
			t.Fatal(err)
		}
		if n <= maxToolOutputBytes {
			if omitted != 0 || text != string(raw) || len(entries) != 0 {
				t.Fatal("se truncó una salida pequeña")
			}
			continue
		}
		if len(entries) != 1 || omitted != n-maxToolOutputBytes || !strings.HasPrefix(text, "INICIO") || !strings.Contains(text, "-FIN") || !strings.Contains(text, entries[0].Name()) {
			t.Fatal("extracto incompleto", n)
		}
		saved, err := os.ReadFile(filepath.Join(s.outputDir(), entries[0].Name()))
		if err != nil || !bytes.Equal(saved, raw[:min(maxBashLog, n)]) || strings.Contains(text, "reached its size limit") != (n > maxBashLog) {
			t.Fatalf("archivo distinto para %d (%v)", n, err)
		}
	}
}

func TestRotationPreservesReferences(t *testing.T) {
	s := testServer(t, "")
	m := newTestSession(t, s, createSessionRequest{})
	old := time.Now().Add(-retentionAge - time.Hour)
	add := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	keep := []string{filepath.Join(s.outputDir(), "bash-1.log"), filepath.Join(s.mediaDir(), "actual.png"), filepath.Join(s.sessionsArchiveDir(), "sesion-20260101-000000.jsonl"), filepath.Join(s.cfg.WorkspaceAbs, "uploads", "prueba & uno.pdf")}
	for _, p := range keep {
		add(p)
	}
	for i := range keep {
		add(filepath.Join(filepath.Dir(keep[i]), "bash-libre-"+strconv.Itoa(i)+filepath.Ext(keep[i])))
	}
	if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: strings.Join(keep[:3], " ")}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep[2], []byte(`{"role":"user","content":"uploads/prueba \u0026 uno.pdf"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keep[2], old, old); err != nil {
		t.Fatal(err)
	}
	draft := filepath.Join(s.cfg.WorkspaceAbs, "uploads", "borrador.txt")
	add(draft)
	young := filepath.Join(s.outputDir(), "bash-joven.log")
	if err := os.WriteFile(young, nil, 0600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(s.outputDir(), "bash-enlace.log")
	if err := os.Symlink(keep[0], symlink); err != nil {
		t.Fatal(err)
	}
	pins := []string{"uploads/borrador.txt"}
	report, err := s.rotateStorage(pins, nil)
	if err != nil || len(report.Files) != 4 {
		t.Fatalf("%+v %v", report, err)
	}
	var selected []string
	for _, f := range report.Files {
		selected = append(selected, f.Token)
	}
	_, run, err := s.startRun(m.ID, "", ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.rotateStorage(pins, selected); err == nil {
		t.Fatal("limpieza durante un turno")
	}
	s.finishRun(run)
	if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: "user", Content: report.Files[0].Name}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.rotateStorage(pins, selected); err == nil {
		t.Fatal("lista obsoleta aceptada")
	}
	next, err := s.rotateStorage(pins, selected[1:])
	if err != nil || len(next.Files) != 0 {
		t.Fatal(next, err)
	}
	for _, p := range append(keep, report.Files[0].path, draft, young, symlink) {
		if _, err := os.Lstat(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range report.Files[1:] {
		if _, err := os.Stat(f.path); !os.IsNotExist(err) {
			t.Fatalf("no eliminado %s", f.Name)
		}
	}
}

func TestForkAfterPruneAndInterruptedPublish(t *testing.T) {
	s := testServer(t, "")
	m := newTestSession(t, s, createSessionRequest{})
	appendMsg := func(role, content string) {
		if _, err := s.appendSessionHistory(m.ID, HistoryMessage{Role: role, Content: content}); err != nil {
			t.Fatal(err)
		}
	}
	appendMsg("user", "pregunta antigua")
	appendMsg("assistant", "respuesta antigua")
	appendMsg("user", "pregunta nueva")
	if _, err := s.syncMemory(m.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.memoryPath(m.ID), []byte(`{"role":"user","content":"pregunta nueva"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.syncMemory(m.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	appendMsg("assistant", "respuesta nueva")
	if _, err := s.syncMemory(m.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	// Simular que la versión privada avanzó, pero todavía se ve el JSONL anterior.
	if err := os.WriteFile(s.memoryPath(m.ID), []byte(`{"role":"user","content":"obsoleto"}`+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeState(s.statePath(m.ID, "pending"), true); err != nil {
		t.Fatal(err)
	}
	work, err := s.syncMemory(m.ID, false, nil)
	if err != nil || len(work) != 2 || work[0].Content != "pregunta nueva" {
		t.Fatal(work, err)
	}
	for _, tc := range []struct {
		idx   int
		first string
		count int
	}{{1, "pregunta antigua", 2}, {2, "pregunta nueva", 1}, {3, "pregunta nueva", 2}} {
		raw := testRequest(t, s.handleSessionByID, "POST", "/api/sessions/"+m.ID+"/fork", map[string]int{"up_to_index": tc.idx}, 201)
		var resp struct {
			Session  SessionMeta
			Messages []HistoryMessage
		}
		if err := json.Unmarshal([]byte(raw), &resp); err != nil {
			t.Fatal(err)
		}
		work, err := s.syncMemory(resp.Session.ID, false, nil)
		if err != nil || len(resp.Messages) != tc.idx+1 || len(work) != tc.count || work[0].Content != tc.first {
			t.Fatalf("corte %d: %+v, %v", tc.idx, work, err)
		}
	}
}

func TestUsageAcrossModelsAndProjects(t *testing.T) {
	s, m := chatFixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, answerSSE)
	})
	if err := os.MkdirAll(filepath.Join(s.cfg.ProjectsAbs, "otro"), 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if i == 1 {
			testRequest(t, s.handleSessionByID, "PATCH", "/api/sessions/"+m.ID, map[string]string{"project_id": "otro", "provider_id": "default", "model": "segundo"}, 200)
		}
		testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: m.ID, Message: "prueba"}, 200)
	}
	var stats struct {
		Total                      counters
		Sessions, Projects, Models []usageGroup
	}
	raw := testRequest(t, s.handleUsage, "GET", "/api/stats", nil, 200)
	if err := json.Unmarshal([]byte(raw), &stats); err != nil || stats.Total.Runs != 2 || stats.Total.CacheInput != 0 || !stats.Total.Estimated || len(stats.Sessions) != 1 || len(stats.Projects) != 2 || len(stats.Models) != 2 {
		t.Fatal(raw)
	}
}

func TestPreviewRetainsRealTailAndToolMarker(t *testing.T) {
	s := testServer(t, "")
	ctx, run, err := s.startRun("log", s.cfg.WorkspaceAbs, ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.finishRun(run)
	res := s.runBash(ctx, run, s.cfg.WorkspaceAbs, `printf inicio; head -c 70000 /dev/zero | tr '\0' 'x'; printf '\nDIABLET_IMAGE:grafico.png\núltima línea\n'`, 5, nil, nil)
	if res.ExitCode != 0 || !strings.HasPrefix(res.Output, "inicio") || !strings.Contains(res.Output, "última línea") || res.ImageRefs != "DIABLET_IMAGE:grafico.png\n" || !strings.Contains(res.Output, s.outputDir()) {
		t.Fatal("faltan el final, el marcador o la ruta de Bash")
	}
}
