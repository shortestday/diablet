package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type projectGit struct {
	s    *Server
	proj ProjectInfo
	ctx  context.Context
	dir  string
}

// The client only picks a project. No raw disk paths or free-form Git args.
func (s *Server) openGit(ctx context.Context, id string) (projectGit, error) {
	p, err := s.resolveProject(id)
	if err != nil {
		return projectGit{}, err
	}
	if p.IsWorkspace || p.GitBranch == "" || safeResourceDir(p.Path) != nil {
		return projectGit{}, errors.New("Select a Git project under /projects to inspect changes.")
	}
	dot := filepath.Join(p.Path, ".git")
	if safeResourceDir(dot) != nil {
		return projectGit{}, errors.New("invalid Git path")
	}
	if os.Geteuid() == 0 && (!s.dropPrivilegesEnabled() || s.cfg.AgentUID == 0) {
		return projectGit{}, errors.New("Git requires an unprivileged user")
	}
	g := projectGit{s, p, ctx, dot}
	// Even git diff can invoke a clean filter when comparing the working tree.
	if err := g.checkFilters(); err != nil {
		return projectGit{}, err
	}
	return g, nil
}

func (g projectGit) checkFilters() error {
	filters, err := g.run(nil, "config", "--name-only", "--get-regexp", `^filter\..*\.(clean|smudge|process)$`)
	var exit *exec.ExitError
	if len(filters) > 0 || !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return errors.New("Could not rule out external Git filters in this project.")
	}
	return nil
}

type gitBuffer struct {
	data      bytes.Buffer
	oversized bool
}

func (b *gitBuffer) Write(p []byte) (int, error) {
	if b.data.Len()+len(p) > 2<<20 {
		b.oversized = true
		return 0, io.ErrShortWrite
	}
	return b.data.Write(p)
}

func (g projectGit) run(input []byte, args ...string) ([]byte, error) {
	flags := []string{"--no-pager", "--no-optional-locks", "--literal-pathspecs",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	cmd := exec.CommandContext(g.ctx, "git", append(flags, args...)...)
	cmd.Dir = g.proj.Path
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_DIR=" + g.dir, "GIT_WORK_TREE=" + g.proj.Path}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if g.s.dropPrivilegesEnabled() {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: g.s.cfg.AgentUID, Gid: g.s.cfg.AgentGID, Groups: []uint32{g.s.cfg.AgentGID}}
	}
	cmd.Cancel = func() error { killProcessGroup(cmd.Process.Pid); return nil }
	cmd.WaitDelay = time.Second
	var out, diagnostic gitBuffer
	cmd.Stdout = &out
	cmd.Stderr = &diagnostic
	cmd.Stdin = bytes.NewReader(input)
	if err := cmd.Run(); err != nil {
		if out.oversized || diagnostic.oversized {
			return nil, errors.New("Git output exceeds 2 MiB")
		}
		if g.ctx.Err() != nil {
			return nil, g.ctx.Err()
		}
		if detail := strings.TrimSpace(diagnostic.data.String()); detail != "" {
			return nil, fmt.Errorf("%s: %w", trimUTF8Head(detail, 512), err)
		}
		return nil, err
	}
	return out.data.Bytes(), nil
}

func (s *Server) handleGit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	g, err := s.openGit(ctx, r.URL.Query().Get("project_id"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	result := map[string]any{"project": g.proj.Name, "branch": g.proj.GitBranch}
	diff := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all", "--no-renames"}
	for key, args := range map[string][]string{
		"unstaged": diff, "staged": append(diff, "--cached"), "untracked": {"ls-files", "--others", "--exclude-standard"},
	} {
		out, err := g.run(nil, args...)
		if err != nil {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
			return
		}
		result[key] = string(out)
	}
	if points, e := g.points(); e == nil {
		result["points"] = points
		if len(points) == 2 {
			files, patch, e := g.interval(points)
			if e != nil {
				result["undo_error"] = e.Error()
			} else {
				result["changed"] = files
				result["patch"] = patch
			}
		}
	} else {
		result["points_error"] = e.Error()
	}
	writeJSON(w, 200, result)
}

// Reserve without holding runMu while Git runs. The viewer stays responsive.
func (g projectGit) reserve() (func(), error) {
	s := g.s
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.gitWriter != "" {
		return nil, errors.New("another Git operation is already in progress")
	}
	for _, run := range s.activeRuns {
		if run.projectPath == g.proj.Path {
			return nil, errors.New("wait for the active turn on this project to finish")
		}
	}
	s.scoutMu.Lock()
	for _, sr := range s.scoutActive {
		if sr.ProjectPath == g.proj.Path || isPathInsideBase(sr.ProjectPath, g.proj.Path) {
			s.scoutMu.Unlock()
			return nil, errors.New("wait for the active scout run on this project to finish")
		}
	}
	s.scoutMu.Unlock()
	s.gitWriter = g.proj.Path
	return func() { s.runMu.Lock(); s.gitWriter = ""; s.runMu.Unlock() }, nil
}

// Separate index, objects, and refs. Only paths from the real index are copied.
func (g projectGit) shadow() projectGit {
	g.dir = filepath.Join(g.s.cfg.WorkspaceAbs, ".diablet", "checkpoints", g.proj.ID)
	return g
}

type point struct {
	ID   string `json:"id"`
	Time int64  `json:"time"`
	base string
}

func (g projectGit) points() ([]point, error) {
	h := g.shadow()
	if _, err := os.Lstat(h.dir); os.IsNotExist(err) {
		return nil, nil
	}
	if err := safeResourceDir(h.dir); err != nil {
		return nil, err
	}
	if err := h.checkFilters(); err != nil {
		return nil, err
	}
	raw, err := h.run(nil, "log", "-2", "--format=%H %ct %s")
	if err != nil {
		return nil, err
	}
	var points []point
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || !isHexString(f[0]) || !isHexString(f[2]) {
			return nil, errors.New("invalid recovery checkpoint")
		}
		ts, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			return nil, err
		}
		points = append(points, point{f[0], ts, f[2]})
	}
	return points, nil
}

// A branch, commit, or index change between checkpoints prevents attributing
// changes to the same working tree. Also skip unmerged entries and submodules.
func (g projectGit) tracked() ([]byte, string, error) {
	head, err := g.run(nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, "", err
	}
	index, err := g.run(nil, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, "", err
	}
	var files bytes.Buffer
	for _, entry := range bytes.Split(index, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok || !bytes.HasSuffix(meta, []byte(" 0")) {
			return nil, "", errors.New("resolve index conflicts before saving a checkpoint")
		}
		if bytes.HasPrefix(meta, []byte("160000 ")) {
			continue
		}
		files.Write(path)
		files.WriteByte(0)
	}
	sum := sha256.New()
	sum.Write([]byte(g.proj.GitBranch + "\x00"))
	sum.Write(head)
	sum.Write(index)
	return files.Bytes(), fmt.Sprintf("%x", sum.Sum(nil)), nil
}

func (g projectGit) checkpoint() error {
	files, base, err := g.tracked()
	if err != nil {
		return err
	}
	h := g.shadow()
	if err = safeResourceDir(filepath.Dir(h.dir)); err != nil {
		return err
	}
	if _, err = os.Lstat(h.dir); os.IsNotExist(err) {
		if _, err = h.run(nil, "init", "-q", "--template=", "-b", "checkpoints"); err != nil {
			return err
		}
	}
	if err = safeResourceDir(h.dir); err != nil {
		return err
	}
	if err = h.checkFilters(); err != nil {
		return err
	}
	if _, err = h.run(nil, "read-tree", "--empty"); err != nil {
		return err
	}
	if _, err = h.run(files, "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return err
	}
	_, err = h.run(nil, "-c", "user.name=Diablet", "-c", "user.email=local@diablet.invalid", "-c", "commit.gpgSign=false", "commit", "--allow-empty", "-qm", base)
	return err
}

// Compare only the two visible checkpoints. Free-form revisions are rejected.
func (g projectGit) interval(points []point) ([]string, string, error) {
	if points[0].base != points[1].base {
		return nil, "", errors.New("Branch, commit, or index changed between checkpoints. Undo is unavailable.")
	}
	h := g.shadow()
	args := []string{"diff", "--no-color", "--no-renames", "--no-ext-diff", "--no-textconv", points[1].ID, points[0].ID}
	names, err := h.run(nil, append(args, "--name-only", "-z")...)
	if err != nil {
		return nil, "", err
	}
	if !utf8.Valid(names) {
		return nil, "", errors.New("non-UTF-8 filename")
	}
	files := strings.Split(string(names), "\x00")
	patch, err := h.run(nil, args...)
	return files[:len(files)-1], string(patch), err
}

func (g projectGit) undo(req pointRequest) error {
	points, err := g.points()
	if err != nil {
		return err
	}
	if len(points) != 2 || points[0].ID != req.After || points[1].ID != req.Before {
		return errors.New("checkpoints changed; refresh the viewer")
	}
	files, _, err := g.interval(points)
	if err != nil {
		return err
	}
	if !slices.Contains(files, req.File) {
		return errors.New("file outside checkpoint interval")
	}
	tracked, base, err := g.tracked()
	if err != nil {
		return err
	}
	if base != points[0].base || !slices.Contains(strings.Split(string(tracked), "\x00"), req.File) {
		return errors.New("project branch, commit, or index has changed")
	}
	h := g.shadow()
	// Build the shadow index with only the chosen path. Verify the full file
	// even if a textual patch could apply over unrelated edits.
	if _, err = h.run(nil, "read-tree", "--empty"); err != nil {
		return err
	}
	if _, err = h.run([]byte(req.File+"\x00"), "update-index", "--add", "--remove", "-z", "--stdin"); err != nil {
		return err
	}
	if _, err = h.run(nil, "diff-index", "--cached", "--quiet", req.After, "--", req.File); err != nil {
		return errors.New("file changed after the latest checkpoint; keeping current version")
	}
	delta, err := h.run(nil, "diff", "--binary", "--no-color", "--no-renames", "--no-ext-diff", "--no-textconv", req.After, req.Before, "--", req.File)
	if err != nil {
		return err
	}
	_, err = h.run(delta, "apply", "--index", "--whitespace=nowarn")
	return err
}

type pointRequest struct {
	Action string `json:"action"`
	Before string `json:"before"`
	After  string `json:"after"`
	File   string `json:"file"`
}

func (s *Server) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var req pointRequest
	if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req) != nil || (req.Action != "save" && req.Action != "undo") {
		writeJSON(w, 400, map[string]string{"error": "invalid operation"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	g, err := s.openGit(ctx, r.URL.Query().Get("project_id"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	release, err := g.reserve()
	if err == nil {
		defer release()
		if req.Action == "save" {
			err = g.checkpoint()
		} else {
			err = g.undo(req)
		}
	}
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
