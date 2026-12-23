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
