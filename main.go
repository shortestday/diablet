package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultAPIBaseURL        = "https://api.openai.com/v1"
	defaultModel             = "gpt-4o-mini"
	defaultHost              = "127.0.0.1"
	defaultPort              = "8080"
	defaultWorkspace         = "./workspace"
	defaultPromptFile        = "./prompt.txt"
	defaultIndexFile         = "./index.html"
	defaultModelsFile        = "./config/models.json"
	defaultVNCTarget         = "http://127.0.0.1:6080"
	defaultVNCPreviewURL     = "/vnc/vnc.html?autoconnect=true&resize=remote&path=vnc/websockify"
	defaultBashTimeout       = 60
	maxBashTimeout           = 3600
	backgroundPipeDrainGrace = 250 * time.Millisecond
	maxToolOutputBytes       = 64 * 1024
	maxLiveStreamBytes       = 256 * 1024
	maxUploadBytes           = 100 << 20 // 100 MiB
	maxProjectDocBytes       = 16 * 1024 // 16 KiB per AGENTS.md / DIABLET.md file
	maxToolboxIndexBytes     = 4 * 1024  // 4 KiB for .toolbox/INDEX.md
	maxCommandDocBytes       = 16 * 1024 // 16 KiB per Markdown command in .toolbox/commands/
	maxImagesPerBash         = 4
	maxImageBytes            = 5 << 20  // 5 MiB per DIABLET_IMAGE
	maxVisionTotalBytes      = 12 << 20 // 12 MiB raw image bytes (~16 MiB base64) per LLM payload
	maxVisionRecentTurns     = 2
	maxSSELineBytes          = 2 << 20  // 2 MiB max per SSE line
	maxLLMResponseBytes      = 16 << 20 // 16 MiB max accumulated text/thinking/args per LLM step
	diabletImagePrefix       = "DIABLET_IMAGE:"
	defaultSessionTitle      = "New session"
	defaultContextWindow     = 128000
	compactPrefix            = "[Compacted session summary]"
	maxSearchResults         = 50
	sessionCookieName        = "diablet_session"
	sessionCookieMaxAge      = 7776000 // 90 days
	authFailDelay            = 400 * time.Millisecond
	maxConcurrentChatRuns    = 3
	maxEmergencyRescuesTurn  = 2
)

var (
	errAlreadyRunning    = errors.New("this session already has an active turn")
	errMaxConcurrentRuns = errors.New("parallel session limit reached (max 3)")
	errNothingToCompact  = errors.New("history too small to compact")
)

// Config agrupa la configuración cargada desde variables de entorno.
type Config struct {
	Chat              chatLimits
	APIKey            string
	APIBaseURL        string
	Model             string
	Host              string
	Port              string
	WorkspaceDir      string
	WorkspaceAbs      string
	ProjectsDir       string
	ProjectsAbs       string
	PromptFile        string
	PromptIntenseFile string
	IndexFile         string
	ModelsFile        string
	ModelsFileAbs     string
	AuthTokenFile     string
	AuthTokenFileAbs  string
	DevNoAuth         bool
	PreviewURL        string
	VNCTarget         string
	PriceInputPer1M   float64
	PriceOutputPer1M  float64
	CustomPricing     bool
	AgentUID          uint32
	AgentGID          uint32
	HasAgentID        bool
	ScoutSockPath     string
	PhoenixURL        string
	PhoenixProject    string
}

// ToolCall sigue el esquema OpenAI Chat Completions.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall representa nombre y argumentos JSON de una llamada a herramienta.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// TurnMeta almacena el status footer de cada turno (tokens, coste aproximado, tiempo y ocupación de contexto).
type TurnMeta struct {
	Failed           bool    `json:"failed,omitempty"`
	CacheRead        int     `json:"cache_read_tokens,omitempty"`
	CacheInput       int     `json:"cache_input_tokens,omitempty"`
	RunID            string  `json:"run_id,omitempty"`
	PauseReason      string  `json:"pause_reason,omitempty"`
	VisionWarning    string  `json:"vision_warning,omitempty"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	EstimatedTokens  bool    `json:"estimated_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd"`
	DurationMS       int64   `json:"duration_ms"`
	Steps            int     `json:"steps"`
	BashCalls        int     `json:"bash_calls"`
	Stopped          bool    `json:"stopped,omitempty"`
	Model            string  `json:"model,omitempty"`
	ThinkingLevel    string  `json:"thinking_level,omitempty"`
	ContextTokens    int     `json:"context_tokens"`
	ContextWindow    int     `json:"context_window"`
	ContextPct       int     `json:"context_pct"`
	JSONLIndex       *int    `json:"jsonl_index,omitempty"`
}

// CompactMeta registra metadatos de una compactación de sesión.
type CompactMeta struct {
	CompactedAt      string `json:"compacted_at"`
	BackupFile       string `json:"backup_file"`
	OriginalMessages int    `json:"original_messages"`
	KeptMessages     int    `json:"kept_messages,omitempty"`
	TokensBefore     int    `json:"tokens_before"`
	TokensAfter      int    `json:"tokens_after"`
	Focus            string `json:"focus,omitempty"`
	Model            string `json:"model,omitempty"`
	Emergency        bool   `json:"emergency,omitempty"`
}

// SessionContextInfo describe la ocupación de contexto respecto al modelo activo.
type SessionContextInfo struct {
	Tokens int `json:"tokens"`
	Window int `json:"window"`
	Pct    int `json:"pct"`
}

// MediaAttachment referencia una imagen capturada por DIABLET_IMAGE: (sin base64 en JSONL).
type MediaAttachment struct {
	MediaFile    string `json:"media_file"`
	URL          string `json:"url"`
	OriginalPath string `json:"original_path,omitempty"`
	MimeType     string `json:"mime_type"`
	Size         int64  `json:"size"`
}

// HistoryMessage es el registro persistido en cada <session_id>.jsonl.
type HistoryMessage struct {
	InterventionID string            `json:"_intervention_id,omitempty"`
	Role           string            `json:"role"`
	Content        string            `json:"content"`
	ToolCalls      []ToolCall        `json:"tool_calls,omitempty"`
	ToolCallID     string            `json:"tool_call_id,omitempty"`
	Name           string            `json:"name,omitempty"`
	Images         []MediaAttachment `json:"images,omitempty"`
	Meta           *TurnMeta         `json:"_meta,omitempty"`
	Compact        *CompactMeta      `json:"_compact,omitempty"`
	JSONLIndex     *int              `json:"jsonl_index,omitempty"`
}

// APIMessage es la proyección limpia enviada a la API compatible con OpenAI (sin _meta).
// Content es string para mensajes normales o []map[string]any para mensajes multimodales.
type APIMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// DiscoveredModel represents an available model reported by a provider (/models, /props, or /api/show).
type DiscoveredModel struct {
	ID                 string   `json:"id"`
	ContextWindow      int      `json:"context_window,omitempty"`
	Vision             *bool    `json:"vision,omitempty"`
	ReasoningSupported *bool    `json:"reasoning_supported,omitempty"`
	ReasoningLevels    []string `json:"reasoning_levels,omitempty"`
}

// ModelProfile representa un proveedor/modelo persistido en MODELS_FILE (0600, fuera de workspace).
type ModelProfile struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	BaseURL              string            `json:"base_url"`
	Model                string            `json:"model"`
	APIStyle             string            `json:"api_style,omitempty"` // ""|"chat_completions" o "responses"
	AuthMode             string            `json:"auth_mode,omitempty"` // ""|"api_key" o "openai_oauth"
	APIKey               string            `json:"api_key,omitempty"`
	OAuthClientID        string            `json:"oauth_client_id,omitempty"`
	OAuthHostID          string            `json:"oauth_host_id,omitempty"`
	OAuthAccessToken     string            `json:"oauth_access_token,omitempty"`
	OAuthRefreshToken    string            `json:"oauth_refresh_token,omitempty"`
	OAuthExpiresAt       int64             `json:"oauth_expires_at,omitempty"`
	OAuthEarliestRefresh int64             `json:"oauth_earliest_refresh_at,omitempty"`
	OAuthScope           string            `json:"oauth_scope,omitempty"`
	OAuthAccount         string            `json:"oauth_account,omitempty"`
	Vision               *bool             `json:"vision,omitempty"`
	ContextWindow        *int              `json:"context_window,omitempty"`
	AvailableModels      []DiscoveredModel `json:"available_models,omitempty"`
	InputCostPer1M       *float64          `json:"input_cost_per_1m,omitempty"`
	OutputCostPer1M      *float64          `json:"output_cost_per_1m,omitempty"`
	DefaultThinkingLevel string            `json:"default_thinking_level,omitempty"`
}

// VisionEnabled devuelve true si el perfil admite imágenes (por defecto true si no está definido).
func (m ModelProfile) VisionEnabled() bool {
	return m.Vision == nil || *m.Vision
}

// ContextWindowTokens devuelve la ventana de contexto del modelo (manual, catálogo conocido o 128000).
func (m ModelProfile) ContextWindowTokens() int {
	if m.ContextWindow != nil && *m.ContextWindow > 0 {
		return *m.ContextWindow
	}
	if cw, ok := guessContextWindowByModel(m.Model); ok {
		return cw
	}
	return defaultContextWindow
}

// PublicModelProfile es la vista segura enviada al navegador (nunca expone api_key).
type PublicModelProfile struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name"`
	BaseURL              string            `json:"base_url"`
	Model                string            `json:"model"`
	APIStyle             string            `json:"api_style,omitempty"`
	AuthMode             string            `json:"auth_mode,omitempty"`
	HasAPIKey            bool              `json:"has_api_key"`
	OAuthConnected       bool              `json:"oauth_connected,omitempty"`
	OAuthAccount         string            `json:"oauth_account,omitempty"`
	OAuthExpiresAt       int64             `json:"oauth_expires_at,omitempty"`
	OAuthScope           string            `json:"oauth_scope,omitempty"`
	Vision               bool              `json:"vision"`
	ContextWindow        int               `json:"context_window"`
	AvailableModels      []DiscoveredModel `json:"available_models,omitempty"`
	InputCostPer1M       *float64          `json:"input_cost_per_1m,omitempty"`
	OutputCostPer1M      *float64          `json:"output_cost_per_1m,omitempty"`
	DefaultThinkingLevel string            `json:"default_thinking_level,omitempty"`
}

// ModelsInventory stores the persistent provider/model inventory, active profile, and favorites.
type ModelsInventory struct {
	ActiveID           string         `json:"active_id"`
	ScoutProfileID     string         `json:"scout_profile_id,omitempty"`
	ScoutModel         string         `json:"scout_model,omitempty"`
	ScoutThinkingLevel string         `json:"scout_thinking_level,omitempty"`
	Models             []ModelProfile `json:"models"`
	Favorites          []string       `json:"favorites,omitempty"` // "<provider_id>::<model_id>" entries
}

// ProjectInfo describe un proyecto seleccionable (Workspace base o subcarpeta de PROJECTS_DIR).
type ProjectInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	IsWorkspace bool   `json:"is_workspace,omitempty"`
	GitBranch   string `json:"git_branch,omitempty"`
}

// SessionMeta holds session metadata in /workspace/.diablet/sessions/index.json.
type SessionMeta struct {
	history *sessionHistory // Compartido por las copias en memoria, fuera de index.json.

	DeviceID      string      `json:"device_id,omitempty"`
	LastTurn      *turnStatus `json:"last_turn,omitempty"`
	Pause         *TurnMeta   `json:"pause,omitempty"`
	ProviderID    string      `json:"provider_id,omitempty"`
	Model         string      `json:"model,omitempty"`
	ID            string      `json:"id"`
	Title         string      `json:"title"`
	ProjectID     string      `json:"project_id"`
	ProjectPath   string      `json:"project_path"`
	CreatedAt     string      `json:"created_at"`
	UpdatedAt     string      `json:"updated_at"`
	ContextTokens int         `json:"context_tokens,omitempty"`
	ForkedFrom    string      `json:"forked_from,omitempty"`
	PromptMode    string      `json:"prompt_mode,omitempty"`    // "normal" (prompt.txt) | "intense" (prompt-b.txt)
	ThinkingLevel string      `json:"thinking_level,omitempty"` // "" (auto) | "low" | "high" | "max"
	NoTrace       bool        `json:"no_trace,omitempty"`
}

// El cliente puede enviar su selección para detectar una pestaña desactualizada.
func (m SessionMeta) matchesSelection(projectID, providerID, model string) bool {
	return (projectID == "" || m.ProjectID == projectID) &&
		(providerID == "" || m.ProviderID == providerID) &&
		(model == "" || m.Model == model)
}

const selectionChanged = "Project or model has changed. Reload the session before continuing."

// SessionsIndex persiste la lista de sesiones.
type SessionsIndex struct {
	Sessions []SessionMeta `json:"sessions"`
}

// ActiveRun representa la ejecución activa para poder cancelarla al instante con STOP.
type ActiveRun struct {
	deviceID      string
	pending       *intervention
	interventions map[string]bool
	closing       bool
	stream        *turnStream
	projectPath   string
	profile       ModelProfile
	sharedProject bool
	noTrace       bool
	sessionID     string
	cancel        context.CancelFunc
	pid           int
	stopped       bool
}

// Server mantiene el estado del backend Diablet.
type Server struct {
	desktop desktopBridge

	cfg        Config
	httpClient *http.Client

	modelsMu  sync.RWMutex
	inventory ModelsInventory

	sessionsMu sync.RWMutex // Índice compartido. Cada JSONL tiene su propio bloqueo.
	sessions   SessionsIndex

	gitWriter     string // Proyecto reservado para una operación Git, protegido por runMu.
	runMu         sync.Mutex
	activeRuns    map[string]*ActiveRun
	recentStreams []*turnStream

	devicesMu sync.Mutex
	devices   []*device

	authEnabled bool
	authToken   []byte

	scoutMu     sync.Mutex
	scoutActive map[string]*scoutActiveRun
	recentTasks []taskTicket
	scoutPIDs   map[int]string

	tracer           *PhoenixTracer
	bashTraceMu      sync.Mutex
	activeBashTraces map[int]traceLink

	oauthMu        sync.Mutex
	oauthPending   map[string]pendingOAuthFlow
	oauthRefreshMu sync.Mutex
	oauthAuthBase  string // Sobrescritura opcional solo para pruebas unitarias.
	oauthAPIBase   string // Sobrescritura opcional solo para pruebas unitarias.
}

type saveModelRequest struct {
	ID                   string   `json:"id,omitempty"`
	Name                 string   `json:"name"`
	BaseURL              string   `json:"base_url"`
	Model                string   `json:"model"`
	APIStyle             string   `json:"api_style,omitempty"`
	APIKey               string   `json:"api_key,omitempty"`
	ClearAPIKey          bool     `json:"clear_api_key,omitempty"`
	Vision               *bool    `json:"vision,omitempty"`
	ContextWindow        *int     `json:"context_window,omitempty"`
	InputCostPer1M       *float64 `json:"input_cost_per_1m,omitempty"`
	OutputCostPer1M      *float64 `json:"output_cost_per_1m,omitempty"`
	DefaultThinkingLevel string   `json:"default_thinking_level,omitempty"`
	Select               bool     `json:"select,omitempty"`
}

type compactSessionRequest struct {
	ProjectID  string `json:"project_id,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	Model      string `json:"model,omitempty"`
	Focus      string `json:"focus,omitempty"`
}

type forkSessionRequest struct {
	Worktree  string `json:"worktree,omitempty"`
	UpToIndex *int   `json:"up_to_index"`
	Title     string `json:"title,omitempty"`
}

type searchResultItem struct {
	SessionID     string `json:"session_id"`
	SessionTitle  string `json:"session_title"`
	ProjectID     string `json:"project_id"`
	Role          string `json:"role"` // "user", "assistant", "bash"
	JSONLIndex    int    `json:"jsonl_index"`
	Archived      bool   `json:"archived"`
	ArchiveFile   string `json:"archive_file,omitempty"`
	SessionExists bool   `json:"session_exists"`
	TitleMatch    bool   `json:"title_match,omitempty"`
	UpdatedAt     string `json:"updated_at"`
	Snippet       string `json:"snippet"`
	FullText      string `json:"full_text,omitempty"`
	score         int
}

type selectModelRequest struct {
	ID    string `json:"id"`
	Model string `json:"model,omitempty"`
}

type favoriteModelRequest struct {
	ID       string `json:"id"`
	Model    string `json:"model"`
	Favorite *bool  `json:"favorite,omitempty"` // nil = alternar
}

type probeModelRequest struct {
	ID      string `json:"id,omitempty"`
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	APIKey  string `json:"api_key,omitempty"`
}

type modelProbeResult struct {
	ContextWindow   int               `json:"context_window"`
	Source          string            `json:"source"`
	Vision          *bool             `json:"vision,omitempty"`
	DetectedModel   string            `json:"detected_model,omitempty"`
	AvailableModels []DiscoveredModel `json:"available_models,omitempty"`
}

type selectScoutModelRequest struct {
	ProfileID     string  `json:"profile_id"`
	Model         string  `json:"model,omitempty"`
	ThinkingLevel *string `json:"thinking_level,omitempty"`
}

type createProjectRequest struct {
	Name string `json:"name"`
}

type createSessionRequest struct {
	deviceID      string
	ProviderID    string `json:"provider_id,omitempty"`
	Model         string `json:"model,omitempty"`
	ProjectID     string `json:"project_id,omitempty"`
	Title         string `json:"title,omitempty"`
	PromptMode    string `json:"prompt_mode,omitempty"`
	ThinkingLevel string `json:"thinking_level,omitempty"`
	NoTrace       bool   `json:"no_trace,omitempty"`
}

type patchSessionRequest struct {
	ProviderID    *string `json:"provider_id,omitempty"`
	Model         *string `json:"model,omitempty"`
	Title         *string `json:"title,omitempty"`
	ProjectID     *string `json:"project_id,omitempty"`
	PromptMode    *string `json:"prompt_mode,omitempty"`
	ThinkingLevel *string `json:"thinking_level,omitempty"`
	NoTrace       *bool   `json:"no_trace,omitempty"`
}

type chatRequest struct {
	RunID         string   `json:"run_id,omitempty"`
	ContinueFrom  string   `json:"continue_from,omitempty"`
	ProviderID    string   `json:"provider_id,omitempty"`
	Model         string   `json:"model,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	ProjectID     string   `json:"project_id,omitempty"`
	Message       string   `json:"message"`
	Attachments   []string `json:"attachments,omitempty"`
	PromptMode    string   `json:"prompt_mode,omitempty"`
	ThinkingLevel string   `json:"thinking_level,omitempty"`
	NoTrace       *bool    `json:"no_trace,omitempty"`
}

type uploadedFile struct {
	Name          string `json:"name"`
	Path          string `json:"path"`
	AbsPath       string `json:"abs_path"`
	WorkspacePath string `json:"workspace_path"`
	Size          int64  `json:"size"`
}

type bashArgs struct {
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type bashResult struct {
	ImageRefs      string
	Output         string
	ExitCode       int
	DurationMS     int64
	TimedOut       bool
	Killed         bool
	TruncatedBytes int
}

type llmStreamResult struct {
	HasCache         bool
	TruncatedLength  bool
	retried          bool
	partial          bool
	Content          string
	Thinking         string
	ToolCalls        []ToolCall
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	CacheReadTokens  int
	HasUsage         bool
}

func loadConfig() (Config, error) {
	cfg := Config{
		APIKey:        strings.TrimSpace(os.Getenv("API_KEY")),
		APIBaseURL:    strings.TrimSpace(os.Getenv("API_BASE_URL")),
		Model:         strings.TrimSpace(os.Getenv("MODEL")),
		Host:          strings.TrimSpace(os.Getenv("HOST")),
		Port:          strings.TrimSpace(os.Getenv("PORT")),
		WorkspaceDir:  strings.TrimSpace(os.Getenv("WORKSPACE_DIR")),
		ProjectsDir:   strings.TrimSpace(os.Getenv("PROJECTS_DIR")),
		PromptFile:    strings.TrimSpace(os.Getenv("PROMPT_FILE")),
		IndexFile:     strings.TrimSpace(os.Getenv("INDEX_FILE")),
		ModelsFile:    strings.TrimSpace(os.Getenv("MODELS_FILE")),
		AuthTokenFile: strings.TrimSpace(os.Getenv("AUTH_TOKEN_FILE")),
		DevNoAuth:     strings.TrimSpace(os.Getenv("DIABLET_DEV_NO_AUTH")) == "1",
		PreviewURL:    strings.TrimSpace(os.Getenv("PREVIEW_URL")),
		VNCTarget:     strings.TrimSpace(os.Getenv("VNC_TARGET")),
	}
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = defaultAPIBaseURL
	}
	if cfg.Model == "" {
		cfg.Model = defaultModel
	}
	if cfg.Host == "" {
		cfg.Host = defaultHost
	}
	if cfg.Port == "" {
		cfg.Port = defaultPort
	}
	if cfg.WorkspaceDir == "" {
		cfg.WorkspaceDir = defaultWorkspace
	}
	if cfg.PromptFile == "" {
		cfg.PromptFile = defaultPromptFile
	}
	if cfg.IndexFile == "" {
		cfg.IndexFile = defaultIndexFile
	}
	if cfg.ModelsFile == "" {
		cfg.ModelsFile = defaultModelsFile
	}
	if cfg.VNCTarget == "" {
		cfg.VNCTarget = defaultVNCTarget
	}

	inStr := strings.TrimSpace(os.Getenv("PRICE_INPUT_PER_1M"))
	outStr := strings.TrimSpace(os.Getenv("PRICE_OUTPUT_PER_1M"))
	if inStr != "" || outStr != "" {
		if inStr != "" {
			v, err := strconv.ParseFloat(inStr, 64)
			if err != nil {
				return cfg, fmt.Errorf("invalid PRICE_INPUT_PER_1M: %w", err)
			}
			cfg.PriceInputPer1M = v
		}
		if outStr != "" {
			v, err := strconv.ParseFloat(outStr, 64)
			if err != nil {
				return cfg, fmt.Errorf("invalid PRICE_OUTPUT_PER_1M: %w", err)
			}
			cfg.PriceOutputPer1M = v
		}
		cfg.CustomPricing = true
	}

	uidStr := strings.TrimSpace(os.Getenv("AGENT_UID"))
	gidStr := strings.TrimSpace(os.Getenv("AGENT_GID"))
	if (uidStr == "") != (gidStr == "") {
		return cfg, errors.New("AGENT_UID and AGENT_GID must either both be set or both be unset")
	}
	if uidStr != "" && gidStr != "" {
		uidVal, err := strconv.ParseUint(uidStr, 10, 32)
		if err != nil {
			return cfg, fmt.Errorf("invalid AGENT_UID: %w", err)
		}
		gidVal, err := strconv.ParseUint(gidStr, 10, 32)
		if err != nil {
			return cfg, fmt.Errorf("invalid AGENT_GID: %w", err)
		}
		if uidVal == 0 || gidVal == 0 || uidVal == 65534 || gidVal == 65534 {
			return cfg, fmt.Errorf("unsafe AGENT_UID/AGENT_GID (%d:%d): must be positive and non-reserved", uidVal, gidVal)
		}
		cfg.AgentUID = uint32(uidVal)
		cfg.AgentGID = uint32(gidVal)
		cfg.HasAgentID = true
	} else if os.Geteuid() == 0 {
		return cfg, errors.New("running as root requires valid non-zero AGENT_UID and AGENT_GID")
	}

	wsAbs, err := filepath.Abs(cfg.WorkspaceDir)
	if err != nil {
		return cfg, fmt.Errorf("could not resolve WORKSPACE_DIR: %w", err)
	}
	cfg.WorkspaceAbs = wsAbs

	if cfg.ProjectsDir != "" {
		projAbs, err := filepath.Abs(cfg.ProjectsDir)
		if err != nil {
			return cfg, fmt.Errorf("could not resolve PROJECTS_DIR: %w", err)
		}
		cfg.ProjectsAbs = projAbs
	}

	modelsAbs, err := filepath.Abs(cfg.ModelsFile)
	if err != nil {
		return cfg, fmt.Errorf("could not resolve MODELS_FILE: %w", err)
	}
	cfg.ModelsFileAbs = modelsAbs

	if cfg.AuthTokenFile == "" {
		if _, err := os.Stat("/config/auth.token"); err == nil || cfg.ModelsFile == "/config/models.json" {
			cfg.AuthTokenFile = "/config/auth.token"
		} else {
			cfg.AuthTokenFile = filepath.Join(filepath.Dir(cfg.ModelsFileAbs), "auth.token")
		}
	}
	authAbs, err := filepath.Abs(cfg.AuthTokenFile)
	if err != nil {
		return cfg, fmt.Errorf("could not resolve AUTH_TOKEN_FILE: %w", err)
	}
	cfg.AuthTokenFileAbs = authAbs

	cfg.ScoutSockPath = strings.TrimSpace(os.Getenv("SCOUT_SOCK"))
	if cfg.ScoutSockPath == "" {
		cfg.ScoutSockPath = defaultScoutSockPath
	}

	cfg.PhoenixURL = strings.TrimSpace(os.Getenv("PHOENIX_URL"))
	cfg.PhoenixProject = strings.TrimSpace(os.Getenv("PHOENIX_PROJECT"))
	if cfg.PhoenixProject == "" {
		cfg.PhoenixProject = defaultPhoenixProject
	}

	cfg.PromptIntenseFile = strings.TrimSpace(os.Getenv("PROMPT_INTENSE_FILE"))
	if cfg.PromptIntenseFile == "" {
		cfg.PromptIntenseFile = filepath.Join(filepath.Dir(cfg.PromptFile), "prompt-b.txt")
	}

	cfg.Chat, err = loadChatLimits()
	return cfg, err
}

func (s *Server) dropPrivilegesEnabled() bool {
	return os.Geteuid() == 0 && s.cfg.HasAgentID
}

func (s *Server) chownAgent(path string) {
	if !s.dropPrivilegesEnabled() {
		return
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = os.Chown(path, int(s.cfg.AgentUID), int(s.cfg.AgentGID))
}

func (s *Server) chownFileAgent(f *os.File) {
	if !s.dropPrivilegesEnabled() || f == nil {
		return
	}
	_ = f.Chown(int(s.cfg.AgentUID), int(s.cfg.AgentGID))
}

func (s *Server) ensureWorkspace() error {
	for _, protected := range []string{
		s.cfg.WorkspaceAbs,
		filepath.Join(s.cfg.WorkspaceAbs, ".diablet"),
		s.sessionsDir(),
		filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "scouts"),
	} {
		if info, err := os.Lstat(protected); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlinked protected directory %s", protected)
		}
	}
	rootDirs := []struct {
		path string
		mode os.FileMode
	}{
		{s.cfg.WorkspaceAbs, 0o755},
		{filepath.Join(s.cfg.WorkspaceAbs, ".diablet"), 0o755},
		{s.sessionsDir(), 0o755},
		{filepath.Join(s.sessionsDir(), "archive"), 0o755},
		{filepath.Join(s.sessionsDir(), "state"), 0o700},
		{filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "scouts"), 0o755},
	}
	for _, d := range rootDirs {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			return fmt.Errorf("creating %s: %w", d.path, err)
		}
		if s.dropPrivilegesEnabled() {
			if err := os.Chmod(d.path, d.mode); err != nil {
				return fmt.Errorf("chmod %s: %w", d.path, err)
			}
		}
	}
	agentDirs := []string{
		filepath.Join(s.cfg.WorkspaceAbs, "work"),
		filepath.Join(s.cfg.WorkspaceAbs, "uploads"),
		filepath.Join(s.cfg.WorkspaceAbs, ".toolbox"),
		filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "memory"),
		filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "checkpoints"),
		filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "outputs"),
		filepath.Join(s.cfg.WorkspaceAbs, ".diablet", "media"),
	}
	for _, d := range agentDirs {
		if info, err := os.Lstat(d); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlinked workspace directory %s", d)
		}
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", d, err)
		}
		s.chownAgent(d)
	}
	return nil
}

func newServer(cfg Config) *Server {
	if cfg.Chat.Steps == 0 {
		cfg.Chat.Steps = 100
	}
	if cfg.Chat.Idle == 0 {
		cfg.Chat.Idle = 120 * time.Second
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
	return &Server{
		cfg: cfg,
		httpClient: &http.Client{
			Transport:     transport,
			CheckRedirect: checkProviderRedirect,
			// Sin Timeout global: el streaming SSE puede durar minutos y se cancela vía context/STOP.
		},
		activeRuns:       make(map[string]*ActiveRun),
		scoutActive:      make(map[string]*scoutActiveRun),
		scoutPIDs:        make(map[int]string),
		tracer:           newPhoenixTracer(cfg.PhoenixURL, cfg.PhoenixProject, transport),
		activeBashTraces: make(map[int]traceLink),
	}
}

// ---------- Prompt del sistema + contexto de proyecto ----------

func normalizePromptMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "intense") {
		return "intense"
	}
	return "normal"
}

func normalizeThinkingLevel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func (s *Server) readPrompt() (string, error) {
	b, err := os.ReadFile(s.cfg.PromptFile)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (s *Server) readPromptForMode(mode string) (string, error) {
	if normalizePromptMode(mode) == "intense" && s.cfg.PromptIntenseFile != "" {
		if b, err := os.ReadFile(s.cfg.PromptIntenseFile); err == nil {
			if txt := strings.TrimSpace(string(b)); txt != "" {
				return txt, nil
			}
		}
	}
	return s.readPrompt()
}

// openFileUnderRoot opens a relative file under rootDir by traversing each path
// component with syscall.Openat + O_NOFOLLOW (preventing symlink escapes at any depth).
func openFileUnderRoot(rootDir string, relParts ...string) (*os.File, error) {
	if rootDir == "" || len(relParts) == 0 {
		return nil, os.ErrInvalid
	}
	for _, part := range relParts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\\x00") {
			return nil, os.ErrInvalid
		}
	}
	dirFD, err := syscall.Open(rootDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(relParts)-1; i++ {
		nextFD, err := syscall.Openat(dirFD, relParts[i], syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		_ = syscall.Close(dirFD)
		if err != nil {
			return nil, err
		}
		dirFD = nextFD
	}
	leaf := relParts[len(relParts)-1]
	leafFD, err := syscall.Openat(dirFD, leaf, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	_ = syscall.Close(dirFD)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(leafFD), filepath.Join(append([]string{rootDir}, relParts...)...)), nil
}

func (s *Server) readAgentFileUnderRoot(rootDir string, maxBytes int64, relParts ...string) (string, bool, bool) {
	f, err := openFileUnderRoot(rootDir, relParts...)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !s.agentCanReadFile(info) {
		return "", false, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", false, false
	}
	truncated := int64(len(data)) > maxBytes
	if truncated {
		data = data[:maxBytes]
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return "", false, false
	}
	return text, truncated, true
}

func (s *Server) readAgentFileCapped(path string, maxBytes int64) (string, bool, bool) {
	dir, base := filepath.Split(filepath.Clean(path))
	if dir == "" || base == "" {
		return "", false, false
	}
	return s.readAgentFileUnderRoot(filepath.Clean(dir), maxBytes, base)
}

func (s *Server) buildSystemPrompt(session SessionMeta, proj ProjectInfo) (string, error) {
	basePrompt, err := s.readPromptForMode(session.PromptMode)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString(basePrompt)
	sb.WriteString("\n\n---\n")
	sb.WriteString(fmt.Sprintf("Active project: %s (bash working directory / PROJECT_DIR: %s)\n", proj.Name, proj.Path))
	sb.WriteString(fmt.Sprintf("System workspace (WORKSPACE): %s | Uploads: %s | Toolbox: %s | Visible conversation log: %s\n",
		s.cfg.WorkspaceAbs,
		filepath.Join(s.cfg.WorkspaceAbs, "uploads"),
		filepath.Join(s.cfg.WorkspaceAbs, ".toolbox"),
		s.sessionFilePath(session.ID),
	))

	fmt.Fprintf(&sb, "Editable working memory ($DIABLET_MEMORY): %s. JSONL, one message per line. Reloaded between steps. Keep every tool_calls batch paired with its tool results.\n", s.memoryPath(session.ID))
	// Read .toolbox/INDEX.md safely anchored under WorkspaceAbs (O_NOFOLLOW per component, agent-readable, 4 KiB cap).
	if content, truncated, ok := s.readAgentFileUnderRoot(s.cfg.WorkspaceAbs, maxToolboxIndexBytes, ".toolbox", "INDEX.md"); ok {
		sb.WriteString("\n## .toolbox/INDEX.md (available reusable tools)\n")
		sb.WriteString(content)
		if truncated {
			sb.WriteString("\n[... truncated to 4 KiB ...]")
		}
		sb.WriteString("\n")
	}

	// Read AGENTS.md and/or DIABLET.md at the active project root with agent-level permissions (16 KiB cap each).
	for _, docName := range []string{"AGENTS.md", "DIABLET.md"} {
		content, truncated, ok := s.readAgentFileUnderRoot(proj.Path, maxProjectDocBytes, docName)
		if !ok {
			continue
		}
		sb.WriteString(fmt.Sprintf("\n## %s (active project root)\n", docName))
		sb.WriteString(content)
		if truncated {
			sb.WriteString("\n[... truncated to 16 KiB ...]")
		}
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

// ---------- Control de ejecuciones activas en paralelo y STOP (SIGKILL) ----------

func (s *Server) startRun(sessionID, projectPath string, profile ModelProfile) (context.Context, *ActiveRun, error) {
	if projectPath != "" {
		if realPath, err := filepath.EvalSymlinks(projectPath); err == nil {
			projectPath = realPath
		}
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if projectPath != "" && s.gitWriter == projectPath {
		return nil, nil, errors.New("a Git operation is already running on this project")
	}
	if s.activeRuns[sessionID] != nil {
		return nil, nil, errAlreadyRunning
	}
	if len(s.activeRuns) >= maxConcurrentChatRuns {
		return nil, nil, errMaxConcurrentRuns
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &ActiveRun{sessionID: sessionID, cancel: cancel, projectPath: projectPath, profile: profile}
	for _, other := range s.activeRuns {
		if projectPath != "" && other.projectPath == projectPath {
			run.sharedProject = true
			break
		}
	}
	s.activeRuns[sessionID] = run
	return ctx, run, nil
}

func (s *Server) finishRun(run *ActiveRun) {
	if run == nil {
		return
	}
	s.runMu.Lock()
	if s.activeRuns[run.sessionID] == run {
		delete(s.activeRuns, run.sessionID)
	}
	cancel := run.cancel
	s.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) isRunning() bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return len(s.activeRuns) > 0
}

func (s *Server) isSessionRunning(sessionID string) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.activeRuns[sessionID] != nil
}

func (s *Server) runningSessionIDs() []string {
	s.runMu.Lock()
	out := make([]string, 0, len(s.activeRuns))
	for id := range s.activeRuns {
		out = append(out, id)
	}
	s.runMu.Unlock()
	sort.Strings(out)
	return out
}

func (s *Server) isRunStopped(run *ActiveRun) bool {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return run.stopped
}

func (s *Server) setRunPID(run *ActiveRun, pid int) bool {
	s.runMu.Lock()
	if s.activeRuns[run.sessionID] != run || run.stopped {
		s.runMu.Unlock()
		killProcessGroup(pid)
		return false
	}
	run.pid = pid
	s.runMu.Unlock()
	return true
}

func (s *Server) clearRunPID(run *ActiveRun) {
	s.runMu.Lock()
	if s.activeRuns[run.sessionID] == run {
		run.pid = 0
	}
	s.runMu.Unlock()
}

func (s *Server) stopSessionRun(sessionID, runID string) (bool, int) {
	s.runMu.Lock()
	run := s.activeRuns[sessionID]
	if runID != "" && (run == nil || run.stream == nil || run.stream.id != runID) {
		run = nil
	}
	s.runMu.Unlock()
	return s.stopRun(run)
}

func (s *Server) stopRun(target *ActiveRun) (bool, int) {
	if target == nil {
		return false, 0
	}
	s.runMu.Lock()
	if s.activeRuns[target.sessionID] != target {
		s.runMu.Unlock()
		return false, 0
	}
	target.stopped = true
	pid := target.pid
	cancel := target.cancel
	s.runMu.Unlock()

	if pid > 0 {
		killProcessGroup(pid)
	}
	if cancel != nil {
		cancel()
	}
	return true, pid
}

// killProcessGroup mata con SIGKILL al grupo de procesos completo (bash + hijos como sleep 60).
func killProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// isolatedBashEnv construye un entorno desde cero por lista blanca.
// Nunca hereda API_KEY ni variables sensibles del proceso padre ni MODELS_FILE.
func isolatedBashEnv(workspaceAbs, projectPath string) []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	langVal := os.Getenv("LANG")
	if langVal == "" {
		langVal = "C.UTF-8"
	}
	tmpVal := os.TempDir()
	if tmpVal == "" {
		tmpVal = "/tmp"
	}
	homeVal := workspaceAbs
	if os.Geteuid() == 0 {
		if st, err := os.Stat("/home/agent"); err == nil && st.IsDir() {
			homeVal = "/home/agent"
		} else {
			homeVal = filepath.Join(workspaceAbs, "work")
		}
	}
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + homeVal,
		"PWD=" + projectPath,
		"WORKSPACE=" + workspaceAbs,
		"PROJECT_DIR=" + projectPath,
		"LANG=" + langVal,
		"TERM=xterm-256color",
		"TMPDIR=" + tmpVal,
		"SHELL=/bin/bash",
	}
	if displayVal := strings.TrimSpace(os.Getenv("DISPLAY")); displayVal != "" {
		env = append(env, "DISPLAY="+displayVal)
	}
	for _, proxyKey := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		if pv := strings.TrimSpace(os.Getenv(proxyKey)); pv != "" {
			env = append(env, proxyKey+"="+pv)
		}
	}
	if sockVal := strings.TrimSpace(os.Getenv("SCOUT_SOCK")); sockVal != "" {
		env = append(env, "SCOUT_SOCK="+sockVal)
	}
	return env
}

// Los marcadores se leen del flujo completo antes de limitar el texto para el historial.
// Acotar también las líneas parciales (logs binarios o sin saltos de línea).
type imageMarkers struct {
	line []byte
	skip bool
	refs strings.Builder
}

func (m *imageMarkers) feed(data []byte) {
	for len(data) > 0 {
		part, rest, complete := bytes.Cut(data, []byte{'\n'})
		if len(m.line)+len(part) > 8192 {
			m.skip = true
		}
		if !m.skip {
			m.line = append(m.line, part...)
		}
		if complete {
			m.finishLine()
		}
		data = rest
	}
}

func (m *imageMarkers) finishLine() {
	line := bytes.TrimSpace(m.line)
	if !m.skip && bytes.HasPrefix(line, []byte(diabletImagePrefix)) && m.refs.Len()+len(line) < maxToolOutputBytes {
		m.refs.Write(line)
		m.refs.WriteByte('\n')
	}
	m.line = m.line[:0]
	m.skip = false
}

func (s *Server) runBash(ctx context.Context, run *ActiveRun, projectPath, command string, timeoutSec int, bashTrace *traceLink, onChunk func(string)) bashResult {
	if timeoutSec <= 0 {
		timeoutSec = defaultBashTimeout
	}
	if timeoutSec > maxBashTimeout {
		timeoutSec = maxBashTimeout
	}

	if ctx.Err() != nil || s.isRunStopped(run) {
		return bashResult{
			Output:   "[Interrupted by user via STOP]",
			ExitCode: -1,
			Killed:   true,
		}
	}

	start := time.Now()
	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = projectPath
	cmd.Env = append(isolatedBashEnv(s.cfg.WorkspaceAbs, projectPath), "DIABLET_MEMORY="+s.memoryPath(run.sessionID))
	sysAttr := &syscall.SysProcAttr{Setpgid: true}
	if s.dropPrivilegesEnabled() {
		sysAttr.Credential = &syscall.Credential{
			Uid:    s.cfg.AgentUID,
			Gid:    s.cfg.AgentGID,
			Groups: []uint32{s.cfg.AgentGID},
		}
	}
	cmd.SysProcAttr = sysAttr

	pr, pw, err := os.Pipe()
	if err != nil {
		return bashResult{
			Output:     fmt.Sprintf("internal error creating pipe: %v", err),
			ExitCode:   -1,
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return bashResult{
			Output:     fmt.Sprintf("error launching bash: %v", err),
			ExitCode:   -1,
			DurationMS: time.Since(start).Milliseconds(),
		}
	}
	// Close the write end in the parent so pr gets EOF as soon as the child exits.
	_ = pw.Close()

	pid := cmd.Process.Pid
	if !s.setRunPID(run, pid) {
		_ = pr.Close()
		_ = cmd.Wait()
		return bashResult{
			Output:     "[Interrupted by user via STOP (SIGKILL)]",
			ExitCode:   -1,
			DurationMS: time.Since(start).Milliseconds(),
			Killed:     true,
		}
	}
	defer s.clearRunPID(run)
	if bashTrace != nil {
		s.registerBashTrace(pid, *bashTrace)
		defer s.unregisterBashTrace(pid)
	}

	var killMu sync.Mutex
	reaped := false
	safeKill := func() {
		killMu.Lock()
		if !reaped {
			killProcessGroup(pid)
		}
		killMu.Unlock()
	}

	var timedOut atomic.Bool
	timer := time.AfterFunc(time.Duration(timeoutSec)*time.Second, func() {
		timedOut.Store(true)
		safeKill()
	})
	defer timer.Stop()

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			safeKill()
		case <-doneCh:
		}
	}()

	var capture bashCapture
	var markers imageMarkers

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		streamedBytes := 0
		readBuf := make([]byte, 4096)
		for {
			n, rErr := pr.Read(readBuf)
			if n > 0 {
				chunk := readBuf[:n]
				markers.feed(chunk)
				capture.write(s.outputDir(), chunk)

				if onChunk != nil && streamedBytes < maxLiveStreamBytes {
					remLive := maxLiveStreamBytes - streamedBytes
					if len(chunk) <= remLive {
						onChunk(string(chunk))
						streamedBytes += len(chunk)
					} else {
						onChunk(string(chunk[:remLive]) + "\n[... live output truncated ...]\n")
						streamedBytes = maxLiveStreamBytes
					}
				}
			}
			if rErr != nil {
				break
			}
		}
	}()

	waitErr := cmd.Wait()
	killMu.Lock()
	reaped = true
	killMu.Unlock()
	timer.Stop()
	close(doneCh)

	// Si un subproceso lanzado en segundo plano (p. ej. `cd dir && nohup ... &`)
	// conserva abierto stdout/stderr tras acabar `bash -c`, drenamos brevemente y
	// cerramos el extremo de lectura para no agotar el timeout ni matar al servidor.
	drainTimer := time.NewTimer(backgroundPipeDrainGrace)
	select {
	case <-readDone:
		drainTimer.Stop()
	case <-drainTimer.C:
		_ = pr.Close()
		<-readDone
	}
	_ = pr.Close()

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	killed := s.isRunStopped(run) || ctx.Err() != nil
	if timedOut.Load() {
		killed = false
	}

	markers.finishLine()
	output, truncatedBytes := s.finishOutput(&capture)
	return bashResult{
		ImageRefs:      markers.refs.String(),
		Output:         output,
		ExitCode:       exitCode,
		DurationMS:     time.Since(start).Milliseconds(),
		TimedOut:       timedOut.Load(),
		Killed:         killed,
		TruncatedBytes: truncatedBytes,
	}
}

// ---------- Cliente LLM OpenAI-compatible (Streaming SSE) ----------

func chatCompletionsURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(b, "/chat/completions") {
		return b
	}
	return b + "/chat/completions"
}

func bashToolDefinition() []map[string]any {
	return []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "bash",
				"description": "Execute a bash command inside the active project directory in an isolated environment without access to API keys or parent credentials. Returns combined stdout and stderr along with the exit code.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "Bash command to execute.",
						},
						"timeout_seconds": map[string]any{
							"type":        "integer",
							"description": "Timeout in seconds for this command (optional, default 60, max 3600).",
						},
					},
					"required": []string{"command"},
				},
			},
		},
	}
}

// ---------- Images from bash (DIABLET_IMAGE:) & /api/media/ ----------

type apiHTTPError struct {
	RetryAfter string
	StatusCode int
	Body       string
}

func (e *apiHTTPError) Error() string {
	if e.StatusCode == http.StatusOK {
		return "Provider stream error: " + e.Body
	}
	if strings.TrimSpace(e.Body) == "" {
		return fmt.Sprintf("API returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("API returned HTTP %d: %s", e.StatusCode, e.Body)
}

var (
	reSecretBearer = regexp.MustCompile(`(?i)\b(Bearer\s+)[^\s"',;}{]+`)
	reSecretPrefix = regexp.MustCompile(`\b(sk-[A-Za-z0-9._-]{10,}|oaiapp_[A-Za-z0-9._-]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{8,})\b`)
)

// sanitizeProviderErrorText extracts safe diagnostic text from upstream HTTP/OAuth error
// responses and scrubs any echoed credentials before crossing process/SSE/trace boundaries.
func sanitizeProviderErrorText(raw string, secrets ...string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	// Prefer structured JSON error fields over arbitrary raw bodies.
	var parsed struct {
		Error            any    `json:"error"`
		ErrorDescription string `json:"error_description"`
		Message          string `json:"message"`
	}
	if err := json.Unmarshal([]byte(clean), &parsed); err == nil {
		var parts []string
		switch ev := parsed.Error.(type) {
		case string:
			if s := strings.TrimSpace(ev); s != "" {
				parts = append(parts, s)
			}
		case map[string]any:
			if c := strings.TrimSpace(fmt.Sprint(ev["code"])); c != "" && c != "<nil>" {
				parts = append(parts, c)
			}
			if t, _ := ev["type"].(string); strings.TrimSpace(t) != "" && (len(parts) == 0 || !strings.EqualFold(parts[0], strings.TrimSpace(t))) {
				parts = append(parts, strings.TrimSpace(t))
			}
			if m, _ := ev["message"].(string); strings.TrimSpace(m) != "" {
				parts = append(parts, strings.TrimSpace(m))
			}
		}
		if d := strings.TrimSpace(parsed.ErrorDescription); d != "" {
			parts = append(parts, d)
		} else if m := strings.TrimSpace(parsed.Message); m != "" && len(parts) == 0 {
			parts = append(parts, m)
		}
		if len(parts) > 0 {
			clean = strings.Join(parts, ": ")
		}
	}
	for _, sec := range secrets {
		s := strings.TrimSpace(sec)
		if len(s) >= 6 {
			clean = strings.ReplaceAll(clean, s, "[REDACTED]")
		}
	}
	clean = reSecretBearer.ReplaceAllString(clean, "${1}[REDACTED]")
	clean = reSecretPrefix.ReplaceAllString(clean, "[REDACTED]")
	if len(clean) > 512 {
		clean = clean[:512] + "…"
	}
	return strings.TrimSpace(clean)
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf bytes.Buffer
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if buf.Len()+len(frag) > maxBytes {
				return "", fmt.Errorf("provider SSE line exceeds %d byte limit", maxBytes)
			}
			buf.Write(frag)
		}
		if err != nil {
			if errors.Is(err, io.EOF) && buf.Len() > 0 {
				return buf.String(), nil
			}
			return buf.String(), err
		}
		if !isPrefix {
			return buf.String(), nil
		}
	}
}

func (s *Server) callLLMStream(
	ctx context.Context,
	profile ModelProfile,
	messages []APIMessage,
	step int,
	thinkingLevel string,
	skipStreamOptions bool,
	onDelta func(string),
	onThinking func(string),
) (llmStreamResult, error) {
	return s.callLLMStreamCore(ctx, profile, messages, step, true, thinkingLevel, skipStreamOptions, skipStreamOptions, onDelta, onThinking)
}

func (s *Server) callLLMTextStream(
	ctx context.Context,
	profile ModelProfile,
	messages []APIMessage,
) (llmStreamResult, error) {
	return s.callLLMStreamCore(ctx, profile, messages, 1, false, "", false, false, nil, nil)
}

func (s *Server) callLLMStreamCore(
	ctx context.Context,
	profile ModelProfile,
	messages []APIMessage,
	step int,
	includeTools bool,
	thinkingLevel string,
	skipStreamOptions bool,
	skipToolStream bool,
	onDelta func(string),
	onThinking func(string),
) (result llmStreamResult, streamErr error) {
	if profile.UsesResponsesAPI() {
		return s.callResponsesStreamCore(ctx, profile, messages, step, includeTools, thinkingLevel, onDelta, onThinking, false)
	}
	payload := map[string]any{
		"model":    profile.Model,
		"messages": messages,
		"stream":   true,
	}
	if level := normalizeThinkingLevel(thinkingLevel); level != "" {
		payload["reasoning_effort"] = level
	}
	if includeTools {
		payload["tools"] = bashToolDefinition()
		payload["tool_choice"] = "auto"
	}
	if !skipStreamOptions {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	// Z.ai buffers tool arguments by default. Stream them so a long write
	// can make progress under the same idle limit as a text response.
	if includeTools && !skipToolStream && profile.acceptsOrigin(&url.URL{Scheme: "https", Host: "api.z.ai"}) {
		payload["tool_stream"] = true
	}

	reqBody, err := json.Marshal(payload)
	if err != nil {
		return llmStreamResult{}, err
	}

	// Los comentarios y latidos del SSE no renuevan este plazo.
	attempt, cancel := context.WithCancelCause(ctx)
	idle := time.AfterFunc(s.cfg.Chat.Idle, func() { cancel(errLLMIdle) })
	var contentBuf, thinkingBuf strings.Builder
	tcMap := make(map[int]*ToolCall)
	defer func() {
		idle.Stop()
		if errors.Is(context.Cause(attempt), errLLMIdle) {
			streamErr = fmt.Errorf("%w for %s", errLLMIdle, s.cfg.Chat.Idle)
		}
		cancel(nil)
		if streamErr != nil && !result.partial {
			result.Content = contentBuf.String()
			result.Thinking = thinkingBuf.String()
			result.partial = result.Content != "" || result.Thinking != "" || len(tcMap) > 0
			result.ToolCalls = nil
		}
	}()
	bearer, err := s.resolveProfileBearer(attempt, profile, false)
	if err != nil {
		return llmStreamResult{}, err
	}
	endpoint := chatCompletionsURL(profile.BaseURL)
	req, err := http.NewRequestWithContext(attempt, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return llmStreamResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return llmStreamResult{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		errText := strings.TrimSpace(string(errBody))
		lowerErr := strings.ToLower(errText)
		if resp.StatusCode == http.StatusBadRequest && !skipStreamOptions && strings.Contains(lowerErr, "stream_options") {
			idle.Stop()
			cancel(nil)
			return s.callLLMStreamCore(ctx, profile, messages, step, includeTools, thinkingLevel, true, skipToolStream, onDelta, onThinking)
		}
		if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && payload["tool_stream"] != nil &&
			(strings.Contains(lowerErr, "tool_stream") || !isContextOverflowErr(&apiHTTPError{StatusCode: resp.StatusCode, Body: errText})) {
			idle.Stop()
			cancel(nil)
			return s.callLLMStreamCore(ctx, profile, messages, step, includeTools, thinkingLevel, skipStreamOptions, true, onDelta, onThinking)
		}
		safeErr := sanitizeProviderErrorText(errText, bearer, profile.APIKey, profile.OAuthAccessToken, profile.OAuthRefreshToken)
		return llmStreamResult{}, &apiHTTPError{StatusCode: resp.StatusCode, Body: safeErr, RetryAfter: resp.Header.Get("Retry-After")}
	}

	type sseChunk struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Delta        struct {
				Content          string `json:"content"`
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Index    *int   `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens        int  `json:"prompt_tokens"`
			CompletionTokens    int  `json:"completion_tokens"`
			TotalTokens         int  `json:"total_tokens"`
			CachedTokens        *int `json:"cached_tokens"`
			CacheReadInputToken *int `json:"cache_read_input_tokens"`
			PromptTokensDetails *struct {
				CachedTokens *int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}

	finished := false
	totalAccum := 0
	reader := bufio.NewReader(resp.Body)
	for {
		line, readErr := readBoundedLine(reader, maxSSELineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return result, readErr
		}
		if len(line) == 0 && readErr != nil {
			if finished {
				break
			}
			return result, fmt.Errorf("incomplete provider stream: %w", io.ErrUnexpectedEOF)
		}
		raw, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		data := strings.TrimSpace(raw)
		if !ok || data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		var chunk sseChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return result, fmt.Errorf("invalid SSE event from provider: %w", err)
		}
		if chunk.Error != nil {
			result.Content = contentBuf.String()
			result.Thinking = thinkingBuf.String()
			msg := chunk.Error.Message
			if chunk.Error.Code != nil {
				msg = strings.TrimSpace(fmt.Sprint(chunk.Error.Code, " ", msg))
			}
			if result.Content != "" || result.Thinking != "" || len(tcMap) > 0 {
				return result, fmt.Errorf("provider error after partial response: %s", msg)
			}
			if code, err := strconv.Atoi(fmt.Sprint(chunk.Error.Code)); err == nil && temporaryStatus(code) {
				return result, &apiHTTPError{StatusCode: code, Body: msg}
			}
			return result, &apiHTTPError{StatusCode: resp.StatusCode, Body: msg}
		}
		if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 || chunk.Usage.TotalTokens > 0) {
			result.PromptTokens = chunk.Usage.PromptTokens
			result.CompletionTokens = chunk.Usage.CompletionTokens
			result.TotalTokens = chunk.Usage.TotalTokens
			if result.TotalTokens == 0 {
				result.TotalTokens = result.PromptTokens + result.CompletionTokens
			}
			cached := chunk.Usage.CacheReadInputToken
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens != nil {
				cached = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			if cached == nil {
				cached = chunk.Usage.CachedTokens
			}
			if cached != nil {
				result.HasCache = true
				result.CacheReadTokens = *cached
			}
			result.HasUsage = true
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		if finished && (delta.Content != "" || len(delta.ToolCalls) > 0) {
			return result, errors.New("data received after provider finish")
		}
		switch reason := chunk.Choices[0].FinishReason; reason {
		case "stop", "tool_calls", "function_call":
			finished = true
		case "length":
			finished = true
			result.TruncatedLength = true
		case "":
		default:
			return result, fmt.Errorf("provider interrupted response (%s)", reason)
		}
		thinking := delta.ReasoningContent
		if thinking == "" {
			thinking = delta.Reasoning
		}
		if thinking != "" || delta.Content != "" {
			idle.Reset(s.cfg.Chat.Idle)
		}
		if thinking != "" {
			totalAccum += len(thinking)
			if totalAccum > maxLLMResponseBytes {
				return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
			}
			thinkingBuf.WriteString(thinking)
			if onThinking != nil {
				onThinking(thinking)
			}
		}
		if delta.Content != "" {
			totalAccum += len(delta.Content)
			if totalAccum > maxLLMResponseBytes {
				return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
			}
			contentBuf.WriteString(delta.Content)
			if onDelta != nil {
				onDelta(delta.Content)
			}
		}
		for i, tc := range delta.ToolCalls {
			idx := i
			if tc.Index != nil {
				idx = *tc.Index
			}
			entry, ok := tcMap[idx]
			if !ok {
				entry = &ToolCall{Type: "function"}
				tcMap[idx] = entry
			}
			if tc.ID != "" && entry.ID != "" && entry.ID != tc.ID {
				return result, errors.New("ambiguous tool call identifier")
			}
			if tc.ID != "" && entry.ID == "" || tc.Function.Name != "" && tc.Function.Name != entry.Function.Name || tc.Function.Arguments != "" {
				idle.Reset(s.cfg.Chat.Idle)
			}
			if tc.ID != "" {
				entry.ID = tc.ID
			}
			if tc.Type != "" {
				entry.Type = tc.Type
			}
			if tc.Function.Name != "" && entry.Function.Name != tc.Function.Name {
				entry.Function.Name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				totalAccum += len(tc.Function.Arguments)
				if totalAccum > maxLLMResponseBytes {
					return result, fmt.Errorf("provider response exceeded %d byte safety limit", maxLLMResponseBytes)
				}
				entry.Function.Arguments += tc.Function.Arguments
			}
		}
	}

	result.Content = contentBuf.String()
	result.Thinking = thinkingBuf.String()
	if result.TruncatedLength {
		if len(tcMap) > 0 {
			return result, errors.New("provider truncated response (length) mid tool call")
		}
		if strings.TrimSpace(result.Content) == "" {
			return result, errors.New("provider hit length limit (length) without producing output")
		}
		return result, nil
	}
	if len(tcMap) == 0 && result.Content == "" {
		return result, errors.New("provider ended without a response")
	}
	if len(tcMap) > 0 {
		ids := make(map[string]bool)
		indices := make([]int, 0, len(tcMap))
		for idx := range tcMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for pos, idx := range indices {
			tc := tcMap[idx]
			if tc.ID == "" {
				tc.ID = fmt.Sprintf("call_%d_%d_%s", step, pos, randomHex(4))
			}
			if ids[tc.ID] {
				return result, errors.New("provider repeated a tool call identifier")
			}
			ids[tc.ID] = true
			if tc.Type == "" {
				tc.Type = "function"
			}
			result.ToolCalls = append(result.ToolCalls, *tc)
		}
	}
	return result, nil
}

func estimateTokensFromMessages(msgs []APIMessage) int {
	chars := 0
	imageTokens := 0
	for _, m := range msgs {
		switch c := m.Content.(type) {
		case string:
			chars += len(c) + 16
		case []map[string]any:
			chars += 16
			for _, part := range c {
				if t, ok := part["text"].(string); ok {
					chars += len(t)
				}
				if part["type"] == "image_url" {
					imageTokens += 512
				}
			}
		default:
			chars += 16
		}
		for _, tc := range m.ToolCalls {
			chars += len(tc.Function.Name) + len(tc.Function.Arguments) + 16
		}
	}
	if chars == 0 && imageTokens == 0 {
		return 0
	}
	return (chars+3)/4 + imageTokens
}

func estimateTokensFromText(text string, tcs []ToolCall) int {
	chars := len(text)
	for _, tc := range tcs {
		chars += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	if chars == 0 {
		return 0
	}
	return (chars + 3) / 4
}

func (s *Server) estimateCostUSD(profile ModelProfile, promptTokens, completionTokens int) float64 {
	var inPer1M, outPer1M float64
	if profile.InputCostPer1M != nil || profile.OutputCostPer1M != nil {
		if profile.InputCostPer1M != nil {
			inPer1M = *profile.InputCostPer1M
		}
		if profile.OutputCostPer1M != nil {
			outPer1M = *profile.OutputCostPer1M
		}
	} else {
		baseLower := strings.ToLower(profile.BaseURL)
		if strings.Contains(baseLower, "127.0.0.1") || strings.Contains(baseLower, "localhost") || strings.Contains(baseLower, "host.docker.internal") {
			return 0
		}
		m := strings.ToLower(profile.Model)
		switch {
		case strings.Contains(m, "gpt-4o-mini"):
			inPer1M, outPer1M = 0.15, 0.60
		case strings.Contains(m, "gpt-4o"):
			inPer1M, outPer1M = 2.50, 10.00
		case strings.Contains(m, "gpt-4.1-nano"):
			inPer1M, outPer1M = 0.10, 0.40
		case strings.Contains(m, "gpt-4.1-mini"):
			inPer1M, outPer1M = 0.40, 1.60
		case strings.Contains(m, "gpt-4.1"):
			inPer1M, outPer1M = 2.00, 8.00
		case strings.Contains(m, "o3-mini"), strings.Contains(m, "o4-mini"):
			inPer1M, outPer1M = 1.10, 4.40
		case strings.Contains(m, "claude") && strings.Contains(m, "haiku"):
			inPer1M, outPer1M = 0.80, 4.00
		case strings.Contains(m, "claude") && strings.Contains(m, "sonnet"):
			inPer1M, outPer1M = 3.00, 15.00
		case strings.Contains(m, "claude") && strings.Contains(m, "opus"):
			inPer1M, outPer1M = 15.00, 75.00
		case strings.Contains(m, "gemini") && strings.Contains(m, "flash"):
			inPer1M, outPer1M = 0.15, 0.60
		case strings.Contains(m, "gemini") && strings.Contains(m, "pro"):
			inPer1M, outPer1M = 1.25, 10.00
		case strings.Contains(m, "deepseek") && (strings.Contains(m, "r1") || strings.Contains(m, "reasoner")):
			inPer1M, outPer1M = 0.55, 2.19
		case strings.Contains(m, "deepseek"):
			inPer1M, outPer1M = 0.27, 1.10
		case strings.Contains(m, "glm"):
			inPer1M, outPer1M = 0.50, 2.00
		default:
			inPer1M, outPer1M = 0.50, 1.50
		}
	}
	return (float64(promptTokens)/1_000_000.0)*inPer1M + (float64(completionTokens)/1_000_000.0)*outPer1M
}

// ---------- Helpers HTTP / archivos ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, mu *sync.Mutex, event string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	mu.Lock()
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
	flusher.Flush()
	mu.Unlock()
}

func sanitizeFilename(name string) string {
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	base = strings.ReplaceAll(base, "\x00", "")
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." {
		return "upload"
	}
	return base
}

func uniqueDestPath(dir, filename string) (string, string) {
	candidate := filepath.Join(dir, filename)
	if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate, filename
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	ts := time.Now().Unix()
	for i := 0; i < 1000; i++ {
		var name string
		if i == 0 {
			name = fmt.Sprintf("%s_%d%s", stem, ts, ext)
		} else {
			name = fmt.Sprintf("%s_%d_%d%s", stem, ts, i, ext)
		}
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			return p, name
		}
	}
	name := fmt.Sprintf("%s_%d%s", stem, time.Now().UnixNano(), ext)
	return filepath.Join(dir, name), name
}

// ---------- Handlers HTTP ----------

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, s.cfg.IndexFile)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	active := s.activeModelProfile()
	vncURL := defaultVNCPreviewURL
	if strings.HasPrefix(s.cfg.PreviewURL, "/vnc/") {
		vncURL = s.cfg.PreviewURL
	}
	// Nunca exponer API_KEY en ningún endpoint.
	writeJSON(w, http.StatusOK, map[string]any{
		"active_model_id":      active.ID,
		"active_model_name":    active.Name,
		"model":                active.Model,
		"context_window":       active.ContextWindowTokens(),
		"api_base_url":         active.BaseURL,
		"api_key_set":          active.APIKey != "",
		"workspace_dir":        s.cfg.WorkspaceDir,
		"projects_dir_enabled": s.cfg.ProjectsAbs != "",
		"preview_url":          s.cfg.PreviewURL,
		"vnc_url":              vncURL,
		"running":              s.isRunning(),
	})
}

// ---------- Operator Markdown Commands (.toolbox/commands/*.md, #64) ----------

type markdownCommandInfo struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

func isValidCommandName(name string) bool {
	if name == "" || len(name) > 48 || strings.EqualFold(name, "compact") {
		return false
	}
	for _, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
		if !ok {
			return false
		}
	}
	return true
}

func (s *Server) commandsDir() string {
	return filepath.Join(s.cfg.WorkspaceAbs, ".toolbox", "commands")
}

func commandSummaryLine(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		clean := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#>-* "))
		if clean == "" {
			continue
		}
		clean = strings.Join(strings.Fields(clean), " ")
		runes := []rune(clean)
		if len(runes) > 90 {
			return strings.TrimSpace(string(runes[:89])) + "…"
		}
		return clean
	}
	return "Markdown command"
}

func (s *Server) listMarkdownCommands() []markdownCommandInfo {
	dir := s.commandsDir()
	if err := safeResourceDir(dir); err != nil {
		return []markdownCommandInfo{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []markdownCommandInfo{}
	}
	out := make([]markdownCommandInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
			continue
		}
		fname := e.Name()
		if !strings.HasSuffix(strings.ToLower(fname), ".md") {
			continue
		}
		name := fname[:len(fname)-3]
		if !isValidCommandName(name) {
			continue
		}
		content, _, ok := s.readAgentFileUnderRoot(s.cfg.WorkspaceAbs, maxCommandDocBytes, ".toolbox", "commands", fname)
		if !ok {
			continue
		}
		out = append(out, markdownCommandInfo{
			Name:    strings.ToLower(name),
			Summary: commandSummaryLine(content),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// expandMarkdownCommand expands "/<name> [rest]" by reading .toolbox/commands/<name>.md
// (O_NOFOLLOW, without injecting anything into the system prompt). If missing, leaves text unchanged.
func (s *Server) expandMarkdownCommand(userText string) (string, string) {
	if !strings.HasPrefix(userText, "/") {
		return userText, ""
	}
	rest := userText[1:]
	cut := strings.IndexAny(rest, " \t\r\n")
	cmdRaw, extra := rest, ""
	if cut >= 0 {
		cmdRaw = rest[:cut]
		extra = strings.TrimSpace(rest[cut:])
	}
	cmdName := strings.ToLower(strings.TrimSpace(cmdRaw))
	if !isValidCommandName(cmdName) {
		return userText, ""
	}
	dir := s.commandsDir()
	if err := safeResourceDir(dir); err != nil {
		return userText, ""
	}
	content, _, ok := s.readAgentFileUnderRoot(s.cfg.WorkspaceAbs, maxCommandDocBytes, ".toolbox", "commands", cmdName+".md")
	if !ok {
		return userText, ""
	}
	if extra == "" {
		return content, cmdName
	}
	return content + "\n\n" + extra, cmdName
}

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"commands": s.listMarkdownCommands(),
	})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || !isValidSessionID(req.SessionID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "STOP requires a valid session_id"})
		return
	}
	stopped, pid := s.stopSessionRun(req.SessionID, req.RunID)
	if stopped {
		log.Printf("STOP executed (session=%q SIGKILL pgid=%d + HTTP cancel)", req.SessionID, pid)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stopped":    stopped,
		"session_id": req.SessionID,
		"killed_pid": pid,
	})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var req chatRequest
	device := chatDevice(r)
	if device != nil {
		if !decodeClientJSON(w, r, 4<<20, &req) {
			return
		}
		if strings.TrimSpace(req.SessionID) == "" || req.ProjectID != "" && req.ProjectID != device.Project ||
			req.Model != "" || req.ProviderID != "" || req.PromptMode != "" || req.ThinkingLevel != "" || req.ContinueFrom != "" {
			writeJSON(w, 403, map[string]string{"error": "own session and server model selection required"})
			return
		}
		req.ProjectID = device.Project
		for _, path := range req.Attachments {
			if filepath.Dir(path) != "uploads" || filepath.Clean(path) != path || !strings.HasPrefix(filepath.Base(path), device.ID+"-") {
				writeJSON(w, 403, map[string]string{"error": "attachment not allowed"})
				return
			}
		}
	} else if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}

	if req.RunID != "" && (len(req.RunID) != 32 || !isHexString(req.RunID) || strings.TrimSpace(req.SessionID) == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "run_id requires 32 hex chars and an existing session"})
		return
	}
	userText := strings.TrimSpace(req.Message)
	expandedCmd := ""
	if userText != "" && device == nil {
		userText, expandedCmd = s.expandMarkdownCommand(userText)
	}
	var cleanAttachments []string
	for _, a := range req.Attachments {
		a = strings.TrimSpace(a)
		if a != "" {
			cleanAttachments = append(cleanAttachments, a)
		}
	}
	continuing := req.ContinueFrom != ""
	if continuing && (strings.TrimSpace(req.SessionID) == "" || userText != "" || len(cleanAttachments) > 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Continue requires a session and accepts no message or attachments"})
		return
	}
	if !continuing && userText == "" && len(cleanAttachments) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message cannot be empty"})
		return
	}

	_, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "SSE streaming not supported by server"})
		return
	}

	// Resolve or create session before opening the SSE stream.
	var session SessionMeta
	sessionCreated := false
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID != "" {
		if !isValidSessionID(req.SessionID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session_id"})
			return
		}
		meta, exists := s.getSessionMeta(req.SessionID)
		if !exists || device != nil && !device.owns(meta) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		session = meta
	} else {
		meta, err := s.createSession(createSessionRequest{ProjectID: req.ProjectID, PromptMode: req.PromptMode, ThinkingLevel: req.ThinkingLevel, ProviderID: req.ProviderID, Model: req.Model})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		session = meta
		sessionCreated = true
	}

	proj, err := s.resolveProject(session.ProjectID)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Project unavailable. " + err.Error()})
		return
	}
	activeProfile, err := s.sessionProfile(session.ProviderID, session.Model)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}

	runCtx, run, err := s.startRun(session.ID, proj.Path, activeProfile)
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, errMaxConcurrentRuns) {
			status = http.StatusTooManyRequests
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	started := false
	defer func() {
		if !started {
			s.finishRun(run)
		}
	}()

	// Tras reservar el turno, comprobar también los cambios ocurridos durante el arranque.
	current, exists := s.getSessionMeta(session.ID)
	if !exists || !current.matchesSelection(session.ProjectID, session.ProviderID, session.Model) ||
		!current.matchesSelection(req.ProjectID, req.ProviderID, req.Model) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": selectionChanged})
		return
	}
	session = current
	// Dos POST simultáneos se excluyen por startRun. Tras terminar, la ventana
	// de reproducción conserva la identidad de las ejecuciones recientes.
	if req.RunID != "" && (s.findStream(session.ID, req.RunID) != nil || session.Pause != nil && req.RunID == session.Pause.RunID ||
		session.LastTurn != nil && req.RunID == session.LastTurn.ID) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "This turn was already accepted. Reconnect via GET stream."})
		return
	}
	if continuing && (session.Pause == nil || session.Pause.RunID != req.ContinueFrom) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "This pause is no longer available. Reload the session."})
		return
	}
	if req.PromptMode != "" || req.ThinkingLevel != "" || req.NoTrace != nil {
		desiredMode := normalizePromptMode(session.PromptMode)
		if req.PromptMode != "" {
			desiredMode = normalizePromptMode(req.PromptMode)
		}
		desiredThinking := normalizeThinkingLevel(session.ThinkingLevel)
		if req.ThinkingLevel != "" {
			desiredThinking = normalizeThinkingLevel(req.ThinkingLevel)
		}
		desiredNoTrace := session.NoTrace
		if req.NoTrace != nil {
			desiredNoTrace = *req.NoTrace
		}
		if normalizePromptMode(session.PromptMode) != desiredMode || normalizeThinkingLevel(session.ThinkingLevel) != desiredThinking || session.NoTrace != desiredNoTrace {
			s.sessionsMu.Lock()
			for i := range s.sessions.Sessions {
				if s.sessions.Sessions[i].ID == session.ID {
					s.sessions.Sessions[i].PromptMode = desiredMode
					s.sessions.Sessions[i].ThinkingLevel = desiredThinking
					s.sessions.Sessions[i].NoTrace = desiredNoTrace
					session.PromptMode = desiredMode
					session.ThinkingLevel = desiredThinking
					session.NoTrace = desiredNoTrace
					_ = s.saveSessionsIndexLocked()
					break
				}
			}
			s.sessionsMu.Unlock()
		}
	}

	// Construir el mensaje final del usuario incluyendo rutas accesibles desde cualquier proyecto.
	fullUserContent := userText
	if len(cleanAttachments) > 0 {
		var sb strings.Builder
		if fullUserContent != "" {
			sb.WriteString(fullUserContent)
			sb.WriteString("\n\n")
		}
		for i, att := range cleanAttachments {
			if i > 0 {
				sb.WriteString("\n")
			}
			displayPath := att
			if !filepath.IsAbs(att) && !proj.IsWorkspace {
				displayPath = filepath.Join(s.cfg.WorkspaceAbs, att)
			}
			sb.WriteString(fmt.Sprintf("[Uploaded file saved raw at: %s]", displayPath))
		}
		fullUserContent = sb.String()
	}

	userMsgIdx := -1
	historyLen := 0
	titleChanged := false
	if continuing {
		history, err := s.historySince(session.ID, 0)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Cannot continue: " + err.Error()})
			return
		}
		if len(history) == 0 {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "No history to continue."})
			return
		}
		historyLen = len(history)
	} else {
		userMsgIdx, err = s.appendSessionHistory(session.ID, HistoryMessage{Role: "user", Content: fullUserContent})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving history: " + err.Error()})
			return
		}
		historyLen = userMsgIdx + 1
		titleSeed := userText
		if expandedCmd != "" {
			titleSeed = strings.TrimSpace(req.Message)
		}
		if titleSeed == "" && len(cleanAttachments) > 0 {
			titleSeed = filepath.Base(cleanAttachments[0])
		}
		session, titleChanged = s.maybeAutoTitleSession(session.ID, titleSeed)
	}

	if req.RunID == "" {
		req.RunID = randomHex(16)
	}
	session.LastTurn, session.Pause = &turnStatus{req.RunID, "running"}, nil
	if err := s.setTurnStatus(session.ID, session.LastTurn, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "error saving turn start: " + err.Error()})
		return
	}
	st := s.attachStream(run, req.RunID, historyLen)
	if sessionCreated {
		st.emit("session_created", session)
	} else if titleChanged {
		st.emit("session_updated", session)
	}
	started = true
	s.runMu.Lock()
	run.noTrace = session.NoTrace
	if device != nil {
		run.deviceID = device.ID
	}
	s.runMu.Unlock()
	go func() {
		if device != nil {
			detach := context.AfterFunc(device.ctx, func() { s.stopRun(run) })
			defer detach()
			if device.ctx.Err() != nil {
				s.stopRun(run)
			}
		}
		s.runChat(runCtx, run, session, proj, userMsgIdx, fullUserContent, expandedCmd)
	}()
	st.serve(w, r, 0)
}

// La vida del turno depende del servidor y STOP. El POST y los GET son lectores.
func (s *Server) runChat(runCtx context.Context, run *ActiveRun, session SessionMeta, proj ProjectInfo, userMsgIdx int, fullUserContent, expandedCmd string) {
	st, activeProfile := run.stream, run.profile
	limits := s.cfg.Chat
	if limits.Duration > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, limits.Duration)
		defer cancel()
	}
	turnStart := time.Now()
	usage := TurnMeta{ContextWindow: activeProfile.ContextWindowTokens()}
	lastContextTokens := session.ContextTokens
	activeCtxWindow := activeProfile.ContextWindowTokens()

	stepsExecuted := 0
	bashCalls := 0
	lastAssistantOrToolIdx := -1

	var turnTrace *traceBatch
	if !session.NoTrace {
		turnTrace = newTraceBatch(s.tracer, nil)
	}
	turnPromptSHA := ""
	if turnTrace != nil {
		if rawPrompt, pErr := s.readPromptForMode(session.PromptMode); pErr == nil {
			turnPromptSHA = promptSHA8(rawPrompt)
		}
	}
	turnFinalOutput := ""
	turnStatusCode := "OK"
	turnStatusMsg := ""
	effectiveThinking := normalizeThinkingLevel(session.ThinkingLevel)
	thinkingLabel := effectiveThinking
	if thinkingLabel == "" {
		thinkingLabel = "auto"
	}
	defer func() {
		if turnTrace != nil {
			turnTrace.FinishAgentAndFlush(
				"diablet.turn",
				turnStart,
				time.Now(),
				session.ID,
				fullUserContent,
				turnFinalOutput,
				turnPromptSHA,
				proj.Path,
				activeProfile.Model,
				map[string]any{
					"steps":          stepsExecuted,
					"bash_calls":     bashCalls,
					"thinking_level": thinkingLabel,
				},
				turnStatusCode,
				turnStatusMsg,
			)
		}
	}()

	st.emit("turn_start", map[string]any{
		"run_id":           st.id,
		"max_steps":        limits.Steps,
		"session_id":       session.ID,
		"project_id":       proj.ID,
		"project_name":     proj.Name,
		"model_id":         activeProfile.ID,
		"model_name":       activeProfile.Name,
		"model":            activeProfile.Model,
		"thinking_level":   thinkingLabel,
		"command":          expandedCmd,
		"user_jsonl_index": userMsgIdx,
		"shared_project":   run.sharedProject,
	})

	visionWarning := ""
	warnVision := func(msg string) {
		if visionWarning != "" {
			return
		}
		visionWarning = msg
		st.emit("vision_warning", map[string]string{"message": msg})
	}

	buildMeta := func(stopped bool) TurnMeta {
		meta := usage
		meta.RunID = st.id
		meta.VisionWarning = visionWarning
		meta.DurationMS = time.Since(turnStart).Milliseconds()
		meta.Steps = stepsExecuted
		meta.BashCalls = bashCalls
		meta.Stopped = stopped
		meta.Model = activeProfile.Model
		meta.ThinkingLevel = effectiveThinking
		meta.ContextTokens = lastContextTokens
		meta.ContextPct = computeContextPct(lastContextTokens, activeCtxWindow)
		if lastAssistantOrToolIdx >= 0 {
			idxCopy := lastAssistantOrToolIdx
			meta.JSONLIndex = &idxCopy
		}
		return meta
	}

	fail := func(err error) {
		turnStatusCode, turnStatusMsg = "ERROR", err.Error()
		st.emit("error", map[string]string{"message": err.Error()})
		meta := buildMeta(false)
		meta.Failed = true
		s.finishChat(run, meta)
	}
	pause := func(reason string) {
		meta := buildMeta(false)
		meta.PauseReason = reason
		turnStatusMsg = reason
		s.finishChat(run, meta)
	}
	interrupt := func() {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && !s.isRunStopped(run) {
			pause("Time budget reached (" + limits.Duration.String() + ")")
			return
		}
		turnStatusCode, turnStatusMsg = "ERROR", "STOP"
		st.emit("stopped", map[string]string{"reason": "STOP"})
		s.finishChat(run, buildMeta(true))
	}
	visionAllowed := activeProfile.VisionEnabled()
	emergencyRescues := 0
	turnCtx := withResponsesTurnState(withPromptCacheKey(runCtx, session.ID))
	// Each step reloads the prompt, project docs, and editable working memory.
	for step := 1; ; step++ {
		if runCtx.Err() != nil || s.isRunStopped(run) {
			interrupt()
			return
		}
		if step > 1 {
			if note := s.takeIntervention(run, false); note != nil {
				idx, err := s.appendSessionHistory(session.ID, HistoryMessage{Role: "user", Content: note.Message, InterventionID: note.ID})
				if err != nil {
					st.emit("intervention_cancelled", note)
					fail(fmt.Errorf("error saving intervention: %w", err))
					return
				}
				st.emit("intervention", map[string]any{"id": note.ID, "message": note.Message, "jsonl_index": idx})
				st.checkpoint(idx + 1)
				lastAssistantOrToolIdx = -1
			}
		}
		systemPrompt, err := s.buildSystemPrompt(session, proj)
		if err != nil {
			fail(fmt.Errorf("error reading prompt.txt: %w", err))
			return
		}
		history, err := s.syncMemory(session.ID, false, st)
		if err != nil {
			fail(fmt.Errorf("error reading session history: %w", err))
			return
		}
		if !visionAllowed && visionWarning == "" {
			for _, msg := range history[recentVisionStart(history):] {
				if len(msg.Images) > 0 {
					warnVision("Vision is disabled for this model. Captures are preserved, but the model receives text only.")
					break
				}
			}
		}
		apiMsgs, usedBase64 := s.toAPIMessages(systemPrompt, history, visionAllowed)
		stepsExecuted++

		llmStart := time.Now()
		call := func() (llmStreamResult, error) {
			stepCtx := turnCtx
			if activeProfile.UsesResponsesAPI() {
				stepCtx = withResponsesStepNote(turnCtx, formatTurnMeter(apiMsgs, step, limits, buildMeta(false)))
			} else {
				meterMessages(apiMsgs, step, limits, buildMeta(false))
			}
			if err := s.captureContext(session.ID, activeProfile, step, apiMsgs); err != nil {
				return llmStreamResult{}, fmt.Errorf("saving context snapshot: %w", err)
			}
			return s.callChatStep(stepCtx, activeProfile, apiMsgs, step, effectiveThinking, st)
		}
		res, callErr := call()
		if callErr != nil && !res.partial && usedBase64 && isVisionRejectedErr(callErr) {
			warnVision("Provider rejected images. Continuing this turn with text only while preserving captures.")
			visionAllowed = false
			apiMsgs, _ = s.toAPIMessages(systemPrompt, history, false)
			res, callErr = call()
		}
		if callErr != nil && !res.partial && emergencyRescues < maxEmergencyRescuesTurn && isContextOverflowErr(callErr) {
			rescued, rErr := s.emergencyCompactMemory(runCtx, session.ID, activeProfile, systemPrompt, history, st, turnTrace)
			if rErr == nil {
				emergencyRescues++
				history = rescued
				apiMsgs, usedBase64 = s.toAPIMessages(systemPrompt, history, visionAllowed)
				lastContextTokens = estimateTokensFromMessages(apiMsgs)
				s.updateSessionContextTokens(session.ID, lastContextTokens)
				st.emit("usage", buildMeta(false))
				res, callErr = call()
				if callErr != nil && !res.partial && usedBase64 && isVisionRejectedErr(callErr) {
					warnVision("Provider rejected images. Continuing this turn with text only while preserving captures.")
					visionAllowed = false
					apiMsgs, _ = s.toAPIMessages(systemPrompt, history, false)
					res, callErr = call()
				}
			} else if rErr != nil && !errors.Is(rErr, context.Canceled) && !errors.Is(rErr, errNothingToCompact) {
				callErr = fmt.Errorf("%w (emergency rescue failed, original history preserved: %v)", callErr, rErr)
			}
		}
		llmEnd := time.Now()

		stepPrompt, stepCompletion := s.countStep(activeProfile, apiMsgs, res, &usage)
		lastContextTokens = stepPrompt
		turnTrace.RecordLLM("", llmStart, llmEnd, activeProfile.Model, step, res, stepPrompt, stepCompletion, callErr)
		s.updateSessionContextTokens(session.ID, lastContextTokens)
		st.emit("usage", buildMeta(false))

		if runCtx.Err() != nil || s.isRunStopped(run) {
			turnFinalOutput = res.Content
			if s.isRunStopped(run) && strings.TrimSpace(res.Content) != "" {
				meta := buildMeta(true)
				if idx, e := s.appendSessionHistory(session.ID, HistoryMessage{Role: "assistant", Content: res.Content + "\n\n[Stopped by user via STOP]", Meta: &meta}); e == nil {
					lastAssistantOrToolIdx = idx
				}
			}
			interrupt()
			return
		}
		if callErr != nil {
			fail(callErr)
			return
		}

		// If there are no tool calls, the turn ends here.
		if len(res.ToolCalls) == 0 {
			if res.TruncatedLength {
				const lengthNotice = "\n\n[Notice: response truncated by provider length limit (finish_reason=length). You can ask to continue.]"
				res.Content += lengthNotice
				st.emit("delta", map[string]string{"text": lengthNotice})
			}
			turnFinalOutput = res.Content
			meta := buildMeta(false)
			if savedIdx, err := s.appendSessionHistory(session.ID, HistoryMessage{
				Role:    "assistant",
				Content: res.Content,
				Meta:    &meta,
			}); err != nil {
				fail(fmt.Errorf("error saving assistant response: %w", err))
				return
			} else if savedIdx >= 0 {
				lastAssistantOrToolIdx = savedIdx
				meta = buildMeta(false)
			}
			s.finishChat(run, meta)
			return
		}

		// A provider may replay the previous batch while recovering from a failure.
		// Reject it before persisting or executing the first call.
		if res.retried || step == 1 && userMsgIdx < 0 {
			visible, err := s.readSessionHistory(session.ID)
			if err != nil {
				fail(err)
				return
			}
			if repeatedToolCall(visible, res.ToolCalls) {
				fail(errors.New("provider repeated an already executed tool call during recovery. Review history before continuing"))
				return
			}

		}
		// Persist the assistant message with tool_calls before executing bash.
		if savedIdx, err := s.appendSessionHistory(session.ID, HistoryMessage{
			Role:      "assistant",
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		}); err != nil {
			fail(fmt.Errorf("error saving tool_calls: %w", err))
			return
		} else if savedIdx >= 0 {
			lastAssistantOrToolIdx = savedIdx
		}

		// Execute each tool call and guarantee one role="tool" message per tool_call_id.
		for _, tc := range res.ToolCalls {
			saveTool := func(out string, images []MediaAttachment) bool {
				idx, err := s.appendSessionHistory(session.ID, HistoryMessage{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: out, Images: images})
				if err != nil {
					fail(fmt.Errorf("error saving tool output: %w", err))
					return false
				}
				lastAssistantOrToolIdx = idx
				return true
			}
			var args bashArgs
			var skip string
			switch {
			case s.isRunStopped(run):
				skip = "[Not executed: turn stopped by user via STOP]"
			case runCtx.Err() != nil:
				skip = "[Not executed: time budget reached]"
			case tc.Function.Name != "bash":
				skip = fmt.Sprintf("Unknown tool %q. The only available tool is bash.", tc.Function.Name)
			default:
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
					skip = fmt.Sprintf("Invalid JSON arguments for bash: %v", err)
				}
			}
			if skip != "" {
				if !saveTool(skip, nil) {
					return
				}
				continue
			}

			timeoutSec := args.TimeoutSeconds
			if timeoutSec <= 0 {
				timeoutSec = defaultBashTimeout
			}
			if timeoutSec > maxBashTimeout {
				timeoutSec = maxBashTimeout
			}

			bashCalls++
			st.emit("tool_start", map[string]any{
				"id":              tc.ID,
				"command":         args.Command,
				"timeout_seconds": timeoutSec,
			})

			bashStart := time.Now()
			var bashTraceLink *traceLink
			bashSpanID := turnTrace.NewChildSpanID()
			if bashSpanID != "" {
				bashTraceLink = &traceLink{TraceID: turnTrace.TraceID(), SpanID: bashSpanID}
			}
			bRes := s.runBash(runCtx, run, proj.Path, args.Command, timeoutSec, bashTraceLink, func(chunk string) {
				st.emit("tool_output", map[string]any{
					"id":   tc.ID,
					"text": chunk,
				})
			})
			turnTrace.RecordBash(bashSpanID, bashStart, time.Now(), args.Command, bRes)

			capturedImages := s.extractBashImages(proj.Path, bRes.ImageRefs)

			toolEndPayload := map[string]any{
				"id":              tc.ID,
				"exit_code":       bRes.ExitCode,
				"duration_ms":     bRes.DurationMS,
				"timed_out":       bRes.TimedOut,
				"killed":          bRes.Killed,
				"truncated_bytes": bRes.TruncatedBytes,
			}
			if bRes.TruncatedBytes > 0 {
				toolEndPayload["preview"] = bRes.Output
			}
			if len(capturedImages) > 0 {
				toolEndPayload["images"] = capturedImages
			}
			st.emit("tool_end", toolEndPayload)

			var statusNotes []string
			statusNotes = append(statusNotes, fmt.Sprintf("exit_code=%d", bRes.ExitCode))
			statusNotes = append(statusNotes, fmt.Sprintf("duration=%dms", bRes.DurationMS))
			if bRes.TimedOut {
				statusNotes = append(statusNotes, fmt.Sprintf("TIMED_OUT(%ds)", timeoutSec))
			}
			if bRes.Killed && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				statusNotes = append(statusNotes, "TIME_BUDGET(SIGKILL)")
			} else if bRes.Killed {
				statusNotes = append(statusNotes, "KILLED_BY_STOP(SIGKILL)")
			}
			if bRes.TruncatedBytes > 0 {
				statusNotes = append(statusNotes, fmt.Sprintf("TRUNCATED(%d bytes omitted)", bRes.TruncatedBytes))
			}
			if len(capturedImages) > 0 {
				statusNotes = append(statusNotes, fmt.Sprintf("IMAGES=%d", len(capturedImages)))
			}

			var toolOut strings.Builder
			if bRes.Output != "" {
				toolOut.WriteString(bRes.Output)
				if !strings.HasSuffix(bRes.Output, "\n") {
					toolOut.WriteString("\n")
				}
			}
			toolOut.WriteString("[" + strings.Join(statusNotes, " | ") + "]")

			if !saveTool(toolOut.String(), capturedImages) {
				return
			}
		}
		if runCtx.Err() != nil || s.isRunStopped(run) {
			interrupt()
			return
		}
		if reason := limits.reached(buildMeta(false)); reason != "" {
			pause(reason)
			return
		}
		st.checkpoint(lastAssistantOrToolIdx + 1)
	}
}

// El destino es siempre HTTP de loopback. Ni cabeceras de autenticación ni
// redirecciones ni cookies de una miniapp atraviesan la frontera del lienzo.
var previewClient = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true},
	Timeout:   30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Incluso una navegación directa debe ser inerte. El lienzo lo lee como
	// datos y solo permite scripts dentro de un iframe de origen opaco.
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost ||
		r.Header.Get("Upgrade") != "" || r.Header.Get("Service-Worker") != "" || r.Header.Get("Sec-Fetch-Dest") == "serviceworker" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.ContentLength > 4<<20 {
		http.Error(w, "request exceeds 4 MiB", http.StatusRequestEntityTooLarge)
		return
	}
	raw, path, ok := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/preview/"), "/")
	port, err := strconv.Atoi(raw)
	if !ok || err != nil || port < 1024 || port > 65535 || raw != strconv.Itoa(port) {
		http.Error(w, "invalid preview port", http.StatusBadRequest)
		return
	}
	vnc, _ := url.Parse(s.cfg.VNCTarget)
	if raw == s.cfg.Port || port == 8080 || port == 5900 || port == 6080 || port == 9222 || vnc != nil && vnc.Port() == raw {
		http.Error(w, "reserved port", http.StatusForbidden)
		return
	}
	target := "http://127.0.0.1:" + raw + "/" + path
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		http.Error(w, "invalid preview path", http.StatusBadRequest)
		return
	}
	req.URL.RawQuery = r.URL.RawQuery
	req.ContentLength = r.ContentLength
	if r.ContentLength == 0 {
		req.Body = nil
	}
	for _, name := range []string{"Accept", "Content-Type"} {
		if value := r.Header.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := previewClient.Do(req)
	if err != nil {
		http.Error(w, "Could not connect to preview app on port "+raw, http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 || resp.StatusCode == 101 {
		http.Error(w, "Preview proxy does not allow redirects or protocol upgrades", http.StatusBadGateway)
		return
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		http.Error(w, "Incomplete response or larger than 16 MiB", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func newVNCProxy(targetRaw string) (http.Handler, error) {
	targetURL, err := url.Parse(targetRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid VNC_TARGET %q: %w", targetRaw, err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(targetURL)
			r.Out.Host = targetURL.Host
			// Never forward operator auth credentials to the unprivileged graphical stack (websockify runs as agent).
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Proxy-Authorization")
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			if resp.Request != nil && strings.HasSuffix(resp.Request.URL.Path, ".html") {
				resp.Header.Set("Cache-Control", "no-store")
			}
			return nil
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("proxy /vnc/ error (%s): %v", r.URL.Path, err)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html lang="en"><body style="margin:0;padding:24px;background:#0c0e12;color:#e6ebf4;font-family:sans-serif"><h3>noVNC unavailable</h3><p>The local noVNC/websockify server (%s) is not responding yet. If running Diablet in Docker, wait a few seconds and click Reload.</p></body></html>`, targetURL.Host)
		},
	}
	return http.StripPrefix("/vnc", proxy), nil
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}
	if _, err := os.Stat(cfg.PromptFile); err != nil {
		log.Fatalf("missing %s: %v", cfg.PromptFile, err)
	}
	if _, err := os.Stat(cfg.IndexFile); err != nil {
		log.Fatalf("missing %s: %v", cfg.IndexFile, err)
	}

	vncProxy, err := newVNCProxy(cfg.VNCTarget)
	if err != nil {
		log.Fatalf("error configuring noVNC proxy: %v", err)
	}
	vncLanding := defaultVNCPreviewURL
	if strings.HasPrefix(cfg.PreviewURL, "/vnc/") {
		vncLanding = cfg.PreviewURL
	}

	srv := newServer(cfg)
	if err := srv.ensureWorkspace(); err != nil {
		log.Fatalf("error initializing workspace: %v", err)
	}
	if err := srv.initAuth(); err != nil {
		log.Fatalf("error initializing authentication: %v", err)
	}
	if err := srv.initModels(); err != nil {
		log.Fatalf("error initializing model inventory: %v", err)
	}
	go srv.refreshAllProvidersModels(context.Background())
	if err := srv.initSessions(); err != nil {
		log.Fatalf("error initializing sessions: %v", err)
	}
	active := srv.activeModelProfile()

	mux := srv.routes(vncProxy, vncLanding)

	unixSrv, unixLn, err := srv.startScoutUnixSocket()
	if err != nil {
		log.Fatalf("error starting scout Unix socket: %v", err)
	}
	defer func() {
		_ = unixSrv.Close()
		_ = unixLn.Close()
		_ = os.Remove(cfg.ScoutSockPath)
	}()

	addr := net.JoinHostPort(cfg.Host, cfg.Port)
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}

	log.Printf("Diablet v2.0 listening on http://%s", addr)
	log.Printf("Scout Unix socket active at %s (0660, max depth 1 via SO_PEERCRED)", cfg.ScoutSockPath)
	if srv.tracer.Enabled() {
		log.Printf("Arize Phoenix observability active: %s (project=%s, fire-and-forget)", cfg.PhoenixURL, cfg.PhoenixProject)
	}
	activeEndpoint := chatCompletionsURL(active.BaseURL)
	if active.UsesResponsesAPI() {
		activeEndpoint = responsesEndpointURL(active.BaseURL)
	}
	hasCreds := active.APIKey != "" || active.OAuthConnected()
	log.Printf("Active model: %s (%s) | API: %s | Credentials configured: %v", active.Name, active.Model, activeEndpoint, hasCreds)
	log.Printf("Inventory: %s (0600, isolated) | Workspace: %s | Projects: %s", cfg.ModelsFileAbs, cfg.WorkspaceAbs, cfg.ProjectsAbs)
	if srv.dropPrivilegesEnabled() {
		log.Printf("Silent security active: bash subprocesses run as UID=%d GID=%d (no access to %s)", cfg.AgentUID, cfg.AgentGID, cfg.ModelsFileAbs)
	}
	if !hasCreds {
		log.Printf("WARNING: active model API_KEY is empty (valid only for local endpoints without auth)")
	}

	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("HTTP server error: %v", err)
	}
}

func (srv *Server) routes(vncProxy http.Handler, vncLanding string) *http.ServeMux {
	mux := http.NewServeMux()
	// Minimal public routes (UI + PWA + unlock endpoints)
	mux.HandleFunc("/", srv.handleIndex)
	mux.HandleFunc("/icon.svg", srv.handleIconSVG)
	mux.HandleFunc("/manifest.json", srv.handleManifestJSON)
	mux.HandleFunc("/sw.js", srv.handleServiceWorkerJS)
	mux.HandleFunc("/api/auth/status", srv.handleAuthStatus)
	mux.HandleFunc("/api/auth/login", srv.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", srv.handleAuthLogout)

	// Routes protected by HMAC diablet_session cookie (90 days)
	mux.HandleFunc("/api/tasks", srv.handleTasks)
	mux.HandleFunc("/api/tasks/", srv.handleTasks)
	mux.HandleFunc("/api/devices", srv.requireAuth(srv.handleDevices))
	mux.HandleFunc("/api/config", srv.requireAuth(srv.handleConfig))
	mux.HandleFunc("/preview/", srv.requireAuth(srv.handlePreview))
	mux.HandleFunc("/api/commands", srv.requireAuth(srv.handleCommands))
	mux.HandleFunc("/api/projects", srv.requireAuth(srv.handleProjects))
	mux.HandleFunc("/api/git/checkpoint", srv.requireAuth(srv.handleCheckpoint))
	mux.HandleFunc("/api/git", srv.requireAuth(srv.handleGit))
	mux.HandleFunc("/api/sessions", srv.chatAccess(srv.handleSessions))
	mux.HandleFunc("/api/sessions/search", srv.requireAuth(srv.handleSessionsSearch))
	mux.HandleFunc("/api/sessions/import", srv.requireAuth(srv.handleImport))
	mux.HandleFunc("/api/sessions/", srv.chatAccess(srv.handleSessionByID))
	mux.HandleFunc("/api/models", srv.requireAuth(srv.handleModels))
	mux.HandleFunc("/api/models/select", srv.requireAuth(srv.handleModelsSelect))
	mux.HandleFunc("/api/models/scout", srv.requireAuth(srv.handleModelsScout))
	mux.HandleFunc("/api/models/probe", srv.requireAuth(srv.handleModelsProbe))
	mux.HandleFunc("/api/models/favorite", srv.requireAuth(srv.handleModelsFavorite))
	mux.HandleFunc("/api/models/", srv.requireAuth(srv.handleModelsByID))
	mux.HandleFunc("/api/oauth/openai/start", srv.requireAuth(srv.handleOpenAIOAuthStart))
	mux.HandleFunc("/api/oauth/openai/exchange", srv.requireAuth(srv.handleOpenAIOAuthExchange))
	mux.HandleFunc("/api/oauth/openai/disconnect", srv.requireAuth(srv.handleOpenAIOAuthDisconnect))
	mux.HandleFunc("/api/history", srv.requireAuth(srv.handleHistoryCompat))
	mux.HandleFunc("/api/media/", srv.requireAuth(srv.handleMedia))
	mux.HandleFunc("/api/upload", srv.chatAccess(srv.handleUpload))
	mux.HandleFunc("/api/stats", srv.requireAuth(srv.handleUsage))
	mux.HandleFunc("/api/storage", srv.requireAuth(srv.handleStorage))
	mux.HandleFunc("/api/chat", srv.chatAccess(srv.handleChat))
	mux.HandleFunc("/api/stop", srv.chatAccess(srv.handleStop))
	mux.HandleFunc("GET /api/desktop/events", srv.requireAuthOrBearer(srv.desktop.events))
	mux.HandleFunc("POST /api/desktop/reply", srv.requireAuthOrBearer(srv.desktop.reply))
	mux.HandleFunc("GET /api/desktop/status", srv.requireAuthOrBearer(srv.desktop.status))
	mux.HandleFunc("/api/scout", srv.requireAuthOrBearer(srv.handleScout))
	mux.HandleFunc("/api/scout/runs", srv.requireAuthOrBearer(srv.handleScoutRuns))
	mux.HandleFunc("/api/scout/runs/", srv.requireAuthOrBearer(srv.handleScoutRunSubroutes))
	mux.HandleFunc("/vnc", srv.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, vncLanding, http.StatusFound)
	}))
	mux.HandleFunc("/vnc/", srv.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if !isValidWebSocketOrigin(r) {
			http.Error(w, "Origin not allowed for WebSocket", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/vnc/" {
			http.Redirect(w, r, vncLanding, http.StatusFound)
			return
		}
		vncProxy.ServeHTTP(w, r)
	}))
	return mux
}
