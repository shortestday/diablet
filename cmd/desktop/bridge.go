package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"diablet/internal/desktop"
)

// Only the UI thread starts/stops a session. Changing one permission while
// the other is ON must neither replace the stream nor revive an old read.
func sharingToggle(cfg config, win window) func(tab, term bool) {
	var session *sharingSession
	var cancel context.CancelFunc
	return func(tab, term bool) {
		if !tab && !term {
			if session != nil {
				cancel()
				session = nil
			}
			return
		}
		if session == nil {
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			session = &sharingSession{win: win, tab: tab, term: term}
			go session.share(ctx, cfg)
			return
		}
		session.mu.Lock()
		defer session.mu.Unlock()
		session.tab, session.term = tab, term
		if session.revoke != nil && !session.allowed(session.reading) {
			session.revoke()
		}
	}
}

// The SSE loop handles one read at a time. Keep its context revocable
// through encoding and upload, not just while waiting for the UI thread.
type sharingSession struct {
	win       window
	mu        sync.Mutex
	tab, term bool
	reading   string
	revoke    context.CancelFunc
}

// Called with mu held.
func (s *sharingSession) allowed(want string) bool {
	switch want {
	case "terminal":
		return s.term
	case "text", "screenshot":
		return s.tab
	default:
		return false
	}
}

func (s *sharingSession) beginRead(parent context.Context, want string) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.allowed(want) {
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	s.reading, s.revoke = want, cancel
	return ctx
}

// No cookie jar, no redirects and no request/error logging: only these two
// fixed endpoints receive the bearer. Each sharing session owns its sockets.
func bridgeClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 10 * time.Second
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s *sharingSession) share(ctx context.Context, cfg config) {
	client := bridgeClient()
	defer client.CloseIdleConnections()
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		if s.stream(ctx, client, cfg) {
			s.win.stopSharing(ctx)
			return
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(delay*2, 30*time.Second)
		}
	}
}

func (s *sharingSession) stream(parent context.Context, client *http.Client, cfg config) (replaced bool) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", cfg.ServerURL+"/api/desktop/events", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Accept", "text/event-stream")
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return false
	}
	// The server pings every 20 seconds. Recover from silently broken links.
	watchdog := time.AfterFunc(50*time.Second, cancel)
	defer watchdog.Stop()
	scanner := bufio.NewScanner(res.Body)
	var event, data string
	for scanner.Scan() && ctx.Err() == nil {
		watchdog.Reset(50 * time.Second)
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(line[6:])
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimSpace(line[5:])
		case line == "":
			if event == "replaced" {
				return true
			}
			var read desktop.Read
			if event == "read" && json.Unmarshal([]byte(data), &read) == nil && read.ID != "" && desktop.ValidWant(read.Want) {
				s.respond(ctx, client, cfg, read)
			}
			event, data = "", ""
		}
	}
	return false
}

func (s *sharingSession) respond(parent context.Context, client *http.Client, cfg config, read desktop.Read) {
	ctx, cancel := context.WithTimeout(parent, 9*time.Second)
	defer cancel()
	var reply desktop.Reply
	access := s.beginRead(ctx, read.Want)
	if access != nil {
		reply = s.win.read(access, read.Want)
		if ctx.Err() != nil {
			return
		}
	}
	if access == nil || access.Err() != nil {
		msg := desktop.TabOff
		if read.Want == "terminal" {
			msg = desktop.TerminalOff
		}
		reply = desktop.Reply{Error: msg}
		access = ctx // only the refusal may outlive the permission
	}
	reply.ID = read.ID
	reply.Text = desktop.LimitText(read.Want, reply.Text)
	payload, _ := json.Marshal(reply)
	if len(payload) > desktop.MaxBody || len(reply.Screenshot) > desktop.MaxPNG {
		payload, _ = json.Marshal(desktop.Reply{ID: read.ID, Error: "tab exceeds size limit"})
	}
	req, err := http.NewRequestWithContext(access, "POST", cfg.ServerURL+"/api/desktop/reply", bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	if res, err := client.Do(req); err == nil {
		res.Body.Close()
	}
}
