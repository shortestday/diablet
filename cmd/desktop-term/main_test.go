package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"diablet/internal/desktop"
)

func TestDesktopTerm(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != "/desktop-tab?want=terminal" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected socket request")
		}
		json.NewEncoder(w).Encode(desktop.Reply{Title: "Local", Text: "first\n\núltima"})
	})}
	defer srv.Close()
	go srv.Serve(ln)
	t.Setenv("SCOUT_SOCK", sock)
	for _, tc := range []struct {
		args []string
		text string
	}{
		{nil, "first\n\núltima"}, {[]string{"--lines", "1"}, "última"}, {[]string{"--lines", "99"}, "first\n\núltima"},
	} {
		var out bytes.Buffer
		if err := run(tc.args, &out); err != nil || out.String() != "Terminal: Local\n\n"+tc.text+"\n" {
			t.Fatal(err, out.String())
		}
	}
	t.Setenv("SCOUT_SOCK", "unused")
	var out bytes.Buffer
	var reply desktop.Reply
	if err := run([]string{"--socket", sock, "--json", "--lines", "2"}, &out); err != nil || json.Unmarshal(out.Bytes(), &reply) != nil || reply.Title != "Local" || reply.Text != "\núltima" {
		t.Fatal(err, out.String())
	}
	for _, args := range [][]string{{"--lines", "-1"}, {"command"}} {
		if err := run(args, &out); err == nil || !strings.Contains(err.Error(), "usage:") {
			t.Fatal("expected usage error", err)
		}
	}
}

func TestDesktopTermOff(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, desktop.TerminalOff, 503) })}
	defer srv.Close()
	go srv.Serve(ln)
	var out bytes.Buffer
	if err := run([]string{"--socket", sock}, &out); err == nil || err.Error() != "503 Service Unavailable: terminal sharing is OFF" || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
}
