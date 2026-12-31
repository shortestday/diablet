package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repoCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s (%v)", args, b, err)
	}
	return strings.TrimSpace(string(b))
}
func putFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
func testProject(t *testing.T, s *Server) string {
	t.Helper()
	dir := filepath.Join(s.cfg.ProjectsAbs, "demo")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	repoCommand(t, dir, "init", "-b", "test")
	putFile(t, filepath.Join(dir, "uno"), "antes\n")
	putFile(t, filepath.Join(dir, "dos"), "otro\n")
	repoCommand(t, dir, "add", ".")
	repoCommand(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "-m", "inicio")
	return dir
}
func TestGitViewer(t *testing.T) {
	s := testServer(t, "")
	dir := testProject(t, s)
	path := "/api/git?project_id=demo"
	putFile(t, filepath.Join(dir, "uno"), "preparado\n")
	repoCommand(t, dir, "add", "uno")
	putFile(t, filepath.Join(dir, "uno"), "pendiente\n")
	putFile(t, filepath.Join(dir, "nuevo"), "no mostrar\n")
	repoCommand(t, dir, "config", "diff.external", "touch marker")
	repoCommand(t, dir, "config", "core.fsmonitor", "touch marker")
	index := filepath.Join(dir, ".git", "index")
	before, _ := os.ReadFile(index)
	result := testRequest(t, s.handleGit, "GET", path, nil, 200)
	after, _ := os.ReadFile(index)
	if string(before) != string(after) || !strings.Contains(result, "+preparado") || !strings.Contains(result, "+pendiente") || !strings.Contains(result, "nuevo") || strings.Contains(result, "no mostrar") {
		t.Fatal(result)
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); !os.IsNotExist(err) {
		t.Fatal("ejecutó ayuda externa")
	}
	testRequest(t, s.handleGit, "POST", path, nil, 405)
	for _, id := range []string{"workspace", "..", "/tmp", "demo/.."} {
		testRequest(t, s.handleGit, "GET", "/api/git?project_id="+id, nil, 400)
	}
	repoCommand(t, dir, "config", "filter.demo.clean", "cat")
	testRequest(t, s.handleGit, "GET", path, nil, 400)
}

func TestTransfer(t *testing.T) {
	src, dst := testServer(t, ""), testServer(t, "")
	m, err := src.createSession(createSessionRequest{Title: "prueba"})
	if err != nil {
		t.Fatal(err)
	}
	pic := testCapture(t, src)
	pic.ToolCallID = "id"
	pic.Images[0].URL = "https://invalid.example/"
	history := []HistoryMessage{
		{Role: "user", Content: "texto"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "id", Type: "function", Function: FunctionCall{Name: "bash", Arguments: "{}"}}}},
		pic, {Role: "assistant", Content: "fin", Meta: &TurnMeta{CostUSD: 1}}}
	for _, msg := range history {
		if _, err = src.appendSessionHistory(m.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = src.syncMemory(m.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	putFile(t, src.memoryPath(m.ID), `{"role":"user","content":"memoria editada"}`)
	if _, err = src.syncMemory(m.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	doc := testRequest(t, src.handleSessionByID, "GET", "/api/sessions/"+m.ID+"/export", nil, 200)
	var b sessionBundle
	if err = json.Unmarshal([]byte(doc), &b); err != nil || len(b.Images) != 1 || strings.Contains(doc, "test-key") {
		t.Fatal(doc)
	}
	testCapture(t, dst)
	endpoint := "/api/sessions/import"
	testRequest(t, dst.handleImport, "POST", endpoint, b, 201)
	sessions := dst.listSessionsSorted("")
	if len(sessions) != 1 || sessions[0].ID == m.ID || sessions[0].ForkedFrom != "" {
		t.Fatal(sessions)
	}
	id := sessions[0].ID
	chat, err := dst.readSessionHistory(id)
	if err != nil || len(chat) != 4 || chat[3].Meta != nil {
		t.Fatal(chat, err)
	}
	img := chat[2].Images[0]
	if img.MediaFile == "test.png" || img.URL != "/api/media/"+img.MediaFile {
		t.Fatal(img)
	}
	if data, ok := dst.readMedia(img); !ok || !bytes.Equal(data, b.Images["test.png"]) {
		t.Fatal("captura perdida")
	}
	mem, err := dst.syncMemory(id, false, nil)
	if err != nil || len(mem) != 1 || mem[0].Content != "memoria editada" {
		t.Fatal(mem, err)
	}
	for _, change := range []func(*sessionBundle){
		func(b *sessionBundle) { b.Version++ },
		func(b *sessionBundle) { b.Images = nil },
		func(b *sessionBundle) { b.Chat[2].Images[0].MediaFile = "../test.png" },
		func(b *sessionBundle) { b.Images["test.png"] = []byte("HTML") },
		func(b *sessionBundle) { b.Memory[0].Role = "system" },
		func(b *sessionBundle) { b.Chat = b.Chat[:2] },
	} {
		var broken sessionBundle
		if err := json.Unmarshal([]byte(doc), &broken); err != nil {
			t.Fatal(err)
		}
		change(&broken)
		testRequest(t, dst.handleImport, "POST", endpoint, broken, 400)
	}
	if files, _ := os.ReadDir(dst.mediaDir()); len(files) != 2 || len(dst.listSessionsSorted("")) != 1 {
		t.Fatal("importación parcial")
	}
	if err := os.Remove(filepath.Join(src.mediaDir(), "test.png")); err != nil {
		t.Fatal(err)
	}
	testRequest(t, src.handleSessionByID, "GET", "/api/sessions/"+m.ID+"/export", nil, 409)
}

func TestPoints(t *testing.T) {
	s := testServer(t, "")
	dir := testProject(t, s)
	putFile(t, filepath.Join(dir, "uno"), "preparado\n")
	repoCommand(t, dir, "add", "uno")
	putFile(t, filepath.Join(dir, "uno"), "antes de la tarea\n")
	putFile(t, filepath.Join(dir, "privado"), "oculto\n")
	path := "/api/git/checkpoint?project_id=demo"
	save := pointRequest{Action: "save"}
	before := repoCommand(t, dir, "status", "--porcelain")
	oldHead := repoCommand(t, dir, "rev-parse", "HEAD")
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	if before != repoCommand(t, dir, "status", "--porcelain") || oldHead != repoCommand(t, dir, "rev-parse", "HEAD") {
		t.Fatal("cambio del repositorio original")
	}
	shadow := filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "checkpoints", "demo")
	if names := repoCommand(t, dir, "--git-dir="+shadow, "ls-tree", "--name-only", "HEAD"); names != "dos\nuno" {
		t.Fatal(names)
	}
	_, run, err := s.startRun("sesion", dir, ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	testRequest(t, s.handleCheckpoint, "POST", path, save, 409)
	s.finishRun(run)
	putFile(t, filepath.Join(dir, "uno"), "después\n")
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	got := testRequest(t, s.handleGit, "GET", "/api/git?project_id=demo", nil, 200)
	if strings.Count(got, `"time":`) != 2 {
		t.Fatal(got)
	}
}

func TestUndoPoint(t *testing.T) {
	s := testServer(t, "")
	dir := testProject(t, s)
	path := "/api/git/checkpoint?project_id=demo"
	save := pointRequest{Action: "save"}
	one, two := filepath.Join(dir, "uno"), filepath.Join(dir, "dos")
	putFile(t, one, "preparado\n")
	repoCommand(t, dir, "add", "uno")
	putFile(t, one, "previo\n")
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	putFile(t, one, "modificado\x00binario\n")
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	body := testRequest(t, s.handleGit, "GET", "/api/git?project_id=demo", nil, 200)
	var result struct {
		Points  []point
		Changed []string
	}
	if err := json.Unmarshal([]byte(body), &result); err != nil || len(result.Changed) != 2 {
		t.Fatal(err, body)
	}
	req := pointRequest{Action: "undo", Before: result.Points[1].ID, After: result.Points[0].ID, File: "../otro"}
	testRequest(t, s.handleCheckpoint, "POST", path, req, 409)
	req.File = "uno"
	putFile(t, one, "edición ajena\n")
	testRequest(t, s.handleCheckpoint, "POST", path, req, 409)
	if data, _ := os.ReadFile(one); string(data) != "edición ajena\n" {
		t.Fatal("cambio posterior perdido")
	}
	putFile(t, one, "modificado\x00binario\n")
	putFile(t, two, "nuevo\n")
	testRequest(t, s.handleCheckpoint, "POST", path, req, 200)
	if data, _ := os.ReadFile(one); string(data) != "previo\n" {
		t.Fatal("no restaurado")
	}
	if data, _ := os.ReadFile(two); string(data) != "nuevo\n" {
		t.Fatal("se modificó otro archivo")
	}
	if repoCommand(t, dir, "show", ":uno") != "preparado" {
		t.Fatal("se modificó el índice real")
	}
	testRequest(t, s.handleCheckpoint, "POST", path, req, 409)
	req.File = "dos"
	testRequest(t, s.handleCheckpoint, "POST", path, req, 409)
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	testRequest(t, s.handleCheckpoint, "POST", path, req, 200)
	if data, _ := os.ReadFile(two); string(data) != "otro\n" {
		t.Fatal("no se restauró el borrado")
	}
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	testRequest(t, s.handleCheckpoint, "POST", path, req, 409)
}

func TestWorktreeFork(t *testing.T) {
	s := testServer(t, "")
	dir := testProject(t, s)
	putFile(t, filepath.Join(dir, "uno"), "sin confirmar\n")
	repoCommand(t, dir, "config", "core.hooksPath", dir)
	if err := os.WriteFile(filepath.Join(dir, "post-checkout"), []byte("#!/bin/sh\ntouch gancho\n"), 0755); err != nil {
		t.Fatal(err)
	}
	src, err := s.createSession(createSessionRequest{ProjectID: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.appendSessionHistory(src.ID, HistoryMessage{Role: "user", Content: "hola"}); err != nil {
		t.Fatal(err)
	}
	path := "/api/sessions/" + src.ID + "/fork"
	idx := 0
	req := forkSessionRequest{UpToIndex: &idx, Worktree: "../escape"}
	testRequest(t, s.handleSessionByID, "POST", path, req, 400)
	req.Worktree = "demo"
	testRequest(t, s.handleSessionByID, "POST", path, req, 409)
	req.Worktree = "nuevo"
	body := testRequest(t, s.handleSessionByID, "POST", path, req, 201)
	var result struct{ Session SessionMeta }
	if err = json.Unmarshal([]byte(body), &result); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(s.cfg.ProjectsAbs, "nuevo")
	if result.Session.ProjectID != "nuevo" || result.Session.ProjectPath != dest || result.Session.ForkedFrom != src.ID {
		t.Fatal(body)
	}
	if _, err = os.Stat(filepath.Join(dest, "gancho")); !os.IsNotExist(err) {
		t.Fatal("se ejecutó post-checkout")
	}
	if data, _ := os.ReadFile(filepath.Join(dest, "uno")); string(data) != "antes\n" {
		t.Fatal("no partió de HEAD")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "uno")); string(data) != "sin confirmar\n" {
		t.Fatal("cambio del origen")
	}
	putFile(t, filepath.Join(dest, "uno"), "aislado\n")
	got := testRequest(t, s.handleGit, "GET", "/api/git?project_id=nuevo", nil, 200)
	if !strings.Contains(got, "+aislado") || strings.Contains(got, "sin confirmar") {
		t.Fatal(got)
	}
}

func TestGitGuards(t *testing.T) {
	s := testServer(t, "")
	dir := testProject(t, s)
	g, err := s.openGit(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	release, err := g.reserve()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.startRun("demo", dir, ModelProfile{}); err == nil {
		t.Fatal("turno simultáneo con una escritura Git")
	}
	release()
	path := "/api/git/checkpoint?project_id=demo"
	save := pointRequest{Action: "save"}
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	putFile(t, filepath.Join(dir, "uno"), "cambio\n")
	testRequest(t, s.handleCheckpoint, "POST", path, save, 200)
	points, err := g.points()
	if err != nil || len(points) != 2 {
		t.Fatal(points, err)
	}
	req := pointRequest{Action: "undo", Before: points[1].ID, After: points[0].ID, File: "uno"}
	repoCommand(t, dir, "add", "uno")
	testRequest(t, s.handleCheckpoint, "POST", path, req, 409)
	if data, _ := os.ReadFile(filepath.Join(dir, "uno")); string(data) != "cambio\n" {
		t.Fatal("sobrescribió un archivo preparado")
	}
	putFile(t, filepath.Join(dir, "dos"), strings.Repeat("x", 2<<20))
	if body := testRequest(t, s.handleGit, "GET", "/api/git?project_id=demo", nil, 409); !strings.Contains(body, "2 MiB") {
		t.Fatal(body)
	}
}
