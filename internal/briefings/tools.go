package briefings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

var weekdayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

var weekdayByName = map[string]int{
	"sun": 0, "sunday": 0,
	"mon": 1, "monday": 1,
	"tue": 2, "tuesday": 2,
	"wed": 3, "wednesday": 3,
	"thu": 4, "thursday": 4,
	"fri": 5, "friday": 5,
	"sat": 6, "saturday": 6,
}

// Tools returns the three built-in proactive briefing chat tools: briefing_list (read),
// briefing_configure (reversible), and briefing_run (reversible).
func Tools(st store.Store, defaultLoc *time.Location, nowFn func() time.Time, wakeFn func(), configured bool) []tools.Tool {
	if defaultLoc == nil {
		defaultLoc = time.UTC
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return []tools.Tool{
		&listTool{store: st, defaultLoc: defaultLoc, configured: configured},
		&configureTool{store: st, defaultLoc: defaultLoc, nowFn: nowFn, configured: configured},
		&runTool{store: st, wakeFn: wakeFn, configured: configured},
	}
}

type listTool struct {
	store      store.Store
	defaultLoc *time.Location
	configured bool
}

func (t *listTool) Name() string { return "briefing_list" }
func (t *listTool) Description() string {
	return "List the user's morning and afternoon proactive briefing schedules, morning calendar_ids allowlist, pause state, next run times, afternoon mail cursors, and latest run status."
}
func (t *listTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (t *listTool) Risk() tools.Risk { return tools.RiskRead }
func (t *listTool) Preview(json.RawMessage) (string, error) {
	return "List proactive briefing schedules", nil
}

func (t *listTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	if !t.configured {
		return tools.Result{Content: "Proactive briefings are not enabled on this server (BRIEFINGS_DIR is not configured)."}, nil
	}

	schedules, err := t.store.ListBriefingSchedules(ctx, user)
	if err != nil {
		return tools.Result{}, fmt.Errorf("list briefing schedules: %w", err)
	}
	byKind := make(map[string]store.BriefingSchedule, len(schedules))
	for _, s := range schedules {
		byKind[s.Kind] = s
	}

	cursors, err := t.store.ListBriefingMailCursors(ctx, user)
	if err != nil {
		return tools.Result{}, fmt.Errorf("list briefing mail cursors: %w", err)
	}

	type runView struct {
		Status       string `json:"status"`
		Trigger      string `json:"trigger"`
		DeliveredAt  string `json:"delivered_at,omitempty"`
		CreatedAt    string `json:"created_at"`
		FailureStage string `json:"failure_stage,omitempty"`
		ErrorCode    string `json:"error_code,omitempty"`
	}
	type schedView struct {
		Kind        string   `json:"kind"`
		Configured  bool     `json:"configured"`
		Enabled     bool     `json:"enabled"`
		DaysOfWeek  []string `json:"days_of_week,omitempty"`
		TimeOfDay   string   `json:"time_of_day,omitempty"`
		Timezone    string   `json:"timezone"`
		PauseUntil  string   `json:"pause_until,omitempty"`
		CalendarIDs []string `json:"calendar_ids,omitempty"`
		NextRunAt   string   `json:"next_run_at,omitempty"`
		LatestRun   *runView `json:"latest_run,omitempty"`
	}
	type cursorView struct {
		Account         string `json:"account"`
		LastUID         uint32 `json:"last_uid"`
		LastScheduledAt string `json:"last_scheduled_at"`
	}

	var views []schedView
	for _, kind := range []string{store.BriefingKindMorning, store.BriefingKindAfternoon} {
		sc, ok := byKind[kind]
		loc, locErr := ResolveLocation(sc.Timezone, t.defaultLoc)
		if locErr != nil {
			loc = t.defaultLoc
		}
		v := schedView{
			Kind:        kind,
			Configured:  ok,
			Enabled:     sc.Enabled,
			TimeOfDay:   sc.TimeOfDay,
			Timezone:    loc.String(),
			PauseUntil:  sc.PauseUntil,
			CalendarIDs: sc.CalendarIDs,
		}
		if ok {
			v.DaysOfWeek = formatWeekdays(sc.DaysOfWeek)
			if sc.NextRunAt != nil {
				v.NextRunAt = sc.NextRunAt.In(loc).Format(time.RFC3339)
			}
		}
		if latest, err := t.store.LatestBriefingRun(ctx, user, kind); err == nil {
			rv := &runView{
				Status:       latest.Status,
				Trigger:      latest.Trigger,
				CreatedAt:    latest.CreatedAt.In(loc).Format(time.RFC3339),
				FailureStage: latest.FailureStage,
				ErrorCode:    latest.ErrorCode,
			}
			if latest.DeliveredAt != nil {
				rv.DeliveredAt = latest.DeliveredAt.In(loc).Format(time.RFC3339)
			}
			v.LatestRun = rv
		}
		views = append(views, v)
	}

	var curViews []cursorView
	for _, c := range cursors {
		curViews = append(curViews, cursorView{
			Account:         c.Account,
			LastUID:         c.LastUID,
			LastScheduledAt: c.LastScheduledAt.In(t.defaultLoc).Format(time.RFC3339),
		})
	}

	out := map[string]any{
		"schedules":         views,
		"afternoon_cursors": curViews,
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: string(raw)}, nil
}

type configureTool struct {
	store      store.Store
	defaultLoc *time.Location
	nowFn      func() time.Time
	configured bool
}

func (t *configureTool) Name() string { return "briefing_configure" }
func (t *configureTool) Description() string {
	return "Enable, disable, reschedule, pause/unpause, or set morning calendar_ids for the user's proactive briefing. pause_until is an exclusive YYYY-MM-DD date (empty string clears pause). calendar_ids applies only to morning briefings (empty array clears back to all calendars)."
}
func (t *configureTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"kind": {"type": "string", "enum": ["morning", "afternoon"]},
			"enabled": {"type": "boolean"},
			"days_of_week": {
				"type": "array",
				"items": {"type": "string", "enum": ["sun", "mon", "tue", "wed", "thu", "fri", "sat"]}
			},
			"time_of_day": {"type": "string", "description": "24-hour local time HH:MM"},
			"pause_until": {"type": "string", "description": "Exclusive YYYY-MM-DD resume date, or empty string to clear pause"},
			"calendar_ids": {
				"type": "array",
				"items": {"type": "string"},
				"description": "Optional list of Google Calendar IDs for morning briefings (empty array clears back to all calendars)"
			}
		},
		"required": ["kind"],
		"additionalProperties": false
	}`)
}
func (t *configureTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *configureTool) Preview(args json.RawMessage) (string, error) {
	var p struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(args, &p)
	return fmt.Sprintf("Update %s briefing schedule", p.Kind), nil
}

func (t *configureTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	if !t.configured {
		return tools.Result{}, errors.New("proactive briefings are not enabled on this server (BRIEFINGS_DIR is not configured)")
	}

	var p struct {
		Kind        string    `json:"kind"`
		Enabled     *bool     `json:"enabled"`
		DaysOfWeek  *[]string `json:"days_of_week"`
		TimeOfDay   *string   `json:"time_of_day"`
		PauseUntil  *string   `json:"pause_until"`
		CalendarIDs *[]string `json:"calendar_ids"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return tools.Result{}, fmt.Errorf("parse arguments: %w", err)
	}
	if p.Kind != store.BriefingKindMorning && p.Kind != store.BriefingKindAfternoon {
		return tools.Result{}, fmt.Errorf("invalid kind %q: must be morning or afternoon", p.Kind)
	}
	if p.Enabled == nil && p.DaysOfWeek == nil && p.TimeOfDay == nil && p.PauseUntil == nil && p.CalendarIDs == nil {
		return tools.Result{}, errors.New("at least one of enabled, days_of_week, time_of_day, pause_until, or calendar_ids must be provided")
	}

	// Load existing schedule or initialize sensible defaults.
	sched, err := t.store.GetBriefingSchedule(ctx, user, p.Kind)
	if errors.Is(err, store.ErrBriefingScheduleNotFound) {
		defaultTime := "08:00"
		if p.Kind == store.BriefingKindAfternoon {
			defaultTime = "17:00"
		}
		sched = store.BriefingSchedule{
			UserID:     user,
			Kind:       p.Kind,
			Enabled:    false,
			DaysOfWeek: []int{1, 2, 3, 4, 5},
			TimeOfDay:  defaultTime,
		}
	} else if err != nil {
		return tools.Result{}, fmt.Errorf("load briefing schedule: %w", err)
	}

	loc, err := ResolveLocation(sched.Timezone, t.defaultLoc)
	if err != nil {
		return tools.Result{}, err
	}
	now := t.nowFn()
	todayStr := now.In(loc).Format("2006-01-02")

	// Validate all updated fields upfront before mutating store state.
	if p.Enabled != nil {
		sched.Enabled = *p.Enabled
	}
	if p.TimeOfDay != nil {
		tod := strings.TrimSpace(*p.TimeOfDay)
		if _, _, err := ParseTimeOfDay(tod); err != nil {
			return tools.Result{}, err
		}
		sched.TimeOfDay = tod
	}
	if p.DaysOfWeek != nil {
		parsed, err := parseWeekdays(*p.DaysOfWeek)
		if err != nil {
			return tools.Result{}, err
		}
		sched.DaysOfWeek = parsed
	}
	if sched.Enabled && len(sched.DaysOfWeek) == 0 {
		return tools.Result{}, errors.New("days_of_week must not be empty when enabling a briefing")
	}
	if p.PauseUntil != nil {
		pu := strings.TrimSpace(*p.PauseUntil)
		if pu != "" {
			if _, err := time.Parse("2006-01-02", pu); err != nil {
				return tools.Result{}, fmt.Errorf("pause_until %q must be YYYY-MM-DD", pu)
			}
			if pu < todayStr {
				return tools.Result{}, fmt.Errorf("pause_until %q must not be in the past (today is %s)", pu, todayStr)
			}
		}
		sched.PauseUntil = pu
	}
	if p.CalendarIDs != nil {
		calIDs, err := store.NormalizeBriefingCalendarIDs(p.Kind, *p.CalendarIDs)
		if err != nil {
			return tools.Result{}, err
		}
		sched.CalendarIDs = calIDs
	}

	if sched.Enabled {
		next, err := NextRunAfter(sched, now, t.defaultLoc)
		if err != nil {
			return tools.Result{}, err
		}
		sched.NextRunAt = next
	} else {
		sched.NextRunAt = nil
	}

	saved, err := t.store.UpsertBriefingSchedule(ctx, user, sched)
	if err != nil {
		return tools.Result{}, fmt.Errorf("save briefing schedule: %w", err)
	}

	// Cancel pending retries if disabled or currently paused.
	if !saved.Enabled || IsPausedOnDate(todayStr, saved.PauseUntil) {
		_, _ = t.store.CancelPendingBriefingRetries(ctx, user, saved.Kind)
	}

	resp := map[string]any{
		"kind":         saved.Kind,
		"enabled":      saved.Enabled,
		"days_of_week": formatWeekdays(saved.DaysOfWeek),
		"time_of_day":  saved.TimeOfDay,
		"timezone":     loc.String(),
		"pause_until":  saved.PauseUntil,
	}
	if len(saved.CalendarIDs) > 0 {
		resp["calendar_ids"] = saved.CalendarIDs
	}
	if saved.NextRunAt != nil {
		resp["next_run_at"] = saved.NextRunAt.In(loc).Format(time.RFC3339)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Content: string(raw)}, nil
}

type runTool struct {
	store      store.Store
	wakeFn     func()
	configured bool
}

func (t *runTool) Name() string { return "briefing_run" }
func (t *runTool) Description() string {
	return "Queue an immediate asynchronous manual morning or afternoon briefing to be delivered in Telegram. Does not advance the scheduled afternoon email cursor."
}
func (t *runTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"kind": {"type": "string", "enum": ["morning", "afternoon"]}
		},
		"required": ["kind"],
		"additionalProperties": false
	}`)
}
func (t *runTool) Risk() tools.Risk { return tools.RiskReversible }
func (t *runTool) Preview(args json.RawMessage) (string, error) {
	var p struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(args, &p)
	return fmt.Sprintf("Run %s briefing now", p.Kind), nil
}

func (t *runTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	user, err := identity.UserFrom(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	if !t.configured {
		return tools.Result{}, errors.New("proactive briefings are not enabled on this server (BRIEFINGS_DIR is not configured)")
	}
	var p struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return tools.Result{}, fmt.Errorf("parse arguments: %w", err)
	}
	if p.Kind != store.BriefingKindMorning && p.Kind != store.BriefingKindAfternoon {
		return tools.Result{}, fmt.Errorf("invalid kind %q: must be morning or afternoon", p.Kind)
	}
	_, err = t.store.EnqueueManualBriefingRun(ctx, user, p.Kind)
	if errors.Is(err, store.ErrBriefingRunAlreadyActive) {
		return tools.Result{
			Content: fmt.Sprintf("A manual %s briefing is already running; it will arrive in Telegram shortly.", p.Kind),
		}, nil
	}
	if err != nil {
		return tools.Result{}, fmt.Errorf("queue manual briefing: %w", err)
	}
	if t.wakeFn != nil {
		t.wakeFn()
	}
	return tools.Result{
		Content: fmt.Sprintf("Queued your %s briefing; it will arrive in Telegram shortly.", p.Kind),
	}, nil
}

func parseWeekdays(names []string) ([]int, error) {
	if len(names) == 0 {
		return nil, errors.New("days_of_week must contain at least one day")
	}
	out := make([]int, 0, len(names))
	for _, n := range names {
		d, ok := weekdayByName[strings.ToLower(strings.TrimSpace(n))]
		if !ok {
			return nil, fmt.Errorf("invalid weekday %q", n)
		}
		out = append(out, d)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func formatWeekdays(days []int) []string {
	out := make([]string, 0, len(days))
	for _, d := range days {
		if d >= 0 && d < len(weekdayNames) {
			out = append(out, weekdayNames[d])
		}
	}
	return out
}
