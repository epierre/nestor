package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/obs"
)

func TestNestorAuthCLIListSetDisableRevoke(t *testing.T) {
	fs := httpauth.NewFakeStore()
	fs.UpsertUser(1, "Ana\x1b[31mEvil", true)
	fs.UpsertUser(2, "Ben", false)

	opener := func(_ context.Context, dbURL string) (httpauth.AdminStore, func(), error) {
		if dbURL == "" {
			t.Fatal("opener called with empty dbURL")
		}
		return fs, func() {}, nil
	}
	envWithDB := func(k string) string {
		if k == "DATABASE_URL" {
			return "postgres://nestor:pw@localhost:5432/nestor"
		}
		return ""
	}

	var logBuf bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(&logBuf, nil))))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	// 1. Validation failures reject cleanly before mutating state.
	badCases := []struct {
		name  string
		args  []string
		stdin string
		env   func(string) string
	}{
		{"missing subcommand", nil, "", envWithDB},
		{"missing DATABASE_URL", []string{"list"}, "", func(string) string { return "" }},
		{"nonexistent user", []string{"set-password", "999", "etienne"}, "valid-password-123\n", envWithDB},
		{"invalid login name", []string{"set-password", "1", "bad login!"}, "valid-password-123\n", envWithDB},
		{"short password", []string{"set-password", "1", "etienne"}, "short11\n", envWithDB},
		{"extra flag", []string{"set-password", "1", "etienne", "--password"}, "valid-password-123\n", envWithDB},
	}
	for _, tc := range badCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := runAuthWithOpener(context.Background(), tc.args, tc.env, strings.NewReader(tc.stdin), &out, opener)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if _, ok := fs.GetCredential(1); ok {
				t.Fatal("credential written despite validation failure")
			}
		})
	}

	// 2. set-password normalizes login name, hashes with Argon2id, omits secret from output/logs.
	const secret1 = "correct-horse-battery-123"
	var out bytes.Buffer
	if err := runAuthWithOpener(
		context.Background(),
		[]string{"set-password", "1", "Etienne"},
		envWithDB,
		strings.NewReader(secret1+"\r\n"),
		&out,
		opener,
	); err != nil {
		t.Fatalf("set-password: %v", err)
	}
	if strings.Contains(out.String(), secret1) {
		t.Errorf("stdout echoed secret: %q", out.String())
	}
	rec, ok := fs.GetCredential(1)
	if !ok || rec.LoginName != "etienne" || !strings.HasPrefix(rec.PasswordHash, "$argon2id$") {
		t.Fatalf("stored credential = (%+v, %v)", rec, ok)
	}
	if match, err := httpauth.VerifyPassword(secret1, rec.PasswordHash); err != nil || !match {
		t.Fatalf("VerifyPassword = (%v, %v), want true", match, err)
	}

	// Create an active session for user 1.
	sum1 := sha256.Sum256([]byte("session-token-1"))
	if err := fs.CreateHTTPSession(context.Background(), sum1[:], 1, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateHTTPSession: %v", err)
	}

	// 3. list escapes terminal control sequences and shows active session count.
	out.Reset()
	if err := runAuthWithOpener(context.Background(), []string{"list"}, envWithDB, strings.NewReader(""), &out, opener); err != nil {
		t.Fatalf("list: %v", err)
	}
	listOut := out.String()
	if strings.Contains(listOut, "\x1b") {
		t.Errorf("list output contains unescaped ANSI escape: %q", listOut)
	}
	if !strings.Contains(listOut, `Ana\u001b[31mEvil`) || !strings.Contains(listOut, "etienne") || !strings.Contains(listOut, "disabled") {
		t.Errorf("unexpected list output:\n%s", listOut)
	}

	// 4. revoke-sessions deletes sessions without disabling credential.
	out.Reset()
	if err := runAuthWithOpener(context.Background(), []string{"revoke-sessions", "1"}, envWithDB, strings.NewReader(""), &out, opener); err != nil {
		t.Fatalf("revoke-sessions: %v", err)
	}
	if fs.SessionCount(1) != 0 {
		t.Errorf("SessionCount after revoke-sessions = %d, want 0", fs.SessionCount(1))
	}
	if rec, _ := fs.GetCredential(1); !rec.Active {
		t.Error("credential should stay active after revoke-sessions")
	}

	// 5. Rotating password revokes active sessions.
	sum2 := sha256.Sum256([]byte("session-token-2"))
	_ = fs.CreateHTTPSession(context.Background(), sum2[:], 1, time.Now(), time.Now().Add(time.Hour))
	const secret2 = "rotated-horse-battery-456"
	out.Reset()
	if err := runAuthWithOpener(context.Background(), []string{"set-password", "1", "etienne"}, envWithDB, strings.NewReader(secret2+"\n"), &out, opener); err != nil {
		t.Fatalf("rotate set-password: %v", err)
	}
	if fs.SessionCount(1) != 0 {
		t.Errorf("SessionCount after password rotation = %d, want 0", fs.SessionCount(1))
	}

	// 6. disable marks web credential disabled and revokes active sessions.
	sum3 := sha256.Sum256([]byte("session-token-3"))
	_ = fs.CreateHTTPSession(context.Background(), sum3[:], 1, time.Now(), time.Now().Add(time.Hour))
	out.Reset()
	if err := runAuthWithOpener(context.Background(), []string{"disable", "1"}, envWithDB, strings.NewReader(""), &out, opener); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if fs.SessionCount(1) != 0 {
		t.Errorf("SessionCount after disable = %d, want 0", fs.SessionCount(1))
	}
	if rec, _ := fs.GetCredential(1); rec.Active {
		t.Error("credential should be inactive after disable")
	}

	// Logs never contain plaintext passwords.
	logs := logBuf.String()
	for _, s := range []string{secret1, secret2} {
		if strings.Contains(logs, s) {
			t.Errorf("logs leaked secret %q: %s", s, logs)
		}
	}
	_ = identity.UserID(1)
}
