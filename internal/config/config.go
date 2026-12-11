// Package config loads and validates the process configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
)

const (
	defaultLLMModel                 = "cheap"
	defaultWebSearchModel           = "web-search"
	defaultTitleModel               = "cheap"
	defaultHistoryLimit             = 30
	defaultMaxLoopIterations        = 32
	defaultApprovalTTL              = 24 * time.Hour
	defaultTimezone                 = "Europe/Zurich"
	defaultApprovalStaleAfter       = 5 * time.Minute
	defaultMailIntakeSweepPeriod    = 30 * time.Second
	defaultBriefingSynthesisTimeout = 60 * time.Second
	defaultBriefingTickInterval     = 30 * time.Second
	defaultHTTPSessionTTL           = 168 * time.Hour
)

// TelegramUser is one entry of the ALLOWED_TELEGRAM_USERS allowlist.
type TelegramUser struct {
	ID          int64
	DisplayName string
}

// Config holds host-wide settings. TelegramBotToken, LLMAPIKey and DatabaseURL are secrets and
// must not be logged.
type Config struct {
	TelegramBotToken     string
	AllowedTelegramUsers []TelegramUser
	DatabaseURL          string
	LLMBaseURL           string
	LLMAPIKey            string
	LLMModel             string
	WebSearchModel       string
	TitleModel           string
	HistoryLimit         int
	MaxLoopIterations    int
	EnableDemoTools      bool
	// Timezone is the IANA zone in which the owner's reminder and task times are read and shown.
	Timezone string
	// ApprovalTTL is how long a proposed action waits for its user's decision.
	ApprovalTTL time.Duration
	// MCPConfigPath is the reviewed mcp.yaml listing MCP servers. Empty: no MCP servers.
	MCPConfigPath string
	// SkillsConfigPath is the reviewed skills.yaml listing enabled skills. Empty: no skills.
	SkillsConfigPath string
	// SkillsDir holds one folder per skill. Required when SkillsConfigPath is set.
	SkillsDir string
	// SandboxdURL is where sandboxd runs skill scripts, an http URL to an internal host. Empty:
	// scripts are unavailable.
	SandboxdURL string
	// AdminUserID is the internal user who receives operational alerts, such as an MCP tool
	// waiting for approval. Zero when unset; alerts are then only logged.
	AdminUserID identity.UserID
	// CredentialsKey is the AES-256 key that encrypts per-user credentials, decoded from
	// CREDENTIALS_KEY. It is a secret and must not be logged. Nil when unset.
	CredentialsKey []byte
	// ApprovalStaleAfter is how long an action may sit approved before it is failed as outcome
	// unknown.
	ApprovalStaleAfter time.Duration
	// SystemPromptPath is the path to the base system prompt file (SYSTEM_PROMPT_FILE). Empty
	// when unset; the bot daemon requires it at startup while CLI subcommands do not.
	SystemPromptPath string
	// MailIntakeSweepInterval is the fallback sweep period for email_inbox_events (default 30s).
	MailIntakeSweepInterval time.Duration
	// BriefingsDir is the directory containing reviewed morning.md and afternoon.md prompts
	// (BRIEFINGS_DIR). Empty disables the briefing scheduler; CLI subcommands never read it.
	BriefingsDir string
	// BriefingModel is the LiteLLM alias used for briefing synthesis (BRIEFING_MODEL).
	// Defaults to LLMModel when unset.
	BriefingModel string
	// BriefingSynthesisTimeout is the per-request timeout for briefing synthesis (default 60s).
	BriefingSynthesisTimeout time.Duration
	// BriefingTickInterval is the scheduler evaluation interval for proactive briefings (default 30s).
	BriefingTickInterval time.Duration
	// HTTPListenAddr enables the optional HTTP REST API and embedded UI server when non-empty
	// (HTTP_LISTEN_ADDR). Empty disables the HTTP server.
	HTTPListenAddr string
	// HTTPSessionTTL is the fixed lifetime of browser HTTP sessions (HTTP_SESSION_TTL, default 168h).
	HTTPSessionTTL time.Duration
	// HTTPInsecureCookie allows non-Secure nestor_session cookies strictly when HTTPListenAddr binds
	// a loopback host for local development or tests (HTTP_INSECURE_COOKIE).
	HTTPInsecureCookie bool
	// HTTPTrustProxyHeaders trusts X-Forwarded-For from a co-located reverse proxy when resolving
	// client IP for login rate limiting (HTTP_TRUST_PROXY_HEADERS).
	HTTPTrustProxyHeaders bool
}

// Load reads the configuration through getenv and reports every invalid or missing variable at
// once. Errors name variables but never quote their values, so they are safe to log.
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }
	required := func(name string) string {
		value := get(name)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is required", name))
		}
		return value
	}
	positiveInt := func(name string, fallback int) int {
		value := get(name)
		if value == "" {
			return fallback
		}
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive integer", name))
		}
		return n
	}
	duration := func(name string, fallback time.Duration) time.Duration {
		value := get(name)
		if value == "" {
			return fallback
		}
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive duration such as 5m", name))
			return fallback
		}
		return d
	}
	boolean := func(name string, fallback bool) bool {
		value := get(name)
		if value == "" {
			return fallback
		}
		b, err := strconv.ParseBool(value)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be a boolean", name))
			return fallback
		}
		return b
	}

	cfg := Config{
		TelegramBotToken:         required("TELEGRAM_BOT_TOKEN"),
		DatabaseURL:              required("DATABASE_URL"),
		LLMBaseURL:               required("LLM_BASE_URL"),
		LLMAPIKey:                required("LLM_API_KEY"),
		LLMModel:                 get("LLM_MODEL"),
		WebSearchModel:           get("WEB_SEARCH_MODEL"),
		TitleModel:               get("TITLE_MODEL"),
		HistoryLimit:             positiveInt("HISTORY_LIMIT", defaultHistoryLimit),
		MaxLoopIterations:        positiveInt("MAX_LOOP_ITERATIONS", defaultMaxLoopIterations),
		EnableDemoTools:          boolean("ENABLE_DEMO_TOOLS", false),
		ApprovalTTL:              duration("APPROVAL_TTL", defaultApprovalTTL),
		ApprovalStaleAfter:       duration("APPROVAL_STALE_AFTER", defaultApprovalStaleAfter),
		MailIntakeSweepInterval:  duration("MAIL_INTAKE_SWEEP_INTERVAL", defaultMailIntakeSweepPeriod),
		BriefingsDir:             get("BRIEFINGS_DIR"),
		BriefingModel:            get("BRIEFING_MODEL"),
		BriefingSynthesisTimeout: duration("BRIEFING_SYNTHESIS_TIMEOUT", defaultBriefingSynthesisTimeout),
		BriefingTickInterval:     duration("BRIEFING_TICK_INTERVAL", defaultBriefingTickInterval),
		HTTPListenAddr:           get("HTTP_LISTEN_ADDR"),
		HTTPSessionTTL:           duration("HTTP_SESSION_TTL", defaultHTTPSessionTTL),
		HTTPInsecureCookie:       boolean("HTTP_INSECURE_COOKIE", false),
		HTTPTrustProxyHeaders:    boolean("HTTP_TRUST_PROXY_HEADERS", false),
	}
	if cfg.LLMModel == "" {
		cfg.LLMModel = defaultLLMModel
	}
	if cfg.BriefingModel == "" {
		cfg.BriefingModel = cfg.LLMModel
	}
	if cfg.WebSearchModel == "" {
		cfg.WebSearchModel = defaultWebSearchModel
	}
	if cfg.TitleModel == "" {
		cfg.TitleModel = defaultTitleModel
	}
	cfg.Timezone = get("TIMEZONE")
	if cfg.Timezone == "" {
		cfg.Timezone = defaultTimezone
	}
	if _, err := time.LoadLocation(cfg.Timezone); err != nil {
		errs = append(errs, fmt.Errorf("TIMEZONE must be an IANA zone name such as %s", defaultTimezone))
	}
	if cfg.LLMBaseURL != "" && !isHTTPURL(cfg.LLMBaseURL) {
		errs = append(errs, errors.New("LLM_BASE_URL must be an http or https URL"))
	}

	if allowlist := required("ALLOWED_TELEGRAM_USERS"); allowlist != "" {
		users, err := parseAllowlist(allowlist)
		if err != nil {
			errs = append(errs, fmt.Errorf("ALLOWED_TELEGRAM_USERS: %w", err))
		}
		cfg.AllowedTelegramUsers = users
	}

	cfg.MCPConfigPath = get("MCP_CONFIG")
	cfg.SystemPromptPath = get("SYSTEM_PROMPT_FILE")
	cfg.SkillsConfigPath = get("SKILLS_CONFIG")
	cfg.SkillsDir = get("SKILLS_DIR")
	if cfg.SkillsConfigPath != "" && cfg.SkillsDir == "" {
		errs = append(errs, errors.New("SKILLS_DIR is required when SKILLS_CONFIG is set"))
	}
	cfg.SandboxdURL = get("SANDBOXD_URL")
	if cfg.SandboxdURL != "" && !isInternalHTTPURL(cfg.SandboxdURL) {
		errs = append(errs, errors.New("SANDBOXD_URL must be an http URL to an internal host, such as http://sandboxd:8080"))
	}

	if raw := get("ADMIN_USER_ID"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			errs = append(errs, errors.New("ADMIN_USER_ID must be a positive internal user ID"))
		}
		cfg.AdminUserID = identity.UserID(max(id, 0))
	}

	if raw := get("CREDENTIALS_KEY"); raw != "" {
		key, err := credentials.ParseKey(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("CREDENTIALS_KEY: %w", err))
		}
		cfg.CredentialsKey = key
	}

	var httpHost string
	if cfg.HTTPListenAddr != "" {
		host, port, err := validateListenAddr(cfg.HTTPListenAddr)
		if err != nil {
			errs = append(errs, fmt.Errorf("HTTP_LISTEN_ADDR: %w", err))
		} else {
			httpHost = host
			_ = port
		}
	}
	if cfg.HTTPInsecureCookie {
		if cfg.HTTPListenAddr == "" || !isLoopbackHost(httpHost) {
			errs = append(errs, errors.New("HTTP_INSECURE_COOKIE requires HTTP_LISTEN_ADDR to bind a loopback host (127.0.0.1, ::1, or localhost)"))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validateListenAddr(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, errors.New("must be host:port")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, errors.New("port must be between 0 and 65535")
	}
	return host, port, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isInternalHTTPURL reports whether raw is an http URL whose host stays on the host machine: a
// Compose service name (no dot), localhost, or a loopback, private or link-local address.
func isInternalHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	switch {
	case host == "":
		return false
	case host == "localhost" || !strings.Contains(host, ".") && net.ParseIP(host) == nil:
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// parseAllowlist parses comma-separated telegram_id:display_name pairs. Errors identify entries
// by position because the entries themselves are personal data.
func parseAllowlist(raw string) ([]TelegramUser, error) {
	entries := strings.Split(raw, ",")
	users := make([]TelegramUser, 0, len(entries))
	seen := make(map[int64]bool, len(entries))
	for i, entry := range entries {
		idText, name, found := strings.Cut(entry, ":")
		if !found {
			return nil, fmt.Errorf("entry %d: want telegram_id:display_name", i+1)
		}
		id, err := strconv.ParseInt(strings.TrimSpace(idText), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("entry %d: telegram_id must be a positive integer", i+1)
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("entry %d: display_name is empty", i+1)
		}
		if seen[id] {
			return nil, fmt.Errorf("entry %d: duplicate telegram_id", i+1)
		}
		seen[id] = true
		users = append(users, TelegramUser{ID: id, DisplayName: name})
	}
	return users, nil
}
