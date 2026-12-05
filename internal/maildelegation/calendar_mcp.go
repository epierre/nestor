package maildelegation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/tools"
)

// NewProposeMeetingTool returns the RiskCritical propose_trusted_meeting tool for registration
// in the owner's approval.Gate tool registry (hidden from normal owner turns via EnabledFor).
func NewProposeMeetingTool(deps ReceptionistDeps) tools.Tool {
	return &proposeMeetingTool{deps: deps}
}

// MCPCalendarAdapter bridges calendar_free_busy and propose_trusted_meeting to the configured
// google-calendar MCP tools in Registry while stripping all private event metadata on reads.
type MCPCalendarAdapter struct {
	Registry *tools.Registry
}

// ListBusyWindows calls google-calendar__list_events and returns only bare Start/End intervals.
func (a *MCPCalendarAdapter) ListBusyWindows(ctx context.Context, _ identity.UserID, start, end time.Time) ([]BusyWindow, error) {
	if a == nil || a.Registry == nil {
		return nil, fmt.Errorf("calendar registry not configured")
	}
	loc := start.Location()
	tz := ""
	if loc == nil || loc.String() == "" || loc.String() == "Local" {
		start = start.UTC()
		end = end.UTC()
		tz = "UTC"
	} else {
		end = end.In(loc)
		tz = loc.String()
	}
	args, _ := json.Marshal(map[string]any{
		"startTime": start.Format("2006-01-02T15:04:05"),
		"endTime":   end.Format("2006-01-02T15:04:05"),
		"timeZone":  tz,
	})
	res, err := a.Registry.InvokeRead(ctx, "google-calendar__list_events", args)
	if err != nil {
		return nil, err
	}
	return parseBusyWindowsFromMCP(res.Content), nil
}

// CreateEvent calls google-calendar__create_event (invoked only after owner Telegram approval).
func (a *MCPCalendarAdapter) CreateEvent(ctx context.Context, _ identity.UserID, ev CalendarEventInput) error {
	if a == nil || a.Registry == nil {
		return fmt.Errorf("calendar registry not configured")
	}
	payload := map[string]any{
		"summary":     ev.Title,
		"description": ev.Description,
		"start":       map[string]string{"dateTime": ev.Start.Format(time.RFC3339)},
		"end":         map[string]string{"dateTime": ev.End.Format(time.RFC3339)},
	}
	if ev.Attendee != "" {
		payload["attendees"] = []map[string]string{{"email": ev.Attendee}}
	}
	args, _ := json.Marshal(payload)
	_, err := a.Registry.InvokeApprovedChild(ctx, "google-calendar__create_event", args)
	return err
}

type rawMCPBusyEvent struct {
	Start struct {
		DateTime string `json:"dateTime"`
		Date     string `json:"date"`
	} `json:"start"`
	End struct {
		DateTime string `json:"dateTime"`
		Date     string `json:"date"`
	} `json:"end"`
}

func parseBusyWindowsFromMCP(raw string) []BusyWindow {
	var doc struct {
		Events []rawMCPBusyEvent `json:"events"`
		Items  []rawMCPBusyEvent `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil
	}
	items := doc.Events
	if len(items) == 0 {
		items = doc.Items
	}
	var out []BusyWindow
	for _, it := range items {
		s, okS := parseEventBound(it.Start.DateTime, it.Start.Date)
		e, okE := parseEventBound(it.End.DateTime, it.End.Date)
		if okS && okE && e.After(s) {
			out = append(out, BusyWindow{Start: s, End: e})
		}
	}
	return out
}

func parseEventBound(dt, d string) (time.Time, bool) {
	if strings.TrimSpace(dt) != "" {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(dt)); err == nil {
			return t, true
		}
	}
	if strings.TrimSpace(d) != "" {
		if t, err := time.Parse("2006-01-02", strings.TrimSpace(d)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
