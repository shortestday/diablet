package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	scoutMaxStepsLimit     = 15
	scoutDefaultMaxSteps   = 8
	scoutMaxTimeoutSec     = 900
	scoutDefaultTimeoutSec = 300
	scoutHardMaxTimeoutSec = 3600
	scoutMaxConcurrent     = 2
	scoutMaxStoredRuns     = 20
	scoutMaxSubscribers    = 16
	defaultScoutSockPath   = "/tmp/diablet-scout.sock"
)

func configuredScoutMaxTimeoutSec() int {
	if raw := strings.TrimSpace(os.Getenv("SCOUT_MAX_TIMEOUT_SEC")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > scoutHardMaxTimeoutSec {
				return scoutHardMaxTimeoutSec
			}
			return n
		}
	}
	return scoutMaxTimeoutSec
}

type peerPIDCtxKey struct{}

type scoutRequest struct {
	taskDevice      *device
	accepted        chan<- taskTicket
	parentProfile   *ModelProfile // Local socket only, never decoded from JSON.
	parentSessionID string        // Local socket only, never decoded from JSON.
	noTrace         bool          // Local socket only, inherited from parent no_trace session.
	Prompt          string        `json:"prompt"`
	Model           string        `json:"model,omitempty"`
	ThinkingLevel   string        `json:"thinking_level,omitempty"`
	ProjectPath     string        `json:"project_path,omitempty"`
	MaxSteps        int           `json:"max_steps,omitempty"`
	TimeoutSec      int           `json:"timeout_sec,omitempty"`
}

type scoutResponse struct {
	ID         string `json:"id"`
	Response   string `json:"response"`
	Model      string `json:"model"`
	Steps      int    `json:"steps"`
	DurationMS int64  `json:"duration_ms"`
}

type scoutRunSummary struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	Prompt      string `json:"prompt"`
	Model       string `json:"model"`
	ProjectPath string `json:"project_path"`
	Steps       int    `json:"steps"`
	MaxSteps    int    `json:"max_steps"`
	StartedAt   string `json:"started_at"`
	DurationMS  int64  `json:"duration_ms"`
	Error       string `json:"error,omitempty"`
}

type scoutEvent struct {
	Seq         int    `json:"seq"`
	Type        string `json:"type"` // start, step_start, bash_start, bash_done, done, stopped, error
	Timestamp   string `json:"ts"`
	RunID       string `json:"id"`
	SessionID   string `json:"session_id,omitempty"`
	Status      string `json:"status,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Model       string `json:"model,omitempty"`
	ProjectPath string `json:"project_path,omitempty"`
	Step        int    `json:"step,omitempty"`
	MaxSteps    int    `json:"max_steps,omitempty"`
	Command     string `json:"command,omitempty"`
	Output      string `json:"output,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
	Response    string `json:"response,omitempty"`
	Error       string `json:"error,omitempty"`
}

type scoutActiveRun struct {
	taskOwner   string
	ID          string
	Prompt      string
	Model       string
	ProjectPath string
	MaxSteps    int
	StartedAt   time.Time
	FilePath    string
	traceFile   *os.File

	mu         sync.Mutex
	status     string
	steps      int
	durationMS int64
	response   string
	errMsg     string
	cancel     context.CancelFunc
	pgid       int
	stopped    bool
	done       bool
	nextSeq    int
	events     []scoutEvent
	subs       map[chan scoutEvent]struct{}
}

func (s *Server) scoutDir() string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "scouts")
}

func (s *Server) scoutFilePath(id string) string {
	return filepath.Join(s.scoutDir(), id+".jsonl")
}

func isValidScoutID(id string) bool {
	if len(id) < 4 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func generateScoutID() string {
	return fmt.Sprintf("sc_%d_%s", time.Now().Unix(), randomHex(12))
}

// ---------- Bearer + Cookie authentication for /api/scout* ----------

func (s *Server) isBearerAuthenticated(r *http.Request) bool {
	if !s.authEnabled {
		return true
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) < 7 || !strings.EqualFold(authz[:7], "Bearer ") {
		return false
	}
	candidate := strings.TrimSpace(authz[7:])
	if candidate == "" || len(s.authToken) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), s.authToken) == 1
}

func (s *Server) requireAuthOrBearer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isRequestAuthenticated(r) && !s.isBearerAuthenticated(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required (cookie or Authorization: Bearer)"})
			return
		}
		next(w, r)
	}
}

// ---------- Model and project_path resolution for scout ----------

type parentChatInfo struct {
	profile   ModelProfile
	sessionID string
	noTrace   bool
}

// Use the calling session's selection and trace policy even when Phoenix is disabled.
func (s *Server) parentChatContext(pid int) *parentChatInfo {
	s.runMu.Lock()
	parents := make(map[int]parentChatInfo)
	for _, run := range s.activeRuns {
		if run.pid > 0 {
			parents[run.pid] = parentChatInfo{
				profile:   run.profile,
				sessionID: run.sessionID,
				noTrace:   run.noTrace,
			}
		}
	}
	s.runMu.Unlock()
	for depth := 0; pid > 1 && depth < 128 && len(parents) > 0; depth++ {
		if info, ok := parents[pid]; ok {
			return &info
		}
		parent, err := readProcPPID(pid)
		if err != nil || parent == pid {
			break
		}
		pid = parent
	}
	return nil
}

func (s *Server) parentChatProfile(pid int) *ModelProfile {
	if info := s.parentChatContext(pid); info != nil {
		p := info.profile
		return &p
	}
	return nil
}

func (s *Server) resolveScoutModel(requested string, parent *ModelProfile) (ModelProfile, error) {
	req := strings.TrimSpace(requested)
	s.modelsMu.RLock()
	defer s.modelsMu.RUnlock()

	if len(s.inventory.Models) == 0 {
		return s.seedDefaultModel(), nil
	}

	if req == "" {
		// 1. Default model explicitly configured for scout subagents in models.json.
		if s.inventory.ScoutProfileID != "" {
			for _, m := range s.inventory.Models {
				if m.ID == s.inventory.ScoutProfileID {
					return m.withModel(s.inventory.ScoutModel), nil
				}
			}
		}
		if parent != nil {
			return *parent, nil
		}
		// 2. Requests without a calling session fall back to the active profile.
		for _, m := range s.inventory.Models {
			if m.ID == s.inventory.ActiveID {
				return m, nil
			}
		}
		for _, m := range s.inventory.Models {
			if m.ID == "default" {
				return m, nil
			}
		}
		return s.inventory.Models[0], nil
	}

	reqLower := strings.ToLower(req)

	// 1. Match by profile ID or Name.
	for _, m := range s.inventory.Models {
		if strings.EqualFold(m.ID, req) || strings.EqualFold(m.Name, req) {
			return m, nil
		}
	}

	// 2. Match by active model identifier on any profile.
	for _, m := range s.inventory.Models {
		if strings.EqualFold(m.Model, req) {
			return m, nil
		}
	}

	// 3. Match in discovered models of any configured provider.
	for _, m := range s.inventory.Models {
		for _, dm := range m.AvailableModels {
			if strings.EqualFold(dm.ID, req) {
				return m.withModel(dm.ID), nil
			}
		}
	}

	// 4. provider:model or provider/model syntax.
	for _, sep := range []string{":", "/"} {
		if idx := strings.Index(req, sep); idx > 0 && idx < len(req)-1 {
			provPart := strings.TrimSpace(req[:idx])
			modPart := strings.TrimSpace(req[idx+1:])
			for _, m := range s.inventory.Models {
				if strings.EqualFold(m.ID, provPart) || strings.EqualFold(m.Name, provPart) {
					return m.withModel(modPart), nil
				}
			}
		}
	}

	// 5. Fallback: prefix match on model name.
	var available []string
	for _, m := range s.inventory.Models {
		available = append(available, fmt.Sprintf("%s (%s)", m.ID, m.Model))
		if strings.HasPrefix(strings.ToLower(m.Model), reqLower) && len(reqLower) >= 3 {
			return m, nil
		}
	}
	return ModelProfile{}, fmt.Errorf("model %q not found in models.json (available: %s)", req, strings.Join(available, ", "))
}

func isPathInsideBase(pathAbs, baseAbs string) bool {
	if baseAbs == "" {
		return false
	}
	cleanBase := filepath.Clean(baseAbs)
	cleanPath := filepath.Clean(pathAbs)
	if cleanPath == cleanBase {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanBase+string(os.PathSeparator))
}

func (s *Server) resolveScoutProjectPath(requested string) (string, error) {
	req := strings.TrimSpace(requested)
	if req == "" {
		if info, err := os.Stat(s.cfg.ProjectsAbs); err == nil && info.IsDir() {
			return s.cfg.ProjectsAbs, nil
		}
		return s.cfg.WorkspaceAbs, nil
	}

	// Allow short project IDs (e.g. "workspace" or "Diablet"), always flowing through
	// the canonical EvalSymlinks + base containment checks below.
	if !filepath.IsAbs(req) && !strings.Contains(req, "..") {
		if proj, err := s.resolveProject(req); err == nil {
			req = proj.Path
		} else {
			candidate := filepath.Join(s.cfg.ProjectsAbs, req)
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				req = candidate
			}
		}
	}

	absPath, err := filepath.Abs(req)
	if err != nil {
		return "", fmt.Errorf("invalid project_path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", fmt.Errorf("inaccessible project_path (%s): %w", req, err)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("project_path is not a valid directory: %s", req)
	}

	projBase := s.cfg.ProjectsAbs
	if realProj, err := filepath.EvalSymlinks(projBase); err == nil {
		projBase = realProj
	}
	wsBase := s.cfg.WorkspaceAbs
	if realWS, err := filepath.EvalSymlinks(wsBase); err == nil {
		wsBase = realWS
	}
	if !isPathInsideBase(resolved, projBase) && !isPathInsideBase(resolved, wsBase) {
		return "", fmt.Errorf("project_path outside %s and %s", s.cfg.ProjectsAbs, s.cfg.WorkspaceAbs)
	}
	return resolved, nil
}

// ---------- JSONL trace, rotation (max 20), and in-memory state ----------

func (r *scoutActiveRun) snapshotSummary() scoutRunSummary {
	r.mu.Lock()
	defer r.mu.Unlock()
	dur := r.durationMS
	if r.status == "running" {
		dur = time.Since(r.StartedAt).Milliseconds()
	}
	return scoutRunSummary{
		ID:          r.ID,
		Status:      r.status,
		Prompt:      r.Prompt,
		Model:       r.Model,
		ProjectPath: r.ProjectPath,
		Steps:       r.steps,
		MaxSteps:    r.MaxSteps,
		StartedAt:   r.StartedAt.UTC().Format(time.RFC3339),
		DurationMS:  dur,
		Error:       r.errMsg,
	}
}

func (s *Server) emitScoutEvent(run *scoutActiveRun, ev scoutEvent) {
	run.mu.Lock()
	run.nextSeq++
	ev.Seq = run.nextSeq
	ev.RunID = run.ID
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if ev.Step > run.steps {
		run.steps = ev.Step
	}
	if ev.Status != "" {
		run.status = ev.Status
	}
	if ev.DurationMS > 0 {
		run.durationMS = ev.DurationMS
	}
	if ev.Response != "" {
		run.response = ev.Response
	}
	if ev.Error != "" {
		run.errMsg = ev.Error
	}
	run.events = append(run.events, ev)

	// Persist JSONL line to disk through the exclusively opened trace FD (no path reopen/chown).
	if run.traceFile != nil {
		if line, err := json.Marshal(ev); err == nil {
			_, _ = run.traceFile.Write(append(line, '\n'))
		}
	}

	for ch := range run.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	run.mu.Unlock()
}

func (s *Server) closeScoutSubscribers(run *scoutActiveRun) {
	run.mu.Lock()
	run.done = true
	for ch := range run.subs {
		close(ch)
		delete(run.subs, ch)
	}
	run.mu.Unlock()
}

func (s *Server) rotateScoutFiles() {
	dir := s.scoutDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	s.scoutMu.Lock()
	activeIDs := make(map[string]bool, len(s.scoutActive))
	for id := range s.scoutActive {
		activeIDs[id] = true
	}
	s.scoutMu.Unlock()

	type fileItem struct {
		name    string
		id      string
		modTime time.Time
	}
	var items []fileItem
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		items = append(items, fileItem{
			name:    e.Name(),
			id:      id,
			modTime: info.ModTime(),
		})
	}
	if len(items) <= scoutMaxStoredRuns {
		return
	}

	sort.Slice(items, func(i, j int) bool {
		if !items[i].modTime.Equal(items[j].modTime) {
			return items[i].modTime.After(items[j].modTime)
		}
		return items[i].name > items[j].name
	})

	kept := 0
	for _, it := range items {
		if activeIDs[it.id] {
			kept++
			continue
		}
		if kept < scoutMaxStoredRuns {
			kept++
			continue
		}
		_ = os.Remove(filepath.Join(dir, it.name))
	}
}

func readScoutEventsFromFile(path string) ([]scoutEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	var out []scoutEvent
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev scoutEvent
			if json.Unmarshal(trimmed, &ev) == nil {
				out = append(out, ev)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return out, err
		}
	}
	return out, nil
}

func summarizeScoutEvents(id string, events []scoutEvent, fallbackMod time.Time) scoutRunSummary {
	sum := scoutRunSummary{
		ID:        id,
		Status:    "completed",
		StartedAt: fallbackMod.UTC().Format(time.RFC3339),
	}
	sawTerminal := false
	for _, ev := range events {
		if ev.Type == "start" {
			if ev.Prompt != "" {
				sum.Prompt = ev.Prompt
			}
			if ev.Model != "" {
				sum.Model = ev.Model
			}
			if ev.ProjectPath != "" {
				sum.ProjectPath = ev.ProjectPath
			}
			if ev.MaxSteps > 0 {
				sum.MaxSteps = ev.MaxSteps
			}
			if ev.Timestamp != "" {
				sum.StartedAt = ev.Timestamp
			}
		}
		if ev.Step > sum.Steps {
			sum.Steps = ev.Step
		}
		if ev.DurationMS > 0 && (ev.Type == "done" || ev.Type == "stopped" || ev.Type == "error") {
			sum.DurationMS = ev.DurationMS
		}
		switch ev.Type {
		case "done":
			sum.Status = "completed"
			sawTerminal = true
		case "stopped":
			sum.Status = "stopped"
			sawTerminal = true
		case "error":
			sum.Status = "error"
			sum.Error = ev.Error
			sawTerminal = true
		}
	}
	if !sawTerminal {
		sum.Status = "error"
		if sum.Error == "" {
			sum.Error = "run interrupted unexpectedly"
		}
	}
	return sum
}

func (s *Server) listScoutRuns() ([]scoutRunSummary, int) {
	s.scoutMu.Lock()
	activeList := make([]scoutRunSummary, 0, len(s.scoutActive))
	activeSeen := make(map[string]bool, len(s.scoutActive))
	for _, r := range s.scoutActive {
		activeList = append(activeList, r.snapshotSummary())
		activeSeen[r.ID] = true
	}
	s.scoutMu.Unlock()

	sort.Slice(activeList, func(i, j int) bool {
		return activeList[i].StartedAt > activeList[j].StartedAt
	})

	dir := s.scoutDir()
	entries, _ := os.ReadDir(dir)
	type diskItem struct {
		id      string
		path    string
		modTime time.Time
	}
	var diskItems []diskItem
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		if activeSeen[id] {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		diskItems = append(diskItems, diskItem{
			id:      id,
			path:    filepath.Join(dir, e.Name()),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(diskItems, func(i, j int) bool {
		if !diskItems[i].modTime.Equal(diskItems[j].modTime) {
			return diskItems[i].modTime.After(diskItems[j].modTime)
		}
		return diskItems[i].id > diskItems[j].id
	})

	var recent []scoutRunSummary
	limit := scoutMaxStoredRuns - len(activeList)
	if limit < 0 {
		limit = 0
	}
	for _, it := range diskItems {
		if len(recent) >= limit {
			break
		}
		evs, err := readScoutEventsFromFile(it.path)
		if err != nil || len(evs) == 0 {
			continue
		}
		recent = append(recent, summarizeScoutEvents(it.id, evs, it.modTime))
	}

	sort.Slice(recent, func(i, j int) bool {
		return recent[i].StartedAt > recent[j].StartedAt
	})

	all := make([]scoutRunSummary, 0, len(activeList)+len(recent))
	all = append(all, activeList...)
	all = append(all, recent...)
	return all, len(activeList)
}

// ---------- PID tracking, STOP (SIGKILL), and SO_PEERCRED recursion guard ----------

func (s *Server) registerScoutPID(run *scoutActiveRun, pid int) bool {
	s.scoutMu.Lock()
	run.mu.Lock()
	stopped := run.stopped
	if !stopped {
		run.pgid = pid
		s.scoutPIDs[pid] = run.ID
	}
	run.mu.Unlock()
	s.scoutMu.Unlock()

	if stopped {
		killProcessGroup(pid)
		return false
	}
	return true
}

func (s *Server) unregisterScoutPID(run *scoutActiveRun, pid int) {
	s.scoutMu.Lock()
	delete(s.scoutPIDs, pid)
	run.mu.Lock()
	if run.pgid == pid {
		run.pgid = 0
	}
	run.mu.Unlock()
	s.scoutMu.Unlock()
}

func (s *Server) stopScoutRun(id string) (bool, int) {
	s.scoutMu.Lock()
	run, ok := s.scoutActive[id]
	s.scoutMu.Unlock()
	if !ok {
		return false, 0
	}

	run.mu.Lock()
	run.stopped = true
	pgid := run.pgid
	cancel := run.cancel
	run.mu.Unlock()

	if pgid > 0 {
		killProcessGroup(pgid)
	}
	if cancel != nil {
		cancel()
	}
	return true, pgid
}

func peerPIDFromUnixConn(uc *net.UnixConn) (int, error) {
	rawConn, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		ucred   *syscall.Ucred
		sockErr error
	)
	if err := rawConn.Control(func(fd uintptr) {
		ucred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	if ucred == nil || ucred.Pid <= 0 {
		return 0, errors.New("SO_PEERCRED returned no valid PID")
	}
	return int(ucred.Pid), nil
}

// readProcPPID parses the PPID from /proc/<pid>/stat safely even with spaces or parentheses in comm.
func readProcPPID(pid int) (int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	line := string(data)
	closeParen := strings.LastIndexByte(line, ')')
	if closeParen < 0 || closeParen+2 >= len(line) {
		return 0, fmt.Errorf("unexpected format in /proc/%d/stat", pid)
	}
	fields := strings.Fields(line[closeParen+2:])
	if len(fields) < 2 {
		return 0, fmt.Errorf("insufficient fields in /proc/%d/stat", pid)
	}
	return strconv.Atoi(fields[1])
}

// isPIDDescendantOfScout walks /proc/<pid>/stat up to PID 1 to check whether
// the client process descends from any active scout bash worker.
func (s *Server) isPIDDescendantOfScout(startPID int) (bool, int) {
	if startPID <= 1 {
		return false, 0
	}
	s.scoutMu.Lock()
	if len(s.scoutPIDs) == 0 {
		s.scoutMu.Unlock()
		return false, 0
	}
	activePIDs := make(map[int]string, len(s.scoutPIDs))
	for pid, rid := range s.scoutPIDs {
		activePIDs[pid] = rid
	}
	s.scoutMu.Unlock()

	visited := make(map[int]bool, 64)
	cur := startPID
	for cur > 1 && !visited[cur] {
		visited[cur] = true
		if _, ok := activePIDs[cur]; ok {
			return true, cur
		}
		ppid, err := readProcPPID(cur)
		if err != nil || ppid <= 1 || ppid == cur {
			break
		}
		cur = ppid
	}
	return false, 0
}

// ---------- Isolated bash execution for scout workers (DIABLET_SCOUT_DEPTH=1) ----------

func (s *Server) runScoutBash(ctx context.Context, run *scoutActiveRun, projectPath, command string, timeoutSec int) bashResult {
	if timeoutSec <= 0 {
		timeoutSec = defaultBashTimeout
	}
	if timeoutSec > scoutMaxTimeoutSec {
		timeoutSec = scoutMaxTimeoutSec
	}

	run.mu.Lock()
	alreadyStopped := run.stopped
	run.mu.Unlock()
	if ctx.Err() != nil || alreadyStopped {
		return bashResult{
			Output:   "[Interrupted via STOP]",
			ExitCode: -1,
			Killed:   true,
		}
	}

	start := time.Now()
	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = projectPath
	env := isolatedBashEnv(s.cfg.WorkspaceAbs, projectPath)
	env = append(env, "DIABLET_SCOUT_DEPTH=1")
	cmd.Env = env

	sysAttr := &syscall.SysProcAttr{Setpgid: true}
	if s.dropPrivilegesEnabled() {
		sysAttr.Credential = &syscall.Credential{
			Uid:    s.cfg.AgentUID,
			Gid:    s.cfg.AgentGID,
			Groups: []uint32{s.cfg.AgentGID},
		}
	}
	cmd.SysProcAttr = sysAttr

	pr, pw, err := os.Pipe()
	if err != nil {
		return bashResult{
			Output:     fmt.Sprintf("internal error creating pipe: %v", err),
			ExitCode:   -1,
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return bashResult{
			Output:     fmt.Sprintf("error launching bash: %v", err),
			ExitCode:   -1,
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	_ = pw.Close()

	pid := cmd.Process.Pid
	if !s.registerScoutPID(run, pid) {
		_ = pr.Close()
		_ = cmd.Wait()
		return bashResult{
			Output:     "[Interrupted via STOP (SIGKILL)]",
			ExitCode:   -1,
			DurationMS: time.Since(start).Milliseconds(),
			Killed:     true,
		}
	}
	defer s.unregisterScoutPID(run, pid)

	var killMu sync.Mutex
	reaped := false
	safeKill := func() {
		killMu.Lock()
		if !reaped {
			killProcessGroup(pid)
		}
		killMu.Unlock()
	}

	var timedOut atomic.Bool
	timer := time.AfterFunc(time.Duration(timeoutSec)*time.Second, func() {
		timedOut.Store(true)
		safeKill()
	})
	defer timer.Stop()

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			safeKill()
		case <-doneCh:
		}
	}()

	var capture bashCapture

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		readBuf := make([]byte, 4096)
		for {
			n, rErr := pr.Read(readBuf)
			if n > 0 {
				chunk := readBuf[:n]
				capture.write(s.outputDir(), chunk)
			}
			if rErr != nil {
				break
			}
		}
	}()

	waitErr := cmd.Wait()
	killMu.Lock()
	reaped = true
	killMu.Unlock()
	timer.Stop()
	close(doneCh)

	drainTimer := time.NewTimer(backgroundPipeDrainGrace)
	select {
	case <-readDone:
		drainTimer.Stop()
	case <-drainTimer.C:
		_ = pr.Close()
		<-readDone
	}
	_ = pr.Close()

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	run.mu.Lock()
	wasStopped := run.stopped
	run.mu.Unlock()
	killed := wasStopped || ctx.Err() != nil
	if timedOut.Load() {
		killed = false
	}

	output, truncatedBytes := s.finishOutput(&capture)
	return bashResult{
		Output:         output,
		ExitCode:       exitCode,
		DurationMS:     time.Since(start).Milliseconds(),
		TimedOut:       timedOut.Load(),
		Killed:         killed,
		TruncatedBytes: truncatedBytes,
	}
}

// ---------- Ephemeral scout execution engine ----------

var errScoutConcurrencyLimit = errors.New("concurrency limit reached: max 2 simultaneous scout runs")

func (s *Server) buildScoutSystemPrompt(projectPath string) (string, error) {
	basePrompt, err := s.readPrompt()
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(basePrompt)
	sb.WriteString("\n\n---\n")
	sb.WriteString("Ephemeral `scout` subagent mode (max depth 1/1):\n")
	sb.WriteString(fmt.Sprintf("- Bash working directory (PROJECT_DIR): %s | Workspace: %s\n", projectPath, s.cfg.WorkspaceAbs))
	sb.WriteString("- This is a single-shot run and does not modify main sessions. Solve the task directly and concisely, returning only the requested synthesis/final answer.\n")
	sb.WriteString("- Do not invoke `scout` recursively (blocked at the kernel level).\n")

	if content, truncated, ok := s.readAgentFileUnderRoot(s.cfg.WorkspaceAbs, maxToolboxIndexBytes, ".toolbox", "INDEX.md"); ok {
		sb.WriteString("\n## .toolbox/INDEX.md (available reusable tools)\n")
		sb.WriteString(content)
		if truncated {
			sb.WriteString("\n[... truncated to 4 KiB ...]")
		}
		sb.WriteString("\n")
	}

	for _, docName := range []string{"AGENTS.md", "DIABLET.md"} {
		content, truncated, ok := s.readAgentFileUnderRoot(projectPath, maxProjectDocBytes, docName)
		if !ok {
			continue
		}
		sb.WriteString(fmt.Sprintf("\n## %s (project root)\n", docName))
		sb.WriteString(content)
		if truncated {
			sb.WriteString("\n[... truncated to 16 KiB ...]")
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

func (s *Server) executeScout(parentCtx context.Context, req scoutRequest, parentTrace *traceLink) (scoutResponse, int, error) {
	promptText := strings.TrimSpace(req.Prompt)
	if promptText == "" {
		return scoutResponse{}, http.StatusBadRequest, errors.New("prompt is required")
	}

	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = scoutDefaultMaxSteps
	}
	if maxSteps > scoutMaxStepsLimit {
		maxSteps = scoutMaxStepsLimit
	}

	maxTimeout := configuredScoutMaxTimeoutSec()
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = scoutDefaultTimeoutSec
	}
	if timeoutSec > maxTimeout {
		timeoutSec = maxTimeout
	}

	profile, err := s.resolveScoutModel(req.Model, req.parentProfile)
	if err != nil {
		return scoutResponse{}, http.StatusBadRequest, err
	}
	scoutThinking := s.resolveScoutThinking(req.ThinkingLevel, profile)
	projectPath, err := s.resolveScoutProjectPath(req.ProjectPath)
	if err != nil {
		return scoutResponse{}, http.StatusBadRequest, err
	}

	sysPrompt, err := s.buildScoutSystemPrompt(projectPath)
	if err != nil {
		return scoutResponse{}, http.StatusInternalServerError, fmt.Errorf("error reading prompt.txt: %w", err)
	}

	runID := generateScoutID()
	var tracePath string
	var traceFile *os.File
	if !req.noTrace {
		if err := os.MkdirAll(s.scoutDir(), 0o755); err != nil {
			return scoutResponse{}, http.StatusInternalServerError, fmt.Errorf("error creating scouts directory: %w", err)
		}
		tracePath = s.scoutFilePath(runID)
		traceFile, err = os.OpenFile(tracePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			return scoutResponse{}, http.StatusInternalServerError, fmt.Errorf("error creating scout trace file: %w", err)
		}
	}
	runCtx, cancel := context.WithTimeout(parentCtx, time.Duration(timeoutSec)*time.Second)

	var osTrace *traceBatch
	if !req.noTrace {
		osTrace = newTraceBatch(s.tracer, parentTrace)
	}
	osPromptSHA := ""
	if osTrace != nil {
		if rawPrompt, pErr := s.readPrompt(); pErr == nil {
			osPromptSHA = promptSHA8(rawPrompt)
		}
	}

	run := &scoutActiveRun{
		ID:          runID,
		Prompt:      promptText,
		Model:       profile.Model,
		ProjectPath: projectPath,
		MaxSteps:    maxSteps,
		StartedAt:   time.Now(),
		FilePath:    tracePath,
		traceFile:   traceFile,
		status:      "running",
		cancel:      cancel,
		subs:        make(map[chan scoutEvent]struct{}),
	}

	if req.taskDevice != nil {
		run.taskOwner = req.taskDevice.ID
	}
	s.runMu.Lock()
	if s.gitWriter != "" && (projectPath == s.gitWriter || isPathInsideBase(projectPath, s.gitWriter)) {
		s.runMu.Unlock()
		cancel()
		if traceFile != nil {
			_ = traceFile.Close()
			_ = os.Remove(tracePath)
		}
		return scoutResponse{}, http.StatusConflict, errors.New("a Git operation is already running on this project")
	}
	s.scoutMu.Lock()
	if len(s.scoutActive) >= scoutMaxConcurrent {
		s.scoutMu.Unlock()
		s.runMu.Unlock()
		cancel()
		if traceFile != nil {
			_ = traceFile.Close()
			_ = os.Remove(tracePath)
		}
		return scoutResponse{}, http.StatusTooManyRequests, errScoutConcurrencyLimit
	}
	s.scoutActive[runID] = run
	s.scoutMu.Unlock()
	s.runMu.Unlock()

	defer func() {
		cancel()
		s.closeScoutSubscribers(run)
		run.mu.Lock()
		if run.traceFile != nil {
			_ = run.traceFile.Close()
			run.traceFile = nil
		}
		run.mu.Unlock()
		s.scoutMu.Lock()
		if run.taskOwner != "" {
			if len(s.recentTasks) == scoutMaxStoredRuns {
				s.recentTasks[0] = taskTicket{}
				s.recentTasks = s.recentTasks[1:]
			}
			s.recentTasks = append(s.recentTasks, run.ticket())
		}
		delete(s.scoutActive, runID)
		s.scoutMu.Unlock()
		s.rotateScoutFiles()
	}()

	if d := req.taskDevice; d != nil {
		detach := context.AfterFunc(d.ctx, func() { s.stopScoutRun(runID) })
		defer detach()
		if d.ctx.Err() != nil {
			s.stopScoutRun(runID)
		}
		req.accepted <- run.ticket()
	}
	s.rotateScoutFiles()

	s.emitScoutEvent(run, scoutEvent{
		Type:        "start",
		SessionID:   req.parentSessionID,
		Status:      "running",
		Prompt:      promptText,
		Model:       profile.Model,
		ProjectPath: projectPath,
		MaxSteps:    maxSteps,
	})

	history := []HistoryMessage{
		{
			Role:    "user",
			Content: promptText,
		},
	}

	stepsExecuted := 0
	var finalResponse string

	finishStopped := func() (scoutResponse, int, error) {
		dur := time.Since(run.StartedAt).Milliseconds()
		s.emitScoutEvent(run, scoutEvent{
			Type:       "stopped",
			Status:     "stopped",
			Step:       stepsExecuted,
			DurationMS: dur,
			Error:      "run stopped via STOP",
		})
		osTrace.FinishAgentAndFlush(
			"diablet.scout",
			run.StartedAt,
			time.Now(),
			"",
			promptText,
			"",
			osPromptSHA,
			projectPath,
			profile.Model,
			map[string]any{"scout_id": runID, "steps": stepsExecuted, "max_steps": maxSteps},
			"ERROR",
			"STOP",
		)
		return scoutResponse{
			ID:         runID,
			Model:      profile.Model,
			Steps:      stepsExecuted,
			DurationMS: dur,
		}, http.StatusConflict, errors.New("scout run stopped via STOP")
	}

	finishError := func(status int, err error) (scoutResponse, int, error) {
		dur := time.Since(run.StartedAt).Milliseconds()
		s.emitScoutEvent(run, scoutEvent{
			Type:       "error",
			Status:     "error",
			Step:       stepsExecuted,
			DurationMS: dur,
			Error:      err.Error(),
		})
		osTrace.FinishAgentAndFlush(
			"diablet.scout",
			run.StartedAt,
			time.Now(),
			"",
			promptText,
			"",
			osPromptSHA,
			projectPath,
			profile.Model,
			map[string]any{"scout_id": runID, "steps": stepsExecuted, "max_steps": maxSteps},
			"ERROR",
			err.Error(),
		)
		return scoutResponse{
			ID:         runID,
			Model:      profile.Model,
			Steps:      stepsExecuted,
			DurationMS: dur,
		}, status, err
	}

	runCtx = withResponsesTurnState(withPromptCacheKey(runCtx, runID))
	usage := TurnMeta{ContextWindow: profile.ContextWindowTokens()}
	for step := 1; step <= maxSteps; step++ {
		run.mu.Lock()
		stoppedNow := run.stopped
		run.mu.Unlock()
		if stoppedNow {
			return finishStopped()
		}
		if runCtx.Err() != nil {
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return finishError(http.StatusGatewayTimeout, fmt.Errorf("timeout reached (%ds)", timeoutSec))
			}
			return finishStopped()
		}

		stepsExecuted = step
		s.emitScoutEvent(run, scoutEvent{
			Type:     "step_start",
			Status:   "running",
			Step:     step,
			MaxSteps: maxSteps,
		})

		apiMsgs, _ := s.toAPIMessages(sysPrompt, history, false)
		usage.DurationMS = time.Since(run.StartedAt).Milliseconds()
		meterMessages(apiMsgs, step, chatLimits{Steps: maxSteps, Duration: time.Duration(timeoutSec) * time.Second}, usage)
		llmStart := time.Now()
		res, callErr := s.callLLMStream(runCtx, profile, apiMsgs, step, scoutThinking, false, nil, nil)
		if callErr != nil && !errors.Is(callErr, context.Canceled) && !errors.Is(callErr, context.DeadlineExceeded) {
			var httpErr *apiHTTPError
			if errors.As(callErr, &httpErr) && (httpErr.StatusCode == http.StatusBadRequest || httpErr.StatusCode == http.StatusUnprocessableEntity) {
				res, callErr = s.callLLMStream(runCtx, profile, apiMsgs, step, scoutThinking, true, nil, nil)
			}
		}
		llmEnd := time.Now()
		stepPrompt, stepComp := s.countStep(profile, apiMsgs, res, &usage)
		osTrace.RecordLLM("", llmStart, llmEnd, profile.Model, step, res, stepPrompt, stepComp, callErr)
		if callErr != nil {
			run.mu.Lock()
			wasStopped := run.stopped
			run.mu.Unlock()
			if wasStopped {
				return finishStopped()
			}
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return finishError(http.StatusGatewayTimeout, fmt.Errorf("timeout reached (%ds)", timeoutSec))
			}
			return finishError(http.StatusBadGateway, fmt.Errorf("error calling model: %w", callErr))
		}

		history = append(history, HistoryMessage{
			Role:      "assistant",
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		})

		if len(res.ToolCalls) == 0 {
			finalResponse = strings.TrimSpace(res.Content)
			if res.TruncatedLength {
				finalResponse += "\n\n[Notice: response truncated by provider length limit (finish_reason=length).]"
			}
			break
		}

		for _, tc := range res.ToolCalls {
			var cmdText string
			var bRes bashResult

			if tc.Function.Name != "bash" {
				bRes = bashResult{
					Output:   fmt.Sprintf("unknown tool: %q (only 'bash' is available)", tc.Function.Name),
					ExitCode: 1,
				}
			} else {
				var args bashArgs
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
					bRes = bashResult{
						Output:   fmt.Sprintf("invalid JSON arguments for bash: %v", err),
						ExitCode: 1,
					}
				} else {
					cmdText = args.Command
					s.emitScoutEvent(run, scoutEvent{
						Type:    "bash_start",
						Status:  "running",
						Step:    step,
						Command: cmdText,
					})
					cmdTimeout := args.TimeoutSeconds
					if remaining := int(time.Until(run.StartedAt.Add(time.Duration(timeoutSec) * time.Second)).Seconds()); remaining > 0 && (cmdTimeout <= 0 || cmdTimeout > remaining) {
						cmdTimeout = remaining
					}
					bashStart := time.Now()
					bRes = s.runScoutBash(runCtx, run, projectPath, cmdText, cmdTimeout)
					osTrace.RecordBash("", bashStart, time.Now(), cmdText, bRes)
				}
			}

			var toolOut strings.Builder
			if bRes.Output != "" {
				toolOut.WriteString(bRes.Output)
				if !strings.HasSuffix(bRes.Output, "\n") {
					toolOut.WriteByte('\n')
				}
			}
			if bRes.TimedOut {
				toolOut.WriteString("[timeout reached: process terminated with SIGKILL]\n")
			}
			toolOut.WriteString(fmt.Sprintf("[exit_code=%d duration_ms=%d]", bRes.ExitCode, bRes.DurationMS))

			ec := bRes.ExitCode
			s.emitScoutEvent(run, scoutEvent{
				Type:       "bash_done",
				Status:     "running",
				Step:       step,
				Command:    cmdText,
				Output:     toolOut.String(),
				ExitCode:   &ec,
				DurationMS: bRes.DurationMS,
			})

			history = append(history, HistoryMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    toolOut.String(),
			})

			run.mu.Lock()
			wasStopped := run.stopped
			run.mu.Unlock()
			if wasStopped {
				return finishStopped()
			}
		}

		// If maxSteps is reached with tool calls, request a final synthesis without tools.
		if step == maxSteps {
			history = append(history, HistoryMessage{
				Role:    "user",
				Content: "You have reached the step limit. Synthesize a clear, direct final answer now using all information gathered so far (without calling more tools).",
			})
			apiMsgs, _ := s.toAPIMessages(sysPrompt, history, false)
			usage.DurationMS = time.Since(run.StartedAt).Milliseconds()
			meterMessages(apiMsgs, step, chatLimits{Steps: maxSteps, Duration: time.Duration(timeoutSec) * time.Second}, usage)
			synthStart := time.Now()
			synth, synthErr := s.callLLMTextStream(runCtx, profile, apiMsgs)
			synthPrompt := synth.PromptTokens
			synthComp := synth.CompletionTokens
			if !synth.HasUsage || synthPrompt <= 0 {
				synthPrompt = estimateTokensFromMessages(apiMsgs)
			}
			if !synth.HasUsage {
				synthComp = estimateTokensFromText(synth.Content, nil)
			}
			osTrace.RecordLLM("", synthStart, time.Now(), profile.Model, step+1, synth, synthPrompt, synthComp, synthErr)
			if synthErr == nil && strings.TrimSpace(synth.Content) != "" {
				finalResponse = strings.TrimSpace(synth.Content)
			} else if strings.TrimSpace(res.Content) != "" {
				finalResponse = strings.TrimSpace(res.Content)
			} else {
				finalResponse = "[Step limit reached without a final model response]"
			}
		}
	}

	if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return finishError(http.StatusGatewayTimeout, fmt.Errorf("timeout reached (%ds)", timeoutSec))
		}
		return finishStopped()
	}
	dur := time.Since(run.StartedAt).Milliseconds()
	s.emitScoutEvent(run, scoutEvent{
		Type:       "done",
		Status:     "completed",
		Step:       stepsExecuted,
		DurationMS: dur,
		Response:   finalResponse,
	})
	osTrace.FinishAgentAndFlush(
		"diablet.scout",
		run.StartedAt,
		time.Now(),
		"",
		promptText,
		finalResponse,
		osPromptSHA,
		projectPath,
		profile.Model,
		map[string]any{"scout_id": runID, "steps": stepsExecuted, "max_steps": maxSteps},
		"OK",
		"",
	)

	return scoutResponse{
		ID:         runID,
		Response:   finalResponse,
		Model:      profile.Model,
		Steps:      stepsExecuted,
		DurationMS: dur,
	}, http.StatusOK, nil
}

func (s *Server) resolveScoutThinking(requested string, profile ModelProfile) string {
	raw := strings.TrimSpace(requested)
	if raw != "" {
		lvl := normalizeThinkingLevel(raw)
		if lvl != "" && profile.SupportsThinkingLevel(lvl) {
			return lvl
		}
		return ""
	}
	s.modelsMu.RLock()
	def := normalizeThinkingLevel(s.inventory.ScoutThinkingLevel)
	s.modelsMu.RUnlock()
	if def != "" && profile.SupportsThinkingLevel(def) {
		return def
	}
	return ""
}

func (s *Server) handleModelsScout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req selectScoutModelRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	profID := strings.TrimSpace(req.ProfileID)
	modID := strings.TrimSpace(req.Model)

	s.modelsMu.Lock()
	var targetProfile *ModelProfile
	if profID == "" {
		s.inventory.ScoutProfileID = ""
		s.inventory.ScoutModel = ""
		for i := range s.inventory.Models {
			if s.inventory.Models[i].ID == s.inventory.ActiveID {
				cp := s.inventory.Models[i]
				targetProfile = &cp
				break
			}
		}
	} else {
		var found *ModelProfile
		for i := range s.inventory.Models {
			if s.inventory.Models[i].ID == profID {
				found = &s.inventory.Models[i]
				break
			}
		}
		if found == nil {
			s.modelsMu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "provider not found in models.json"})
			return
		}
		s.inventory.ScoutProfileID = found.ID
		if modID != "" {
			s.inventory.ScoutModel = modID
		} else {
			s.inventory.ScoutModel = found.Model
		}
		cp := found.withModel(s.inventory.ScoutModel)
		targetProfile = &cp
	}
	if req.ThinkingLevel != nil {
		s.inventory.ScoutThinkingLevel = normalizeThinkingLevel(*req.ThinkingLevel)
	}
	if targetProfile != nil && s.inventory.ScoutThinkingLevel != "" && !targetProfile.SupportsThinkingLevel(s.inventory.ScoutThinkingLevel) {
		s.inventory.ScoutThinkingLevel = ""
	}
	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
		return
	}
	activeID, models, favs := s.publicInventoryLocked()
	scoutProfID := s.inventory.ScoutProfileID
	scoutMod := s.inventory.ScoutModel
	scoutThink := normalizeThinkingLevel(s.inventory.ScoutThinkingLevel)
	s.modelsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"active_id":            activeID,
		"scout_profile_id":     scoutProfID,
		"scout_model":          scoutMod,
		"scout_thinking_level": scoutThink,
		"models":               models,
		"favorites":            favs,
	})
}

// ---------- HTTP Handlers (/api/scout, /api/scout/runs, /stream, /stop) ----------

func (s *Server) handleScout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req scoutRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	resp, status, err := s.executeScout(r.Context(), req, nil)
	if err != nil {
		writeJSON(w, status, map[string]any{
			"error": err.Error(),
			"id":    resp.ID,
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleScoutRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
		return
	}
	runs, activeCount := s.listScoutRuns()
	writeJSON(w, http.StatusOK, map[string]any{
		"active_count": activeCount,
		"runs":         runs,
	})
}

func (s *Server) handleScoutRunSubroutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/scout/runs/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 || !isValidScoutID(parts[0]) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "scout route not found"})
		return
	}
	runID, action := parts[0], parts[1]

	switch action {
	case "stream":
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
			return
		}
		s.handleScoutStream(w, r, runID)
	case "stop":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
			return
		}
		stopped, pgid := s.stopScoutRun(runID)
		if !stopped {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "scout run not active or not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"stopped": true,
			"id":      runID,
			"pgid":    pgid,
		})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown scout action"})
	}
}

func (s *Server) handleScoutStream(w http.ResponseWriter, r *http.Request, runID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "SSE streaming not supported"})
		return
	}

	s.scoutMu.Lock()
	activeRun := s.scoutActive[runID]
	s.scoutMu.Unlock()

	var (
		initialEvents []scoutEvent
		subCh         chan scoutEvent
		isLive        bool
	)

	if activeRun != nil {
		activeRun.mu.Lock()
		if !activeRun.done && len(activeRun.subs) >= scoutMaxSubscribers {
			activeRun.mu.Unlock()
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many live subscribers for this scout run"})
			return
		}
		initialEvents = append(initialEvents, activeRun.events...)
		if !activeRun.done {
			subCh = make(chan scoutEvent, 64)
			activeRun.subs[subCh] = struct{}{}
			isLive = true
		}
		activeRun.mu.Unlock()
	} else {
		evs, err := readScoutEventsFromFile(s.scoutFilePath(runID))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "scout run not found"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		initialEvents = evs
	}

	if isLive && activeRun != nil {
		defer func() {
			activeRun.mu.Lock()
			if _, exists := activeRun.subs[subCh]; exists {
				delete(activeRun.subs, subCh)
			}
			activeRun.mu.Unlock()
		}()
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	var sseMu sync.Mutex
	lastSeq := 0
	for _, ev := range initialEvents {
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		writeSSE(w, flusher, &sseMu, ev.Type, ev)
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
	}

	if !isLive {
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		writeSSE(w, flusher, &sseMu, "stream_end", map[string]any{"id": runID})
		return
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			sseMu.Lock()
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			_, wErr := io.WriteString(w, ": keepalive\n\n")
			flusher.Flush()
			sseMu.Unlock()
			if wErr != nil {
				return
			}
		case ev, open := <-subCh:
			if !open {
				_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
				writeSSE(w, flusher, &sseMu, "stream_end", map[string]any{"id": runID})
				return
			}
			if ev.Seq <= lastSeq {
				continue
			}
			lastSeq = ev.Seq
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			writeSSE(w, flusher, &sseMu, ev.Type, ev)
		}
	}
}

type scoutModelEntry struct {
	Model          string   `json:"model"`
	ContextWindow  int      `json:"context_window,omitempty"`
	Vision         bool     `json:"vision"`
	ThinkingLevels []string `json:"thinking_levels,omitempty"`
	Default        bool     `json:"default,omitempty"`
}

type scoutModelsResponse struct {
	DefaultModel    string            `json:"default_model"`
	DefaultThinking string            `json:"default_thinking"`
	Models          []scoutModelEntry `json:"models"`
}

// probeLocalOnlineModels checks whether a local/private provider is currently reachable
// and returns the live model IDs reported by GET /models (if any).
func (s *Server) probeLocalOnlineModels(ctx context.Context, profile ModelProfile) (online bool, liveIDs []string) {
	probeCtx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	endpoint := strings.TrimRight(strings.TrimSpace(profile.BaseURL), "/") + "/models"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, nil
	}
	if bearer, bErr := s.resolveProfileBearer(probeCtx, profile, false); bErr == nil && bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return false, nil
	}
	if resp.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		var parsed struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &parsed) == nil {
			for _, item := range parsed.Data {
				if id := strings.TrimSpace(item.ID); id != "" {
					liveIDs = append(liveIDs, id)
				}
			}
		}
	}
	return true, liveIDs
}

func (s *Server) collectScoutModels(ctx context.Context, parent *ModelProfile, includeAll bool) scoutModelsResponse {
	s.modelsMu.RLock()
	profiles := make([]ModelProfile, len(s.inventory.Models))
	copy(profiles, s.inventory.Models)
	favs := make([]string, len(s.inventory.Favorites))
	copy(favs, s.inventory.Favorites)
	scoutProfID := s.inventory.ScoutProfileID
	scoutMod := s.inventory.ScoutModel
	s.modelsMu.RUnlock()

	type localState struct {
		online  bool
		liveIDs []string
	}
	localStatus := make(map[string]localState)
	var localMu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range profiles {
		if !isPrivateOrLocalURL(p.BaseURL) {
			continue
		}
		wg.Add(1)
		go func(prof ModelProfile) {
			defer wg.Done()
			online, liveIDs := s.probeLocalOnlineModels(ctx, prof)
			localMu.Lock()
			localStatus[prof.ID] = localState{online: online, liveIDs: liveIDs}
			localMu.Unlock()
		}(p)
	}
	wg.Wait()

	defProf, _ := s.resolveScoutModel("", parent)
	defThink := s.resolveScoutThinking("", defProf)
	if defThink == "" {
		defThink = "auto"
	}
	defModel := strings.TrimSpace(defProf.Model)

	favByProf := make(map[string][]string)
	for _, f := range favs {
		if pID, mID, ok := strings.Cut(f, "::"); ok && pID != "" && mID != "" {
			favByProf[pID] = append(favByProf[pID], mID)
		}
	}

	seen := make(map[string]bool)
	entries := make([]scoutModelEntry, 0, len(profiles)+2)
	addEntry := func(prof ModelProfile, modelID string, isDef bool) {
		mid := strings.TrimSpace(modelID)
		if mid == "" {
			return
		}
		key := strings.ToLower(mid)
		if seen[key] {
			if isDef {
				for i := range entries {
					if strings.EqualFold(entries[i].Model, mid) {
						entries[i].Default = true
					}
				}
			}
			return
		}
		seen[key] = true
		resolved := prof.withModel(mid)
		entries = append(entries, scoutModelEntry{
			Model:          mid,
			ContextWindow:  resolved.ContextWindowTokens(),
			Vision:         resolved.VisionEnabled(),
			ThinkingLevels: resolved.AllowedThinkingLevels(),
			Default:        isDef,
		})
	}

	isAvailable := func(p ModelProfile) (bool, []string) {
		if p.IsOpenAIOAuth() && !p.OAuthConnected() {
			return false, nil
		}
		if isPrivateOrLocalURL(p.BaseURL) {
			st := localStatus[p.ID]
			return st.online, st.liveIDs
		}
		return true, nil
	}

	// Put configured/resolved default scout model first if its provider is available.
	if ok, liveIDs := isAvailable(defProf); ok {
		if len(liveIDs) > 0 {
			matched := false
			for _, id := range liveIDs {
				if strings.EqualFold(id, defModel) {
					matched = true
					break
				}
			}
			if !matched {
				defModel = liveIDs[0]
			}
		}
		addEntry(defProf, defModel, true)
	} else if defModel != "" {
		defModel += " (offline)"
	}

	for _, p := range profiles {
		ok, liveIDs := isAvailable(p)
		if !ok {
			continue
		}
		if len(liveIDs) > 0 {
			// Local server answered /models live: expose only what is actually loaded right now.
			for _, id := range liveIDs {
				addEntry(p, id, strings.EqualFold(id, defModel))
			}
			continue
		}
		if includeAll && len(p.AvailableModels) > 0 {
			for _, dm := range p.AvailableModels {
				addEntry(p, dm.ID, strings.EqualFold(dm.ID, defModel))
			}
			addEntry(p, p.Model, strings.EqualFold(p.Model, defModel))
			continue
		}
		if p.ID == scoutProfID && scoutMod != "" {
			addEntry(p, scoutMod, strings.EqualFold(scoutMod, defModel))
		}
		for _, favMod := range favByProf[p.ID] {
			addEntry(p, favMod, strings.EqualFold(favMod, defModel))
		}
		addEntry(p, p.Model, strings.EqualFold(p.Model, defModel))
	}

	return scoutModelsResponse{
		DefaultModel:    defModel,
		DefaultThinking: defThink,
		Models:          entries,
	}
}

// ---------- Internal Unix socket server (/tmp/diablet-scout.sock) ----------

func (s *Server) startScoutUnixSocket() (*http.Server, net.Listener, error) {
	sockPath := s.cfg.ScoutSockPath
	if sockPath == "" {
		sockPath = defaultScoutSockPath
	}
	_ = os.Remove(sockPath)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, nil, fmt.Errorf("creating socket directory %s: %w", sockPath, err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, nil, fmt.Errorf("listening on Unix socket %s: %w", sockPath, err)
	}

	if os.Geteuid() == 0 {
		if err := os.Chown(sockPath, 0, int(s.cfg.AgentGID)); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			return nil, nil, fmt.Errorf("chown root:%d on %s: %w", s.cfg.AgentGID, sockPath, err)
		}
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, nil, fmt.Errorf("chmod 0660 on %s: %w", sockPath, err)
	}

	unixMux := http.NewServeMux()
	unixMux.HandleFunc("GET /desktop-tab", s.desktop.tab)
	unixMux.HandleFunc("POST /desktop-tab/act", s.desktop.act)
	unixMux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use GET"})
			return
		}
		var parentProfile *ModelProfile
		if peerPID, ok := r.Context().Value(peerPIDCtxKey{}).(int); ok && peerPID > 0 {
			if parent := s.parentChatContext(peerPID); parent != nil {
				p := parent.profile
				parentProfile = &p
			}
		}
		includeAll := r.URL.Query().Get("all") == "1"
		writeJSON(w, http.StatusOK, s.collectScoutModels(r.Context(), parentProfile, includeAll))
	})
	unixMux.HandleFunc("/scout", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
			return
		}

		// Kernel-level verification via SO_PEERCRED + PPID chain in /proc/<pid>/stat
		peerPID, ok := r.Context().Value(peerPIDCtxKey{}).(int)
		if !ok || peerPID <= 0 {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "could not verify client process identity (SO_PEERCRED)"})
			return
		}
		if recursive, ancestorPID := s.isPIDDescendantOfScout(peerPID); recursive {
			log.Printf("[scout] recursion blocked (SO_PEERCRED): peer_pid=%d worker_pid=%d", peerPID, ancestorPID)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "recursion blocked: max depth 1"})
			return
		}
		// Secondary defense-in-depth check if client reported depth >= 1.
		if depthHdr := strings.TrimSpace(r.Header.Get("X-Diablet-Scout-Depth")); depthHdr != "" && depthHdr != "0" {
			log.Printf("[scout] recursion blocked (DIABLET_SCOUT_DEPTH=%s): peer_pid=%d", depthHdr, peerPID)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "recursion blocked: max depth 1"})
			return
		}

		var req scoutRequest
		if !decodeClientJSON(w, r, 2<<20, &req) {
			return
		}
		if parent := s.parentChatContext(peerPID); parent != nil {
			p := parent.profile
			req.parentProfile = &p
			req.parentSessionID = parent.sessionID
			req.noTrace = parent.noTrace
		}
		var parentTrace *traceLink
		if !req.noTrace {
			if link, ok := s.lookupParentTraceForPID(peerPID); ok {
				parentTrace = &link
			}
		}
		resp, status, err := s.executeScout(r.Context(), req, parentTrace)
		if err != nil {
			writeJSON(w, status, map[string]any{
				"error": err.Error(),
				"id":    resp.ID,
			})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})

	unixSrv := &http.Server{
		Handler:           unixMux,
		ReadHeaderTimeout: 15 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if uc, ok := c.(*net.UnixConn); ok {
				if pid, err := peerPIDFromUnixConn(uc); err == nil {
					return context.WithValue(ctx, peerPIDCtxKey{}, pid)
				}
			}
			return ctx
		},
	}

	go func() {
		if err := unixSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[scout] Unix socket server error on %s: %v", sockPath, err)
		}
	}()

	return unixSrv, ln, nil
}
