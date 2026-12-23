package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResponsesAPIStreamingToolCallVisionAndUsage(t *testing.T) {
	var seenPayloads []map[string]any
	var seenRawBodies []string
	var seenHeaders []http.Header
	var mu sync.Mutex
	turn := 0

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("ruta inesperada en Responses API: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rawBytes, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("error leyendo cuerpo /v1/responses: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.Unmarshal(rawBytes, &body); err != nil {
			t.Errorf("JSON inválido hacia /v1/responses: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenPayloads = append(seenPayloads, body)
		seenRawBodies = append(seenRawBodies, string(rawBytes))
		seenHeaders = append(seenHeaders, r.Header.Clone())
		turn++
		cur := turn
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch cur {
		case 1:
			w.Header().Set(responsesTurnStateHeader, "turn_state_sticky_abc123")
			// Turno 1: razonamiento + llamada a herramienta bash por fragmentos
			fmt.Fprint(w,
				"event: response.created\ndata: {\"type\":\"response.created\"}\n\n"+
					"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"Pensando \"}\n\n"+
					"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"paso 1\"}\n\n"+
					"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_abc\",\"name\":\"bash\",\"arguments\":\"\"}}\n\n"+
					"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"delta\":\"{\\\"command\\\":\"}\n\n"+
					"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"delta\":\"\\\"echo ok\\\"}\"}\n\n"+
					"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"call_id\":\"call_abc\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo ok\\\"}\"}}\n\n"+
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":120,\"output_tokens\":30,\"total_tokens\":150,\"input_tokens_details\":{\"cached_tokens\":64}}}}\n\n",
			)
		case 2:
			// Turno 2: respuesta final de texto con visión en input
			fmt.Fprint(w,
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Listo: \"}\n\n"+
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"+
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":210,\"output_tokens\":15,\"total_tokens\":225,\"input_tokens_details\":{\"cached_tokens\":120}}}}\n\n",
			)
		default:
			// Turno 3: respuesta truncada por max_output_tokens
			fmt.Fprint(w,
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"parcial\"}\n\n"+
					"event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"input_tokens\":50,\"output_tokens\":100,\"total_tokens\":150}}}\n\n",
			)
		}
	}))
	defer provider.Close()

	s := testServer(t, provider.URL+"/v1")
	prof := ModelProfile{
		ID:       "openai-resp",
		Name:     "OpenAI Responses",
		BaseURL:  provider.URL + "/v1",
		Model:    "gpt-6.3-astra",
		APIStyle: apiStyleResponses,
		APIKey:   "sk-test",
	}

	var gotThinking, gotDelta strings.Builder
	turnCtx := withResponsesTurnState(withPromptCacheKey(context.Background(), "s_1797401234_abcd1234"))
	msgs1 := []APIMessage{
		{Role: "system", Content: "Eres Diablet."},
		{Role: "user", Content: "Prueba bash"},
	}
	r1, err := s.callLLMStream(turnCtx, prof, msgs1, 1, "ultra", false,
		func(d string) { gotDelta.WriteString(d) },
		func(th string) { gotThinking.WriteString(th) },
	)
	if err != nil {
		t.Fatalf("callLLMStream turno 1 falló: %v", err)
	}
	if r1.Thinking != "Pensando paso 1" || gotThinking.String() != "Pensando paso 1" {
		t.Fatalf("razonamiento inesperado: %q / %q", r1.Thinking, gotThinking.String())
	}
	if len(r1.ToolCalls) != 1 || r1.ToolCalls[0].ID != "call_abc" || r1.ToolCalls[0].Function.Name != "bash" || r1.ToolCalls[0].Function.Arguments != `{"command":"echo ok"}` {
		t.Fatalf("tool_calls inesperados: %+v", r1.ToolCalls)
	}
	if !r1.HasUsage || r1.PromptTokens != 120 || r1.CompletionTokens != 30 || !r1.HasCache || r1.CacheReadTokens != 64 {
		t.Fatalf("usage/caché inesperado: %+v", r1)
	}

	// Turno 2 con function_call + function_call_output + imagen multimodal (DIABLET_IMAGE:)
	msgs2 := []APIMessage{
		{Role: "system", Content: "Eres Diablet."},
		{Role: "user", Content: "Prueba bash"},
		{Role: "assistant", Content: "", ToolCalls: r1.ToolCalls},
		{Role: "tool", ToolCallID: "call_abc", Name: "bash", Content: "ok\n[exit_code: 0]"},
		{Role: "user", Content: []map[string]any{
			{"type": "text", "text": "Imagen capturada"},
			{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}},
		}},
	}
	r2, err := s.callLLMStream(withResponsesStepNote(turnCtx, "[Diablet · paso 2/100]"), prof, msgs2, 2, "", false,
		func(d string) { gotDelta.WriteString(d) }, nil,
	)
	if err != nil {
		t.Fatalf("callLLMStream turno 2 falló: %v", err)
	}
	if r2.Content != "Listo: ok" || gotDelta.String() != "Listo: ok" {
		t.Fatalf("texto turno 2 inesperado: %q", r2.Content)
	}

	// Turno 3: callLLMTextStream (sin tools, ej. /compact) + max_output_tokens
	r3, err := s.callLLMTextStream(context.Background(), prof, []APIMessage{{Role: "user", Content: "Compacta"}})
	if err != nil {
		t.Fatalf("callLLMTextStream turno 3 falló: %v", err)
	}
	if !r3.TruncatedLength || r3.Content != "parcial" {
		t.Fatalf("esperaba TruncatedLength=true y 'parcial', obtenido %+v", r3)
	}

	// Verificar payloads enviados
	mu.Lock()
	defer mu.Unlock()
	if len(seenPayloads) != 3 {
		t.Fatalf("esperaba 3 peticiones, recibidas %d", len(seenPayloads))
	}
	if seenPayloads[0]["store"] != false || seenPayloads[0]["stream"] != true {
		t.Fatalf("store=false/stream=true obligatorios: %+v", seenPayloads[0])
	}
	if _, hasInstr := seenPayloads[0]["instructions"]; hasInstr {
		t.Fatalf("system prompt debe ir como developer en input[0], no en instructions: %v", seenPayloads[0]["instructions"])
	}
	in0, _ := seenPayloads[0]["input"].([]any)
	if len(in0) < 2 {
		t.Fatalf("input turno 1 inesperado: %+v", in0)
	}
	devMsg, _ := in0[0].(map[string]any)
	devParts, _ := devMsg["content"].([]any)
	devPart0, _ := devParts[0].(map[string]any)
	if devMsg["role"] != "developer" || devPart0["type"] != "input_text" || devPart0["text"] != "Eres Diablet." {
		t.Fatalf("input[0] developer inesperado: %+v", devMsg)
	}
	reasonObj, _ := seenPayloads[0]["reasoning"].(map[string]any)
	if reasonObj["effort"] != "ultra" {
		t.Fatalf("reasoning.effort esperaba 'ultra', obtenido %+v", reasonObj)
	}
	if seenPayloads[0]["prompt_cache_key"] != "s_1797401234_abcd1234" {
		t.Fatalf("prompt_cache_key esperaba s_1797401234_abcd1234, obtenido %v", seenPayloads[0]["prompt_cache_key"])
	}
	// Los campos de enrutado deben aparecer antes que input en el JSON.
	raw0 := seenRawBodies[0]
	idxCacheKey := strings.Index(raw0, `"prompt_cache_key"`)
	idxInput := strings.Index(raw0, `"input"`)
	if idxCacheKey < 0 || idxInput < 0 || !(idxCacheKey < idxInput) {
		t.Fatalf("prompt_cache_key debe serializarse antes que input: %s", raw0)
	}
	// Cabeceras de afinidad de sesión y token x-codex-turn-state por turno.
	if seenHeaders[0].Get(responsesSessionIDHeader) != "s_1797401234_abcd1234" || seenHeaders[0].Get(responsesThreadIDHeader) != "s_1797401234_abcd1234" {
		t.Fatalf("cabeceras session-id/thread-id paso 1 inesperadas: %+v", seenHeaders[0])
	}
	if seenHeaders[0].Get(responsesTurnStateHeader) != "" {
		t.Fatalf("paso 1 no debía enviar x-codex-turn-state: %q", seenHeaders[0].Get(responsesTurnStateHeader))
	}
	if seenHeaders[1].Get(responsesTurnStateHeader) != "turn_state_sticky_abc123" {
		t.Fatalf("paso 2 debía reenviar x-codex-turn-state del paso 1, obtenido %q", seenHeaders[1].Get(responsesTurnStateHeader))
	}
	if seenHeaders[2].Get(responsesTurnStateHeader) != "" || seenHeaders[2].Get(responsesSessionIDHeader) != "" {
		t.Fatalf("turno nuevo sin contexto no debe heredar cabeceras de afinidad: %+v", seenHeaders[2])
	}
	if longKey := normalizePromptCacheKey(strings.Repeat("x", 100)); len(longKey) > maxPromptCacheKeyLen || longKey == "" {
		t.Fatalf("normalizePromptCacheKey excedió el límite de 64 chars: len=%d (%q)", len(longKey), longKey)
	}
	// Turno 2 debe convertir image_url -> input_image, tool -> function_call_output y enviar la nota efímera en instructions sin mutar input
	if seenPayloads[1]["instructions"] != "[Diablet · paso 2/100]" {
		t.Fatalf("nota efímera por paso debía ir en instructions en turno 2, obtenido %v", seenPayloads[1]["instructions"])
	}
	raw2, _ := json.Marshal(seenPayloads[1])
	s2 := string(raw2)
	for _, needle := range []string{`"type":"function_call"`, `"type":"function_call_output"`, `"type":"input_image"`, `"data:image/png;base64,iVBORw0KGgo="`} {
		if !strings.Contains(s2, needle) {
			t.Fatalf("payload turno 2 sin %s: %s", needle, s2)
		}
	}
	// Turno 3 (/compact) no debe enviar tools ni reasoning
	if _, hasTools := seenPayloads[2]["tools"]; hasTools {
		t.Fatalf("callLLMTextStream no debe enviar tools")
	}
	if _, hasReason := seenPayloads[2]["reasoning"]; hasReason {
		t.Fatalf("thinking vacío no debe enviar reasoning")
	}
}

func TestOpenAIOAuthPKCEExchangeRefreshAndDisconnect(t *testing.T) {
	var tokenCalls atomic.Int32
	var revokeCalls atomic.Int32
	var responsesCalls atomic.Int32
	var lastVerifier string
	var lastRefreshSent string
	var mu sync.Mutex

	fakeJWT := func(email string) string {
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
		pl := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":"u_1","email":%q}`, email)))
		return hdr + "." + pl + ".sig"
	}

	mockAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/api/accounts/oauth/token":
			n := tokenCalls.Add(1)
			gt := r.Form.Get("grant_type")
			mu.Lock()
			if gt == "authorization_code" {
				lastVerifier = r.Form.Get("code_verifier")
			} else if gt == "refresh_token" {
				lastRefreshSent = r.Form.Get("refresh_token")
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if gt == "authorization_code" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":          "Bearer",
					"access_token":        "at_initial_secret_1",
					"refresh_token":       "rt_initial_secret_1",
					"id_token":            fakeJWT("user@example.com"),
					"expires_in":          3600,
					"earliest_refresh_at": time.Now().Unix() - 10,
					"scope":               "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct",
					"client_id":           "oaiapp_test_999",
				})
				return
			}
			if gt == "refresh_token" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token_type":    "Bearer",
					"access_token":  fmt.Sprintf("at_refreshed_secret_%d", n),
					"refresh_token": fmt.Sprintf("rt_rotated_secret_%d", n),
					"expires_in":    3600,
					"scope":         "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct",
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/api/accounts/oauth/revoke":
			revokeCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockAuth.Close()

	mockAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/models":
			if !strings.HasPrefix(auth, "Bearer at_") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"models":[
				{"slug":"gpt-6.3-astra","display_name":"GPT-6.3-Astra","visibility":"list","context_window":272000,"input_modalities":["text","image"],"supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"ultra"},{"effort":"persistent"}]},
				{"slug":"gpt-hidden-internal","visibility":"hide","context_window":128000},
				{"slug":"gpt-6.2-sol","display_name":"GPT-6.2-Sol","visibility":"list","context_window":500000,"input_modalities":["text","image"],"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"max"}]}
			]}`)
		case "/v1/responses":
			c := responsesCalls.Add(1)
			// En la primera llamada simular 401 para probar renovación automática + reintento único
			if c == 1 && auth == "Bearer at_initial_secret_1" {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":{"message":"expired token"}}`)
				return
			}
			if !strings.HasPrefix(auth, "Bearer at_refreshed_secret_") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w,
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"oauth-ok\"}\n\n"+
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":20,\"output_tokens\":5,\"total_tokens\":25}}}\n\n",
			)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockAPI.Close()

	s := testServer(t, mockAPI.URL+"/v1")
	mux := s.routes(nil, "")
	s.oauthAuthBase = mockAuth.URL
	s.oauthAPIBase = mockAPI.URL + "/v1"

	// 1) Iniciar flujo OAuth
	reqStart := httptest.NewRequest(http.MethodPost, "/api/oauth/openai/start", strings.NewReader(`{}`))
	recStart := httptest.NewRecorder()
	mux.ServeHTTP(recStart, reqStart)
	if recStart.Code != http.StatusOK {
		t.Fatalf("start devolvió %d: %s", recStart.Code, recStart.Body.String())
	}
	var startResp struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
		DynamicReg   bool   `json:"dynamic_reg"`
	}
	_ = json.Unmarshal(recStart.Body.Bytes(), &startResp)
	if !startResp.DynamicReg || startResp.State == "" {
		t.Fatalf("startResp inesperado: %+v", startResp)
	}
	uAuth, err := url.Parse(startResp.AuthorizeURL)
	if err != nil {
		t.Fatalf("authorize_url inválida: %v", err)
	}
	if uAuth.Query().Get("client_id") != openAIDynamicClientID || uAuth.Query().Get("agent_name_hint") != "Diablet" || !strings.HasPrefix(uAuth.Query().Get("ext_agent_host_id"), "urn:uuid:") {
		t.Fatalf("parámetros de registro dinámico inválidos: %s", uAuth.RawQuery)
	}

	// 2) State manipulado debe fallar 400
	badBody, _ := json.Marshal(map[string]any{
		"callback_url": "http://127.0.0.1:1455/callback?code=c1&state=wrong&client_id=oaiapp_test_999",
	})
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/api/oauth/openai/exchange", bytes.NewReader(badBody)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("state inválido debía devolver 400, devolvió %d", recBad.Code)
	}

	// 3) Intercambio válido con callback URL
	okBody, _ := json.Marshal(map[string]any{
		"callback_url": "http://127.0.0.1:1455/callback?code=ac_live_1&state=" + url.QueryEscape(startResp.State) + "&client_id=oaiapp_test_999",
		"select":       true,
	})
	recEx := httptest.NewRecorder()
	mux.ServeHTTP(recEx, httptest.NewRequest(http.MethodPost, "/api/oauth/openai/exchange", bytes.NewReader(okBody)))
	if recEx.Code != http.StatusOK {
		t.Fatalf("exchange devolvió %d: %s", recEx.Code, recEx.Body.String())
	}
	// Ningún secreto debe filtrarse en la respuesta HTTP ni en GET /api/models
	for _, secret := range []string{"at_initial_secret_1", "rt_initial_secret_1"} {
		if strings.Contains(recEx.Body.String(), secret) {
			t.Fatalf("fuga de token OAuth en respuesta /exchange: %s", secret)
		}
	}
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	if strings.Contains(recGet.Body.String(), "at_initial_secret_1") || strings.Contains(recGet.Body.String(), "rt_initial_secret_1") {
		t.Fatalf("fuga de token OAuth en GET /api/models")
	}

	mu.Lock()
	if lastVerifier == "" || pkceS256Challenge(lastVerifier) != uAuth.Query().Get("code_challenge") {
		mu.Unlock()
		t.Fatalf("PKCE verifier/challenge no coinciden")
	}
	mu.Unlock()

	// Comprobar catálogo visible filtrado (2 modelos, oculto excluido, niveles de razonamiento conservados)
	prof, ok := s.getModelProfileByID(openAIOAuthProfileID)
	if !ok || !prof.OAuthConnected() || prof.OAuthAccount != "user@example.com" || prof.OAuthClientID != "oaiapp_test_999" {
		t.Fatalf("perfil OAuth guardado inesperadamente: %+v", prof)
	}
	if len(prof.AvailableModels) != 2 || prof.AvailableModels[0].ID != "gpt-6.3-astra" || prof.AvailableModels[1].ID != "gpt-6.2-sol" {
		t.Fatalf("catálogo descubierto inesperado: %+v", prof.AvailableModels)
	}
	if len(prof.AvailableModels[0].ReasoningLevels) != 4 || prof.AvailableModels[0].ReasoningLevels[3] != "persistent" {
		t.Fatalf("reasoning_levels inesperados: %+v", prof.AvailableModels[0].ReasoningLevels)
	}

	// 4) Llamada LLM con 401 inicial -> refresco automático + rotación + éxito en reintento
	res, err := s.callLLMStream(context.Background(), prof, []APIMessage{{Role: "user", Content: "hola"}}, 1, "low", false, nil, nil)
	if err != nil {
		t.Fatalf("callLLMStream con renovación 401 falló: %v", err)
	}
	if res.Content != "oauth-ok" {
		t.Fatalf("respuesta inesperada tras refresco: %q", res.Content)
	}
	mu.Lock()
	if lastRefreshSent != "rt_initial_secret_1" {
		mu.Unlock()
		t.Fatalf("esperaba refresh con rt_initial_secret_1, enviado %q", lastRefreshSent)
	}
	mu.Unlock()
	prof2, _ := s.getModelProfileByID(openAIOAuthProfileID)
	if !strings.HasPrefix(prof2.OAuthRefreshToken, "rt_rotated_secret_") {
		t.Fatalf("refresh_token rotado no se persistió: %q", prof2.OAuthRefreshToken)
	}

	// 5) Error 429 subscription_sharing_usage_limit_exceeded no debe reintentarse
	if _, retry := retryDelay(&apiHTTPError{StatusCode: 429, Body: `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`}, 0); retry {
		t.Fatalf("429 subscription_sharing_usage_limit_exceeded no debe reintentarse")
	}

	// 6) Desconectar revoca tokens y conserva OAuthClientID + OAuthHostID para reconexión limpia
	recDisc := httptest.NewRecorder()
	mux.ServeHTTP(recDisc, httptest.NewRequest(http.MethodPost, "/api/oauth/openai/disconnect", strings.NewReader(`{}`)))
	if recDisc.Code != http.StatusOK {
		t.Fatalf("disconnect devolvió %d: %s", recDisc.Code, recDisc.Body.String())
	}
	if revokeCalls.Load() < 2 {
		t.Fatalf("esperaba >=2 llamadas a /oauth/revoke, recibidas %d", revokeCalls.Load())
	}
	prof3, _ := s.getModelProfileByID(openAIOAuthProfileID)
	if prof3.OAuthConnected() || prof3.OAuthClientID != "oaiapp_test_999" || prof3.OAuthHostID == "" {
		t.Fatalf("estado tras disconnect inesperado: %+v", prof3)
	}

	// 7) Segundo /start reutiliza oaiapp_test_999 (ya no dynamic_agent_client)
	recStart2 := httptest.NewRecorder()
	mux.ServeHTTP(recStart2, httptest.NewRequest(http.MethodPost, "/api/oauth/openai/start", strings.NewReader(`{}`)))
	var startResp2 struct {
		AuthorizeURL string `json:"authorize_url"`
		DynamicReg   bool   `json:"dynamic_reg"`
	}
	_ = json.Unmarshal(recStart2.Body.Bytes(), &startResp2)
	uAuth2, _ := url.Parse(startResp2.AuthorizeURL)
	if startResp2.DynamicReg || uAuth2.Query().Get("client_id") != "oaiapp_test_999" || uAuth2.Query().Get("agent_name_hint") != "" {
		t.Fatalf("segundo /start debía reutilizar client_id emitido: %s", uAuth2.RawQuery)
	}

	// 8) Rutas OAuth deben exigir autenticación del operador cuando authEnabled=true
	s.authEnabled = true
	s.authToken = []byte("master-secret-token")
	for _, p := range []string{"/api/oauth/openai/start", "/api/oauth/openai/exchange", "/api/oauth/openai/disconnect"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s sin cookie debía devolver 401, devolvió %d", p, rec.Code)
		}
	}
}
