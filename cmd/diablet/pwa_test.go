package main

import (
	"encoding/json"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// All PWA routes must work before the user unlocks the app.
func pwaRoutes(t *testing.T) (*http.ServeMux, string) {
	t.Helper()
	workspace := t.TempDir()
	s := newServer(Config{WorkspaceAbs: workspace})
	s.authEnabled = true
	return s.routes(), workspace
}

func TestPWAManifest(t *testing.T) {
	type icon struct{ Src, Sizes, Type, Purpose string }
	var manifest struct {
		Display string
		Icons   []icon
		Target  struct {
			Action, Method, Enctype string
			Params                  struct {
				Title, Text, URL string
				Files            []struct {
					Name   string
					Accept []string
				}
			}
		} `json:"share_target"`
	}
	mux, _ := pwaRoutes(t)
	body := testRequest(t, mux.ServeHTTP, http.MethodGet, "/manifest.json", nil, http.StatusOK)
	if err := json.Unmarshal([]byte(body), &manifest); err != nil {
		t.Fatal(err)
	}
	target := manifest.Target
	if manifest.Display != "standalone" || target.Action != "/share-target" || target.Method != "POST" || target.Enctype != "multipart/form-data" {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	params := target.Params
	if params.Title != "title" || params.Text != "text" || params.URL != "url" || len(params.Files) != 1 || params.Files[0].Name != "files" {
		t.Fatalf("unexpected share params: %+v", params)
	}
	for _, accept := range []string{"image/*", "text/*", "application/pdf", "application/json", "audio/*",
		".md", ".txt", ".csv", ".log", ".json", ".yaml", ".yml", ".pdf", ".png", ".jpg", ".jpeg", ".webp", ".gif"} {
		if !slices.Contains(params.Files[0].Accept, accept) {
			t.Errorf("missing share type %q", accept)
		}
	}
	for _, want := range []icon{
		{"/icon-192.png", "192x192", "image/png", "any"},
		{"/icon-512.png", "512x512", "image/png", "any"},
		{"/icon-512.png", "512x512", "image/png", "maskable"},
		{"/icon.svg", "any", "image/svg+xml", ""},
	} {
		if !slices.Contains(manifest.Icons, want) {
			t.Errorf("missing icon %+v", want)
		}
	}
	for _, i := range manifest.Icons {
		if len(strings.Fields(i.Purpose)) > 1 {
			t.Errorf("combined icon purposes: %+v", i)
		}
	}
}

func TestDesktopIconMatchesPWA(t *testing.T) {
	icon, err := os.ReadFile("../desktop/icon.png")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(icon, diabletIcon192) {
		t.Fatal("cmd/desktop/icon.png must match cmd/diablet/icons/icon-192.png")
	}
}

func TestPWAIcons(t *testing.T) {
	mux, _ := pwaRoutes(t)
	for _, size := range []int{192, 512} {
		path := fmt.Sprintf("/icon-%d.png", size)
		testRequest(t, mux.ServeHTTP, http.MethodPost, path, nil, http.StatusMethodNotAllowed)
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("Cache-Control") != "public, max-age=86400" {
				t.Fatalf("%s %s: HTTP %d %v", method, path, rec.Code, rec.Header())
			}
			if method == http.MethodHead {
				continue
			}
			cfg, err := png.DecodeConfig(rec.Body)
			if err != nil || cfg.Width != size || cfg.Height != size {
				t.Errorf("%s: %dx%d, err=%v", path, cfg.Width, cfg.Height, err)
			}
		}
	}
}

func TestPWAServiceWorker(t *testing.T) {
	mux, _ := pwaRoutes(t)
	body := testRequest(t, mux.ServeHTTP, http.MethodGet, "/sw.js", nil, http.StatusOK)
	for _, want := range []string{
		`req.method === "POST"`, `url.pathname === "/share-target"`, `event.respondWith`, `diablet-share-v1`, `Response.redirect`,
		`notificationclick`, `startsWith("/api/")`, `startsWith("/preview/")`, `text/event-stream`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("worker missing %q", want)
		}
	}
}

func TestPWAShareFallback(t *testing.T) {
	mux, workspace := pwaRoutes(t)
	testRequest(t, mux.ServeHTTP, http.MethodDelete, "/share-target", nil, http.StatusMethodNotAllowed)
	testRequest(t, mux.ServeHTTP, http.MethodPost, "/api/upload", nil, http.StatusUnauthorized)
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		body := strings.NewReader("--test\r\nContent-Disposition: form-data; name=\"files\"; filename=\"share.txt\"\r\n\r\nprivate content\r\n--test--\r\n")
		req := httptest.NewRequest(method, "/share-target", body)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if int64(body.Len()) != body.Size() || strings.Contains(rec.Body.String(), "private content") {
			t.Errorf("%s: fallback read or echoed the share", method)
		}
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: HTTP %d %v", method, rec.Code, rec.Header())
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "uploads")); !os.IsNotExist(err) {
		t.Fatalf("fallback must not create uploads: %v", err)
	}
}
