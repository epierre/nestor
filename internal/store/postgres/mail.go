package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
)

const mailAccountColumns = `user_id, account, role, address, display_name, provider, imap_host, imap_port, imap_username, smtp_host, smtp_port, smtp_tls, smtp_username, max_sends_per_hour, max_sends_per_day, owner_addresses, created_at, updated_at`

func scanMailAccount(row pgx.Row) (store.MailAccount, error) {
	var a store.MailAccount
	err := row.Scan(
		&a.UserID, &a.Account, &a.Role, &a.Address, &a.DisplayName, &a.Provider,
		&a.IMAPHost, &a.IMAPPort, &a.IMAPUsername,
		&a.SMTPHost, &a.SMTPPort, &a.SMTPTLS, &a.SMTPUsername,
		&a.MaxSendsPerHour, &a.MaxSendsPerDay, &a.OwnerAddresses, &a.CreatedAt, &a.UpdatedAt,
	)
	return a, err
}

func applyMailAccountDefaults(a store.MailAccount) store.MailAccount {
	if a.Provider == "" {
		a.Provider = store.MailProviderIMAPSMTP
	}
	if a.SMTPPort == 0 {
		a.SMTPPort = 465
	}
	if a.SMTPTLS == "" {
		a.SMTPTLS = store.SMTPTLSImplicit
	}
	if a.MaxSendsPerHour == 0 {
		a.MaxSendsPerHour = 10
	}
	if a.MaxSendsPerDay == 0 {
		a.MaxSendsPerDay = 20
	}
	return a
}

// UpsertMailAccount implements store.Store.
func (s *Store) UpsertMailAccount(ctx context.Context, user identity.UserID, acct store.MailAccount) (store.MailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.MailAccount{}, err
	}
	acct = applyMailAccountDefaults(acct)
	ownerAddrs := nonNilSlice(acct.OwnerAddresses)
	got, err := scanMailAccount(s.pool.QueryRow(ctx, `
		INSERT INTO mail_accounts (
			user_id, account, role, address, display_name, provider,
			imap_host, imap_port, imap_username,
			smtp_host, smtp_port, smtp_tls, smtp_username,
			max_sends_per_hour, max_sends_per_day, owner_addresses
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (user_id, account) DO UPDATE SET
			role               = EXCLUDED.role,
			address            = EXCLUDED.address,
			display_name       = EXCLUDED.display_name,
			provider           = EXCLUDED.provider,
			imap_host          = EXCLUDED.imap_host,
			imap_port          = EXCLUDED.imap_port,
			imap_username      = EXCLUDED.imap_username,
			smtp_host          = EXCLUDED.smtp_host,
			smtp_port          = EXCLUDED.smtp_port,
			smtp_tls           = EXCLUDED.smtp_tls,
			smtp_username      = EXCLUDED.smtp_username,
			max_sends_per_hour = EXCLUDED.max_sends_per_hour,
			max_sends_per_day  = EXCLUDED.max_sends_per_day,
			owner_addresses    = EXCLUDED.owner_addresses,
			updated_at         = now()
		RETURNING `+mailAccountColumns,
		user, acct.Account, acct.Role, acct.Address, acct.DisplayName, acct.Provider,
		acct.IMAPHost, acct.IMAPPort, acct.IMAPUsername,
		acct.SMTPHost, acct.SMTPPort, acct.SMTPTLS, acct.SMTPUsername,
		acct.MaxSendsPerHour, acct.MaxSendsPerDay, ownerAddrs,
	))
	if err != nil {
		return store.MailAccount{}, fmt.Errorf("upsert mail account: %w", err)
	}
	return got, nil
}

// GetMailAccount implements store.Store.
func (s *Store) GetMailAccount(ctx context.Context, user identity.UserID, account string) (store.MailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return store.MailAccount{}, err
	}
	got, err := scanMailAccount(s.pool.QueryRow(ctx, `
		SELECT `+mailAccountColumns+`
		FROM mail_accounts
		WHERE user_id = $1 AND account = $2`,
		user, account,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.MailAccount{}, store.ErrMailAccountNotFound
	}
	if err != nil {
		return store.MailAccount{}, fmt.Errorf("get mail account: %w", err)
	}
	return got, nil
}

// ListMailAccounts implements store.Store.
func (s *Store) ListMailAccounts(ctx context.Context, user identity.UserID) ([]store.MailAccount, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+mailAccountColumns+`
		FROM mail_accounts
		WHERE user_id = $1
		ORDER BY account ASC`,
		user,
	)
	if err != nil {
		return nil, fmt.Errorf("list mail accounts: %w", err)
	}
	accounts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.MailAccount, error) {
		return scanMailAccount(row)
	})
	if err != nil {
		return nil, fmt.Errorf("read mail accounts: %w", err)
	}
	return accounts, nil
}

// DeleteMailAccount implements store.Store.
func (s *Store) DeleteMailAccount(ctx context.Context, user identity.UserID, account string) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			DELETE FROM mail_accounts
			WHERE user_id = $1 AND account = $2`,
			user, account,
		)
		if err != nil {
			return fmt.Errorf("delete mail account: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return store.ErrMailAccountNotFound
		}
		keys := []string{"mail_imap_" + account, "mail_smtp_" + account}
		if _, err := tx.Exec(ctx, `
			DELETE FROM user_credentials
			WHERE user_id = $1 AND key = ANY($2)`,
			user, keys,
		); err != nil {
			return fmt.Errorf("delete mail account credentials: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// CountMailSendsSince implements store.Store.
func (s *Store) CountMailSendsSince(ctx context.Context, user identity.UserID, account string, since time.Time) (int, error) {
	if err := store.RequireUser(ctx, user); err != nil {
		return 0, err
	}
	var count int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM mail_send_log
		WHERE user_id = $1 AND account = $2 AND sent_at >= $3`,
		user, account, since,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count mail sends: %w", err)
	}
	return count, nil
}

// RecordMailSend implements store.Store.
func (s *Store) RecordMailSend(ctx context.Context, user identity.UserID, account string, sentAt time.Time) error {
	if err := store.RequireUser(ctx, user); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO mail_send_log (user_id, account, sent_at)
		VALUES ($1, $2, $3)`,
		user, account, sentAt,
	)
	if err != nil {
		return fmt.Errorf("record mail send: %w", err)
	}
	return nil
}
