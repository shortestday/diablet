package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"diablet/internal/desktop"
)

type fakeWindow struct {
	window
	readView func(context.Context, string) desktop.Reply
}

func (w fakeWindow) read(ctx context.Context, want string) desktop.Reply {
	return w.readView(ctx, want)
}

func TestShareAndCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	received := make(chan desktop.Reply, 1)
	disconnected := make(chan struct{})
	reading := make(chan struct{})
	win := fakeWindow{readView: func(ctx context.Context, want string) desktop.Reply {
		switch want {
		case "text":
			return desktop.Reply{Text: strings.Repeat("a", desktop.MaxText-1) + "ñ"}
		case "screenshot":
			close(reading)
			<-ctx.Done()
			return desktop.Reply{Screenshot: []byte("late")}
		default:
			t.Error("unexpected action")
			return desktop.Reply{}
		}
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected credentials")
		}
		switch r.URL.Path {
		case "/api/desktop/events":
			defer close(disconnected)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `: ping

event: read
data: {"id":"a","want":"navigate"}

event: read
data: {"id":"b","want":"text"}

event: read
data: {"id":"c","want":"screenshot"}

`)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/api/desktop/reply":
			var reply desktop.Reply
			if json.NewDecoder(r.Body).Decode(&reply) != nil || reply.ID != "b" {
				t.Error("invalid or late reply")
			}
			received <- reply
		default:
			t.Error("unrecognized path")
		}
	}))
	defer srv.Close()
	defer cancel()
	done := make(chan struct{})
	session := &sharingSession{win: win, tab: true}
	go func() { defer close(done); session.share(ctx, config{ServerURL: srv.URL, Token: "test"}) }()
	select {
	case got := <-received:
		if len(got.Text) != desktop.MaxText-1 {
			t.Error("UTF-8 truncation failed")
		}
	case <-ctx.Done():
		t.Fatal("no reply")
	}
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("no screenshot request")
	}
	cancel()
	for _, ch := range []chan struct{}{done, disconnected} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("OFF failed to close stream")
		}
	}
}

func TestShareRejectsRedirect(t *testing.T) {
	redirected := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			redirected = true
			return
		}
		http.Redirect(w, r, "/other", 307)
	}))
	client := bridgeClient()
	defer client.CloseIdleConnections()
	new(sharingSession).stream(context.Background(), client, config{ServerURL: srv.URL, Token: "test"})
	srv.Close()
	if redirected {
		t.Fatal("followed redirect with bearer")
	}
}

func TestTerminalPresets(t *testing.T) {
	for _, terminals := range []string{``, `,"terminals":[]`, `,"terminals":[{"name":"Local","cmd":[]},{"name":"Demo","cmd":["/usr/bin/printf","a b","$HOME"]}]`} {
		var cfg config
		if err := json.Unmarshal([]byte(`{"server_url":"https://example.test","token":"test"`+terminals+`}`), &cfg); err != nil {
			t.Fatal(err)
		}
		if err := cfg.validate(); err != nil {
			t.Fatal(err)
		}
		expected := []terminalPreset{{Name: "Local", Cmd: []string{}}}
		if strings.Contains(terminals, "Demo") {
			expected = append(expected, terminalPreset{Name: "Demo", Cmd: []string{"/usr/bin/printf", "a b", "$HOME"}})
		}
		if !reflect.DeepEqual(cfg.Terminals, expected) {
			t.Fatalf("unexpected presets: %#v", cfg.Terminals)
		}
	}
	for _, bad := range []terminalPreset{{Name: ""}, {Name: "empty", Cmd: []string{""}}, {Name: "bad", Cmd: []string{"echo", "a\x00b"}}} {
		cfg := config{ServerURL: "https://example.test", Token: "test", Terminals: []terminalPreset{bad}}
		if cfg.validate() == nil {
			t.Fatalf("accepted invalid preset: %#v", bad)
		}
	}
}

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop", "config.json")
	cfg := config{ServerURL: "https://example.test/", Token: "test"}
	if err := cfg.validate(); err != nil || cfg.ServerURL != "https://example.test" {
		t.Fatal(err)
	}
	if err := saveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := loadConfig(path); err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatal("config round trip failed", err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("accepted insecure permissions")
	}
	cfg.ServerURL = "https://user:pass@example.test/"
	if cfg.validate() == nil {
		t.Fatal("accepted embedded credentials")
	}
}

type toggleWindow struct {
	fakeWindow
	replaced chan context.Context
}

func (w toggleWindow) stopSharing(ctx context.Context) { w.replaced <- ctx }

func TestIndependentSharing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	events := make(chan string)
	replies := make(chan desktop.Reply, 8)
	disconnected := make(chan struct{}, 4)
	var connections atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/desktop/events":
			connections.Add(1)
			defer func() { disconnected <- struct{}{} }()
			w.Header().Set("Content-Type", "text/event-stream")
			for {
				select {
				case <-ctx.Done():
					return
				case <-r.Context().Done():
					return
				case event := <-events:
					io.WriteString(w, event)
					w.(http.Flusher).Flush()
				}
			}
		case "/api/desktop/reply":
			var reply desktop.Reply
			if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
				t.Error(err)
			}
			replies <- reply
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer srv.Close()
	defer cancel()
	reading := make(chan struct{}, 1)
	tail := strings.Repeat("a", desktop.MaxText-1)
	win := toggleWindow{fakeWindow: fakeWindow{readView: func(ctx context.Context, want string) desktop.Reply {
		switch want {
		case "terminal":
			return desktop.Reply{Text: "oldñ" + tail}
		case "text":
			return desktop.Reply{Text: "page"}
		case "screenshot":
			reading <- struct{}{}
			<-ctx.Done()
			return desktop.Reply{Screenshot: []byte("private")}
		default:
			t.Error("unexpected read", want)
			return desktop.Reply{}
		}
	}}, replaced: make(chan context.Context, 1)}
	toggle := sharingToggle(config{ServerURL: srv.URL, Token: "test"}, win)
	defer toggle(false, false)
	send := func(frame string) {
		t.Helper()
		select {
		case events <- frame:
		case <-ctx.Done():
			t.Fatal("no stream")
		}
	}
	read := func(want string) { send(fmt.Sprintf("event: read\ndata: {\"id\":\"id\",\"want\":%q}\n\n", want)) }
	expect := func(text, msg string) {
		t.Helper()
		select {
		case got := <-replies:
			if got.ID != "id" || got.Text != text || got.Error != msg || got.Screenshot != nil {
				t.Fatalf("unexpected reply: %q, %d bytes", got.Error, len(got.Text))
			}
		case <-ctx.Done():
			t.Fatal("missing reply")
		}
	}
	closed := func() {
		t.Helper()
		select {
		case <-disconnected:
		case <-time.After(time.Second):
			t.Fatal("stream not disconnected")
		}
	}
	toggle(false, false)
	toggle(false, true)
	read("stdin") // not a read: ignore it
	read("text")
	expect("", desktop.TabOff)
	read("screenshot")
	expect("", desktop.TabOff)
	read("terminal")
	expect(tail, "")
	toggle(true, true)
	read("screenshot")
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("missing screenshot read")
	}
	toggle(false, true) // revoke in-flight snapshot without interrupting VTE
	expect("", desktop.TabOff)
	toggle(true, false)
	read("terminal")
	expect("", desktop.TerminalOff)
	read("text")
	expect("page", "")
	if connections.Load() != 1 {
		t.Fatal("switching permissions replaced the SSE connection")
	}
	toggle(false, false)
	closed()
	toggle(true, true)
	send("event: replaced\ndata: {}\n\n")
	select {
	case session := <-win.replaced:
		if session.Err() != nil {
			t.Fatal("stale replacement")
		}
		toggle(false, true) // GTK clears both in order
		toggle(false, false)
		if session.Err() == nil {
			t.Fatal("session survived replacement")
		}
	case <-ctx.Done():
		t.Fatal("replacement not dispatched to UI")
	}
	closed()
	if connections.Load() != 2 {
		t.Fatal("unexpected reconnect")
	}
}
