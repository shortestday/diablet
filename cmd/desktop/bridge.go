package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"diablet/internal/desktop"
)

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

func share(ctx context.Context, cfg config, win window) {
	client := bridgeClient()
	defer client.CloseIdleConnections()
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		if stream(ctx, client, cfg, win) {
			win.stopSharing(ctx)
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

func stream(parent context.Context, client *http.Client, cfg config, win window) (replaced bool) {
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
			if event == "read" && json.Unmarshal([]byte(data), &read) == nil && read.ID != "" && (read.Want == "text" || read.Want == "screenshot") {
				respond(ctx, client, cfg, win, read)
			}
			event, data = "", ""
		}
	}
	return false
}

func respond(parent context.Context, client *http.Client, cfg config, win window, read desktop.Read) {
	ctx, cancel := context.WithTimeout(parent, 9*time.Second)
	defer cancel()
	reply := win.read(ctx, read.Want)
	if ctx.Err() != nil {
		return
	}
	reply.ID = read.ID
	if len(reply.Text) > desktop.MaxText {
		n := desktop.MaxText
		for !utf8.RuneStart(reply.Text[n]) {
			n--
		}
		reply.Text = reply.Text[:n]
	}
	payload, _ := json.Marshal(reply)
	if len(payload) > desktop.MaxBody || len(reply.Screenshot) > desktop.MaxPNG {
		payload, _ = json.Marshal(desktop.Reply{ID: read.ID, Error: "tab exceeds size limit"})
	}
	req, err := http.NewRequestWithContext(ctx, "POST", cfg.ServerURL+"/api/desktop/reply", bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	if res, err := client.Do(req); err == nil {
		res.Body.Close()
	}
}
