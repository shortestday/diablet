package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ---------- OAuth 2.0 PKCE oficial de OpenAI ("Sign in with ChatGPT" / dynamic_agent_client) ----------

const (
	authModeOpenAIOAuth        = "openai_oauth"
	defaultOpenAIAuthBaseURL   = "https://auth.openai.com"
	defaultOpenAIAPIBaseURL    = "https://api.openai.com/v1"
	openAIDynamicClientID      = "dynamic_agent_client"
	openAIOAuthScopes          = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	openAIOAuthDefaultRedirect = "http://127.0.0.1:1455/callback"
	openAIOAuthProfileID       = "openai-chatgpt-oauth"
	openAIOAuthPendingTTL      = 15 * time.Minute
	openAIOAuthRefreshLeeway   = 90 * time.Second
)

type pendingOAuthFlow struct {
	State        string
	CodeVerifier string
	RedirectURI  string
	ClientID     string
	HostID       string
	ProfileID    string
	CreatedAt    time.Time
}

type openAIOAuthStartRequest struct {
	ProfileID   string `json:"profile_id,omitempty"`
	RedirectURI string `json:"redirect_uri,omitempty"`
}

type openAIOAuthExchangeRequest struct {
	CallbackURL string `json:"callback_url,omitempty"`
	Code        string `json:"code,omitempty"`
	State       string `json:"state,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	Select      *bool  `json:"select,omitempty"`
}

type openAIOAuthDisconnectRequest struct {
	ID            string `json:"id,omitempty"`
	DeleteProfile bool   `json:"delete_profile,omitempty"`
}

func (m ModelProfile) IsOpenAIOAuth() bool {
	return strings.EqualFold(strings.TrimSpace(m.AuthMode), authModeOpenAIOAuth)
}

func (m ModelProfile) OAuthConnected() bool {
	return m.IsOpenAIOAuth() && (m.OAuthAccessToken != "" || m.OAuthRefreshToken != "")
}

func (s *Server) openAIAuthBaseURL() string {
	if s.oauthAuthBase != "" {
		return strings.TrimRight(s.oauthAuthBase, "/")
	}
	return defaultOpenAIAuthBaseURL
}

func (s *Server) openAIAPIBaseURL() string {
	if s.oauthAPIBase != "" {
		return strings.TrimRight(s.oauthAPIBase, "/")
	}
	return defaultOpenAIAPIBaseURL
}

func generateUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func randomBase64URL(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkceS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func isValidLoopbackRedirect(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.User != nil {
		return false
	}
	host := u.Hostname()
	return (host == "127.0.0.1" || host == "::1") && u.Port() != ""
}

// extractAccountFromIDToken lee únicamente claims públicos de presentación (email/name) del JWT id_token.
// Nunca se almacena el id_token en disco ni se usa para decisiones de autorización.
func extractAccountFromIDToken(idToken string) string {
	parts := strings.Split(strings.TrimSpace(idToken), ".")
	if len(parts) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return ""
	}
	if e := strings.TrimSpace(claims.Email); e != "" {
		return e
	}
	return strings.TrimSpace(claims.Name)
}

func (s *Server) getModelProfileByID(id string) (ModelProfile, bool) {
	s.modelsMu.RLock()
	defer s.modelsMu.RUnlock()
	for _, m := range s.inventory.Models {
		if m.ID == id {
			return m, true
		}
	}
	return ModelProfile{}, false
}

func (s *Server) cleanExpiredPendingOAuthLocked(now time.Time) {
	for k, v := range s.oauthPending {
		if now.Sub(v.CreatedAt) > openAIOAuthPendingTTL {
			delete(s.oauthPending, k)
		}
	}
	if len(s.oauthPending) > 16 {
		// Mantener acotado en RAM.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.oauthPending {
			if oldestKey == "" || v.CreatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.CreatedAt
			}
		}
		if oldestKey != "" {
			delete(s.oauthPending, oldestKey)
		}
	}
}

func (s *Server) postOAuthForm(ctx context.Context, endpoint string, form url.Values) (int, map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed map[string]any
	if len(strings.TrimSpace(string(raw))) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	if parsed == nil {
		parsed = map[string]any{"raw": strings.TrimSpace(string(raw))}
	}
	return resp.StatusCode, parsed, nil
}

func parseOAuthInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		iv, _ := n.Int64()
		return iv
	}
	return 0
}

func oauthErrorText(body map[string]any) string {
	var raw string
	if s, ok := body["error_description"].(string); ok && strings.TrimSpace(s) != "" {
		raw = strings.TrimSpace(s)
	} else if s, ok := body["error"].(string); ok && strings.TrimSpace(s) != "" {
		raw = strings.TrimSpace(s)
	} else if m, ok := body["error"].(map[string]any); ok {
		if s, ok2 := m["message"].(string); ok2 && strings.TrimSpace(s) != "" {
			raw = strings.TrimSpace(s)
		}
	} else if s, ok := body["raw"].(string); ok && strings.TrimSpace(s) != "" {
		raw = strings.TrimSpace(s)
	}
	if raw == "" {
		return "unknown OAuth server error"
	}
	return sanitizeProviderErrorText(raw)
}

func hasOAuthScope(grantedScope, required string) bool {
	for _, tok := range strings.Fields(grantedScope) {
		if tok == required {
			return true
		}
	}
	return false
}

// resolveProfileBearer devuelve el Bearer vigente para un perfil (API key o token OAuth con refresco automático).
func (s *Server) resolveProfileBearer(ctx context.Context, profile ModelProfile, forceRefresh bool) (string, error) {
	if !profile.IsOpenAIOAuth() {
		return profile.APIKey, nil
	}
	return s.ensureOpenAIOAuthAccessToken(ctx, profile.ID, forceRefresh)
}

func (s *Server) ensureOpenAIOAuthAccessToken(ctx context.Context, profileID string, forceRefresh bool) (string, error) {
	now := time.Now().Unix()

	if !forceRefresh {
		if prof, ok := s.getModelProfileByID(profileID); ok {
			if prof.OAuthAccessToken != "" && (prof.OAuthExpiresAt == 0 || now < prof.OAuthExpiresAt-int64(openAIOAuthRefreshLeeway.Seconds())) {
				return prof.OAuthAccessToken, nil
			}
			// Si OpenAI fijó earliest_refresh_at y el token aún no ha caducado, evitar refresco prematuro.
			if prof.OAuthAccessToken != "" && prof.OAuthEarliestRefresh > now && prof.OAuthExpiresAt > now+10 {
				return prof.OAuthAccessToken, nil
			}
		}
	}

	s.oauthRefreshMu.Lock()
	defer s.oauthRefreshMu.Unlock()

	now = time.Now().Unix()
	prof, ok := s.getModelProfileByID(profileID)
	if !ok {
		return "", errors.New("OpenAI OAuth profile not found")
	}
	if !forceRefresh && prof.OAuthAccessToken != "" && (prof.OAuthExpiresAt == 0 || now < prof.OAuthExpiresAt-int64(openAIOAuthRefreshLeeway.Seconds())) {
		return prof.OAuthAccessToken, nil
	}
	if prof.OAuthRefreshToken == "" {
		if prof.OAuthAccessToken != "" && !forceRefresh && (prof.OAuthExpiresAt == 0 || now < prof.OAuthExpiresAt) {
			return prof.OAuthAccessToken, nil
		}
		return "", errors.New("ChatGPT OAuth session expired or disconnected; reconnect in Model Inventory")
	}
	clientID := strings.TrimSpace(prof.OAuthClientID)
	if clientID == "" {
		return "", errors.New("missing OpenAI OAuth client_id; reconnect in Model Inventory")
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {prof.OAuthRefreshToken},
		"resource":      {s.openAIAPIBaseURL()},
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	status, body, err := s.postOAuthForm(refreshCtx, s.openAIAuthBaseURL()+"/api/accounts/oauth/token", form)
	if err != nil {
		return "", fmt.Errorf("error refreshing OpenAI OAuth token: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("OpenAI OAuth rejected token refresh (HTTP %d): %s; reconnect in Model Inventory", status, oauthErrorText(body))
	}

	newAccess, _ := body["access_token"].(string)
	if strings.TrimSpace(newAccess) == "" {
		return "", errors.New("OpenAI OAuth did not return an access_token on refresh")
	}
	newRefresh, _ := body["refresh_token"].(string)
	newScope, _ := body["scope"].(string)
	expiresIn := parseOAuthInt64(body["expires_in"])
	earliest := parseOAuthInt64(body["earliest_refresh_at"])
	var expiresAt int64
	if expiresIn > 0 {
		expiresAt = time.Now().Unix() + expiresIn
	}

	s.modelsMu.Lock()
	var saveErr error
	for i := range s.inventory.Models {
		if s.inventory.Models[i].ID == profileID && s.inventory.Models[i].IsOpenAIOAuth() {
			s.inventory.Models[i].OAuthAccessToken = newAccess
			if strings.TrimSpace(newRefresh) != "" {
				s.inventory.Models[i].OAuthRefreshToken = strings.TrimSpace(newRefresh)
			}
			if expiresAt > 0 {
				s.inventory.Models[i].OAuthExpiresAt = expiresAt
			}
			if earliest > 0 {
				s.inventory.Models[i].OAuthEarliestRefresh = earliest
			}
			if strings.TrimSpace(newScope) != "" {
				s.inventory.Models[i].OAuthScope = strings.TrimSpace(newScope)
			}
			if idTok, _ := body["id_token"].(string); idTok != "" {
				if acc := extractAccountFromIDToken(idTok); acc != "" {
					s.inventory.Models[i].OAuthAccount = acc
				}
			}
			saveErr = s.saveModelsLocked()
			break
		}
	}
	s.modelsMu.Unlock()
	if saveErr != nil {
		log.Printf("warning: failed persisting refreshed OpenAI OAuth token for %s: %v", profileID, saveErr)
	}

	return newAccess, nil
}

// ---------- Handlers HTTP OAuth OpenAI (solo operador autenticado) ----------

func (s *Server) handleOpenAIOAuthStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req openAIOAuthStartRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	}
	profileID := strings.TrimSpace(req.ProfileID)
	if profileID == "" {
		profileID = openAIOAuthProfileID
	}
	redirectURI := strings.TrimSpace(req.RedirectURI)
	if redirectURI == "" {
		redirectURI = openAIOAuthDefaultRedirect
	}
	if !isValidLoopbackRedirect(redirectURI) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "redirect_uri must be http://127.0.0.1:<port>/..."})
		return
	}

	// Reutilizar host_id y client_id persistidos si ya existía un registro previo.
	hostID := ""
	clientID := openAIDynamicClientID
	s.modelsMu.RLock()
	for _, m := range s.inventory.Models {
		if m.ID == profileID || (profileID == openAIOAuthProfileID && m.IsOpenAIOAuth()) {
			profileID = m.ID
			if m.OAuthHostID != "" {
				hostID = m.OAuthHostID
			}
			if m.OAuthClientID != "" {
				clientID = m.OAuthClientID
			}
			break
		}
	}
	s.modelsMu.RUnlock()

	if hostID == "" {
		hostID = "urn:uuid:" + generateUUIDv4()
	}

	verifier := randomBase64URL(32)
	challenge := pkceS256Challenge(verifier)
	state := randomBase64URL(24)

	now := time.Now()
	s.oauthMu.Lock()
	if s.oauthPending == nil {
		s.oauthPending = make(map[string]pendingOAuthFlow)
	}
	s.cleanExpiredPendingOAuthLocked(now)
	s.oauthPending[state] = pendingOAuthFlow{
		State:        state,
		CodeVerifier: verifier,
		RedirectURI:  redirectURI,
		ClientID:     clientID,
		HostID:       hostID,
		ProfileID:    profileID,
		CreatedAt:    now,
	}
	s.oauthMu.Unlock()

	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {openAIOAuthScopes},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {s.openAIAPIBaseURL()},
		"ext_agent_host_id":     {hostID},
	}
	if clientID == openAIDynamicClientID {
		q.Set("agent_name_hint", "Diablet")
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"authorize_url": s.openAIAuthBaseURL() + "/api/accounts/authorize?" + q.Encode(),
		"redirect_uri":  redirectURI,
		"state":         state,
		"profile_id":    profileID,
		"dynamic_reg":   clientID == openAIDynamicClientID,
	})
}

func (s *Server) handleOpenAIOAuthExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req openAIOAuthExchangeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}

	code := strings.TrimSpace(req.Code)
	state := strings.TrimSpace(req.State)
	gotClientID := strings.TrimSpace(req.ClientID)

	var parsedCB *url.URL
	if rawCB := strings.TrimSpace(req.CallbackURL); rawCB != "" {
		u, err := url.Parse(rawCB)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid callback URL"})
			return
		}
		parsedCB = u
		qs := u.Query()
		if len(qs["code"]) > 1 || len(qs["state"]) > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ambiguous callback URL with duplicate parameters"})
			return
		}
		if errCode := strings.TrimSpace(qs.Get("error")); errCode != "" {
			desc := strings.TrimSpace(qs.Get("error_description"))
			msg := errCode
			if desc != "" {
				msg += ": " + desc
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "OpenAI rejected authorization: " + sanitizeProviderErrorText(msg)})
			return
		}
		if v := strings.TrimSpace(qs.Get("code")); v != "" {
			code = v
		}
		if v := strings.TrimSpace(qs.Get("state")); v != "" {
			state = v
		}
		if v := strings.TrimSpace(qs.Get("client_id")); v != "" {
			gotClientID = v
		}
	}

	if code == "" || state == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "paste the full callback URL (must include code and state)"})
		return
	}

	// Validate and consume PKCE state (single-use, constant-time compare).
	var flow pendingOAuthFlow
	found := false
	now := time.Now()
	s.oauthMu.Lock()
	s.cleanExpiredPendingOAuthLocked(now)
	for k, v := range s.oauthPending {
		if subtle.ConstantTimeCompare([]byte(k), []byte(state)) == 1 {
			flow = v
			found = true
			delete(s.oauthPending, k)
			break
		}
	}
	s.oauthMu.Unlock()

	if !found {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or expired PKCE state; click \"Connect with ChatGPT\" to generate a new link"})
		return
	}

	if parsedCB != nil && flow.RedirectURI != "" {
		if expectedCB, err := url.Parse(flow.RedirectURI); err == nil {
			if !strings.EqualFold(parsedCB.Scheme, expectedCB.Scheme) ||
				!strings.EqualFold(parsedCB.Host, expectedCB.Host) ||
				parsedCB.Path != expectedCB.Path {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "callback URL does not match the initiated redirect_uri"})
				return
			}
		}
	}

	clientID := flow.ClientID
	if clientID == "" {
		clientID = openAIDynamicClientID
	}
	if gotClientID != "" && (clientID == openAIDynamicClientID || gotClientID == clientID) {
		clientID = gotClientID
	}

	exchangeCtx, exchangeCancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer exchangeCancel()

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"redirect_uri":  {flow.RedirectURI},
		"code_verifier": {flow.CodeVerifier},
		"resource":      {s.openAIAPIBaseURL()},
	}
	status, body, err := s.postOAuthForm(exchangeCtx, s.openAIAuthBaseURL()+"/api/accounts/oauth/token", form)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "error contacting auth.openai.com: " + err.Error()})
		return
	}
	if status != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("OpenAI rejected OAuth token exchange (HTTP %d): %s", status, oauthErrorText(body))})
		return
	}

	accessToken, _ := body["access_token"].(string)
	refreshToken, _ := body["refresh_token"].(string)
	idToken, _ := body["id_token"].(string)
	grantedScope, _ := body["scope"].(string)
	if strings.TrimSpace(accessToken) == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "OpenAI did not return an access_token"})
		return
	}
	if !hasOAuthScope(grantedScope, "chatgpt.tokens.use.direct") {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "permission \"Use your ChatGPT plan\" (chatgpt.tokens.use.direct) was not granted; re-authorize with that permission enabled"})
		return
	}

	if respCID, _ := body["client_id"].(string); strings.TrimSpace(respCID) != "" {
		clientID = strings.TrimSpace(respCID)
	}
	expiresIn := parseOAuthInt64(body["expires_in"])
	earliest := parseOAuthInt64(body["earliest_refresh_at"])
	var expiresAt int64
	if expiresIn > 0 {
		expiresAt = time.Now().Unix() + expiresIn
	}
	account := extractAccountFromIDToken(idToken)

	// Descubrir catálogo real de modelos de la suscripción ChatGPT.
	probeRes := s.probeModelCapabilities(r.Context(), s.openAIAPIBaseURL(), "", accessToken)
	defaultModel := probeRes.DetectedModel
	if defaultModel == "" && len(probeRes.AvailableModels) > 0 {
		defaultModel = probeRes.AvailableModels[0].ID
	}
	if defaultModel == "" {
		defaultModel = "gpt-6.2-sol"
	}

	zeroCost := 0.0
	selectProfile := true
	if req.Select != nil {
		selectProfile = *req.Select
	}

	s.modelsMu.Lock()
	profileID := flow.ProfileID
	if profileID == "" {
		profileID = openAIOAuthProfileID
	}
	updated := false
	for i := range s.inventory.Models {
		if s.inventory.Models[i].ID == profileID {
			m := &s.inventory.Models[i]
			m.BaseURL = s.openAIAPIBaseURL()
			m.APIStyle = apiStyleResponses
			m.AuthMode = authModeOpenAIOAuth
			m.APIKey = ""
			m.OAuthClientID = clientID
			m.OAuthHostID = flow.HostID
			m.OAuthAccessToken = accessToken
			m.OAuthRefreshToken = strings.TrimSpace(refreshToken)
			m.OAuthExpiresAt = expiresAt
			m.OAuthEarliestRefresh = earliest
			m.OAuthScope = strings.TrimSpace(grantedScope)
			m.OAuthAccount = account
			if len(probeRes.AvailableModels) > 0 {
				m.AvailableModels = probeRes.AvailableModels
				// Si el modelo guardado no está en el catálogo visible, actualizar al primero descubierto.
				inCatalog := false
				for _, dm := range probeRes.AvailableModels {
					if strings.EqualFold(dm.ID, m.Model) {
						inCatalog = true
						break
					}
				}
				if !inCatalog || m.Model == "" {
					m.Model = defaultModel
				}
			} else if m.Model == "" {
				m.Model = defaultModel
			}
			*m = m.withModel(m.Model)
			if m.InputCostPer1M == nil {
				c := zeroCost
				m.InputCostPer1M = &c
			}
			if m.OutputCostPer1M == nil {
				c := zeroCost
				m.OutputCostPer1M = &c
			}
			updated = true
			break
		}
	}
	if !updated {
		inC, outC := zeroCost, zeroCost
		prof := ModelProfile{
			ID:                   profileID,
			Name:                 "ChatGPT (OAuth)",
			BaseURL:              s.openAIAPIBaseURL(),
			Model:                defaultModel,
			APIStyle:             apiStyleResponses,
			AuthMode:             authModeOpenAIOAuth,
			OAuthClientID:        clientID,
			OAuthHostID:          flow.HostID,
			OAuthAccessToken:     accessToken,
			OAuthRefreshToken:    strings.TrimSpace(refreshToken),
			OAuthExpiresAt:       expiresAt,
			OAuthEarliestRefresh: earliest,
			OAuthScope:           strings.TrimSpace(grantedScope),
			OAuthAccount:         account,
			AvailableModels:      probeRes.AvailableModels,
			InputCostPer1M:       &inC,
			OutputCostPer1M:      &outC,
		}
		prof = prof.withModel(defaultModel)
		s.inventory.Models = append(s.inventory.Models, prof)
	}
	if selectProfile {
		s.inventory.ActiveID = profileID
	}
	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
		return
	}
	activeID, models, favs := s.publicInventoryLocked()
	s.modelsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"connected_id":     profileID,
		"oauth_account":    account,
		"discovered_count": len(probeRes.AvailableModels),
		"active_id":        activeID,
		"models":           models,
		"favorites":        favs,
	})
}

func (s *Server) handleOpenAIOAuthDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use POST"})
		return
	}
	var req openAIOAuthDisconnectRequest
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	}
	targetID := strings.TrimSpace(req.ID)

	var clientID, accessTok, refreshTok string
	s.modelsMu.RLock()
	for _, m := range s.inventory.Models {
		if (targetID != "" && m.ID == targetID) || (targetID == "" && m.IsOpenAIOAuth()) {
			targetID = m.ID
			clientID = m.OAuthClientID
			accessTok = m.OAuthAccessToken
			refreshTok = m.OAuthRefreshToken
			break
		}
	}
	s.modelsMu.RUnlock()

	if targetID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no OpenAI OAuth profile connected"})
		return
	}

	// Best-effort revocation on auth.openai.com before clearing disk state.
	if clientID != "" {
		revCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		for _, tok := range []string{refreshTok, accessTok} {
			if tok != "" {
				_, _, _ = s.postOAuthForm(revCtx, s.openAIAuthBaseURL()+"/api/accounts/oauth/revoke", url.Values{
					"client_id": {clientID},
					"token":     {tok},
				})
			}
		}
		cancel()
	}

	s.modelsMu.Lock()
	foundIdx := -1
	for i := range s.inventory.Models {
		if s.inventory.Models[i].ID == targetID {
			foundIdx = i
			break
		}
	}
	if foundIdx == -1 {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "profile not found"})
		return
	}

	if req.DeleteProfile && len(s.inventory.Models) > 1 {
		s.inventory.Models = append(s.inventory.Models[:foundIdx], s.inventory.Models[foundIdx+1:]...)
		if s.inventory.ActiveID == targetID {
			s.inventory.ActiveID = s.inventory.Models[0].ID
		}
		if s.inventory.ScoutProfileID == targetID {
			s.inventory.ScoutProfileID = ""
			s.inventory.ScoutModel = ""
		}
		prefix := targetID + "::"
		kept := make([]string, 0, len(s.inventory.Favorites))
		for _, f := range s.inventory.Favorites {
			if !strings.HasPrefix(f, prefix) {
				kept = append(kept, f)
			}
		}
		s.inventory.Favorites = kept
	} else {
		// Limpiar tokens pero conservar OAuthClientID y OAuthHostID para futuras reconexiones limpias.
		m := &s.inventory.Models[foundIdx]
		m.OAuthAccessToken = ""
		m.OAuthRefreshToken = ""
		m.OAuthExpiresAt = 0
		m.OAuthEarliestRefresh = 0
		m.OAuthScope = ""
		m.OAuthAccount = ""
	}

	if err := s.saveModelsLocked(); err != nil {
		s.modelsMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving MODELS_FILE: " + err.Error()})
		return
	}
	activeID, models, favs := s.publicInventoryLocked()
	s.modelsMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"disconnected_id": targetID,
		"active_id":       activeID,
		"models":          models,
		"favorites":       favs,
	})
}
