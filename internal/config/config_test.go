package config

import (
	"bytes"
	"encoding/base64"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	testToken    = "bot-token-sentinel"
	testAPIKey   = "api-key-sentinel"
	testDBSecret = "db-password-sentinel"
)

func validEnv() map[string]string {
	return map[string]string{
		"TELEGRAM_BOT_TOKEN":     testToken,
		"ALLOWED_TELEGRAM_USERS": "123:Owner",
		"DATABASE_URL":           "postgres://nestor:" + testDBSecret + "@postgres:5432/nestor",
		"LLM_BASE_URL":           "http://litellm:4000/v1",
		"LLM_API_KEY":            testAPIKey,
	}
}

func load(env map[string]string) (Config, error) {
	return Load(func(name string) string { return env[name] })
}

func TestLoadValid(t *testing.T) {
	env := validEnv()
	env["ALLOWED_TELEGRAM_USERS"] = " 123:Owner , 456:Ana: the second "
	env["LLM_MODEL"] = "strong"
	env["HISTORY_LIMIT"] = "12"
	env["MAX_LOOP_ITERATIONS"] = "3"

	cfg, err := load(env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		TelegramBotToken: testToken,
		AllowedTelegramUsers: []TelegramUser{
			{ID: 123, DisplayName: "Owner"},
			{ID: 456, DisplayName: "Ana: the second"},
		},
		DatabaseURL:              env["DATABASE_URL"],
		LLMBaseURL:               "http://litellm:4000/v1",
		LLMAPIKey:                testAPIKey,
		LLMModel:                 "strong",
		WebSearchModel:           "web-search",
		TitleModel:               "cheap",
		HistoryLimit:             12,
		MaxLoopIterations:        3,
		ApprovalTTL:              24 * time.Hour,
		ApprovalStaleAfter:       5 * time.Minute,
		MailIntakeSweepInterval:  30 * time.Second,
		BriefingModel:            "strong",
		BriefingSynthesisTimeout: 60 * time.Second,
		BriefingTickInterval:     30 * time.Second,
		Timezone:                 "Europe/Zurich",
		HTTPSessionTTL:           168 * time.Hour,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v, want %+v", cfg, want)
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(validEnv())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.LLMModel != "cheap" || cfg.WebSearchModel != "web-search" || cfg.TitleModel != "cheap" || cfg.HistoryLimit != 30 || cfg.MaxLoopIterations != 32 {
		t.Errorf("unexpected defaults: model=%q web_search=%q title=%q history=%d iterations=%d",
			cfg.LLMModel, cfg.WebSearchModel, cfg.TitleModel, cfg.HistoryLimit, cfg.MaxLoopIterations)
	}
}

func TestConfigDefaultMaxLoopIterations32(t *testing.T) {
	cfg, err := load(validEnv())
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.MaxLoopIterations != 32 {
		t.Fatalf("default MaxLoopIterations = %d, want 32", cfg.MaxLoopIterations)
	}

	env := validEnv()
	env["MAX_LOOP_ITERATIONS"] = "12"
	overrideCfg, err := load(env)
	if err != nil {
		t.Fatalf("Load override: %v", err)
	}
	if overrideCfg.MaxLoopIterations != 12 {
		t.Fatalf("override MaxLoopIterations = %d, want 12", overrideCfg.MaxLoopIterations)
	}
}

func TestLoadConfigTitleModelDefaultAndCLIExemption(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"unset", "", "cheap"},
		{"whitespace", "   ", "cheap"},
		{"custom override", "strong", "strong"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			if tt.value != "" {
				env["TITLE_MODEL"] = tt.value
			}
			cfg, err := load(env)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.TitleModel != tt.want {
				t.Errorf("TitleModel = %q, want %q", cfg.TitleModel, tt.want)
			}
		})
	}
}

func TestLoadWebSearchModelDefaultAndOverride(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"unset", "", "web-search"},
		{"whitespace", "   ", "web-search"},
		{"custom override", "custom-search", "custom-search"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			if tt.value != "" {
				env["WEB_SEARCH_MODEL"] = tt.value
			}
			cfg, err := load(env)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.WebSearchModel != tt.want {
				t.Errorf("WebSearchModel = %q, want %q", cfg.WebSearchModel, tt.want)
			}
		})
	}
}

func TestLoadMissingRequired(t *testing.T) {
	names := []string{
		"TELEGRAM_BOT_TOKEN",
		"ALLOWED_TELEGRAM_USERS",
		"DATABASE_URL",
		"LLM_BASE_URL",
		"LLM_API_KEY",
	}
	for _, name := range names {
		for label, value := range map[string]string{"empty": "", "blank": "   "} {
			t.Run(name+"/"+label, func(t *testing.T) {
				env := validEnv()
				env[name] = value
				_, err := load(env)
				if err == nil {
					t.Fatal("Load succeeded, want error")
				}
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name %s", err, name)
				}
			})
		}
	}
}

func TestLoadReportsEveryMissingVariable(t *testing.T) {
	_, err := load(map[string]string{})
	if err == nil {
		t.Fatal("Load succeeded, want error")
	}
	for name := range validEnv() {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
}

func TestLoadMalformedAllowlist(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{"no separator", "123", "entry 1"},
		{"non-numeric id", "abc:Owner", "entry 1"},
		{"negative id", "-123:Owner", "entry 1"},
		{"zero id", "0:Owner", "entry 1"},
		{"id overflows int64", "9223372036854775808:Owner", "entry 1"},
		{"empty id", ":Owner", "entry 1"},
		{"empty name", "123:", "entry 1"},
		{"blank name", "123:   ", "entry 1"},
		{"trailing comma", "123:Owner,", "entry 2"},
		{"second entry bad", "123:Owner,nope", "entry 2"},
		{"duplicate id", "123:Owner,123:Other", "entry 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			env["ALLOWED_TELEGRAM_USERS"] = tt.value
			_, err := load(env)
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			if !strings.Contains(err.Error(), "ALLOWED_TELEGRAM_USERS") ||
				!strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not locate %s", err, tt.want)
			}
		})
	}
}

func TestLoadInvalidValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"HISTORY_LIMIT", "many"},
		{"HISTORY_LIMIT", "0"},
		{"HISTORY_LIMIT", "-1"},
		{"MAX_LOOP_ITERATIONS", "1.5"},
		{"MAX_LOOP_ITERATIONS", "0"},
		{"LLM_BASE_URL", "litellm:4000"},
		{"LLM_BASE_URL", "ftp://litellm/v1"},
		{"LLM_BASE_URL", "http://"},
		{"LLM_BASE_URL", "http://bad host/"},
		{"ENABLE_DEMO_TOOLS", "not-a-bool"},
	}
	for _, tt := range tests {
		t.Run(tt.name+"="+tt.value, func(t *testing.T) {
			env := validEnv()
			env[tt.name] = tt.value
			_, err := load(env)
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			if !strings.Contains(err.Error(), tt.name) {
				t.Errorf("error %q does not name %s", err, tt.name)
			}
		})
	}
}

func TestLoadErrorsContainNoValues(t *testing.T) {
	const (
		urlSecret  = "url-password-sentinel"
		nameSecret = "display-name-sentinel"
	)
	tests := []struct {
		name string
		edit func(env map[string]string)
	}{
		{"missing variable", func(env map[string]string) {
			delete(env, "TELEGRAM_BOT_TOKEN")
		}},
		{"malformed allowlist", func(env map[string]string) {
			env["ALLOWED_TELEGRAM_USERS"] = "abc:" + nameSecret
		}},
		{"invalid URL with credentials", func(env map[string]string) {
			env["LLM_BASE_URL"] = "http://user:" + urlSecret + "@bad host/"
		}},
		{"invalid integer", func(env map[string]string) {
			env["HISTORY_LIMIT"] = urlSecret
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			tt.edit(env)
			_, err := load(env)
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			for _, secret := range []string{testToken, testAPIKey, testDBSecret, urlSecret, nameSecret} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q contains %q", err, secret)
				}
			}
		})
	}
}

func TestLoadApprovalStaleAfter(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{"default", "", 5 * time.Minute, false},
		{"custom", "2m30s", 2*time.Minute + 30*time.Second, false},
		{"not a duration", "soon", 0, true},
		{"zero", "0s", 0, true},
		{"negative", "-1m", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			if tt.value != "" {
				env["APPROVAL_STALE_AFTER"] = tt.value
			}
			cfg, err := load(env)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "APPROVAL_STALE_AFTER") {
					t.Fatalf("err = %v, want one naming APPROVAL_STALE_AFTER", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.ApprovalStaleAfter != tt.want {
				t.Errorf("ApprovalStaleAfter = %v, want %v", cfg.ApprovalStaleAfter, tt.want)
			}
		})
	}
}

func TestLoadApprovalTTL(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{"default", "", 24 * time.Hour, false},
		{"custom", "2h", 2 * time.Hour, false},
		{"not a duration", "tomorrow", 0, true},
		{"zero", "0", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			if tt.value != "" {
				env["APPROVAL_TTL"] = tt.value
			}
			cfg, err := load(env)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "APPROVAL_TTL") {
					t.Fatalf("err = %v, want one naming APPROVAL_TTL", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.ApprovalTTL != tt.want {
				t.Errorf("ApprovalTTL = %v, want %v", cfg.ApprovalTTL, tt.want)
			}
		})
	}
}

func TestLoadTimezone(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{"default", "", "Europe/Zurich", false},
		{"custom", "UTC", "UTC", false},
		{"unknown zone", "Mars/Olympus", "", true},
		{"not a zone name", "3pm", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			if tt.value != "" {
				env["TIMEZONE"] = tt.value
			}
			cfg, err := load(env)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "TIMEZONE") {
					t.Fatalf("err = %v, want one naming TIMEZONE", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Timezone != tt.want {
				t.Errorf("Timezone = %q, want %q", cfg.Timezone, tt.want)
			}
		})
	}
}

func TestCredentialsKey(t *testing.T) {
	key := bytes.Repeat([]byte{9}, 32)
	encoded := base64.StdEncoding.EncodeToString(key)

	t.Run("optional and unset", func(t *testing.T) {
		cfg, err := load(validEnv())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.CredentialsKey != nil {
			t.Errorf("CredentialsKey = %v, want nil", cfg.CredentialsKey)
		}
	})

	t.Run("parsed when set", func(t *testing.T) {
		env := validEnv()
		env["CREDENTIALS_KEY"] = encoded
		cfg, err := load(env)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !bytes.Equal(cfg.CredentialsKey, key) {
			t.Errorf("CredentialsKey not decoded from base64")
		}
	})

	t.Run("invalid key rejected without echoing it", func(t *testing.T) {
		env := validEnv()
		env["CREDENTIALS_KEY"] = "short-secret-sentinel"
		_, err := load(env)
		if err == nil || !strings.Contains(err.Error(), "CREDENTIALS_KEY") {
			t.Fatalf("Load error = %v, want one naming CREDENTIALS_KEY", err)
		}
		if strings.Contains(err.Error(), "short-secret-sentinel") {
			t.Errorf("error echoes the key value: %v", err)
		}
	})
}

func TestAdminUserID(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    int64
		wantErr bool
	}{
		{"unset", "", 0, false},
		{"set", "1", 1, false},
		{"not a number", "owner", 0, true},
		{"zero", "0", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			env["ADMIN_USER_ID"] = tt.value
			cfg, err := load(env)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && int64(cfg.AdminUserID) != tt.want {
				t.Errorf("AdminUserID = %d, want %d", cfg.AdminUserID, tt.want)
			}
		})
	}
}

func TestMCPConfigPath(t *testing.T) {
	env := validEnv()
	env["MCP_CONFIG"] = "/etc/nestor/mcp.yaml"
	cfg, err := load(env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MCPConfigPath != "/etc/nestor/mcp.yaml" {
		t.Errorf("MCPConfigPath = %q", cfg.MCPConfigPath)
	}
}

func TestSkillsPaths(t *testing.T) {
	tests := []struct {
		name       string
		config     string
		dir        string
		wantErr    string
		wantConfig string
		wantDir    string
	}{
		{name: "skills paths read", config: "/etc/nestor/skills.yaml", dir: "/etc/nestor/skills",
			wantConfig: "/etc/nestor/skills.yaml", wantDir: "/etc/nestor/skills"},
		{name: "skills unset", wantConfig: "", wantDir: ""},
		{name: "skills config without dir rejected", config: "/etc/nestor/skills.yaml",
			wantErr: "SKILLS_DIR is required when SKILLS_CONFIG is set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			env["SKILLS_CONFIG"] = tt.config
			env["SKILLS_DIR"] = tt.dir
			cfg, err := load(env)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Load() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.SkillsConfigPath != tt.wantConfig || cfg.SkillsDir != tt.wantDir {
				t.Errorf("SkillsConfigPath, SkillsDir = %q, %q", cfg.SkillsConfigPath, cfg.SkillsDir)
			}
		})
	}
}

func TestSandboxdURL(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"sandboxd url read", "http://sandboxd:8080", false},
		{"unset means no sandbox", "", false},
		{"localhost accepted", "http://localhost:8080", false},
		{"private address accepted", "http://10.1.2.3:8080", false},
		{"public sandboxd url rejected", "http://sandbox.example.com:8080", true},
		{"public address rejected", "http://8.8.8.8:8080", true},
		{"https rejected", "https://sandboxd:8080", true},
		{"missing scheme rejected", "runner-host:9000", true},
		{"missing host rejected", "http://", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			env["SANDBOXD_URL"] = tt.value
			cfg, err := load(env)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "SANDBOXD_URL must be an http URL to an internal host") {
					t.Fatalf("Load() error = %v, want SANDBOXD_URL rejected", err)
				}
				// "http://" alone also appears in the example the message gives.
				if tt.value != "http://" && strings.Contains(err.Error(), tt.value) {
					t.Errorf("error %q quotes the value", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.SandboxdURL != tt.value {
				t.Errorf("SandboxdURL = %q, want %q", cfg.SandboxdURL, tt.value)
			}
		})
	}
}

func TestSystemPromptFileOptionalInLoad(t *testing.T) {
	tests := []struct {
		name  string
		value string
		set   bool
		want  string
	}{
		{name: "unset", set: false, want: ""},
		{name: "whitespace", set: true, value: "  \t ", want: ""},
		{name: "trimmed non-existent path does no disk IO", set: true, value: "  /nonexistent/system_prompt.md  ", want: "/nonexistent/system_prompt.md"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv()
			if tt.set {
				env["SYSTEM_PROMPT_FILE"] = tt.value
			}
			cfg, err := load(env)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.SystemPromptPath != tt.want {
				t.Errorf("SystemPromptPath = %q, want %q", cfg.SystemPromptPath, tt.want)
			}
		})
	}
}

func TestAdminSubcommandsRunWithoutBriefingsDir(t *testing.T) {
	// Administrative CLI subcommands (credentials, db, mcp, skills) load configuration without
	// BRIEFINGS_DIR set and without touching briefing prompt files on disk.
	env := validEnv()
	cfg, err := load(env)
	if err != nil {
		t.Fatalf("Load without BRIEFINGS_DIR: %v", err)
	}
	if cfg.BriefingsDir != "" {
		t.Errorf("BriefingsDir = %q, want empty", cfg.BriefingsDir)
	}
	if cfg.BriefingModel != "cheap" {
		t.Errorf("BriefingModel = %q, want cheap", cfg.BriefingModel)
	}
	if cfg.BriefingSynthesisTimeout != 60*time.Second {
		t.Errorf("BriefingSynthesisTimeout = %v, want 60s", cfg.BriefingSynthesisTimeout)
	}
	if cfg.BriefingTickInterval != 30*time.Second {
		t.Errorf("BriefingTickInterval = %v, want 30s", cfg.BriefingTickInterval)
	}

	// Non-existent BRIEFINGS_DIR also does no disk I/O in config.Load; daemon run() validates it.
	env["BRIEFINGS_DIR"] = "  /nonexistent/briefings  "
	env["BRIEFING_MODEL"] = "strong"
	env["BRIEFING_SYNTHESIS_TIMEOUT"] = "90s"
	env["BRIEFING_TICK_INTERVAL"] = "15s"
	cfg, err = load(env)
	if err != nil {
		t.Fatalf("Load with BRIEFINGS_DIR: %v", err)
	}
	if cfg.BriefingsDir != "/nonexistent/briefings" || cfg.BriefingModel != "strong" ||
		cfg.BriefingSynthesisTimeout != 90*time.Second || cfg.BriefingTickInterval != 15*time.Second {
		t.Errorf("unexpected briefing config: %+v", cfg)
	}

	// Invalid durations are rejected.
	for _, key := range []string{"BRIEFING_SYNTHESIS_TIMEOUT", "BRIEFING_TICK_INTERVAL"} {
		bad := validEnv()
		bad[key] = "-5s"
		if _, err := load(bad); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("Load(%s=-5s) err = %v, want error naming %s", key, err, key)
		}
	}
}

func TestConfigHTTPSettingsAndLoopbackGuard(t *testing.T) {
	t.Run("defaults disabled", func(t *testing.T) {
		cfg, err := load(validEnv())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTPListenAddr != "" || cfg.HTTPSessionTTL != 168*time.Hour || cfg.HTTPInsecureCookie || cfg.HTTPTrustProxyHeaders {
			t.Errorf("unexpected HTTP defaults: %+v", cfg)
		}
	})

	t.Run("valid production and loopback settings", func(t *testing.T) {
		env := validEnv()
		env["HTTP_LISTEN_ADDR"] = " :8080 "
		env["HTTP_SESSION_TTL"] = "24h"
		env["HTTP_TRUST_PROXY_HEADERS"] = "true"
		cfg, err := load(env)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.HTTPListenAddr != ":8080" || cfg.HTTPSessionTTL != 24*time.Hour || cfg.HTTPInsecureCookie || !cfg.HTTPTrustProxyHeaders {
			t.Errorf("got %+v", cfg)
		}

		for _, addr := range []string{"127.0.0.1:8080", "127.0.0.1:0", "[::1]:8080", "localhost:8080"} {
			env := validEnv()
			env["HTTP_LISTEN_ADDR"] = addr
			env["HTTP_INSECURE_COOKIE"] = "true"
			cfg, err := load(env)
			if err != nil {
				t.Errorf("loopback %s with HTTP_INSECURE_COOKIE=true failed: %v", addr, err)
			}
			if !cfg.HTTPInsecureCookie || cfg.HTTPListenAddr != addr {
				t.Errorf("loopback %s cfg = %+v", addr, cfg)
			}
		}
	})

	t.Run("non-loopback HTTP_INSECURE_COOKIE rejected", func(t *testing.T) {
		for _, addr := range []string{"", ":8080", "0.0.0.0:8080", "100.64.0.1:8080", "nestor:8080"} {
			env := validEnv()
			if addr != "" {
				env["HTTP_LISTEN_ADDR"] = addr
			}
			env["HTTP_INSECURE_COOKIE"] = "true"
			_, err := load(env)
			if err == nil || !strings.Contains(err.Error(), "HTTP_INSECURE_COOKIE") {
				t.Errorf("addr=%q expected HTTP_INSECURE_COOKIE rejection, got %v", addr, err)
			}
		}
	})

	t.Run("invalid values rejected without echoing values", func(t *testing.T) {
		cases := []struct {
			key string
			val string
		}{
			{"HTTP_LISTEN_ADDR", "not-a-host-port"},
			{"HTTP_LISTEN_ADDR", "127.0.0.1:99999"},
			{"HTTP_LISTEN_ADDR", "127.0.0.1:abc"},
			{"HTTP_SESSION_TTL", "0s"},
			{"HTTP_SESSION_TTL", "-1h"},
			{"HTTP_SESSION_TTL", "forever"},
			{"HTTP_INSECURE_COOKIE", "yes-please"},
			{"HTTP_TRUST_PROXY_HEADERS", "maybe"},
		}
		for _, tc := range cases {
			env := validEnv()
			env[tc.key] = tc.val
			_, err := load(env)
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("%s=%q err = %v, want error naming %s", tc.key, tc.val, err, tc.key)
			}
			if strings.Contains(err.Error(), tc.val) {
				t.Errorf("%s error leaked value %q: %v", tc.key, tc.val, err)
			}
		}
	})
}
