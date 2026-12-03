package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mcp/config"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// namespaceSep joins the server name and the remote tool name, so an MCP tool can never take the
// name of a built-in or of another server's tool.
const namespaceSep = "__"

// Limits used when mcp.yaml leaves timeout or max_result_bytes at zero.
const (
	defaultTimeout        = 10 * time.Second
	defaultMaxResultBytes = 64 << 10
)

// PinStore records the versions of each MCP tool seen on connect and the one an administrator
// approved. postgres.Store implements it.
type PinStore interface {
	RecordToolSeen(ctx context.Context, live store.ToolPin) (store.ToolPinState, error)
}

// Alerter tells the host administrator about MCP tools that wait for approval.
type Alerter interface {
	AlertAdmin(ctx context.Context, text string) error
}

// UserNotifier sends a message to one user. telegram.Channel implements it.
type UserNotifier interface {
	NotifyUser(ctx context.Context, user identity.UserID, text string) error
}

// AdminAlerts sends MCP alerts to the host administrator, the user in ADMIN_USER_ID. The role is
// for alerts only and grants no access to other users' data.
type AdminAlerts struct {
	Notifier UserNotifier
	Admin    identity.UserID
}

// AlertAdmin implements Alerter.
func (a AdminAlerts) AlertAdmin(ctx context.Context, text string) error {
	return a.Notifier.NotifyUser(ctx, a.Admin, text)
}

// connector gives the session a call runs on.
type connector interface {
	sessionFor(ctx context.Context) (*Session, error)
}

// credentialChecker is implemented by a connector whose server needs a per-user credential.
type credentialChecker interface {
	HasCredential(ctx context.Context, user identity.UserID) bool
}

// fixedSession serves every call on one session: a server without per-user credentials.
type fixedSession struct{ s *Session }

func (f fixedSession) sessionFor(context.Context) (*Session, error) { return f.s, nil }

// Registrar adds the allowlisted tools of MCP servers to Registry, named <server>__<tool>. A tool
// is registered only after an administrator approves its description and schema; once approved, it
// stays active using its approved description and schema even if the live server changes, until
// re-approved or revoked. Risk comes from the configuration, and annotations the server sends are
// ignored. Alerts may be nil, in which case alerts are only logged.
type Registrar struct {
	Registry *tools.Registry
	Pins     PinStore
	Alerts   Alerter
}

type registeredPin struct {
	hash    string
	drifted bool
}

// Register adds server's approved tools, with every call running on s. A tool that the server
// does not offer, or whose name is already registered, is an error.
func (r *Registrar) Register(ctx context.Context, server config.Server, s *Session) error {
	_, err := r.register(ctx, server, s, fixedSession{s}, nil, false)
	return err
}

// RegisterUser is Register for a per_user server with header delivery: each call runs on the
// session of the user in its context. The tool list is read as the user in ctx, who must have a
// stored credential.
func (r *Registrar) RegisterUser(ctx context.Context, server config.Server, users *UserConnector) error {
	listing, err := users.sessionFor(ctx)
	if err != nil {
		return fmt.Errorf("server %q: %w", server.Name, err)
	}
	_, err = r.register(ctx, server, listing, users, nil, false)
	return err
}

type changedToolSummary struct {
	name string
	kind string
}

// register reconciles server's allowlisted tools against Registry and returns all tools now
// registered keyed by <server>__<tool> (also on error, so a caller can remove them cleanly).
// Pre-existing tools in current whose approved pin hash and drift state changed are replaced
// atomically in place.
func (r *Registrar) register(
	ctx context.Context,
	server config.Server,
	listing *Session,
	conn connector,
	current map[string]registeredPin,
	startup bool,
) (next map[string]registeredPin, err error) {
	offered, err := listing.ListTools(ctx)
	if err != nil {
		return nil, fmt.Errorf("server %q: %w", server.Name, err)
	}
	byName := make(map[string]*sdk.Tool, len(offered))
	for _, t := range offered {
		byName[t.Name] = t
	}

	toolNames := make([]string, 0, len(server.Tools))
	for name := range server.Tools {
		toolNames = append(toolNames, name)
	}
	slices.Sort(toolNames)

	type liveTool struct {
		name string
		cfg  config.Tool
		pin  store.ToolPin
	}
	liveTools := make([]liveTool, 0, len(toolNames))
	for _, name := range toolNames {
		remote, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("server %q does not offer allowlisted tool %q", server.Name, name)
		}
		schema, err := json.Marshal(remote.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("server %q tool %q: marshal input schema: %w", server.Name, name, err)
		}
		liveTools = append(liveTools, liveTool{
			name: name,
			cfg:  server.Tools[name],
			pin: store.ToolPin{
				Server:      server.Name,
				Tool:        name,
				Description: remote.Description,
				SchemaJSON:  schema,
				Hash:        pinHash(remote.Description, schema),
			},
		})
	}

	var (
		newTools     []string
		changedTools []changedToolSummary
	)
	defer func() {
		if len(newTools) > 0 || len(changedTools) > 0 {
			r.sendSummaryAlert(ctx, server.Name, newTools, changedTools)
		}
	}()

	next = make(map[string]registeredPin, len(liveTools))
	for _, lt := range liveTools {
		state, err := r.Pins.RecordToolSeen(ctx, lt.pin)
		if err != nil {
			return next, fmt.Errorf("server %q tool %q: record pin: %w", server.Name, lt.name, err)
		}
		pin := state.Approved
		if pin == nil {
			slog.WarnContext(ctx, "mcp tool waiting for approval", "server", server.Name, "tool", lt.name)
			if startup || state.NewlySeen {
				newTools = append(newTools, lt.name)
			}
			continue
		}

		drifted := pin.Hash != lt.pin.Hash
		if drifted {
			slog.WarnContext(ctx, "mcp tool pin mismatch: keeping approved pin active",
				"server", server.Name, "tool", lt.name, "pinned_hash", pin.Hash, "live_hash", lt.pin.Hash)
			if startup || state.NewlySeen {
				changedTools = append(changedTools, changedToolSummary{
					name: lt.name,
					kind: driftKind(*pin, lt.pin),
				})
			}
		} else if state.NewlySeen {
			slog.InfoContext(ctx, "mcp tool matches approved pin again",
				"server", server.Name, "tool", lt.name, "pinned_hash", pin.Hash)
		}

		fullName := server.Name + namespaceSep + lt.name
		desired := registeredPin{hash: pin.Hash, drifted: drifted}
		adapted := &adapterTool{
			server:      server.Name,
			remote:      lt.name,
			name:        fullName,
			risk:        lt.cfg.Risk,
			description: pin.Description,
			schema:      pin.SchemaJSON,
			pinHash:     pin.Hash,
			drifted:     drifted,
			conn:        conn,
			timeout:     orDefault(server.Timeout, defaultTimeout),
			maxBytes:    orDefault(server.MaxResultBytes, defaultMaxResultBytes),
			users:       server.Users,
		}
		if prev, ok := current[fullName]; ok {
			if prev != desired {
				if err := r.Registry.Replace(adapted); err != nil {
					return next, fmt.Errorf("replace %q: %w", adapted.name, err)
				}
				if prev.hash != desired.hash {
					slog.InfoContext(ctx, "mcp tool pin updated",
						"server", server.Name, "tool", lt.name,
						"old_hash", prev.hash, "new_hash", desired.hash)
				}
			}
			next[fullName] = desired
			continue
		}
		if err := r.Registry.Register(adapted); err != nil {
			return next, fmt.Errorf("register %q: %w", adapted.name, err)
		}
		next[fullName] = desired
	}
	return next, nil
}

// adapterTool exposes one allowlisted MCP tool as a registry tool.
type adapterTool struct {
	server string
	remote string // the tool's name on the server
	name   string // the registered name, <server>__<remote>
	risk   tools.Risk
	// description and schema are the pinned ones; the live text is never sent to the model.
	description string
	schema      json.RawMessage
	pinHash     string
	drifted     bool
	conn        connector
	timeout     time.Duration
	maxBytes    int
	users       []string // the server's users list from mcp.yaml: user IDs, or "*"
}

// EnabledFor reports whether the server is enabled for user by the users list in mcp.yaml and, for
// a per_user server, whether user has a stored credential for it.
func (t *adapterTool) EnabledFor(ctx context.Context, user identity.UserID) bool {
	if !t.listed(user) {
		return false
	}
	if checker, ok := t.conn.(credentialChecker); ok {
		return checker.HasCredential(ctx, user)
	}
	return true
}

func (t *adapterTool) listed(user identity.UserID) bool {
	return config.UsersInclude(t.users, user)
}

func (t *adapterTool) Name() string            { return t.name }
func (t *adapterTool) Description() string     { return t.description }
func (t *adapterTool) Schema() json.RawMessage { return t.schema }
func (t *adapterTool) Risk() tools.Risk        { return t.risk }

// Preview renders the namespaced tool name and, when non-empty, sorted key: <json> lines
// without echoing untrusted argument content on validation failures.
func (t *adapterTool) Preview(args json.RawMessage) (string, error) {
	header := "tool " + t.name
	if len(bytes.TrimSpace(args)) == 0 {
		return header, nil
	}
	obj, err := parseStrictJSONObject(args)
	if err != nil {
		return "", err
	}
	if len(obj) == 0 {
		return header, nil
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var b strings.Builder
	b.WriteString(header)
	for _, k := range keys {
		renderedKey, err := formatPreviewKey(k)
		if err != nil {
			return "", fmt.Errorf("%w: invalid preview key", tools.ErrValidation)
		}
		renderedVal, err := encodeCompactJSON(obj[k])
		if err != nil {
			return "", fmt.Errorf("%w: invalid preview value", tools.ErrValidation)
		}
		b.WriteByte('\n')
		b.WriteString(renderedKey)
		b.WriteString(": ")
		b.WriteString(renderedVal)
	}
	return b.String(), nil
}

func parseStrictJSONObject(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("%w: arguments must be a JSON object", tools.ErrValidation)
	}
	obj, err := decodeStrictObjectBody(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("%w: trailing JSON tokens", tools.ErrValidation)
		}
		return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
	}
	return obj, nil
}

func decodeStrictObjectBody(dec *json.Decoder) (map[string]any, error) {
	obj := make(map[string]any)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
		}
		key, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
		}
		if _, dup := obj[key]; dup {
			return nil, fmt.Errorf("%w: duplicate JSON key", tools.ErrValidation)
		}
		val, err := decodeStrictValue(dec)
		if err != nil {
			return nil, err
		}
		obj[key] = val
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
	}
	return obj, nil
}

func decodeStrictValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		return decodeStrictObjectBody(dec)
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			elem, err := decodeStrictValue(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		end, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
		}
		if endDelim, ok := end.(json.Delim); !ok || endDelim != ']' {
			return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("%w: invalid JSON", tools.ErrValidation)
	}
}

func encodeCompactJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func formatPreviewKey(k string) (string, error) {
	if isSafePreviewKey(k) {
		return k, nil
	}
	quoted, err := encodeCompactJSON(k)
	if err != nil {
		return "", err
	}
	return escapeKeyFormatChars(quoted), nil
}

func isSafePreviewKey(k string) bool {
	if k == "" || strings.TrimSpace(k) != k {
		return false
	}
	for _, r := range k {
		if r == ':' || r == '"' || unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

func escapeKeyFormatChars(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r) {
			if r <= 0xFFFF {
				fmt.Fprintf(&b, "\\u%04x", r)
			} else {
				r1, r2 := utf16.EncodeRune(r)
				fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// toolResultError carries the text of an MCP IsError result for persistence in tool_calls and
// pending_actions while redacting untrusted server text if logged directly through slog.
type toolResultError struct {
	text string
}

func (e *toolResultError) Error() string {
	return e.text
}

func (e *toolResultError) LogValue() slog.Value {
	return slog.StringValue("mcp tool returned error")
}

// Execute calls the tool under the server's timeout. A timeout or a transport failure is an error;
// a result longer than the size cap is cut and marked as truncated.
func (t *adapterTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	callCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	if t.risk != tools.RiskCritical {
		callCtx = approval.WithoutApprovedCriticalExecution(callCtx)
	}

	session, err := t.conn.sessionFor(callCtx)
	if err != nil {
		return tools.Result{}, fmt.Errorf("mcp tool %s: %w", t.name, err)
	}
	res, err := session.CallTool(callCtx, t.remote, args)
	if err != nil {
		reason := "transport_error"
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}
		slog.WarnContext(ctx, "mcp tool call failed",
			"server", t.server, "tool", t.name,
			"pin_hash", t.pinHash, "pin_drifted", t.drifted, "reason", reason)
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return tools.Result{}, fmt.Errorf("mcp tool %s timed out after %s: %w", t.name, t.timeout, context.DeadlineExceeded)
		}
		return tools.Result{}, err
	}
	text := resultText(res)
	if res.IsError {
		slog.WarnContext(ctx, "mcp tool returned error",
			"server", t.server, "tool", t.name,
			"pin_hash", t.pinHash, "pin_drifted", t.drifted, "reason", "is_error")
		return tools.Result{}, &toolResultError{text: text}
	}
	content, truncated := capResult(text, t.maxBytes)
	return tools.Result{Content: content, Truncated: truncated}, nil
}

// capResult returns text unchanged when it fits in max bytes. Otherwise it returns the longest
// valid UTF-8 prefix that fits, followed by a marker giving the number of bytes left out, and
// reports that the text was truncated.
func capResult(text string, max int) (string, bool) {
	if len(text) <= max {
		return text, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return fmt.Sprintf("%s\n[truncated: %d bytes omitted]", text[:cut], len(text)-cut), true
}

const maxAlertUTF16 = 3800

func (r *Registrar) sendSummaryAlert(ctx context.Context, server string, newTools []string, changedTools []changedToolSummary) {
	if r.Alerts == nil {
		changedNames := make([]string, 0, len(changedTools))
		for _, c := range changedTools {
			changedNames = append(changedNames, c.name)
		}
		slog.InfoContext(ctx, "mcp tool summary pending",
			"server", server, "new_tools", newTools, "changed_tools", changedNames)
		return
	}
	msg := formatServerSummaryAlert(server, newTools, changedTools)
	for _, chunk := range splitAlertChunks(msg, maxAlertUTF16) {
		if err := r.Alerts.AlertAdmin(ctx, chunk); err != nil {
			slog.ErrorContext(ctx, "mcp admin alert not sent",
				"server", server, "new_tools", len(newTools), "changed_tools", len(changedTools), "error", err)
			return
		}
	}
}

func formatServerSummaryAlert(server string, newTools []string, changedTools []changedToolSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "MCP server %s:\n", server)
	allTools := make([]string, 0, len(newTools)+len(changedTools))
	if len(newTools) > 0 {
		fmt.Fprintf(&b, "- Awaiting approval (disabled): %s\n", strings.Join(newTools, ", "))
		allTools = append(allTools, newTools...)
	}
	changedNames := make([]string, 0, len(changedTools))
	if len(changedTools) > 0 {
		labels := make([]string, 0, len(changedTools))
		for _, c := range changedTools {
			labels = append(labels, fmt.Sprintf("%s (%s)", c.name, c.kind))
			changedNames = append(changedNames, c.name)
		}
		fmt.Fprintf(&b, "- Changed (active using previous pin): %s\n", strings.Join(labels, ", "))
		allTools = append(allTools, changedNames...)
	}
	slices.Sort(allTools)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "Inspect: nestor mcp status %s\n", server)
	fmt.Fprintf(&b, "Review & approve: nestor mcp approve %s %s", server, strings.Join(allTools, " "))
	if len(changedNames) > 0 {
		fmt.Fprintf(&b, "\nDisable changed: nestor mcp revoke %s %s", server, strings.Join(changedNames, " "))
	}
	return b.String()
}

func splitAlertChunks(text string, maxUTF16 int) []string {
	if utf16RuneLen(text) <= maxUTF16 {
		return []string{text}
	}
	lines := strings.Split(text, "\n")
	var (
		chunks []string
		cur    strings.Builder
	)
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
	}
	for _, line := range lines {
		add := line
		if cur.Len() > 0 {
			add = "\n" + line
		}
		if cur.Len() > 0 && utf16RuneLen(cur.String())+utf16RuneLen(add) > maxUTF16 {
			flush()
			add = line
		}
		if utf16RuneLen(add) > maxUTF16 {
			flush()
			chunks = append(chunks, splitLongUTF16(add, maxUTF16)...)
			continue
		}
		cur.WriteString(add)
	}
	flush()
	return chunks
}

func splitLongUTF16(s string, maxUTF16 int) []string {
	var (
		out   []string
		b     strings.Builder
		units int
	)
	for _, r := range s {
		n := utf16.RuneLen(r)
		if units+n > maxUTF16 && b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
			units = 0
		}
		b.WriteRune(r)
		units += n
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

func utf16RuneLen(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

func driftKind(approved, live store.ToolPin) string {
	descChanged := approved.Description != live.Description
	schemaChanged := !schemasEqual(approved.SchemaJSON, live.SchemaJSON)
	switch {
	case descChanged && schemaChanged:
		return "description + schema"
	case descChanged:
		return "description"
	case schemaChanged:
		return "schema"
	default:
		return "definition"
	}
}

func schemasEqual(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	ca, errA := json.Marshal(va)
	cb, errB := json.Marshal(vb)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// pinHash identifies a tool's description and schema together.
func pinHash(description string, schema []byte) string {
	h := sha256.New()
	h.Write([]byte(description))
	h.Write([]byte{0})
	h.Write(schema)
	return hex.EncodeToString(h.Sum(nil))
}

func orDefault[T comparable](v, fallback T) T {
	var zero T
	if v == zero {
		return fallback
	}
	return v
}

// resultText joins the text parts of a tool result. Non-text parts are noted, not passed on.
func resultText(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if text, ok := c.(*sdk.TextContent); ok {
			b.WriteString(text.Text)
			continue
		}
		b.WriteString("[non-text content omitted]")
	}
	return b.String()
}
