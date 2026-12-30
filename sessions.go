package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// ---------- Proyectos (Workspace base + subcarpetas directas de PROJECTS_DIR) ----------

func isValidProjectName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	if name == "." || name == ".." || strings.EqualFold(name, "workspace") {
		return false
	}
	if strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	for i, r := range name {
		ok := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || (i > 0 && r == '.')
		if !ok {
			return false
		}
	}
	return true
}

func (s *Server) workspaceProject() ProjectInfo {
	return ProjectInfo{
		ID:          "workspace",
		Name:        "Workspace",
		Path:        s.cfg.WorkspaceAbs,
		IsWorkspace: true,
	}
}

func readSmallRegularFile(path string, maxBytes int64) ([]byte, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

// detectGitBranch reads the current branch from .git/HEAD without spawning git subprocesses.
// Supports regular repos, worktrees (.git file "gitdir: ...") and detached HEAD with pre-read caps.
func detectGitBranch(dir string) string {
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	gitDir := dotGit
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return ""
		}
		raw, ok := readSmallRegularFile(dotGit, 4096)
		if !ok {
			return ""
		}
		line := strings.TrimSpace(string(raw))
		if target, ok := strings.CutPrefix(line, "gitdir:"); ok {
			target = strings.TrimSpace(target)
			if target == "" {
				return ""
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(dir, target)
			}
			gitDir = filepath.Clean(target)
			// Only follow worktree gitdir pointers whose parent is a real directory under Projects/Workspace.
			if st, sErr := os.Lstat(gitDir); sErr != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
				return ""
			}
		} else {
			return ""
		}
	}
	headBytes, ok := readSmallRegularFile(filepath.Join(gitDir, "HEAD"), 4096)
	if !ok {
		return ""
	}
	head := strings.TrimSpace(string(headBytes))
	if ref, ok := strings.CutPrefix(head, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return branch
		}
		return ref
	}
	if len(head) >= 7 && isHexString(head) {
		return head[:7]
	}
	return ""
}

func (s *Server) listProjects() ([]ProjectInfo, error) {
	projects := []ProjectInfo{s.workspaceProject()}
	if s.cfg.ProjectsAbs == "" {
		return projects, nil
	}
	entries, err := os.ReadDir(s.cfg.ProjectsAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return projects, nil
		}
		return projects, err
	}

	var subs []ProjectInfo
	projBaseReal := filepath.Clean(s.cfg.ProjectsAbs)
	if realBase, err := filepath.EvalSymlinks(projBaseReal); err == nil {
		projBaseReal = realBase
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		fullPath := filepath.Join(s.cfg.ProjectsAbs, name)
		if e.Type()&os.ModeSymlink != 0 {
			realTarget, err := filepath.EvalSymlinks(fullPath)
			if err != nil || !isPathInsideBase(realTarget, projBaseReal) {
				continue
			}
			if info, sErr := os.Stat(realTarget); sErr != nil || !info.IsDir() {
				continue
			}
		} else if !e.IsDir() {
			continue
		}
		subs = append(subs, ProjectInfo{
			ID:        name,
			Name:      name,
			Path:      fullPath,
			GitBranch: detectGitBranch(fullPath),
		})
	}
	sort.Slice(subs, func(i, j int) bool {
		li, lj := strings.ToLower(subs[i].Name), strings.ToLower(subs[j].Name)
		if li != lj {
			return li < lj
		}
		return subs[i].Name < subs[j].Name
	})
	return append(projects, subs...), nil
}

func isSafeExistingProjectID(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if strings.ContainsAny(name, "/\\\x00") || strings.Contains(name, "..") {
		return false
	}
	return filepath.Base(name) == name
}

func (s *Server) resolveProject(projectID string) (ProjectInfo, error) {
	id := strings.TrimSpace(projectID)
	if id == "" || id == "workspace" {
		return s.workspaceProject(), nil
	}
	if s.cfg.ProjectsAbs == "" {
		return ProjectInfo{}, fmt.Errorf("PROJECTS_DIR is not configured")
	}
	if !isSafeExistingProjectID(id) {
		return ProjectInfo{}, fmt.Errorf("invalid project name: %q", id)
	}
	cleanBase := filepath.Clean(s.cfg.ProjectsAbs)
	target := filepath.Clean(filepath.Join(cleanBase, id))
	if !strings.HasPrefix(target, cleanBase+string(os.PathSeparator)) {
		return ProjectInfo{}, fmt.Errorf("project path outside PROJECTS_DIR")
	}
	realBase := cleanBase
	if rb, err := filepath.EvalSymlinks(cleanBase); err == nil {
		realBase = rb
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return ProjectInfo{}, fmt.Errorf("project %q not found", id)
	}
	if !isPathInsideBase(realTarget, realBase) {
		return ProjectInfo{}, fmt.Errorf("project %q resolves outside PROJECTS_DIR", id)
	}
	info, err := os.Stat(realTarget)
	if err != nil {
		return ProjectInfo{}, fmt.Errorf("project %q not found", id)
	}
	if !info.IsDir() {
		return ProjectInfo{}, fmt.Errorf("%q is not a directory", id)
	}
	return ProjectInfo{
		ID:        id,
		Name:      id,
		Path:      realTarget,
		GitBranch: detectGitBranch(realTarget),
	}, nil
}

// ---------- Multiple Sessions (/workspace/.diablet/sessions/) ----------

func isValidSessionID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
		if !ok {
			return false
		}
	}
	return true
}

func (s *Server) sessionsDir() string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "sessions")
}

func (s *Server) sessionsArchiveDir() string {
	return filepath.Join(s.sessionsDir(), "archive")
}

func computeContextPct(tokens, window int) int {
	if window <= 0 {
		window = defaultContextWindow
	}
	if tokens <= 0 {
		return 0
	}
	return (tokens * 100) / window
}

func (s *Server) sessionsIndexPath() string {
	return filepath.Join(s.sessionsDir(), "index.json")
}

func (s *Server) sessionFilePath(id string) string {
	return filepath.Join(s.sessionsDir(), id+".jsonl")
}

func (s *Server) legacyHistoryPath() string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "history.jsonl")
}

func generateSessionID() string {
	return fmt.Sprintf("s_%d_%s", time.Now().UTC().Unix(), randomHex(4))
}

func autoTitleFromText(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return defaultSessionTitle
	}
	// Quedarse con la primera línea no vacía y colapsar espacios.
	for _, line := range strings.Split(clean, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			clean = line
			break
		}
	}
	clean = strings.Join(strings.Fields(clean), " ")
	const maxRunes = 45
	if utf8.RuneCountInString(clean) <= maxRunes {
		return clean
	}
	runes := []rune(clean)
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}

func (s *Server) initSessions() error {
	defaultProfile := s.activeModelProfile()
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()

	if err := os.MkdirAll(s.sessionsDir(), 0o755); err != nil {
		return err
	}

	raw, err := os.ReadFile(s.sessionsIndexPath())
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var idx SessionsIndex
		if uErr := json.Unmarshal(raw, &idx); uErr != nil {
			return fmt.Errorf("parsing %s: %w", s.sessionsIndexPath(), uErr)
		}
		s.sessions = idx
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// Auto-migrate /workspace/.diablet/history.jsonl if present and no sessions exist yet.
	if len(s.sessions.Sessions) == 0 {
		legacyPath := s.legacyHistoryPath()
		if info, statErr := os.Stat(legacyPath); statErr == nil && info.Size() > 0 {
			legacyBytes, rErr := os.ReadFile(legacyPath)
			if rErr == nil && len(bytes.TrimSpace(legacyBytes)) > 0 {
				id := generateSessionID()
				destPath := s.sessionFilePath(id)
				if wErr := os.WriteFile(destPath, legacyBytes, 0o644); wErr != nil {
					return fmt.Errorf("migrating history.jsonl: %w", wErr)
				}

				title := "Migrated session"
				if msgs, mErr := readJSONLMessages(destPath); mErr == nil {
					for _, m := range msgs {
						if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
							title = autoTitleFromText(m.Content)
							break
						}
					}
				}
				now := time.Now().UTC().Format(time.RFC3339)
				ws := s.workspaceProject()
				s.sessions.Sessions = []SessionMeta{{
					history:     &sessionHistory{},
					ID:          id,
					ProviderID:  defaultProfile.ID,
					Model:       defaultProfile.Model,
					Title:       title,
					ProjectID:   ws.ID,
					ProjectPath: ws.Path,
					CreatedAt:   now,
					UpdatedAt:   now,
				}}
				if err := s.saveSessionsIndexLocked(); err != nil {
					return err
				}
				_ = os.Rename(legacyPath, legacyPath+".migrated")
				log.Printf("Migrated previous history.jsonl to session %s (%q)", id, title)
				return nil
			}
		}
	}

	// Pin provider/model selection once for pre-v1.1 sessions.
	migrated := false
	for i := range s.sessions.Sessions {
		meta := &s.sessions.Sessions[i]
		meta.history = &sessionHistory{}
		if meta.ProviderID == "" {
			meta.ProviderID, meta.Model = defaultProfile.ID, defaultProfile.Model
			migrated = true
		}
		if meta.LastTurn != nil && meta.LastTurn.State == "running" {
			if err := s.recoverInterruptedLocked(meta); err != nil {
				log.Printf("Could not recover interrupted turn for %s: %v", meta.ID, err)
				continue
			}
			migrated = true
		}
	}
	if migrated {
		return s.saveSessionsIndexLocked()
	}

	// Asegurar que existe index.json en disco aunque empiece vacío.
	if _, statErr := os.Stat(s.sessionsIndexPath()); errors.Is(statErr, os.ErrNotExist) {
		return s.saveSessionsIndexLocked()
	}
	return nil
}

// Al arrancar solo se cierran los huecos del último lote. Bash pudo producir
// efectos antes del corte, así que nunca se vuelve a ejecutar una orden aquí.
func (s *Server) recoverInterruptedLocked(meta *SessionMeta) error {
	if !isValidSessionID(meta.ID) {
		return errors.New("invalid session")
	}
	history, err := meta.history.since(s.sessionFilePath(meta.ID), 0)
	if err != nil {
		return err
	}
	id := meta.LastTurn.ID
	if len(history) == 0 {
		meta.LastTurn = nil
		return nil
	}
	last := history[len(history)-1]
	if last.Role == "assistant" && last.Meta != nil && last.Meta.RunID == id {
		// JSONL already recorded the final response even if the index wasn't updated yet.
		state := "done"
		if last.Meta.Stopped {
			state = "stopped"
		}
		meta.LastTurn = &turnStatus{id, state}
		return nil
	}
	i := len(history) - 1
	saved := make(map[string]bool)
	for ; i >= 0 && history[i].Role == "tool"; i-- {
		saved[history[i].ToolCallID] = true
	}
	reason := "Server restarted. Review history before continuing"
	if i >= 0 && history[i].Role == "assistant" {
		for _, tc := range history[i].ToolCalls {
			if saved[tc.ID] {
				continue
			}
			_, err := meta.history.append(s.sessionFilePath(meta.ID), HistoryMessage{
				Role: "tool", Name: tc.Function.Name, ToolCallID: tc.ID,
				Content: "[Server restarted. Result unknown. The command may have executed partially or completely.]",
			})
			if err != nil {
				return err
			}
			meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			reason = "Server restarted. Some commands have unconfirmed results. Verify side effects before continuing"
		}
	}
	meta.ResumeHash = s.resumeHash(meta.ID)
	meta.LastTurn = &turnStatus{id, "interrupted"}
	meta.Pause = &TurnMeta{RunID: id, PauseReason: reason, Model: meta.Model, ContextTokens: meta.ContextTokens}
	return nil
}

func (s *Server) saveSessionsIndexLocked() error {
	dir := s.sessionsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(s.sessions, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".index-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.sessionsIndexPath()); err != nil {
		return err
	}
	cleanupTmp = false

	return nil
}

func readJSONLMessages(path string) ([]HistoryMessage, error) {
	return readHistory(path, false)
}

// La interfaz puede mostrar un archivo dañado. Para alimentar la memoria
// o calcular los índices de nuevas entradas, fallar sin ignorar ninguna línea.
func readHistory(path string, strict bool) ([]HistoryMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		if !strict && errors.Is(err, os.ErrNotExist) {
			return []HistoryMessage{}, nil
		}
		return nil, err
	}
	defer f.Close()
	return decodeHistory(f, strict)
}

func decodeHistory(f *os.File, strict bool) ([]HistoryMessage, error) {
	msgs := []HistoryMessage{}
	reader := bufio.NewReader(f)
	lineNo := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var msg HistoryMessage
				if uErr := json.Unmarshal(trimmed, &msg); uErr != nil {
					if strict {
						return nil, fmt.Errorf("corrupted visible history at line %d: %w", lineNo, uErr)
					}
					log.Printf("warning: invalid line %d in %s (skipped): %v", lineNo, filepath.Base(f.Name()), uErr)
				} else {
					msgs = append(msgs, msg)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return msgs, nil
}

func withJSONLIndices(msgs []HistoryMessage) []HistoryMessage {
	out := make([]HistoryMessage, len(msgs))
	for i, m := range msgs {
		idx := i
		m.JSONLIndex = &idx
		out[i] = m
	}
	return out
}

func (m SessionMeta) resumeID() string {
	if m.Pause != nil {
		return m.Pause.RunID
	}
	if m.LastTurn != nil && m.LastTurn.State == "error" {
		return m.LastTurn.ID
	}
	return ""
}

// A fork may drop a partial batch. A continuation must never skip one:
// commands with missing results may already have run.
func completeHistoryLen(history []HistoryMessage) int {
	i := len(history) - 1
	results := make(map[string]bool)
	for ; i >= 0 && history[i].Role == "tool"; i-- {
		results[history[i].ToolCallID] = true
	}
	if i >= 0 && history[i].Role == "assistant" {
		for _, call := range history[i].ToolCalls {
			if call.ID == "" || !results[call.ID] {
				return i
			}
			delete(results, call.ID)
		}
	}
	return len(history)
}

func forkHistorySlice(history []HistoryMessage, upToIndex int) []HistoryMessage {
	if upToIndex < 0 || len(history) == 0 {
		return []HistoryMessage{}
	}
	end := upToIndex
	if end >= len(history) {
		end = len(history) - 1
	}
	// Si el corte cae en un assistant con tool_calls o en medio de sus respuestas tool,
	// incluir todas las respuestas role="tool" contiguas asociadas.
	for end+1 < len(history) && history[end+1].Role == "tool" {
		end++
	}
	n := completeHistoryLen(history[:end+1])
	out := make([]HistoryMessage, n)
	for i, m := range history[:n] {
		m.JSONLIndex = nil
		out[i] = m
	}
	return out
}

// Durante el servicio, soltar siempre el índice antes de esperar al JSONL.
// Solo se recuerda la posición del último corte validado, nunca el contenido.
type sessionHistory struct {
	mu      sync.RWMutex
	info    os.FileInfo
	count   int   // Entradas válidas, incluidas las añadidas tras el corte.
	through int   // Entradas hasta el corte.
	offset  int64 // Posición en bytes de ese mismo corte.
}

func (h *sessionHistory) matches(info os.FileInfo) bool {
	return h.info != nil && os.SameFile(h.info, info) && h.info.Size() == info.Size() &&
		h.info.ModTime().Equal(info.ModTime()) &&
		h.info.Sys().(*syscall.Stat_t).Ctim == info.Sys().(*syscall.Stat_t).Ctim
}

// Con el archivo recién abierto y mu tomado en exclusiva. Un reinicio, un
// cambio externo o un Undo que pida otro corte obligan a validar desde cero.
func (h *sessionHistory) scan(f *os.File, info os.FileInfo, through int) ([]HistoryMessage, error) {
	base := 0
	if through == h.through && h.matches(info) {
		if h.offset == info.Size() {
			return nil, nil
		}
		if _, err := f.Seek(h.offset, io.SeekStart); err != nil {
			return nil, err
		}
		base = through
	}
	msgs, err := decodeHistory(f, true)
	if err != nil {
		return nil, err
	}
	h.info, h.offset = info, info.Size()
	h.count = base + len(msgs)
	h.through = h.count
	if through < 0 || through > h.count {
		return nil, errors.New("visible history does not match saved version")
	}
	return msgs[through-base:], nil
}

func (h *sessionHistory) since(path string, through int) ([]HistoryMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	return h.scan(f, info, through)
}

func (s *Server) historySince(id string, through int) ([]HistoryMessage, error) {
	meta, ok := s.getSessionMeta(id)
	if !ok {
		return nil, os.ErrNotExist
	}
	return meta.history.since(s.sessionFilePath(id), through)
}

// Detect direct edits, including same-size replacements, across restarts.
// Only resumable turns need a fingerprint. Never follow editable symlinks.
func (s *Server) resumeHash(id string) string {
	f, err := os.Open(s.sessionFilePath(id))
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	memory, _ := s.readEditable(id, 0)
	h.Write([]byte{0})
	h.Write(memory)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// A continuation is tied to the saved history, not to the selected model.
func (s *Server) resumeHistoryLen(session SessionMeta) (int, error) {
	history, err := s.historySince(session.ID, 0)
	if err != nil {
		return 0, err
	}
	if len(history) == 0 || completeHistoryLen(history) != len(history) ||
		session.ResumeHash != "" && session.ResumeHash != s.resumeHash(session.ID) {
		if err := s.setTurnStatus(session.ID, nil, nil); err != nil {
			return 0, err
		}
		return 0, errors.New("history changed or incomplete tool batch")
	}
	return len(history), nil
}

func (s *Server) readSessionHistory(sessionID string) ([]HistoryMessage, error) {
	meta, ok := s.getSessionMeta(sessionID)
	if !ok {
		return nil, os.ErrNotExist
	}
	meta.history.mu.RLock()
	defer meta.history.mu.RUnlock()
	return readJSONLMessages(s.sessionFilePath(sessionID))
}

func (s *Server) appendSessionHistory(sessionID string, msg HistoryMessage) (int, error) {
	meta, ok := s.getSessionMeta(sessionID)
	if !ok {
		return -1, os.ErrNotExist
	}
	idx, err := meta.history.append(s.sessionFilePath(sessionID), msg)
	if err != nil {
		return -1, err
	}

	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	for i := range s.sessions.Sessions {
		m := &s.sessions.Sessions[i]
		if m.ID == sessionID {
			if m.resumeID() != "" {
				m.LastTurn, m.Pause, m.ResumeHash = nil, nil, ""
			}
			m.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			_ = s.saveSessionsIndexLocked()
			break
		}
	}
	return idx, nil
}

func (h *sessionHistory) append(path string, msg HistoryMessage) (int, error) {
	msg.JSONLIndex = nil
	if msg.Meta != nil {
		mCopy := *msg.Meta
		mCopy.JSONLIndex = nil
		msg.Meta = &mCopy
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return -1, err
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return -1, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return -1, err
	}
	if !h.matches(info) {
		if _, err := h.scan(f, info, 0); err != nil {
			return -1, err
		}
	}
	if info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			return -1, err
		}
		if last[0] != '\n' {
			data = append([]byte{'\n'}, data...)
		}
	}

	newIndex := h.count
	h.info = nil // Una escritura parcial obliga a revalidar el archivo.
	data = append(data, '\n')
	if _, err := f.Write(data); err != nil {
		return -1, err
	}
	if after, err := f.Stat(); err == nil && after.Size() == info.Size()+int64(len(data)) {
		h.info = after
		h.count++
	}
	return newIndex, nil
}

func (s *Server) updateSessionContextTokens(sessionID string, tokens int) (SessionMeta, bool) {
	if tokens < 0 {
		tokens = 0
	}
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	for i := range s.sessions.Sessions {
		if s.sessions.Sessions[i].ID == sessionID {
			s.sessions.Sessions[i].ContextTokens = tokens
			_ = s.saveSessionsIndexLocked()
			return s.sessions.Sessions[i], true
		}
	}
	return SessionMeta{}, false
}

func (s *Server) backupSessionFile(sessionID string) (string, error) {
	meta, ok := s.getSessionMeta(sessionID)
	if !ok {
		return "", os.ErrNotExist
	}
	meta.history.mu.RLock()
	raw, err := os.ReadFile(s.sessionFilePath(sessionID))
	meta.history.mu.RUnlock()
	if err != nil {
		return "", err
	}

	archiveDir := s.sessionsArchiveDir()
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return "", fmt.Errorf("creating archive directory: %w", err)
	}

	ts := time.Now().Format("20060102-150405")
	baseName := fmt.Sprintf("%s-%s.jsonl", sessionID, ts)
	destPath := filepath.Join(archiveDir, baseName)
	if _, statErr := os.Stat(destPath); statErr == nil {
		baseName = fmt.Sprintf("%s-%s-%s.jsonl", sessionID, ts, randomHex(2))
		destPath = filepath.Join(archiveDir, baseName)
	}
	if err := os.WriteFile(destPath, raw, 0o644); err != nil {
		return "", fmt.Errorf("writing backup %s: %w", destPath, err)
	}

	return baseName, nil
}

func (s *Server) createSession(req createSessionRequest) (SessionMeta, error) {
	profile, err := s.sessionProfile(strings.TrimSpace(req.ProviderID), strings.TrimSpace(req.Model))
	if err != nil {
		return SessionMeta{}, err
	}
	proj, err := s.resolveProject(req.ProjectID)
	if err != nil {
		return SessionMeta{}, err
	}
	cleanTitle := strings.TrimSpace(req.Title)
	if cleanTitle == "" {
		cleanTitle = defaultSessionTitle
	}

	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()

	now := time.Now().UTC().Format(time.RFC3339)
	initialThinking := normalizeThinkingLevel(req.ThinkingLevel)
	if strings.TrimSpace(req.ThinkingLevel) == "" {
		initialThinking = normalizeThinkingLevel(profile.DefaultThinkingLevel)
	}
	if initialThinking != "" && !profile.SupportsThinkingLevel(initialThinking) {
		initialThinking = ""
	}
	meta := SessionMeta{
		DeviceID:      req.deviceID,
		history:       &sessionHistory{},
		ID:            generateSessionID(),
		Title:         cleanTitle,
		ProviderID:    profile.ID,
		Model:         profile.Model,
		PromptMode:    normalizePromptMode(req.PromptMode),
		ThinkingLevel: initialThinking,
		NoTrace:       req.NoTrace,
		ProjectID:     proj.ID,
		ProjectPath:   proj.Path,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	path := s.sessionFilePath(meta.ID)
	if err := os.WriteFile(path, []byte{}, 0o644); err != nil {
		return SessionMeta{}, err
	}

	s.sessions.Sessions = append([]SessionMeta{meta}, s.sessions.Sessions...)
	if err := s.saveSessionsIndexLocked(); err != nil {
		return SessionMeta{}, err
	}
	return meta, nil
}

func (s *Server) createForkedSession(src SessionMeta, title string, msgs []HistoryMessage, work memoryVersion, contextTokens int) (SessionMeta, error) {
	dir := s.sessionsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return SessionMeta{}, err
	}

	var buf bytes.Buffer
	for _, m := range msgs {
		m.JSONLIndex = nil
		b, err := json.Marshal(m)
		if err != nil {
			return SessionMeta{}, err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}

	now := time.Now().UTC().Format(time.RFC3339)
	newMeta := SessionMeta{
		history:       &sessionHistory{},
		ID:            generateSessionID(),
		Title:         title,
		ProjectID:     src.ProjectID,
		ProjectPath:   src.ProjectPath,
		CreatedAt:     now,
		UpdatedAt:     now,
		ContextTokens: contextTokens,
		ForkedFrom:    src.ID,
		PromptMode:    normalizePromptMode(src.PromptMode),
		ThinkingLevel: normalizeThinkingLevel(src.ThinkingLevel),
		NoTrace:       src.NoTrace,
		ProviderID:    src.ProviderID,
		Model:         src.Model,
	}

	destPath := s.sessionFilePath(newMeta.ID)
	if err := atomicData(destPath, buf.Bytes(), 0644); err != nil {
		return SessionMeta{}, err
	}
	if err := s.publishMemory(newMeta.ID, memoryState{Current: work}); err != nil {
		s.removeSessionFiles(newMeta.ID)
		return SessionMeta{}, err
	}

	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()
	s.sessions.Sessions = append([]SessionMeta{newMeta}, s.sessions.Sessions...)
	if err := s.saveSessionsIndexLocked(); err != nil {
		s.sessions.Sessions = s.sessions.Sessions[1:]
		s.removeSessionFiles(newMeta.ID)
		return SessionMeta{}, err
	}
	return newMeta, nil
}

func (s *Server) getSessionMeta(id string) (SessionMeta, bool) {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for _, sm := range s.sessions.Sessions {
		if sm.ID == id {
			return sm, true
		}
	}
	return SessionMeta{}, false
}

func (s *Server) listSessionsSorted(projectFilter string) []SessionMeta {
	s.sessionsMu.RLock()

	out := make([]SessionMeta, 0, len(s.sessions.Sessions))
	for _, sm := range s.sessions.Sessions {
		if projectFilter != "" && sm.ProjectID != projectFilter {
			continue
		}
		out = append(out, sm)
	}
	s.sessionsMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out
}

func (s *Server) maybeAutoTitleSession(id, firstUserText string) (SessionMeta, bool) {
	s.sessionsMu.Lock()
	defer s.sessionsMu.Unlock()

	for i := range s.sessions.Sessions {
		if s.sessions.Sessions[i].ID == id {
			cur := strings.TrimSpace(s.sessions.Sessions[i].Title)
			if cur == "" || cur == defaultSessionTitle {
				s.sessions.Sessions[i].Title = autoTitleFromText(firstUserText)
				s.sessions.Sessions[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
				_ = s.saveSessionsIndexLocked()
				return s.sessions.Sessions[i], true
			}
			return s.sessions.Sessions[i], false
		}
	}
	return SessionMeta{}, false
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		projects, err := s.listProjects()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"projects":             projects,
			"projects_dir_enabled": s.cfg.ProjectsAbs != "",
		})

	case http.MethodPost:
		if s.cfg.ProjectsAbs == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "PROJECTS_DIR is not configured"})
			return
		}
		var req createProjectRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
		name := strings.TrimSpace(req.Name)
		if !isValidProjectName(name) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid project name (use only letters, numbers, '-', '_', or internal '.'; no '/' or '..')"})
			return
		}

		if err := os.MkdirAll(s.cfg.ProjectsAbs, 0o755); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not prepare PROJECTS_DIR: " + err.Error()})
			return
		}
		cleanBase := filepath.Clean(s.cfg.ProjectsAbs)
		target := filepath.Clean(filepath.Join(cleanBase, name))
		if !strings.HasPrefix(target, cleanBase+string(os.PathSeparator)) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid project path"})
			return
		}
		if err := os.Mkdir(target, 0o755); err != nil {
			if errors.Is(err, os.ErrExist) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "a project with that name already exists"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create project: " + err.Error()})
			return
		}
		s.chownAgent(target)

		proj := ProjectInfo{ID: name, Name: name, Path: target}
		projects, _ := s.listProjects()
		writeJSON(w, http.StatusCreated, map[string]any{
			"project":  proj,
			"projects": projects,
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		projectFilter := strings.TrimSpace(r.URL.Query().Get("project"))
		writeJSON(w, http.StatusOK, map[string]any{
			"sessions":         s.listSessionsSorted(projectFilter),
			"running_sessions": s.runningSessionIDs(),
		})

	case http.MethodPost:
		var req createSessionRequest
		if r.Body != nil {
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
				return
			}
		}
		meta, err := s.createSession(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"session":  meta,
			"sessions": s.listSessionsSorted(""),
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func extractSessionIDFromArchiveName(filename string) string {
	stem := strings.TrimSuffix(filename, ".jsonl")
	parts := strings.Split(stem, "-")
	// Formato <id>-YYYYMMDD-HHMMSS-<4hex>
	if len(parts) >= 4 && len(parts[len(parts)-1]) == 4 && isHexString(parts[len(parts)-1]) &&
		len(parts[len(parts)-2]) == 6 && isAllDigits(parts[len(parts)-2]) &&
		len(parts[len(parts)-3]) == 8 && isAllDigits(parts[len(parts)-3]) {
		return strings.Join(parts[:len(parts)-3], "-")
	}
	// Formato <id>-YYYYMMDD-HHMMSS
	if len(parts) >= 3 && len(parts[len(parts)-1]) == 6 && isAllDigits(parts[len(parts)-1]) &&
		len(parts[len(parts)-2]) == 8 && isAllDigits(parts[len(parts)-2]) {
		return strings.Join(parts[:len(parts)-2], "-")
	}
	return stem
}

func matchesAllTerms(lowerText string, terms []string) bool {
	for _, t := range terms {
		if !strings.Contains(lowerText, t) {
			return false
		}
	}
	return true
}

func buildSearchSnippet(raw string, terms []string, exactPhrase string) string {
	clean := strings.Join(strings.Fields(raw), " ")
	if clean == "" {
		return ""
	}
	runes := []rune(clean)
	const maxRunes = 160
	if len(runes) <= maxRunes {
		return clean
	}

	lowerRunes := []rune(strings.ToLower(clean))
	lowerStr := string(lowerRunes)

	// Buscar primero frase exacta; si no, la primera aparición de cualquier término.
	bytePos := -1
	if exactPhrase != "" {
		bytePos = strings.Index(lowerStr, exactPhrase)
	}
	if bytePos < 0 {
		for _, t := range terms {
			if p := strings.Index(lowerStr, t); p >= 0 && (bytePos < 0 || p < bytePos) {
				bytePos = p
			}
		}
	}
	runePos := 0
	if bytePos > 0 {
		runePos = utf8.RuneCountInString(lowerStr[:bytePos])
	}
	if runePos >= len(runes) {
		runePos = 0
	}

	start := runePos - 50
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
		start = end - maxRunes
		if start < 0 {
			start = 0
		}
	}

	snippet := string(runes[start:end])
	if start > 0 {
		snippet = "…" + snippet
	}
	if end < len(runes) {
		snippet = snippet + "…"
	}
	return snippet
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "\n[... excerpt truncated ...]"
}

func extractBashCommands(tcs []ToolCall) string {
	if len(tcs) == 0 {
		return ""
	}
	var cmds []string
	for _, tc := range tcs {
		var args bashArgs
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err == nil && strings.TrimSpace(args.Command) != "" {
			cmds = append(cmds, strings.TrimSpace(args.Command))
		} else if strings.TrimSpace(tc.Function.Arguments) != "" {
			cmds = append(cmds, strings.TrimSpace(tc.Function.Arguments))
		}
	}
	return strings.Join(cmds, "\n")
}

func scanJSONLForSearch(
	path string,
	meta SessionMeta,
	sessionExists bool,
	archived bool,
	archiveFile string,
	terms []string,
	exactPhrase string,
) []searchResultItem {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var hits []searchResultItem
	reader := bufio.NewReader(f)
	idx := 0

	for {
		line, rErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var msg HistoryMessage
				if uErr := json.Unmarshal(trimmed, &msg); uErr == nil {
					curIdx := idx
					idx++

					addHit := func(role, text string) {
						low := strings.ToLower(text)
						if !matchesAllTerms(low, terms) {
							return
						}
						score := 1
						if exactPhrase != "" && strings.Contains(low, exactPhrase) {
							score = 2
						}
						item := searchResultItem{
							SessionID:     meta.ID,
							SessionTitle:  meta.Title,
							ProjectID:     meta.ProjectID,
							Role:          role,
							JSONLIndex:    curIdx,
							Archived:      archived,
							ArchiveFile:   archiveFile,
							SessionExists: sessionExists,
							UpdatedAt:     meta.UpdatedAt,
							Snippet:       buildSearchSnippet(text, terms, exactPhrase),
							score:         score,
						}
						if archived {
							item.FullText = truncateRunes(strings.TrimSpace(text), 6000)
						}
						hits = append(hits, item)
					}

					switch msg.Role {
					case "user", "compact":
						if msg.Content != "" {
							addHit("user", msg.Content)
						}
					case "assistant":
						matchedAssistant := false
						if msg.Content != "" {
							low := strings.ToLower(msg.Content)
							if matchesAllTerms(low, terms) {
								addHit("assistant", msg.Content)
								matchedAssistant = true
							}
						}
						if cmds := extractBashCommands(msg.ToolCalls); cmds != "" {
							lowCmd := strings.ToLower(cmds)
							if matchesAllTerms(lowCmd, terms) {
								addHit("bash", "$ "+cmds)
							} else if !matchedAssistant && msg.Content != "" {
								combined := msg.Content + "\n$ " + cmds
								if matchesAllTerms(strings.ToLower(combined), terms) {
									addHit("assistant", combined)
								}
							}
						}
					case "tool":
						if msg.Content != "" {
							addHit("bash", msg.Content)
						}
					}
				}
			}
		}
		if rErr != nil {
			break
		}
	}
	return hits
}

func (s *Server) handleSessionsSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(q) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{
			"query":   q,
			"results": []searchResultItem{},
		})
		return
	}

	projectFilter := strings.TrimSpace(r.URL.Query().Get("project"))
	includeArchived := true
	if rawInc := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("include_archived"))); rawInc == "false" || rawInc == "0" {
		includeArchived = false
	}

	exactPhrase := strings.ToLower(strings.Join(strings.Fields(q), " "))
	terms := strings.Fields(exactPhrase)
	if len(terms) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"query":   q,
			"results": []searchResultItem{},
		})
		return
	}

	allSessions := s.listSessionsSorted("")
	sessionMap := make(map[string]SessionMeta, len(allSessions))
	for _, sm := range allSessions {
		sessionMap[sm.ID] = sm
	}

	results := make([]searchResultItem, 0)

	// 1. Sesiones activas: título + contenido JSONL
	for _, sm := range allSessions {
		if projectFilter != "" && sm.ProjectID != projectFilter {
			continue
		}
		titleLower := strings.ToLower(sm.Title)
		if sm.Title != "" && matchesAllTerms(titleLower, terms) {
			score := 3
			if strings.Contains(titleLower, exactPhrase) {
				score = 4
			}
			results = append(results, searchResultItem{
				SessionID:     sm.ID,
				SessionTitle:  sm.Title,
				ProjectID:     sm.ProjectID,
				Role:          "user",
				JSONLIndex:    0,
				Archived:      false,
				SessionExists: true,
				TitleMatch:    true,
				UpdatedAt:     sm.UpdatedAt,
				Snippet:       buildSearchSnippet(sm.Title, terms, exactPhrase),
				score:         score,
			})
		}

		path := s.sessionFilePath(sm.ID)
		hits := scanJSONLForSearch(path, sm, true, false, "", terms, exactPhrase)
		results = append(results, hits...)
	}

	// 2. Compacted backups in /workspace/.diablet/sessions/archive/
	if includeArchived {
		archiveDir := s.sessionsArchiveDir()
		entries, err := os.ReadDir(archiveDir)
		if err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
					continue
				}
				archName := e.Name()
				sid := extractSessionIDFromArchiveName(archName)
				meta, exists := sessionMap[sid]
				if !exists {
					updatedAt := ""
					if info, sErr := e.Info(); sErr == nil {
						updatedAt = info.ModTime().UTC().Format(time.RFC3339)
					}
					meta = SessionMeta{
						ID:        sid,
						Title:     archName,
						ProjectID: "",
						UpdatedAt: updatedAt,
					}
				} else if info, sErr := e.Info(); sErr == nil && meta.UpdatedAt == "" {
					meta.UpdatedAt = info.ModTime().UTC().Format(time.RFC3339)
				}
				if projectFilter != "" && meta.ProjectID != projectFilter {
					continue
				}
				archPath := filepath.Join(archiveDir, archName)
				hits := scanJSONLForSearch(archPath, meta, exists, true, archName, terms, exactPhrase)
				results = append(results, hits...)
			}
		}
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		if results[i].UpdatedAt != results[j].UpdatedAt {
			return results[i].UpdatedAt > results[j].UpdatedAt
		}
		if results[i].Archived != results[j].Archived {
			return !results[i].Archived
		}
		return results[i].JSONLIndex > results[j].JSONLIndex
	})

	if len(results) > maxSearchResults {
		results = results[:maxSearchResults]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"query":   q,
		"results": results,
	})
}

func (s *Server) removeSessionFiles(id string) {
	_ = os.Remove(s.memoryPath(id))
	for _, kind := range []string{"memory", "usage", "context", "pending"} {
		_ = os.Remove(s.statePath(id, kind))
	}
	_ = os.Remove(s.sessionFilePath(id))
}

func (s *Server) handleSessionByID(w http.ResponseWriter, r *http.Request) {
	rawPath := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/sessions/"))
	if id, ok := strings.CutSuffix(rawPath, "/export"); ok && isValidSessionID(id) {
		s.handleExport(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(rawPath, "/context"); ok && isValidSessionID(id) {
		s.handleContext(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(rawPath, "/memory/restore"); ok && isValidSessionID(id) {
		s.handleMemoryRestore(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(rawPath, "/stream"); ok && isValidSessionID(id) {
		s.handleChatStream(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(rawPath, "/intervention"); ok && isValidSessionID(id) {
		s.handleIntervention(w, r, id)
		return
	}
	if strings.HasSuffix(rawPath, "/compact") {
		id := strings.TrimSpace(strings.TrimSuffix(rawPath, "/compact"))
		if !isValidSessionID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session_id"})
			return
		}
		s.handleSessionCompact(w, r, id)
		return
	}
	if strings.HasSuffix(rawPath, "/fork") {
		id := strings.TrimSpace(strings.TrimSuffix(rawPath, "/fork"))
		if !isValidSessionID(id) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session_id"})
			return
		}
		s.handleSessionFork(w, r, id)
		return
	}

	id := rawPath
	if !isValidSessionID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session_id"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		running, cursor := s.chatCursor(id)
		meta, ok := s.getSessionMeta(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		msgs, err := s.readSessionHistory(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		// El historial sigue siendo legible aunque falte el proveedor o el proyecto.
		activeProfile, _ := s.sessionProfile(meta.ProviderID, meta.Model)
		ctxWin := activeProfile.ContextWindowTokens()
		ctxTokens := meta.ContextTokens
		if ctxTokens == 0 && len(msgs) > 0 {
			var sysPrompt string
			if proj, pErr := s.resolveProject(meta.ProjectID); pErr == nil {
				sysPrompt, _ = s.buildSystemPrompt(meta, proj)
			}
			apiMsgs, _ := s.toAPIMessages(sysPrompt, msgs, false)
			ctxTokens = estimateTokensFromMessages(apiMsgs)
		}
		meta.ContextTokens = ctxTokens
		writeJSON(w, http.StatusOK, map[string]any{
			"session":        meta,
			"messages":       withJSONLIndices(msgs),
			"running":        running,
			"active_turn":    cursor,
			"memory_changes": s.memoryChanges(id),
			"context": SessionContextInfo{
				Tokens: ctxTokens,
				Window: ctxWin,
				Pct:    computeContextPct(ctxTokens, ctxWin),
			},
		})

	case http.MethodPatch:
		var req patchSessionRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
		var selection *ModelProfile
		if req.ProviderID != nil || req.Model != nil {
			if req.ProviderID == nil || req.Model == nil || strings.TrimSpace(*req.ProviderID) == "" || strings.TrimSpace(*req.Model) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide provider_id and model together"})
				return
			}
			m, err := s.sessionProfile(strings.TrimSpace(*req.ProviderID), strings.TrimSpace(*req.Model))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			selection = &m
		}
		var newProj *ProjectInfo
		if req.ProjectID != nil {
			p, err := s.resolveProject(*req.ProjectID)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			newProj = &p
		}

		s.sessionsMu.Lock()
		idx := -1
		for i := range s.sessions.Sessions {
			if s.sessions.Sessions[i].ID == id {
				idx = i
				break
			}
		}
		if idx == -1 {
			s.sessionsMu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		if (req.ProjectID != nil || req.ProviderID != nil || req.Model != nil) && s.isSessionRunning(id) {
			s.sessionsMu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "wait for the active turn to finish before changing project or model"})
			return
		}
		before := s.sessions.Sessions[idx]
		if selection != nil {
			s.sessions.Sessions[idx].ProviderID, s.sessions.Sessions[idx].Model = selection.ID, selection.Model
			if req.ThinkingLevel == nil && s.sessions.Sessions[idx].ThinkingLevel != "" && !selection.SupportsThinkingLevel(s.sessions.Sessions[idx].ThinkingLevel) {
				s.sessions.Sessions[idx].ThinkingLevel = ""
			}
		}
		if req.Title != nil {
			t := strings.TrimSpace(*req.Title)
			if t == "" {
				t = defaultSessionTitle
			}
			s.sessions.Sessions[idx].Title = t
		}
		if newProj != nil {
			s.sessions.Sessions[idx].ProjectID = newProj.ID
			s.sessions.Sessions[idx].ProjectPath = newProj.Path
		}
		if req.PromptMode != nil {
			s.sessions.Sessions[idx].PromptMode = normalizePromptMode(*req.PromptMode)
		}
		if req.ThinkingLevel != nil {
			s.sessions.Sessions[idx].ThinkingLevel = normalizeThinkingLevel(*req.ThinkingLevel)
		}
		if req.NoTrace != nil {
			s.sessions.Sessions[idx].NoTrace = *req.NoTrace
		}
		s.sessions.Sessions[idx].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		updated := s.sessions.Sessions[idx]
		if err := s.saveSessionsIndexLocked(); err != nil {
			s.sessions.Sessions[idx] = before
			s.sessionsMu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		s.sessionsMu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"session":  updated,
			"sessions": s.listSessionsSorted(""),
		})

	case http.MethodDelete:
		purge := r.URL.Query().Get("purge") == "1" || strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("purge")), "true")
		if purge {
			s.sessionsMu.Lock()
			s.runMu.Lock()
			s.scoutMu.Lock()
			if len(s.activeRuns) > 0 || len(s.scoutActive) > 0 {
				s.scoutMu.Unlock()
				s.runMu.Unlock()
				s.sessionsMu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]string{"error": "wait for active runs to finish before purging a session"})
				return
			}
			idx := -1
			for i := range s.sessions.Sessions {
				if s.sessions.Sessions[i].ID == id {
					idx = i
					break
				}
			}
			if idx == -1 {
				s.scoutMu.Unlock()
				s.runMu.Unlock()
				s.sessionsMu.Unlock()
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
				return
			}
			exclusiveFiles, err := s.collectSessionExclusiveArtifactsLocked(id)
			if err != nil {
				s.scoutMu.Unlock()
				s.runMu.Unlock()
				s.sessionsMu.Unlock()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			removed := s.sessions.Sessions[idx]
			s.sessions.Sessions = append(s.sessions.Sessions[:idx], s.sessions.Sessions[idx+1:]...)
			if err := s.saveSessionsIndexLocked(); err != nil {
				// Restore index entry on persistence failure before touching files.
				s.sessions.Sessions = append(s.sessions.Sessions[:idx], append([]SessionMeta{removed}, s.sessions.Sessions[idx:]...)...)
				s.scoutMu.Unlock()
				s.runMu.Unlock()
				s.sessionsMu.Unlock()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			s.forgetStreamsLocked(id)
			s.removeSessionFiles(id)
			purged := s.removePurgeFiles(exclusiveFiles)
			s.scoutMu.Unlock()
			s.runMu.Unlock()
			s.sessionsMu.Unlock()

			writeJSON(w, http.StatusOK, map[string]any{
				"deleted_id": id,
				"sessions":   s.listSessionsSorted(""),
				"purged":     purged,
			})
			return
		}

		s.sessionsMu.Lock()
		if s.isSessionRunning(id) {
			s.sessionsMu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "stop the active run before deleting this session"})
			return
		}
		idx := -1
		for i := range s.sessions.Sessions {
			if s.sessions.Sessions[i].ID == id {
				idx = i
				break
			}
		}
		if idx == -1 {
			s.sessionsMu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		s.sessions.Sessions = append(s.sessions.Sessions[:idx], s.sessions.Sessions[idx+1:]...)
		s.forgetStreams(id)
		s.removeSessionFiles(id)
		if err := s.saveSessionsIndexLocked(); err != nil {
			s.sessionsMu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		s.sessionsMu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"deleted_id": id,
			"sessions":   s.listSessionsSorted(""),
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func trimUTF8Head(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func trimUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := len(s) - maxBytes
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

func compactionMaxChars(ctxWindow int) int {
	if ctxWindow <= 0 {
		ctxWindow = defaultContextWindow
	}
	maxChars := ctxWindow*2 - 4000
	if maxChars < 8000 {
		maxChars = 8000
	}
	if maxChars > 320000 {
		maxChars = 320000
	}
	return maxChars
}

// splitHistoryForCompaction divide la memoria de trabajo en (antiguo, reciente)
// respetando lotes atómicos assistant+tool para no dejar tool_calls huérfanos.
func splitHistoryForCompaction(history []HistoryMessage, ctxWindow int, emergency bool) ([]HistoryMessage, []HistoryMessage) {
	if len(history) == 0 {
		return nil, nil
	}
	var units [][]HistoryMessage
	for i := 0; i < len(history); {
		if history[i].Role == "assistant" && len(history[i].ToolCalls) > 0 {
			j := i + 1
			for j < len(history) && history[j].Role == "tool" {
				j++
			}
			units = append(units, history[i:j])
			i = j
			continue
		}
		units = append(units, history[i:i+1])
		i++
	}
	minUnits := 4
	if emergency {
		minUnits = 2
	}
	if len(units) < minUnits {
		return history, nil
	}

	unitTokens := make([]int, len(units))
	totalTokens := 0
	for i, u := range units {
		toks := 0
		for _, m := range u {
			toks += estimateTokensFromText(m.Content, m.ToolCalls) + 8
		}
		unitTokens[i] = toks
		totalTokens += toks
	}

	if ctxWindow <= 0 {
		ctxWindow = defaultContextWindow
	}
	keepBudget := ctxWindow / 5
	if keepBudget < 1024 {
		keepBudget = 1024
	}
	if keepBudget > 16000 {
		keepBudget = 16000
	}
	if half := totalTokens / 2; half < keepBudget {
		keepBudget = half
	}

	splitIdx := len(units)
	keptTokens := 0
	for u := len(units) - 1; u >= 1; u-- {
		if keptTokens+unitTokens[u] > keepBudget {
			break
		}
		keptTokens += unitTokens[u]
		splitIdx = u
	}
	if splitIdx >= len(units) {
		return history, nil
	}

	var older, recent []HistoryMessage
	for _, u := range units[:splitIdx] {
		older = append(older, u...)
	}
	for _, u := range units[splitIdx:] {
		recent = append(recent, u...)
	}
	return older, recent
}

func buildCompactionMessages(history []HistoryMessage, focus string, ctxWindow int, maxChars int, keptRecent int) []APIMessage {
	var entries []string
	for _, m := range history {
		switch m.Role {
		case "compact":
			entries = append(entries, "[Previous compacted summary]\n"+strings.TrimSpace(m.Content))
		case "user":
			entries = append(entries, "[User]\n"+strings.TrimSpace(m.Content))
		case "assistant":
			var sb strings.Builder
			sb.WriteString("[Assistant]")
			if strings.TrimSpace(m.Content) != "" {
				sb.WriteString("\n")
				sb.WriteString(strings.TrimSpace(m.Content))
			}
			for _, tc := range m.ToolCalls {
				var args bashArgs
				cmdStr := tc.Function.Arguments
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err == nil && strings.TrimSpace(args.Command) != "" {
					cmdStr = args.Command
				}
				sb.WriteString("\n$ " + strings.TrimSpace(cmdStr))
			}
			entries = append(entries, sb.String())
		case "tool":
			content := strings.TrimSpace(m.Content)
			if len(content) > 6000 {
				content = trimUTF8Head(content, 3000) + "\n[... middle output truncated for compaction ...]\n" + trimUTF8Tail(content, 2000)
			}
			var sb strings.Builder
			sb.WriteString("[Bash output]\n")
			sb.WriteString(content)
			if len(m.Images) > 0 {
				sb.WriteString("\nCaptured images:")
				for _, img := range m.Images {
					sb.WriteString(fmt.Sprintf("\n- %s (%s)", img.OriginalPath, img.URL))
				}
			}
			entries = append(entries, sb.String())
		}
	}

	transcript := strings.Join(entries, "\n\n---\n\n")
	if maxChars <= 0 {
		maxChars = compactionMaxChars(ctxWindow)
	}
	if len(transcript) > maxChars {
		headLen := maxChars / 4
		tailLen := maxChars - headLen
		transcript = trimUTF8Head(transcript, headLen) + "\n\n[... middle history omitted to fit context window ...]\n\n" + trimUTF8Tail(transcript, tailLen)
	}

	sysPrompt := strings.TrimSpace(`You are Diablet's context compactor.
Produce a dense, accurate, no-filler technical handoff (in the same language as the conversation) to resume this session from scratch with minimal tokens.
Use these exact 5 sections with concise, concrete bullet points:
1. **Current operator goal**
2. **Decisions made and key rejections**
3. **Relevant files** (exact paths created, modified, or referenced in project/workspace)
4. **Current state** (tests run, open errors, and browser/service status if applicable)
5. **Concrete next step**

Do not invent facts, omit pleasantries or introductions, and preserve exact commands, verified values (IDs, numbers, hashes, ports), file names, and active technical constraints.`)
	if keptRecent > 0 {
		sysPrompt += fmt.Sprintf("\nThe %d most recent messages of the turn remain intact below; summarize earlier facts here without losing important early details.", keptRecent)
	}

	var userPrompt strings.Builder
	if strings.TrimSpace(focus) != "" {
		userPrompt.WriteString("Explicit operator focus for compaction (preserve everything related to this focus in detail):\n")
		userPrompt.WriteString(strings.TrimSpace(focus))
		userPrompt.WriteString("\n\n")
	}
	userPrompt.WriteString("Working memory to compact:\n\n")
	userPrompt.WriteString(transcript)

	return []APIMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt.String()},
	}
}

func (s *Server) summarizeForCompaction(
	ctx context.Context,
	sessionID string,
	profile ModelProfile,
	older []HistoryMessage,
	focus string,
	ctxWin int,
	keptRecent int,
	trace *traceBatch,
) (string, error) {
	budget := compactionMaxChars(ctxWin)
	for attempt := 0; attempt < 2; attempt++ {
		compactMsgs := buildCompactionMessages(older, focus, ctxWin, budget, keptRecent)
		if err := s.captureContext(sessionID, profile, 0, compactMsgs); err != nil {
			return "", err
		}
		started := time.Now()
		res, callErr := s.callLLMTextStream(withPromptCacheKey(ctx, sessionID), profile, compactMsgs)
		ended := time.Now()
		usage := TurnMeta{Steps: 1, DurationMS: ended.Sub(started).Milliseconds()}
		stepPrompt, stepComp := s.countStep(profile, compactMsgs, res, &usage)
		if trace != nil {
			trace.RecordLLM("", started, ended, profile.Model, 0, res, stepPrompt, stepComp, callErr)
		}
		if err := s.recordUsage(sessionID, profile, usage, true); err != nil {
			log.Printf("compaction usage: %v", err)
		}
		if callErr != nil {
			if attempt == 0 && isContextOverflowErr(callErr) && budget > 8000 {
				budget = max(8000, budget/2)
				continue
			}
			return "", callErr
		}
		if res.TruncatedLength {
			return "", errors.New("model hit output length limit (length) during compaction; original history preserved")
		}
		summary := strings.TrimSpace(res.Content)
		if summary == "" {
			return "", errors.New("model returned an empty summary; original history preserved")
		}
		return summary, nil
	}
	return "", errors.New("could not compact history within the context window")
}

const minEmergencyCompactTokens = 1024

// emergencyCompactMemory rescues a turn blocked by real context overflow (#63):
// backs up history, summarizes older messages, keeps recent messages intact in
// working memory, and preserves visible history for Undo.
func (s *Server) emergencyCompactMemory(
	ctx context.Context,
	sessionID string,
	profile ModelProfile,
	sysPrompt string,
	history []HistoryMessage,
	st *turnStream,
	trace *traceBatch,
) ([]HistoryMessage, error) {
	if len(history) == 0 {
		return nil, errors.New("empty memory")
	}
	ctxWin := profile.ContextWindowTokens()
	older, recent := splitHistoryForCompaction(history, ctxWin, true)
	olderTokens := 0
	for _, m := range older {
		olderTokens += estimateTokensFromText(m.Content, m.ToolCalls)
	}
	if olderTokens < minEmergencyCompactTokens {
		return nil, errNothingToCompact
	}

	apiBefore, _ := s.toAPIMessages(sysPrompt, history, false)
	tokensBefore := estimateTokensFromMessages(apiBefore)

	backupFile, err := s.backupSessionFile(sessionID)
	if err != nil {
		return nil, fmt.Errorf("backup before rescue: %w", err)
	}

	summary, err := s.summarizeForCompaction(ctx, sessionID, profile, older, "", ctxWin, len(recent), trace)
	if err != nil {
		return nil, err
	}

	compactMsg := HistoryMessage{
		Role:    "compact",
		Content: summary,
		Compact: &CompactMeta{
			CompactedAt:      time.Now().UTC().Format(time.RFC3339),
			BackupFile:       backupFile,
			OriginalMessages: len(older),
			KeptMessages:     len(recent),
			TokensBefore:     tokensBefore,
			Model:            profile.Model,
			Emergency:        true,
		},
	}

	candidate := make([]HistoryMessage, 0, 1+len(recent))
	candidate = append(candidate, compactMsg)
	candidate = append(candidate, recent...)
	apiAfter, _ := s.toAPIMessages(sysPrompt, candidate, false)
	tokensAfter := estimateTokensFromMessages(apiAfter)
	if tokensAfter >= tokensBefore {
		return nil, fmt.Errorf("compaction did not reduce context (~%d -> ~%d tok)", tokensBefore, tokensAfter)
	}
	compactMsg.Compact.TokensAfter = tokensAfter

	detail := fmt.Sprintf(
		"Automatic rescue on context overflow · %d → %d messages (%d recent intact) · ~%d → ~%d tok. Backup: archive/%s.",
		len(history), len(candidate), len(recent), tokensBefore, tokensAfter, backupFile,
	)
	return s.applyMemoryCompaction(sessionID, compactMsg, recent, "rescue", detail, st)
}

func (s *Server) handleSessionCompact(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req compactSessionRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
	}
	focus := strings.TrimSpace(req.Focus)

	// Reserve the session before summarizing working memory.
	runCtx, run, err := s.startRun(sessionID, "", ModelProfile{})
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	defer s.finishRun(run)

	meta, ok := s.getSessionMeta(sessionID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}

	if !meta.matchesSelection(req.ProjectID, req.ProviderID, req.Model) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": selectionChanged})
		return
	}
	history, err := s.syncMemory(sessionID, false, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error reading history: " + err.Error()})
		return
	}
	if len(history) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "session is empty; nothing to compact"})
		return
	}

	reqDone := make(chan struct{})
	defer close(reqDone)
	go func() {
		select {
		case <-r.Context().Done():
			s.stopRun(run)
		case <-reqDone:
		}
	}()

	proj, pErr := s.resolveProject(meta.ProjectID)
	if pErr != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": pErr.Error()})
		return
	}
	sysPrompt, _ := s.buildSystemPrompt(meta, proj)

	activeProfile, err := s.sessionProfile(meta.ProviderID, meta.Model)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	ctxWin := activeProfile.ContextWindowTokens()

	tokensBefore := meta.ContextTokens
	if tokensBefore <= 0 {
		apiBefore, _ := s.toAPIMessages(sysPrompt, history, false)
		tokensBefore = estimateTokensFromMessages(apiBefore)
	}

	// Full backup in /workspace/.diablet/sessions/archive/<id>-YYYYMMDD-HHMMSS.jsonl before modifying anything.
	backupFile, err := s.backupSessionFile(sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create pre-compaction backup: " + err.Error()})
		return
	}

	older, recent := splitHistoryForCompaction(history, ctxWin, false)
	summary, callErr := s.summarizeForCompaction(runCtx, sessionID, activeProfile, older, focus, ctxWin, len(recent), nil)
	if callErr != nil {
		if s.isRunStopped(run) || errors.Is(callErr, context.Canceled) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "compaction stopped by user (STOP)"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "compaction error with active model: " + callErr.Error()})
		return
	}

	compactMsg := HistoryMessage{
		Role:    "compact",
		Content: summary,
		Compact: &CompactMeta{
			CompactedAt:      time.Now().UTC().Format(time.RFC3339),
			BackupFile:       backupFile,
			OriginalMessages: len(older),
			KeptMessages:     len(recent),
			TokensBefore:     tokensBefore,
			Focus:            focus,
			Model:            activeProfile.Model,
		},
	}

	candidate := make([]HistoryMessage, 0, 1+len(recent))
	candidate = append(candidate, compactMsg)
	candidate = append(candidate, recent...)
	apiAfter, _ := s.toAPIMessages(sysPrompt, candidate, false)
	tokensAfter := estimateTokensFromMessages(apiAfter)
	compactMsg.Compact.TokensAfter = tokensAfter

	if _, err = s.appendSessionHistory(sessionID, compactMsg); err == nil {
		if len(recent) > 0 {
			_, err = s.applyMemoryCompaction(sessionID, compactMsg, recent, "compact", "", nil)
		} else {
			_, err = s.syncMemory(sessionID, false, nil)
		}
	}

	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "error saving compaction: " + err.Error()})
		return
	}
	updatedMeta, _ := s.updateSessionContextTokens(sessionID, tokensAfter)
	visible, err := s.readSessionHistory(sessionID)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"session":        updatedMeta,
		"sessions":       s.listSessionsSorted(""),
		"messages":       withJSONLIndices(visible),
		"memory_changes": s.memoryChanges(sessionID),
		"context": SessionContextInfo{
			Tokens: tokensAfter,
			Window: ctxWin,
			Pct:    computeContextPct(tokensAfter, ctxWin),
		},
		"compact": compactMsg.Compact,
	})
}

func (s *Server) handleSessionFork(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req forkSessionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if req.UpToIndex == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "up_to_index is required"})
		return
	}

	srcMeta, ok := s.getSessionMeta(sessionID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}

	history, err := s.readSessionHistory(sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error reading history: " + err.Error()})
		return
	}

	idx := *req.UpToIndex
	if idx < -1 || idx >= len(history) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("up_to_index %d out of range (valid: -1..%d)", idx, len(history)-1),
		})
		return
	}

	sliced := forkHistorySlice(history, idx)
	work, err := s.forkMemory(sessionID, sliced)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		base := strings.TrimSpace(srcMeta.Title)
		if base == "" {
			base = defaultSessionTitle
		}
		title = base + " (fork)"
	}

	var repo projectGit
	if req.Worktree != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		repo, err = s.openGit(ctx, srcMeta.ProjectID)
		if err != nil || !isValidProjectName(req.Worktree) {
			writeJSON(w, 400, map[string]string{"error": "a Git project and a valid new directory name are required"})
			return
		}
		release, err := repo.reserve()
		if err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		defer release()
		dest := filepath.Join(s.cfg.ProjectsAbs, req.Worktree)
		// The mount may be root-owned. Reserve a new name like /api/projects
		// and let agent run the checkout.
		if err := os.Mkdir(dest, 0755); err != nil {
			writeJSON(w, 409, map[string]string{"error": "target directory already exists or is inaccessible"})
			return
		}
		if s.dropPrivilegesEnabled() {
			if err := os.Lchown(dest, int(s.cfg.AgentUID), int(s.cfg.AgentGID)); err != nil {
				_ = os.Remove(dest)
				writeJSON(w, 409, map[string]string{"error": err.Error()})
				return
			}
		}
		if _, err := repo.run(nil, "worktree", "add", "--detach", "--", dest, "HEAD"); err != nil {
			_ = os.Remove(dest) // Only if still empty.
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		srcMeta.ProjectID, srcMeta.ProjectPath = req.Worktree, dest
	}

	activeProfile, _ := s.sessionProfile(srcMeta.ProviderID, srcMeta.Model)
	ctxWin := activeProfile.ContextWindowTokens()
	ctxTokens := 0
	if len(sliced) > 0 {
		var sysPrompt string
		if proj, pErr := s.resolveProject(srcMeta.ProjectID); pErr == nil {
			sysPrompt, _ = s.buildSystemPrompt(srcMeta, proj)
		}
		apiMsgs, _ := s.toAPIMessages(sysPrompt, work.Messages, false)
		ctxTokens = estimateTokensFromMessages(apiMsgs)
	}

	newMeta, err := s.createForkedSession(srcMeta, title, sliced, work, ctxTokens)
	if err != nil {
		if req.Worktree != "" {
			// Without --force. Preserve the tree if concurrent changes occurred.
			if _, cleanup := repo.run(nil, "worktree", "remove", "--", srcMeta.ProjectPath); cleanup != nil {
				err = fmt.Errorf("%w. Check worktree %s: %v", err, srcMeta.ProjectPath, cleanup)
			}
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error creating session fork: " + err.Error()})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"session":  newMeta,
		"sessions": s.listSessionsSorted(""),
		"messages": withJSONLIndices(sliced),
		"context": SessionContextInfo{
			Tokens: ctxTokens,
			Window: ctxWin,
			Pct:    computeContextPct(ctxTokens, ctxWin),
		},
	})
}

func (s *Server) handleHistoryCompat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use /api/sessions"})
		return
	}
	sessions := s.listSessionsSorted("")
	if len(sessions) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"messages": []HistoryMessage{}})
		return
	}
	msgs, err := s.readSessionHistory(sessions[0].ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session":  sessions[0],
		"messages": withJSONLIndices(msgs),
	})
}
