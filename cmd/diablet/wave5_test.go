package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave5HistoryChanges(t *testing.T) {
	s := testServer(t, "")
	id := newTestSession(t, s, createSessionRequest{}).ID
	path := s.sessionFilePath(id)
	// Los índices cuentan mensajes, no líneas físicas ni bytes.
	initial := []byte("\n  \n" + `{"role":"user","content":"día"}`)
	if err := os.WriteFile(path, initial, 0644); err != nil {
		t.Fatal(err)
	}
	if msgs, err := s.syncMemory(id, false, nil); err != nil || len(msgs) != 1 {
		t.Fatalf("inicio: %v, %v", msgs, err)
	}
	add := func(want int) {
		t.Helper()
		if idx, err := s.appendSessionHistory(id, HistoryMessage{Role: "assistant", Content: "ok"}); err != nil || idx != want {
			t.Fatalf("índice %d, esperaba %d: %v", idx, want, err)
		}
	}
	add(1)
	if msgs, err := s.syncMemory(id, false, nil); err != nil || len(msgs) != 2 || msgs[1].Content != "ok" {
		t.Fatalf("sin salto final: %v, %v", msgs, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Sustitución del archivo con idénticos tamaño y mtime, pero JSON roto.
	if err := atomicData(path, bytes.Replace(raw, []byte("{"), []byte("!"), 1), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if msgs, err := s.readSessionHistory(id); err != nil || len(msgs) != 1 {
		t.Fatalf("lectura tolerante: %v, %v", msgs, err)
	}
	if _, err := s.appendSessionHistory(id, HistoryMessage{Role: "user", Content: "no guardar"}); err == nil {
		t.Fatal("se escribió en un historial dañado")
	}
	if _, err := s.syncMemory(id, false, nil); err == nil {
		t.Fatal("se aceptó una línea dañada antes del corte")
	}
	runID := randomHex(16)
	if err := s.setTurnStatus(id, &turnStatus{runID, "paused"}, &TurnMeta{RunID: runID}); err != nil {
		t.Fatal(err)
	}
	testRequest(t, s.handleChat, "POST", "/api/chat", chatRequest{SessionID: id, ContinueFrom: runID}, 409)
	if meta, ok := s.getSessionMeta(id); !ok || meta.Pause == nil || meta.Pause.RunID != runID {
		t.Fatal("se consumió la pausa pese a estar dañado el historial")
	}
	raw = append(raw, `{"role":"user","content":"externo"}`...)
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
	add(3)
	if msgs, err := s.syncMemory(id, false, nil); err != nil || len(msgs) != 4 || msgs[2].Content != "externo" {
		t.Fatalf("entrada externa: %v, %v", msgs, err)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.syncMemory(id, false, nil); err == nil {
		t.Fatal("se aceptó un historial más corto que la memoria consolidada")
	}
}

func TestWave5EditableSameSize(t *testing.T) {
	s := testServer(t, "")
	id := newTestSession(t, s, createSessionRequest{}).ID
	if _, err := s.appendSessionHistory(id, HistoryMessage{Role: "user", Content: "antes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.syncMemory(id, false, nil); err != nil {
		t.Fatal(err)
	}
	path := s.memoryPath(id)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(raw, []byte("antes"), []byte("ahora"), 1), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.appendSessionHistory(id, HistoryMessage{Role: "assistant", Content: "fin"}); err != nil {
		t.Fatal(err)
	}
	for _, undo := range []bool{false, false, true} {
		want := "ahora"
		if undo {
			want = "antes"
		}
		msgs, err := s.syncMemory(id, undo, nil)
		if err != nil || len(msgs) != 2 || msgs[0].Content != want || msgs[1].Content != "fin" {
			t.Fatalf("undo=%t: %v, %v", undo, msgs, err)
		}
	}
	if changes := s.memoryChanges(id); len(changes) != 2 || changes[0].Kind != "edit" || changes[1].Kind != "undo" {
		t.Fatalf("cambios: %v", changes)
	}
	if err := os.Truncate(path, (32<<20)+1); err != nil {
		t.Fatal(err)
	}
	if msgs, err := s.syncMemory(id, false, nil); err != nil || len(msgs) != 2 || msgs[0].Content != "antes" {
		t.Fatalf("no se recuperó la edición demasiado grande: %v, %v", msgs, err)
	}
}

func TestWave5IndependentHistories(t *testing.T) {
	s := testServer(t, "")
	a := newTestSession(t, s, createSessionRequest{})
	b := newTestSession(t, s, createSessionRequest{})
	// Una escritura lenta en A no impide leer o actualizar B y el índice.
	a.history.mu.Lock()
	defer a.history.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := s.appendSessionHistory(b.ID, HistoryMessage{Role: "user", Content: "B"})
		if err == nil {
			_, err = s.readSessionHistory(b.ID)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("la sesión B sigue esperando a A")
	}
}

func TestWave5ConcurrentIndices(t *testing.T) {
	s := testServer(t, "")
	id := newTestSession(t, s, createSessionRequest{}).ID
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			text := fmt.Sprint(i)
			idx, err := s.appendSessionHistory(id, HistoryMessage{Role: "user", Content: text})
			if err != nil {
				t.Error(err)
				return
			}
			msgs, err := s.readSessionHistory(id)
			if err != nil || idx < 0 || idx >= len(msgs) || msgs[idx].Content != text {
				t.Errorf("mensaje %d, índice %d de %d: %v", i, idx, len(msgs), err)
			}
		}(i)
	}
	wg.Wait()
	if msgs, err := readHistory(s.sessionFilePath(id), true); err != nil || len(msgs) != 16 {
		t.Fatalf("historial final: %d mensajes, %v", len(msgs), err)
	}
}

// 1 MiB de conversación visible. Tras compactar, solo queda el resumen en la
// memoria de trabajo. Usar -benchtime=30x para que el crecimiento sea idéntico.
func benchmarkHistory(b *testing.B, s *Server, compact bool) string {
	b.Helper()
	id := newTestSession(b, s, createSessionRequest{}).ID
	history := make([]HistoryMessage, 512)
	for i := range history {
		history[i] = HistoryMessage{Role: "user", Content: strings.Repeat("x", 2048)}
	}
	if compact {
		history = append(history, HistoryMessage{Role: "compact", Content: "resumen"})
	}
	data, err := memoryJSONL(history)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(s.sessionFilePath(id), data, 0644); err != nil {
		b.Fatal(err)
	}
	if _, err := s.syncMemory(id, false, nil); err != nil {
		b.Fatal(err)
	}
	return id
}

func BenchmarkWave5(b *testing.B) {
	b.Run("Append", func(b *testing.B) {
		s := testServer(b, "")
		id := benchmarkHistory(b, s, false)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx, err := s.appendSessionHistory(id, HistoryMessage{Role: "user", Content: "sigue"})
			if err != nil || idx != 512+i {
				b.Fatalf("índice %d: %v", idx, err)
			}
		}
	})
	for _, compact := range []bool{false, true} {
		b.Run(fmt.Sprintf("Step/compact=%t", compact), func(b *testing.B) {
			s := testServer(b, "")
			id := benchmarkHistory(b, s, compact)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				call := ToolCall{ID: fmt.Sprint(i), Type: "function", Function: FunctionCall{Name: "bash", Arguments: "{}"}}
				if _, err := s.appendSessionHistory(id, HistoryMessage{Role: "assistant", ToolCalls: []ToolCall{call}}); err != nil {
					b.Fatal(err)
				}
				if _, err := s.appendSessionHistory(id, HistoryMessage{Role: "tool", ToolCallID: call.ID, Content: "ok"}); err != nil {
					b.Fatal(err)
				}
				if _, err := s.syncMemory(id, false, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("ParallelRead", func(b *testing.B) {
		s := testServer(b, "")
		var ids [3]string
		for i := range ids {
			ids[i] = benchmarkHistory(b, s, false)
		}
		var workers atomic.Uint32
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			id := ids[(workers.Add(1)-1)%3]
			for pb.Next() {
				if msgs, err := s.readSessionHistory(id); err != nil || len(msgs) != 512 {
					b.Errorf("lectura de %d mensajes: %v", len(msgs), err)
					return
				}
			}
		})
	})
}
