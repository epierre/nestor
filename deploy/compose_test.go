package deploy_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/prompt"
	"gopkg.in/yaml.v3"
)

type compose struct {
	Services map[string]struct {
		Image       string            `yaml:"image"`
		Hostname    string            `yaml:"hostname"`
		Environment map[string]string `yaml:"environment"`
		Networks    []string          `yaml:"networks"`
		DependsOn   map[string]any    `yaml:"depends_on"`
		ReadOnly    bool              `yaml:"read_only"`
		User        string            `yaml:"user"`
		CapDrop     []string          `yaml:"cap_drop"`
		CapAdd      []string          `yaml:"cap_add"`
		Devices     []string          `yaml:"devices"`
		Sysctls     map[string]string `yaml:"sysctls"`
		SecurityOpt []string          `yaml:"security_opt"`
		Ports       []any             `yaml:"ports"`
		Profiles    []string          `yaml:"profiles"`
		NetworkMode string            `yaml:"network_mode"`
		Volumes     []string          `yaml:"volumes"`
		MemLimit    string            `yaml:"mem_limit"`
	} `yaml:"services"`
	Networks map[string]struct {
		Internal bool `yaml:"internal"`
	} `yaml:"networks"`
	Volumes map[string]any `yaml:"volumes"`
}

// TestMCPServersIsolated checks the isolation of MCP server containers: every service on the mcp
// network other than Nestor is an MCP server, and it may reach nothing but Nestor.
func TestMCPServersIsolated(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	if net, ok := c.Networks["mcp"]; !ok || !net.Internal {
		t.Fatal("network mcp missing or not internal (it must have no route out)")
	}
	if !slices.Contains(c.Services["nestor"].Networks, "mcp") {
		t.Error("nestor is not on the mcp network")
	}
	for _, name := range []string{"postgres", "litellm"} {
		if slices.Contains(c.Services[name].Networks, "mcp") {
			t.Errorf("%s is on the mcp network", name)
		}
	}

	servers := 0
	for name, s := range c.Services {
		if name == "nestor" || !slices.Contains(s.Networks, "mcp") {
			continue
		}
		servers++
		if !slices.Equal(s.Networks, []string{"mcp"}) {
			t.Errorf("%s: networks %v, want only mcp", name, s.Networks)
		}
		if !s.ReadOnly {
			t.Errorf("%s: root filesystem is writable", name)
		}
		if s.User == "" || s.User == "0" || s.User == "root" || s.User[:2] == "0:" {
			t.Errorf("%s: user %q, want a non-root user", name, s.User)
		}
		if !slices.Contains(s.CapDrop, "ALL") {
			t.Errorf("%s: capabilities not dropped", name)
		}
		if !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
			t.Errorf("%s: no-new-privileges not set", name)
		}
		if len(s.Ports) != 0 {
			t.Errorf("%s: publishes ports %v", name, s.Ports)
		}
	}
	if servers == 0 {
		t.Error("no MCP server service found on the mcp network")
	}
}

// TestMCPEgressServersIsolated checks that egress-capable MCP servers (such as mcp-google-contacts)
// sit on the dedicated non-internal mcp-egress network shared exclusively with Nestor, while
// offline servers keep mcp internal: true and core services never join mcp-egress.
func TestMCPEgressServersIsolated(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	if net, ok := c.Networks["mcp"]; !ok || !net.Internal {
		t.Fatal("network mcp missing or not internal (it must remain internal: true)")
	}
	egressNet, ok := c.Networks["mcp-egress"]
	if !ok {
		t.Fatal("network mcp-egress missing")
	}
	if egressNet.Internal {
		t.Fatal("network mcp-egress must not be internal (it needs outbound HTTPS to upstream APIs)")
	}
	if !slices.Contains(c.Services["nestor"].Networks, "mcp-egress") {
		t.Error("nestor is not on the mcp-egress network")
	}
	for _, name := range []string{"postgres", "litellm", "sandboxd", "mcp-timezone"} {
		if slices.Contains(c.Services[name].Networks, "mcp-egress") {
			t.Errorf("%s must not be on the mcp-egress network", name)
		}
	}

	servers := 0
	for name, s := range c.Services {
		if name == "nestor" || !slices.Contains(s.Networks, "mcp-egress") {
			continue
		}
		servers++
		if !slices.Equal(s.Networks, []string{"mcp-egress"}) {
			t.Errorf("%s: networks %v, want only mcp-egress", name, s.Networks)
		}
		if !s.ReadOnly {
			t.Errorf("%s: root filesystem is writable", name)
		}
		if s.User == "" || s.User == "0" || s.User == "root" || strings.HasPrefix(s.User, "0:") {
			t.Errorf("%s: user %q, want a non-root user", name, s.User)
		}
		if !slices.Contains(s.CapDrop, "ALL") {
			t.Errorf("%s: capabilities not dropped", name)
		}
		if !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
			t.Errorf("%s: no-new-privileges not set", name)
		}
		if len(s.Ports) != 0 {
			t.Errorf("%s: publishes ports %v", name, s.Ports)
		}
		if len(s.Environment) != 0 {
			t.Errorf("%s: defines environment variables %v, want zero secret env vars", name, s.Environment)
		}
		if s.MemLimit == "" {
			t.Errorf("%s: mem_limit not set", name)
		}
	}
	if servers == 0 {
		t.Error("no MCP egress server service found on the mcp-egress network")
	}
	if _, ok := c.Services["mcp-google-contacts"]; !ok {
		t.Error("missing mcp-google-contacts service")
	}
}

// TestSandboxdIsolated checks that sandboxd, which holds the Docker socket, is reachable only by
// Nestor, reaches nothing else, and that it is the only service given the socket.
func TestSandboxdIsolated(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	if net, ok := c.Networks["sandbox"]; !ok || !net.Internal {
		t.Fatal("network sandbox missing or not internal (it must have no route out)")
	}
	for name, s := range c.Services {
		onSandbox := slices.Contains(s.Networks, "sandbox")
		if onSandbox && name != "nestor" && name != "sandboxd" && name != "mail-indexer" {
			t.Errorf("%s is on the sandbox network", name)
		}
		for _, v := range s.Volumes {
			if strings.Contains(v, "docker.sock") && name != "sandboxd" {
				t.Errorf("%s mounts the Docker socket", name)
			}
		}
	}
	if !slices.Contains(c.Services["nestor"].Networks, "sandbox") {
		t.Error("nestor is not on the sandbox network")
	}

	s, ok := c.Services["sandboxd"]
	if !ok {
		t.Fatal("no sandboxd service")
	}
	if !slices.Equal(s.Networks, []string{"sandbox"}) {
		t.Errorf("sandboxd: networks %v, want only sandbox (no Postgres, no LiteLLM, no route out)", s.Networks)
	}
	if len(s.Ports) != 0 {
		t.Errorf("sandboxd: publishes ports %v", s.Ports)
	}
	if !s.ReadOnly {
		t.Error("sandboxd: root filesystem is writable")
	}
	if !slices.Contains(s.CapDrop, "ALL") {
		t.Error("sandboxd: capabilities not dropped")
	}
	if !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
		t.Error("sandboxd: no-new-privileges not set")
	}
	for _, v := range s.Volumes {
		if !strings.Contains(v, "docker.sock") && !strings.HasSuffix(v, ":ro") {
			t.Errorf("sandboxd: volume %q is not read-only", v)
		}
	}

	r, ok := c.Services["skill-runner"]
	if !ok {
		t.Fatal("no skill-runner service to build the runner image")
	}
	if !slices.Equal(r.Profiles, []string{"build"}) || r.NetworkMode != "none" || len(r.Networks) != 0 {
		t.Errorf("skill-runner: profiles %v, network_mode %q, networks %v; want build-only with no network",
			r.Profiles, r.NetworkMode, r.Networks)
	}

	pdf, ok := c.Services["pdf-extractor"]
	if !ok {
		t.Fatal("no pdf-extractor service to build the pdf-extractor image")
	}
	if !slices.Equal(pdf.Profiles, []string{"build"}) || pdf.NetworkMode != "none" || len(pdf.Networks) != 0 {
		t.Errorf("pdf-extractor: profiles %v, network_mode %q, networks %v; want build-only with no network",
			pdf.Profiles, pdf.NetworkMode, pdf.Networks)
	}
}

func TestMailIndexerIsolated(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	s, ok := c.Services["mail-indexer"]
	if !ok {
		t.Fatal("missing mail-indexer service")
	}
	if !s.ReadOnly {
		t.Error("mail-indexer: root filesystem is writable")
	}
	if s.User == "" || s.User == "0" || s.User == "root" || strings.HasPrefix(s.User, "0:") {
		t.Errorf("mail-indexer: user %q, want non-root", s.User)
	}
	if !slices.Contains(s.CapDrop, "ALL") {
		t.Error("mail-indexer: capabilities not dropped")
	}
	if !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
		t.Error("mail-indexer: no-new-privileges not set")
	}
	if len(s.Ports) != 0 {
		t.Errorf("mail-indexer: publishes ports %v", s.Ports)
	}
	if !slices.Equal(s.Networks, []string{"default", "database", "sandbox"}) {
		t.Errorf("mail-indexer: networks %v, want [default database sandbox] (no mcp)", s.Networks)
	}
	if dbURL := s.Environment["DATABASE_URL"]; !strings.Contains(dbURL, "postgres://mail_indexer:") {
		t.Errorf("mail-indexer DATABASE_URL = %q, want mail_indexer role", dbURL)
	}
	if got := s.Environment["SANDBOXD_URL"]; got != "http://sandboxd:8080" {
		t.Errorf("mail-indexer SANDBOXD_URL = %q, want http://sandboxd:8080", got)
	}
	forbiddenEnv := []string{
		"TELEGRAM_BOT_TOKEN",
		"ALLOWED_TELEGRAM_USERS",
		"LITELLM_MASTER_KEY",
		"GEMINI_API_KEY",
		"ANTHROPIC_API_KEY",
		"GOOGLE_OAUTH_CLIENT_ID",
		"GOOGLE_OAUTH_CLIENT_SECRET",
		"GOOGLE_MAPS_API_KEY",
		"SYSTEM_PROMPT_FILE",
		"BRIEFINGS_DIR",
		"POSTGRES_PASSWORD",
	}
	for _, k := range forbiddenEnv {
		if _, exists := s.Environment[k]; exists {
			t.Errorf("mail-indexer must not define %s", k)
		}
	}
	if len(s.Volumes) != 0 {
		t.Errorf("mail-indexer should not mount host volumes, got %v", s.Volumes)
	}
}

func TestGoogleMapsKeyScopedToNestor(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	if got := nestor.Environment["GOOGLE_MAPS_API_KEY"]; got != "${GOOGLE_MAPS_API_KEY:-}" {
		t.Errorf("nestor GOOGLE_MAPS_API_KEY = %q, want ${GOOGLE_MAPS_API_KEY:-}", got)
	}
	for name, s := range c.Services {
		if name == "nestor" {
			continue
		}
		if _, exists := s.Environment["GOOGLE_MAPS_API_KEY"]; exists {
			t.Errorf("service %q must not define GOOGLE_MAPS_API_KEY", name)
		}
	}
}

func TestGoogleOAuthEnvScopedToNestor(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	wantEnv := map[string]string{
		"GOOGLE_OAUTH_CLIENT_ID":     "${GOOGLE_OAUTH_CLIENT_ID:-}",
		"GOOGLE_OAUTH_CLIENT_SECRET": "${GOOGLE_OAUTH_CLIENT_SECRET:-}",
	}
	for k, want := range wantEnv {
		if got := nestor.Environment[k]; got != want {
			t.Errorf("nestor %s = %q, want %q", k, got, want)
		}
		for name, s := range c.Services {
			if name == "nestor" {
				continue
			}
			if _, exists := s.Environment[k]; exists {
				t.Errorf("service %q must not define %s", name, k)
			}
		}
	}
}

func TestWebSearchModelScopedToNestor(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	if got := nestor.Environment["WEB_SEARCH_MODEL"]; got != "${WEB_SEARCH_MODEL:-}" {
		t.Errorf("nestor WEB_SEARCH_MODEL = %q, want ${WEB_SEARCH_MODEL:-}", got)
	}
	for name, s := range c.Services {
		if name == "nestor" {
			continue
		}
		if _, exists := s.Environment["WEB_SEARCH_MODEL"]; exists {
			t.Errorf("service %q must not define WEB_SEARCH_MODEL", name)
		}
	}
}

func TestLiteLLMConfigDefinesWebSearchAlias(t *testing.T) {
	raw, err := os.ReadFile("litellm.yaml")
	if err != nil {
		t.Fatalf("read litellm.yaml: %v", err)
	}
	var cfg struct {
		ModelList []struct {
			ModelName     string `yaml:"model_name"`
			LiteLLMParams struct {
				Model            string         `yaml:"model"`
				APIKey           string         `yaml:"api_key"`
				WebSearchOptions map[string]any `yaml:"web_search_options"`
			} `yaml:"litellm_params"`
		} `yaml:"model_list"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse litellm.yaml: %v", err)
	}

	for _, entry := range cfg.ModelList {
		if entry.ModelName != "web-search" {
			continue
		}
		if entry.LiteLLMParams.Model == "" {
			t.Error("web-search litellm_params.model is empty")
		}
		if entry.LiteLLMParams.APIKey != "os.environ/GEMINI_API_KEY" {
			t.Errorf("web-search api_key = %q, want os.environ/GEMINI_API_KEY", entry.LiteLLMParams.APIKey)
		}
		if entry.LiteLLMParams.WebSearchOptions == nil {
			t.Error("web-search litellm_params.web_search_options must be set")
		}
		return
	}
	t.Fatal("litellm.yaml missing web-search entry in model_list")
}

func TestSystemPromptMountedReadOnlyOnNestorOnly(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	const (
		wantEnv = "/etc/nestor/system_prompt.md"
		wantVol = "../config/system_prompt.md:/etc/nestor/system_prompt.md:ro"
	)
	if got := nestor.Environment["SYSTEM_PROMPT_FILE"]; got != wantEnv {
		t.Errorf("nestor SYSTEM_PROMPT_FILE = %q, want %q", got, wantEnv)
	}
	if !slices.Contains(nestor.Volumes, wantVol) {
		t.Errorf("nestor volumes %v missing %q", nestor.Volumes, wantVol)
	}
	for name, s := range c.Services {
		if name == "nestor" {
			continue
		}
		if _, exists := s.Environment["SYSTEM_PROMPT_FILE"]; exists {
			t.Errorf("service %q must not define SYSTEM_PROMPT_FILE", name)
		}
		for _, v := range s.Volumes {
			if strings.Contains(v, "system_prompt.md") {
				t.Errorf("service %q must not mount system_prompt.md (%q)", name, v)
			}
		}
	}
}

func TestBriefingsMountedReadOnlyOnNestorOnly(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	const (
		wantEnv = "/etc/nestor/briefings"
		wantVol = "../config/briefings:/etc/nestor/briefings:ro"
	)
	if got := nestor.Environment["BRIEFINGS_DIR"]; got != wantEnv {
		t.Errorf("nestor BRIEFINGS_DIR = %q, want %q", got, wantEnv)
	}
	if !slices.Contains(nestor.Volumes, wantVol) {
		t.Errorf("nestor volumes %v missing %q", nestor.Volumes, wantVol)
	}
	for name, s := range c.Services {
		if name == "nestor" {
			continue
		}
		if _, exists := s.Environment["BRIEFINGS_DIR"]; exists {
			t.Errorf("service %q must not define BRIEFINGS_DIR", name)
		}
		for _, v := range s.Volumes {
			if strings.Contains(v, "briefings") {
				t.Errorf("service %q must not mount briefings (%q)", name, v)
			}
		}
	}
}

func TestTailscaleSidecarAndCaddyIsolated(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	webNet, ok := c.Networks["web"]
	if !ok || !webNet.Internal {
		t.Fatal("network web missing or not internal: true")
	}
	tsEgressNet, ok := c.Networks["tailscale-egress"]
	if !ok || tsEgressNet.Internal {
		t.Fatal("network tailscale-egress missing or unexpectedly internal")
	}
	if _, exists := c.Networks["caddy-ingress"]; exists {
		t.Error("network caddy-ingress must not exist in sidecar topology")
	}

	for name, s := range c.Services {
		if len(s.Ports) != 0 {
			t.Errorf("service %q must publish zero host ports, got %v", name, s.Ports)
		}
		for _, v := range s.Volumes {
			if strings.Contains(v, "tailscaled.sock") {
				t.Errorf("service %q must not mount tailscaled.sock (%q)", name, v)
			}
		}
		if slices.Contains(s.Networks, "web") && name != "nestor" && name != "tailscale" {
			t.Errorf("service %q must not be on internal web network", name)
		}
		if slices.Contains(s.Networks, "tailscale-egress") && name != "tailscale" {
			t.Errorf("service %q must not be on tailscale-egress network", name)
		}
	}

	ts, ok := c.Services["tailscale"]
	if !ok {
		t.Fatal("missing tailscale service")
	}
	if !strings.HasPrefix(ts.Image, "tailscale/tailscale:") || !strings.Contains(ts.Image, "@sha256:") {
		t.Errorf("tailscale image %q must be pinned by @sha256 digest", ts.Image)
	}
	// Setting Docker hostname to "nestor" writes 172.x "nestor" entries into the shared
	// /etc/hosts and shadows Docker DNS for the nestor backend service; use TS_HOSTNAME instead.
	if ts.Hostname != "" {
		t.Errorf("tailscale hostname = %q, want empty (use TS_HOSTNAME env var instead)", ts.Hostname)
	}
	if !slices.Equal(ts.Networks, []string{"tailscale-egress", "web"}) {
		t.Errorf("tailscale networks = %v, want [tailscale-egress web]", ts.Networks)
	}
	if !slices.Contains(ts.CapDrop, "ALL") {
		t.Error("tailscale: capabilities not dropped")
	}
	wantCapAdd := []string{"NET_ADMIN", "NET_RAW"}
	if !slices.Equal(ts.CapAdd, wantCapAdd) {
		t.Errorf("tailscale cap_add = %v, want %v (kernel TUN exit-node mode)", ts.CapAdd, wantCapAdd)
	}
	wantDevices := []string{"/dev/net/tun:/dev/net/tun"}
	if !slices.Equal(ts.Devices, wantDevices) {
		t.Errorf("tailscale devices = %v, want %v (kernel TUN exit-node mode)", ts.Devices, wantDevices)
	}
	wantSysctls := map[string]string{
		"net.ipv4.ip_forward":          "1",
		"net.ipv6.conf.all.forwarding": "1",
	}
	if len(ts.Sysctls) != len(wantSysctls) {
		t.Errorf("tailscale sysctls = %v, want %v", ts.Sysctls, wantSysctls)
	}
	for k, want := range wantSysctls {
		if ts.Sysctls[k] != want {
			t.Errorf("tailscale sysctl %s = %q, want %q", k, ts.Sysctls[k], want)
		}
	}
	if !slices.Contains(ts.SecurityOpt, "no-new-privileges:true") {
		t.Error("tailscale: no-new-privileges not set")
	}
	if ts.MemLimit != "128m" {
		t.Errorf("tailscale mem_limit = %q, want 128m", ts.MemLimit)
	}
	if len(ts.Ports) != 0 {
		t.Errorf("tailscale ports = %v, want none", ts.Ports)
	}
	wantTSEnv := map[string]string{
		"TS_HOSTNAME":     "${TAILSCALE_HOSTNAME:-nestor}",
		"TS_AUTHKEY":      "${TS_AUTHKEY:-}",
		"TS_EXTRA_ARGS":   "--advertise-exit-node ${TS_EXTRA_ARGS:-}",
		"TS_STATE_DIR":    "/var/lib/tailscale",
		"TS_USERSPACE":    "false",
		"TS_SERVE_CONFIG": "/config/serve.json",
	}
	if len(ts.Environment) != len(wantTSEnv) {
		t.Errorf("tailscale environment = %v, want strictly %v (zero Nestor secrets)", ts.Environment, wantTSEnv)
	}
	for k, want := range wantTSEnv {
		if ts.Environment[k] != want {
			t.Errorf("tailscale env %s = %q, want %q", k, ts.Environment[k], want)
		}
	}
	for _, wantVol := range []string{"./tailscale:/config:ro", "tailscale-state:/var/lib/tailscale"} {
		if !slices.Contains(ts.Volumes, wantVol) {
			t.Errorf("tailscale missing volume %q in %v", wantVol, ts.Volumes)
		}
	}
	if _, ok := c.Volumes["tailscale-state"]; !ok {
		t.Error("missing top-level volume tailscale-state")
	}

	serveRaw, err := os.ReadFile("tailscale/serve.json")
	if err != nil {
		t.Fatalf("read tailscale/serve.json: %v", err)
	}
	var serveCfg struct {
		TCP map[string]struct {
			HTTPS bool `json:"HTTPS"`
		} `json:"TCP"`
		Web map[string]struct {
			Handlers map[string]struct {
				Proxy string `json:"Proxy"`
			} `json:"Handlers"`
		} `json:"Web"`
		AllowFunnel map[string]bool `json:"AllowFunnel"`
	}
	if err := json.Unmarshal(serveRaw, &serveCfg); err != nil {
		t.Fatalf("parse tailscale/serve.json: %v", err)
	}
	if !serveCfg.TCP["443"].HTTPS {
		t.Error("tailscale/serve.json TCP[\"443\"].HTTPS must be true")
	}
	const certHostKey = "${TS_CERT_DOMAIN}:443"
	if got := serveCfg.Web[certHostKey].Handlers["/"].Proxy; got != "http://127.0.0.1:8080" {
		t.Errorf("tailscale/serve.json Web[%q].Handlers[\"/\"].Proxy = %q, want http://127.0.0.1:8080", certHostKey, got)
	}
	if funnel, ok := serveCfg.AllowFunnel[certHostKey]; !ok || funnel {
		t.Errorf("tailscale/serve.json AllowFunnel[%q] = %v (present=%v), want explicitly false", certHostKey, funnel, ok)
	}

	caddy, ok := c.Services["caddy"]
	if !ok {
		t.Fatal("missing caddy service")
	}
	if !strings.HasPrefix(caddy.Image, "caddy:") || !strings.Contains(caddy.Image, "@sha256:") {
		t.Errorf("caddy image %q must be pinned by @sha256 digest", caddy.Image)
	}
	if caddy.NetworkMode != "service:tailscale" {
		t.Errorf("caddy network_mode = %q, want service:tailscale", caddy.NetworkMode)
	}
	if len(caddy.Networks) != 0 {
		t.Errorf("caddy networks = %v, want none when sharing tailscale netns", caddy.Networks)
	}
	if _, ok := caddy.DependsOn["tailscale"]; !ok {
		t.Errorf("caddy depends_on = %v, want tailscale", caddy.DependsOn)
	}
	if len(caddy.Ports) != 0 {
		t.Errorf("caddy ports = %v, want none", caddy.Ports)
	}
	if len(caddy.Environment) != 0 {
		t.Errorf("caddy environment = %v, want zero env vars", caddy.Environment)
	}
	if !slices.Contains(caddy.CapDrop, "ALL") {
		t.Error("caddy: capabilities not dropped")
	}
	// /usr/bin/caddy carries cap_net_bind_service=ep in upstream Alpine; under cap_drop: [ALL] +
	// no-new-privileges:true, Linux rejects execve with EPERM unless NET_BIND_SERVICE is permitted.
	if !slices.Equal(caddy.CapAdd, []string{"NET_BIND_SERVICE"}) {
		t.Errorf("caddy cap_add = %v, want [NET_BIND_SERVICE]", caddy.CapAdd)
	}
	if !slices.Contains(caddy.SecurityOpt, "no-new-privileges:true") {
		t.Error("caddy: no-new-privileges not set")
	}
	if caddy.MemLimit != "128m" {
		t.Errorf("caddy mem_limit = %q, want 128m", caddy.MemLimit)
	}
	for _, wantVol := range []string{"./Caddyfile:/etc/caddy/Caddyfile:ro", "caddy-data:/data", "caddy-config:/config"} {
		if !slices.Contains(caddy.Volumes, wantVol) {
			t.Errorf("caddy missing volume %q in %v", wantVol, caddy.Volumes)
		}
	}
}

func TestNestorHTTPConfigScopedAndZeroPublishedPorts(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose file: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse compose file: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	if nestor.MemLimit != "1g" {
		t.Errorf("nestor mem_limit = %q, want 1g", nestor.MemLimit)
	}
	if len(nestor.Ports) != 0 {
		t.Errorf("nestor must publish zero ports, got %v", nestor.Ports)
	}
	if !slices.Contains(nestor.Networks, "web") {
		t.Error("nestor is not attached to web network")
	}
	if got := nestor.Environment["HTTP_LISTEN_ADDR"]; got != "${HTTP_LISTEN_ADDR:-:8080}" {
		t.Errorf("nestor HTTP_LISTEN_ADDR = %q, want ${HTTP_LISTEN_ADDR:-:8080}", got)
	}
	if got := nestor.Environment["HTTP_TRUST_PROXY_HEADERS"]; got != "true" {
		t.Errorf("nestor HTTP_TRUST_PROXY_HEADERS = %q, want true", got)
	}
	if _, exists := nestor.Environment["HTTP_SESSION_TTL"]; !exists {
		t.Error("nestor missing HTTP_SESSION_TTL")
	}
	if _, exists := nestor.Environment["HTTP_INSECURE_COOKIE"]; exists {
		t.Error("nestor Compose service must not enable HTTP_INSECURE_COOKIE")
	}

	for name, s := range c.Services {
		if name == "nestor" {
			continue
		}
		for k := range s.Environment {
			if strings.HasPrefix(k, "HTTP_") {
				t.Errorf("service %q must not define %s", name, k)
			}
		}
	}

	caddyfile, err := os.ReadFile("Caddyfile")
	if err != nil {
		t.Fatalf("read Caddyfile: %v", err)
	}
	cf := string(caddyfile)
	for _, want := range []string{
		"admin off",
		"auto_https off",
		"trusted_proxies static 127.0.0.1/32 ::1/128",
		"trusted_proxies_strict",
		":8080 {",
		"bind 127.0.0.1",
		"encode zstd gzip",
		"reverse_proxy nestor:8080",
		"header_up X-Forwarded-For {client_ip}",
	} {
		if !strings.Contains(cf, want) {
			t.Errorf("Caddyfile missing %q", want)
		}
	}
	for _, forbidden := range []string{"get_certificate tailscale", "CADDY_DOMAIN"} {
		if strings.Contains(cf, forbidden) {
			t.Errorf("Caddyfile must not contain %q", forbidden)
		}
	}
}

func TestComposeConfigValid(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}

	envRaw, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	envVals := make(map[string]string)
	for _, line := range strings.Split(string(envRaw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			envVals[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	reqVarRe := regexp.MustCompile(`\$\{([A-Z0-9_]+):\?[^}]*\}`)
	for _, match := range reqVarRe.FindAllStringSubmatch(string(raw), -1) {
		name := match[1]
		if envVals[name] == "" {
			t.Errorf(".env.example missing non-empty required variable %s", name)
		}
	}

	for name, s := range c.Services {
		for dep := range s.DependsOn {
			if _, ok := c.Services[dep]; !ok {
				t.Errorf("service %s depends_on unknown service %s", name, dep)
			}
		}
		for _, netName := range s.Networks {
			if netName == "default" {
				continue
			}
			if _, ok := c.Networks[netName]; !ok {
				t.Errorf("service %s references undefined network %s", name, netName)
			}
		}
		for _, vol := range s.Volumes {
			src, _, ok := strings.Cut(vol, ":")
			if !ok {
				continue
			}
			if strings.HasPrefix(src, "./") || strings.HasPrefix(src, "../") {
				if _, err := os.Stat(filepath.Clean(src)); err != nil {
					t.Errorf("service %s bind-mount source %q missing: %v", name, src, err)
				}
			} else if !strings.HasPrefix(src, "/") && !strings.HasPrefix(src, "${") {
				if _, ok := c.Volumes[src]; !ok {
					t.Errorf("service %s references undefined named volume %s", name, src)
				}
			}
		}
	}
}

func TestTitleModelScopedToNestor(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}

	nestorEnv := c.Services["nestor"].Environment
	if got := nestorEnv["TITLE_MODEL"]; got != "${TITLE_MODEL:-}" {
		t.Errorf("nestor.environment[TITLE_MODEL] = %q, want %q", got, "${TITLE_MODEL:-}")
	}

	for name, s := range c.Services {
		if name == "nestor" {
			continue
		}
		if _, ok := s.Environment["TITLE_MODEL"]; ok {
			t.Errorf("service %s must not receive TITLE_MODEL", name)
		}
	}

	envRaw, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	var foundTitleModel bool
	for _, line := range strings.Split(string(envRaw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if k, v, ok := strings.Cut(trimmed, "="); ok && strings.TrimSpace(k) == "TITLE_MODEL" {
			foundTitleModel = true
			if strings.TrimSpace(v) != "" {
				t.Errorf(".env.example TITLE_MODEL = %q, want empty default", v)
			}
		}
	}
	if !foundTitleModel {
		t.Error(".env.example missing TITLE_MODEL=")
	}
}

func TestComposeConfigValidAndMemoryLimits(t *testing.T) {
	raw, err := os.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	var c compose
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse docker-compose.yml: %v", err)
	}

	nestor, ok := c.Services["nestor"]
	if !ok {
		t.Fatal("missing nestor service")
	}
	if nestor.MemLimit != "1g" {
		t.Errorf("nestor mem_limit = %q, want 1g", nestor.MemLimit)
	}
	if got := nestor.Environment["GOMEMLIMIT"]; got != "800MiB" {
		t.Errorf("nestor GOMEMLIMIT = %q, want 800MiB", got)
	}

	sandboxd, ok := c.Services["sandboxd"]
	if !ok {
		t.Fatal("missing sandboxd service")
	}
	if sandboxd.MemLimit != "128m" {
		t.Errorf("sandboxd mem_limit = %q, want 128m", sandboxd.MemLimit)
	}
	if got := sandboxd.Environment["GOMEMLIMIT"]; got != "96MiB" {
		t.Errorf("sandboxd GOMEMLIMIT = %q, want 96MiB", got)
	}
}

func TestSystemPromptWithin4096Bytes(t *testing.T) {
	loaded, err := prompt.LoadFile(filepath.Join("..", "config", "system_prompt.md"))
	if err != nil {
		t.Fatalf("LoadFile(config/system_prompt.md): %v", err)
	}
	if loaded.Bytes == 0 || loaded.Bytes > prompt.MaxBytes {
		t.Fatalf("system_prompt.md bytes = %d, want 1..%d", loaded.Bytes, prompt.MaxBytes)
	}
	for _, want := range []string{"mail_read_attachment", "mail_create_draft", "mail_send"} {
		if !strings.Contains(loaded.Text, want) {
			t.Errorf("system_prompt.md missing guidance mentioning %q", want)
		}
	}
}
