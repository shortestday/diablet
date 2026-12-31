package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func sttUpload(t *testing.T, field, filename string, content []byte, language string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	if language != "" {
		if err := w.WriteField("language", language); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}

func sttPost(t *testing.T, f *deviceTest, path, auth string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", path, body)
	r.Header.Set("Content-Type", contentType)
	if strings.HasPrefix(auth, "Bearer ") {
		r.Header.Set("Authorization", auth)
	} else if auth != "" {
		r.Header.Set("Cookie", auth)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, r)
	return rec
}

func readSTT(t *testing.T, rec *httptest.ResponseRecorder) PublicSTTConfig {
	t.Helper()
	var got struct{ STT PublicSTTConfig }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("respuesta STT inválida: %v %s", err, rec.Body.String())
	}
	return got.STT
}

func TestSTTConfigOriginPinningAndPersistence(t *testing.T) {
	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })

	// 1) Guardar configuración con clave.
	rec := f.request("POST", "/api/models/stt", f.admin, map[string]string{
		"base_url": "https://api.openai.com/v1", "api_key": "sk-stt-secret", "model": "whisper-1", "language": "es",
	}, 200)
	got := readSTT(t, rec)
	if !got.Configured || got.Model != "whisper-1" || got.Language != "es" || !got.HasAPIKey || got.BaseURL != "https://api.openai.com/v1" {
		t.Fatalf("configuración pública incorrecta: %+v", got)
	}
	if strings.Contains(rec.Body.String(), "sk-stt-secret") {
		t.Fatal("la respuesta filtró api_key")
	}

	// 2) Persistencia en models.json (0600) y recarga.
	raw, err := os.ReadFile(f.s.cfg.ModelsFileAbs)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(f.s.cfg.ModelsFileAbs); info.Mode().Perm() != 0o600 {
		t.Fatalf("MODELS_FILE debe ser 0600, es %v", info.Mode().Perm())
	}
	var inv ModelsInventory
	if err := json.Unmarshal(raw, &inv); err != nil || inv.STT == nil || inv.STT.APIKey != "sk-stt-secret" || inv.STT.Model != "whisper-1" {
		t.Fatalf("STT no persistido en models.json: %v %s", err, raw)
	}
	reloaded := &Server{cfg: f.s.cfg, httpClient: f.s.httpClient}
	if err := reloaded.initModels(); err != nil || reloaded.inventory.STT == nil || reloaded.inventory.STT.APIKey != "sk-stt-secret" {
		t.Fatalf("STT no recargado desde models.json: %+v", reloaded.inventory.STT)
	}

	// 3) GET /api/models expone stt público, nunca api_key.
	list := f.request("GET", "/api/models", f.admin, nil, 200).Body.String()
	if strings.Contains(list, "sk-stt-secret") || !strings.Contains(list, `"has_api_key":true`) || !strings.Contains(list, `"stt":{`) {
		t.Fatalf("GET /api/models debe incluir stt público sin clave: %s", list)
	}

	// 4) Cambio de origen sin nueva clave ni clear → 400.
	f.request("POST", "/api/models/stt", f.admin, map[string]string{
		"base_url": "https://evil.example.com/v1", "model": "whisper-1",
	}, 400)
	// 4b) Mismo origen con path distinto sí se permite y conserva la clave.
	got = readSTT(t, f.request("POST", "/api/models/stt", f.admin, map[string]string{
		"base_url": "https://api.openai.com/v2", "model": "whisper-1",
	}, 200))
	if !got.HasAPIKey || got.BaseURL != "https://api.openai.com/v2" {
		t.Fatalf("mismo origen debe conservar la clave: %+v", got)
	}

	// 5) Cambio de origen con clave nueva → 200 y reemplaza la clave.
	got = readSTT(t, f.request("POST", "/api/models/stt", f.admin, map[string]string{
		"base_url": "https://evil.example.com/v1", "api_key": "sk-new", "model": "whisper-1",
	}, 200))
	if !got.HasAPIKey {
		t.Fatalf("nueva clave en origen nuevo debe guardarse: %+v", got)
	}
	f.s.modelsMu.RLock()
	if f.s.inventory.STT.APIKey != "sk-new" || f.s.inventory.STT.BaseURL != "https://evil.example.com/v1" {
		t.Fatalf("clave/base_url no actualizadas: %+v", f.s.inventory.STT)
	}
	f.s.modelsMu.RUnlock()

	// 6) clear_api_key borra el secreto.
	got = readSTT(t, f.request("POST", "/api/models/stt", f.admin, map[string]any{
		"base_url": "https://evil.example.com/v1", "model": "whisper-1", "clear_api_key": true,
	}, 200))
	if got.HasAPIKey {
		t.Fatalf("clear_api_key debe vaciar la clave: %+v", got)
	}
	raw, _ = os.ReadFile(f.s.cfg.ModelsFileAbs)
	if strings.Contains(string(raw), "sk-new") || strings.Contains(string(raw), "sk-stt-secret") {
		t.Fatal("models.json aún contiene claves borradas")
	}

	// 7) Validaciones: base_url inválida, modelo vacío, lenguaje inválido, JSON desconocido.
	for _, body := range []map[string]string{
		{"base_url": "ftp://x.example.com", "model": "m"},
		{"base_url": "https://user:pw@x.example.com", "model": "m"},
		{"base_url": "https://x.example.com?v=1", "model": "m"},
		{"base_url": "https://x.example.com", "model": ""},
		{"base_url": "https://x.example.com", "model": "m", "language": "es|injected"},
		{"base_url": "https://x.example.com", "model": "m", "language": "abcdefghijklmnopq"},
	} {
		f.request("POST", "/api/models/stt", f.admin, body, 400)
	}
	rec = httptest.NewRecorder()
	badReq := httptest.NewRequest("POST", "/api/models/stt", strings.NewReader(`{"base_url":"https://x.example.com","model":"m","bogus":1}`))
	badReq.Header.Set("Cookie", f.admin)
	f.mux.ServeHTTP(rec, badReq)
	if rec.Code != 400 {
		t.Fatalf("campo desconocido debe dar 400, dio %d", rec.Code)
	}
	// Dos objetos JSON (o basura tras el primero) se rechazan; un cuerpo demasiado grande también.
	for _, raw := range []string{
		`{"base_url":"https://x.example.com","model":"m"}{"base_url":"https://evil.example.com","model":"m"}`,
		`{"base_url":"https://x.example.com","model":"m"} trailing-garbage`,
		`{"base_url":"https://x.example.com","model":"m","api_key":"` + strings.Repeat("k", 70<<10) + `"}`,
	} {
		rec = httptest.NewRecorder()
		badReq := httptest.NewRequest("POST", "/api/models/stt", strings.NewReader(raw))
		badReq.Header.Set("Cookie", f.admin)
		f.mux.ServeHTTP(rec, badReq)
		if rec.Code != 400 {
			t.Fatalf("JSON con contenido adicional/oversized debe dar 400, dio %d (%.60s…)", rec.Code, raw)
		}
	}
	f.request("GET", "/api/models/stt", f.admin, nil, 405)

	// 8) Vacío (base_url+model) deshabilita STT.
	got = readSTT(t, f.request("POST", "/api/models/stt", f.admin, map[string]string{"base_url": "", "model": ""}, 200))
	if got.Configured || got.HasAPIKey || got.Model != "" {
		t.Fatalf("STT debió deshabilitarse: %+v", got)
	}
	f.s.modelsMu.RLock()
	nilSTT := f.s.inventory.STT == nil
	f.s.modelsMu.RUnlock()
	if !nilSTT {
		t.Fatal("inventory.STT debe ser nil al deshabilitar")
	}
	raw, _ = os.ReadFile(f.s.cfg.ModelsFileAbs)
	if strings.Contains(string(raw), `"stt"`) {
		t.Fatalf("models.json no debe conservar stt deshabilitado: %s", raw)
	}

	// 8b) base_url guardado malformado con clave guardada: sin panic, y la clave nunca se reutiliza.
	//     (Se simula un models.json corrupto; el handler debe tratarlo como "origen distinto".)
	f.request("POST", "/api/models/stt", f.admin, map[string]string{"base_url": "https://api.openai.com/v1", "api_key": "sk-malformed", "model": "whisper-1"}, 200)
	f.s.modelsMu.Lock()
	f.s.inventory.STT.BaseURL = "::not a url::%"
	f.s.modelsMu.Unlock()
	f.request("POST", "/api/models/stt", f.admin, map[string]string{"base_url": "https://api.openai.com/v1", "model": "whisper-1"}, 400)
	got = readSTT(t, f.request("POST", "/api/models/stt", f.admin, map[string]string{"base_url": "https://api.openai.com/v1", "api_key": "sk-fresh", "model": "whisper-1"}, 200))
	if !got.HasAPIKey {
		t.Fatalf("una clave nueva debe aceptarse tras un base_url malformado: %+v", got)
	}
	f.s.modelsMu.RLock()
	fresh := f.s.inventory.STT.APIKey == "sk-fresh"
	f.s.modelsMu.RUnlock()
	if !fresh {
		t.Fatal("la clave nueva no se guardó tras un base_url malformado")
	}
	f.request("POST", "/api/models/stt", f.admin, map[string]any{"base_url": "https://api.openai.com/v1", "model": "whisper-1", "api_key": "sk-malformed-2"}, 200)
	f.s.modelsMu.Lock()
	f.s.inventory.STT.BaseURL = "http://[::1]:namedport"
	f.s.modelsMu.Unlock()
	got = readSTT(t, f.request("POST", "/api/models/stt", f.admin, map[string]any{"base_url": "https://api.openai.com/v1", "model": "whisper-1", "clear_api_key": true}, 200))
	if got.HasAPIKey {
		t.Fatalf("clear_api_key debe vaciar la clave incluso con base_url malformado: %+v", got)
	}
	f.s.modelsMu.Lock()
	f.s.inventory.STT = nil
	f.s.modelsMu.Unlock()
	// Dejar STT deshabilitado para el resto de comprobaciones.
	f.request("POST", "/api/models/stt", f.admin, map[string]string{"base_url": "", "model": ""}, 200)

	// 9) Sin autenticación → 401. Claves de dispositivo (cualquier scope) → 401.
	f.request("POST", "/api/models/stt", "", map[string]string{"base_url": "https://x.example.com", "model": "m"}, 401)
	f.request("POST", "/api/audio/transcriptions", "", nil, 401)
	for _, scope := range []string{"chat", "tasks"} {
		_, key := f.issue(scope)
		f.request("POST", "/api/models/stt", "Bearer "+key, map[string]string{"base_url": "https://x.example.com", "model": "m"}, 401)
		f.request("POST", "/api/audio/transcriptions", "Bearer "+key, nil, 401)
		f.request("GET", "/api/models/stt", "Bearer "+key, nil, 401)
	}
	_, chatKey := f.issue("chat")
	cookie := f.login(chatKey)
	f.request("POST", "/api/models/stt", cookie, map[string]string{"base_url": "https://x.example.com", "model": "m"}, 401)
	f.request("POST", "/api/audio/transcriptions", cookie, nil, 401)
}

func TestAudioTranscriptionsProxy(t *testing.T) {
	var gotAuth, gotModel, gotLang, gotFmt, gotFilename, gotFileMIME string
	var gotBytes []byte
	var upstreamStatus = http.StatusOK
	var upstreamBody = `{"text":"  hola mundo  "}`
	var upstreamCT = "application/json"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("path inesperado: %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Errorf("multipart inválido: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		gotModel = r.FormValue("model")
		gotLang = r.FormValue("language")
		gotFmt = r.FormValue("response_format")
		file, hdr, err := r.FormFile("file")
		if err != nil {
			t.Errorf("falta file: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		defer file.Close()
		gotFilename = hdr.Filename
		gotFileMIME = hdr.Header.Get("Content-Type")
		gotBytes, _ = io.ReadAll(file)
		w.Header().Set("Content-Type", upstreamCT)
		w.WriteHeader(upstreamStatus)
		fmt.Fprint(w, upstreamBody)
	}))
	defer upstream.Close()

	f := serviceTest(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "{}") })
	audio := bytes.Repeat([]byte("RIFF....webmdata"), 64)

	// Sin configurar → 400.
	body, ct := sttUpload(t, "file", "rec.webm", audio, "")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 400 || !strings.Contains(rec.Body.String(), "not configured") {
		t.Fatalf("sin configurar debe dar 400: %d %s", rec.Code, rec.Body.String())
	}

	// Configurar STT contra el mock.
	f.request("POST", "/api/models/stt", f.admin, map[string]string{
		"base_url": upstream.URL + "/v1", "api_key": "sk-stt", "model": "whisper-1", "language": "es",
	}, 200)

	// JSON upstream: campos multipart, Bearer, filename sanitizado.
	body, ct = sttUpload(t, "file", "../../etc/passwd.wav", audio, "")
	rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"text":"hola mundo"}` {
		t.Fatalf("esperaba 200 {text:hola mundo}, dio %d %s", rec.Code, rec.Body.String())
	}
	if gotAuth != "Bearer sk-stt" || gotModel != "whisper-1" || gotLang != "es" || gotFmt != "json" {
		t.Fatalf("campos multipart incorrectos: auth=%q model=%q lang=%q fmt=%q", gotAuth, gotModel, gotLang, gotFmt)
	}
	if gotFilename != "passwd.wav" || !bytes.Equal(gotBytes, audio) {
		t.Fatalf("filename/bytes incorrectos: %q %d", gotFilename, len(gotBytes))
	}
	if gotFileMIME != "audio/wav" && gotFileMIME != "application/octet-stream" {
		t.Fatalf("content-type del archivo inesperado: %q", gotFileMIME)
	}

	// Extensión no permitida → fallback recording.webm.
	body, ct = sttUpload(t, "file", "clip.exe", audio, "")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 200 || gotFilename != sttDefaultName {
		t.Fatalf("filename inseguro debe caer a %s: %d %q", sttDefaultName, rec.Code, gotFilename)
	}

	// language del form override al guardado; inválido → 400.
	body, ct = sttUpload(t, "file", "rec.webm", audio, "en")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 200 || gotLang != "en" {
		t.Fatalf("language override: %d %q", rec.Code, gotLang)
	}
	body, ct = sttUpload(t, "file", "rec.webm", audio, "es;rm -rf")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 400 {
		t.Fatalf("language inválido debe dar 400: %d", rec.Code)
	}

	// text/plain upstream también se acepta.
	upstreamCT, upstreamBody = "text/plain; charset=utf-8", "  texto plano \n"
	body, ct = sttUpload(t, "file", "rec.webm", audio, "")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"text":"texto plano"}` {
		t.Fatalf("text/plain: %d %s", rec.Code, rec.Body.String())
	}
	upstreamCT, upstreamBody = "application/json", `{"text":"ok"}`

	// Archivo vacío → 400; sin campo file → 400.
	body, ct = sttUpload(t, "file", "rec.webm", nil, "")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 400 {
		t.Fatalf("audio vacío debe dar 400: %d", rec.Code)
	}
	var raw bytes.Buffer
	w := multipart.NewWriter(&raw)
	_ = w.WriteField("model", "x")
	_ = w.Close()
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, &raw, w.FormDataContentType()); rec.Code != 400 {
		t.Fatalf("sin file debe dar 400: %d", rec.Code)
	}
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, bytes.NewReader([]byte("garbage")), "application/json"); rec.Code != 400 {
		t.Fatalf("no-multipart debe dar 400: %d", rec.Code)
	}
	f.request("GET", "/api/audio/transcriptions", f.admin, nil, 405)

	// Errores upstream: 400/401/403/413/429 se propagan, 500 → 502; sin secretos en el cuerpo.
	for _, tc := range []struct {
		status, want int
		body         string
	}{
		{400, 400, `{"error":{"message":"bad audio sk-stt-secret"}}`},
		{401, 401, `{"error":"invalid key sk-stt-secret"}`},
		{403, 403, `forbidden`},
		{413, 413, `too large`},
		{429, 429, `rate limited`},
		{500, 502, `upstream exploded ` + strings.Repeat("x", 600)},
	} {
		upstreamStatus, upstreamBody = tc.status, tc.body
		body, ct = sttUpload(t, "file", "rec.webm", audio, "")
		rec = sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct)
		if rec.Code != tc.want {
			t.Fatalf("upstream %d: esperaba %d, dio %d %s", tc.status, tc.want, rec.Code, rec.Body.String())
		}
		var e map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if e["error"] == "" || !strings.Contains(e["error"], fmt.Sprint(tc.status)) || len(e["error"]) > 260 {
			t.Fatalf("mensaje de error debe ser conciso e incluir el código: %q", e["error"])
		}
		// El reflejo del proveedor podría contener la clave; el proxy no debe añadir la suya.
		if strings.Contains(e["error"], "Bearer ") {
			t.Fatalf("error filtró cabecera Authorization: %q", e["error"])
		}
	}
	upstreamStatus, upstreamBody = http.StatusOK, `{"text":"ok"}`

	// El upstream puede devolver la clave real dentro del error: debe llegar redactada, nunca en crudo.
	// (La clave configurada en este punto del test es "sk-stt"; "sk-stt-secret" es un señuelo que debe sobrevivir.)
	for _, tc := range []struct {
		status int
		body   string
	}{
		{400, `{"error":{"message":"Incorrect API key provided: sk-stt. See https://example.com"}}`},
		{401, `Authorization: Bearer sk-stt rejected`},
		{500, `upstream echoed sk-stt and sk-stt twice`},
	} {
		upstreamStatus, upstreamBody = tc.status, tc.body
		body, ct = sttUpload(t, "file", "rec.webm", audio, "")
		rec = sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct)
		msg := rec.Body.String()
		if strings.Contains(msg, "sk-stt") || !strings.Contains(msg, "[redacted]") {
			t.Fatalf("upstream %d: la clave real debe redactarse: %s", tc.status, msg)
		}
		if !strings.Contains(msg, "sk-stt-secret") && strings.Contains(tc.body, "sk-stt-secret") {
			t.Fatalf("upstream %d: texto ajeno a la clave no debe alterarse: %s", tc.status, msg)
		}
	}

	// Cuerpo de error multibyte muy largo: el recorte por runes debe dejar UTF-8 válido y acotado.
	upstreamStatus, upstreamBody = 400, strings.Repeat("áññüş-MULTIBYTE-", 60)
	body, ct = sttUpload(t, "file", "rec.webm", audio, "")
	rec = sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct)
	var e2 map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &e2); err != nil || e2["error"] == "" {
		t.Fatalf("error multibyte: JSON inválido %v %s", err, rec.Body.String())
	}
	if !utf8.ValidString(e2["error"]) || !utf8.Valid(rec.Body.Bytes()) {
		t.Fatalf("el mensaje recortado cortó un carácter multibyte: %q", e2["error"])
	}
	if n := utf8.RuneCountInString(e2["error"]); n > sttSnippetMaxRunes+60 {
		t.Fatalf("snippet demasiado largo: %d runes: %q", n, e2["error"])
	}
	if !strings.HasPrefix(strings.SplitN(strings.TrimPrefix(e2["error"], "speech-to-text provider returned HTTP 400: "), "…", 2)[0], "áññüş") {
		t.Fatalf("contenido multibyte inesperado: %q", e2["error"])
	}

	upstreamStatus, upstreamBody = http.StatusOK, `{"text":"ok"}`

	// Redirección fuera del origen del proveedor → rechazada (checkProviderRedirect) → 502.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("el proxy no debe seguir redirecciones cross-origin hacia %s", r.URL.Path)
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/stolen", http.StatusFound)
	}))
	defer redirector.Close()
	f.request("POST", "/api/models/stt", f.admin, map[string]string{
		"base_url": redirector.URL, "api_key": "sk-redir", "model": "whisper-1",
	}, 200)
	body, ct = sttUpload(t, "file", "rec.webm", audio, "")
	rec = sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct)
	if rec.Code != 502 || strings.Contains(rec.Body.String(), "sk-redir") {
		t.Fatalf("redirección cross-origin debe dar 502 sin secretos: %d %s", rec.Code, rec.Body.String())
	}

	// Sin api_key configurada no se envía Authorization.
	f.request("POST", "/api/models/stt", f.admin, map[string]any{"base_url": upstream.URL + "/v1", "model": "whisper-1", "clear_api_key": true}, 200)
	body, ct = sttUpload(t, "file", "rec.webm", audio, "")
	if rec := sttPost(t, f, "/api/audio/transcriptions", f.admin, body, ct); rec.Code != 200 || gotAuth != "" {
		t.Fatalf("sin clave no debe enviar Authorization: %d %q", rec.Code, gotAuth)
	}

	// Device keys → 401.
	_, key := f.issue("tasks")
	body, ct = sttUpload(t, "file", "rec.webm", audio, "")
	if rec := sttPost(t, f, "/api/audio/transcriptions", "Bearer "+key, body, ct); rec.Code != 401 {
		t.Fatalf("device key debe dar 401: %d", rec.Code)
	}
}

// sttUpload garantiza un multipart bien formado (probe del helper del test).
func TestSTTUploadHelperWellFormed(t *testing.T) {
	body, ct := sttUpload(t, "file", "rec.webm", []byte("abc"), "es")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("content-type inválido: %v %q", err, ct)
	}
	r := httptest.NewRequest("POST", "/", body)
	r.Header.Set("Content-Type", ct)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	if r.FormValue("language") != "es" {
		t.Fatal("language ausente en helper")
	}
	_, hdr, err := r.FormFile("file")
	if err != nil || hdr.Filename != "rec.webm" {
		t.Fatalf("file inválido: %v %+v", err, hdr)
	}
	_ = params
}

func TestSTTUploadNameSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"rec.webm": "rec.webm", "a/b/c.ogg": "c.ogg", "..\\x.mp3": "x.mp3", ".m4a": "recording.webm",
		"clip.exe": "recording.webm", "clip": "recording.webm", "": "recording.webm", "..": "recording.webm",
		"sound.FLAC": "sound.FLAC", "x\x00y.wav": "xy.wav",
	} {
		if got := sttUploadName(in); got != want {
			t.Errorf("sttUploadName(%q) = %q, esperaba %q", in, got, want)
		}
	}
}
