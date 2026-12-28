package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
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
)

// Rotation is explicit. The server builds candidates, rechecks references,
// and never accepts raw delete paths from the client.
const retentionAge = 30 * 24 * time.Hour

type storageFile struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Token string `json:"token"`
	path  string
}
type storageReport struct {
	Total    int64         `json:"total_bytes"`
	Eligible int64         `json:"eligible_bytes"`
	Files    []storageFile `json:"files"`
}

type sessionPurgeReport struct {
	Backups    int   `json:"backups"`
	Outputs    int   `json:"outputs"`
	Images     int   `json:"images"`
	Uploads    int   `json:"uploads"`
	Scouts     int   `json:"scouts"`
	TotalFiles int   `json:"total_files"`
	FreedBytes int64 `json:"freed_bytes"`
}

func safeResourceDir(dir string) error {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if resolved != filepath.Clean(dir) {
		return fmt.Errorf("symlinked directory not allowed: %s", dir)
	}
	return nil
}

func fileToken(path string, info os.FileInfo) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", path, info.Size(), info.ModTime().UnixNano()))))
}

// Inspect decoded JSON strings too so names with spaces, escaped characters,
// and paths inside text messages are preserved.
func scanReferences(path string, protect func(string)) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("unexpected file: %s", path)
	}
	dec := json.NewDecoder(bufio.NewReader(f))
	depth := 0
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if depth != 0 {
				return fmt.Errorf("incomplete file: %s", filepath.Base(path))
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not verify %s: %w", filepath.Base(path), err)
		}
		switch v := token.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				depth++
			} else {
				depth--
			}
		case string:
			protect(v)
		}
	}
}

// Scan a log in fixed overlapping chunks to avoid loading 8 MiB per file into RAM.
func scanLogReferences(path string, names map[string]bool) error {
	if len(names) == 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBashLog {
		return fmt.Errorf("could not verify log %s", filepath.Base(path))
	}
	maxNameLen := 0
	for name := range names {
		if len(name) > maxNameLen {
			maxNameLen = len(name)
		}
	}
	const chunkSize = 64 * 1024
	buf := make([]byte, maxNameLen+chunkSize)
	overlap := 0
	total := 0
	for len(names) > 0 {
		n, rErr := f.Read(buf[overlap:])
		if n > 0 {
			total += n
			if total > maxBashLog {
				return fmt.Errorf("could not verify log %s", filepath.Base(path))
			}
			window := buf[:overlap+n]
			for name := range names {
				if bytes.Contains(window, []byte(name)) {
					delete(names, name)
				}
			}
			keep := maxNameLen - 1
			if keep < 0 {
				keep = 0
			}
			if keep > len(window) {
				keep = len(window)
			}
			if keep > 0 {
				copy(buf[:keep], window[len(window)-keep:])
			}
			overlap = keep
		}
		if errors.Is(rErr, io.EOF) {
			return nil
		}
		if rErr != nil {
			return fmt.Errorf("could not verify log %s: %w", filepath.Base(path), rErr)
		}
	}
	return nil
}

func (s *Server) storageReport(pins []string) (storageReport, error) {
	var report storageReport
	cutoff := time.Now().Add(-retentionAge)
	var candidates []storageFile
	names := make(map[string]bool)
	for _, src := range []struct{ kind, dir string }{
		{"outputs", s.outputDir()}, {"uploads", filepath.Join(s.cfg.WorkspaceAbs, "uploads")},
		{"images", s.mediaDir()}, {"backups", s.sessionsArchiveDir()},
	} {
		if err := safeResourceDir(src.dir); err != nil {
			return report, err
		}
		entries, err := os.ReadDir(src.dir)
		if err != nil {
			return report, err
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") || !e.Type().IsRegular() {
				continue
			}
			switch src.kind {
			case "outputs":
				if !strings.HasPrefix(name, "bash-") || !strings.HasSuffix(name, ".log") {
					continue
				}
			case "backups":
				if !strings.HasSuffix(name, ".jsonl") {
					continue
				}
			case "images":
				switch strings.ToLower(filepath.Ext(name)) {
				case ".jpg", ".png", ".gif", ".webp":
				default:
					continue
				}
			}
			info, err := e.Info()
			if err != nil {
				return report, err
			}
			report.Total += info.Size()
			if !info.ModTime().Before(cutoff) {
				continue
			}
			path := filepath.Join(src.dir, name)
			candidates = append(candidates, storageFile{src.kind, name, info.Size(), fileToken(path, info), path})
			names[name] = true
		}
	}
	protect := func(text string) {
		for name := range names {
			if strings.Contains(text, name) {
				delete(names, name)
			}
		}
	}
	for _, pin := range pins {
		protect(pin)
	}
	for _, dir := range []string{s.sessionsDir(), s.sessionsArchiveDir(), filepath.Dir(s.statePath("", "memory")), filepath.Dir(s.memoryPath("")), s.scoutDir()} {
		if len(names) == 0 {
			break
		}
		if err := safeResourceDir(dir); err != nil {
			return report, err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return report, err
		}
		for _, e := range entries {
			if ext := filepath.Ext(e.Name()); ext != ".json" && ext != ".jsonl" {
				continue
			}
			if err := scanReferences(filepath.Join(dir, e.Name()), protect); err != nil {
				return report, err
			}
		}
	}
	// A full log may also reference a path omitted from the inline excerpt.
	if len(names) > 0 {
		logs, err := os.ReadDir(s.outputDir())
		if err != nil {
			return report, err
		}
		for _, e := range logs {
			if len(names) == 0 {
				break
			}
			if !strings.HasPrefix(e.Name(), "bash-") || !strings.HasSuffix(e.Name(), ".log") || !e.Type().IsRegular() {
				continue
			}
			if err := scanLogReferences(filepath.Join(s.outputDir(), e.Name()), names); err != nil {
				return report, err
			}
		}
	}
	for _, file := range candidates {
		if names[file.Name] {
			report.Files = append(report.Files, file)
			report.Eligible += file.Size
		}
	}
	return report, nil
}

func (s *Server) rotateStorage(pins, tokens []string) (storageReport, error) {
	// Revalidate while idle. No chat or scout run can start during deletion.
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.scoutMu.Lock()
	defer s.scoutMu.Unlock()
	if len(s.activeRuns) > 0 || len(s.scoutActive) > 0 {
		return storageReport{}, errors.New("wait for active runs to finish before cleaning up")
	}
	report, err := s.storageReport(pins)
	if err != nil || len(tokens) == 0 {
		return report, err
	}
	eligible := make(map[string]storageFile)
	for _, file := range report.Files {
		eligible[file.Token] = file
	}
	var selected []storageFile
	for _, token := range tokens {
		file, ok := eligible[token]
		if !ok {
			return report, errors.New("selection changed, refresh the list")
		}
		delete(eligible, token)
		selected = append(selected, file)
	}
	for _, file := range selected {
		if err := safeResourceDir(filepath.Dir(file.path)); err != nil {
			return report, err
		}
		info, err := os.Lstat(file.path)
		if err != nil || !info.Mode().IsRegular() || fileToken(file.path, info) != file.Token {
			return report, errors.New("file changed")
		}
		if err := os.Remove(file.path); err != nil {
			return report, err
		}
	}
	return s.storageReport(pins)
}

func (s *Server) handleStorage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		Pins   []string `json:"protect"`
		Tokens []string `json:"remove"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request"})
		return
	}
	report, err := s.rotateStorage(req.Pins, req.Tokens)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, report)
}

func isValidResourceFile(kind, name string) bool {
	if strings.HasPrefix(name, ".") {
		return false
	}
	switch kind {
	case "outputs":
		return strings.HasPrefix(name, "bash-") && strings.HasSuffix(name, ".log")
	case "backups", "scouts":
		return strings.HasSuffix(name, ".jsonl")
	case "images":
		switch strings.ToLower(filepath.Ext(name)) {
		case ".jpg", ".png", ".gif", ".webp":
			return true
		default:
			return false
		}
	case "uploads":
		return true
	default:
		return false
	}
}

func scoutBelongsToSession(path, sessionID string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return false, fmt.Errorf("unexpected scout file: %s", filepath.Base(path))
	}
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, rErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev struct {
				Type      string `json:"type"`
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal(trimmed, &ev) == nil && ev.Type == "start" {
				return ev.SessionID == sessionID, nil
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return false, nil
			}
			return false, rErr
		}
	}
}

// collectSessionExclusiveArtifactsLocked identifies backups, bash logs, images,
// uploads, and scout logs belonging exclusively to session id (ignoring the
// 30-day retentionAge) while protecting anything still referenced by any other
// session, fork, backup, scout, or output log. Caller must hold sessionsMu,
// runMu, and scoutMu with zero active chat or scout runs.
func (s *Server) collectSessionExclusiveArtifactsLocked(id string) ([]storageFile, error) {
	allByName := make(map[string][]storageFile)
	for _, src := range []struct{ kind, dir string }{
		{"outputs", s.outputDir()},
		{"uploads", filepath.Join(s.cfg.WorkspaceAbs, "uploads")},
		{"images", s.mediaDir()},
		{"backups", s.sessionsArchiveDir()},
		{"scouts", s.scoutDir()},
	} {
		if _, statErr := os.Lstat(src.dir); errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if err := safeResourceDir(src.dir); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(src.dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || !isValidResourceFile(src.kind, name) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				return nil, err
			}
			path := filepath.Join(src.dir, name)
			allByName[name] = append(allByName[name], storageFile{src.kind, name, info.Size(), fileToken(path, info), path})
		}
	}
	if len(allByName) == 0 {
		return nil, nil
	}

	matched := make(map[string]storageFile) // key: path
	matchedNames := make(map[string]bool)
	matchedPaths := make(map[string]bool)

	addMatch := func(sf storageFile) {
		if _, ok := matched[sf.path]; ok {
			return
		}
		matched[sf.path] = sf
		matchedNames[sf.Name] = true
		matchedPaths[sf.path] = true
	}

	// 1. Direct ownership: archive backups prefixed with <id>- and scouts tagged with session_id=<id>.
	var targetBackups []storageFile
	var targetScouts []storageFile
	for _, list := range allByName {
		for _, sf := range list {
			switch sf.Kind {
			case "backups":
				if extractSessionIDFromArchiveName(sf.Name) == id {
					addMatch(sf)
					targetBackups = append(targetBackups, sf)
				}
			case "scouts":
				ok, err := scoutBelongsToSession(sf.path, id)
				if err != nil {
					return nil, err
				}
				if ok {
					addMatch(sf)
					targetScouts = append(targetScouts, sf)
				}
			}
		}
	}

	// 2. References inside session id's own history, memory, state, backups, and scouts.
	matchReferenced := func(text string) {
		for name, list := range allByName {
			if strings.Contains(text, name) {
				for _, sf := range list {
					if sf.Kind == "scouts" {
						continue
					}
					addMatch(sf)
				}
			}
		}
	}
	targetJSONPaths := []string{
		s.sessionFilePath(id),
		s.memoryPath(id),
		s.statePath(id, "memory"),
		s.statePath(id, "usage"),
		s.statePath(id, "context"),
		s.statePath(id, "pending"),
	}
	for _, sf := range targetBackups {
		targetJSONPaths = append(targetJSONPaths, sf.path)
	}
	for _, sf := range targetScouts {
		targetJSONPaths = append(targetJSONPaths, sf.path)
	}
	for _, p := range targetJSONPaths {
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := safeResourceDir(filepath.Dir(p)); err != nil {
			return nil, err
		}
		if err := scanReferences(p, matchReferenced); err != nil {
			return nil, err
		}
	}

	// Also inspect matched bash logs for media/upload references omitted from inline previews.
	unmatchedNonLog := make(map[string]bool)
	for name, list := range allByName {
		if matchedNames[name] {
			continue
		}
		for _, sf := range list {
			if sf.Kind == "images" || sf.Kind == "uploads" {
				unmatchedNonLog[name] = true
				break
			}
		}
	}
	if len(unmatchedNonLog) > 0 {
		before := make(map[string]bool, len(unmatchedNonLog))
		for k := range unmatchedNonLog {
			before[k] = true
		}
		for _, sf := range matched {
			if sf.Kind != "outputs" {
				continue
			}
			if err := scanLogReferences(sf.path, unmatchedNonLog); err != nil {
				return nil, err
			}
		}
		for name := range before {
			if !unmatchedNonLog[name] {
				for _, sf := range allByName[name] {
					if sf.Kind == "images" || sf.Kind == "uploads" {
						addMatch(sf)
					}
				}
			}
		}
	}

	if len(matchedNames) == 0 {
		return nil, nil
	}

	// 3. Protect any candidate referenced by ANY other session, memory, state, archive, scout, or output log.
	protect := func(text string) {
		for name := range matchedNames {
			if strings.Contains(text, name) {
				delete(matchedNames, name)
			}
		}
	}
	sessionFileBase := id + ".jsonl"
	statePrefix := id + "."
	for _, dir := range []string{
		s.sessionsDir(),
		s.sessionsArchiveDir(),
		filepath.Dir(s.statePath("", "memory")),
		filepath.Dir(s.memoryPath("")),
		s.scoutDir(),
	} {
		if len(matchedNames) == 0 {
			break
		}
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := safeResourceDir(dir); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if len(matchedNames) == 0 {
				break
			}
			name := e.Name()
			if ext := filepath.Ext(name); ext != ".json" && ext != ".jsonl" {
				continue
			}
			full := filepath.Join(dir, name)
			if matchedPaths[full] {
				continue
			}
			if dir == s.sessionsDir() && (name == "index.json" || name == sessionFileBase) {
				continue
			}
			if dir == filepath.Dir(s.memoryPath("")) && name == sessionFileBase {
				continue
			}
			if dir == filepath.Dir(s.statePath("", "memory")) && strings.HasPrefix(name, statePrefix) {
				continue
			}
			if err := scanReferences(full, protect); err != nil {
				return nil, err
			}
		}
	}
	if len(matchedNames) > 0 {
		outDir := s.outputDir()
		if _, err := os.Lstat(outDir); err == nil {
			if err := safeResourceDir(outDir); err != nil {
				return nil, err
			}
			logs, err := os.ReadDir(outDir)
			if err != nil {
				return nil, err
			}
			for _, e := range logs {
				if len(matchedNames) == 0 {
					break
				}
				if !e.Type().IsRegular() || !isValidResourceFile("outputs", e.Name()) {
					continue
				}
				full := filepath.Join(outDir, e.Name())
				if matchedPaths[full] {
					continue
				}
				if err := scanLogReferences(full, matchedNames); err != nil {
					return nil, err
				}
			}
		}
	}

	var result []storageFile
	for _, sf := range matched {
		if matchedNames[sf.Name] {
			result = append(result, sf)
		}
	}
	return result, nil
}

func (s *Server) removePurgeFiles(files []storageFile) sessionPurgeReport {
	var rep sessionPurgeReport
	for _, sf := range files {
		if err := safeResourceDir(filepath.Dir(sf.path)); err != nil {
			continue
		}
		info, err := os.Lstat(sf.path)
		if err != nil || !info.Mode().IsRegular() || fileToken(sf.path, info) != sf.Token {
			continue
		}
		if err := os.Remove(sf.path); err != nil {
			continue
		}
		switch sf.Kind {
		case "backups":
			rep.Backups++
		case "outputs":
			rep.Outputs++
		case "images":
			rep.Images++
		case "uploads":
			rep.Uploads++
		case "scouts":
			rep.Scouts++
		}
		rep.TotalFiles++
		rep.FreedBytes += sf.Size
	}
	return rep
}
