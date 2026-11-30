package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRunner struct {
	calls atomic.Int32
}

func (f *fakeRunner) SyncOnce(context.Context) error {
	f.calls.Add(1)
	return nil
}

func TestMailIndexerConfigAndGracefulShutdown(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

	t.Run("requires DATABASE_URL and CREDENTIALS_KEY", func(t *testing.T) {
		_, err := loadConfig(func(string) string { return "" })
		if err == nil || !strings.Contains(err.Error(), "DATABASE_URL") || !strings.Contains(err.Error(), "CREDENTIALS_KEY") {
			t.Fatalf("loadConfig err = %v, want DATABASE_URL and CREDENTIALS_KEY errors", err)
		}
	})

	t.Run("rejects external SANDBOXD_URL and invalid intervals", func(t *testing.T) {
		_, err := loadConfig(func(k string) string {
			switch k {
			case "DATABASE_URL":
				return "postgres://mail_indexer:pw@postgres:5432/nestor?sslmode=disable"
			case "CREDENTIALS_KEY":
				return validKey
			case "SANDBOXD_URL":
				return "https://evil.example/extract"
			case "MAIL_SYNC_INTERVAL":
				return "-5s"
			case "MAIL_SYNC_BATCH_SIZE":
				return "0"
			default:
				return ""
			}
		})
		if err == nil || !strings.Contains(err.Error(), "SANDBOXD_URL") || !strings.Contains(err.Error(), "MAIL_SYNC_INTERVAL") || !strings.Contains(err.Error(), "MAIL_SYNC_BATCH_SIZE") {
			t.Fatalf("loadConfig err = %v", err)
		}
	})

	t.Run("loads defaults and runs loop until context cancel", func(t *testing.T) {
		cfg, err := loadConfig(func(k string) string {
			switch k {
			case "DATABASE_URL":
				return "postgres://mail_indexer:pw@postgres:5432/nestor?sslmode=disable"
			case "CREDENTIALS_KEY":
				return validKey
			case "SANDBOXD_URL":
				return "http://sandboxd:8080"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.SyncInterval != defaultSyncInterval || cfg.SyncBatchSize != defaultSyncBatchSize || cfg.FlagRefreshInterval != defaultFlagRefreshInterval {
			t.Errorf("unexpected defaults: %+v", cfg)
		}

		ctx, cancel := context.WithCancel(context.Background())
		runner := &fakeRunner{}
		done := make(chan struct{})
		go func() {
			runLoop(ctx, runner, nil, 15*time.Millisecond, slog.Default())
			close(done)
		}()

		time.Sleep(45 * time.Millisecond)
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("runLoop did not stop promptly on context cancel")
		}
		if runner.calls.Load() < 2 {
			t.Errorf("expected at least 2 SyncOnce calls, got %d", runner.calls.Load())
		}
	})
}

func TestMailIndexerConfigIdleCycleInterval(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	baseEnv := map[string]string{
		"DATABASE_URL":    "postgres://mail_indexer:pw@postgres:5432/nestor?sslmode=disable",
		"CREDENTIALS_KEY": validKey,
	}
	cfg, err := loadConfig(func(k string) string {
		if k == "MAIL_IDLE_CYCLE_INTERVAL" {
			return "22m"
		}
		return baseEnv[k]
	})
	if err != nil || cfg.IdleCycleInterval != 22*time.Minute {
		t.Fatalf("IdleCycleInterval = %v (%v), want 22m", cfg.IdleCycleInterval, err)
	}
	if _, err := loadConfig(func(k string) string {
		if k == "MAIL_IDLE_CYCLE_INTERVAL" {
			return "35m"
		}
		return baseEnv[k]
	}); err == nil || !strings.Contains(err.Error(), "MAIL_IDLE_CYCLE_INTERVAL") {
		t.Fatalf("expected >29m MAIL_IDLE_CYCLE_INTERVAL to fail, got %v", err)
	}
}
