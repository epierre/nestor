package briefings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

type fakeReadInvoker struct {
	fn func(ctx context.Context, name string, args json.RawMessage) (tools.Result, error)
}

func (f *fakeReadInvoker) InvokeRead(ctx context.Context, name string, args json.RawMessage) (tools.Result, error) {
	return f.fn(ctx, name, args)
}

func TestMorningCollectorAllCalendarsAndDisjointTasks(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, zurich) // Monday 2026-12-07

	conv, err := st.ActiveConversation(ctx, user)
	if err != nil {
		t.Fatalf("ActiveConversation: %v", err)
	}
	if err := st.SetCredential(ctx, user, "google_oauth", []byte("ct"), []byte("nonce")); err != nil {
		t.Fatalf("SetCredential: %v", err)
	}

	// Seed tasks across all buckets + beyond +2d.
	_, _ = st.AddTask(ctx, user, store.Task{Title: "[From Alice] Review proposal"})         // intake (undated, must NOT duplicate in undated)
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Overdue tax", DueDate: "2026-12-05"})   // overdue
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Due today", DueDate: "2026-12-07"})     // +0d
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Due tomorrow", DueDate: "2026-12-08"})  // +1d
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Due in 2 days", DueDate: "2026-12-09"}) // +2d (inclusive)
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Due in 5 days", DueDate: "2026-12-12"}) // excluded!
	_, _ = st.AddTask(ctx, user, store.Task{Title: "Buy coffee beans"})                     // undated
	_, _ = st.AddReminder(ctx, user, store.Reminder{Text: "Call dentist", DueAt: now.Add(2 * time.Hour)})
	_, _ = st.AddReminder(ctx, user, store.Reminder{Text: "Tomorrow reminder", DueAt: now.Add(26 * time.Hour)})

	inv := &fakeReadInvoker{
		fn: func(_ context.Context, name string, args json.RawMessage) (tools.Result, error) {
			switch name {
			case "google-calendar__list_calendars":
				return tools.Result{Content: `{
					"items": [
						{"id": "primary", "summary": "Personal", "primary": true},
						{"id": "work", "summary": "Work"},
						{"id": "hidden", "summary": "Hidden", "hidden": true},
						{"id": "deleted", "summary": "Deleted", "deleted": true}
					]
				}`}, nil
			case "google-calendar__list_events":
				var p struct {
					CalendarID string `json:"calendarId"`
				}
				_ = json.Unmarshal(args, &p)
				if p.CalendarID == "primary" {
					return tools.Result{Content: `{
						"items": [
							{"summary": "Yesterday all-day", "start": {"date": "2026-12-06"}, "end": {"date": "2026-12-07"}},
							{"summary": "Today all-day", "start": {"date": "2026-12-07"}, "end": {"date": "2026-12-08"}},
							{"summary": "Declined meeting", "start": {"dateTime": "2026-12-07T11:00:00+01:00"}, "end": {"dateTime": "2026-12-07T12:00:00+01:00"}, "attendees": [{"self": true, "responseStatus": "declined"}]},
							{"summary": "Cancelled meeting", "status": "cancelled", "start": {"dateTime": "2026-12-07T13:00:00+01:00"}}
						]
					}`}, nil
				}
				return tools.Result{Content: `{
					"items": [
						{"summary": "Team standup", "start": {"dateTime": "2026-12-07T09:30:00+01:00"}, "end": {"dateTime": "2026-12-07T10:00:00+01:00"}, "location": "Room A"}
					]
				}`}, nil
			default:
				return tools.Result{}, fmt.Errorf("unexpected tool %s", name)
			}
		},
	}

	got, err := CollectMorning(ctx, st, inv, user, conv.ID, now, zurich)
	if err != nil {
		t.Fatalf("CollectMorning: %v", err)
	}
	if got.Empty {
		t.Fatal("expected non-empty morning briefing")
	}

	var snap MorningSnapshot
	if err := json.Unmarshal([]byte(got.SnapshotJSON), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if !snap.Calendar.Configured || snap.Calendar.CalendarsScanned != 2 {
		t.Fatalf("calendar meta = %+v, want configured=true scanned=2", snap.Calendar)
	}
	if len(snap.Calendar.Events) != 2 {
		t.Fatalf("events = %+v, want 2 (Today all-day + Team standup)", snap.Calendar.Events)
	}
	if len(snap.TasksAndReminders.IntakeTasks) != 1 || snap.TasksAndReminders.IntakeTasks[0].Title != "[From Alice] Review proposal" {
		t.Errorf("intake = %+v", snap.TasksAndReminders.IntakeTasks)
	}
	if len(snap.TasksAndReminders.OverdueTasks) != 1 || snap.TasksAndReminders.OverdueTasks[0].Title != "Overdue tax" {
		t.Errorf("overdue = %+v", snap.TasksAndReminders.OverdueTasks)
	}
	if len(snap.TasksAndReminders.UpcomingTasks) != 3 {
		t.Errorf("upcoming = %+v, want 3 (today, +1d, +2d; excluding +5d)", snap.TasksAndReminders.UpcomingTasks)
	}
	if len(snap.TasksAndReminders.UndatedTasks) != 1 || snap.TasksAndReminders.UndatedTasks[0].Title != "Buy coffee beans" {
		t.Errorf("undated = %+v, want only Buy coffee beans (no intake duplicate)", snap.TasksAndReminders.UndatedTasks)
	}
	if len(snap.TasksAndReminders.Reminders) != 1 || snap.TasksAndReminders.Reminders[0].Text != "Call dentist" {
		t.Errorf("reminders = %+v, want only Call dentist", snap.TasksAndReminders.Reminders)
	}

	// Verify collector reads were logged in tool_calls.
	calls := st.ToolCalls(user)
	if len(calls) < 5 {
		t.Errorf("tool_calls count = %d, want >= 5 (list_calendars + 2x list_events + list_tasks + list_reminders)", len(calls))
	}
}

func TestMorningCollectorUnconfiguredVsFailingCalendar(t *testing.T) {
	st := testutil.NewFakeStore()
	const userA identity.UserID = 1
	const userB identity.UserID = 2
	ctxA := identity.WithUser(context.Background(), userA)
	ctxB := identity.WithUser(context.Background(), userB)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, zurich)

	convA, _ := st.ActiveConversation(ctxA, userA)
	convB, _ := st.ActiveConversation(ctxB, userB)

	// User B has NO google_oauth credential -> succeeds with tasks only.
	_, _ = st.AddTask(ctxB, userB, store.Task{Title: "User B task"})
	gotB, err := CollectMorning(ctxB, st, nil, userB, convB.ID, now, zurich)
	if err != nil {
		t.Fatalf("User B without google_oauth failed: %v", err)
	}
	var snapB MorningSnapshot
	_ = json.Unmarshal([]byte(gotB.SnapshotJSON), &snapB)
	if snapB.Calendar.Configured {
		t.Error("User B calendar_configured = true, want false")
	}

	// User A HAS google_oauth -> MCP outage, invalid_grant, truncated, and bad JSON all fail loudly.
	_ = st.SetCredential(ctxA, userA, "google_oauth", []byte("ct"), []byte("nonce"))

	cases := []struct {
		name          string
		inv           ReadInvoker
		wantCode      string
		wantPermanent bool
	}{
		{
			name: "mcp tool not found",
			inv: &fakeReadInvoker{fn: func(context.Context, string, json.RawMessage) (tools.Result, error) {
				return tools.Result{}, tools.ErrNotFound
			}},
			wantCode:      "mcp_unavailable",
			wantPermanent: false,
		},
		{
			name: "invalid_grant oauth error",
			inv: &fakeReadInvoker{fn: func(context.Context, string, json.RawMessage) (tools.Result, error) {
				return tools.Result{}, errors.New("oauth2: invalid_grant")
			}},
			wantCode:      "invalid_grant",
			wantPermanent: true,
		},
		{
			name: "truncated response",
			inv: &fakeReadInvoker{fn: func(context.Context, string, json.RawMessage) (tools.Result, error) {
				return tools.Result{Content: `{"items":[]}`, Truncated: true}, nil
			}},
			wantCode:      "truncated_response",
			wantPermanent: false,
		},
		{
			name: "unparseable JSON",
			inv: &fakeReadInvoker{fn: func(context.Context, string, json.RawMessage) (tools.Result, error) {
				return tools.Result{Content: `not-json`}, nil
			}},
			wantCode:      "invalid_json",
			wantPermanent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CollectMorning(ctxA, st, tc.inv, userA, convA.ID, now, zurich)
			var se *StageError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v, want *StageError", err)
			}
			if se.Stage != "calendar" || se.Code != tc.wantCode || se.Permanent != tc.wantPermanent {
				t.Errorf("StageError = %+v, want stage=calendar code=%s permanent=%v", se, tc.wantCode, tc.wantPermanent)
			}
		})
	}
}

func TestMorningCollectorPayloadCapsAndToolCallLogging(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, zurich)
	conv, _ := st.ActiveConversation(ctx, user)
	_ = st.SetCredential(ctx, user, "google_oauth", []byte("ct"), []byte("nonce"))

	// Seed 65 undated tasks (exceeding 50 cap and 16 KiB with long titles).
	for i := range 65 {
		_, _ = st.AddTask(ctx, user, store.Task{Title: fmt.Sprintf("Undated task #%02d %s", i, strings.Repeat("x", 150))})
	}
	// Seed 100 events with 500-rune descriptions (exceeding 16 KiB calendar budget).
	var rawEvents []rawEvent
	for i := range 100 {
		rawEvents = append(rawEvents, rawEvent{
			Summary:     fmt.Sprintf("Event #%03d", i),
			Description: strings.Repeat("d", 500),
			Start:       rawEventDateTime{DateTime: "2026-12-07T09:00:00+01:00"},
			End:         rawEventDateTime{DateTime: "2026-12-07T09:30:00+01:00"},
		})
	}
	evJSON, _ := json.Marshal(map[string]any{"items": rawEvents})
	inv := &fakeReadInvoker{
		fn: func(_ context.Context, name string, _ json.RawMessage) (tools.Result, error) {
			if name == "google-calendar__list_calendars" {
				return tools.Result{Content: `{"items":[{"id":"primary","summary":"Main"}]}`}, nil
			}
			return tools.Result{Content: string(evJSON)}, nil
		},
	}

	got, err := CollectMorning(ctx, st, inv, user, conv.ID, now, zurich)
	if err != nil {
		t.Fatalf("CollectMorning: %v", err)
	}
	if !got.Truncated {
		t.Error("expected Truncated=true")
	}
	var snap MorningSnapshot
	if err := json.Unmarshal([]byte(got.SnapshotJSON), &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	calRaw, _ := json.Marshal(snap.Calendar)
	if len(calRaw) > maxMorningCalendarBytes {
		t.Errorf("calendar payload = %d bytes, want <= %d", len(calRaw), maxMorningCalendarBytes)
	}
	if snap.Calendar.EventsOmitted == 0 {
		t.Error("expected EventsOmitted > 0")
	}
	tasksRaw, _ := json.Marshal(snap.TasksAndReminders)
	if len(tasksRaw) > maxMorningTasksBytes {
		t.Errorf("tasks payload = %d bytes, want <= %d", len(tasksRaw), maxMorningTasksBytes)
	}
	if snap.TasksAndReminders.UndatedOmitted == 0 {
		t.Error("expected UndatedOmitted > 0")
	}
	for _, e := range snap.Calendar.Events {
		if len([]rune(e.Description)) > maxEventDescriptionRunes {
			t.Errorf("event description runes = %d, want <= %d", len([]rune(e.Description)), maxEventDescriptionRunes)
		}
	}
}

func TestMorningCollectorListEventsUsesMCPSchemaParams(t *testing.T) {
	zurich := mustLoc(t, "Europe/Zurich")
	nowZurich := time.Date(2026, 12, 7, 8, 0, 0, 0, zurich)

	cases := []struct {
		name         string
		now          time.Time
		loc          *time.Location
		wantStart    string
		wantEnd      string
		wantTimeZone string // empty means omitted
	}{
		{
			name:         "Europe/Zurich",
			now:          nowZurich,
			loc:          zurich,
			wantStart:    "2026-12-07T00:00:00",
			wantEnd:      "2026-12-08T00:00:00",
			wantTimeZone: "Europe/Zurich",
		},
		{
			name:         "nil loc falls back to UTC",
			now:          time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC),
			loc:          nil,
			wantStart:    "2026-12-07T00:00:00",
			wantEnd:      "2026-12-08T00:00:00",
			wantTimeZone: "UTC",
		},
		{
			name:         "time.Local omits timeZone",
			now:          time.Date(2026, 12, 7, 8, 0, 0, 0, time.Local),
			loc:          time.Local,
			wantStart:    "2026-12-07T00:00:00",
			wantEnd:      "2026-12-08T00:00:00",
			wantTimeZone: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewFakeStore()
			const user identity.UserID = 1
			ctx := identity.WithUser(context.Background(), user)
			conv, err := st.ActiveConversation(ctx, user)
			if err != nil {
				t.Fatalf("ActiveConversation: %v", err)
			}
			if err := st.SetCredential(ctx, user, "google_oauth", []byte("ct"), []byte("nonce")); err != nil {
				t.Fatalf("SetCredential: %v", err)
			}

			var captured []map[string]any
			inv := &fakeReadInvoker{
				fn: func(_ context.Context, name string, args json.RawMessage) (tools.Result, error) {
					switch name {
					case "google-calendar__list_calendars":
						return tools.Result{Content: `{"calendars":[{"id":"primary@example.com","summary":"Personal"}]}`}, nil
					case "google-calendar__list_events":
						var m map[string]any
						if err := json.Unmarshal(args, &m); err != nil {
							t.Fatalf("unmarshal list_events args: %v", err)
						}
						captured = append(captured, m)
						return tools.Result{Content: `{
							"events": [
								{
									"summary": "Morning Sync",
									"start": {"dateTime": "2026-12-07T09:00:00+01:00"},
									"end": {"dateTime": "2026-12-07T10:00:00+01:00"}
								}
							]
						}`}, nil
					default:
						return tools.Result{}, fmt.Errorf("unexpected tool %s", name)
					}
				},
			}

			got, err := CollectMorning(ctx, st, inv, user, conv.ID, tc.now, tc.loc)
			if err != nil {
				t.Fatalf("CollectMorning: %v", err)
			}
			if len(captured) != 1 {
				t.Fatalf("list_events call count = %d, want 1", len(captured))
			}
			gotArgs := captured[0]

			if gotArgs["calendarId"] != "primary@example.com" {
				t.Errorf("calendarId = %v, want primary@example.com", gotArgs["calendarId"])
			}
			if gotArgs["startTime"] != tc.wantStart {
				t.Errorf("startTime = %v, want %s", gotArgs["startTime"], tc.wantStart)
			}
			if gotArgs["endTime"] != tc.wantEnd {
				t.Errorf("endTime = %v, want %s", gotArgs["endTime"], tc.wantEnd)
			}
			if gotArgs["orderBy"] != "startTime" {
				t.Errorf("orderBy = %v, want startTime", gotArgs["orderBy"])
			}
			if tc.wantTimeZone == "" {
				if tz, exists := gotArgs["timeZone"]; exists {
					t.Errorf("timeZone = %v, want omitted for time.Local", tz)
				}
			} else if gotArgs["timeZone"] != tc.wantTimeZone {
				t.Errorf("timeZone = %v, want %s", gotArgs["timeZone"], tc.wantTimeZone)
			}
			for _, forbidden := range []string{"timeMin", "timeMax", "singleEvents"} {
				if _, exists := gotArgs[forbidden]; exists {
					t.Errorf("unexpected REST v3 key %q in list_events args: %v", forbidden, gotArgs)
				}
			}

			var snap MorningSnapshot
			if err := json.Unmarshal([]byte(got.SnapshotJSON), &snap); err != nil {
				t.Fatalf("unmarshal snapshot: %v", err)
			}
			if len(snap.Calendar.Events) != 1 || snap.Calendar.Events[0].Summary != "Morning Sync" {
				t.Errorf("snapshot events = %+v, want Morning Sync", snap.Calendar.Events)
			}
		})
	}
}
