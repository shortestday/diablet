package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The registry stores only a verifier digest. The secret is returned once on creation.
type deviceInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Project   string `json:"project_id"`
	Scope     string `json:"scope"`
	CreatedAt string `json:"created_at"`
}

type device struct {
	deviceInfo
	Digest string `json:"digest"`
	ctx    context.Context
	revoke context.CancelFunc
}

func (s *Server) devicesPath() string {
	return filepath.Join(filepath.Dir(s.cfg.AuthTokenFileAbs), "devices.json")
}

func (s *Server) loadDevices() error {
	path := s.devicesPath()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("devices.json must be private (0600)")
	}
	var entries []*device
	if err := readState(path, &entries); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, d := range entries {
		if d == nil || len(d.ID) != 32 || !isHexString(d.ID) || seen[d.ID] || len(d.Digest) != 64 || !isHexString(d.Digest) || d.Project == "" || (d.Scope != "chat" && d.Scope != "tasks") {
			return errors.New("invalid devices registry")
		}
		seen[d.ID] = true
		d.ctx, d.revoke = context.WithCancel(context.Background())
	}
	s.devices = entries
	return nil
}

func decodeClientJSON(w http.ResponseWriter, r *http.Request, limit int64, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if dec.Decode(into) != nil || dec.Decode(new(any)) != io.EOF {
		writeJSON(w, 400, map[string]string{"error": "invalid or oversized request"})
		return false
	}
	return true
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authEnabled {
		writeJSON(w, 403, map[string]string{"error": "enable authentication to manage device keys"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.devicesMu.Lock()
		list := make([]deviceInfo, 0, len(s.devices))
		for _, d := range s.devices {
			list = append(list, d.deviceInfo)
		}
		s.devicesMu.Unlock()
		writeJSON(w, 200, map[string]any{"devices": list})
	case http.MethodPost:
		var req struct {
			Name    string `json:"name"`
			Project string `json:"project_id"`
			Scope   string `json:"scope"`
		}
		if !decodeClientJSON(w, r, 4096, &req) {
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		p, err := s.resolveProject(req.Project)
		if err != nil || p.ID != req.Project || req.Name == "" || len(req.Name) > 100 || (req.Scope != "chat" && req.Scope != "tasks") {
			writeJSON(w, 400, map[string]string{"error": "provide name, project, and scope (chat or tasks)"})
			return
		}
		var secret [48]byte
		if _, err := rand.Read(secret[:]); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not generate token"})
			return
		}
		info := deviceInfo{hex.EncodeToString(secret[:16]), req.Name, p.ID, req.Scope, time.Now().UTC().Format(time.RFC3339)}
		token := "dbt_" + hex.EncodeToString(secret[16:])
		d := &device{deviceInfo: info, Digest: computeSessionHMAC(s.authToken, "device:"+token)}
		d.ctx, d.revoke = context.WithCancel(context.Background())
		s.devicesMu.Lock()
		next := append(s.devices, d)
		err = writeState(s.devicesPath(), next)
		if err == nil {
			s.devices = next
		}
		s.devicesMu.Unlock()
		if err != nil {
			d.revoke()
			writeJSON(w, 500, map[string]string{"error": "could not save device key"})
			return
		}
		writeJSON(w, 201, map[string]any{"device": info, "token": token})
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		s.devicesMu.Lock()
		for i, d := range s.devices {
			if d.ID != id {
				continue
			}
			next := append(s.devices[:i:i], s.devices[i+1:]...)
			if err := writeState(s.devicesPath(), next); err != nil {
				s.devicesMu.Unlock()
				writeJSON(w, 500, map[string]string{"error": "could not revoke device key"})
				return
			}
			s.devices = next
			d.revoke()
			s.devicesMu.Unlock()
			w.WriteHeader(204)
			return
		}
		s.devicesMu.Unlock()
		writeJSON(w, 404, map[string]string{"error": "unknown device key"})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) tokenDevice(token string) *device {
	if !s.authEnabled || len(token) != 68 || !strings.HasPrefix(token, "dbt_") {
		return nil
	}
	digest := computeSessionHMAC(s.authToken, "device:"+token)
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	for _, d := range s.devices {
		if subtle.ConstantTimeCompare([]byte(digest), []byte(d.Digest)) == 1 {
			return d
		}
	}
	return nil
}

// Pocket clients use login + cookie. Four fields and a distinct signature from
// the operator cookie. Each request checks that the device is still registered.
func (s *Server) issueDeviceCookie(w http.ResponseWriter, r *http.Request, d *device) {
	expiry := time.Now().Add(time.Duration(sessionCookieMaxAge) * time.Second).Unix()
	payload := "d." + d.ID + "." + strconv.FormatInt(expiry, 10)
	setSessionCookie(w, r, payload+"."+computeSessionHMAC(s.authToken, payload))
}

func deviceBearer(r *http.Request) string {
	scheme, raw, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	token := strings.TrimSpace(raw)
	if strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, "dbt_") {
		return token
	}
	return ""
}

func (s *Server) requestDevice(r *http.Request) *device {
	if !s.authEnabled {
		return nil
	}
	if r.Header.Get("Authorization") != "" {
		return s.tokenDevice(deviceBearer(r))
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return nil
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 4 || parts[0] != "d" {
		return nil
	}
	expires, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || time.Now().Unix() >= expires {
		return nil
	}
	want := computeSessionHMAC(s.authToken, strings.Join(parts[:3], "."))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[3])) != 1 {
		return nil
	}
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	for _, d := range s.devices {
		if d.ID == parts[1] && d.Scope == "chat" {
			return d
		}
	}
	return nil
}

type deviceKey struct{}

func chatDevice(r *http.Request) *device {
	d, _ := r.Context().Value(deviceKey{}).(*device)
	return d
}

// Installed only on chat routes. All other routes require operator auth,
// including search, export, and context inspection.
func (s *Server) chatAccess(operator http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.isRequestAuthenticated(r) {
			operator(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		d := s.requestDevice(r)
		if d == nil {
			writeJSON(w, 401, map[string]string{"error": "authentication required"})
			return
		}
		if d.Scope != "chat" {
			writeJSON(w, 403, map[string]string{"error": "chat scope required"})
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		detach := context.AfterFunc(d.ctx, cancel)
		defer detach()
		r = r.WithContext(context.WithValue(ctx, deviceKey{}, d))
		switch r.URL.Path {
		case "/api/sessions":
			s.deviceSessions(w, r, d)
		case "/api/chat":
			s.handleChat(w, r)
		case "/api/stop":
			s.deviceStop(w, r, d)
		case "/api/upload":
			s.handleUpload(w, r)
		default:
			if id, ok := strings.CutPrefix(r.URL.Path, "/api/sessions/"); ok && isValidSessionID(id) && r.Method == "GET" {
				s.deviceHistory(w, d, id)
				return
			}
			writeJSON(w, 403, map[string]string{"error": "operation not allowed"})
		}
	}
}

func (d *device) owns(m SessionMeta) bool { return m.DeviceID == d.ID && m.ProjectID == d.Project }

func deviceSessionInfo(m SessionMeta) map[string]string {
	return map[string]string{"id": m.ID, "title": m.Title, "project_id": m.ProjectID, "updated_at": m.UpdatedAt}
}

func (s *Server) deviceSessions(w http.ResponseWriter, r *http.Request, d *device) {
	switch r.Method {
	case http.MethodGet:
		if p := r.URL.Query().Get("project"); p != "" && p != d.Project {
			writeJSON(w, 403, map[string]string{"error": "project not allowed"})
			return
		}
		list := []map[string]string{}
		running := []string{}
		for _, m := range s.listSessionsSorted(d.Project) {
			if d.owns(m) {
				list = append(list, deviceSessionInfo(m))
				if s.isSessionRunning(m.ID) {
					running = append(running, m.ID)
				}
			}
		}
		writeJSON(w, 200, map[string]any{"sessions": list, "running_sessions": running})
	case http.MethodPost:
		var req struct {
			Project string `json:"project_id"`
			Title   string `json:"title"`
		}
		if !decodeClientJSON(w, r, 4096, &req) {
			return
		}
		if req.Project != "" && req.Project != d.Project {
			writeJSON(w, 403, map[string]string{"error": "project not allowed"})
			return
		}
		m, err := s.createSession(createSessionRequest{ProjectID: d.Project, Title: req.Title, deviceID: d.ID})
		if err != nil {
			writeJSON(w, 409, map[string]string{"error": "could not create session"})
			return
		}
		writeJSON(w, 201, map[string]any{"session": deviceSessionInfo(m)})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) deviceHistory(w http.ResponseWriter, d *device, id string) {
	m, ok := s.getSessionMeta(id)
	if !ok || !d.owns(m) {
		writeJSON(w, 404, map[string]string{"error": "session not found"})
		return
	}
	history, err := s.readSessionHistory(id)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "history unavailable"})
		return
	}
	msgs := []HistoryMessage{}
	for _, msg := range history {
		if msg.Role == "user" || msg.Role == "assistant" && msg.Content != "" {
			msgs = append(msgs, HistoryMessage{Role: msg.Role, Content: msg.Content})
		}
	}
	writeJSON(w, 200, map[string]any{"session": deviceSessionInfo(m), "messages": msgs, "running": s.isSessionRunning(id)})
}

func (s *Server) deviceStop(w http.ResponseWriter, r *http.Request, d *device) {
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
	}
	if !decodeClientJSON(w, r, 4096, &req) {
		return
	}
	m, ok := s.getSessionMeta(req.SessionID)
	if !ok || !d.owns(m) {
		writeJSON(w, 404, map[string]string{"error": "session not found"})
		return
	}
	s.runMu.Lock()
	run := s.activeRuns[m.ID]
	if run == nil || run.deviceID != d.ID || req.RunID != "" && (run.stream == nil || run.stream.id != req.RunID) {
		run = nil
	}
	s.runMu.Unlock()
	stopped, _ := s.stopRun(run)
	writeJSON(w, 200, map[string]bool{"stopped": stopped})
}

// Pocket clients receive response text and progress signals only.
// Full traces, diagnostics, and model selection stay in the PWA.
func deviceFrame(frame string) string {
	head, body, ok := strings.Cut(frame, "\ndata: ")
	if !ok {
		return ""
	}
	_, event, _ := strings.Cut(head, "\nevent: ")
	switch event {
	case "delta":
		return head + "\ndata: " + body
	case "turn_done", "tool_start", "tool_end", "stopped", "paused":
		return head + "\ndata: {}\n\n"
	case "error":
		return head + "\ndata: {\"message\":\"Execution error. Check Diablet.\"}\n\n"
	default:
		return ""
	}
}
