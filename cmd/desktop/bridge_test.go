package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diablet/internal/desktop"
)

type fakeWindow struct {
	window
	readTab func(context.Context, string) desktop.Reply
}

func (w fakeWindow) read(ctx context.Context, want string) desktop.Reply { return w.readTab(ctx, want) }

func TestShareAndCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	received := make(chan desktop.Reply, 1)
	disconnected := make(chan struct{})
	reading := make(chan struct{})
	win := fakeWindow{readTab: func(ctx context.Context, want string) desktop.Reply {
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
	go func() { defer close(done); share(ctx, config{ServerURL: srv.URL, Token: "test"}, win) }()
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
	stream(context.Background(), client, config{ServerURL: srv.URL, Token: "test"}, nil)
	srv.Close()
	if redirected {
		t.Fatal("followed redirect with bearer")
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
	if got, err := loadConfig(path); err != nil || got != cfg {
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
