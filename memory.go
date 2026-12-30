package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Through es el número de entradas del chat visible ya incorporadas, incluso
// si el agente ha quitado todas ellas de su memoria de trabajo.
type memoryVersion struct {
	// A partir de Anchor las entradas añadidas tienen la misma posición relativa en el chat.
	Anchor   int              `json:"anchor"`
	Through  int              `json:"through"`
	Messages []HistoryMessage `json:"messages"`
}
type memoryChange struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	At     string `json:"at"`
	Index  int    `json:"index"`
}
type memoryState struct {
	Current  memoryVersion  `json:"current"`
	Previous *memoryVersion `json:"previous,omitempty"`
	Changes  []memoryChange `json:"changes,omitempty"`
}

func (s *Server) memoryPath(id string) string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "memory", id+".jsonl")
}
func (s *Server) statePath(id, kind string) string {
	return filepath.Join(s.sessionsDir(), "state", id+"."+kind+".json")
}

func atomicData(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func writeState(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicData(path, data, 0600)
}
func readState(path string, value any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("%s unreadable: %w", filepath.Base(path), err)
	}
	return nil
}
func memoryJSONL(msgs []HistoryMessage) ([]byte, error) {
	var buf bytes.Buffer
	// Tamaño aproximado del texto y los campos role/content. El codificador
	// amplía el búfer si hay escapes, herramientas o imágenes.
	size := 32 * len(msgs)
	for i := range msgs {
		size += len(msgs[i].Content)
	}
	buf.Grow(size)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, m := range msgs {
		if err := enc.Encode(m); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// Únicamente la proyección de trabajo aporta contenido al proveedor.
// Una línea rota invalida la edición completa, sin descartar registros sueltos.
func parseMemory(data []byte) ([]HistoryMessage, error) {
	var out []HistoryMessage
	pending := map[string]bool{}
	if !utf8.Valid(data) {
		return nil, errors.New("invalid UTF-8 text")
	}
	for i, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg HistoryMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, fmt.Errorf("invalid JSON on line %d", i+1)
		}
		if len(pending) > 0 && msg.Role != "tool" {
			return nil, fmt.Errorf("missing tool results before line %d", i+1)
		}
		if msg.Role != "assistant" && len(msg.ToolCalls) != 0 || msg.Role != "tool" && (msg.ToolCallID != "" || len(msg.Images) != 0) {
			return nil, fmt.Errorf("incompatible tool fields on line %d", i+1)
		}
		switch msg.Role {
		case "user", "compact":
			if strings.TrimSpace(msg.Content) == "" {
				return nil, fmt.Errorf("empty message on line %d", i+1)
			}
		case "assistant":
			for _, tc := range msg.ToolCalls {
				if tc.ID == "" || pending[tc.ID] || tc.Function.Name == "" || !json.Valid([]byte(tc.Function.Arguments)) {
					return nil, fmt.Errorf("invalid tool call on line %d", i+1)
				}
				pending[tc.ID] = true
			}
		case "tool":
			if !pending[msg.ToolCallID] {
				return nil, fmt.Errorf("tool result without matching call on line %d", i+1)
			}
			delete(pending, msg.ToolCallID)
		default:
			return nil, fmt.Errorf("unsupported role on line %d", i+1)
		}
		msg.JSONLIndex = nil
		msg.Meta = nil
		out = append(out, msg)
	}
	if len(out) == 0 {
		return nil, errors.New("empty memory")
	}
	if len(pending) > 0 {
		return nil, errors.New("incomplete tool batch")
	}
	return out, nil
}

func (s *Server) readEditable(id string, expected int) ([]byte, error) {
	if err := safeResourceDir(filepath.Dir(s.memoryPath(id))); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.memoryPath(id), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !s.agentCanReadFile(info) {
		return nil, errors.New("invalid memory file")
	}
	limit := int64(max(expected, 32<<20))
	if info.Size() > limit {
		return nil, errors.New("memory edit too large")
	}
	// Cap initial buffer to the private version. The file may change after Stat.
	var data bytes.Buffer
	data.Grow(int(min(info.Size(), int64(expected))) + bytes.MinRead)
	_, err = data.ReadFrom(io.LimitReader(f, limit+1))
	if int64(data.Len()) > limit {
		return nil, errors.New("memory edit too large")
	}
	return data.Bytes(), err
}

func (s *Server) memoryState(id string) (memoryState, error) {
	var state memoryState
	err := readState(s.statePath(id, "memory"), &state)
	return state, err
}

func addVisible(version memoryVersion, tail []HistoryMessage) memoryVersion {
	for i, msg := range tail {
		msg.Meta = nil
		msg.JSONLIndex = nil
		if msg.Role == "compact" {
			version.Anchor = version.Through + i + 1
			version.Messages = nil
		}
		version.Messages = append(version.Messages, msg)
	}
	version.Through += len(tail)
	return version
}

// Una sola ejecución por sesión (startRun) publica la memoria entre lotes
// completos. Las herramientas de ese lote todavía no están en el archivo
// que edita Bash, así que nunca se separan de sus resultados.
func (s *Server) syncMemory(id string, restore bool, st *turnStream) ([]HistoryMessage, error) {
	state, err := s.memoryState(id)
	if err != nil {
		return nil, err
	}
	v := state.Current
	var change memoryChange
	if restore {
		if state.Previous == nil {
			return nil, errors.New("no previous version available to restore")
		}
		v = *state.Previous
		state.Previous = nil
		change.Kind, change.Detail = "undo", "Restored working memory from before the last edit."
	}
	tail, err := s.historySince(id, v.Through)
	if err != nil {
		return nil, err
	}
	total := v.Through + len(tail)
	if state.Current.Through < 0 || state.Current.Through > total {
		return nil, errors.New("visible history does not match saved memory state")
	}
	if !restore && v.Through > 0 {
		expected, err := memoryJSONL(v.Messages)
		if err != nil {
			return nil, err
		}
		data, readErr := s.readEditable(id, len(expected))
		if _, pending := os.Lstat(s.statePath(id, "pending")); pending == nil {
			readErr = errors.New("previous publish interrupted")
		} else if !errors.Is(pending, os.ErrNotExist) {
			return nil, pending
		}
		if readErr == nil && bytes.Equal(data, expected) {
			if len(tail) == 0 {
				return v.Messages, nil
			}
		} else {
			var edited []HistoryMessage
			if readErr == nil {
				edited, readErr = parseMemory(data)
			}
			if readErr != nil {
				change.Kind = "recover"
				change.Detail = "Invalid memory edit. Restored last valid memory (" + readErr.Error() + ")."
			} else if normalized, e := memoryJSONL(edited); e == nil && !bytes.Equal(normalized, expected) {
				prev := state.Current
				state.Previous = &prev
				change.Kind = "edit"
				label := "Memory edited"
				if len(edited) < len(v.Messages) || len(normalized) < len(expected) {
					change.Kind = "prune"
					label = "Memory pruned"
				}
				change.Detail = fmt.Sprintf("%s · %d → %d messages · %d → %d bytes. Visible chat preserved.", label, len(v.Messages), len(edited), len(expected), len(normalized))
				v.Anchor = total
				v.Messages = edited
			}
		}
	}
	for _, msg := range tail {
		if msg.Role == "compact" {
			state.Previous = nil
		}
	}
	next := addVisible(v, tail)
	if change.Kind != "" {
		change.Index = total - 1
		change.At = time.Now().UTC().Format(time.RFC3339)
		state.Changes = append(state.Changes, change)
		if len(state.Changes) > 50 {
			state.Changes = state.Changes[len(state.Changes)-50:]
		}
	}
	state.Current = next
	if err := s.publishMemory(id, state); err != nil {
		return nil, err
	}
	if st != nil && change.Kind != "" {
		st.emit("memory_change", change)
	} else if restore || change.Kind == "edit" || change.Kind == "prune" {
		if meta, ok := s.getSessionMeta(id); ok && meta.resumeID() != "" {
			return next.Messages, s.setTurnStatus(id, nil, nil)
		}
	}
	return next.Messages, nil
}

func (s *Server) handleMemoryRestore(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	_, run, err := s.startRun(id, "", ModelProfile{})
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	defer s.finishRun(run)
	meta, ok := s.getSessionMeta(id)
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "session not found"})
		return
	}
	memory, err := s.syncMemory(id, true, nil)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	var prompt string
	if proj, e := s.resolveProject(meta.ProjectID); e == nil {
		prompt, _ = s.buildSystemPrompt(meta, proj)
	}
	msgs, _ := s.toAPIMessages(prompt, memory, false)
	tokens := estimateTokensFromMessages(msgs)
	s.updateSessionContextTokens(id, tokens)
	writeJSON(w, 200, map[string]int{"tokens": tokens})
}

// Si se corta el proceso entre las dos sustituciones, el marcador obliga a
// volver a publicar la versión del servidor. Un JSONL anterior también podría
// ser válido, pero confundirlo con una poda perdería el último lote.
func (s *Server) publishMemory(id string, state memoryState) error {
	data, err := memoryJSONL(state.Current.Messages)
	if err != nil {
		return err
	}
	path := s.memoryPath(id)
	if err := safeResourceDir(filepath.Dir(path)); err != nil {
		return err
	}
	pending := s.statePath(id, "pending")
	if err := atomicData(pending, []byte("true"), 0600); err != nil {
		return err
	}
	if err := writeState(s.statePath(id, "memory"), state); err != nil {
		return err
	}
	if err := atomicData(path, data, 0644); err != nil {
		return err
	}
	if s.dropPrivilegesEnabled() {
		if err := os.Lchown(path, int(s.cfg.AgentUID), int(s.cfg.AgentGID)); err != nil {
			return err
		}
	}
	return os.Remove(pending)
}

// Una bifurcación hereda la versión ya consolidada cuando cabe en el corte.
// Nunca copia mensajes o resúmenes generados después de ese punto.
func (s *Server) forkMemory(id string, visible []HistoryMessage) (memoryVersion, error) {
	state, err := s.memoryState(id)
	if err != nil {
		return memoryVersion{}, err
	}
	for _, version := range []*memoryVersion{&state.Current, state.Previous} {
		if version == nil || version.Anchor > len(visible) {
			continue
		}
		v := *version
		if v.Through < 0 {
			return memoryVersion{}, errors.New("inconsistent memory index")
		}
		if extra := v.Through - len(visible); extra > 0 {
			if extra > len(v.Messages) {
				return memoryVersion{}, errors.New("inconsistent memory index")
			}
			v.Messages = v.Messages[:len(v.Messages)-extra]
			v.Through = len(visible)
		}
		return addVisible(v, visible[v.Through:]), nil
	}
	return addVisible(memoryVersion{}, visible), nil
}

func (s *Server) memoryChanges(id string) []memoryChange {
	var list struct {
		Changes []memoryChange `json:"changes"`
	}
	if err := readState(s.statePath(id, "memory"), &list); err != nil {
		return nil
	}
	return list.Changes
}

// applyMemoryCompaction reemplaza la memoria de trabajo activa por [compactMsg, recent...]
// conservando el historial visible y guardando la versión anterior para deshacer.
func (s *Server) applyMemoryCompaction(id string, compactMsg HistoryMessage, recent []HistoryMessage, kind, detail string, st *turnStream) ([]HistoryMessage, error) {
	state, err := s.memoryState(id)
	if err != nil {
		return nil, err
	}
	tail, err := s.historySince(id, state.Current.Through)
	if err != nil {
		return nil, err
	}
	prev := state.Current
	total := prev.Through + len(tail)
	if kind == "rescue" && len(prev.Messages) > 0 {
		state.Previous = &prev
	} else if kind == "compact" {
		state.Previous = nil
	}

	nextMsgs := make([]HistoryMessage, 0, 1+len(recent))
	compactMsg.JSONLIndex = nil
	compactMsg.Meta = nil
	nextMsgs = append(nextMsgs, compactMsg)
	for _, m := range recent {
		m.JSONLIndex = nil
		m.Meta = nil
		nextMsgs = append(nextMsgs, m)
	}
	state.Current = memoryVersion{
		Anchor:   total,
		Through:  total,
		Messages: nextMsgs,
	}
	var change memoryChange
	if detail != "" {
		change = memoryChange{
			Kind:   kind,
			Detail: detail,
			At:     time.Now().UTC().Format(time.RFC3339),
			Index:  total - 1,
		}
		state.Changes = append(state.Changes, change)
		if len(state.Changes) > 50 {
			state.Changes = state.Changes[len(state.Changes)-50:]
		}
	}
	if err := s.publishMemory(id, state); err != nil {
		return nil, err
	}
	if st != nil && change.Kind != "" {
		st.emit("memory_change", change)
	}
	return nextMsgs, nil
}
