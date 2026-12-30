package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---------- BYO Speech-to-Text (OpenAI-compatible /audio/transcriptions) ----------
//
// STT es una primitiva de entrada humana (teclado → micrófono). Nunca forma parte
// de las herramientas del agente ni de los prompts. La clave vive solo en
// MODELS_FILE (0600), nunca se devuelve por HTTP y nunca llega a bash.

const (
	sttConfigBodyLimit   = 1 << 16
	sttMaxUploadBytes    = 25 << 20 // tope del cuerpo entrante
	sttMaxFileBytes      = 24 << 20 // tope del archivo de audio
	sttMultipartMem      = 4 << 20
	sttMaxResponseBytes  = 2 << 20
	sttUpstreamTimeout   = 90 * time.Second
	sttLanguageMaxLength = 16
	sttSnippetMaxRunes   = 200
)

var (
	sttLanguageRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	sttAudioExts   = []string{".webm", ".ogg", ".opus", ".mp4", ".m4a", ".wav", ".mp3", ".flac"}
	sttDefaultName = "recording.webm"
)

type sttSaveRequest struct {
	BaseURL     string `json:"base_url,omitempty"`
	APIKey      string `json:"api_key,omitempty"`
	ClearAPIKey bool   `json:"clear_api_key,omitempty"`
	Model       string `json:"model,omitempty"`
	Language    string `json:"language,omitempty"`
}

func validSTTLanguage(lang string) bool {
	return lang == "" || (len(lang) <= sttLanguageMaxLength && sttLanguageRe.MatchString(lang))
}

// parseSTTBaseURL aplica las mismas reglas que handleModels: http(s), host no vacío,
// sin credenciales, query ni fragmento.
func parseSTTBaseURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	return u, true
}

func (s *Server) handleModelsSTT(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var req sttSaveRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, sttConfigBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	// Un solo objeto JSON: contenido adicional (segundo objeto, basura) se rechaza.
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: unexpected trailing content"})
		return
	}
	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.APIKey = strings.TrimSpace(req.APIKey)
	req.Model = strings.TrimSpace(req.Model)
	req.Language = strings.TrimSpace(req.Language)

	// Deshabilitar STT: base_url y model vacíos.
	if req.BaseURL == "" && req.Model == "" {
		s.modelsMu.Lock()
		s.inventory.STT = nil
		err := s.saveModelsLocked()
		pub := toPublicSTT(s.inventory.STT)
		s.modelsMu.Unlock()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"stt": pub})
		return
	}

	parsedURL, ok := parseSTTBaseURL(req.BaseURL)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url must be a valid http:// or https:// URL without credentials, query parameters, or fragments"})
		return
	}
	if req.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model is required"})
		return
	}
	if !validSTTLanguage(req.Language) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "language must be at most 16 characters using letters, digits, '_' or '-'"})
		return
	}

	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	next := &STTConfig{BaseURL: req.BaseURL, Model: req.Model, Language: req.Language}
	if old := s.inventory.STT; old != nil {
		// Pinning de origen: la clave guardada solo se reutiliza en su origen HTTP.
		if old.APIKey != "" {
			oldURL, err := url.Parse(old.BaseURL)
			// Un base_url guardado malformado nunca reutiliza la clave: exige clave nueva o clear.
			if (err != nil || !sameProviderOrigin(oldURL, parsedURL)) && req.APIKey == "" && !req.ClearAPIKey {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "STT provider origin changed. Enter a new key or clear the previous one."})
				return
			}
		}
		switch {
		case req.ClearAPIKey:
			next.APIKey = ""
		case req.APIKey != "":
			next.APIKey = req.APIKey
		default:
			next.APIKey = old.APIKey
		}
	} else if req.APIKey != "" {
		next.APIKey = req.APIKey
	}
	s.inventory.STT = next
	if err := s.saveModelsLocked(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stt": toPublicSTT(s.inventory.STT)})
}

// sttUploadName sanitiza el nombre a un basename seguro con extensión de audio permitida.
func sttUploadName(name string) string {
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	base = strings.ReplaceAll(base, "\x00", "")
	base = strings.TrimSpace(base)
	ext := strings.ToLower(filepath.Ext(base))
	allowed := false
	for _, e := range sttAudioExts {
		if ext == e {
			allowed = true
			break
		}
	}
	if base == "" || base == "." || base == ".." || base == ext || !allowed {
		return sttDefaultName
	}
	return base
}

// sttSnippet recorta por runes (nunca parte un carácter multibyte) y aplana saltos de línea.
func sttSnippet(body []byte) string {
	runes := []rune(strings.TrimSpace(string(body)))
	if len(runes) > sttSnippetMaxRunes {
		runes = append(runes[:sttSnippetMaxRunes:sttSnippetMaxRunes], '…')
	}
	return strings.Join(strings.Fields(string(runes)), " ")
}

// sttRedact elimina la clave del proveedor si el upstream la devolviera dentro de un error.
func sttRedact(msg, secret string) string {
	if secret == "" || msg == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[redacted]")
}

func (s *Server) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	// Copia bajo RLock; la clave nunca sale de este handler hacia el cliente.
	s.modelsMu.RLock()
	var stt STTConfig
	if s.inventory.STT != nil {
		stt = *s.inventory.STT
	}
	s.modelsMu.RUnlock()
	if stt.BaseURL == "" || stt.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "speech-to-text is not configured"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, sttMaxUploadBytes)
	if err := r.ParseMultipartForm(sttMultipartMem); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid multipart upload or file too large"})
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing audio \"file\" form field"})
		return
	}
	defer file.Close()
	if header != nil && header.Size > sttMaxFileBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "audio file exceeds 24 MiB"})
		return
	}
	audio, err := io.ReadAll(io.LimitReader(file, sttMaxFileBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read audio upload"})
		return
	}
	if len(audio) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "audio file is empty"})
		return
	}
	if len(audio) > sttMaxFileBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "audio file exceeds 24 MiB"})
		return
	}

	lang := stt.Language
	if override := strings.TrimSpace(r.FormValue("language")); override != "" {
		if !validSTTLanguage(override) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "language must be at most 16 characters using letters, digits, '_' or '-'"})
			return
		}
		lang = override
	}

	// Petición multipart estándar OpenAI-compatible hacia el proveedor configurado.
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	if err := writer.WriteField("model", stt.Model); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build transcription request"})
		return
	}
	if lang != "" {
		if err := writer.WriteField("language", lang); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build transcription request"})
			return
		}
	}
	if err := writer.WriteField("response_format", "json"); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build transcription request"})
		return
	}
	uploadName := sttUploadName(header.Filename)
	part, err := writer.CreateFormFile("file", uploadName)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build transcription request"})
		return
	}
	if _, err := part.Write(audio); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build transcription request"})
		return
	}
	if err := writer.Close(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not build transcription request"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), sttUpstreamTimeout)
	defer cancel()
	target := strings.TrimRight(stt.BaseURL, "/") + "/audio/transcriptions"
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, &buf)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid speech-to-text base_url"})
		return
	}
	upReq.Header.Set("Content-Type", writer.FormDataContentType())
	if stt.APIKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+stt.APIKey)
	}

	resp, err := s.httpClient.Do(upReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "speech-to-text request failed"})
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, sttMaxResponseBytes))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not read speech-to-text response"})
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		status := http.StatusBadGateway
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
			http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
			status = resp.StatusCode
		}
		msg := "speech-to-text provider returned HTTP " + strconv.Itoa(resp.StatusCode)
		if snip := sttSnippet(body); snip != "" {
			msg += ": " + snip
		}
		writeJSON(w, status, map[string]string{"error": sttRedact(msg, stt.APIKey)})
		return
	}

	text := strings.TrimSpace(sttResponseText(resp.Header.Get("Content-Type"), body))
	if text == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "speech-to-text returned empty text"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// sttResponseText acepta {"text": "..."} (JSON) o un cuerpo text/plain.
func sttResponseText(contentType string, body []byte) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	var payload struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Text) != "" {
		return payload.Text
	}
	if ct == "text/plain" || !json.Valid(body) {
		return strings.TrimSpace(string(body))
	}
	return strings.TrimSpace(payload.Text)
}
