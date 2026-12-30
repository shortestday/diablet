package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"diablet/internal/desktop"
)

func desktopServer() *Server { return &Server{authEnabled: true, authToken: []byte("test-key")} }

func TestDesktopAuth(t *testing.T) {
	s := desktopServer()
	mux := s.routes()
	for endpoint, method := range map[string]string{"events": "GET", "reply": "POST", "status": "GET"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/api/desktop/"+endpoint, nil))
		if w.Code != 401 {
			t.Errorf("%s: %d", endpoint, w.Code)
		}
	}
	req := httptest.NewRequest("GET", "/api/desktop/status", nil)
	cookie := httptest.NewRecorder()
	s.issueSessionCookie(cookie, req)
	req.AddCookie(cookie.Result().Cookies()[0])
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"connected":false}` {
		t.Fatal(w.Code, w.Body)
	}
}

func TestDesktopUnixIsolation(t *testing.T) {
	s := desktopServer()
	s.cfg.ScoutSockPath = filepath.Join(t.TempDir(), "s")
	srv, ln, err := s.startScoutUnixSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer srv.Close()
	client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.cfg.ScoutSockPath)
	}}}
	defer client.CloseIdleConnections()
	for path, code := range map[string]int{
		"/desktop-tab":               503,
		"/desktop-tab?want=terminal": 503,
		"/desktop-tab?want=click":    400,
		"/desktop-tab?want=stdin":    400,
		"/api/config":                404,
		"/api/desktop/events":        404,
		"/api/desktop/reply":         404,
		"/api/desktop/status":        404,
	} {
		res, err := client.Get("http://unix" + path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != code || (code == 503 && strings.TrimSpace(string(body)) != desktopUnavailable) {
			t.Fatalf("%s: %d %q %v", path, res.StatusCode, body, err)
		}
	}
}

func connectDesktop(t *testing.T, server *httptest.Server) *bufio.Reader {
	t.Helper()
	req, _ := http.NewRequest("GET", server.URL+"/api/desktop/events", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" || res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatal(res.Status, res.Header)
	}
	return bufio.NewReader(res.Body)
}

func readDesktop(t *testing.T, ctx context.Context, s *Server, stream *bufio.Reader, want string) (string, <-chan *httptest.ResponseRecorder) {
	t.Helper()
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/desktop-tab?want="+want+"&url=ignored&js=ignored", nil)
		s.desktop.tab(w, req.WithContext(ctx))
		result <- w
	}()
	event, _ := stream.ReadString('\n')
	data, _ := stream.ReadString('\n')
	blank, _ := stream.ReadString('\n')
	var read desktop.Read
	if event != "event: read\n" || blank != "\n" || json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &read) != nil || read.ID == "" || strings.Contains(data, "ignored") || read.Want != want {
		t.Fatalf("bad event %q %q", event, data)
	}
	return read.ID, result
}

func postDesktop(t *testing.T, s *Server, body []byte, code int) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/desktop/reply", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != code {
		t.Fatalf("reply: got %d %s, expected %d", w.Code, w.Body, code)
	}
}

func TestDesktopRoundTrip(t *testing.T) {
	s := desktopServer()
	server := httptest.NewServer(s.routes())
	t.Cleanup(server.Close)
	stream := connectDesktop(t, server)
	status := httptest.NewRecorder()
	s.desktop.status(status, nil)
	if strings.TrimSpace(status.Body.String()) != `{"connected":true}` {
		t.Fatal(status.Body)
	}
	// Two pending reads can complete out of order.
	text, a := readDesktop(t, context.Background(), s, stream, "text")
	screenshot, b := readDesktop(t, context.Background(), s, stream, "screenshot")
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	imageBody, _ := json.Marshal(desktop.Reply{ID: screenshot, Screenshot: buf.Bytes()})
	postDesktop(t, s, imageBody, 204)
	postDesktop(t, s, imageBody, 404)
	prefix := strings.Repeat("a", desktop.MaxText-1)
	textBody, _ := json.Marshal(desktop.Reply{ID: text, URL: "https://example.test/", Title: "tab", Text: prefix + "ñ"})
	postDesktop(t, s, textBody, 204)
	var img, doc desktop.Reply
	wb, wa := <-b, <-a
	if wb.Code != 200 || json.Unmarshal(wb.Body.Bytes(), &img) != nil || !bytes.Equal(img.Screenshot, buf.Bytes()) {
		t.Fatal("wrong screenshot")
	}
	if wa.Code != 200 || json.Unmarshal(wa.Body.Bytes(), &doc) != nil || doc.Title != "tab" || doc.URL != "https://example.test/" || doc.Text != prefix || doc.ID != "" {
		t.Fatal("wrong text or invalid UTF-8 truncation")
	}
}

func TestDesktopReplaceAndTimeout(t *testing.T) {
	s := desktopServer()
	server := httptest.NewServer(s.routes())
	t.Cleanup(server.Close)
	first := connectDesktop(t, server)
	id, old := readDesktop(t, context.Background(), s, first, "text")
	second := connectDesktop(t, server)
	if final, err := io.ReadAll(first); err != nil || !strings.Contains(string(final), "event: replaced") {
		t.Fatal("missing clean replacement", err)
	}
	if w := <-old; w.Code != 503 {
		t.Fatal(w.Code)
	}
	postDesktop(t, s, []byte(`{"id":"`+id+`"}`), 404)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	id, pending := readDesktop(t, ctx, s, second, "text")
	if w := <-pending; w.Code != 504 {
		t.Fatal(w.Code)
	}
	postDesktop(t, s, []byte(`{"id":"`+id+`"}`), 404)
}

func TestDesktopLimits(t *testing.T) {
	s := desktopServer()
	postDesktop(t, s, append([]byte("{}"), bytes.Repeat([]byte(" "), desktop.MaxBody-1)...), 400)
	postDesktop(t, s, []byte(`{"screenshot_b64":"not-base64"}`), 400)
	postDesktop(t, s, []byte(`{"screenshot_b64":"YWJj"}`), 400)
	body, _ := json.Marshal(desktop.Reply{Screenshot: make([]byte, desktop.MaxPNG+1)})
	postDesktop(t, s, body, 413)
}

func TestDesktopTerminal(t *testing.T) {
	s := desktopServer()
	server := httptest.NewServer(s.routes())
	t.Cleanup(server.Close)
	stream := connectDesktop(t, server)
	id, result := readDesktop(t, context.Background(), s, stream, "terminal")
	tail := strings.Repeat("a", desktop.MaxText-4) + "終"
	body, _ := json.Marshal(desktop.Reply{ID: id, Title: "Local", Text: "discardñ" + tail})
	postDesktop(t, s, body, 204)
	w := <-result
	var got desktop.Reply
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != "" || got.Title != "Local" || got.Text != tail {
		t.Fatal("wrong terminal or invalid UTF-8 tail")
	}

	// The stream remains connected while just one kind of sharing is ON.
	for _, tc := range []struct {
		want, message string
		status        int
	}{
		{"text", "tab sharing is OFF", 503},
		{"screenshot", "tab sharing is OFF", 503},
		{"terminal", "terminal sharing is OFF", 503},
		{"terminal", "no active terminal tab", 503},
		{"terminal", "private error", 502},
	} {
		id, result := readDesktop(t, context.Background(), s, stream, tc.want)
		body, _ := json.Marshal(desktop.Reply{ID: id, Error: tc.message, Text: "private"})
		postDesktop(t, s, body, 204)
		w := <-result
		if w.Code != tc.status || strings.Contains(w.Body.String(), "private") || (tc.status == 503 && strings.TrimSpace(w.Body.String()) != tc.message) {
			t.Fatalf("%s: %d %q", tc.want, w.Code, w.Body)
		}
	}
}

func TestDesktopDeviceDenied(t *testing.T) {
	f := serviceTest(t, http.NotFound)
	for _, scope := range []string{"tasks", "chat"} {
		_, key := f.issue(scope)
		for endpoint, method := range map[string]string{"events": "GET", "reply": "POST", "status": "GET"} {
			f.request(method, "/api/desktop/"+endpoint, "Bearer "+key, nil, 401)
		}
	}
	f.request("POST", "/desktop-tab/act", f.admin, nil, 404)
}

func TestDesktopAct(t *testing.T) {
	s := desktopServer()
	s.cfg.ScoutSockPath = filepath.Join(t.TempDir(), "s")
	srv, ln, err := s.startScoutUnixSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer srv.Close()
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.cfg.ScoutSockPath)
	}}}
	defer client.CloseIdleConnections()
	server := httptest.NewServer(s.routes())
	t.Cleanup(server.Close)
	stream := connectDesktop(t, server)
	type result struct {
		status int
		body   string
	}
	post := func(body string) <-chan result {
		done := make(chan result, 1)
		go func() {
			res, err := client.Post("http://unix/desktop-tab/act", "application/json", strings.NewReader(body))
			if err != nil {
				done <- result{0, err.Error()}
				return
			}
			defer res.Body.Close()
			data, _ := io.ReadAll(res.Body)
			done <- result{res.StatusCode, string(data)}
		}()
		return done
	}
	for _, bad := range []string{`{"want":"eval"}`, `{"want":"snapshot","js":"x"}`, `{"want":"click","ref":"e0"}`, `{"want":"goto","url":"file:///x"}`, `{"want":"reload"}{}`} {
		if got := <-post(bad); got.status != 400 {
			t.Fatal(bad, got)
		}
	}
	const payload = `{"id":"agent","want":"fill","ref":"e3","value":"hello"}`
	seen := map[string]bool{}
	dispatch := func() (string, <-chan result) {
		t.Helper()
		done := post(payload)
		event, _ := stream.ReadString('\n')
		data, _ := stream.ReadString('\n')
		blank, _ := stream.ReadString('\n')
		var req desktop.Request
		if event != "event: read\n" || blank != "\n" || json.Unmarshal([]byte(strings.TrimPrefix(data, "data: ")), &req) != nil ||
			len(req.ID) != 32 || !isHexString(req.ID) || seen[req.ID] || req.Want != "fill" || req.Ref != "e3" || req.Value != "hello" {
			t.Fatal(event, data)
		}
		seen[req.ID] = true
		return req.ID, done
	}
	for code, status := range map[string]int{"tab_off": 503, "control_off": 503, "terminal_off": 503, "no_terminal": 503, "stale_ref": 409,
		"password_refused": 403, "not_interactable": 422, "not_found": 422, "invalid_selector": 422, "timeout": 504} {
		id, done := dispatch()
		b, _ := json.Marshal(desktop.Reply{ID: id, ErrorCode: code, Error: "failed", Text: "private"})
		postDesktop(t, s, b, 204)
		got := <-done
		if got.status != status || !strings.Contains(got.body, code) || strings.Contains(got.body, "private") {
			t.Fatal(code, got)
		}
	}
	pending := map[string]<-chan result{}
	for i := 0; i < 8; i++ {
		id, done := dispatch()
		pending[id] = done
	}
	if got := <-post(payload); got.status != 429 {
		t.Fatal(got)
	}
	for id, done := range pending {
		postDesktop(t, s, []byte(`{"id":"`+id+`","text":"ok"}`), 204)
		got := <-done
		var reply desktop.Reply
		if got.status != 200 || json.Unmarshal([]byte(got.body), &reply) != nil || reply.ID != "" || reply.Text != "ok" {
			t.Fatal(got)
		}
	}
}
