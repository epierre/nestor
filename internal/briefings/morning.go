package briefings

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

const (
	maxCalendars             = 25
	maxCalendarConcurrency   = 3
	maxCalendarPages         = 10
	maxEventDescriptionRunes = 300
	maxMorningCalendarBytes  = 16 * 1024
	maxMorningTasksBytes     = 16 * 1024
	maxUndatedTasks          = 50
	mcpLocalDateTimeLayout   = "2006-01-02T15:04:05"
)

// StageError classifies a briefing pipeline failure by stage, short error code, and whether it is
// permanent (do not retry) or transient (retry with bounded backoff).
type StageError struct {
	Stage     string
	Code      string
	Permanent bool
	Hint      string
	Err       error
}

func (e *StageError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s (%s): %v", e.Stage, e.Code, e.Err)
	}
	return fmt.Sprintf("%s (%s)", e.Stage, e.Code)
}

func (e *StageError) Unwrap() error { return e.Err }

// ReadInvoker executes read-only registered tools (implemented by *tools.Registry).
type ReadInvoker interface {
	InvokeRead(ctx context.Context, name string, args json.RawMessage) (tools.Result, error)
}

// CollectedBriefing is the deterministic output of a Morning or Afternoon collector.
type CollectedBriefing struct {
	Empty         bool
	EmptyMessage  string
	SnapshotJSON  string
	ItemsScanned  int
	ItemsIncluded int
	Truncated     bool
	WindowStart   *time.Time
	WindowEnd     *time.Time
	CursorUpdates []store.BriefingMailCursor
}

// MorningSnapshot is the JSON structure framed inside [data] for Morning Plan synthesis.
type MorningSnapshot struct {
	Date              string                 `json:"date"`
	Timezone          string                 `json:"timezone"`
	Calendar          MorningCalendarSection `json:"calendar"`
	TasksAndReminders MorningTasksSection    `json:"tasks_and_reminders"`
}

// MorningCalendarSection holds projected calendar events within the 16 KiB calendar budget.
type MorningCalendarSection struct {
	Configured       bool           `json:"calendar_configured"`
	CalendarsScanned int            `json:"calendars_scanned,omitempty"`
	CalendarsOmitted int            `json:"calendars_omitted,omitempty"`
	Events           []MorningEvent `json:"events"`
	EventsOmitted    int            `json:"events_omitted,omitempty"`
}

// MorningEvent is a projected, attendee-free Google Calendar event for today.
type MorningEvent struct {
	Calendar    string `json:"calendar"`
	Summary     string `json:"summary"`
	Start       string `json:"start"`
	End         string `json:"end,omitempty"`
	AllDay      bool   `json:"all_day,omitempty"`
	Location    string `json:"location,omitempty"`
	Status      string `json:"status,omitempty"`
	Description string `json:"description,omitempty"`
}

// MorningTasksSection holds disjoint task buckets and today's reminders within the 16 KiB budget.
type MorningTasksSection struct {
	IntakeTasks    []MorningTask     `json:"trusted_intake_tasks"`
	OverdueTasks   []MorningTask     `json:"overdue_tasks"`
	UpcomingTasks  []MorningTask     `json:"due_next_3_days_tasks"`
	UndatedTasks   []MorningTask     `json:"undated_tasks"`
	UndatedOmitted int               `json:"undated_tasks_omitted,omitempty"`
	OtherOmitted   int               `json:"other_tasks_omitted,omitempty"`
	Reminders      []MorningReminder `json:"today_reminders"`
}

// MorningTask is a projected open task.
type MorningTask struct {
	ID      int64  `json:"id"`
	Title   string `json:"title"`
	DueDate string `json:"due_date,omitempty"`
}

// MorningReminder is a projected pending reminder due today.
type MorningReminder struct {
	ID    int64  `json:"id"`
	Text  string `json:"text"`
	DueAt string `json:"due_at"`
}

// CollectMorning deterministically gathers today's Google Calendar events (when google_oauth is
// configured), disjoint open task buckets, and today's pending reminders for user.
func CollectMorning(
	ctx context.Context,
	st store.Store,
	invoker ReadInvoker,
	user identity.UserID,
	conversationID int64,
	now time.Time,
	loc *time.Location,
) (CollectedBriefing, error) {
	if loc == nil {
		loc = time.UTC
	}
	nowLocal := now.In(loc)
	todayStart := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)
	tomorrowStart := todayStart.AddDate(0, 0, 1)
	todayStr := todayStart.Format("2006-01-02")
	plus2Str := todayStart.AddDate(0, 0, 2).Format("2006-01-02")

	calSection, calScanned, calTruncated, err := collectMorningCalendars(ctx, st, invoker, user, conversationID, todayStart, tomorrowStart, todayStr, loc)
	if err != nil {
		return CollectedBriefing{}, err
	}

	tasksSection, tasksScanned, tasksTruncated, err := collectMorningTasksAndReminders(ctx, st, user, conversationID, todayStr, plus2Str, loc)
	if err != nil {
		return CollectedBriefing{}, err
	}

	totalScanned := calScanned + tasksScanned
	totalIncluded := len(calSection.Events) +
		len(tasksSection.IntakeTasks) +
		len(tasksSection.OverdueTasks) +
		len(tasksSection.UpcomingTasks) +
		len(tasksSection.UndatedTasks) +
		len(tasksSection.Reminders)

	winStart := todayStart.UTC()
	winEnd := tomorrowStart.UTC()

	if totalIncluded == 0 && tasksSection.UndatedOmitted == 0 && tasksSection.OtherOmitted == 0 && calSection.EventsOmitted == 0 {
		msg := "Morning briefing: no calendar events, tasks, or reminders scheduled for today."
		if !calSection.Configured {
			msg = "Morning briefing: no tasks or reminders scheduled for today (Google Calendar is not connected)."
		}
		return CollectedBriefing{
			Empty:        true,
			EmptyMessage: msg,
			ItemsScanned: totalScanned,
			WindowStart:  &winStart,
			WindowEnd:    &winEnd,
		}, nil
	}

	snap := MorningSnapshot{
		Date:              todayStr,
		Timezone:          loc.String(),
		Calendar:          calSection,
		TasksAndReminders: tasksSection,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return CollectedBriefing{}, fmt.Errorf("marshal morning snapshot: %w", err)
	}
	return CollectedBriefing{
		SnapshotJSON:  string(raw),
		ItemsScanned:  totalScanned,
		ItemsIncluded: totalIncluded,
		Truncated:     calTruncated || tasksTruncated,
		WindowStart:   &winStart,
		WindowEnd:     &winEnd,
	}, nil
}

type rawCalendarList struct {
	Items         []rawCalendar `json:"items"`
	Calendars     []rawCalendar `json:"calendars"`
	NextPageToken string        `json:"nextPageToken"`
}

type rawCalendar struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Primary bool   `json:"primary"`
	Hidden  bool   `json:"hidden"`
	Deleted bool   `json:"deleted"`
}

type rawEventList struct {
	Summary       string     `json:"summary"`
	Items         []rawEvent `json:"items"`
	Events        []rawEvent `json:"events"`
	NextPageToken string     `json:"nextPageToken"`
}

type rawEvent struct {
	Summary     string             `json:"summary"`
	Description string             `json:"description"`
	Location    string             `json:"location"`
	Status      string             `json:"status"`
	Start       rawEventDateTime   `json:"start"`
	End         rawEventDateTime   `json:"end"`
	Attendees   []rawEventAttendee `json:"attendees"`
}

type rawEventDateTime struct {
	Date     string `json:"date"`
	DateTime string `json:"dateTime"`
}

type rawEventAttendee struct {
	Self           bool   `json:"self"`
	ResponseStatus string `json:"responseStatus"`
}

func collectMorningCalendars(
	ctx context.Context,
	st store.Store,
	invoker ReadInvoker,
	user identity.UserID,
	conversationID int64,
	todayStart, tomorrowStart time.Time,
	todayStr string,
	loc *time.Location,
) (MorningCalendarSection, int, bool, error) {
	_, err := st.GetCredential(ctx, user, "google_oauth")
	if errors.Is(err, store.ErrCredentialNotFound) {
		return MorningCalendarSection{Configured: false, Events: []MorningEvent{}}, 0, false, nil
	}
	if err != nil {
		return MorningCalendarSection{}, 0, false, &StageError{
			Stage: "calendar", Code: "credential_error", Err: err,
		}
	}
	if invoker == nil {
		return MorningCalendarSection{}, 0, false, &StageError{
			Stage: "calendar", Code: "mcp_unavailable", Hint: "check Google Calendar MCP server and tool pins (`nestor mcp status`)", Err: tools.ErrNotFound,
		}
	}

	sched, err := st.GetBriefingSchedule(ctx, user, store.BriefingKindMorning)
	if err != nil && !errors.Is(err, store.ErrBriefingScheduleNotFound) {
		return MorningCalendarSection{}, 0, false, &StageError{
			Stage: "store", Code: "schedule_error", Err: err,
		}
	}

	// 1. Use explicit morning calendar_ids if configured; otherwise enumerate all non-deleted, non-hidden calendars.
	var calendars []rawCalendar
	if len(sched.CalendarIDs) > 0 {
		calendars = make([]rawCalendar, 0, len(sched.CalendarIDs))
		for _, id := range sched.CalendarIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			calendars = append(calendars, rawCalendar{ID: trimmed})
		}
	} else {
		pageToken := ""
		for range maxCalendarPages {
			argMap := map[string]any{}
			if pageToken != "" {
				argMap["pageToken"] = pageToken
			}
			res, err := loggedInvokeRead(ctx, st, invoker, user, conversationID, "google-calendar__list_calendars", argMap)
			if err != nil {
				return MorningCalendarSection{}, 0, false, classifyCalendarError(err)
			}
			if res.Truncated {
				return MorningCalendarSection{}, 0, false, &StageError{
					Stage: "calendar", Code: "truncated_response", Err: errors.New("list_calendars response was truncated"),
				}
			}
			var page rawCalendarList
			if err := json.Unmarshal([]byte(res.Content), &page); err != nil {
				return MorningCalendarSection{}, 0, false, &StageError{
					Stage: "calendar", Code: "invalid_json", Err: fmt.Errorf("decode list_calendars: %w", err),
				}
			}
			items := page.Items
			if len(items) == 0 {
				items = page.Calendars
			}
			for _, c := range items {
				if c.Deleted || c.Hidden || strings.TrimSpace(c.ID) == "" {
					continue
				}
				calendars = append(calendars, c)
			}
			if page.NextPageToken == "" {
				break
			}
			pageToken = page.NextPageToken
		}
	}

	calsOmitted := 0
	if len(calendars) > maxCalendars {
		calsOmitted = len(calendars) - maxCalendars
		calendars = calendars[:maxCalendars]
	}

	// 2. Fetch today's events concurrently across calendars (bounded concurrency = 3).
	type calResult struct {
		events  []MorningEvent
		scanned int
		err     error
	}
	results := make([]calResult, len(calendars))
	sem := make(chan struct{}, maxCalendarConcurrency)
	var wg sync.WaitGroup
	for i, cal := range calendars {
		wg.Add(1)
		go func(idx int, c rawCalendar) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = calResult{err: &StageError{Stage: "calendar", Code: "context_cancelled", Err: ctx.Err()}}
				return
			}
			ev, scanned, err := fetchCalendarEvents(ctx, st, invoker, user, conversationID, c, todayStart, tomorrowStart, todayStr, loc)
			results[idx] = calResult{events: ev, scanned: scanned, err: err}
		}(i, cal)
	}
	wg.Wait()

	var (
		allEvents []MorningEvent
		scanned   int
	)
	for _, r := range results {
		if r.err != nil {
			return MorningCalendarSection{}, 0, false, r.err
		}
		scanned += r.scanned
		allEvents = append(allEvents, r.events...)
	}

	slices.SortFunc(allEvents, func(a, b MorningEvent) int {
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Calendar, b.Calendar); c != 0 {
			return c
		}
		return cmp.Compare(a.Summary, b.Summary)
	})

	section := MorningCalendarSection{
		Configured:       true,
		CalendarsScanned: len(calendars),
		CalendarsOmitted: calsOmitted,
		Events:           allEvents,
	}
	if section.Events == nil {
		section.Events = []MorningEvent{}
	}

	truncated := calsOmitted > 0
	for len(section.Events) > 0 {
		raw, _ := json.Marshal(section)
		if len(raw) <= maxMorningCalendarBytes {
			break
		}
		section.Events = section.Events[:len(section.Events)-1]
		section.EventsOmitted++
		truncated = true
	}
	return section, scanned, truncated, nil
}

func fetchCalendarEvents(
	ctx context.Context,
	st store.Store,
	invoker ReadInvoker,
	user identity.UserID,
	conversationID int64,
	cal rawCalendar,
	todayStart, tomorrowStart time.Time,
	todayStr string,
	loc *time.Location,
) ([]MorningEvent, int, error) {
	calName := strings.TrimSpace(cal.Summary)
	usePageSummary := calName == ""
	if calName == "" {
		calName = cal.ID
	}
	var (
		out       []MorningEvent
		scanned   int
		pageToken string
	)
	for range maxCalendarPages {
		argMap := map[string]any{
			"calendarId": cal.ID,
			"startTime":  todayStart.Format(mcpLocalDateTimeLayout),
			"endTime":    tomorrowStart.Format(mcpLocalDateTimeLayout),
			"orderBy":    "startTime",
		}
		if loc != nil {
			if tz := loc.String(); tz != "" && tz != "Local" {
				argMap["timeZone"] = tz
			}
		}
		if pageToken != "" {
			argMap["pageToken"] = pageToken
		}
		res, err := loggedInvokeRead(ctx, st, invoker, user, conversationID, "google-calendar__list_events", argMap)
		if err != nil {
			return nil, 0, classifyCalendarError(err)
		}
		if res.Truncated {
			return nil, 0, &StageError{
				Stage: "calendar", Code: "truncated_response", Err: fmt.Errorf("list_events for %q was truncated", calName),
			}
		}
		var page rawEventList
		if err := json.Unmarshal([]byte(res.Content), &page); err != nil {
			return nil, 0, &StageError{
				Stage: "calendar", Code: "invalid_json", Err: fmt.Errorf("decode list_events for %q: %w", calName, err),
			}
		}
		if usePageSummary {
			if pageSummary := strings.TrimSpace(page.Summary); pageSummary != "" {
				calName = pageSummary
				usePageSummary = false
			}
		}
		items := page.Items
		if len(items) == 0 {
			items = page.Events
		}
		for _, ev := range items {
			scanned++
			if strings.EqualFold(ev.Status, "cancelled") || isSelfDeclined(ev.Attendees) {
				continue
			}
			projected, ok := projectEventForToday(calName, ev, todayStart, tomorrowStart, todayStr, loc)
			if !ok {
				continue
			}
			out = append(out, projected)
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return out, scanned, nil
}

func isSelfDeclined(attendees []rawEventAttendee) bool {
	for _, a := range attendees {
		if a.Self && strings.EqualFold(a.ResponseStatus, "declined") {
			return true
		}
	}
	return false
}

func projectEventForToday(calName string, ev rawEvent, todayStart, tomorrowStart time.Time, todayStr string, loc *time.Location) (MorningEvent, bool) {
	if ev.Start.Date != "" {
		// All-day event: end.date is exclusive in Google Calendar.
		if ev.Start.Date > todayStr {
			return MorningEvent{}, false
		}
		if ev.End.Date != "" && ev.End.Date <= todayStr {
			return MorningEvent{}, false
		}
		return MorningEvent{
			Calendar:    calName,
			Summary:     strings.TrimSpace(ev.Summary),
			Start:       ev.Start.Date,
			End:         ev.End.Date,
			AllDay:      true,
			Location:    strings.TrimSpace(ev.Location),
			Status:      ev.Status,
			Description: truncateRunes(strings.TrimSpace(ev.Description), maxEventDescriptionRunes),
		}, true
	}

	if ev.Start.DateTime == "" {
		return MorningEvent{}, false
	}
	stTime, err := time.Parse(time.RFC3339, ev.Start.DateTime)
	if err != nil {
		return MorningEvent{}, false
	}
	stLocal := stTime.In(loc)
	var endLocal time.Time
	hasEnd := false
	if ev.End.DateTime != "" {
		if parsed, err := time.Parse(time.RFC3339, ev.End.DateTime); err == nil {
			endLocal = parsed.In(loc)
			hasEnd = true
		}
	}
	// Check overlap with [todayStart, tomorrowStart).
	if !stLocal.Before(tomorrowStart) {
		return MorningEvent{}, false
	}
	if hasEnd && !endLocal.After(todayStart) {
		return MorningEvent{}, false
	}
	if !hasEnd && stLocal.Before(todayStart) {
		return MorningEvent{}, false
	}

	proj := MorningEvent{
		Calendar:    calName,
		Summary:     strings.TrimSpace(ev.Summary),
		Start:       stLocal.Format(time.RFC3339),
		Location:    strings.TrimSpace(ev.Location),
		Status:      ev.Status,
		Description: truncateRunes(strings.TrimSpace(ev.Description), maxEventDescriptionRunes),
	}
	if hasEnd {
		proj.End = endLocal.Format(time.RFC3339)
	}
	return proj, true
}

func classifyCalendarError(err error) *StageError {
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "invalid_grant") || strings.Contains(lower, "token has been expired or revoked") ||
		strings.Contains(lower, "401") || strings.Contains(lower, "unauthenticated") {
		return &StageError{
			Stage:     "calendar",
			Code:      "invalid_grant",
			Permanent: true,
			Hint:      "re-run `nestor credentials google-auth` to refresh Google OAuth",
			Err:       err,
		}
	}
	if errors.Is(err, tools.ErrNotFound) {
		return &StageError{
			Stage:     "calendar",
			Code:      "mcp_unavailable",
			Permanent: false,
			Hint:      "check Google Calendar MCP server and tool pins (`nestor mcp status`)",
			Err:       err,
		}
	}
	return &StageError{
		Stage:     "calendar",
		Code:      "upstream_error",
		Permanent: false,
		Hint:      "check Google Calendar MCP server connectivity",
		Err:       err,
	}
}

func collectMorningTasksAndReminders(
	ctx context.Context,
	st store.Store,
	user identity.UserID,
	conversationID int64,
	todayStr, plus2Str string,
	loc *time.Location,
) (MorningTasksSection, int, bool, error) {
	// Single ListTasks call logged in tool_calls.
	taskStart := time.Now()
	taskCallID, _ := recordCollectorToolStart(ctx, st, user, conversationID, "briefing_list_tasks", json.RawMessage(`{"include_done":false}`))
	tasks, err := st.ListTasks(ctx, user, false)
	if err != nil {
		finishCollectorToolCall(ctx, st, user, taskCallID, store.ToolCallStatusError, nil, err.Error(), time.Since(taskStart))
		return MorningTasksSection{}, 0, false, &StageError{Stage: "tasks", Code: "store_error", Err: err}
	}
	finishCollectorToolCall(ctx, st, user, taskCallID, store.ToolCallStatusExecuted, mustJSON(map[string]int{"count": len(tasks)}), "", time.Since(taskStart))

	// ListReminders call logged in tool_calls.
	remStart := time.Now()
	remCallID, _ := recordCollectorToolStart(ctx, st, user, conversationID, "briefing_list_reminders", json.RawMessage(`{}`))
	reminders, err := st.ListReminders(ctx, user)
	if err != nil {
		finishCollectorToolCall(ctx, st, user, remCallID, store.ToolCallStatusError, nil, err.Error(), time.Since(remStart))
		return MorningTasksSection{}, 0, false, &StageError{Stage: "reminders", Code: "store_error", Err: err}
	}
	finishCollectorToolCall(ctx, st, user, remCallID, store.ToolCallStatusExecuted, mustJSON(map[string]int{"count": len(reminders)}), "", time.Since(remStart))

	section := MorningTasksSection{
		IntakeTasks:   []MorningTask{},
		OverdueTasks:  []MorningTask{},
		UpcomingTasks: []MorningTask{},
		UndatedTasks:  []MorningTask{},
		Reminders:     []MorningReminder{},
	}

	for _, t := range tasks {
		mt := MorningTask{ID: t.ID, Title: t.Title, DueDate: t.DueDate}
		switch {
		case strings.HasPrefix(t.Title, store.TrustedIntakeTaskPrefix):
			section.IntakeTasks = append(section.IntakeTasks, mt)
		case t.DueDate != "" && t.DueDate < todayStr:
			section.OverdueTasks = append(section.OverdueTasks, mt)
		case t.DueDate != "" && t.DueDate >= todayStr && t.DueDate <= plus2Str:
			section.UpcomingTasks = append(section.UpcomingTasks, mt)
		case t.DueDate == "":
			section.UndatedTasks = append(section.UndatedTasks, mt)
		}
	}

	for _, r := range reminders {
		dueLocal := r.DueAt.In(loc)
		if dueLocal.Format("2006-01-02") == todayStr {
			section.Reminders = append(section.Reminders, MorningReminder{
				ID:    r.ID,
				Text:  r.Text,
				DueAt: dueLocal.Format(time.RFC3339),
			})
		}
	}

	truncated := false
	if len(section.UndatedTasks) > maxUndatedTasks {
		section.UndatedOmitted = len(section.UndatedTasks) - maxUndatedTasks
		section.UndatedTasks = section.UndatedTasks[:maxUndatedTasks]
		truncated = true
	}

	// Enforce 16 KiB budget on combined tasks + reminders, shedding lowest-priority buckets first.
	for {
		raw, _ := json.Marshal(section)
		if len(raw) <= maxMorningTasksBytes {
			break
		}
		truncated = true
		switch {
		case len(section.UndatedTasks) > 0:
			section.UndatedTasks = section.UndatedTasks[:len(section.UndatedTasks)-1]
			section.UndatedOmitted++
		case len(section.UpcomingTasks) > 0:
			section.UpcomingTasks = section.UpcomingTasks[:len(section.UpcomingTasks)-1]
			section.OtherOmitted++
		case len(section.OverdueTasks) > 0:
			section.OverdueTasks = section.OverdueTasks[:len(section.OverdueTasks)-1]
			section.OtherOmitted++
		case len(section.Reminders) > 0:
			section.Reminders = section.Reminders[:len(section.Reminders)-1]
			section.OtherOmitted++
		case len(section.IntakeTasks) > 0:
			section.IntakeTasks = section.IntakeTasks[:len(section.IntakeTasks)-1]
			section.OtherOmitted++
		default:
			return section, len(tasks) + len(reminders), truncated, nil
		}
	}

	return section, len(tasks) + len(reminders), truncated, nil
}

func loggedInvokeRead(
	ctx context.Context,
	st store.Store,
	invoker ReadInvoker,
	user identity.UserID,
	conversationID int64,
	toolName string,
	argMap map[string]any,
) (tools.Result, error) {
	argsJSON, err := json.Marshal(argMap)
	if err != nil {
		return tools.Result{}, err
	}
	start := time.Now()
	callID, _ := recordCollectorToolStart(ctx, st, user, conversationID, toolName, argsJSON)
	res, err := invoker.InvokeRead(ctx, toolName, argsJSON)
	latency := time.Since(start)
	if err != nil {
		finishCollectorToolCall(ctx, st, user, callID, store.ToolCallStatusError, nil, err.Error(), latency)
		return tools.Result{}, err
	}
	status := store.ToolCallStatusExecuted
	if res.Truncated {
		status = store.ToolCallStatusTruncated
	}
	finishCollectorToolCall(ctx, st, user, callID, status, mustJSON(map[string]any{"bytes": len(res.Content), "truncated": res.Truncated}), "", latency)
	return res, nil
}

func recordCollectorToolStart(ctx context.Context, st store.Store, user identity.UserID, conversationID int64, toolName string, argsJSON json.RawMessage) (int64, error) {
	if conversationID == 0 {
		return 0, nil
	}
	return st.RecordToolCall(ctx, user, store.ToolCall{
		ConversationID: conversationID,
		ToolName:       toolName,
		ArgsJSON:       argsJSON,
		Risk:           tools.RiskRead,
		Status:         store.ToolCallStatusExecuted,
		StartedAt:      time.Now().UTC(),
	})
}

func finishCollectorToolCall(ctx context.Context, st store.Store, user identity.UserID, callID int64, status string, resultJSON json.RawMessage, errText string, latency time.Duration) {
	if callID == 0 {
		return
	}
	_ = st.CompleteToolCall(ctx, user, callID, status, resultJSON, errText, latency)
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= max {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}
