package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestProvisionMailIndexerRoleCLI(t *testing.T) {
	const secret = "indexer-secret-xyz-123"
	envWithDB := func(k string) string {
		if k == "DATABASE_URL" {
			return "postgres://nestor:pw@localhost:5432/nestor?sslmode=disable"
		}
		// Explicitly leave SYSTEM_PROMPT_FILE, TELEGRAM_BOT_TOKEN, etc. unset.
		return ""
	}

	t.Run("reads password from stdin without echoing and ignores SYSTEM_PROMPT_FILE", func(t *testing.T) {
		var gotURL, gotPW string
		var out bytes.Buffer
		err := runDBWithProvisioner(
			context.Background(),
			[]string{"provision-mail-indexer"},
			envWithDB,
			strings.NewReader(secret+"\r\n"),
			&out,
			func(_ context.Context, dbURL, pw string) error {
				gotURL = dbURL
				gotPW = pw
				return nil
			},
		)
		if err != nil {
			t.Fatalf("runDBWithProvisioner: %v", err)
		}
		if gotURL != "postgres://nestor:pw@localhost:5432/nestor?sslmode=disable" {
			t.Errorf("gotURL = %q", gotURL)
		}
		if gotPW != secret {
			t.Errorf("gotPW = %q, want %q", gotPW, secret)
		}
		if strings.Contains(out.String(), secret) {
			t.Errorf("stdout echoed secret: %q", out.String())
		}
		if !strings.Contains(out.String(), "mail_indexer_role") {
			t.Errorf("stdout %q did not confirm provisioning", out.String())
		}
	})

	t.Run("rejects flags or extra arguments", func(t *testing.T) {
		var out bytes.Buffer
		err := runDBWithProvisioner(
			context.Background(),
			[]string{"provision-mail-indexer", "--password", secret},
			envWithDB,
			strings.NewReader(secret+"\n"),
			&out,
			func(context.Context, string, string) error {
				t.Fatal("provisioner should not be called")
				return nil
			},
		)
		if err == nil {
			t.Fatal("expected error when secret flag is passed")
		}
	})

	t.Run("rejects empty stdin", func(t *testing.T) {
		var out bytes.Buffer
		err := runDBWithProvisioner(
			context.Background(),
			[]string{"provision-mail-indexer"},
			envWithDB,
			strings.NewReader("   \n"),
			&out,
			func(context.Context, string, string) error {
				t.Fatal("provisioner should not be called")
				return nil
			},
		)
		if err == nil {
			t.Fatal("expected error for empty stdin")
		}
	})

	t.Run("requires DATABASE_URL", func(t *testing.T) {
		var out bytes.Buffer
		err := runDBWithProvisioner(
			context.Background(),
			[]string{"provision-mail-indexer"},
			func(string) string { return "" },
			strings.NewReader(secret+"\n"),
			&out,
			func(context.Context, string, string) error {
				t.Fatal("provisioner should not be called")
				return nil
			},
		)
		if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
			t.Fatalf("err = %v, want DATABASE_URL error", err)
		}
	})
}
