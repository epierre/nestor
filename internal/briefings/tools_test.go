package briefings

import (
	"context"
	"encoding/json"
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
