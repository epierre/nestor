package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/testutil"
)

func TestMailContactsCLI(t *testing.T) {
	st := testutil.NewFakeStore()
	ctx := context.Background()
	var out bytes.Buffer

	if err := runMailContactsCommand(ctx, st, []string{
		"upsert", "1", "Colleague@Example.com",
		"--name", "Dr. Martin",
		"--capabilities", "schedule_meeting,intake_request",
		"--max-replies-per-day", "8",
	}, &out); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	c, err := st.GetTrustedContact(identity.WithUser(ctx, 1), 1, "colleague@example.com")
	if err != nil {
		t.Fatalf("GetTrustedContact: %v", err)
	}
	if !c.Enabled || c.DisplayName != "Dr. Martin" || c.MaxRepliesPerDay != 8 {
		t.Fatalf("unexpected contact: %+v", c)
	}

	out.Reset()
	if err := runMailContactsCommand(ctx, st, []string{"list", "1"}, &out); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out.String(), "colleague@example.com") || !strings.Contains(out.String(), "enabled=true") {
		t.Errorf("list output = %q", out.String())
	}

	out.Reset()
	if err := runMailContactsCommand(ctx, st, []string{"disable", "1", "colleague@example.com"}, &out); err != nil {
		t.Fatalf("disable: %v", err)
	}
	c, _ = st.GetTrustedContact(identity.WithUser(ctx, 1), 1, "colleague@example.com")
	if c.Enabled {
		t.Error("expected contact to be disabled")
	}

	out.Reset()
	if err := runMailContactsCommand(ctx, st, []string{"delete", "1", "colleague@example.com"}, &out); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := st.GetTrustedContact(identity.WithUser(ctx, 1), 1, "colleague@example.com"); !errors.Is(err, store.ErrTrustedContactNotFound) {
		t.Errorf("after delete err = %v, want ErrTrustedContactNotFound", err)
	}

	// Does not require SYSTEM_PROMPT_FILE.
	err = runCredentials(ctx, []string{"mail-contacts"}, func(string) string { return "" }, strings.NewReader(""), &out)
	if err == nil || strings.Contains(err.Error(), "SYSTEM_PROMPT_FILE") {
		t.Errorf("runCredentials mail-contacts err = %v", err)
	}
}
