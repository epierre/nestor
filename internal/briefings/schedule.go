// Package briefings implements scheduled and manual proactive briefings (Morning Plan and
// Afternoon Email Digest).
package briefings

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/store"
)

// scheduledGraceWindow is the maximum lateness after a slot's scheduled instant that still
// classifies as trigger="scheduled" rather than trigger="catchup".
const scheduledGraceWindow = 5 * time.Minute

// DueDecision describes what the scheduler should do for one schedule at a given instant.
type DueDecision struct {
	Due       bool
	Run       *store.BriefingRun
	NextRunAt *time.Time
	Skipped   int
}

// ResolveLocation returns the IANA time.Location for sched, falling back to defaultLoc (or UTC).
func ResolveLocation(tz string, defaultLoc *time.Location) (*time.Location, error) {
	if trimmed := strings.TrimSpace(tz); trimmed != "" {
		loc, err := time.LoadLocation(trimmed)
		if err != nil {
			return nil, fmt.Errorf("load briefing timezone %q: %w", trimmed, err)
		}
		return loc, nil
	}
	if defaultLoc != nil {
		return defaultLoc, nil
	}
	return time.UTC, nil
}

// ParseTimeOfDay parses a strict 24-hour "HH:MM" string.
func ParseTimeOfDay(s string) (hour, minute int, err error) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, fmt.Errorf("time_of_day %q must be HH:MM (24-hour)", s)
	}
	h, err1 := strconv.Atoi(s[:2])
	m, err2 := strconv.Atoi(s[3:])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, fmt.Errorf("time_of_day %q must be HH:MM (24-hour)", s)
	}
	return h, m, nil
}

// IsPausedOnDate reports whether localDate ("YYYY-MM-DD") falls inside the exclusive pause window
// (localDate < pauseUntil).
func IsPausedOnDate(localDate, pauseUntil string) bool {
	return pauseUntil != "" && localDate < pauseUntil
}

// SlotInstant returns the UTC-comparable instant for (year, month, day, hour, minute) in loc.
//
// DST rules:
//   - Spring-forward gap (non-existent local wall time): returns the first valid instant after
//     the gap (e.g., 02:30 in Europe/Zurich on spring-forward day becomes 03:00 CEST).
//   - Fall-back overlap (repeated local wall time): returns the first occurrence.
func SlotInstant(year int, month time.Month, day, hour, minute int, loc *time.Location) time.Time {
	cand := time.Date(year, month, day, hour, minute, 0, 0, loc)
	if cand.Year() == year && cand.Month() == month && cand.Day() == day &&
		cand.Hour() == hour && cand.Minute() == minute {
		// Check whether an earlier offset (fall-back first occurrence) has the exact same wall time.
		for _, delta := range []time.Duration{time.Hour, 30 * time.Minute} {
			earlier := cand.Add(-delta).In(loc)
			if earlier.Year() == year && earlier.Month() == month && earlier.Day() == day &&
				earlier.Hour() == hour && earlier.Minute() == minute {
				return earlier
			}
		}
		return cand
	}

	// Non-existent local wall time (spring-forward gap): binary-search in [cand-2h, cand] for the
	// earliest minute whose local wall time is >= (year, month, day, hour, minute).
	lo := cand.Add(-2 * time.Hour)
	hi := cand
	targetKey := wallKey(year, month, day, hour, minute)
	for hi.Sub(lo) > time.Minute {
		mid := lo.Add(hi.Sub(lo) / 2).Truncate(time.Minute)
		mLoc := mid.In(loc)
		if wallKey(mLoc.Year(), mLoc.Month(), mLoc.Day(), mLoc.Hour(), mLoc.Minute()) >= targetKey {
			hi = mid
		} else {
			lo = mid
		}
	}
	return hi.In(loc)
}

func wallKey(year int, month time.Month, day, hour, minute int) int64 {
	return ((((int64(year)*100+int64(month))*100+int64(day))*100 + int64(hour)) * 100) + int64(minute)
}

// NextRunAfter computes the earliest matching non-paused slot strictly after `after`.
// Returns nil when the schedule is disabled or has no days_of_week.
func NextRunAfter(sched store.BriefingSchedule, after time.Time, defaultLoc *time.Location) (*time.Time, error) {
	if !sched.Enabled || len(sched.DaysOfWeek) == 0 {
		return nil, nil
	}
	loc, err := ResolveLocation(sched.Timezone, defaultLoc)
	if err != nil {
		return nil, err
	}
	hour, minute, err := ParseTimeOfDay(sched.TimeOfDay)
	if err != nil {
		return nil, err
	}

	afterLocal := after.In(loc)
	startDate := time.Date(afterLocal.Year(), afterLocal.Month(), afterLocal.Day(), 0, 0, 0, 0, loc)
	if sched.PauseUntil != "" {
		if pu, err := time.Parse("2006-01-02", sched.PauseUntil); err == nil {
			puLocal := time.Date(pu.Year(), pu.Month(), pu.Day(), 0, 0, 0, 0, loc)
			if puLocal.After(startDate) {
				startDate = puLocal
			}
		}
	}

	for offset := 0; offset <= 14; offset++ {
		d := startDate.AddDate(0, 0, offset)
		dateStr := d.Format("2006-01-02")
		if IsPausedOnDate(dateStr, sched.PauseUntil) {
			continue
		}
		if !slices.Contains(sched.DaysOfWeek, int(d.Weekday())) {
			continue
		}
		slot := SlotInstant(d.Year(), d.Month(), d.Day(), hour, minute, loc)
		if slot.After(after) {
			utc := slot.UTC()
			return &utc, nil
		}
	}
	return nil, fmt.Errorf("no matching next run found for schedule %s", sched.Kind)
}

// EvaluateDueSchedule checks whether sched is due at now and computes the coalesced run (if any)
// and the next future next_run_at (> now).
func EvaluateDueSchedule(sched store.BriefingSchedule, now time.Time, defaultLoc *time.Location) (DueDecision, error) {
	if !sched.Enabled || sched.NextRunAt == nil || sched.NextRunAt.After(now) {
		return DueDecision{}, nil
	}
	loc, err := ResolveLocation(sched.Timezone, defaultLoc)
	if err != nil {
		return DueDecision{}, err
	}
	hour, minute, err := ParseTimeOfDay(sched.TimeOfDay)
	if err != nil {
		return DueDecision{}, err
	}

	nextFuture, err := NextRunAfter(sched, now, defaultLoc)
	if err != nil {
		return DueDecision{}, err
	}

	nowLocal := now.In(loc)
	today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, loc)
	todayStr := today.Format("2006-01-02")

	startLocal := sched.NextRunAt.In(loc)
	startDay := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, loc)
	// Cap iteration span to 60 days for safety during extreme downtime.
	if floor := today.AddDate(0, 0, -60); startDay.Before(floor) {
		startDay = floor
	}

	type missedSlot struct {
		localDate string
		at        time.Time
	}
	var missed []missedSlot
	for d := startDay; !d.After(today); d = d.AddDate(0, 0, 1) {
		dateStr := d.Format("2006-01-02")
		if IsPausedOnDate(dateStr, sched.PauseUntil) {
			continue
		}
		if !slices.Contains(sched.DaysOfWeek, int(d.Weekday())) {
			continue
		}
		slot := SlotInstant(d.Year(), d.Month(), d.Day(), hour, minute, loc)
		if slot.Before(*sched.NextRunAt) || slot.After(now) {
			continue
		}
		missed = append(missed, missedSlot{localDate: dateStr, at: slot.UTC()})
	}

	decision := DueDecision{
		Due:       true,
		NextRunAt: nextFuture,
	}
	if len(missed) == 0 {
		return decision, nil
	}

	var chosen *missedSlot
	switch sched.Kind {
	case store.BriefingKindMorning:
		// Morning catches up ONLY on the same local scheduled day; older days are skipped.
		last := missed[len(missed)-1]
		if last.localDate == todayStr {
			chosen = &last
			decision.Skipped = len(missed) - 1
		} else {
			decision.Skipped = len(missed)
		}
	case store.BriefingKindAfternoon:
		// Afternoon coalesces all missed non-paused slots into a single run for the latest slot.
		last := missed[len(missed)-1]
		chosen = &last
		decision.Skipped = len(missed) - 1
	}

	if chosen != nil {
		trigger := store.BriefingTriggerCatchup
		if now.Sub(chosen.at) <= scheduledGraceWindow {
			trigger = store.BriefingTriggerScheduled
		}
		at := chosen.at
		decision.Run = &store.BriefingRun{
			UserID:             sched.UserID,
			Kind:               sched.Kind,
			Trigger:            trigger,
			ScheduledLocalDate: chosen.localDate,
			ScheduledAt:        &at,
			AdvancesCursor:     sched.Kind == store.BriefingKindAfternoon,
			Status:             store.BriefingStatusPending,
		}
	}
	return decision, nil
}
