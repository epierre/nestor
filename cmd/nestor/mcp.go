package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
)

const mcpUsage = `usage:
  nestor mcp status [server]
  nestor mcp approve <server> <tool>...
  nestor mcp revoke <server> <tool>...`

const maxDiffCells = 250_000

// mcpPinStore abstracts MCP pin persistence operations for CLI subcommands.
// postgres.Store implements it.
type mcpPinStore interface {
	GetToolPin(ctx context.Context, server, tool string) (store.ToolPinState, error)
	ListToolPins(ctx context.Context, server string) ([]store.ToolPinState, error)
	ApproveTools(ctx context.Context, server string, approvals []store.ToolPinApproval) ([]store.ToolPin, error)
	RevokeTools(ctx context.Context, server string, tools []string) ([]bool, error)
}

// runMCP handles "nestor mcp ...", reading only DATABASE_URL from getenv so pin management
// works without daemon-only bot or LLM environment variables.
func runMCP(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout io.Writer) error {
	cmd, server, toolNames, err := parseMCPCommand(args)
	if err != nil {
		return err
	}
	dbURL := strings.TrimSpace(getenv("DATABASE_URL"))
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	st, err := postgres.Open(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	return executeMCPCommand(ctx, st, cmd, server, toolNames, stdin, stdout)
}

func mcpCommand(ctx context.Context, pins mcpPinStore, args []string, stdin io.Reader, stdout io.Writer) error {
	cmd, server, toolNames, err := parseMCPCommand(args)
	if err != nil {
		return err
	}
	return executeMCPCommand(ctx, pins, cmd, server, toolNames, stdin, stdout)
}

func parseMCPCommand(args []string) (cmd, server string, toolNames []string, err error) {
	if len(args) == 0 {
		return "", "", nil, errors.New(mcpUsage)
	}
	switch args[0] {
	case "status":
		if len(args) > 2 {
			return "", "", nil, errors.New(mcpUsage)
		}
		if len(args) == 2 {
			if strings.HasPrefix(args[1], "-") {
				return "", "", nil, errors.New(mcpUsage)
			}
			server = args[1]
		}
		return "status", server, nil, nil
	case "approve":
		for _, a := range args[1:] {
			if a == "--yes" || a == "-y" {
				return "", "", nil, errors.New("non-interactive --yes/-y confirmation is not supported; review the diff and confirm interactively")
			}
			if strings.HasPrefix(a, "-") {
				return "", "", nil, errors.New(mcpUsage)
			}
		}
		if len(args) < 3 {
			return "", "", nil, errors.New(mcpUsage)
		}
		return "approve", args[1], dedupeStrings(args[2:]), nil
	case "revoke":
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "-") {
				return "", "", nil, errors.New(mcpUsage)
			}
		}
		if len(args) < 3 {
			return "", "", nil, errors.New(mcpUsage)
		}
		return "revoke", args[1], dedupeStrings(args[2:]), nil
	default:
		return "", "", nil, errors.New(mcpUsage)
	}
}

func dedupeStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func executeMCPCommand(
	ctx context.Context,
	pins mcpPinStore,
	cmd, server string,
	toolNames []string,
	stdin io.Reader,
	stdout io.Writer,
) error {
	switch cmd {
	case "status":
		return runMCPStatus(ctx, pins, server, stdout)
	case "approve":
		return runMCPApprove(ctx, pins, server, toolNames, stdin, stdout)
	case "revoke":
		return runMCPRevoke(ctx, pins, server, toolNames, stdout)
	default:
		return errors.New(mcpUsage)
	}
}

func runMCPStatus(ctx context.Context, pins mcpPinStore, server string, w io.Writer) error {
	states, err := pins.ListToolPins(ctx, server)
	if err != nil {
		return err
	}
	if len(states) == 0 {
		if server == "" {
			_, err = fmt.Fprintln(w, "No MCP tool pins recorded yet.")
		} else {
			_, err = fmt.Fprintf(w, "No MCP tool pins recorded for server %s.\n", escapeTerminal(server))
		}
		return err
	}
	for _, st := range states {
		status := "approved"
		details := fmt.Sprintf("approved=%s seen_at=%s", shortHash(approvedHashOf(st)), formatTS(st.SeenAt))
		if st.Approved == nil {
			status = "unapproved (disabled)"
			details = fmt.Sprintf("seen=%s seen_at=%s", shortHash(st.Seen.Hash), formatTS(st.SeenAt))
		} else if st.Approved.Hash != st.Seen.Hash {
			status = "drifted (serving old pin)"
			details = fmt.Sprintf("approved=%s seen=%s seen_at=%s",
				shortHash(st.Approved.Hash), shortHash(st.Seen.Hash), formatTS(st.SeenAt))
		}
		if _, err := fmt.Fprintf(w, "%s__%s\t%s\t%s\n",
			escapeTerminal(st.Seen.Server), escapeTerminal(st.Seen.Tool), status, details); err != nil {
			return err
		}
	}
	return nil
}

func approvedHashOf(st store.ToolPinState) string {
	if st.Approved == nil {
		return ""
	}
	return st.Approved.Hash
}

func formatTS(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func runMCPApprove(ctx context.Context, pins mcpPinStore, server string, toolNames []string, stdin io.Reader, w io.Writer) error {
	// Fetch and validate every requested tool upfront before printing diffs or prompting.
	states := make([]store.ToolPinState, 0, len(toolNames))
	for _, tool := range toolNames {
		st, err := pins.GetToolPin(ctx, server, tool)
		if errors.Is(err, store.ErrToolPinNotFound) {
			return fmt.Errorf("tool %s %s has not been seen on connect yet; start nestor with it configured first", server, tool)
		}
		if err != nil {
			return err
		}
		states = append(states, st)
	}

	var (
		already      []string
		pending      []store.ToolPinState
		driftedTools []string
	)
	for _, st := range states {
		if st.Approved != nil && st.Approved.Hash == st.Seen.Hash {
			already = append(already, st.Seen.Tool)
			continue
		}
		pending = append(pending, st)
		if st.Approved != nil {
			driftedTools = append(driftedTools, st.Seen.Tool)
		}
	}

	for _, tool := range already {
		if _, err := fmt.Fprintf(w, "%s__%s: already approved (unchanged)\n", server, tool); err != nil {
			return err
		}
	}
	if len(pending) == 0 {
		_, err := fmt.Fprintln(w, "Nothing to approve.")
		return err
	}

	for _, st := range pending {
		if err := renderToolApprovalReview(w, st); err != nil {
			return err
		}
	}

	if _, err := fmt.Fprintf(w, "\nApprove %d tool(s) on %s? [y/N]: ", len(pending), server); err != nil {
		return err
	}
	confirmed, err := readConfirm(stdin)
	if err != nil {
		return err
	}
	if !confirmed {
		if _, err := fmt.Fprintln(w, "Approval cancelled."); err != nil {
			return err
		}
		if len(driftedTools) > 0 {
			if _, err := fmt.Fprintf(w,
				"Warning: changed tool(s) remain active on their previous pin. To disable them, run:\n  nestor mcp revoke %s %s\n",
				server, strings.Join(driftedTools, " ")); err != nil {
				return err
			}
		}
		return nil
	}

	approvals := make([]store.ToolPinApproval, 0, len(pending))
	for _, st := range pending {
		approvals = append(approvals, store.ToolPinApproval{
			Tool:             st.Seen.Tool,
			ExpectedSeenHash: st.Seen.Hash,
		})
	}
	approvedPins, err := pins.ApproveTools(ctx, server, approvals)
	if err != nil {
		return err
	}
	for _, pin := range approvedPins {
		if _, err := fmt.Fprintf(w, "approved %s__%s (%s)\n", pin.Server, pin.Tool, shortHash(pin.Hash)); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(w, "Changes take effect at the next health check or daemon restart.")
	return err
}

func renderToolApprovalReview(w io.Writer, st store.ToolPinState) error {
	fullName := fmt.Sprintf("%s__%s", st.Seen.Server, st.Seen.Tool)
	if st.Approved == nil {
		if _, err := fmt.Fprintf(w, "\n=== %s (new, currently disabled) ===\n", fullName); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "Description:\n%s\n\nInput schema:\n%s\n",
			escapeTerminal(st.Seen.Description),
			escapeTerminal(prettyJSON(st.Seen.SchemaJSON))); err != nil {
			return err
		}
		return nil
	}

	if _, err := fmt.Fprintf(w, "\n=== %s (changed, currently active on previous pin) ===\n", fullName); err != nil {
		return err
	}
	if st.Approved.Description == st.Seen.Description {
		if _, err := fmt.Fprintln(w, "Description: (unchanged)"); err != nil {
			return err
		}
	} else {
		diff := renderLineDiff(escapeTerminal(st.Approved.Description), escapeTerminal(st.Seen.Description))
		if _, err := fmt.Fprintf(w, "Description diff:\n%s\n", diff); err != nil {
			return err
		}
	}

	oldSchema := prettyJSON(st.Approved.SchemaJSON)
	newSchema := prettyJSON(st.Seen.SchemaJSON)
	if oldSchema == newSchema {
		if _, err := fmt.Fprintln(w, "Input schema: (unchanged)"); err != nil {
			return err
		}
		if st.Approved.Description == st.Seen.Description {
			if _, err := fmt.Fprintf(w, "(pin hash changed: %s -> %s; canonical formatting identical)\n",
				shortHash(st.Approved.Hash), shortHash(st.Seen.Hash)); err != nil {
				return err
			}
		}
	} else {
		diff := renderLineDiff(escapeTerminal(oldSchema), escapeTerminal(newSchema))
		if _, err := fmt.Fprintf(w, "Input schema diff:\n%s\n", diff); err != nil {
			return err
		}
	}
	return nil
}

func readConfirm(stdin io.Reader) (bool, error) {
	if stdin == nil {
		return false, errors.New("confirmation aborted on EOF (no stdin); re-run interactively (e.g. docker compose exec -it)")
	}
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && line == "" {
			return false, errors.New("confirmation aborted on EOF; re-run interactively (e.g. docker compose exec -it)")
		}
		if !errors.Is(err, io.EOF) {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

func runMCPRevoke(ctx context.Context, pins mcpPinStore, server string, toolNames []string, w io.Writer) error {
	wasApproved, err := pins.RevokeTools(ctx, server, toolNames)
	if errors.Is(err, store.ErrToolPinNotFound) {
		return fmt.Errorf("tool has not been seen on connect yet (%w)", err)
	}
	if err != nil {
		return err
	}
	for i, tool := range toolNames {
		if wasApproved[i] {
			if _, err := fmt.Fprintf(w, "revoked %s__%s\n", server, tool); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(w, "%s__%s: already unapproved\n", server, tool); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(w, "Changes take effect at the next health check or daemon restart.")
	return err
}

func prettyJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	var v any
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return string(trimmed)
	}
	indented, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return string(trimmed)
	}
	return string(indented)
}

// escapeTerminal visibly escapes control, line/paragraph separator, and format runes (keeping
// intentional '\n' and '\t') so untrusted MCP text cannot spoof terminal output.
func escapeTerminal(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !isDisallowedTerminalRune(r) {
			b.WriteRune(r)
			continue
		}
		if r <= 0xFFFF {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		r1, r2 := utf16.EncodeRune(r)
		fmt.Fprintf(&b, "\\u%04x\\u%04x", r1, r2)
	}
	return b.String()
}

func isDisallowedTerminalRune(r rune) bool {
	if unicode.Is(unicode.Cc, r) {
		return r != '\n' && r != '\t'
	}
	return unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Cf, r)
}

func renderLineDiff(oldText, newText string) string {
	a := strings.Split(oldText, "\n")
	b := strings.Split(newText, "\n")

	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	var out []string
	ctxBeforeStart := max(0, prefix-2)
	if ctxBeforeStart > 0 {
		out = append(out, "  ...")
	}
	for i := ctxBeforeStart; i < prefix; i++ {
		out = append(out, "  "+a[i])
	}

	midA := a[prefix : len(a)-suffix]
	midB := b[prefix : len(b)-suffix]
	if len(midA)*len(midB) > maxDiffCells {
		for _, line := range midA {
			out = append(out, "- "+line)
		}
		for _, line := range midB {
			out = append(out, "+ "+line)
		}
	} else {
		out = append(out, lcsDiffLines(midA, midB)...)
	}

	suffixStart := len(a) - suffix
	ctxAfterEnd := min(len(a), suffixStart+2)
	for i := suffixStart; i < ctxAfterEnd; i++ {
		out = append(out, "  "+a[i])
	}
	if ctxAfterEnd < len(a) {
		out = append(out, "  ...")
	}
	return strings.Join(out, "\n")
}

func lcsDiffLines(a, b []string) []string {
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var lines []string
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case a[i] == b[j]:
			lines = append(lines, "  "+a[i])
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			lines = append(lines, "- "+a[i])
			i++
		default:
			lines = append(lines, "+ "+b[j])
			j++
		}
	}
	for ; i < m; i++ {
		lines = append(lines, "- "+a[i])
	}
	for ; j < n; j++ {
		lines = append(lines, "+ "+b[j])
	}
	_ = slices.Clip(lines)
	return lines
}
