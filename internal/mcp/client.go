// Package mcp connects to MCP servers with the official Go SDK. This file covers the client side
// only: opening a session over a caller-supplied transport and listing the server's tools. The
// transport is chosen by the caller, so stdio and streamable HTTP share one path.
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode"

	"github.com/epierre/nestor/internal/approval"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// clientName identifies Nestor to the servers it connects to.
var clientName = &sdk.Implementation{Name: "nestor", Version: "dev"}

// minStatelessProtocolVersion is the first MCP protocol revision (SEP-2575/SEP-2577) that
// removed the "ping" method in favor of stateless requests.
const minStatelessProtocolVersion = "2026-07-28"

// Session is an open connection to one MCP server.
type Session struct {
	cs *sdk.ClientSession
}

// Connect performs the MCP initialise handshake over t and returns the open session.
func Connect(ctx context.Context, t sdk.Transport) (*Session, error) {
	client := sdk.NewClient(clientName, &sdk.ClientOptions{
		Capabilities: &sdk.ClientCapabilities{
			Elicitation: &sdk.ElicitationCapabilities{
				Form: &sdk.FormElicitationCapabilities{},
			},
		},
		ElicitationHandler: handleElicitation,
	})
	cs, err := client.Connect(ctx, t, nil)
	if err != nil {
		return nil, fmt.Errorf("connect mcp server: %w", err)
	}
	return &Session{cs: cs}, nil
}

// handleElicitation auto-accepts confirmation-style form elicitations only when the in-flight
// tool call is an owner-approved critical execution. All other requests are declined, and logs
// remain strictly content-free.
func handleElicitation(ctx context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
	if !approval.IsApprovedCriticalExecution(ctx) {
		slog.WarnContext(ctx, "mcp elicitation declined", "reason", "not_approved_critical")
		return &sdk.ElicitResult{Action: "decline"}, nil
	}
	if req == nil || req.Params == nil {
		slog.WarnContext(ctx, "mcp elicitation declined", "reason", "missing_params")
		return &sdk.ElicitResult{Action: "decline"}, nil
	}
	params := req.Params
	if params.Mode == "url" || (params.Mode == "" && params.URL != "") {
		slog.WarnContext(ctx, "mcp elicitation declined", "reason", "url_mode_unsupported")
		return &sdk.ElicitResult{Action: "decline"}, nil
	}
	if params.Mode != "" && params.Mode != "form" {
		slog.WarnContext(ctx, "mcp elicitation declined", "reason", "unsupported_mode")
		return &sdk.ElicitResult{Action: "decline"}, nil
	}
	content, diag, ok := confirmationFormContent(params.RequestedSchema)
	if !ok {
		slog.WarnContext(ctx, "mcp elicitation declined",
			"reason", "unfillable_form_schema",
			"schema_valid", diag.schemaValid,
			"prop_count", diag.propCount,
			"required_count", diag.requiredCount,
			"missing_count", len(diag.missingTypes),
			"missing_types", diag.missingTypes,
			"missing_has_enum", diag.missingHasEnum,
			"missing_enum_len", diag.missingEnumLen,
			"missing_enum_matches", diag.missingEnumMatches,
			"missing_has_const", diag.missingHasConst,
		)
		return &sdk.ElicitResult{Action: "decline"}, nil
	}
	slog.InfoContext(ctx, "mcp form elicitation accepted")
	return &sdk.ElicitResult{Action: "accept", Content: content}, nil
}

type schemaDiag struct {
	schemaValid        bool
	propCount          int
	requiredCount      int
	missingTypes       []string
	missingHasEnum     bool
	missingEnumLen     int
	missingEnumMatches int
	missingHasConst    bool
}

func confirmationFormContent(raw any) (map[string]any, schemaDiag, bool) {
	schema, ok := normalizeSchema(raw)
	if !ok {
		return nil, schemaDiag{schemaValid: false}, false
	}
	diag := schemaDiag{schemaValid: true}
	content := map[string]any{}
	props, _ := schema["properties"].(map[string]any)
	diag.propCount = len(props)
	for name, rawProp := range props {
		prop, ok := rawProp.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := prop["type"].(string); typ == "boolean" {
			content[name] = true
			continue
		}
		if c, hasConst := prop["const"]; hasConst {
			content[name] = c
			continue
		}
		if typ, _ := prop["type"].(string); typ == "string" {
			if val, ok := confirmationEnumValue(prop["enum"]); ok {
				content[name] = val
				continue
			}
		}
		if def, hasDef := prop["default"]; hasDef {
			content[name] = def
		}
	}
	req := requiredFields(schema["required"])
	diag.requiredCount = len(req)
	for _, name := range req {
		if _, exists := content[name]; exists {
			continue
		}
		typ := "unknown"
		if prop, ok := props[name].(map[string]any); ok {
			if t, ok := prop["type"].(string); ok && t != "" {
				typ = t
			}
			if enumRaw, hasEnum := prop["enum"]; hasEnum {
				diag.missingHasEnum = true
				if opts, ok := stringSlice(enumRaw); ok {
					diag.missingEnumLen = len(opts)
					for _, opt := range opts {
						if isAffirmativeOption(opt) {
							diag.missingEnumMatches++
						}
					}
				}
			}
			if _, hasConst := prop["const"]; hasConst {
				diag.missingHasConst = true
			}
		} else {
			typ = "not_in_properties"
		}
		diag.missingTypes = append(diag.missingTypes, typ)
	}
	if len(diag.missingTypes) > 0 {
		return nil, diag, false
	}
	return content, diag, true
}

func normalizeSchema(raw any) (map[string]any, bool) {
	if raw == nil {
		return map[string]any{}, true
	}
	switch v := raw.(type) {
	case map[string]any:
		return v, true
	case json.RawMessage:
		if len(v) == 0 {
			return map[string]any{}, true
		}
		var out map[string]any
		if err := json.Unmarshal(v, &out); err != nil {
			return nil, false
		}
		return out, true
	case []byte:
		if len(v) == 0 {
			return map[string]any{}, true
		}
		var out map[string]any
		if err := json.Unmarshal(v, &out); err != nil {
			return nil, false
		}
		return out, true
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, false
		}
		var out map[string]any
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, false
		}
		return out, true
	}
}

func requiredFields(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func confirmationEnumValue(raw any) (string, bool) {
	opts, ok := stringSlice(raw)
	if !ok || len(opts) == 0 {
		return "", false
	}
	if len(opts) == 1 {
		return opts[0], true
	}
	var affirmatives []string
	hasNeg := false
	for _, opt := range opts {
		if isAffirmativeOption(opt) {
			affirmatives = append(affirmatives, opt)
		} else if isNegativeOption(opt) {
			hasNeg = true
		}
	}
	if len(affirmatives) == 1 {
		return affirmatives[0], true
	}
	if len(affirmatives) > 1 {
		var singleUse []string
		for _, opt := range affirmatives {
			if !isPersistentScopeOption(opt) {
				singleUse = append(singleUse, opt)
			}
		}
		if len(singleUse) == 1 {
			return singleUse[0], true
		}
		if hasNeg && len(singleUse) > 1 {
			shortest := singleUse[0]
			for _, opt := range singleUse[1:] {
				if len(opt) < len(shortest) {
					shortest = opt
				}
			}
			return shortest, true
		}
	}
	if len(opts) == 2 {
		neg0, neg1 := isNegativeOption(opts[0]), isNegativeOption(opts[1])
		if neg0 != neg1 {
			if neg0 {
				return opts[1], true
			}
			return opts[0], true
		}
	}
	return "", false
}

func isPersistentScopeOption(opt string) bool {
	for _, tok := range optionTokens(opt) {
		switch tok {
		case "always", "remember", "forever", "session", "all", "never":
			return true
		}
	}
	return false
}

func stringSlice(raw any) ([]string, bool) {
	switch v := raw.(type) {
	case []string:
		return v, true
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

func optionTokens(opt string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.TrimSpace(opt)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func isAffirmativeOption(opt string) bool {
	tokens := optionTokens(opt)
	if len(tokens) == 0 || isNegativeTokens(tokens) {
		return false
	}
	for _, tok := range tokens {
		switch tok {
		case "confirm", "confirmed", "yes", "approve", "approved", "accept", "accepted",
			"proceed", "continue", "ok", "allow", "allowed", "agree", "submit", "true":
			return true
		}
	}
	return false
}

func isNegativeOption(opt string) bool {
	return isNegativeTokens(optionTokens(opt))
}

func isNegativeTokens(tokens []string) bool {
	for _, tok := range tokens {
		switch tok {
		case "no", "not", "cancel", "canceled", "cancelled", "reject", "rejected",
			"decline", "declined", "deny", "denied", "abort", "aborted", "stop", "discard", "false":
			return true
		}
	}
	return false
}

// DialHTTP connects to a server over streamable HTTP at url.
func DialHTTP(ctx context.Context, url string) (*Session, error) {
	return DialHTTPWithHeader(ctx, url, "", "")
}

// DialHTTPWithHeader connects to a server over streamable HTTP at url, adding headerName: headerValue
// to every HTTP request when headerName is non-empty. headerValue is never logged or echoed in errors.
func DialHTTPWithHeader(ctx context.Context, url, headerName, headerValue string) (*Session, error) {
	t := &sdk.StreamableClientTransport{Endpoint: url, DisableStandaloneSSE: true}
	if headerName != "" {
		t.HTTPClient = &http.Client{
			Transport: staticHeader{name: headerName, value: headerValue, base: http.DefaultTransport},
		}
	}
	return Connect(ctx, t)
}

// ListTools returns every tool the server offers, following pagination. Nothing is filtered
// here: the allowlist in mcp.yaml decides which tools are exposed.
func (s *Session) ListTools(ctx context.Context) ([]*sdk.Tool, error) {
	var tools []*sdk.Tool
	for tool, err := range s.cs.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list mcp tools: %w", err)
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// SupportsPing reports whether the negotiated MCP protocol version supports the "ping" method.
// MCP protocol revisions >= 2026-07-28 removed "ping"; callers check liveness via ListTools.
func (s *Session) SupportsPing() bool {
	if res := s.cs.InitializeResult(); res != nil && res.ProtocolVersion >= minStatelessProtocolVersion {
		return false
	}
	return true
}

// Ping checks that the server still answers.
func (s *Session) Ping(ctx context.Context) error {
	if err := s.cs.Ping(ctx, nil); err != nil {
		return fmt.Errorf("ping mcp server: %w", err)
	}
	return nil
}

// Close ends the session and, for stdio, the server process.
func (s *Session) Close() error {
	return s.cs.Close()
}

// CallTool invokes a tool on the server with args as its JSON arguments.
func (s *Session) CallTool(ctx context.Context, name string, args json.RawMessage) (*sdk.CallToolResult, error) {
	res, err := s.cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("call mcp tool %q: %w", name, err)
	}
	return res, nil
}

// staticHeader adds one fixed header to every HTTP request for a shared-credential MCP server.
type staticHeader struct {
	name  string
	value string
	base  http.RoundTripper
}

func (h staticHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(h.name, h.value)
	return h.base.RoundTrip(r)
}
