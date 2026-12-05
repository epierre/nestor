package briefings

import (
	"testing"
	"time"

	"github.com/epierre/nestor/internal/store"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

func TestNextRunDSTTransitions(t *testing.T) {
	zurich := mustLoc(t, "Europe/Zurich")

	t.Run("spring-forward non-existent 02:30 fires at first valid instant 03:00 CEST", func(t *testing.T) {
		// 2026-03-29 in Europe/Zurich springs forward 02:00 CET -> 03:00 CEST.
		slot := SlotInstant(2026, 3, 29, 2, 30, zurich)
		want := time.Date(2026, 3, 29, 3, 0, 0, 0, zurich)
		if !slot.Equal(want) {
			t.Errorf("spring-forward SlotInstant = %v, want %v", slot, want)
		}
	})

	t.Run("fall-back repeated 02:30 fires once on first occurrence (CEST) and advances to next day", func(t *testing.T) {
		// 2026-10-25 in Europe/Zurich falls back 03:00 CEST -> 02:00 CET.
		slot := SlotInstant(2026, 10, 25, 2, 30, zurich)
		// First occurrence is 02:30 CEST = 00:30 UTC (second occurrence would be 01:30 UTC).
		wantFirst := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC)
		if !slot.Equal(wantFirst) {
			t.Fatalf("fall-back SlotInstant = %v (UTC %v), want %v", slot, slot.UTC(), wantFirst)
		}

		// After the first occurrence runs at 00:31 UTC (still 02:31 CEST before the fall-back),
		// NextRunAfter must advance to Monday 2026-10-26 02:30 CET, NOT repeat 2026-10-25.
		sched := store.BriefingSchedule{
			Kind:       store.BriefingKindMorning,
			Enabled:    true,
			DaysOfWeek: []int{0, 1, 2, 3, 4, 5, 6},
			TimeOfDay:  "02:30",
			Timezone:   "Europe/Zurich",
		}
		next, err := NextRunAfter(sched, wantFirst.Add(time.Minute), zurich)
		if err != nil || next == nil {
			t.Fatalf("NextRunAfter = (%v, %v)", next, err)
		}
		wantNext := time.Date(2026, 10, 26, 2, 30, 0, 0, zurich)
		if !next.Equal(wantNext) {
			t.Errorf("NextRunAfter during fall-back = %v, want %v", next.In(zurich), wantNext)
		}
	})
}

func TestPauseUntilExclusiveNoCatchUp(t *testing.T) {
	zurich := mustLoc(t, "Europe/Zurich")
	sched := store.BriefingSchedule{
		UserID:     1,
		Kind:       store.BriefingKindMorning,
		Enabled:    true,
		DaysOfWeek: []int{0, 1, 2, 3, 4, 5, 6},
		TimeOfDay:  "08:00",
		PauseUntil: "2026-12-10",
	}

	// NextRunAfter on Dec 7 skips Dec 8 and Dec 9 and lands on Dec 10 08:00.
	dec7 := time.Date(2026, 12, 7, 9, 0, 0, 0, zurich)
	next, err := NextRunAfter(sched, dec7, zurich)
	if err != nil || next == nil {
		t.Fatalf("NextRunAfter = (%v, %v)", next, err)
	}
	wantDec10 := time.Date(2026, 12, 10, 8, 0, 0, 0, zurich)
	if !next.Equal(wantDec10) {
		t.Fatalf("next = %v, want %v", next.In(zurich), wantDec10)
	}

	// Even if NextRunAt was stale on Dec 8 while paused until Dec 10, evaluating on Dec 9
	// produces zero catch-up runs and advances NextRunAt to Dec 10 08:00.
	staleNext := time.Date(2026, 12, 8, 8, 0, 0, 0, zurich)
	sched.NextRunAt = &staleNext
	dec9 := time.Date(2026, 12, 9, 10, 0, 0, 0, zurich)
	dec, err := EvaluateDueSchedule(sched, dec9, zurich)
	if err != nil {
		t.Fatalf("EvaluateDueSchedule Dec 9: %v", err)
	}
	if !dec.Due || dec.Run != nil {
		t.Fatalf("Dec 9 decision = %+v, want Due=true Run=nil", dec)
	}
	if dec.NextRunAt == nil || !dec.NextRunAt.Equal(wantDec10) {
		t.Fatalf("Dec 9 NextRunAt = %v, want %v", dec.NextRunAt, wantDec10)
	}

	// On Dec 10 at 08:00, pause_until is exclusive so it runs normally.
	sched.NextRunAt = dec.NextRunAt
	dec10 := time.Date(2026, 12, 10, 8, 1, 0, 0, zurich)
	dec, err = EvaluateDueSchedule(sched, dec10, zurich)
	if err != nil {
		t.Fatalf("EvaluateDueSchedule Dec 10: %v", err)
	}
	if !dec.Due || dec.Run == nil {
		t.Fatalf("Dec 10 decision = %+v, want Run != nil", dec)
	}
	if dec.Run.ScheduledLocalDate != "2026-12-10" || dec.Run.Trigger != store.BriefingTriggerScheduled {
		t.Errorf("Dec 10 run = %+v, want date=2026-12-10 trigger=scheduled", dec.Run)
	}
}

func TestCatchUpCoalescingMorningSameDayAndAfternoon(t *testing.T) {
	zurich := mustLoc(t, "Europe/Zurich")
	// Offline from Monday 2026-12-07 07:00 until Thursday 2026-12-10 10:00.
	monMorning := time.Date(2026, 12, 7, 8, 0, 0, 0, zurich)
	monAfternoon := time.Date(2026, 12, 7, 17, 0, 0, 0, zurich)
	thu10 := time.Date(2026, 12, 10, 10, 0, 0, 0, zurich)

	morning := store.BriefingSchedule{
		UserID:     1,
		Kind:       store.BriefingKindMorning,
		Enabled:    true,
		DaysOfWeek: []int{1, 2, 3, 4, 5},
		TimeOfDay:  "08:00",
		NextRunAt:  &monMorning,
	}
	mDec, err := EvaluateDueSchedule(morning, thu10, zurich)
	if err != nil {
		t.Fatalf("EvaluateDueSchedule morning: %v", err)
	}
	if !mDec.Due || mDec.Run == nil {
		t.Fatalf("morning decision = %+v, want 1 catchup run", mDec)
	}
	if mDec.Run.ScheduledLocalDate != "2026-12-10" || mDec.Run.Trigger != store.BriefingTriggerCatchup || mDec.Run.AdvancesCursor {
		t.Errorf("morning run = %+v, want Thu 2026-12-10 catchup advances_cursor=false", mDec.Run)
	}
	if mDec.Skipped != 3 {
		t.Errorf("morning skipped = %d, want 3 (Mon-Wed)", mDec.Skipped)
	}
	wantFriMorning := time.Date(2026, 12, 11, 8, 0, 0, 0, zurich)
	if mDec.NextRunAt == nil || !mDec.NextRunAt.Equal(wantFriMorning) {
		t.Errorf("morning NextRunAt = %v, want %v", mDec.NextRunAt, wantFriMorning)
	}

	// If Nestor wakes up on Saturday 10:00 (not a scheduled weekday for morning),
	// morning skips Mon-Fri completely and enqueues zero runs.
	sat10 := time.Date(2026, 12, 12, 10, 0, 0, 0, zurich)
	mSatDec, err := EvaluateDueSchedule(morning, sat10, zurich)
	if err != nil {
		t.Fatalf("EvaluateDueSchedule morning Saturday: %v", err)
	}
	if mSatDec.Run != nil || mSatDec.Skipped != 5 {
		t.Errorf("morning Saturday = (run=%+v, skipped=%d), want nil run and 5 skipped", mSatDec.Run, mSatDec.Skipped)
	}

	// Afternoon: offline Mon 07:00 -> Thu 10:00 coalesces Mon/Tue/Wed into 1 run for Wed 2026-12-09.
	afternoon := store.BriefingSchedule{
		UserID:     1,
		Kind:       store.BriefingKindAfternoon,
		Enabled:    true,
		DaysOfWeek: []int{1, 2, 3, 4, 5},
		TimeOfDay:  "17:00",
		NextRunAt:  &monAfternoon,
	}
	aDec, err := EvaluateDueSchedule(afternoon, thu10, zurich)
	if err != nil {
		t.Fatalf("EvaluateDueSchedule afternoon: %v", err)
	}
	if !aDec.Due || aDec.Run == nil {
		t.Fatalf("afternoon decision = %+v, want 1 catchup run", aDec)
	}
	if aDec.Run.ScheduledLocalDate != "2026-12-09" || aDec.Run.Trigger != store.BriefingTriggerCatchup || !aDec.Run.AdvancesCursor {
		t.Errorf("afternoon run = %+v, want Wed 2026-12-09 catchup advances_cursor=true", aDec.Run)
	}
	if aDec.Skipped != 2 {
		t.Errorf("afternoon skipped = %d, want 2 (Mon-Tue)", aDec.Skipped)
	}
	wantThuAfternoon := time.Date(2026, 12, 10, 17, 0, 0, 0, zurich)
	if aDec.NextRunAt == nil || !aDec.NextRunAt.Equal(wantThuAfternoon) {
		t.Errorf("afternoon NextRunAt = %v, want %v", aDec.NextRunAt, wantThuAfternoon)
	}
}

func TestScheduleEditForwardOnly(t *testing.T) {
	zurich := mustLoc(t, "Europe/Zurich")
	// At 09:00 on Monday 2026-12-07, user edits morning time_of_day from 10:00 to 08:00.
	// NextRunAfter must return Tuesday 2026-12-08 08:00 (> now), never Monday 08:00.
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, zurich)
	sched := store.BriefingSchedule{
		Kind:       store.BriefingKindMorning,
		Enabled:    true,
		DaysOfWeek: []int{1, 2, 3, 4, 5},
		TimeOfDay:  "08:00",
	}
	next, err := NextRunAfter(sched, now, zurich)
	if err != nil || next == nil {
		t.Fatalf("NextRunAfter = (%v, %v)", next, err)
	}
	want := time.Date(2026, 12, 8, 8, 0, 0, 0, zurich)
	if !next.Equal(want) {
		t.Errorf("next = %v, want %v", next.In(zurich), want)
	}
	if !next.After(now) {
		t.Errorf("next %v is not strictly after now %v", next, now)
	}
}
