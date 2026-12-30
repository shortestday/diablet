package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"diablet/internal/desktop"
)

// Only the UI thread starts/stops a session. Changing one permission while
// another is ON must neither replace the stream nor revive an old read.
func sharingToggle(cfg config, win window) func(tab, control, term bool) {
	var session *sharingSession
	var cancel context.CancelFunc
	return func(tab, control, term bool) {
		control = tab && control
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
			session = &sharingSession{win: win, tab: tab, control: control, term: term}
			go session.share(ctx, cfg)
			return
		}
		session.mu.Lock()
		defer session.mu.Unlock()
		session.tab, session.control, session.term = tab, control, term
		for call := range session.pending {
			if !session.allowed(call.req.Want) {
				call.revoke()
			}
		}
	}
}

type sharingSession struct {
	win                window
	mu                 sync.Mutex
	tab, control, term bool
	pending            map[*call]struct{}
}

// Called with mu held.
func (s *sharingSession) allowed(want string) bool {
	switch want {
	case "terminal":
		return s.term
	case "text", "screenshot", "snapshot":
		return s.tab
	case "click", "fill", "select", "check", "uncheck", "press", "scroll", "goto", "back", "reload", "wait":
		return s.tab && s.control
	default:
		return false
	}
}

// Bind permissions and the deadline at receipt, not after a potentially
// long wait ahead of us. OFF followed by ON must not revive queued work.
type call struct {
	req            desktop.Request
	ctx, access    context.Context
	cancel, revoke context.CancelFunc
}

func (s *sharingSession) begin(parent context.Context, req desktop.Request) *call {
	c := &call{req: req}
	c.ctx, c.cancel = context.WithTimeout(parent, req.Timeout())
	c.access, c.revoke = context.WithCancel(c.ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.allowed(req.Want) {
		c.revoke()
	}
	if s.pending == nil {
		s.pending = make(map[*call]struct{})
	}
	s.pending[c] = struct{}{}
	return c
}

func (s *sharingSession) end(c *call) {
	c.cancel()
	s.mu.Lock()
	delete(s.pending, c)
	s.mu.Unlock()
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
	// Serialize DOM work but never block receipt of a replacement on a wait.
	queue := make(chan *call, desktop.MaxPending)
	defer func() {
		cancel() // invalidate pending calls before the worker drains the queue
		close(queue)
	}()
	go func() {
		for c := range queue {
			s.respond(client, cfg, c)
			s.end(c)
		}
	}()
	scanner := bufio.NewScanner(res.Body)
	scanner.Buffer(nil, desktop.MaxRequest)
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
			var read desktop.Request
			decoder := json.NewDecoder(strings.NewReader(data))
			decoder.DisallowUnknownFields()
			if event == "read" && decoder.Decode(&read) == nil && decoder.Decode(new(any)) == io.EOF &&
				read.ID != "" && desktop.Validate(read) == nil {
				c := s.begin(ctx, read)
				select {
				case queue <- c:
				default: // a peer exceeding the bridge cap: fail closed
					s.end(c)
					return false
				}
			}
			event, data = "", ""
		}
	}
	return false
}

func refused(want string) desktop.Reply {
	switch want {
	case "terminal":
		return desktop.Reply{Error: desktop.TerminalOff, ErrorCode: "terminal_off"}
	case "text", "snapshot", "screenshot":
		return desktop.Reply{Error: desktop.TabOff, ErrorCode: "tab_off"}
	default:
		return desktop.Reply{Error: desktop.ControlOff, ErrorCode: "control_off"}
	}
}

func (s *sharingSession) respond(client *http.Client, cfg config, c *call) {
	read, access := c.req, c.access
	var reply desktop.Reply
	if access.Err() == nil {
		reply = s.win.read(access, read)
	}
	if c.ctx.Err() != nil {
		return
	}
	if access.Err() != nil {
		reply = refused(read.Want)
		access = c.ctx // only the refusal may outlive the permission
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
