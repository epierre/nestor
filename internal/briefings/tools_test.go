package briefings

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
	"github.com/epierre/nestor/internal/tools"
)

func TestBriefingToolsValidationAndAsyncManualTrigger(t *testing.T) {
	st := testutil.NewFakeStore()
	const user identity.UserID = 1
	ctx := identity.WithUser(context.Background(), user)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, zurich)

	woken := 0
	reg := tools.NewRegistry()
	for _, tl := range Tools(st, zurich, func() time.Time { return now }, func() { woken++ }, true) {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register %s: %v", tl.Name(), err)
		}
	}

	execTool := func(name, rawArgs string) (tools.Result, error) {
		tl, err := reg.Lookup(name)
		if err != nil {
			t.Fatalf("Lookup %s: %v", name, err)
		}
		if err := reg.Validate(name, json.RawMessage(rawArgs)); err != nil {
			return tools.Result{}, err
		}
		return tl.Execute(ctx, json.RawMessage(rawArgs))
	}

	// 1. Invalid inputs are rejected without mutating state.
	for _, bad := range []string{
		`{"kind":"morning"}`,
		`{"kind":"morning","time_of_day":"25:00"}`,
		`{"kind":"morning","pause_until":"2026-12-06"}`,
		`{"kind":"morning","days_of_week":[]}`,
	} {
		if _, err := execTool("briefing_configure", bad); err == nil {
			t.Errorf("briefing_configure(%s) succeeded, want validation error", bad)
		}
	}
	if scs, _ := st.ListBriefingSchedules(ctx, user); len(scs) != 0 {
		t.Fatalf("invalid configures mutated schedules: %+v", scs)
	}

	// 2. Valid configure persists schedule with next_run_at > now (respecting pause_until).
	res, err := execTool("briefing_configure", `{"kind":"morning","enabled":true,"days_of_week":["mon","wed","fri"],"time_of_day":"08:00","pause_until":"2026-12-10"}`)
	if err != nil {
		t.Fatalf("briefing_configure valid: %v", err)
	}
	var cfgResp struct {
		Enabled    bool     `json:"enabled"`
		DaysOfWeek []string `json:"days_of_week"`
		TimeOfDay  string   `json:"time_of_day"`
		PauseUntil string   `json:"pause_until"`
		NextRunAt  string   `json:"next_run_at"`
	}
	if err := json.Unmarshal([]byte(res.Content), &cfgResp); err != nil {
		t.Fatalf("unmarshal configure resp: %v", err)
	}
	if !cfgResp.Enabled || cfgResp.PauseUntil != "2026-12-10" || !strings.HasPrefix(cfgResp.NextRunAt, "2026-12-11T08:00:00") {
		t.Errorf("configure resp = %+v, want enabled=true pause_until=2026-12-10 next=2026-12-11T08:00", cfgResp)
	}

	// 3. briefing_list returns configured schedule + afternoon cursors.
	_, _ = st.UpsertBriefingMailCursor(ctx, user, store.BriefingMailCursor{
		Account: "primary", UIDValidity: 100, LastUID: 12, LastScheduledAt: now.UTC(),
	})
	listRes, err := execTool("briefing_list", `{}`)
	if err != nil {
		t.Fatalf("briefing_list: %v", err)
	}
	if !strings.Contains(listRes.Content, `"2026-12-10"`) || !strings.Contains(listRes.Content, `"primary"`) {
		t.Errorf("briefing_list output = %s", listRes.Content)
	}

	// 4. briefing_run queues async manual run (advances_cursor=false), wakes worker, and deduplicates in-flight.
	runRes1, err := execTool("briefing_run", `{"kind":"afternoon"}`)
	if err != nil || !strings.Contains(runRes1.Content, "Queued") || woken != 1 {
		t.Fatalf("briefing_run #1 = (%+v, %v, woken=%d)", runRes1, err, woken)
	}
	runRes2, err := execTool("briefing_run", `{"kind":"afternoon"}`)
	if err != nil || !strings.Contains(runRes2.Content, "already running") || woken != 1 {
		t.Fatalf("briefing_run #2 = (%+v, %v, woken=%d), want dedup", runRes2, err, woken)
	}
	latest, err := st.LatestBriefingRun(ctx, user, store.BriefingKindAfternoon)
	if err != nil || latest.Trigger != store.BriefingTriggerManual || latest.AdvancesCursor {
		t.Fatalf("manual run = (%+v, %v), want manual advances_cursor=false", latest, err)
	}
}

func TestBriefingToolsConfigureAndListCalendarIDs(t *testing.T) {
	st := testutil.NewFakeStore()
	const userA identity.UserID = 1
	const userB identity.UserID = 2
	ctxA := identity.WithUser(context.Background(), userA)
	ctxB := identity.WithUser(context.Background(), userB)
	zurich := mustLoc(t, "Europe/Zurich")
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, zurich)

	reg := tools.NewRegistry()
	for _, tl := range Tools(st, zurich, func() time.Time { return now }, nil, true) {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register %s: %v", tl.Name(), err)
		}
	}

	execTool := func(ctx context.Context, name, rawArgs string) (tools.Result, error) {
		tl, err := reg.Lookup(name)
		if err != nil {
			t.Fatalf("Lookup %s: %v", name, err)
		}
		if err := reg.Validate(name, json.RawMessage(rawArgs)); err != nil {
			return tools.Result{}, err
		}
		return tl.Execute(ctx, json.RawMessage(rawArgs))
	}

	type listResp struct {
		Schedules []struct {
			Kind        string   `json:"kind"`
			Configured  bool     `json:"configured"`
			Enabled     bool     `json:"enabled"`
			TimeOfDay   string   `json:"time_of_day"`
			CalendarIDs []string `json:"calendar_ids"`
		} `json:"schedules"`
	}

	// 1. Configure morning with only kind and calendar_ids -> normalized and surfaced in briefing_list.
	wantIDs := []string{"primary", "family@group.calendar.google.com"}
	res, err := execTool(ctxA, "briefing_configure", `{"kind":"morning","calendar_ids":[" primary ","family@group.calendar.google.com","primary"]}`)
	if err != nil {
		t.Fatalf("briefing_configure calendar_ids: %v", err)
	}
	var cfgResp struct {
		Kind        string   `json:"kind"`
		TimeOfDay   string   `json:"time_of_day"`
		CalendarIDs []string `json:"calendar_ids"`
	}
	if err := json.Unmarshal([]byte(res.Content), &cfgResp); err != nil {
		t.Fatalf("unmarshal configure resp: %v", err)
	}
	if !slices.Equal(cfgResp.CalendarIDs, wantIDs) {
		t.Fatalf("configure resp calendar_ids = %v, want %v", cfgResp.CalendarIDs, wantIDs)
	}

	listResA, err := execTool(ctxA, "briefing_list", `{}`)
	if err != nil {
		t.Fatalf("briefing_list A: %v", err)
	}
	var parsedA listResp
	if err := json.Unmarshal([]byte(listResA.Content), &parsedA); err != nil {
		t.Fatalf("unmarshal list A: %v", err)
	}
	if len(parsedA.Schedules) != 2 {
		t.Fatalf("schedules len = %d, want 2", len(parsedA.Schedules))
	}
	if !slices.Equal(parsedA.Schedules[0].CalendarIDs, wantIDs) {
		t.Fatalf("morning list calendar_ids = %v, want %v", parsedA.Schedules[0].CalendarIDs, wantIDs)
	}
	if len(parsedA.Schedules[1].CalendarIDs) != 0 {
		t.Fatalf("afternoon list calendar_ids = %v, want empty", parsedA.Schedules[1].CalendarIDs)
	}

	// 2. Two-user isolation: User B does not see User A's calendar_ids.
	listResB, err := execTool(ctxB, "briefing_list", `{}`)
	if err != nil {
		t.Fatalf("briefing_list B: %v", err)
	}
	var parsedB listResp
	if err := json.Unmarshal([]byte(listResB.Content), &parsedB); err != nil {
		t.Fatalf("unmarshal list B: %v", err)
	}
	for _, sc := range parsedB.Schedules {
		if len(sc.CalendarIDs) != 0 {
			t.Errorf("user B %s calendar_ids = %v, want empty", sc.Kind, sc.CalendarIDs)
		}
	}

	// 3. Omitting calendar_ids preserves existing list.
	resPreserved, err := execTool(ctxA, "briefing_configure", `{"kind":"morning","enabled":true,"time_of_day":"07:45"}`)
	if err != nil {
		t.Fatalf("briefing_configure preserve calendar_ids: %v", err)
	}
	if err := json.Unmarshal([]byte(resPreserved.Content), &cfgResp); err != nil {
		t.Fatalf("unmarshal preserved resp: %v", err)
	}
	if cfgResp.TimeOfDay != "07:45" || !slices.Equal(cfgResp.CalendarIDs, wantIDs) {
		t.Fatalf("preserved resp = %+v, want time_of_day=07:45 calendar_ids=%v", cfgResp, wantIDs)
	}

	// 4. Invalid updates are rejected without mutating state.
	tooMany := make([]string, 26)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cal-%02d@example.com", i)
	}
	tooManyJSON, _ := json.Marshal(map[string]any{"kind": "morning", "calendar_ids": tooMany})
	badUpdates := []struct {
		name string
		args string
	}{
		{"empty entry", `{"kind":"morning","calendar_ids":["primary",""]}`},
		{"whitespace entry", `{"kind":"morning","calendar_ids":["primary","   "]}`},
		{"newline control char", `{"kind":"morning","calendar_ids":["primary\n"]}`},
		{"nul control char", `{"kind":"morning","calendar_ids":["bad\u0000id"]}`},
		{"unit sep control char", `{"kind":"morning","calendar_ids":["bad\u001fid"]}`},
		{"unicode NEL control char", `{"kind":"morning","calendar_ids":["bad\u0085id"]}`},
		{"more than 25 entries", string(tooManyJSON)},
		{"non-empty for afternoon", `{"kind":"afternoon","calendar_ids":["primary"]}`},
	}
	for _, tc := range badUpdates {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, err := execTool(ctxA, "briefing_configure", tc.args); err == nil {
				t.Fatalf("briefing_configure(%s) succeeded, want error", tc.args)
			}
			sc, err := st.GetBriefingSchedule(ctxA, userA, store.BriefingKindMorning)
			if err != nil {
				t.Fatalf("GetBriefingSchedule morning: %v", err)
			}
			if sc.TimeOfDay != "07:45" || !slices.Equal(sc.CalendarIDs, wantIDs) {
				t.Fatalf("morning schedule mutated: %+v", sc)
			}
			if _, err := st.GetBriefingSchedule(ctxA, userA, store.BriefingKindAfternoon); err != store.ErrBriefingScheduleNotFound {
				t.Fatalf("afternoon schedule err = %v, want ErrBriefingScheduleNotFound", err)
			}
		})
	}

	// 5. Clearing with [] removes filter and restores list_calendars enumeration.
	clearRes, err := execTool(ctxA, "briefing_configure", `{"kind":"morning","calendar_ids":[]}`)
	if err != nil {
		t.Fatalf("briefing_configure clear: %v", err)
	}
	if strings.Contains(clearRes.Content, "primary") {
		t.Errorf("clear resp unexpectedly contains primary: %s", clearRes.Content)
	}
	listAfterClear, err := execTool(ctxA, "briefing_list", `{}`)
	if err != nil {
		t.Fatalf("briefing_list after clear: %v", err)
	}
	var parsedCleared listResp
	if err := json.Unmarshal([]byte(listAfterClear.Content), &parsedCleared); err != nil {
		t.Fatalf("unmarshal list after clear: %v", err)
	}
	if len(parsedCleared.Schedules[0].CalendarIDs) != 0 {
		t.Fatalf("morning calendar_ids after clear = %v, want empty", parsedCleared.Schedules[0].CalendarIDs)
	}

	// Subsequent CollectMorning enumerates all calendars via list_calendars again.
	convA, _ := st.ActiveConversation(ctxA, userA)
	_ = st.SetCredential(ctxA, userA, "google_oauth", []byte("ct"), []byte("nonce"))
	listCalendarsCalls := 0
	inv := &fakeReadInvoker{
		fn: func(_ context.Context, name string, _ json.RawMessage) (tools.Result, error) {
			if name == "google-calendar__list_calendars" {
				listCalendarsCalls++
				return tools.Result{Content: `{"items":[{"id":"primary","summary":"Main"}]}`}, nil
			}
			return tools.Result{Content: `{"items":[{"summary":"All-clear event","start":{"dateTime":"2026-12-07T10:00:00+01:00"}}]}`}, nil
		},
	}
	gotMorning, err := CollectMorning(ctxA, st, inv, userA, convA.ID, now, zurich)
	if err != nil {
		t.Fatalf("CollectMorning after clear: %v", err)
	}
	if listCalendarsCalls != 1 {
		t.Errorf("list_calendars calls after clear = %d, want 1", listCalendarsCalls)
	}
	if !strings.Contains(gotMorning.SnapshotJSON, "All-clear event") {
		t.Errorf("snapshot after clear = %s, want All-clear event", gotMorning.SnapshotJSON)
	}
}
