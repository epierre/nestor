package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/store"
)

type fakeMCPPinStore struct {
	rows         map[[2]string]*store.ToolPinState
	approveErr   error
	approveCalls [][]store.ToolPinApproval
	revokeCalls  [][]string
}

func newFakeMCPPinStore(states ...store.ToolPinState) *fakeMCPPinStore {
	rows := make(map[[2]string]*store.ToolPinState, len(states))
	for _, st := range states {
		cp := st
		if st.Approved != nil {
			ap := *st.Approved
			cp.Approved = &ap
		}
		rows[[2]string{st.Seen.Server, st.Seen.Tool}] = &cp
	}
	return &fakeMCPPinStore{rows: rows}
}

func (f *fakeMCPPinStore) GetToolPin(_ context.Context, server, tool string) (store.ToolPinState, error) {
	st, ok := f.rows[[2]string{server, tool}]
	if !ok {
		return store.ToolPinState{}, store.ErrToolPinNotFound
	}
	cp := *st
	if st.Approved != nil {
		ap := *st.Approved
		cp.Approved = &ap
	}
	return cp, nil
}

func (f *fakeMCPPinStore) ListToolPins(_ context.Context, server string) ([]store.ToolPinState, error) {
	var keys [][2]string
	for k := range f.rows {
		if server != "" && k[0] != server {
			continue
		}
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})
	out := make([]store.ToolPinState, 0, len(keys))
	for _, k := range keys {
		st := f.rows[k]
		cp := *st
		if st.Approved != nil {
			ap := *st.Approved
			cp.Approved = &ap
		}
		out = append(out, cp)
	}
	return out, nil
}

func (f *fakeMCPPinStore) ApproveTools(_ context.Context, server string, approvals []store.ToolPinApproval) ([]store.ToolPin, error) {
	if f.approveErr != nil {
		return nil, f.approveErr
	}
	for _, req := range approvals {
		st, ok := f.rows[[2]string{server, req.Tool}]
		if !ok {
			return nil, fmt.Errorf("%s__%s: %w", server, req.Tool, store.ErrToolPinNotFound)
		}
		if st.Seen.Hash != req.ExpectedSeenHash {
			return nil, fmt.Errorf("%s__%s: %w", server, req.Tool, store.ErrToolPinChanged)
		}
	}
	f.approveCalls = append(f.approveCalls, append([]store.ToolPinApproval(nil), approvals...))
	now := time.Now().UTC()
	out := make([]store.ToolPin, 0, len(approvals))
	for _, req := range approvals {
		st := f.rows[[2]string{server, req.Tool}]
		ap := st.Seen
		ap.ApprovedAt = now
		st.Approved = &ap
		out = append(out, ap)
	}
	return out, nil
}

func (f *fakeMCPPinStore) RevokeTools(_ context.Context, server string, tools []string) ([]bool, error) {
	for _, tool := range tools {
		if _, ok := f.rows[[2]string{server, tool}]; !ok {
			return nil, fmt.Errorf("%s__%s: %w", server, tool, store.ErrToolPinNotFound)
		}
	}
	f.revokeCalls = append(f.revokeCalls, append([]string(nil), tools...))
	out := make([]bool, len(tools))
	for i, tool := range tools {
		st := f.rows[[2]string{server, tool}]
		if st.Approved != nil {
			out[i] = true
			st.Approved = nil
		}
	}
	return out, nil
}

func TestMCPStatus(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	st := newFakeMCPPinStore(
		store.ToolPinState{
			Approved: &store.ToolPin{Server: "weather", Tool: "get_forecast", Hash: "aaaa1111bbbb2222", ApprovedAt: now},
			Seen:     store.ToolPin{Server: "weather", Tool: "get_forecast", Hash: "cccc3333dddd4444"},
			SeenAt:   now.Add(time.Minute),
		},
		store.ToolPinState{
			Approved: &store.ToolPin{Server: "weather", Tool: "get_tasks", Hash: "1111aaaa2222bbbb", ApprovedAt: now},
			Seen:     store.ToolPin{Server: "weather", Tool: "get_tasks", Hash: "1111aaaa2222bbbb"},
			SeenAt:   now,
		},
		store.ToolPinState{
			Seen:   store.ToolPin{Server: "timezone", Tool: "get_time", Hash: "9999eeee8888ffff"},
			SeenAt: now,
		},
	)

	var allOut bytes.Buffer
	if err := mcpCommand(context.Background(), st, []string{"status"}, strings.NewReader(""), &allOut); err != nil {
		t.Fatalf("status all: %v", err)
	}
	gotAll := allOut.String()
	for _, want := range []string{
		"timezone__get_time", "unapproved (disabled)",
		"weather__get_forecast", "drifted (serving old pin)",
		"weather__get_tasks", "approved",
	} {
		if !strings.Contains(gotAll, want) {
			t.Errorf("status output lacks %q:\n%s", want, gotAll)
		}
	}
	if len(st.approveCalls) != 0 || len(st.revokeCalls) != 0 {
		t.Error("status mutated store")
	}

	var filtered bytes.Buffer
	if err := mcpCommand(context.Background(), st, []string{"status", "weather"}, strings.NewReader(""), &filtered); err != nil {
		t.Fatalf("status weather: %v", err)
	}
	if strings.Contains(filtered.String(), "timezone__get_time") || !strings.Contains(filtered.String(), "weather__get_forecast") {
		t.Errorf("filtered status unexpected:\n%s", filtered.String())
	}

	var emptyOut bytes.Buffer
	if err := mcpCommand(context.Background(), newFakeMCPPinStore(), []string{"status"}, strings.NewReader(""), &emptyOut); err != nil {
		t.Fatalf("status empty: %v", err)
	}
	if !strings.Contains(emptyOut.String(), "No MCP tool pins") {
		t.Errorf("empty status = %q, want 'No MCP tool pins'", emptyOut.String())
	}

	if err := mcpCommand(context.Background(), st, []string{"status", "a", "b"}, strings.NewReader(""), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("status extra args err = %v, want usage", err)
	}
}

func TestMCPApproveBatchConfirmAndDiff(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	st := newFakeMCPPinStore(
		store.ToolPinState{
			Approved: &store.ToolPin{
				Server:      "weather",
				Tool:        "get_forecast",
				Description: "Forecast v1.",
				SchemaJSON:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
				Hash:        "h1",
				ApprovedAt:  now,
			},
			Seen: store.ToolPin{
				Server:      "weather",
				Tool:        "get_forecast",
				Description: "Forecast v2.\nIncludes rain.",
				SchemaJSON:  json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`),
				Hash:        "h2",
			},
		},
		store.ToolPinState{
			Seen: store.ToolPin{
				Server:      "weather",
				Tool:        "get_tasks",
				Description: "List tasks.",
				SchemaJSON:  json.RawMessage(`{"type":"object"}`),
				Hash:        "ht1",
			},
		},
		store.ToolPinState{
			Approved: &store.ToolPin{
				Server:      "weather",
				Tool:        "get_alerts",
				Description: "Alerts.",
				SchemaJSON:  json.RawMessage(`{"type":"object"}`),
				Hash:        "ha1",
				ApprovedAt:  now,
			},
			Seen: store.ToolPin{
				Server:      "weather",
				Tool:        "get_alerts",
				Description: "Alerts.",
				SchemaJSON:  json.RawMessage(`{"type":"object"}`),
				Hash:        "ha1",
			},
		},
	)

	var out bytes.Buffer
	err := mcpCommand(
		context.Background(),
		st,
		[]string{"approve", "weather", "get_forecast", "get_tasks", "get_alerts", "get_forecast"},
		strings.NewReader("y\n"),
		&out,
	)
	if err != nil {
		t.Fatalf("approve batch: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"weather__get_alerts: already approved (unchanged)",
		"weather__get_forecast",
		"- Forecast v1.",
		"+ Forecast v2.",
		"+ Includes rain.",
		`"city"`,
		`"location"`,
		"weather__get_tasks",
		"List tasks.",
		"Approve 2 tool(s) on weather? [y/N]:",
		"at the next health check or daemon restart",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("approve output lacks %q:\n%s", want, got)
		}
	}
	if len(st.approveCalls) != 1 || len(st.approveCalls[0]) != 2 {
		t.Fatalf("approveCalls = %+v, want 1 call with 2 tools", st.approveCalls)
	}
	if st.approveCalls[0][0] != (store.ToolPinApproval{Tool: "get_forecast", ExpectedSeenHash: "h2"}) ||
		st.approveCalls[0][1] != (store.ToolPinApproval{Tool: "get_tasks", ExpectedSeenHash: "ht1"}) {
		t.Errorf("unexpected CAS approvals: %+v", st.approveCalls[0])
	}

	// Unchanged tool only -> exits 0 without prompting or calling ApproveTools.
	var noopOut bytes.Buffer
	if err := mcpCommand(context.Background(), st, []string{"approve", "weather", "get_alerts"}, strings.NewReader(""), &noopOut); err != nil {
		t.Fatalf("already-approved approve: %v", err)
	}
	if !strings.Contains(noopOut.String(), "Nothing to approve") {
		t.Errorf("already-approved output = %q", noopOut.String())
	}

	// Description unchanged vs schema unchanged labels.
	stDescOnly := newFakeMCPPinStore(store.ToolPinState{
		Approved: &store.ToolPin{Server: "weather", Tool: "d", Description: "Same.", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "1"},
		Seen:     store.ToolPin{Server: "weather", Tool: "d", Description: "Same.", SchemaJSON: json.RawMessage(`{"type":"object","additionalProperties":false}`), Hash: "2"},
	})
	var descOnlyOut bytes.Buffer
	if err := mcpCommand(context.Background(), stDescOnly, []string{"approve", "weather", "d"}, strings.NewReader("yes\n"), &descOnlyOut); err != nil {
		t.Fatalf("schema-only diff: %v", err)
	}
	if !strings.Contains(descOnlyOut.String(), "Description: (unchanged)") {
		t.Errorf("expected 'Description: (unchanged)' in:\n%s", descOnlyOut.String())
	}

	// Reject --yes / -y anywhere and fail upfront on unseen tool before printing diffs.
	for _, badArgs := range [][]string{
		{"approve", "--yes", "weather", "get_forecast"},
		{"approve", "weather", "get_forecast", "-y"},
		{"approve", "weather"},
		{"unknown"},
	} {
		if err := mcpCommand(context.Background(), st, badArgs, strings.NewReader("y\n"), &bytes.Buffer{}); err == nil {
			t.Errorf("expected error for args %v", badArgs)
		}
	}
	var missingOut bytes.Buffer
	err = mcpCommand(context.Background(), newFakeMCPPinStore(store.ToolPinState{
		Seen: store.ToolPin{Server: "weather", Tool: "get_tasks", Description: "List tasks.", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "ht1"},
	}), []string{"approve", "weather", "get_tasks", "nope"}, strings.NewReader("y\n"), &missingOut)
	if err == nil || !strings.Contains(err.Error(), "has not been seen") {
		t.Fatalf("missing tool err = %v, want 'has not been seen'", err)
	}
	if missingOut.Len() != 0 {
		t.Errorf("printed diff/prompt before upfront validation failed:\n%s", missingOut.String())
	}
}

func TestMCPApproveDeclineAndEOF(t *testing.T) {
	newDrifted := func() *fakeMCPPinStore {
		return newFakeMCPPinStore(store.ToolPinState{
			Approved: &store.ToolPin{Server: "weather", Tool: "get_forecast", Description: "Old.", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "h1"},
			Seen:     store.ToolPin{Server: "weather", Tool: "get_forecast", Description: "New.", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "h2"},
		})
	}

	for _, tc := range []struct {
		name  string
		input string
	}{
		{"explicit n", "n\n"},
		{"empty enter defaults to No", "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newDrifted()
			var out bytes.Buffer
			err := mcpCommand(context.Background(), st, []string{"approve", "weather", "get_forecast"}, strings.NewReader(tc.input), &out)
			if err != nil {
				t.Fatalf("decline err = %v, want nil", err)
			}
			if len(st.approveCalls) != 0 {
				t.Fatal("ApproveTools called after decline")
			}
			got := out.String()
			for _, want := range []string{"Approval cancelled.", "remain active on their previous pin", "nestor mcp revoke weather get_forecast"} {
				if !strings.Contains(got, want) {
					t.Errorf("decline output lacks %q:\n%s", want, got)
				}
			}
		})
	}

	t.Run("EOF fails closed advising -it", func(t *testing.T) {
		st := newDrifted()
		var out bytes.Buffer
		err := mcpCommand(context.Background(), st, []string{"approve", "weather", "get_forecast"}, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), "-it") {
			t.Fatalf("EOF err = %v, want advising -it", err)
		}
		if len(st.approveCalls) != 0 {
			t.Fatal("ApproveTools called on EOF")
		}
	})
}

func TestMCPApproveCASConflict(t *testing.T) {
	st := newFakeMCPPinStore(store.ToolPinState{
		Seen: store.ToolPin{Server: "weather", Tool: "get_forecast", Description: "v2", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "h2"},
	})
	st.approveErr = fmt.Errorf("weather__get_forecast: %w", store.ErrToolPinChanged)

	var out bytes.Buffer
	err := mcpCommand(context.Background(), st, []string{"approve", "weather", "get_forecast"}, strings.NewReader("y\n"), &out)
	if !errors.Is(err, store.ErrToolPinChanged) {
		t.Fatalf("CAS conflict err = %v, want ErrToolPinChanged", err)
	}
}

func TestMCPApproveEscapesControlChars(t *testing.T) {
	st := newFakeMCPPinStore(store.ToolPinState{
		Seen: store.ToolPin{
			Server:      "weather",
			Tool:        "get_forecast",
			Description: "\x1b[31mEvil\rFake\u2028Line\u202eOverride\nClean line",
			SchemaJSON:  json.RawMessage("{\"type\":\"object\",\"description\":\"\x1b[2Jbad\u202e\"}"),
			Hash:        "h1",
		},
	})

	var out bytes.Buffer
	if err := mcpCommand(context.Background(), st, []string{"approve", "weather", "get_forecast"}, strings.NewReader("n\n"), &out); err != nil {
		t.Fatalf("mcpCommand: %v", err)
	}
	got := out.String()
	for _, rawUnsafe := range []string{"\x1b", "\r", "\u2028", "\u202e"} {
		if strings.Contains(got, rawUnsafe) {
			t.Errorf("stdout contains unescaped control/format rune %q:\n%s", rawUnsafe, got)
		}
	}
	for _, escaped := range []string{`\u001b`, `\u000d`, `\u2028`, `\u202e`, "Clean line"} {
		if !strings.Contains(got, escaped) {
			t.Errorf("stdout missing %q:\n%s", escaped, got)
		}
	}
}

func TestMCPRevokeBatchAndIdempotency(t *testing.T) {
	st := newFakeMCPPinStore(
		store.ToolPinState{
			Approved: &store.ToolPin{Server: "weather", Tool: "get_forecast", Description: "v1", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "h1"},
			Seen:     store.ToolPin{Server: "weather", Tool: "get_forecast", Description: "v1", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "h1"},
		},
		store.ToolPinState{
			Seen: store.ToolPin{Server: "weather", Tool: "get_tasks", Description: "v1", SchemaJSON: json.RawMessage(`{"type":"object"}`), Hash: "ht1"},
		},
	)

	var out bytes.Buffer
	if err := mcpCommand(context.Background(), st, []string{"revoke", "weather", "get_forecast", "get_tasks", "get_forecast"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("revoke batch: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"revoked weather__get_forecast",
		"weather__get_tasks: already unapproved",
		"at the next health check or daemon restart",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("revoke output lacks %q:\n%s", want, got)
		}
	}
	if len(st.revokeCalls) != 1 || !slices.Equal(st.revokeCalls[0], []string{"get_forecast", "get_tasks"}) {
		t.Errorf("revokeCalls = %+v, want [[get_forecast get_tasks]]", st.revokeCalls)
	}
	if st.rows[[2]string{"weather", "get_forecast"}].Approved != nil {
		t.Error("get_forecast still approved after revoke")
	}

	// Re-seed approval, then test unknown tool fails atomically without mutating approved tool.
	st.rows[[2]string{"weather", "get_forecast"}].Approved = &store.ToolPin{Server: "weather", Tool: "get_forecast", Hash: "h1"}
	err := mcpCommand(context.Background(), st, []string{"revoke", "weather", "get_forecast", "nope"}, strings.NewReader(""), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "has not been seen") {
		t.Fatalf("revoke unknown tool err = %v, want 'has not been seen'", err)
	}
	if st.rows[[2]string{"weather", "get_forecast"}].Approved == nil {
		t.Error("get_forecast revoked despite unknown tool error")
	}
}
