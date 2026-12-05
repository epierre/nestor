package maildelegation

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/tools"
)

type stubCalendarListEventsTool struct {
	response string
	calls    []map[string]any
}

func (s *stubCalendarListEventsTool) Name() string        { return "google-calendar__list_events" }
func (s *stubCalendarListEventsTool) Description() string { return "List calendar events" }
func (s *stubCalendarListEventsTool) Risk() tools.Risk    { return tools.RiskRead }
func (s *stubCalendarListEventsTool) Preview(json.RawMessage) (string, error) {
	return "list events", nil
}
func (s *stubCalendarListEventsTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"calendarId": {"type": "string"},
			"startTime": {"type": "string"},
			"endTime": {"type": "string"},
			"timeZone": {"type": "string"},
			"orderBy": {"type": "string"},
			"pageSize": {"type": "integer"},
			"pageToken": {"type": "string"},
			"fullText": {"type": "string"},
			"eventType": {"type": "array", "items": {"type": "string"}},
			"eventTypeFilter": {"type": "array", "items": {"type": "string"}}
		},
		"additionalProperties": false
	}`)
}

func (s *stubCalendarListEventsTool) Execute(_ context.Context, args json.RawMessage) (tools.Result, error) {
	var m map[string]any
	if err := json.Unmarshal(args, &m); err != nil {
		return tools.Result{}, err
	}
	s.calls = append(s.calls, m)
	return tools.Result{Content: s.response}, nil
}

func TestMCPCalendarAdapterListBusyWindows(t *testing.T) {
	zurich, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	cases := []struct {
		name         string
		start        time.Time
		end          time.Time
		response     string
		wantStartArg string
		wantEndArg   string
		wantTimeZone string
		wantBusyLen  int
	}{
		{
			name:  "Europe/Zurich and events key",
			start: time.Date(2026, 12, 7, 0, 0, 0, 0, zurich),
			end:   time.Date(2026, 12, 7, 23, 59, 59, 0, zurich),
			response: `{
				"events": [
					{
						"start": {"dateTime": "2026-12-07T09:00:00+01:00"},
						"end": {"dateTime": "2026-12-07T10:30:00+01:00"}
					}
				]
			}`,
			wantStartArg: "2026-12-07T00:00:00",
			wantEndArg:   "2026-12-07T23:59:59",
			wantTimeZone: "Europe/Zurich",
			wantBusyLen:  1,
		},
		{
			name:  "UTC and items key",
			start: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
			end:   time.Date(2026, 12, 7, 23, 59, 59, 0, time.UTC),
			response: `{
				"items": [
					{
						"start": {"dateTime": "2026-12-07T14:00:00Z"},
						"end": {"dateTime": "2026-12-07T15:00:00Z"}
					}
				]
			}`,
			wantStartArg: "2026-12-07T00:00:00",
			wantEndArg:   "2026-12-07T23:59:59",
			wantTimeZone: "UTC",
			wantBusyLen:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := tools.NewRegistry()
			stub := &stubCalendarListEventsTool{response: tc.response}
			if err := reg.Register(stub); err != nil {
				t.Fatalf("Register: %v", err)
			}
			adapter := &MCPCalendarAdapter{Registry: reg}
			ctx := identity.WithUser(context.Background(), 1)

			busy, err := adapter.ListBusyWindows(ctx, 1, tc.start, tc.end)
			if err != nil {
				t.Fatalf("ListBusyWindows: %v", err)
			}
			if len(stub.calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(stub.calls))
			}
			gotArgs := stub.calls[0]
			if gotArgs["startTime"] != tc.wantStartArg {
				t.Errorf("startTime = %v, want %s", gotArgs["startTime"], tc.wantStartArg)
			}
			if gotArgs["endTime"] != tc.wantEndArg {
				t.Errorf("endTime = %v, want %s", gotArgs["endTime"], tc.wantEndArg)
			}
			if gotArgs["timeZone"] != tc.wantTimeZone {
				t.Errorf("timeZone = %v, want %s", gotArgs["timeZone"], tc.wantTimeZone)
			}
			for _, forbidden := range []string{"timeMin", "timeMax", "singleEvents"} {
				if _, exists := gotArgs[forbidden]; exists {
					t.Errorf("unexpected REST v3 key %q in args: %v", forbidden, gotArgs)
				}
			}
			if len(busy) != tc.wantBusyLen {
				t.Fatalf("busy windows = %+v, want len %d", busy, tc.wantBusyLen)
			}
		})
	}
}
