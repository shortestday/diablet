package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestCommands(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan desktop.Request, 1)
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req desktop.Request
		if r.Method != "POST" || r.URL.Path != "/desktop-tab/act" || r.Header.Get("Authorization") != "" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		if req.Ref == "e99" {
			w.WriteHeader(409)
			json.NewEncoder(w).Encode(desktop.Reply{Error: "stale", ErrorCode: "stale_ref"})
			return
		}
		requests <- req
		json.NewEncoder(w).Encode(desktop.Reply{Text: "ok"})
	})}
	defer srv.Close()
	go srv.Serve(ln)
	t.Setenv("SCOUT_SOCK", "unused")
	for i, tc := range []struct {
		args []string
		want desktop.Request
	}{
		{[]string{"snapshot", "--interactive", "--selector", "main"}, desktop.Request{Want: "snapshot", Interactive: true, Selector: "main"}},
		{[]string{"click", "@e3"}, desktop.Request{Want: "click", Ref: "e3"}},
		{[]string{"fill", "@e4", "--stdin"}, desktop.Request{Want: "fill", Ref: "e4", Value: "ñ\n"}},
		{[]string{"fill", "e2", "a b"}, desktop.Request{Want: "fill", Ref: "e2", Value: "a b"}},
		{[]string{"select", "@e1", "example"}, desktop.Request{Want: "select", Ref: "e1", Value: "example"}},
		{[]string{"check", "@e1"}, desktop.Request{Want: "check", Ref: "e1"}},
		{[]string{"uncheck", "@e1"}, desktop.Request{Want: "uncheck", Ref: "e1"}},
		{[]string{"press", "Enter"}, desktop.Request{Want: "press", Key: "Enter"}},
		{[]string{"scroll", "down", "100"}, desktop.Request{Want: "scroll", Direction: "down", Amount: 100}},
		{[]string{"scroll", "bottom"}, desktop.Request{Want: "scroll", Direction: "bottom"}},
		{[]string{"goto", "https://x.test"}, desktop.Request{Want: "goto", URL: "https://x.test"}},
		{[]string{"back"}, desktop.Request{Want: "back"}},
		{[]string{"reload"}, desktop.Request{Want: "reload"}},
		{[]string{"wait", "--text", "ok", "--selector", ".x", "--timeout", "1.5"}, desktop.Request{Want: "wait", Value: "ok", Selector: ".x", TimeoutMS: 1500}},
	} {
		var out bytes.Buffer
		args := append(tc.args, "--json")
		if i%2 == 0 {
			args = append([]string{"--socket", socket}, args...)
		} else {
			args = append(args, "--socket", socket)
		}
		if err := execute(args, strings.NewReader("ñ\n"), &out); err != nil || !json.Valid(out.Bytes()) {
			t.Fatal(args, err, out.String())
		}
		if got := <-requests; got != tc.want {
			t.Errorf("%v: %+v != %+v", args, got, tc.want)
		}
	}
	t.Setenv("SCOUT_SOCK", socket)
	var out bytes.Buffer
	if err := run([]string{"click", "@e99", "--json"}, &out); err == nil || !strings.Contains(out.String(), "stale_ref") {
		t.Fatal(err, out.String())
	}
	out.Reset()
	if err := run([]string{"--help"}, &out); err != nil || !strings.Contains(out.String(), "snapshot") {
		t.Fatal(err, out.String())
	}
	for _, args := range [][]string{{"eval"}, {"snapshot", "--stdin"}, {"--json", "--screenshot", "x"}, {"back", "--screenshot", "x"}, {"click", "@e0"}, {"fill", "@e1"}, {"fill", "@e1", "x", "--stdin"}, {"fill", "@e1", "--stdin"}, {"goto", "file:///x"}, {"press", "Ctrl+C"}, {"wait", "--timeout", "0"}, {"scroll", "left"}} {
		if err := execute(args, strings.NewReader(strings.Repeat("a", 65537)), &out); err == nil {
			t.Fatal("accepted", args)
		}
	}
}
