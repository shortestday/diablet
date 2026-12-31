package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func (s *Server) mediaDir() string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "media")
}

func (s *Server) isBlockedImagePath(resolvedAbs string) bool {
	clean := filepath.Clean(resolvedAbs)
	blocked := []string{"/config", "/snapshots", "/etc", "/root", "/proc"}
	if s.cfg.ModelsFileAbs != "" {
		modelsDir := filepath.Clean(filepath.Dir(s.cfg.ModelsFileAbs))
		if modelsDir != "/" && modelsDir != "." {
			blocked = append(blocked, modelsDir)
		}
	}
	if s.cfg.AuthTokenFileAbs != "" {
		authDir := filepath.Clean(filepath.Dir(s.cfg.AuthTokenFileAbs))
		if authDir != "/" && authDir != "." {
			blocked = append(blocked, authDir)
		}
	}
	for _, prefix := range blocked {
		p := filepath.Clean(prefix)
		if clean == p || strings.HasPrefix(clean, p+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func (s *Server) agentCanReadFile(info os.FileInfo) bool {
	if !s.dropPrivilegesEnabled() {
		return true
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	mode := info.Mode().Perm()
	if mode&0o004 != 0 {
		return true
	}
	if st.Uid == s.cfg.AgentUID && mode&0o400 != 0 {
		return true
	}
	if st.Gid == s.cfg.AgentGID && mode&0o040 != 0 {
		return true
	}
	return false
}

func allowedImageExt(mimeType string) (string, bool) {
	switch mimeType {
	case "image/png":
		return ".png", true
	case "image/jpeg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	case "image/gif":
		return ".gif", true
	default:
		return "", false
	}
}

func (s *Server) extractBashImages(projPath, stdout string) []MediaAttachment {
	if !strings.Contains(stdout, diabletImagePrefix) {
		return nil
	}

	mediaDir := s.mediaDir()
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		log.Printf("error creating media directory %s: %v", mediaDir, err)
		return nil
	}
	s.chownAgent(mediaDir)

	seen := make(map[string]bool)
	var attachments []MediaAttachment

	for _, rawLine := range strings.Split(stdout, "\n") {
		if len(attachments) >= maxImagesPerBash {
			break
		}
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		if !strings.HasPrefix(line, diabletImagePrefix) {
			continue
		}
		rawPath := strings.TrimSpace(strings.TrimPrefix(line, diabletImagePrefix))
		if len(rawPath) >= 2 && ((rawPath[0] == '"' && rawPath[len(rawPath)-1] == '"') || (rawPath[0] == '\'' && rawPath[len(rawPath)-1] == '\'')) {
			rawPath = strings.TrimSpace(rawPath[1 : len(rawPath)-1])
		}
		if rawPath == "" {
			continue
		}

		candidate := rawPath
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(projPath, candidate)
		}

		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			log.Printf("DIABLET_IMAGE ignored (%s): %v", rawPath, err)
			continue
		}
		resolvedAbs, err := filepath.Abs(resolved)
		if err != nil {
			continue
		}
		resolvedAbs = filepath.Clean(resolvedAbs)

		if s.isBlockedImagePath(resolvedAbs) {
			log.Printf("DIABLET_IMAGE blocked for security: %s -> %s", rawPath, resolvedAbs)
			continue
		}
		if seen[resolvedAbs] {
			continue
		}

		f, err := os.OpenFile(resolvedAbs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			log.Printf("DIABLET_IMAGE ignored (not a regular file): %s", rawPath)
			continue
		}
		if !s.agentCanReadFile(info) {
			_ = f.Close()
			log.Printf("DIABLET_IMAGE blocked (not readable by agent): %s", rawPath)
			continue
		}
		if info.Size() <= 0 || info.Size() > maxImageBytes {
			_ = f.Close()
			log.Printf("DIABLET_IMAGE ignored (size %d exceeds 5 MiB limit): %s", info.Size(), rawPath)
			continue
		}
		data, rErr := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
		_ = f.Close()
		if rErr != nil || len(data) == 0 || len(data) > maxImageBytes {
			continue
		}

		mimeType := http.DetectContentType(data)
		ext, ok := allowedImageExt(mimeType)
		if !ok {
			log.Printf("DIABLET_IMAGE ignored (disallowed MIME %s): %s", mimeType, rawPath)
			continue
		}

		mediaFile := fmt.Sprintf("%s-%s%s", time.Now().UTC().Format("20060102-150405"), randomHex(4), ext)
		destPath := filepath.Join(mediaDir, mediaFile)
		dst, err := os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			log.Printf("DIABLET_IMAGE error saving copy to media: %v", err)
			continue
		}
		_, wErr := dst.Write(data)
		s.chownFileAgent(dst)
		cErr := dst.Close()
		if wErr != nil || cErr != nil {
			_ = os.Remove(destPath)
			log.Printf("DIABLET_IMAGE error writing copy to media: %v", wErr)
			continue
		}

		seen[resolvedAbs] = true
		attachments = append(attachments, MediaAttachment{
			MediaFile:    mediaFile,
			URL:          "/api/media/" + mediaFile,
			OriginalPath: rawPath,
			MimeType:     mimeType,
			Size:         int64(len(data)),
		})
	}

	return attachments
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	name := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/media/"))
	if name == "" || filepath.Base(name) != name || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\\x00") {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}

	data, ok := s.readMedia(MediaAttachment{MediaFile: name})
	if !ok {
		http.NotFound(w, r)
		return
	}
	mimeType := http.DetectContentType(data)
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func (s *Server) readMedia(img MediaAttachment) ([]byte, bool) {
	if img.MediaFile == "" || filepath.Base(img.MediaFile) != img.MediaFile || strings.Contains(img.MediaFile, "..") {
		return nil, false
	}
	f, err := openFileUnderRoot(s.cfg.WorkspaceAbs, ".diablet", "media", img.MediaFile)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !s.agentCanReadFile(info) {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxImageBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxImageBytes {
		return nil, false
	}
	mimeType := http.DetectContentType(data)
	if _, ok := allowedImageExt(mimeType); !ok {
		return nil, false
	}
	return data, true
}

func (s *Server) encodeMediaDataURL(img MediaAttachment) (string, bool) {
	data, ok := s.readMedia(img)
	if !ok {
		return "", false
	}
	return "data:" + http.DetectContentType(data) + ";base64," + base64.StdEncoding.EncodeToString(data), true
}

// Los bloques de herramientas y las imágenes sintéticas no abren turnos de usuario.
func recentVisionStart(history []HistoryMessage) int {
	turns := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			turns++
			if turns == maxVisionRecentTurns {
				return i
			}
		}
	}
	return 0
}

func (s *Server) toAPIMessages(prompt string, history []HistoryMessage, allowVision bool) ([]APIMessage, bool) {
	minRecentIdx := recentVisionStart(history)
	out := make([]APIMessage, 0, len(history)+4)
	if prompt != "" {
		out = append(out, APIMessage{
			Role:    "system",
			Content: prompt,
		})
	}

	usedBase64 := false
	visionBytesUsed := 0
	for i := 0; i < len(history); {
		if history[i].Role == "tool" {
			batchStart := i
			var batchImages []MediaAttachment
			for i < len(history) && history[i].Role == "tool" {
				h := history[i]
				out = append(out, APIMessage{
					Role:       h.Role,
					Content:    h.Content,
					ToolCalls:  h.ToolCalls,
					ToolCallID: h.ToolCallID,
					Name:       h.Name,
				})
				if len(h.Images) > 0 {
					batchImages = append(batchImages, h.Images...)
				}
				i++
			}
			if len(batchImages) > 0 {
				isRecent := batchStart >= minRecentIdx
				if !allowVision {
					var lines []string
					for _, img := range batchImages {
						lines = append(lines, fmt.Sprintf("[System: active model does not support images; capture saved at %s (source: %s)]", img.URL, img.OriginalPath))
					}
					out = append(out, APIMessage{
						Role:    "user",
						Content: strings.Join(lines, "\n"),
					})
				} else if isRecent {
					var descLines []string
					for _, img := range batchImages {
						descLines = append(descLines, fmt.Sprintf("- %s (saved at %s)", img.OriginalPath, img.URL))
					}
					parts := []map[string]any{
						{
							"type": "text",
							"text": "Image captured from bash:\n" + strings.Join(descLines, "\n"),
						},
					}
					encodedCount := 0
					for _, img := range batchImages {
						rawImg, ok := s.readMedia(img)
						if !ok {
							continue
						}
						if visionBytesUsed+len(rawImg) > maxVisionTotalBytes {
							continue
						}
						visionBytesUsed += len(rawImg)
						dataURL := "data:" + http.DetectContentType(rawImg) + ";base64," + base64.StdEncoding.EncodeToString(rawImg)
						parts = append(parts, map[string]any{
							"type": "image_url",
							"image_url": map[string]any{
								"url": dataURL,
							},
						})
						encodedCount++
					}
					if encodedCount > 0 {
						usedBase64 = true
						out = append(out, APIMessage{
							Role:    "user",
							Content: parts,
						})
					} else {
						out = append(out, APIMessage{
							Role:    "user",
							Content: "Image captured from bash:\n" + strings.Join(descLines, "\n"),
						})
					}
				} else {
					var notes []string
					for _, img := range batchImages {
						notes = append(notes, fmt.Sprintf("Earlier image captured from bash: %s (saved at %s; base64 omitted due to age)", img.OriginalPath, img.URL))
					}
					out = append(out, APIMessage{
						Role:    "user",
						Content: strings.Join(notes, "\n"),
					})
				}
			}
			continue
		}

		h := history[i]
		if h.Role == "compact" {
			header := compactPrefix
			if h.Compact != nil && strings.TrimSpace(h.Compact.BackupFile) != "" {
				header = fmt.Sprintf("%s (full history archived at: %s)", compactPrefix, filepath.Join(s.sessionsArchiveDir(), h.Compact.BackupFile))
			}
			out = append(out, APIMessage{
				Role:    "user",
				Content: header + "\n\n" + h.Content,
			})
			// If the next message is also role="user", insert a short ack to preserve
			// strict user/assistant alternation on local servers (llama-server).
			if i+1 < len(history) && history[i+1].Role == "user" {
				out = append(out, APIMessage{
					Role:    "assistant",
					Content: "Understood. Compacted session context loaded.",
				})
			}
			i++
			continue
		}
		out = append(out, APIMessage{
			Role:       h.Role,
			Content:    h.Content,
			ToolCalls:  h.ToolCalls,
			ToolCallID: h.ToolCallID,
			Name:       h.Name,
		})
		i++
	}

	return out, usedBase64
}

func isVisionRejectedErr(err error) bool {
	var httpErr *apiHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	// Un 400/422 también puede ser un error de contexto, herramientas o esquema.
	if httpErr.StatusCode != 400 && httpErr.StatusCode != 422 && httpErr.StatusCode != 200 {
		return false
	}
	// Algunos proveedores devuelven parte de la solicitud junto al error.
	// Examinar solo el diagnóstico cuando está disponible.
	body := httpErr.Body
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &payload) == nil && (payload.Error.Message != "" || payload.Error.Code != nil) {
		body = fmt.Sprint(payload.Error.Code, " ", payload.Error.Message)
	}
	body = strings.ToLower(body)
	for _, other := range []string{"context_length", "context length", "context window", "too many tokens", "max_tokens", "tool_call", "reasoning_effort", "response_format", "json_schema", "tool_choice"} {
		if strings.Contains(body, other) {
			return false
		}
	}
	for _, reason := range []string{"invalid_image", "unsupported_image", "image_not_supported", "invalid image", "image_too_large", "only supports text", "only text is supported", "only text inputs", "image_url is not supported", "image_url is only supported"} {
		if strings.Contains(body, reason) {
			return true
		}
	}
	if strings.Contains(body, "image") || strings.Contains(body, "vision") || strings.Contains(body, "multimodal") {
		for _, reason := range []string{"not support", "unsupported", "doesn't support", "not allowed", "cannot process", "failed to decode", "cannot decode", "not a vision", "vision is disabled", "failed to load image", "invalid 'image_url'"} {
			if strings.Contains(body, reason) {
				return true
			}
		}
	}
	return false
}

// isContextOverflowErr detecta errores reales del proveedor por exceder la ventana de contexto.
func isContextOverflowErr(err error) bool {
	var httpErr *apiHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	switch httpErr.StatusCode {
	case 200, 400, 413, 422, 500, 502:
		return contextOverflowBody(httpErr.Body)
	}
	return false
}

func contextOverflowBody(body string) bool {
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &payload) == nil && (payload.Error.Message != "" || payload.Error.Code != nil || payload.Error.Type != "") {
		body = fmt.Sprint(payload.Error.Type, " ", payload.Error.Code, " ", payload.Error.Message)
	}
	body = strings.ToLower(body)
	for _, reason := range []string{
		"context_length_exceeded",
		"context length",
		"context window",
		"context size",
		"exceeds the context",
		"exceeds context",
		"exceed context",
		"maximum context",
		"max context",
		"exceeds n_ctx",
		"too many tokens",
		"prompt is too long",
		"input is too long",
		"tokens exceed",
		"exceeds the maximum number of tokens",
		"request too large",
		"exceed_context_size_error",
	} {
		if strings.Contains(body, reason) {
			return true
		}
	}
	return false
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid multipart request: " + err.Error()})
		return
	}

	uploadsDir := filepath.Join(s.cfg.WorkspaceAbs, "uploads")
	if err := os.MkdirAll(uploadsDir, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.chownAgent(uploadsDir)

	var uploaded []uploadedFile
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "error reading file: " + err.Error()})
			return
		}
		if part.FileName() == "" {
			_ = part.Close()
			continue
		}

		safeName := sanitizeFilename(part.FileName())
		if d := chatDevice(r); d != nil {
			safeName = d.ID + "-" + safeName
		}
		destPath, finalName := uniqueDestPath(uploadsDir, safeName)

		// Extra check that the file remains strictly inside uploads/.
		cleanDest := filepath.Clean(destPath)
		if !strings.HasPrefix(cleanDest, filepath.Clean(uploadsDir)+string(os.PathSeparator)) {
			_ = part.Close()
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid filename"})
			return
		}

		dst, err := os.OpenFile(cleanDest, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			_ = part.Close()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create file: " + err.Error()})
			return
		}

		// Store raw bytes verbatim and bind ownership on the open descriptor before closing.
		written, copyErr := io.Copy(dst, part)
		s.chownFileAgent(dst)
		closeErr := dst.Close()
		_ = part.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(cleanDest)
			if copyErr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error writing file: " + copyErr.Error()})
			} else {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error closing file: " + closeErr.Error()})
			}
			return
		}

		uploaded = append(uploaded, uploadedFile{
			Name:          finalName,
			Path:          filepath.ToSlash(filepath.Join("uploads", finalName)),
			AbsPath:       cleanDest,
			WorkspacePath: "./workspace/" + filepath.ToSlash(filepath.Join("uploads", finalName)),
			Size:          written,
		})
	}

	if len(uploaded) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no file received"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"files": uploaded})
}
