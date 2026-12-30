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
	"slices"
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

func (w fakeWindow) read(ctx context.Context, r desktop.Request) desktop.Reply {
	return w.readView(ctx, r.Want)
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

func TestParseCommand(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"", []string{}},
		{" \t\n ", []string{}},
		{"  ssh\t-p  2222 user@host ", []string{"ssh", "-p", "2222", "user@host"}},
		{`'/path with spaces/app' "a b" 'María Díaz'`, []string{"/path with spaces/app", "a b", "María Díaz"}},
		{`cmd pre"two words"'!' '' ""`, []string{"cmd", "pretwo words!", "", ""}},
		{`cmd one\ two \" \' \\ "a\"b" 'c:\tmp'`, []string{"cmd", "one two", `"`, `'`, `\`, `a"b`, `c:\tmp`}},
		{`cmd '$HOME' * | > ; $(whoami) && ~`, []string{"cmd", "$HOME", "*", "|", ">", ";", "$(whoami)", "&&", "~"}},
	} {
		got, err := parseCommand(tc.raw)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseCommand(%q) = %#v, %v; want %#v", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{`'`, `cmd "open`, `cmd 'open`, `cmd \`, `cmd "\`, `'' arg`, `""`, "a\x00b", "cmd '\x00'", "cmd \\\x00"} {
		if _, err := parseCommand(bad); err == nil {
			t.Errorf("accepted invalid command %q", bad)
		}
	}
}

func TestFormatCommand(t *testing.T) {
	for _, argv := range [][]string{
		{}, {"ssh", "user@host"}, {"/my app", "", "it's", `"`, `\`, `\"`, "Español\t🙂", "a\nb", "a\u2003b"},
	} {
		display := formatCommand(argv)
		got, err := parseCommand(display)
		if err != nil || !reflect.DeepEqual(got, argv) {
			t.Errorf("%q formatted as %q parsed as %#v (%v)", argv, display, got, err)
		}
	}
	if got := formatCommand([]string{"ssh", "-p", "2222", "user@host"}); got != "ssh -p 2222 user@host" {
		t.Errorf("unexpected display: %q", got)
	}
}

func TestPresetEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop", "config.json")
	disk := config{ServerURL: "https://saved.test/", Token: " saved ", StartURL: "https://start.test/"}
	if err := saveConfig(path, disk); err != nil {
		t.Fatal(err)
	}
	runtime := config{ServerURL: "https://temporary.test", Token: "temporary", StartURL: "about:blank"}
	if err := runtime.validate(); err != nil {
		t.Fatal(err)
	}
	editor := presetEditor{path: path, presets: runtime.Terminals}
	local := terminalPreset{Name: "Local", Cmd: []string{}}
	remote := terminalPreset{Name: "Server SSH", Cmd: []string{"ssh", "-i", "my key", "user@host"}}
	shell := terminalPreset{Name: "Shell", Cmd: []string{}}
	check := func(remove int, name, raw string, want ...terminalPreset) {
		t.Helper()
		if err := editor.save(remove, name, raw); err != nil {
			t.Fatal(err)
		}
		disk.Terminals = want
		got, err := loadConfig(path) // also enforces 0600
		if err != nil || !reflect.DeepEqual(got, disk) || !reflect.DeepEqual(editor.presets, want) {
			t.Fatalf("disk: %#v (%v); editor: %#v; want %#v", got, err, editor.presets, disk)
		}
	}
	check(-1, " Server SSH ", `ssh -i "my key" user@host`, local, remote)
	// External credential changes after the dialog opened must survive too.
	disk.Token = "rotated"
	disk.StartURL = ""
	if err := saveConfig(path, disk); err != nil {
		t.Fatal(err)
	}
	check(-1, "Shell", "", local, remote, shell)
	check(1, "", "", local, shell)
	check(0, "", "", shell)
	check(0, "", "", local)
	if !reflect.DeepEqual(runtime.Terminals, []terminalPreset{local}) {
		t.Fatal("mutated the startup config")
	}
}

func TestPresetEditorPreservesOtherFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	editor := presetEditor{path: path}
	if err := editor.save(-1, "Local", ""); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := readConfig(path, &fields); err != nil || len(fields) != 1 || fields["terminals"] == nil {
		t.Fatalf("expected only terminals for a new file, got %v (%v)", fields, err)
	}
	const extra = `{"n":12345678901234567890}`
	fields["future"] = json.RawMessage(extra)
	fields["start_url"] = json.RawMessage(`""`)
	if err := saveConfig(path, fields); err != nil {
		t.Fatal(err)
	}
	if err := editor.save(-1, "Test", "printf test"); err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := readConfig(path, &fields); err != nil || len(fields) != 3 || string(fields["future"]) != extra || string(fields["start_url"]) != `""` {
		t.Fatalf("lost unrelated fields: %v (%v)", fields, err)
	}
}

func TestPresetEditorRejectsInvalidChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	initial := []terminalPreset{{Name: "Local", Cmd: []string{}}, {Name: "Other", Cmd: []string{"echo"}}}
	editor := presetEditor{path: path, presets: initial}
	if err := saveConfig(path, config{Terminals: initial}); err != nil {
		t.Fatal(err)
	}
	reject := func(remove int, name, raw string) {
		t.Helper()
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := editor.save(remove, name, raw); err == nil {
			t.Fatalf("accepted change %d %q %q", remove, name, raw)
		}
		after, err := os.ReadFile(path)
		if err != nil || string(before) != string(after) || !reflect.DeepEqual(editor.presets, initial) || editor.presets[0].Name != "Local" {
			t.Fatal("failed save changed file or UI state", err)
		}
	}
	reject(-1, "  ", "")
	reject(-1, "a\x00b", "")
	reject(-1, " Local ", "")
	reject(-1, "New", `echo "`)
	reject(-1, "New", `''`)
	reject(-1, "New", "echo \x00")
	reject(-2, "", "")
	reject(len(initial), "", "")
	if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	reject(0, "", "")
	if err := saveConfig(path, config{Terminals: initial}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	reject(0, "", "")
}

func TestValidateBookmarks(t *testing.T) {
	valid := []bookmark{
		{Name: " Docs ", URL: " https://example.test/a "},
		{Name: "", URL: "http://plain.test"},
		{Name: " \t ", URL: "https://host.test:8443/path?x=1#f"},
	}
	for _, bad := range []bookmark{
		{Name: "js", URL: "javascript:alert(1)"},
		{Name: "file", URL: "file:///etc/passwd"},
		{Name: "data", URL: "data:text/html,x"},
		{Name: "ftp", URL: "ftp://host.test/"},
		{Name: "nul", URL: "https://example.test/\x00"},
		{Name: "nul", URL: "https://example.test/" + "\n"},
		{Name: "cr", URL: "https://example.test/\rhidden"},
		{Name: "nohost", URL: "http://"},
		{Name: "scheme only", URL: "https://?q=1"},
		{Name: "relative", URL: "example.test"},
		{Name: "nul\x00name", URL: "https://example.test/"},
	} {
		cfg := config{ServerURL: "https://example.test", Token: "test", Bookmarks: []bookmark{bad}}
		if cfg.validate() == nil {
			t.Errorf("accepted invalid bookmark %#v", bad)
		}
	}
	cfg := config{ServerURL: "https://example.test/", Token: "test", Bookmarks: valid}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	want := []bookmark{
		{Name: "Docs", URL: "https://example.test/a"},
		{Name: "plain.test", URL: "http://plain.test"},
		{Name: "host.test", URL: "https://host.test:8443/path?x=1#f"},
	}
	if !reflect.DeepEqual(cfg.Bookmarks, want) {
		t.Fatalf("got %#v, want %#v", cfg.Bookmarks, want)
	}
	// Deduplicate exact URLs (after trimming), keeping the first name.
	cfg.Bookmarks = []bookmark{{Name: "First", URL: "https://dup.test/"}, {Name: "Second", URL: "https://dup.test/"}}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Bookmarks, []bookmark{{Name: "First", URL: "https://dup.test/"}}) {
		t.Fatalf("dedup failed: %#v", cfg.Bookmarks)
	}
	if cfg.Bookmarks = nil; cfg.validate() != nil || cfg.Bookmarks != nil {
		t.Fatal("nil bookmarks must stay nil and valid")
	}
}

func TestBookmarkEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop", "config.json")
	disk := config{ServerURL: "https://saved.test/", Token: " saved ", StartURL: "https://start.test/",
		Bookmarks: []bookmark{{Name: "Old", URL: "https://old.test/"}}}
	if err := saveConfig(path, disk); err != nil {
		t.Fatal(err)
	}
	editor := bookmarkEditor{path: path, bookmarks: disk.Bookmarks}
	local := bookmark{Name: "127.0.0.1", URL: "http://127.0.0.1:8080/"}
	docs := bookmark{Name: "Docs", URL: "https://docs.test/guide"}
	check := func(want ...bookmark) {
		t.Helper()
		disk.Bookmarks = want
		if disk.Bookmarks == nil {
			disk.Bookmarks = []bookmark{} // the file keeps an explicit [] after the last removal
		}
		got, err := loadConfig(path) // also enforces 0600
		if err != nil || !reflect.DeepEqual(got, disk) || len(editor.bookmarks) != len(want) {
			t.Fatalf("disk: %#v (%v); editor: %#v; want %#v", got, err, editor.bookmarks, disk)
		}
		for i := range want {
			if editor.bookmarks[i] != want[i] {
				t.Fatalf("editor[%d] = %#v, want %#v", i, editor.bookmarks[i], want[i])
			}
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("permissions: %v (%v)", info.Mode().Perm(), err)
		}
	}
	// Toggle: add (host fallback), add, remove by toggling again.
	if err := editor.toggle(" http://127.0.0.1:8080/ ", ""); err != nil {
		t.Fatal(err)
	}
	check(bookmark{Name: "Old", URL: "https://old.test/"}, local)
	if err := editor.toggle("https://docs.test/guide", "  Docs  "); err != nil {
		t.Fatal(err)
	}
	check(bookmark{Name: "Old", URL: "https://old.test/"}, local, docs)
	if err := editor.toggle("https://docs.test/guide", "ignored"); err != nil {
		t.Fatal(err)
	}
	check(bookmark{Name: "Old", URL: "https://old.test/"}, local)
	// Remove by index.
	if err := editor.remove(0); err != nil {
		t.Fatal(err)
	}
	check(local)
	if err := editor.remove(0); err != nil {
		t.Fatal(err)
	}
	check()
	// External changes to unrelated fields survive every save.
	disk.Token = "rotated"
	disk.StartURL = "about:blank"
	if err := saveConfig(path, disk); err != nil {
		t.Fatal(err)
	}
	if err := editor.toggle("https://new.test", ""); err != nil {
		t.Fatal(err)
	}
	check(bookmark{Name: "new.test", URL: "https://new.test"})
	// Bookmarks never invent or rewrite other sections on disk.
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "terminals") || !strings.Contains(string(raw), `"token":"rotated"`) {
		t.Fatalf("unrelated sections changed: %s (%v)", raw, err)
	}
}

func TestBookmarkEditorPreservesUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	editor := bookmarkEditor{path: path}
	if err := editor.toggle("https://one.test", "One"); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := readConfig(path, &fields); err != nil || len(fields) != 1 || fields["bookmarks"] == nil {
		t.Fatalf("expected only bookmarks for a new file, got %v (%v)", fields, err)
	}
	const extra = `{"n":12345678901234567890}`
	fields["future"] = json.RawMessage(extra)
	fields["token"] = json.RawMessage(`"kept"`)
	fields["start_url"] = json.RawMessage(`""`)
	fields["terminals"] = json.RawMessage(`[{"name":"X","cmd":["echo"]}]`)
	if err := saveConfig(path, fields); err != nil {
		t.Fatal(err)
	}
	if err := editor.remove(0); err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := readConfig(path, &fields); err != nil || len(fields) != 5 || string(fields["future"]) != extra ||
		string(fields["token"]) != `"kept"` || string(fields["start_url"]) != `""` ||
		string(fields["terminals"]) != `[{"name":"X","cmd":["echo"]}]` {
		t.Fatalf("lost unrelated fields: %v (%v)", fields, err)
	}
	// The editor list on disk is authoritative for the next editor instance.
	next := bookmarkEditor{path: path}
	if err := next.toggle("https://two.test", "Two"); err != nil {
		t.Fatal(err)
	}
	stored, err := loadConfig(path)
	if err != nil || !reflect.DeepEqual(stored.Bookmarks, []bookmark{{Name: "Two", URL: "https://two.test"}}) ||
		!reflect.DeepEqual(stored.Terminals, []terminalPreset{{Name: "X", Cmd: []string{"echo"}}}) || stored.Token != "kept" {
		t.Fatalf("unexpected stored config: %#v (%v)", stored, err)
	}
}

func TestBookmarkEditorRejectsInvalidAndDiskErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	initial := []bookmark{{Name: "Keep", URL: "https://keep.test/"}}
	if err := saveConfig(path, config{ServerURL: "https://example.test", Token: "t", Bookmarks: initial}); err != nil {
		t.Fatal(err)
	}
	editor := bookmarkEditor{path: path, bookmarks: slices.Clone(initial)}
	reject := func(run func() error, label string) {
		t.Helper()
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if run() == nil {
			t.Fatalf("accepted %s", label)
		}
		after, err := os.ReadFile(path)
		if err != nil || string(before) != string(after) || !reflect.DeepEqual(editor.bookmarks, initial) {
			t.Fatalf("%s: failed save changed file or memory", label)
		}
	}
	reject(func() error { return editor.toggle("javascript:alert(1)", "x") }, "javascript: URL")
	reject(func() error { return editor.toggle("file:///etc/passwd", "x") }, "file: URL")
	reject(func() error { return editor.toggle("https://bad.test/\x00", "x") }, "NUL in URL")
	reject(func() error { return editor.toggle("about:blank", "x") }, "about:blank")
	reject(func() error { return editor.remove(1) }, "index out of range")
	reject(func() error { return editor.remove(-1) }, "negative index")
	reject(func() error { return editor.save([]bookmark{{Name: "nul\x00", URL: "https://x.test/"}}) }, "NUL in name")
	// Corrupt file: nothing changes, memory stays consistent with the last good state.
	if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	reject(func() error { return editor.toggle("https://another.test", "x") }, "corrupt config.json")
	if err := saveConfig(path, config{Bookmarks: initial}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	reject(func() error { return editor.remove(0) }, "insecure permissions")
	// Unwritable directory: the rename fails and the in-memory list is kept.
	dir := t.TempDir()
	blocked := filepath.Join(dir, "config.json")
	if err := saveConfig(blocked, config{Bookmarks: initial}); err != nil {
		t.Fatal(err)
	}
	e2 := bookmarkEditor{path: blocked, bookmarks: slices.Clone(initial)}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if err := e2.toggle("https://blocked.test", "x"); err == nil {
		t.Fatal("save into a read-only directory unexpectedly succeeded")
	}
	if !reflect.DeepEqual(e2.bookmarks, initial) {
		t.Fatal("memory diverged from disk after a failed save")
	}
	// After the failure, a valid change still works and persists once writable.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := e2.toggle("https://blocked.test", "Blocked"); err != nil {
		t.Fatal(err)
	}
	stored, err := loadConfig(blocked)
	if err != nil || !reflect.DeepEqual(stored.Bookmarks, []bookmark{initial[0], {Name: "Blocked", URL: "https://blocked.test"}}) {
		t.Fatalf("unexpected bookmarks after recovery: %#v (%v)", stored.Bookmarks, err)
	}
	// No stray temp files from the failed atomic writes.
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("unexpected files: %v (%v)", entries, err)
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
		case "text", "snapshot":
			return desktop.Reply{Text: "page"}
		case "back", "fill":
			return desktop.Reply{Text: "ok"}
		case "wait":
			reading <- struct{}{}
			<-ctx.Done()
			return desktop.Reply{Text: "private"}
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
	defer toggle(false, false, false)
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
			if msg == desktop.ControlOff && got.ErrorCode != "control_off" {
				t.Fatalf("missing control_off: %+v", got)
			}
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
	toggle(false, false, false)
	toggle(false, false, true)
	read("stdin") // not a read: ignore it
	read("text")
	expect("", desktop.TabOff)
	read("screenshot")
	expect("", desktop.TabOff)
	read("terminal")
	expect(tail, "")
	toggle(true, false, true)
	read("screenshot")
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("missing screenshot read")
	}
	toggle(false, false, true) // revoke in-flight snapshot without interrupting VTE
	expect("", desktop.TabOff)
	toggle(true, false, false)
	read("terminal")
	expect("", desktop.TerminalOff)
	read("text")
	expect("page", "")
	read("snapshot")
	expect("page", "")
	read("back")
	expect("", desktop.ControlOff)
	toggle(true, true, true)
	read("back")
	expect("ok", "")
	// Invalid requests must never reach the window, even while enabled.
	read("fill")
	send("event: read\ndata: {\"id\":\"id\",\"want\":\"back\",\"js\":\"ignored\"}\n\n")
	data, _ := json.Marshal(desktop.Request{ID: "id", Want: "fill", Ref: "e1", Value: strings.Repeat("<", desktop.MaxValue)})
	send("event: read\ndata: " + string(data) + "\n\n")
	expect("ok", "")
	for _, tab := range []bool{true, false} {
		toggle(true, true, true)
		read("wait")
		select {
		case <-reading:
		case <-ctx.Done():
			t.Fatal("wait did not start")
		}
		toggle(tab, !tab, true) // revoke control, or revoke tab (also denies control)
		expect("", desktop.ControlOff)
		read("back")
		expect("", desktop.ControlOff)
		read("terminal")
		expect(tail, "")
	}
	if connections.Load() != 1 {
		t.Fatal("switching permissions replaced the SSE connection")
	}
	toggle(false, false, false)
	closed()
	toggle(true, true, true)
	read("wait")
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("wait did not start")
	}
	send("event: replaced\ndata: {}\n\n")
	select {
	case session := <-win.replaced:
		if session.Err() != nil {
			t.Fatal("stale replacement")
		}
		toggle(false, false, true) // GTK clears switches in order
		toggle(false, false, false)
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
