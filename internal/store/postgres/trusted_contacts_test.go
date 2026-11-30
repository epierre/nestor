//go:build integration

package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/store"
)

func TestTrustedContactsTwoUserIsolation(t *testing.T) {
	st, _, a, b, ctxA, ctxB := twoScoped(t)

	if _, err := st.UpsertTrustedContact(ctxA, a, store.TrustedEmailContact{
		Email:            "Colleague@Example.com",
		DisplayName:      "Alice Colleague",
		Enabled:          true,
		Capabilities:     []string{store.CapabilityScheduleMeeting},
		MaxRepliesPerDay: 5,
	}); err != nil {
		t.Fatalf("UpsertTrustedContact A: %v", err)
	}
	if _, err := st.UpsertTrustedContact(ctxB, b, store.TrustedEmailContact{
		Email:            "colleague@example.com",
		DisplayName:      "Bob Colleague",
		Enabled:          true,
		Capabilities:     []string{store.CapabilityIntakeRequest},
		MaxRepliesPerDay: 12,
	}); err != nil {
		t.Fatalf("UpsertTrustedContact B: %v", err)
	}

	gotA, err := st.GetTrustedContact(ctxA, a, "colleague@example.com")
	if err != nil || gotA.DisplayName != "Alice Colleague" || gotA.MaxRepliesPerDay != 5 {
		t.Fatalf("GetTrustedContact A = %+v (%v)", gotA, err)
	}
	gotB, err := st.GetTrustedContact(ctxB, b, "colleague@example.com")
	if err != nil || gotB.DisplayName != "Bob Colleague" || gotB.MaxRepliesPerDay != 12 {
		t.Fatalf("GetTrustedContact B = %+v (%v)", gotB, err)
	}

	// Trusted-email conversations are isolated across users and from Telegram/owner-email.
	tgA, _ := st.ActiveConversation(ctxA, a)
	emA, _ := st.EmailThreadConversation(ctxA, a, "<t1@example.com>")
	trA, err := st.TrustedEmailThreadConversation(ctxA, a, "colleague@example.com", "<t1@example.com>")
	if err != nil {
		t.Fatalf("TrustedEmailThreadConversation A: %v", err)
	}
	trB, err := st.TrustedEmailThreadConversation(ctxB, b, "colleague@example.com", "<t1@example.com>")
	if err != nil {
		t.Fatalf("TrustedEmailThreadConversation B: %v", err)
	}
	if trA.ID == tgA.ID || trA.ID == emA.ID || trA.ID == trB.ID {
		t.Fatalf("expected distinct conversation IDs: tgA=%d emA=%d trA=%d trB=%d", tgA.ID, emA.ID, trA.ID, trB.ID)
	}

	now := time.Now().UTC()
	if err := st.RecordTrustedContactSend(ctxA, a, "colleague@example.com", "<t1@example.com>", now); err != nil {
		t.Fatalf("RecordTrustedContactSend A: %v", err)
	}
	if n, err := st.CountTrustedContactSendsSince(ctxB, b, "colleague@example.com", now.Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("CountTrustedContactSendsSince B = %d (%v), want 0", n, err)
	}
	if n, err := st.CountTrustedThreadReplies(ctxA, a, "colleague@example.com", "<t1@example.com>"); err != nil || n != 1 {
		t.Fatalf("CountTrustedThreadReplies A = %d (%v), want 1", n, err)
	}

	if err := st.DeleteTrustedContact(ctxA, a, "colleague@example.com"); err != nil {
		t.Fatalf("DeleteTrustedContact A: %v", err)
	}
	if _, err := st.GetTrustedContact(ctxA, a, "colleague@example.com"); !errors.Is(err, store.ErrTrustedContactNotFound) {
		t.Fatalf("after delete A: err = %v, want ErrTrustedContactNotFound", err)
	}
	if _, err := st.GetTrustedContact(ctxB, b, "colleague@example.com"); err != nil {
		t.Fatalf("user B contact affected by user A delete: %v", err)
	}
}
