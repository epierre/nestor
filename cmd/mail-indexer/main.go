// Command mail-indexer runs incremental IMAP mailbox syncing and local text-only attachment
// extraction into PostgreSQL using a least-privilege database role.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/mailindex"
	"github.com/epierre/nestor/internal/mailindex/extract"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/store/postgres"
)

const (
	defaultSyncInterval        = 2 * time.Minute
	defaultSyncBatchSize       = 50
	defaultFlagRefreshInterval = 15 * time.Minute
	defaultIdleCycleInterval   = 20 * time.Minute
)

type indexerConfig struct {
	DatabaseURL         string
	CredentialsKey      []byte
	SandboxdURL         string
	SyncInterval        time.Duration
	SyncBatchSize       int
	FlagRefreshInterval time.Duration
	IdleCycleInterval   time.Duration
}

func loadConfig(getenv func(string) string) (indexerConfig, error) {
	var errs []error
	get := func(name string) string { return strings.TrimSpace(getenv(name)) }

	cfg := indexerConfig{
		DatabaseURL:         get("DATABASE_URL"),
		SandboxdURL:         get("SANDBOXD_URL"),
		SyncInterval:        defaultSyncInterval,
		SyncBatchSize:       defaultSyncBatchSize,
		FlagRefreshInterval: defaultFlagRefreshInterval,
		IdleCycleInterval:   defaultIdleCycleInterval,
	}
	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	rawKey := get("CREDENTIALS_KEY")
	if rawKey == "" {
		errs = append(errs, errors.New("CREDENTIALS_KEY is required"))
	} else {
		key, err := credentials.ParseKey(rawKey)
		if err != nil {
			errs = append(errs, fmt.Errorf("CREDENTIALS_KEY: %w", err))
		}
		cfg.CredentialsKey = key
	}
	if cfg.SandboxdURL != "" && !isInternalHTTPURL(cfg.SandboxdURL) {
		errs = append(errs, errors.New("SANDBOXD_URL must be an http URL to an internal host, such as http://sandboxd:8080"))
	}
	if v := get("MAIL_SYNC_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, errors.New("MAIL_SYNC_INTERVAL must be a positive duration"))
		} else {
			cfg.SyncInterval = d
		}
	}
	if v := get("MAIL_SYNC_BATCH_SIZE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			errs = append(errs, errors.New("MAIL_SYNC_BATCH_SIZE must be a positive integer"))
		} else {
			cfg.SyncBatchSize = n
		}
	}
	if v := get("MAIL_FLAG_REFRESH_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, errors.New("MAIL_FLAG_REFRESH_INTERVAL must be a positive duration"))
		} else {
			cfg.FlagRefreshInterval = d
		}
	}
	if v := get("MAIL_IDLE_CYCLE_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > 29*time.Minute {
			errs = append(errs, errors.New("MAIL_IDLE_CYCLE_INTERVAL must be a positive duration <= 29m"))
		} else {
			cfg.IdleCycleInterval = d
		}
	}
	if err := errors.Join(errs...); err != nil {
		return indexerConfig{}, err
	}
	return cfg, nil
}

func isInternalHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	switch {
	case host == "":
		return false
	case host == "localhost" || !strings.Contains(host, ".") && net.ParseIP(host) == nil:
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

func main() {
	log := slog.New(obs.NewHandler(slog.NewJSONHandler(os.Stdout, nil)))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("mail-indexer stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	sealer, err := credentials.NewSealer(cfg.CredentialsKey)
	if err != nil {
		return fmt.Errorf("credentials sealer: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := postgres.OpenMailIndexStore(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open mail index store: %w", err)
	}
	defer st.Close()

	w := &mailindex.Worker{
		Store:               st,
		Sealer:              sealer,
		Provider:            mail.NewIMAPSMTPProvider(),
		PDF:                 extract.NewPDFClient(cfg.SandboxdURL).WithCaller("mail-indexer"),
		BatchSize:           cfg.SyncBatchSize,
		FlagRefreshInterval: cfg.FlagRefreshInterval,
		Log:                 log,
	}
	idleMgr := &mailindex.IdleManager{
		Worker:        w,
		CycleInterval: cfg.IdleCycleInterval,
	}
	defer idleMgr.Stop()
	log.Info("mail-indexer started", "sync_interval", cfg.SyncInterval, "batch_size", cfg.SyncBatchSize, "idle_cycle", cfg.IdleCycleInterval)
	runLoop(ctx, w, idleMgr, cfg.SyncInterval, log)
	log.Info("mail-indexer stopping")
	return nil
}

type syncRunner interface {
	SyncOnce(ctx context.Context) error
}

type idleReconciler interface {
	Reconcile(ctx context.Context) error
}

func runLoop(ctx context.Context, w syncRunner, idle idleReconciler, interval time.Duration, log *slog.Logger) {
	cycle := func() {
		cycleCtx := obs.WithRequestID(ctx, obs.NewRequestID())
		if err := w.SyncOnce(cycleCtx); err != nil && ctx.Err() == nil {
			log.WarnContext(cycleCtx, "mail sync cycle failed", "error", err)
		}
		if idle != nil {
			if err := idle.Reconcile(cycleCtx); err != nil && ctx.Err() == nil {
				log.WarnContext(cycleCtx, "mail idle reconcile failed", "error", err)
			}
		}
	}
	cycle()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cycle()
		}
	}
}
