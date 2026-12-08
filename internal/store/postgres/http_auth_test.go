//go:build integration

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

func TestPostgresHTTPAuthCredentialsAndSessions(t *testing.T) {
	ctx := context.Background()
	st, pool, a, b, _, _ := twoScoped(t)

	const (
		hash1 = "$argon2id$v=19$m=32768,t=2,p=1$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U"
		hash2 = "$argon2id$v=19$m=32768,t=2,p=1$b3RoZXJzYWx0c2Fs$b3RoZXJrZXlvdGhlcmtleW90aGVya2V5b3RoZXJrZXk"
	)

	// Missing user rejected on upsert and disable.
	if err := st.UpsertWebCredential(ctx, identity.UserID(99999), "ghost", hash1); !errors.Is(err, store.ErrUserNotFound) {
		t.Fatalf("UpsertWebCredential missing user = %v, want ErrUserNotFound", err)
	}
	if _, err := st.DisableWebCredential(ctx, identity.UserID(99999)); !errors.Is(err, store.ErrUserNotFound) {
		t.Fatalf("DisableWebCredential missing user = %v, want ErrUserNotFound", err)
	}
	if _, err := st.DisableWebCredential(ctx, a); !errors.Is(err, store.ErrWebCredentialNotFound) {
		t.Fatalf("DisableWebCredential no cred = %v, want ErrWebCredentialNotFound", err)
	}

	// Provision user A and user B.
	if err := st.UpsertWebCredential(ctx, a, "ana", hash1); err != nil {
		t.Fatalf("UpsertWebCredential A: %v", err)
	}
	if err := st.UpsertWebCredential(ctx, b, "ben", hash1); err != nil {
		t.Fatalf("UpsertWebCredential B: %v", err)
	}
	// Duplicate login name across users rejected.
	if err := st.UpsertWebCredential(ctx, b, "ana", hash2); !errors.Is(err, store.ErrLoginNameTaken) {
		t.Fatalf("duplicate login_name err = %v, want ErrLoginNameTaken", err)
	}

	// GetWebCredentialByLogin returns active record; missing returns ErrWebCredentialNotFound.
	rec, err := st.GetWebCredentialByLogin(ctx, "ana")
	if err != nil {
		t.Fatalf("GetWebCredentialByLogin: %v", err)
	}
	if rec.UserID != a || rec.LoginName != "ana" || rec.DisplayName != "Ana" || rec.PasswordHash != hash1 || !rec.Active {
		t.Errorf("got record %+v", rec)
	}
	if _, err := st.GetWebCredentialByLogin(ctx, "nobody"); !errors.Is(err, store.ErrWebCredentialNotFound) {
		t.Errorf("unknown login err = %v, want ErrWebCredentialNotFound", err)
	}

	// Create session and verify ResolveHTTPSession + 5m last_seen_at throttling.
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	sumA1 := sha256.Sum256([]byte("token-a-1"))
	if err := st.CreateHTTPSession(ctx, sumA1[:], a, t0, t0.Add(24*time.Hour)); err != nil {
		t.Fatalf("CreateHTTPSession: %v", err)
	}

	// Stored token_hash matches SHA-256 digest and not raw token.
	var storedHash []byte
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM http_sessions WHERE user_id = $1`, a).Scan(&storedHash); err != nil {
		t.Fatalf("query token_hash: %v", err)
	}
	if !bytes.Equal(storedHash, sumA1[:]) {
		t.Errorf("stored token_hash mismatch")
	}

	userA, err := st.ResolveHTTPSession(ctx, sumA1[:], t0.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("ResolveHTTPSession +2m: %v", err)
	}
	if userA.UserID != a || userA.DisplayName != "Ana" || userA.LoginName != "ana" {
		t.Errorf("ResolveHTTPSession user = %+v", userA)
	}
	var lastSeen time.Time
	if err := pool.QueryRow(ctx, `SELECT last_seen_at FROM http_sessions WHERE token_hash = $1`, sumA1[:]).Scan(&lastSeen); err != nil {
		t.Fatalf("read last_seen_at: %v", err)
	}
	if !lastSeen.Equal(t0) {
		t.Errorf("last_seen_at = %v, want throttled at %v", lastSeen, t0)
	}

	t6m := t0.Add(6 * time.Minute)
	if _, err := st.ResolveHTTPSession(ctx, sumA1[:], t6m); err != nil {
		t.Fatalf("ResolveHTTPSession +6m: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT last_seen_at FROM http_sessions WHERE token_hash = $1`, sumA1[:]).Scan(&lastSeen); err != nil {
		t.Fatalf("read last_seen_at after 6m: %v", err)
	}
	if !lastSeen.Equal(t6m) {
		t.Errorf("last_seen_at = %v, want updated to %v", lastSeen, t6m)
	}

	// Expired session rejected.
	if _, err := st.ResolveHTTPSession(ctx, sumA1[:], t0.Add(25*time.Hour)); !errors.Is(err, store.ErrHTTPSessionNotFound) {
		t.Errorf("expired ResolveHTTPSession err = %v, want ErrHTTPSessionNotFound", err)
	}

	// ListAuthUsers shows active sessions accurately.
	sumExp := sha256.Sum256([]byte("token-a-expired"))
	if err := st.CreateHTTPSession(ctx, sumExp[:], a, t0, t0.Add(time.Minute)); err != nil {
		t.Fatalf("CreateHTTPSession expired: %v", err)
	}
	summaries, err := st.ListAuthUsers(ctx, t6m)
	if err != nil {
		t.Fatalf("ListAuthUsers: %v", err)
	}
	if len(summaries) != 2 || summaries[0].UserID != a || summaries[0].ActiveSessions != 1 || summaries[1].ActiveSessions != 0 {
		t.Fatalf("ListAuthUsers = %+v", summaries)
	}

	// DeleteExpiredHTTPSessions removes only expired sessions.
	deletedExp, err := st.DeleteExpiredHTTPSessions(ctx, t6m)
	if err != nil || deletedExp != 1 {
		t.Fatalf("DeleteExpiredHTTPSessions = (%d, %v), want (1, nil)", deletedExp, err)
	}

	// UpsertWebCredential rotates password and revokes all existing sessions for A.
	if err := st.UpsertWebCredential(ctx, a, "ana.new", hash2); err != nil {
		t.Fatalf("rotate UpsertWebCredential: %v", err)
	}
	if _, err := st.ResolveHTTPSession(ctx, sumA1[:], t6m); !errors.Is(err, store.ErrHTTPSessionNotFound) {
		t.Errorf("session after password rotation = %v, want ErrHTTPSessionNotFound", err)
	}

	// DisableWebCredential marks disabled and revokes sessions.
	sumA2 := sha256.Sum256([]byte("token-a-2"))
	if err := st.CreateHTTPSession(ctx, sumA2[:], a, t6m, t6m.Add(time.Hour)); err != nil {
		t.Fatalf("CreateHTTPSession A2: %v", err)
	}
	revoked, err := st.DisableWebCredential(ctx, a)
	if err != nil || revoked != 1 {
		t.Fatalf("DisableWebCredential = (%d, %v), want (1, nil)", revoked, err)
	}
	recAfterDisable, err := st.GetWebCredentialByLogin(ctx, "ana.new")
	if err != nil || recAfterDisable.Active {
		t.Fatalf("GetWebCredentialByLogin after disable = (%+v, %v), want Active=false", recAfterDisable, err)
	}
	// Re-enabling via UpsertWebCredential restores active status.
	if err := st.UpsertWebCredential(ctx, a, "ana.new", hash2); err != nil {
		t.Fatalf("re-enable UpsertWebCredential: %v", err)
	}
	if err := st.CreateHTTPSession(ctx, sumA2[:], a, t6m, t6m.Add(time.Hour)); err != nil {
		t.Fatalf("CreateHTTPSession A2 again: %v", err)
	}

	// Removing user from allowlist (SyncAllowlist) causes ResolveHTTPSession and GetWebCredentialByLogin to mark inactive.
	syncAllowlist(t, st, "telegram", ben)
	if _, err := st.ResolveHTTPSession(ctx, sumA2[:], t6m); !errors.Is(err, store.ErrHTTPSessionNotFound) {
		t.Errorf("ResolveHTTPSession after SyncAllowlist disable = %v, want ErrHTTPSessionNotFound", err)
	}
	recUserDisabled, err := st.GetWebCredentialByLogin(ctx, "ana.new")
	if err != nil || recUserDisabled.Active {
		t.Errorf("GetWebCredentialByLogin after SyncAllowlist disable = (%+v, %v), want Active=false", recUserDisabled, err)
	}

	// DeleteHTTPSession and DeleteUserHTTPSessions.
	sumB1 := sha256.Sum256([]byte("token-b-1"))
	sumB2 := sha256.Sum256([]byte("token-b-2"))
	_ = st.CreateHTTPSession(ctx, sumB1[:], b, t6m, t6m.Add(time.Hour))
	_ = st.CreateHTTPSession(ctx, sumB2[:], b, t6m, t6m.Add(time.Hour))
	if err := st.DeleteHTTPSession(ctx, sumB1[:]); err != nil {
		t.Fatalf("DeleteHTTPSession: %v", err)
	}
	if err := st.DeleteHTTPSession(ctx, sumB1[:]); err != nil {
		t.Fatalf("DeleteHTTPSession idempotent: %v", err)
	}
	if revB, err := st.DeleteUserHTTPSessions(ctx, b); err != nil || revB != 1 {
		t.Fatalf("DeleteUserHTTPSessions = (%d, %v), want (1, nil)", revB, err)
	}
}
