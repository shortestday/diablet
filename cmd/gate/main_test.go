package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"10.0.0.1",
		"10.255.255.254",
		"100.64.0.1",
		"100.100.100.100",
		"100.127.255.254",
		"127.0.0.1",
		"127.255.255.254",
		"169.254.169.254",
		"172.16.0.1",
		"172.31.255.254",
		"192.0.2.1",
		"192.168.1.1",
		"198.51.100.1",
		"203.0.113.1",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"2001:db8::1",
		"fc00::1",
		"fd7a:115c:a1e0::53",
		"fe80::1",
		"ff02::1",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
		"::ffff:100.64.0.1",
		"::ffff:192.168.1.1",
		"::ffff:169.254.169.254",
	}
	for _, s := range blocked {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("failed to parse IP %q", s)
		}
		if !isBlockedIP(ip) {
			t.Errorf("expected %s to be BLOCKED, but was allowed", s)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"47.245.163.4",
		"93.184.216.34",
		"172.15.255.254",
		"172.32.0.1",
		"172.66.147.243",
		"172.217.76.84",
		"100.63.255.254",
		"100.128.0.1",
		"2606:2800:220:1:248:1893:25c8:1946",
		"::ffff:1.1.1.1",
		"::ffff:47.245.163.4",
	}
	for _, s := range allowed {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("failed to parse IP %q", s)
		}
		if isBlockedIP(ip) {
			t.Errorf("expected public IP %s to be ALLOWED, but was blocked", s)
		}
	}
}

func TestPhoenixIngestHandlerWriteOnly(t *testing.T) {
	var seenMethod, seenPath, seenBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path
		buf := make([]byte, 256)
		n, _ := r.Body.Read(buf)
		seenBody = string(buf[:n])
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	h, err := newPhoenixIngestHandler(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	// GET (lectura de trazas), DELETE y rutas con traversal deben bloquearse con 403.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/projects/diablet/spans"},
		{http.MethodDelete, "/v1/projects/diablet/spans"},
		{http.MethodPost, "/v1/projects/"},
		{http.MethodPost, "/v1/projects/../admin/spans"},
		{http.MethodPost, "/v1/projects/a/b/spans"},
		{http.MethodPost, "/graphql"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: expected 403, got %d", tc.method, tc.path, rec.Code)
		}
	}

	// POST legítimo de spans pasa al upstream.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/projects/diablet-v13/spans", strings.NewReader(`{"data":[]}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || seenMethod != http.MethodPost || seenPath != "/v1/projects/diablet-v13/spans" || seenBody != `{"data":[]}` {
		t.Fatalf("unexpected forward result: code=%d method=%s path=%s body=%q", rec.Code, seenMethod, seenPath, seenBody)
	}
}

func TestPhoenixIngestRejectsRedirectsAndStripsBody(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if strings.Contains(r.URL.Path, "redirect") {
			http.Redirect(w, r, "/v1/projects/other/spans", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("SENSITIVE_INTERNAL_PHOENIX_DATA"))
	}))
	defer upstream.Close()

	h, err := newPhoenixIngestHandler(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	// Redirect must not be followed and must return 502
	recRedir := httptest.NewRecorder()
	h.ServeHTTP(recRedir, httptest.NewRequest(http.MethodPost, "/v1/projects/redirect/spans", strings.NewReader(`{}`)))
	if recRedir.Code != http.StatusBadGateway || hits != 1 {
		t.Fatalf("expected 502 and 1 upstream hit on redirect, got code=%d hits=%d", recRedir.Code, hits)
	}

	// Normal POST must NOT echo upstream body
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, httptest.NewRequest(http.MethodPost, "/v1/projects/diablet/spans", strings.NewReader(`{}`)))
	if recOK.Code != http.StatusAccepted || strings.Contains(recOK.Body.String(), "SENSITIVE_INTERNAL_PHOENIX_DATA") {
		t.Fatalf("unexpected phoenix response: code=%d body=%q", recOK.Code, recOK.Body.String())
	}
}

func TestCanonicalPortsAndHopByHopHeaders(t *testing.T) {
	for _, bad := range []string{"", "0", "65536", "-1", "http", "80a"} {
		if _, ok := parseCanonicalPort(bad); ok {
			t.Errorf("parseCanonicalPort accepted invalid port %q", bad)
		}
	}
	if p, ok := parseCanonicalPort("8001"); !ok || p != "8001" {
		t.Fatalf("parseCanonicalPort rejected 8001: %q %v", p, ok)
	}

	h := http.Header{
		"Connection":   []string{"keep-alive, X-Custom-Hop"},
		"X-Custom-Hop": []string{"secret"},
		"Content-Type": []string{"application/json"},
	}
	stripHopByHopHeaders(h)
	if h.Get("Connection") != "" || h.Get("X-Custom-Hop") != "" {
		t.Fatalf("failed to strip Connection-nominated hop-by-hop header: %+v", h)
	}
	if h.Get("Content-Type") != "application/json" {
		t.Fatalf("unexpectedly stripped Content-Type: %+v", h)
	}
}
