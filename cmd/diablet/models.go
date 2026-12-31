package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Una clave guardada solo se reutiliza en su origen HTTP (esquema, host y puerto efectivo).
func sameProviderOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return a.User == nil && b.User == nil && a.Scheme == b.Scheme &&
		strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func (m ModelProfile) acceptsOrigin(target *url.URL) bool {
	u, err := url.Parse(m.BaseURL)
	return err == nil && sameProviderOrigin(u, target)
}

func (s *Server) probeKey(ctx context.Context, id string, target *url.URL, supplied string) string {
	if supplied != "" || id == "" {
		return supplied
	}
	s.modelsMu.RLock()
	var matched *ModelProfile
	for i := range s.inventory.Models {
		if s.inventory.Models[i].ID == id && s.inventory.Models[i].acceptsOrigin(target) {
			cp := s.inventory.Models[i]
			matched = &cp
			break
		}
	}
	s.modelsMu.RUnlock()
	if matched == nil {
		return ""
	}
	if matched.IsOpenAIOAuth() {
		if tok, err := s.resolveProfileBearer(ctx, *matched, false); err == nil {
			return tok
		}
		return ""
	}
	return matched.APIKey
}

func checkProviderRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many provider redirects")
	}
	if len(via) > 0 && !sameProviderOrigin(via[0].URL, req.URL) {
		return errors.New("redirect outside provider origin")
	}
	return nil
}

// ---------- Model Inventory (MODELS_FILE, 0600, outside /workspace) ----------

func (s *Server) seedDefaultModel() ModelProfile {
	p := ModelProfile{
		ID:      "default",
		Name:    "Default",
		BaseURL: s.cfg.APIBaseURL,
		Model:   s.cfg.Model,
		APIKey:  s.cfg.APIKey,
	}
	if s.cfg.CustomPricing {
		inCost := s.cfg.PriceInputPer1M
		outCost := s.cfg.PriceOutputPer1M
		p.InputCostPer1M = &inCost
		p.OutputCostPer1M = &outCost
	}
	return p
}

func (s *Server) initModels() error {
	cleanWS := filepath.Clean(s.cfg.WorkspaceAbs) + string(os.PathSeparator)
	cleanModels := filepath.Clean(s.cfg.ModelsFileAbs)
	if strings.HasPrefix(cleanModels, cleanWS) {
		log.Printf("SECURITY WARNING: MODELS_FILE (%s) is inside WORKSPACE_DIR; move it outside workspace to isolate API keys from bash", cleanModels)
	}

	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()

	raw, err := os.ReadFile(s.cfg.ModelsFileAbs)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("reading MODELS_FILE %s: %w", s.cfg.ModelsFileAbs, err)
		}
		def := s.seedDefaultModel()
		s.inventory = ModelsInventory{
			ActiveID: def.ID,
			Models:   []ModelProfile{def},
		}
		return s.saveModelsLocked()
	}

	var inv ModelsInventory
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &inv); err != nil {
			return fmt.Errorf("parsing MODELS_FILE %s: %w", s.cfg.ModelsFileAbs, err)
		}
	}

	needSave := false
	if len(inv.Models) == 0 {
		def := s.seedDefaultModel()
		inv.Models = []ModelProfile{def}
		inv.ActiveID = def.ID
		needSave = true
	}

	activeFound := false
	for _, m := range inv.Models {
		if m.ID == inv.ActiveID {
			activeFound = true
			break
		}
	}
	if !activeFound {
		inv.ActiveID = inv.Models[0].ID
		needSave = true
	}

	s.inventory = inv
	if needSave {
		return s.saveModelsLocked()
	}
	_ = os.Chmod(s.cfg.ModelsFileAbs, 0o600)
	return nil
}

func (s *Server) saveModelsLocked() error {
	dir := filepath.Dir(s.cfg.ModelsFileAbs)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating directory %s: %w", dir, err)
	}
	_ = os.Chmod(dir, 0o700)

	data, err := json.MarshalIndent(s.inventory, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".models-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.cfg.ModelsFileAbs); err != nil {
		return err
	}
	cleanupTmp = false
	return os.Chmod(s.cfg.ModelsFileAbs, 0o600)
}

func (s *Server) activeModelProfile() ModelProfile {
	s.modelsMu.RLock()
	defer s.modelsMu.RUnlock()
	for _, m := range s.inventory.Models {
		if m.ID == s.inventory.ActiveID {
			return m
		}
	}
	if len(s.inventory.Models) > 0 {
		return s.inventory.Models[0]
	}
	return s.seedDefaultModel()
}

// Resolver siempre una copia. Elegir un submodelo no cambia el inventario compartido.
func (m ModelProfile) withModel(model string) ModelProfile {
	if model == "" || m.Model == model {
		return m
	}
	m.Model = model
	m.ContextWindow = nil
	for _, d := range m.AvailableModels {
		if strings.EqualFold(d.ID, model) {
			if d.ContextWindow > 0 {
				cw := d.ContextWindow
				m.ContextWindow = &cw
			}
			if d.Vision != nil {
				m.Vision = d.Vision
			}
			break
		}
	}
	return m
}

var defaultReasoningLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func (m ModelProfile) findDiscoveredModel() *DiscoveredModel {
	want := strings.TrimSpace(m.Model)
	for i := range m.AvailableModels {
		if strings.EqualFold(strings.TrimSpace(m.AvailableModels[i].ID), want) {
			return &m.AvailableModels[i]
		}
	}
	if len(m.AvailableModels) == 1 {
		return &m.AvailableModels[0]
	}
	return nil
}

// SupportsThinkingLevel reports whether the selected model accepts the given reasoning level.
// Returns true when the server did not declare reasoning constraints (opaque endpoints like vLLM/SGLang/Z.ai).
func (m ModelProfile) SupportsThinkingLevel(level string) bool {
	lvl := normalizeThinkingLevel(level)
	if lvl == "" {
		return true
	}
	d := m.findDiscoveredModel()
	if d == nil {
		return true
	}
	if len(d.ReasoningLevels) > 0 {
		for _, allowed := range d.ReasoningLevels {
			if strings.EqualFold(allowed, lvl) {
				return true
			}
		}
		return false
	}
	if d.ReasoningSupported != nil && !*d.ReasoningSupported {
		return false
	}
	return true
}

// AllowedThinkingLevels returns the concrete reasoning levels supported by the selected model.
// Returns nil when the server explicitly declared that reasoning is unsupported.
func (m ModelProfile) AllowedThinkingLevels() []string {
	d := m.findDiscoveredModel()
	if d != nil {
		if len(d.ReasoningLevels) > 0 {
			out := make([]string, 0, len(d.ReasoningLevels))
			for _, lvl := range d.ReasoningLevels {
				if n := normalizeThinkingLevel(lvl); n != "" {
					out = append(out, n)
				}
			}
			return out
		}
		if d.ReasoningSupported != nil && !*d.ReasoningSupported {
			return nil
		}
	}
	out := make([]string, len(defaultReasoningLevels))
	copy(out, defaultReasoningLevels)
	return out
}

func isAuthoritativeProbeSource(src string) bool {
	return src == "llama-server:/props" || src == "api:/models" || src == "ollama:/api/show"
}

func (s *Server) sessionProfile(providerID, model string) (ModelProfile, error) {
	if providerID == "" {
		if model != "" {
			return ModelProfile{}, errors.New("specify the model provider")
		}
		return s.activeModelProfile(), nil
	}
	s.modelsMu.RLock()
	defer s.modelsMu.RUnlock()
	for _, m := range s.inventory.Models {
		if m.ID == providerID {
			return m.withModel(model), nil
		}
	}
	return ModelProfile{}, errors.New("session provider no longer exists; select another model")
}

func toPublicModel(m ModelProfile) PublicModelProfile {
	avail := make([]DiscoveredModel, len(m.AvailableModels))
	copy(avail, m.AvailableModels)
	return PublicModelProfile{
		ID:                   m.ID,
		Name:                 m.Name,
		BaseURL:              m.BaseURL,
		Model:                m.Model,
		APIStyle:             normalizeAPIStyle(m.APIStyle),
		AuthMode:             m.AuthMode,
		HasAPIKey:            m.APIKey != "",
		OAuthConnected:       m.OAuthConnected(),
		OAuthAccount:         m.OAuthAccount,
		OAuthExpiresAt:       m.OAuthExpiresAt,
		OAuthScope:           m.OAuthScope,
		Vision:               m.VisionEnabled(),
		ContextWindow:        m.ContextWindowTokens(),
		AvailableModels:      avail,
		InputCostPer1M:       m.InputCostPer1M,
		OutputCostPer1M:      m.OutputCostPer1M,
		DefaultThinkingLevel: normalizeThinkingLevel(m.DefaultThinkingLevel),
	}
}

// toPublicSTT nunca expone api_key; solo informa si existe una clave guardada.
func toPublicSTT(c *STTConfig) PublicSTTConfig {
	if c == nil {
		return PublicSTTConfig{}
	}
	return PublicSTTConfig{
		Configured: c.BaseURL != "" && c.Model != "",
		BaseURL:    c.BaseURL,
		Model:      c.Model,
		Language:   c.Language,
		HasAPIKey:  c.APIKey != "",
	}
}

func (s *Server) publicInventoryLocked() (string, []PublicModelProfile, []string) {
	out := make([]PublicModelProfile, 0, len(s.inventory.Models))
	for _, m := range s.inventory.Models {
		out = append(out, toPublicModel(m))
	}
	favs := make([]string, len(s.inventory.Favorites))
	copy(favs, s.inventory.Favorites)
	return s.inventory.ActiveID, out, favs
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func generateModelID(name string) string {
	var slug strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			slug.WriteRune(r)
			prevDash = false
		} else if !prevDash && slug.Len() > 0 {
			slug.WriteByte('-')
			prevDash = true
		}
		if slug.Len() >= 20 {
			break
		}
	}
	base := strings.Trim(slug.String(), "-")
	if base == "" {
		base = "model"
	}
	return base + "-" + randomHex(4)
}

// ---------- Autodetección de contexto y visión (API /models, llama-server /props y catálogo) ----------

func guessContextWindowByModel(model string) (int, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return 0, false
	}
	switch {
	case strings.Contains(m, "gemini-3"), strings.Contains(m, "gemini-2.5"), strings.Contains(m, "gemini-2.0"), strings.Contains(m, "gemini-2"), strings.Contains(m, "gemini-1.5"):
		return 1048576, true
	case strings.Contains(m, "gpt-4.1"):
		return 1047576, true
	case strings.Contains(m, "gpt-6"):
		return 272000, true
	case strings.Contains(m, "gpt-5"):
		return 400000, true
	case strings.Contains(m, "o1"), strings.Contains(m, "o3"), strings.Contains(m, "o4"):
		return 200000, true
	case strings.Contains(m, "claude"):
		return 200000, true
	case strings.Contains(m, "glm-5.4"), strings.Contains(m, "glm-5.3"), strings.Contains(m, "glm-5.2"), strings.Contains(m, "glm-5.1"):
		return 1000000, true
	case strings.Contains(m, "glm-5"), strings.Contains(m, "glm-4.7"), strings.Contains(m, "glm-4.6"), strings.Contains(m, "glm-4.5"):
		return 200000, true
	case strings.Contains(m, "glm-4"):
		return 128000, true
	case strings.Contains(m, "minimax"):
		return 200000, true
	case strings.Contains(m, "qwen3"), strings.Contains(m, "qwen2.5"), strings.Contains(m, "llama-3.3"), strings.Contains(m, "llama-3.2"), strings.Contains(m, "llama-3.1"):
		return 131072, true
	case strings.Contains(m, "gpt-4o"), strings.Contains(m, "deepseek"), strings.Contains(m, "kimi"), strings.Contains(m, "moonshot"), strings.Contains(m, "mistral-large"), strings.Contains(m, "codestral"), strings.Contains(m, "devstral"):
		return 128000, true
	default:
		return 0, false
	}
}

func isPrivateOrLocalURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || host == "host.docker.internal" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".ts.net") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	// Rango Tailscale CGNAT 100.64.0.0/10
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
		return true
	}
	return false
}

func modelsEndpointURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	b = strings.TrimSuffix(b, "/chat/completions")
	b = strings.TrimSuffix(b, "/responses")
	if strings.HasSuffix(b, "/models") {
		return b
	}
	return b + "/models"
}

func llamaPropsURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	b = strings.TrimSuffix(b, "/chat/completions")
	b = strings.TrimSuffix(b, "/responses")
	b = strings.TrimSuffix(b, "/v1")
	return b + "/props"
}

func ollamaShowURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	b = strings.TrimSuffix(b, "/chat/completions")
	b = strings.TrimSuffix(b, "/responses")
	b = strings.TrimSuffix(b, "/v1")
	return b + "/api/show"
}

func extractIntFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		if n >= 1024 && n <= 16_000_000 {
			return int(n)
		}
	case int:
		if n >= 1024 && n <= 16_000_000 {
			return n
		}
	case json.Number:
		if iv, err := n.Int64(); err == nil && iv >= 1024 && iv <= 16_000_000 {
			return int(iv)
		}
	}
	return 0
}

func extractContextFromModelObj(obj map[string]any) (int, *bool) {
	keys := []string{
		"context_window",
		"context_length",
		"max_model_len",
		"max_context_length",
		"max_context_tokens",
		"n_ctx",
		"input_token_limit",
		"max_input_tokens",
	}
	ctxWin := 0
	for _, k := range keys {
		if v := extractIntFromAny(obj[k]); v > 0 {
			ctxWin = v
			break
		}
	}
	if ctxWin == 0 {
		if tp, ok := obj["top_provider"].(map[string]any); ok {
			if v := extractIntFromAny(tp["context_length"]); v > 0 {
				ctxWin = v
			}
		}
	}
	if ctxWin == 0 {
		if meta, ok := obj["meta"].(map[string]any); ok {
			if v := extractIntFromAny(meta["n_ctx_train"]); v > 0 {
				ctxWin = v
			}
		}
	}

	var visionPtr *bool
	if mod, ok := obj["modalities"].(map[string]any); ok {
		if vb, ok2 := mod["vision"].(bool); ok2 {
			v := vb
			visionPtr = &v
		}
	}
	if visionPtr == nil {
		if caps, ok := obj["capabilities"].(map[string]any); ok {
			if vb, ok2 := caps["vision"].(bool); ok2 {
				v := vb
				visionPtr = &v
			}
		}
	}
	if visionPtr == nil {
		if arch, ok := obj["architecture"].(map[string]any); ok {
			if im, ok2 := arch["input_modalities"].([]any); ok2 && len(im) > 0 {
				hasImg := false
				for _, item := range im {
					if s, ok3 := item.(string); ok3 && strings.EqualFold(s, "image") {
						hasImg = true
						break
					}
				}
				v := hasImg
				visionPtr = &v
			}
		}
	}
	if visionPtr == nil {
		if im, ok := obj["input_modalities"].([]any); ok && len(im) > 0 {
			hasImg := false
			for _, item := range im {
				if s, ok2 := item.(string); ok2 && strings.EqualFold(s, "image") {
					hasImg = true
					break
				}
			}
			v := hasImg
			visionPtr = &v
		}
	}
	return ctxWin, visionPtr
}

func extractReasoningFromModelObj(obj map[string]any) (*bool, []string) {
	// 1. OpenAI Responses / ChatGPT OAuth: supported_reasoning_levels
	if rawArr, exists := obj["supported_reasoning_levels"]; exists {
		if arr, ok := rawArr.([]any); ok {
			seen := make(map[string]bool, len(arr))
			out := make([]string, 0, len(arr))
			for _, it := range arr {
				var raw string
				switch v := it.(type) {
				case string:
					raw = v
				case map[string]any:
					raw, _ = v["effort"].(string)
				}
				if lvl := normalizeThinkingLevel(raw); lvl != "" && !seen[lvl] {
					seen[lvl] = true
					out = append(out, lvl)
				}
			}
			if len(out) > 0 {
				t := true
				return &t, out
			}
			f := false
			return &f, nil
		}
	}

	// 2. LM Studio / compatible: reasoning.allowed_options (e.g. ["off","on","low","medium","high"])
	if rObj, ok := obj["reasoning"].(map[string]any); ok {
		if opts, ok2 := rObj["allowed_options"].([]any); ok2 && len(opts) > 0 {
			seen := make(map[string]bool, len(opts))
			out := make([]string, 0, len(opts))
			hasOff := false
			hasOn := false
			for _, it := range opts {
				s, ok3 := it.(string)
				if !ok3 {
					continue
				}
				low := strings.ToLower(strings.TrimSpace(s))
				switch low {
				case "off", "false", "disabled":
					hasOff = true
				case "on", "true", "enabled":
					hasOn = true
				default:
					if lvl := normalizeThinkingLevel(low); lvl != "" && !seen[lvl] {
						seen[lvl] = true
						out = append(out, lvl)
					}
				}
			}
			if len(out) > 0 {
				if hasOff && !seen["none"] {
					out = append([]string{"none"}, out...)
				}
				t := true
				return &t, out
			}
			if hasOn {
				t := true
				if hasOff {
					return &t, []string{"none", "low", "medium", "high"}
				}
				return &t, nil
			}
			if hasOff {
				f := false
				return &f, nil
			}
		}
	}

	// 3. OpenRouter / compatible: supported_parameters
	if params, ok := obj["supported_parameters"].([]any); ok && len(params) > 0 {
		for _, it := range params {
			s, ok2 := it.(string)
			if !ok2 {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "reasoning", "reasoning_effort", "include_reasoning":
				t := true
				return &t, nil
			}
		}
		f := false
		return &f, nil
	}

	return nil, nil
}

func isLikelyNonChatModel(id string) bool {
	m := strings.ToLower(strings.TrimSpace(id))
	nonChat := []string{
		"whisper", "tts-", "dall-e", "embedding", "text-embedding",
		"moderation", "omni-moderation", "rerank", "bge-", "sora",
		"cogvideo", "cogview", "realtime", "transcribe", "speech",
	}
	for _, kw := range nonChat {
		if strings.Contains(m, kw) {
			return true
		}
	}
	return false
}

func (s *Server) probeLlamaProps(ctx context.Context, baseURL, requestedModel, apiKey string) (modelProbeResult, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, llamaPropsURL(baseURL), nil)
	if err != nil {
		return modelProbeResult{}, false
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return modelProbeResult{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return modelProbeResult{}, false
	}
	var payload struct {
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		Modalities *struct {
			Vision *bool `json:"vision"`
		} `json:"modalities"`
		ChatTemplateCaps *struct {
			SupportsReasoningEffort *bool    `json:"supports_reasoning_effort"`
			ReasoningEffortLevels   []string `json:"reasoning_effort_levels"`
			ReasoningEffortRejected []string `json:"reasoning_effort_rejected"`
		} `json:"chat_template_caps"`
		ModelAlias string `json:"model_alias"`
		ModelPath  string `json:"model_path"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&payload); err != nil {
		return modelProbeResult{}, false
	}
	if payload.DefaultGenerationSettings.NCtx < 1024 {
		return modelProbeResult{}, false
	}
	res := modelProbeResult{
		ContextWindow: payload.DefaultGenerationSettings.NCtx,
		Source:        "llama-server:/props",
		DetectedModel: strings.TrimSpace(payload.ModelAlias),
	}
	if res.DetectedModel == "" && payload.ModelPath != "" {
		res.DetectedModel = filepath.Base(payload.ModelPath)
	}
	if payload.Modalities != nil && payload.Modalities.Vision != nil {
		v := *payload.Modalities.Vision
		res.Vision = &v
	}

	var reasoningSupported *bool
	var reasoningLevels []string
	if caps := payload.ChatTemplateCaps; caps != nil {
		rejected := make(map[string]bool, len(caps.ReasoningEffortRejected))
		for _, r := range caps.ReasoningEffortRejected {
			if lvl := normalizeThinkingLevel(r); lvl != "" {
				rejected[lvl] = true
			}
		}
		seen := make(map[string]bool, len(caps.ReasoningEffortLevels))
		for _, r := range caps.ReasoningEffortLevels {
			if lvl := normalizeThinkingLevel(r); lvl != "" && !seen[lvl] && !rejected[lvl] {
				seen[lvl] = true
				reasoningLevels = append(reasoningLevels, lvl)
			}
		}
		if len(reasoningLevels) > 0 {
			t := true
			reasoningSupported = &t
		} else if caps.SupportsReasoningEffort != nil && !*caps.SupportsReasoningEffort {
			f := false
			reasoningSupported = &f
		} else if len(rejected) > 0 {
			filtered := make([]string, 0, len(defaultReasoningLevels))
			for _, lvl := range defaultReasoningLevels {
				if !rejected[lvl] {
					filtered = append(filtered, lvl)
				}
			}
			if len(filtered) > 0 {
				t := true
				reasoningSupported = &t
				reasoningLevels = filtered
			} else {
				f := false
				reasoningSupported = &f
			}
		} else if caps.SupportsReasoningEffort != nil && *caps.SupportsReasoningEffort {
			t := true
			reasoningSupported = &t
		}
	}

	listedID := res.DetectedModel
	if listedID == "" {
		listedID = strings.TrimSpace(requestedModel)
	}
	if listedID != "" {
		res.AvailableModels = []DiscoveredModel{{
			ID:                 listedID,
			ContextWindow:      res.ContextWindow,
			Vision:             res.Vision,
			ReasoningSupported: reasoningSupported,
			ReasoningLevels:    reasoningLevels,
		}}
	}
	return res, true
}

func (s *Server) probeOllamaShow(ctx context.Context, baseURL, modelName, apiKey string) (modelProbeResult, bool) {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return modelProbeResult{}, false
	}
	reqBody, err := json.Marshal(map[string]string{"model": modelName})
	if err != nil {
		return modelProbeResult{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ollamaShowURL(baseURL), bytes.NewReader(reqBody))
	if err != nil {
		return modelProbeResult{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return modelProbeResult{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return modelProbeResult{}, false
	}
	var payload struct {
		Capabilities []string       `json:"capabilities"`
		ModelInfo    map[string]any `json:"model_info"`
		Thinking     *struct {
			Values []any `json:"values"`
		} `json:"thinking"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&payload); err != nil {
		return modelProbeResult{}, false
	}
	if len(payload.Capabilities) == 0 && len(payload.ModelInfo) == 0 && payload.Thinking == nil {
		return modelProbeResult{}, false
	}

	var ctxWin int
	for k, v := range payload.ModelInfo {
		if strings.HasSuffix(strings.ToLower(k), ".context_length") {
			if n := extractIntFromAny(v); n > 0 {
				ctxWin = n
				break
			}
		}
	}

	var visionPtr *bool
	hasThinkingCap := false
	if len(payload.Capabilities) > 0 {
		hasVision := false
		for _, capName := range payload.Capabilities {
			switch strings.ToLower(strings.TrimSpace(capName)) {
			case "vision":
				hasVision = true
			case "thinking":
				hasThinkingCap = true
			}
		}
		v := hasVision
		visionPtr = &v
	}

	var reasoningSupported *bool
	var reasoningLevels []string
	if payload.Thinking != nil && len(payload.Thinking.Values) > 0 {
		seen := make(map[string]bool, len(payload.Thinking.Values))
		hasFalse := false
		hasTrue := false
		for _, it := range payload.Thinking.Values {
			switch v := it.(type) {
			case bool:
				if v {
					hasTrue = true
				} else {
					hasFalse = true
				}
			case string:
				if lvl := normalizeThinkingLevel(v); lvl != "" && !seen[lvl] {
					seen[lvl] = true
					reasoningLevels = append(reasoningLevels, lvl)
				}
			}
		}
		if len(reasoningLevels) > 0 {
			if hasFalse && !seen["none"] {
				reasoningLevels = append([]string{"none"}, reasoningLevels...)
			}
			t := true
			reasoningSupported = &t
		} else if hasTrue {
			t := true
			reasoningSupported = &t
			if hasFalse {
				reasoningLevels = []string{"none", "low", "medium", "high"}
			}
		} else if hasFalse {
			f := false
			reasoningSupported = &f
		}
	} else if len(payload.Capabilities) > 0 {
		v := hasThinkingCap
		reasoningSupported = &v
	}

	return modelProbeResult{
		ContextWindow: ctxWin,
		Source:        "ollama:/api/show",
		Vision:        visionPtr,
		DetectedModel: modelName,
		AvailableModels: []DiscoveredModel{{
			ID:                 modelName,
			ContextWindow:      ctxWin,
			Vision:             visionPtr,
			ReasoningSupported: reasoningSupported,
			ReasoningLevels:    reasoningLevels,
		}},
	}, true
}

func modelHasDeclaredReasoning(models []DiscoveredModel, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, d := range models {
		if strings.EqualFold(strings.TrimSpace(d.ID), target) {
			return d.ReasoningSupported != nil || len(d.ReasoningLevels) > 0
		}
	}
	return false
}

func mergeDiscoveredModelMeta(list []DiscoveredModel, target string, meta DiscoveredModel) []DiscoveredModel {
	out := make([]DiscoveredModel, len(list))
	copy(out, list)
	for i := range out {
		if strings.EqualFold(strings.TrimSpace(out[i].ID), strings.TrimSpace(target)) {
			if meta.ContextWindow > 0 {
				out[i].ContextWindow = meta.ContextWindow
			}
			if meta.Vision != nil {
				out[i].Vision = meta.Vision
			}
			if meta.ReasoningSupported != nil {
				out[i].ReasoningSupported = meta.ReasoningSupported
			}
			if len(meta.ReasoningLevels) > 0 {
				out[i].ReasoningLevels = meta.ReasoningLevels
			}
			return out
		}
	}
	return out
}

func (s *Server) probeModelsEndpoint(ctx context.Context, baseURL, modelID, apiKey string) (modelProbeResult, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsEndpointURL(baseURL), nil)
	if err != nil {
		return modelProbeResult{}, false
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return modelProbeResult{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return modelProbeResult{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return modelProbeResult{}, false
	}

	var entries []map[string]any
	var wrapped map[string]any
	if err := json.Unmarshal(raw, &wrapped); err == nil {
		if arr, ok := wrapped["data"].([]any); ok {
			for _, it := range arr {
				if m, ok2 := it.(map[string]any); ok2 {
					entries = append(entries, m)
				}
			}
		} else if arr, ok := wrapped["models"].([]any); ok {
			for _, it := range arr {
				if m, ok2 := it.(map[string]any); ok2 {
					entries = append(entries, m)
				}
			}
		}
	} else {
		var arr []map[string]any
		if err2 := json.Unmarshal(raw, &arr); err2 == nil {
			entries = arr
		}
	}
	if len(entries) == 0 {
		return modelProbeResult{}, false
	}

	// Construir la lista completa de modelos disponibles en este proveedor.
	seen := make(map[string]bool)
	allDiscovered := make([]DiscoveredModel, 0, len(entries))
	chatDiscovered := make([]DiscoveredModel, 0, len(entries))
	var matched map[string]any
	want := strings.ToLower(strings.TrimSpace(modelID))
	hasVisibilityField := false
	for _, e := range entries {
		if _, ok := e["visibility"].(string); ok {
			hasVisibilityField = true
			break
		}
	}

	for _, e := range entries {
		if hasVisibilityField {
			if vis, _ := e["visibility"].(string); vis != "" && !strings.EqualFold(vis, "list") {
				continue
			}
		}
		idStr, _ := e["id"].(string)
		idStr = strings.TrimSpace(idStr)
		if idStr == "" {
			if slugStr, ok := e["slug"].(string); ok {
				idStr = strings.TrimSpace(slugStr)
			}
		}
		if idStr == "" {
			if nStr, ok := e["name"].(string); ok {
				idStr = strings.TrimSpace(nStr)
			}
		}
		if idStr == "" {
			continue
		}
		low := strings.ToLower(idStr)
		if want != "" && (low == want || strings.EqualFold(strings.TrimSpace(fmt.Sprint(e["name"])), want)) {
			matched = e
		}
		if seen[low] {
			continue
		}
		seen[low] = true
		cw, vis := extractContextFromModelObj(e)
		if cw <= 0 {
			if guessed, ok := guessContextWindowByModel(idStr); ok {
				cw = guessed
			} else {
				cw = defaultContextWindow
			}
		}
		rSup, rLvls := extractReasoningFromModelObj(e)
		dm := DiscoveredModel{
			ID:                 idStr,
			ContextWindow:      cw,
			Vision:             vis,
			ReasoningSupported: rSup,
			ReasoningLevels:    rLvls,
		}
		allDiscovered = append(allDiscovered, dm)
		if !isLikelyNonChatModel(idStr) {
			chatDiscovered = append(chatDiscovered, dm)
		}
	}

	discovered := chatDiscovered
	if len(discovered) == 0 {
		discovered = allDiscovered
	}
	// Si el catálogo trae visibility (p. ej. OpenAI Sign in with ChatGPT), conservar el orden recomendado del servidor.
	if !hasVisibilityField {
		sort.Slice(discovered, func(i, j int) bool {
			return strings.ToLower(discovered[i].ID) < strings.ToLower(discovered[j].ID)
		})
	}
	if len(discovered) > 200 {
		discovered = discovered[:200]
	}

	if matched == nil && len(entries) == 1 {
		matched = entries[0]
	}

	var ctxWin int
	var visionPtr *bool
	var detID string
	if matched != nil {
		ctxWin, visionPtr = extractContextFromModelObj(matched)
		if sID, ok := matched["id"].(string); ok {
			detID = strings.TrimSpace(sID)
		}
		if detID == "" {
			if sSlug, ok := matched["slug"].(string); ok {
				detID = strings.TrimSpace(sSlug)
			}
		}
	} else if len(discovered) > 0 {
		detID = discovered[0].ID
		ctxWin = discovered[0].ContextWindow
		visionPtr = discovered[0].Vision
	}

	return modelProbeResult{
		ContextWindow:   ctxWin,
		Source:          "api:/models",
		Vision:          visionPtr,
		DetectedModel:   detID,
		AvailableModels: discovered,
	}, true
}

func (s *Server) probeModelCapabilities(parentCtx context.Context, baseURL, modelID, apiKey string) modelProbeResult {
	ctx, cancel := context.WithTimeout(parentCtx, 4*time.Second)
	defer cancel()

	// 1. Para servidores locales/LAN/Tailscale (ej. llama-server), /props devuelve el n_ctx real activo y modalities.vision.
	if isPrivateOrLocalURL(baseURL) {
		if res, ok := s.probeLlamaProps(ctx, baseURL, modelID, apiKey); ok {
			return res
		}
	}

	// 2. Query GET {base_url}/models (Z.ai, OpenRouter, vLLM, SGLang, LM Studio, Ollama, OpenAI...).
	var partialVision *bool
	var discovered []DiscoveredModel
	var detModel string
	var modelsRes modelProbeResult
	hasModels := false
	if res, ok := s.probeModelsEndpoint(ctx, baseURL, modelID, apiKey); ok {
		modelsRes = res
		hasModels = true
		discovered = res.AvailableModels
		detModel = res.DetectedModel
		partialVision = res.Vision
	}

	// 3. Local/private Ollama /api/show probe for the selected model only (1 request max).
	targetModel := strings.TrimSpace(modelID)
	if targetModel == "" {
		targetModel = detModel
	}
	if isPrivateOrLocalURL(baseURL) && targetModel != "" && !modelHasDeclaredReasoning(discovered, targetModel) {
		if oRes, ok := s.probeOllamaShow(ctx, baseURL, targetModel, apiKey); ok {
			if len(discovered) > 0 && len(oRes.AvailableModels) > 0 {
				discovered = mergeDiscoveredModelMeta(discovered, targetModel, oRes.AvailableModels[0])
			} else if len(oRes.AvailableModels) > 0 {
				discovered = oRes.AvailableModels
			}
			ctxWin := modelsRes.ContextWindow
			if ctxWin <= 0 {
				ctxWin = oRes.ContextWindow
			}
			vis := partialVision
			if vis == nil {
				vis = oRes.Vision
			}
			src := oRes.Source
			if hasModels && modelsRes.ContextWindow > 0 {
				src = modelsRes.Source
			}
			if ctxWin <= 0 {
				if guessed, ok2 := guessContextWindowByModel(targetModel); ok2 {
					ctxWin = guessed
				} else {
					ctxWin = defaultContextWindow
				}
			}
			return modelProbeResult{
				ContextWindow:   ctxWin,
				Source:          src,
				Vision:          vis,
				DetectedModel:   targetModel,
				AvailableModels: discovered,
			}
		}
	}

	if hasModels && modelsRes.ContextWindow > 0 {
		return modelsRes
	}

	// 3. Fallback a tabla interna de familias de modelos conocidas (OpenAI, Z.ai, Claude, Gemini, DeepSeek...).
	if cw, ok := guessContextWindowByModel(modelID); ok {
		return modelProbeResult{
			ContextWindow:   cw,
			Source:          "catalog",
			Vision:          partialVision,
			DetectedModel:   detModel,
			AvailableModels: discovered,
		}
	}

	return modelProbeResult{
		ContextWindow:   defaultContextWindow,
		Source:          "default",
		Vision:          partialVision,
		DetectedModel:   detModel,
		AvailableModels: discovered,
	}
}

func (s *Server) refreshAllProvidersModels(parentCtx context.Context) {
	s.modelsMu.RLock()
	snapshot := make([]ModelProfile, len(s.inventory.Models))
	copy(snapshot, s.inventory.Models)
	s.modelsMu.RUnlock()

	if len(snapshot) == 0 {
		return
	}

	type probeOutcome struct {
		id  string
		res modelProbeResult
	}
	results := make([]probeOutcome, len(snapshot))
	ctx, cancel := context.WithTimeout(parentCtx, 4*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i, m := range snapshot {
		wg.Add(1)
		go func(idx int, prof ModelProfile) {
			defer wg.Done()
			bearer, _ := s.resolveProfileBearer(ctx, prof, false)
			results[idx] = probeOutcome{
				id:  prof.ID,
				res: s.probeModelCapabilities(ctx, prof.BaseURL, prof.Model, bearer),
			}
		}(i, m)
	}
	wg.Wait()

	s.modelsMu.Lock()
	changed := false
	for j, out := range results {
		for i := range s.inventory.Models {
			if s.inventory.Models[i].ID != out.id || s.inventory.Models[i].BaseURL != snapshot[j].BaseURL || s.inventory.Models[i].Model != snapshot[j].Model {
				continue
			}
			if len(out.res.AvailableModels) > 0 {
				s.inventory.Models[i].AvailableModels = out.res.AvailableModels
				changed = true
			}
			if s.inventory.Models[i].ContextWindow == nil && isAuthoritativeProbeSource(out.res.Source) && out.res.ContextWindow > 0 {
				cw := out.res.ContextWindow
				s.inventory.Models[i].ContextWindow = &cw
				changed = true
			}
			if s.inventory.Models[i].Vision == nil && out.res.Vision != nil {
				v := *out.res.Vision
				s.inventory.Models[i].Vision = &v
				changed = true
			}
			break
		}
	}
	if changed {
		if err := s.saveModelsLocked(); err != nil {
			log.Printf("warning: error saving discovered models: %v", err)
		}
	}
	s.modelsMu.Unlock()
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if r.URL.Query().Get("refresh") == "1" {
			s.refreshAllProvidersModels(r.Context())
		}
		s.modelsMu.RLock()
		activeID, models, favs := s.publicInventoryLocked()
		scoutProfID := s.inventory.ScoutProfileID
		scoutMod := s.inventory.ScoutModel
		scoutThink := normalizeThinkingLevel(s.inventory.ScoutThinkingLevel)
		stt := toPublicSTT(s.inventory.STT)
		s.modelsMu.RUnlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"active_id":            activeID,
			"scout_profile_id":     scoutProfID,
			"scout_model":          scoutMod,
			"scout_thinking_level": scoutThink,
			"models":               models,
			"favorites":            favs,
			"stt":                  stt,
		})

	case http.MethodPost:
		var req saveModelRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
		req.ID = strings.TrimSpace(req.ID)
		req.Name = strings.TrimSpace(req.Name)
		req.BaseURL = strings.TrimSpace(req.BaseURL)
		req.Model = strings.TrimSpace(req.Model)
		req.APIKey = strings.TrimSpace(req.APIKey)

		if req.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "alias (name) is required"})
			return
		}
		if req.BaseURL == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url is required"})
			return
		}
		parsedURL, err := url.Parse(req.BaseURL)
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Hostname() == "" || parsedURL.User != nil || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url must be a valid http:// or https:// URL without credentials, query parameters, or fragments"})
			return
		}
		if req.Model == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model is required"})
			return
		}
		if req.InputCostPer1M != nil && *req.InputCostPer1M < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "input_cost_per_1m cannot be negative"})
			return
		}
		if req.OutputCostPer1M != nil && *req.OutputCostPer1M < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "output_cost_per_1m cannot be negative"})
			return
		}
		if req.ContextWindow != nil && *req.ContextWindow <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "context_window must be a positive integer"})
			return
		}

		// Consultar la API para descubrir la lista completa de modelos disponibles y autodetectar contexto/visión si faltan.
		probeKey := ""
		if req.ClearAPIKey {
			req.APIKey = ""
		} else {
			probeKey = s.probeKey(r.Context(), req.ID, parsedURL, req.APIKey)
		}
		pRes := s.probeModelCapabilities(r.Context(), req.BaseURL, req.Model, probeKey)
		autoProbe := &pRes
		manualContext := req.ContextWindow != nil
		if !manualContext && isAuthoritativeProbeSource(pRes.Source) && pRes.ContextWindow > 0 {
			cw := pRes.ContextWindow
			req.ContextWindow = &cw
		}
		if req.Vision == nil && pRes.Vision != nil {
			v := *pRes.Vision
			req.Vision = &v
		}

		s.modelsMu.Lock()
		savedID := req.ID
		updated := false
		if savedID != "" {
			for i := range s.inventory.Models {
				if s.inventory.Models[i].ID == savedID {
					if !s.inventory.Models[i].acceptsOrigin(parsedURL) {
						if (s.inventory.Models[i].APIKey != "" || s.inventory.Models[i].OAuthConnected()) && req.APIKey == "" && !req.ClearAPIKey {
							s.modelsMu.Unlock()
							writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Provider origin changed. Enter a new key or clear/disconnect the previous one."})
							return
						}
						s.inventory.Models[i].AvailableModels = nil
						if s.inventory.Models[i].IsOpenAIOAuth() {
							s.inventory.Models[i].AuthMode = ""
							s.inventory.Models[i].OAuthAccessToken = ""
							s.inventory.Models[i].OAuthRefreshToken = ""
							s.inventory.Models[i].OAuthExpiresAt = 0
							s.inventory.Models[i].OAuthEarliestRefresh = 0
							s.inventory.Models[i].OAuthScope = ""
							s.inventory.Models[i].OAuthAccount = ""
						}
					}
					s.inventory.Models[i].Name = req.Name
					s.inventory.Models[i].BaseURL = req.BaseURL
					s.inventory.Models[i].Model = req.Model
					if !s.inventory.Models[i].IsOpenAIOAuth() {
						s.inventory.Models[i].APIStyle = normalizeAPIStyle(req.APIStyle)
					} else {
						s.inventory.Models[i].APIStyle = apiStyleResponses
					}
					if req.ClearAPIKey {
						s.inventory.Models[i].APIKey = ""
					} else if req.APIKey != "" {
						s.inventory.Models[i].APIKey = req.APIKey
					}
					if req.Vision != nil {
						v := *req.Vision
						s.inventory.Models[i].Vision = &v
					}
					if req.ContextWindow != nil {
						cw := *req.ContextWindow
						s.inventory.Models[i].ContextWindow = &cw
					} else if !manualContext {
						// El usuario dejó el campo vacío: limpiar override manual para usar catálogo/defecto.
						s.inventory.Models[i].ContextWindow = nil
					}
					if len(pRes.AvailableModels) > 0 {
						s.inventory.Models[i].AvailableModels = pRes.AvailableModels
					}
					s.inventory.Models[i].InputCostPer1M = req.InputCostPer1M
					s.inventory.Models[i].OutputCostPer1M = req.OutputCostPer1M
					defThink := normalizeThinkingLevel(req.DefaultThinkingLevel)
					if defThink != "" && !s.inventory.Models[i].SupportsThinkingLevel(defThink) {
						defThink = ""
					}
					s.inventory.Models[i].DefaultThinkingLevel = defThink
					updated = true
					break
				}
			}
		}
		if !updated {
			if savedID == "" {
				savedID = generateModelID(req.Name)
			}
			var visionPtr *bool
			if req.Vision != nil {
				v := *req.Vision
				visionPtr = &v
			}
			var ctxWinPtr *int
			if req.ContextWindow != nil {
				cw := *req.ContextWindow
				ctxWinPtr = &cw
			}
			prof := ModelProfile{
				ID:              savedID,
				Name:            req.Name,
				BaseURL:         req.BaseURL,
				Model:           req.Model,
				APIStyle:        normalizeAPIStyle(req.APIStyle),
				APIKey:          req.APIKey,
				Vision:          visionPtr,
				ContextWindow:   ctxWinPtr,
				AvailableModels: pRes.AvailableModels,
				InputCostPer1M:  req.InputCostPer1M,
				OutputCostPer1M: req.OutputCostPer1M,
			}
			if defThink := normalizeThinkingLevel(req.DefaultThinkingLevel); defThink != "" && prof.SupportsThinkingLevel(defThink) {
				prof.DefaultThinkingLevel = defThink
			}
			s.inventory.Models = append(s.inventory.Models, prof)
		}
		if req.Select || s.inventory.ActiveID == "" {
			s.inventory.ActiveID = savedID
		}
		if err := s.saveModelsLocked(); err != nil {
			s.modelsMu.Unlock()
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
			return
		}
		activeID, models, favs := s.publicInventoryLocked()
		s.modelsMu.Unlock()

		respPayload := map[string]any{
			"saved_id":  savedID,
			"active_id": activeID,
			"models":    models,
			"favorites": favs,
		}
		if autoProbe != nil {
			respPayload["detected"] = autoProbe
		}
		writeJSON(w, http.StatusOK, respPayload)

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) handleModelsSelect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req selectModelRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	req.Model = strings.TrimSpace(req.Model)
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}

	s.modelsMu.Lock()
	var selected *ModelProfile
	for i := range s.inventory.Models {
		if s.inventory.Models[i].ID == req.ID {
			selected = &s.inventory.Models[i]
			break
		}
	}
	if selected == nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "model not found"})
		return
	}
	s.inventory.ActiveID = selected.ID
	*selected = selected.withModel(req.Model)
	needProbe := selected.ContextWindow == nil || len(selected.AvailableModels) == 0 ||
		(isPrivateOrLocalURL(selected.BaseURL) && !modelHasDeclaredReasoning(selected.AvailableModels, selected.Model))
	probeTarget := *selected
	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
		return
	}
	s.modelsMu.Unlock()

	// Si el proveedor seleccionado no tiene lista descubierta o ventana fijada aún, intentar autodetección rápida desde la API.
	if needProbe {
		probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		bearer, _ := s.resolveProfileBearer(probeCtx, probeTarget, false)
		pRes := s.probeModelCapabilities(probeCtx, probeTarget.BaseURL, probeTarget.Model, bearer)
		cancel()
		hasUpdate := len(pRes.AvailableModels) > 0 || isAuthoritativeProbeSource(pRes.Source)
		if hasUpdate {
			s.modelsMu.Lock()
			for i := range s.inventory.Models {
				if s.inventory.Models[i].ID == probeTarget.ID && s.inventory.Models[i].BaseURL == probeTarget.BaseURL && s.inventory.Models[i].Model == probeTarget.Model {
					changed := false
					if len(pRes.AvailableModels) > 0 {
						s.inventory.Models[i].AvailableModels = pRes.AvailableModels
						changed = true
					}
					if s.inventory.Models[i].ContextWindow == nil && isAuthoritativeProbeSource(pRes.Source) && pRes.ContextWindow > 0 {
						cw := pRes.ContextWindow
						s.inventory.Models[i].ContextWindow = &cw
						changed = true
					}
					if s.inventory.Models[i].Vision == nil && pRes.Vision != nil {
						v := *pRes.Vision
						s.inventory.Models[i].Vision = &v
						changed = true
					}
					if changed {
						_ = s.saveModelsLocked()
					}
					break
				}
			}
			s.modelsMu.Unlock()
		}
	}

	s.modelsMu.RLock()
	activeID, models, favs := s.publicInventoryLocked()
	var pubSelected PublicModelProfile
	for _, m := range models {
		if m.ID == activeID {
			pubSelected = m
			break
		}
	}
	s.modelsMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"active_id": activeID,
		"active":    pubSelected,
		"models":    models,
		"favorites": favs,
	})
}

func (s *Server) handleModelsFavorite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req favoriteModelRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	req.Model = strings.TrimSpace(req.Model)
	if req.ID == "" || req.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id and model are required"})
		return
	}
	key := req.ID + "::" + req.Model

	s.modelsMu.Lock()
	exists := false
	for _, m := range s.inventory.Models {
		if m.ID == req.ID {
			exists = true
			break
		}
	}
	if !exists {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "provider not found"})
		return
	}

	idx := -1
	for i, f := range s.inventory.Favorites {
		if f == key {
			idx = i
			break
		}
	}
	wantFav := idx == -1
	if req.Favorite != nil {
		wantFav = *req.Favorite
	}
	if wantFav && idx == -1 {
		s.inventory.Favorites = append(s.inventory.Favorites, key)
	} else if !wantFav && idx >= 0 {
		s.inventory.Favorites = append(s.inventory.Favorites[:idx], s.inventory.Favorites[idx+1:]...)
	}
	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving favorites: " + err.Error()})
		return
	}
	activeID, models, favs := s.publicInventoryLocked()
	s.modelsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"key":       key,
		"favorite":  wantFav,
		"active_id": activeID,
		"models":    models,
		"favorites": favs,
	})
}

func (s *Server) handleModelsProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req probeModelRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.Model = strings.TrimSpace(req.Model)
	req.APIKey = strings.TrimSpace(req.APIKey)
	if req.BaseURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url is required to probe"})
		return
	}
	parsedURL, err := url.Parse(req.BaseURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Hostname() == "" || parsedURL.User != nil || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url must be a valid http:// or https:// URL without credentials, query parameters, or fragments"})
		return
	}

	apiKey := s.probeKey(r.Context(), req.ID, parsedURL, req.APIKey)
	res := s.probeModelCapabilities(r.Context(), req.BaseURL, req.Model, apiKey)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleModelsByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/models/"))
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid model id"})
		return
	}

	s.modelsMu.Lock()
	if len(s.inventory.Models) <= 1 {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot delete the last model in inventory"})
		return
	}
	idx := -1
	for i, m := range s.inventory.Models {
		if m.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "model not found"})
		return
	}
	s.inventory.Models = append(s.inventory.Models[:idx], s.inventory.Models[idx+1:]...)
	if s.inventory.ActiveID == id {
		s.inventory.ActiveID = s.inventory.Models[0].ID
	}
	if s.inventory.ScoutProfileID == id {
		s.inventory.ScoutProfileID = ""
		s.inventory.ScoutModel = ""
		s.inventory.ScoutThinkingLevel = ""
	}
	// Clean up orphaned favorites for the deleted provider.
	prefix := id + "::"
	keptFavs := make([]string, 0, len(s.inventory.Favorites))
	for _, f := range s.inventory.Favorites {
		if !strings.HasPrefix(f, prefix) {
			keptFavs = append(keptFavs, f)
		}
	}
	s.inventory.Favorites = keptFavs

	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
		return
	}
	activeID, models, favs := s.publicInventoryLocked()
	s.modelsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"deleted_id": id,
		"active_id":  activeID,
		"models":     models,
		"favorites":  favs,
	})
}
