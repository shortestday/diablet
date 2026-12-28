package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"diablet/internal/desktop"
)

func TestDesktopTab(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tab.png")
	socket := filepath.Join(dir, "sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/desktop-tab" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected socket request")
		}
		reply := desktop.Reply{URL: "https://example.test/", Title: "tab"}
		switch r.URL.Query().Get("want") {
		case "text":
			reply.Text = "body"
		case "screenshot":
			reply.Screenshot = []byte("test image")
		default:
			t.Error("unknown request")
		}
		json.NewEncoder(w).Encode(reply)
	})}
	defer srv.Close()
	go srv.Serve(ln)
	t.Setenv("SCOUT_SOCK", socket)
	var out bytes.Buffer
	if err := run(nil, &out); err != nil || out.String() != "URL: https://example.test/\nTitle: tab\n\nbody\n" {
		t.Fatal(err, out.String())
	}
	out.Reset()
	if err := run([]string{"--json"}, &out); err != nil || !json.Valid(out.Bytes()) {
		t.Fatal(err, out.String())
	}
	out.Reset()
	t.Setenv("SCOUT_SOCK", "unused")
	if err := run([]string{"--socket", socket, "--screenshot", path}, &out); err != nil || out.String() != "DIABLET_IMAGE:"+path+"\n" {
		t.Fatal(err, out.String())
	}
	if img, err := os.ReadFile(path); err != nil || string(img) != "test image" {
		t.Fatal("wrong image", err)
	}
}
