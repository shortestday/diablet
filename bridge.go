package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"sync"
	"time"

	"diablet/internal/desktop"
)

const desktopUnavailable = "desktop not connected or sharing is OFF"

// A connection owns its pending reads. Never migrate requests to another desktop.
type desktopBridge struct {
	mu     sync.Mutex
	active *desktopConnection
}

type desktopConnection struct {
	reads   chan desktop.Request
	done    chan struct{}
	pending map[string]chan desktop.Reply // guarded by desktopBridge.mu
}

func (b *desktopBridge) status(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	connected := b.active != nil
	b.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]bool{"connected": connected})
}

func (b *desktopBridge) events(w http.ResponseWriter, r *http.Request) {
	// In Go 1.22 a GET pattern also matches HEAD; a probe must not replace the client.
	if r.Method != http.MethodGet {
		http.Error(w, "use GET", http.StatusMethodNotAllowed)
		return
	}
	c := &desktopConnection{
		reads:   make(chan desktop.Request),
		done:    make(chan struct{}),
		pending: make(map[string]chan desktop.Reply),
	}
	b.mu.Lock()
	if b.active != nil {
		close(b.active.done)
	}
	b.active = c
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.active == c {
			b.active = nil
			close(c.done)
		}
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	if rc.Flush() != nil {
		return
	}
	write := func(frame string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer rc.SetWriteDeadline(time.Time{})
		_, err := fmt.Fprint(w, frame)
		return err == nil && rc.Flush() == nil
	}
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		var frame string
		select {
		case <-r.Context().Done():
			return
		case <-c.done:
			// Prevent two desktop clients reconnecting over one another forever.
			write("event: replaced\ndata: {}\n\n")
			return
		case <-ticker.C:
			frame = ": ping\n\n"
		case read := <-c.reads:
			data, _ := json.Marshal(read)
			frame = fmt.Sprintf("event: read\ndata: %s\n\n", data)
		}
		if !write(frame) {
			return
		}
	}
}

func (b *desktopBridge) reply(w http.ResponseWriter, r *http.Request) {
	var reply desktop.Reply
	if !decodeClientJSON(w, r, desktop.MaxBody, &reply) {
		return
	}
	if len(reply.Screenshot) > desktop.MaxPNG {
		http.Error(w, "screenshot exceeds 5 MiB", 413)
		return
	}
	if reply.Screenshot != nil {
		if _, err := png.DecodeConfig(bytes.NewReader(reply.Screenshot)); err != nil {
			http.Error(w, "invalid PNG", 400)
			return
		}
	}
	b.mu.Lock()
	var ch chan desktop.Reply
	if c := b.active; c != nil {
		ch = c.pending[reply.ID]
		delete(c.pending, reply.ID)
	}
	b.mu.Unlock()
	if ch == nil {
		http.Error(w, "unknown or expired read", 404)
		return
	}
	reply.ID = ""
	ch <- reply // buffered; exactly one reply per ID
	w.WriteHeader(http.StatusNoContent)
}

// Unix socket only. Construct the entire outbound message here, never forward
// arbitrary query parameters, headers, bodies or agent-supplied IDs.
func (b *desktopBridge) tab(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "use GET", http.StatusMethodNotAllowed)
		return
	}
	want := r.URL.Query().Get("want")
	if want == "" {
		want = "text"
	}
	if !desktop.ValidWant(want) {
		http.Error(w, "want must be text, screenshot or terminal", 400)
		return
	}
	b.dispatch(w, r, desktop.Request{Want: want})
}

func (b *desktopBridge) act(w http.ResponseWriter, r *http.Request) {
	var req desktop.Request
	if !decodeClientJSON(w, r, desktop.MaxRequest, &req) {
		return
	}
	b.dispatch(w, r, req)
}

func (b *desktopBridge) dispatch(w http.ResponseWriter, r *http.Request, req desktop.Request) {
	req.ID = randomHex(16)
	if err := desktop.Validate(req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), req.Timeout())
	defer cancel()
	want := req.Want
	ch := make(chan desktop.Reply, 1)
	b.mu.Lock()
	c := b.active
	if c == nil {
		b.mu.Unlock()
		http.Error(w, desktopUnavailable, 503)
		return
	}
	if len(c.pending) >= desktop.MaxPending {
		b.mu.Unlock()
		http.Error(w, "too many pending reads", 429)
		return
	}
	c.pending[req.ID] = ch
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(c.pending, req.ID)
		b.mu.Unlock()
	}()

	send := c.reads
	for {
		select {
		case send <- req:
			send = nil
		case <-ctx.Done():
			http.Error(w, "desktop read timed out", 504)
			return
		case <-c.done:
			http.Error(w, desktopUnavailable, 503)
			return
		case reply := <-ch:
			if reply.ErrorCode != "" || reply.Error != "" {
				status := desktopErrorStatus(reply)
				if status == 502 {
					http.Error(w, "desktop could not read active tab", 502)
				} else if r.Method == http.MethodPost {
					writeJSON(w, status, desktop.Reply{Error: reply.Error, ErrorCode: reply.ErrorCode})
				} else {
					http.Error(w, reply.Error, status)
				}
				return
			}
			if (want == "screenshot") != (reply.Screenshot != nil) {
				http.Error(w, "desktop could not read active tab", 502)
				return
			}
			reply.Text = desktop.LimitText(want, reply.Text)
			writeJSON(w, 200, reply)
			return
		}
	}
}

func desktopErrorStatus(reply desktop.Reply) int {
	switch reply.ErrorCode {
	case "tab_off", "terminal_off", "control_off", "no_terminal":
		return 503
	case "stale_ref":
		return 409
	case "password_refused":
		return 403
	case "not_interactable", "not_found", "invalid_selector":
		return 422
	case "timeout":
		return 504
	case "": // older desktops
		switch reply.Error {
		case desktop.TabOff, desktop.TerminalOff, desktop.NoTerminal:
			return 503
		}
	}
	return 502
}
