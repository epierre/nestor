package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/epierre/nestor/internal/store/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

const dbUsage = `usage:
  nestor db provision-mail-indexer   (reads the mail_indexer Postgres password from stdin)`

type mailIndexerProvisioner func(ctx context.Context, dbURL, password string) error

func defaultProvisionMailIndexer(ctx context.Context, dbURL, password string) error {
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	return postgres.ProvisionMailIndexerRole(ctx, pool, password)
}

func runDB(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout io.Writer) error {
	return runDBWithProvisioner(ctx, args, getenv, stdin, stdout, defaultProvisionMailIndexer)
}

func runDBWithProvisioner(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout io.Writer,
	provision mailIndexerProvisioner,
) error {
	if len(args) != 1 || args[0] != "provision-mail-indexer" {
		return errors.New(dbUsage)
	}
	dbURL := strings.TrimSpace(getenv("DATABASE_URL"))
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 4096))
	if err != nil {
		return fmt.Errorf("read password from stdin: %w", err)
	}
	pw := string(bytes.TrimRight(raw, "\r\n"))
	if strings.TrimSpace(pw) == "" {
		return errors.New("mail_indexer password from stdin must not be empty")
	}
	if err := provision(ctx, dbURL, pw); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "provisioned login role mail_indexer with mail_indexer_role")
	return err
}
