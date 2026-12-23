package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// A bundle without extraction paths. Images are deduplicated by name and the
// target instance assigns fresh IDs, paths, models, and URLs.
type sessionBundle struct {
	Version int               `json:"version"`
	Title   string            `json:"title"`
	Chat    []HistoryMessage  `json:"chat"`
	Memory  []HistoryMessage  `json:"memory"`
	Images  map[string][]byte `json:"images"`
}

func (b *sessionBundle) prepare() ([]*MediaAttachment, error) {
	var refs []*MediaAttachment
	for _, msgs := range [][]HistoryMessage{b.Chat, b.Memory} {
		if len(msgs) == 0 {
			return nil, errors.New("chat or memory is empty")
		}
		for i := range msgs {
			m := &msgs[i]
			m.InterventionID, m.JSONLIndex, m.Meta = "", nil, nil
			if m.Compact != nil {
				m.Compact.BackupFile = ""
			}
			for j := range m.Images {
				img := &m.Images[j]
				name := img.MediaFile
				if name == "" || len(name) > 255 || strings.ContainsAny(name, "/\\\x00") || strings.Contains(name, "..") {
					return nil, errors.New("invalid image filename")
				}
				refs = append(refs, img)
			}
		}
		data, err := memoryJSONL(msgs)
		if err != nil {
			return nil, err
		}
		if _, err = parseMemory(data); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

func (s *Server) exportSession(id string) ([]byte, error) {
	meta, ok := s.getSessionMeta(id)
	if !ok {
		return nil, errors.New("session not found")
	}
	if s.isSessionRunning(id) {
		return nil, errors.New("wait for the active turn to finish")
	}
	history, err := s.historySince(id, 0)
	if err != nil {
		return nil, err
	}
	work, err := s.forkMemory(id, history)
	if err != nil {
		return nil, err
	}
	b := sessionBundle{1, meta.Title, history, work.Messages, make(map[string][]byte)}
	refs, err := b.prepare()
	if err != nil {
		return nil, err
	}
	if err = safeResourceDir(s.mediaDir()); err != nil {
		return nil, err
	}
	total := 0
	for _, img := range refs {
		if b.Images[img.MediaFile] != nil {
			continue
		}
		data, ok := s.readMedia(*img)
		if !ok {
			return nil, fmt.Errorf("missing or invalid image: %s", img.MediaFile)
		}
		total += len(data)
		if total > maxUploadBytes*3/4 {
			return nil, errors.New("too many images to export")
		}
		b.Images[img.MediaFile] = data
	}
	data, err := json.Marshal(b)
	if len(data) > maxUploadBytes {
		return nil, errors.New("session exceeds 100 MiB")
	}
	return data, err
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != "GET" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	data, err := s.exportSession(id)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", "attachment; filename="+id+".diablet.json")
	_, _ = w.Write(data)
}

func (s *Server) importSession(data []byte, proj ProjectInfo) (SessionMeta, error) {
	var b sessionBundle
	if !utf8.Valid(data) || json.Unmarshal(data, &b) != nil || b.Version != 1 {
		return SessionMeta{}, errors.New("invalid session format")
	}
	refs, err := b.prepare()
	if err != nil {
		return SessionMeta{}, err
	}
	if err = safeResourceDir(s.mediaDir()); err != nil {
		return SessionMeta{}, err
	}
	media := make(map[string]MediaAttachment)
	for _, img := range refs {
		key := img.MediaFile
		saved, ok := media[key]
		if !ok {
			raw := b.Images[key]
			mime := http.DetectContentType(raw)
			ext, valid := allowedImageExt(mime)
			if !valid || len(raw) > maxImageBytes {
				return SessionMeta{}, errors.New("image missing, invalid, or larger than 5 MiB")
			}
			name := randomHex(16) + ext
			saved = MediaAttachment{MediaFile: name, URL: "/api/media/" + name, MimeType: mime, Size: int64(len(raw))}
			media[key] = saved
		}
		*img = saved
	}
	if len(media) != len(b.Images) {
		return SessionMeta{}, errors.New("unreferenced images in bundle")
	}
	var paths []string
	defer func() {
		for _, path := range paths {
			_ = os.Remove(path)
		}
	}()
	for key, img := range media {
		path := filepath.Join(s.mediaDir(), img.MediaFile)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			return SessionMeta{}, err
		}
		paths = append(paths, path)
		_, err = f.Write(b.Images[key])
		if err == nil && s.dropPrivilegesEnabled() {
			err = f.Chown(int(s.cfg.AgentUID), int(s.cfg.AgentGID))
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return SessionMeta{}, err
		}
	}
	profile := s.activeModelProfile()
	src := SessionMeta{ProjectID: proj.ID, ProjectPath: proj.Path, ProviderID: profile.ID, Model: profile.Model}
	work := memoryVersion{Anchor: len(b.Chat), Through: len(b.Chat), Messages: b.Memory}
	meta, err := s.createForkedSession(src, trimUTF8Head(b.Title, 256)+" (imported)", b.Chat, work, 0)
	if err == nil {
		paths = nil
	}
	return meta, err
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	p, err := s.resolveProject(r.URL.Query().Get("project_id"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxUploadBytes))
	if err != nil {
		writeJSON(w, 413, map[string]string{"error": "could not read session (max 100 MiB)"})
		return
	}
	meta, err := s.importSession(data, p)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 201, map[string]any{"session": meta})
}
