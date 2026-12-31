package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ---------- Silent Security (Master Key, 90d HMAC Cookie & PWA) ----------

const diabletIconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512">
  <defs>
    <radialGradient id="gBg" cx="50%" cy="22%" r="78%">
      <stop offset="0%" stop-color="#271c17"/>
      <stop offset="55%" stop-color="#141210"/>
      <stop offset="100%" stop-color="#0b0a09"/>
    </radialGradient>
    <linearGradient id="gEmber" x1="0%" y1="0%" x2="100%" y2="100%">
      <stop offset="0%" stop-color="#ff8c52"/>
      <stop offset="55%" stop-color="#e55a30"/>
      <stop offset="100%" stop-color="#c43d1d"/>
    </linearGradient>
    <linearGradient id="gRim" x1="0%" y1="0%" x2="0%" y2="100%">
      <stop offset="0%" stop-color="#f5e6d8" stop-opacity="0.22"/>
      <stop offset="100%" stop-color="#f5e6d8" stop-opacity="0.04"/>
    </linearGradient>
  </defs>
  <rect width="512" height="512" rx="116" fill="url(#gBg)"/>
  <rect x="14" y="14" width="484" height="484" rx="104" fill="none" stroke="url(#gRim)" stroke-width="5"/>
  <!-- Minimalist geometric horns -->
  <path d="M126 178 C118 128 148 92 186 92 C164 118 164 148 184 176 Z" fill="url(#gEmber)"/>
  <path d="M386 178 C394 128 364 92 326 92 C348 118 348 148 328 176 Z" fill="url(#gEmber)"/>
  <!-- Terminal chevron > in warm ivory -->
  <path d="M148 228 L244 294 L148 360" fill="none" stroke="#f2ebe1" stroke-width="38" stroke-linecap="round" stroke-linejoin="round"/>
  <!-- Cursor spark _ in ember (rect avoids degenerate 0-height objectBoundingBox gradient on horizontal line) -->
  <rect x="249" y="341" width="136" height="38" rx="19" fill="url(#gEmber)"/>
</svg>
`

//go:embed icons/icon-192.png
var diabletIcon192 []byte

//go:embed icons/icon-512.png
var diabletIcon512 []byte

const diabletManifestJSON = `{
  "name": "Diablet",
  "short_name": "Diablet",
  "description": "Mutant-software agent development environment",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#0c0e12",
  "theme_color": "#131720",
  "icons": [
    { "src": "/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "any" },
    { "src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "any" },
    { "src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "maskable" },
    { "src": "/icon.svg", "sizes": "any", "type": "image/svg+xml" }
  ],
  "share_target": {
    "action": "/share-target",
    "method": "POST",
    "enctype": "multipart/form-data",
    "params": {
      "title": "title",
      "text": "text",
      "url": "url",
      "files": [{
        "name": "files",
        "accept": [
          "image/*", "text/*", "application/pdf", "application/json", "audio/*",
          ".md", ".txt", ".csv", ".log", ".json", ".yaml", ".yml",
          ".pdf", ".png", ".jpg", ".jpeg", ".webp", ".gif"
        ]
      }]
    }
  }
}
`

const diabletServiceWorkerJS = `// Minimal Diablet Service Worker: enables PWA install without interfering with SSE, /api/*, or /preview/*
self.addEventListener("install", (event) => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener("notificationclick", event => {
  event.notification.close();
  const session = event.notification.data?.session;
  if (!session) return;
  event.waitUntil((async () => {
    const windows = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
    const app = windows.find(c => c.frameType === "top-level" && new URL(c.url).pathname === "/");
    if (!app) return self.clients.openWindow("/?session=" + encodeURIComponent(session));
    app.postMessage({ openSession: session });
    return app.focus();
  })());
});

async function storeShare(share) {
  const db = await new Promise((resolve, reject) => {
    const open = indexedDB.open("diablet-share-v1", 1);
    open.onupgradeneeded = () => open.result.createObjectStore("pending", { keyPath: "id" });
    open.onsuccess = () => resolve(open.result);
    open.onerror = () => reject(open.error);
  });
  try {
    await new Promise((resolve, reject) => {
      const tx = db.transaction("pending", "readwrite");
      tx.oncomplete = resolve;
      tx.onabort = () => reject(tx.error);
      const store = tx.objectStore("pending");
      store.openCursor().onsuccess = event => {
        const cursor = event.target.result;
        if (!cursor) {
          store.add(share);
          return;
        }
        if (cursor.value.createdAt < share.createdAt - 600000) cursor.delete();
        cursor.continue();
      };
    });
  } finally {
    db.close();
  }
}

async function receiveShare(event) {
  try {
    // A cross-site form can navigate to our URL. Reject foreign and opaque
    // origins before turning a navigation into a future authenticated upload.
    const origin = event.request.headers.get("origin");
    if ((origin !== null || event.request.mode === "navigate") && origin !== self.location.origin) {
      return Response.redirect("/", 303);
    }
    const formData = await event.request.formData();
    // Bound UTF-8 bytes without cutting a code point in half.
    const encoder = new TextEncoder();
    const buffer = new Uint8Array(64 * 1024);
    function field(name) {
      const value = formData.get(name);
      if (typeof value !== "string") return "";
      const trimmed = value.trim();
      const { read } = encoder.encodeInto(trimmed, buffer);
      return trimmed.slice(0, read).trimEnd();
    }
    const files = [];
    let remaining = 50 * 1024 * 1024;
    for (const blob of formData.getAll("files")) {
      if (!(blob instanceof Blob) || !blob.size || blob.size > remaining) continue;
      files.push({ name: blob.name || "shared-file", type: blob.type, blob });
      remaining -= blob.size;
      if (files.length === 10) break;
    }
    const id = crypto.randomUUID?.() || Array.from(crypto.getRandomValues(new Uint8Array(16)),
      b => b.toString(16).padStart(2, "0")).join("");
    await storeShare({
      id, title: field("title"), text: field("text"), url: field("url"), files, createdAt: Date.now()
    });
    return Response.redirect("/?share=" + encodeURIComponent(id), 303);
  } catch (_) {
    return Response.redirect("/", 303);
  }
}

self.addEventListener("fetch", (event) => {
  const req = event.request;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;
  if (url.pathname.startsWith("/api/") || url.pathname.startsWith("/preview/")) return;
  const accept = req.headers.get("accept") || "";
  if (accept.includes("text/event-stream")) return;
  if (req.method === "POST" && url.pathname === "/share-target") {
    event.respondWith(receiveShare(event));
  }
  // Everything else passes through to the network without caching.
});
`

func (s *Server) initAuth() error {
	raw, err := os.ReadFile(s.cfg.AuthTokenFileAbs)
	if err == nil {
		tok := strings.TrimSpace(string(raw))
		if tok != "" {
			s.authEnabled = true
			s.authToken = []byte(tok)
			_ = os.Chmod(s.cfg.AuthTokenFileAbs, 0o600)
			return s.loadDevices()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading AUTH_TOKEN_FILE %s: %w", s.cfg.AuthTokenFileAbs, err)
	}

	if s.cfg.DevNoAuth {
		s.authEnabled = false
		s.authToken = nil
		log.Printf("WARNING: DIABLET_DEV_NO_AUTH=1 is active; authentication disabled (local development only)")
		return nil
	}

	// Generate random 32-byte hex master key (0600) if missing.
	dir := filepath.Dir(s.cfg.AuthTokenFileAbs)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating directory %s for auth.token: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)
	tok := randomHex(32)
	if err := os.WriteFile(s.cfg.AuthTokenFileAbs, []byte(tok+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", s.cfg.AuthTokenFileAbs, err)
	}
	_ = os.Chmod(s.cfg.AuthTokenFileAbs, 0o600)
	s.authEnabled = true
	s.authToken = []byte(tok)
	log.Printf("Master key auto-generated at %s (0600)", s.cfg.AuthTokenFileAbs)
	return nil
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if idx := strings.IndexByte(xfp, ','); idx >= 0 {
		xfp = strings.TrimSpace(xfp[:idx])
	}
	return strings.EqualFold(xfp, "https")
}

func computeSessionHMAC(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) issueSessionCookie(w http.ResponseWriter, r *http.Request) {
	exp := time.Now().Add(time.Duration(sessionCookieMaxAge) * time.Second).Unix()
	payload := fmt.Sprintf("%d.%s", exp, randomHex(16))
	setSessionCookie(w, r, payload+"."+computeSessionHMAC(s.authToken, payload))
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   sessionCookieMaxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPSRequest(r),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPSRequest(r),
	})
}

func (s *Server) isRequestAuthenticated(r *http.Request) bool {
	if !s.authEnabled {
		return true
	}
	// A device key never inherits operator cookie privileges.
	if deviceBearer(r) != "" {
		return false
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return false
	}
	expected := computeSessionHMAC(s.authToken, parts[0]+"."+parts[1])
	return subtle.ConstantTimeCompare([]byte(parts[2]), []byte(expected)) == 1
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isRequestAuthenticated(r) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			} else {
				http.Error(w, "authentication required", http.StatusUnauthorized)
			}
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": s.isRequestAuthenticated(r),
		"auth_enabled":  s.authEnabled,
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if !s.authEnabled {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": true,
			"auth_enabled":  false,
		})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		time.Sleep(authFailDelay)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	candidate := []byte(strings.TrimSpace(req.Token))
	if d := s.tokenDevice(string(candidate)); d != nil && d.Scope == "chat" {
		s.issueDeviceCookie(w, r, d)
		writeJSON(w, 200, map[string]any{"authenticated": true, "auth_enabled": true, "scope": d.Scope})
		return
	}
	if len(candidate) == 0 || subtle.ConstantTimeCompare(candidate, s.authToken) != 1 {
		time.Sleep(authFailDelay)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid master key"})
		return
	}
	s.issueSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"auth_enabled":  true,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": !s.authEnabled,
		"auth_enabled":  s.authEnabled,
	})
}

func (s *Server) handleIconSVG(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = io.WriteString(w, diabletIconSVG)
}

func handleIconPNG(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	}
}

// Without an active service worker, discard the share without reading its body.
func (s *Server) handleShareTarget(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
		http.Redirect(w, r, "/", http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleManifestJSON(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, diabletManifestJSON)
}

func (s *Server) handleServiceWorkerJS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Service-Worker-Allowed", "/")
	_, _ = io.WriteString(w, diabletServiceWorkerJS)
}
