package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	netmail "net/mail"
	"slices"
	"strconv"
	"strings"

	"github.com/epierre/nestor/internal/config"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
)

const mailUsage = `usage:
  nestor credentials mail upsert <user-id> <account> --role personal|assistant --address <email> [flags]
  nestor credentials mail set-secret <user-id> <account> --kind imap|smtp   (secret read from stdin)
  nestor credentials mail list <user-id>
  nestor credentials mail test <user-id> <account> [--smtp]
  nestor credentials mail delete <user-id> <account>`

func runMailCredentials(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(mailUsage)
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if cfg.CredentialsKey == nil {
		return errors.New("CREDENTIALS_KEY is not set")
	}
	sealer, err := credentials.NewSealer(cfg.CredentialsKey)
	if err != nil {
		return err
	}
	st, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	return runMailCommand(ctx, st, sealer, mail.NewIMAPSMTPProvider(), args, stdin, stdout)
}

func runMailCommand(ctx context.Context, st store.Store, sealer *credentials.Sealer, prov mail.Provider, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(mailUsage)
	}
	switch args[0] {
	case "upsert":
		return runMailUpsert(ctx, st, args[1:], stdout)
	case "set-secret":
		return runMailSetSecret(ctx, st, sealer, args[1:], stdin, stdout)
	case "list":
		return runMailList(ctx, st, args[1:], stdout)
	case "test":
		return runMailTest(ctx, st, sealer, prov, args[1:], stdout)
	case "delete":
		return runMailDelete(ctx, st, args[1:], stdout)
	default:
		return errors.New(mailUsage)
	}
}

func parseMailUserID(raw string) (identity.UserID, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("user ID must be a positive integer, got %q", raw)
	}
	return identity.UserID(id), nil
}

func parseMailUserAndAccount(args []string) (identity.UserID, string, []string, error) {
	if len(args) < 2 {
		return 0, "", nil, errors.New(mailUsage)
	}
	user, err := parseMailUserID(args[0])
	if err != nil {
		return 0, "", nil, err
	}
	account := strings.TrimSpace(args[1])
	if err := mail.ValidateAccountSlug(account); err != nil {
		return 0, "", nil, err
	}
	return user, account, args[2:], nil
}

func runMailUpsert(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	user, account, rest, err := parseMailUserAndAccount(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("mail upsert", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	role := fs.String("role", "", "account role (personal|assistant)")
	address := fs.String("address", "", "email address")
	displayName := fs.String("display-name", "", "display name")
	imapHost := fs.String("imap-host", "imap.migadu.com", "IMAP host")
	imapPort := fs.Int("imap-port", 993, "IMAP port")
	imapUser := fs.String("imap-username", "", "IMAP username (defaults to --address)")
	smtpHost := fs.String("smtp-host", "smtp.migadu.com", "SMTP host")
	smtpPort := fs.Int("smtp-port", 465, "SMTP port")
	smtpTLS := fs.String("smtp-tls", store.SMTPTLSImplicit, "SMTP TLS mode (implicit|starttls)")
	smtpUser := fs.String("smtp-username", "", "SMTP username (defaults to --address)")
	maxHour := fs.Int("max-per-hour", 10, "max sends per hour")
	maxDay := fs.Int("max-per-day", 20, "max sends per day")
	ownerAddrsRaw := fs.String("owner-addresses", "", "comma-separated owner email addresses allowed for assistant intake")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("parse mail upsert flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *role != store.MailRolePersonal && *role != store.MailRoleAssistant {
		return errors.New("--role must be personal or assistant")
	}
	addr := strings.TrimSpace(*address)
	if addr == "" || !strings.Contains(addr, "@") {
		return errors.New("--address must be a valid email address")
	}
	if *smtpTLS != store.SMTPTLSImplicit && *smtpTLS != store.SMTPTLSStartTLS {
		return errors.New("--smtp-tls must be implicit or starttls")
	}
	iu := strings.TrimSpace(*imapUser)
	if iu == "" {
		iu = addr
	}
	su := strings.TrimSpace(*smtpUser)
	if su == "" && strings.TrimSpace(*smtpHost) != "" {
		su = addr
	}
	ownerAddrs, err := parseOwnerAddresses(*ownerAddrsRaw)
	if err != nil {
		return err
	}

	acct, err := st.UpsertMailAccount(identity.WithUser(ctx, user), user, store.MailAccount{
		Account:         account,
		Role:            *role,
		Address:         addr,
		DisplayName:     strings.TrimSpace(*displayName),
		Provider:        store.MailProviderIMAPSMTP,
		IMAPHost:        strings.TrimSpace(*imapHost),
		IMAPPort:        *imapPort,
		IMAPUsername:    iu,
		SMTPHost:        strings.TrimSpace(*smtpHost),
		SMTPPort:        *smtpPort,
		SMTPTLS:         *smtpTLS,
		SMTPUsername:    su,
		MaxSendsPerHour: *maxHour,
		MaxSendsPerDay:  *maxDay,
		OwnerAddresses:  ownerAddrs,
	})
	if err != nil {
		return fmt.Errorf("upsert mail account: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "saved mail account %s (%s) for user %d: %s\n", acct.Account, acct.Role, user, acct.Address)
	return err
}

func runMailSetSecret(ctx context.Context, st store.Store, sealer *credentials.Sealer, args []string, stdin io.Reader, stdout io.Writer) error {
	user, account, rest, err := parseMailUserAndAccount(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("mail set-secret", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	kind := fs.String("kind", "", "secret kind (imap|smtp)")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("parse mail set-secret flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	var key string
	switch *kind {
	case "imap":
		key = mail.IMAPCredentialKey(account)
	case "smtp":
		key = mail.SMTPCredentialKey(account)
	default:
		return errors.New("--kind must be imap or smtp")
	}

	if _, err := st.GetMailAccount(identity.WithUser(ctx, user), user, account); err != nil {
		return fmt.Errorf("lookup mail account %q: %w", account, err)
	}
	return setCredential(ctx, st, sealer, user, key, stdin, stdout)
}

func runMailList(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New(mailUsage)
	}
	user, err := parseMailUserID(args[0])
	if err != nil {
		return err
	}
	userCtx := identity.WithUser(ctx, user)
	accounts, err := st.ListMailAccounts(userCtx, user)
	if err != nil {
		return fmt.Errorf("list mail accounts: %w", err)
	}
	if len(accounts) == 0 {
		_, err := fmt.Fprintf(stdout, "no mail accounts for user %d\n", user)
		return err
	}
	for _, a := range accounts {
		imapStatus := "missing"
		if _, err := st.GetCredential(userCtx, user, mail.IMAPCredentialKey(a.Account)); err == nil {
			imapStatus = "set"
		}
		smtpStatus := "missing"
		if _, err := st.GetCredential(userCtx, user, mail.SMTPCredentialKey(a.Account)); err == nil {
			smtpStatus = "set"
		}
		ownerCol := ""
		if len(a.OwnerAddresses) > 0 {
			ownerCol = "\towner_addresses=" + strings.Join(a.OwnerAddresses, ",")
		}
		if _, err := fmt.Fprintf(stdout, "%s\trole=%s\taddress=%s\timap=%s:%d (%s)\tsmtp=%s:%d/%s (%s)\tlimits=%d/h,%d/d%s\n",
			a.Account, a.Role, a.Address,
			a.IMAPHost, a.IMAPPort, imapStatus,
			a.SMTPHost, a.SMTPPort, a.SMTPTLS, smtpStatus,
			a.MaxSendsPerHour, a.MaxSendsPerDay, ownerCol,
		); err != nil {
			return err
		}
	}
	return nil
}

func runMailTest(ctx context.Context, st store.Store, sealer *credentials.Sealer, prov mail.Provider, args []string, stdout io.Writer) error {
	user, account, rest, err := parseMailUserAndAccount(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("mail test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	testSMTP := fs.Bool("smtp", false, "also test SMTP authentication")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("parse mail test flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	userCtx := identity.WithUser(ctx, user)
	acct, err := st.GetMailAccount(userCtx, user, account)
	if err != nil {
		return fmt.Errorf("lookup mail account %q: %w", account, err)
	}
	imapCfg, err := mail.OpenIMAPConfig(userCtx, st, sealer, user, acct)
	if err != nil {
		return fmt.Errorf("imap config: %w", err)
	}
	imapRes, err := prov.TestIMAP(ctx, imapCfg)
	if err != nil {
		return fmt.Errorf("imap test failed: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "imap ok (%s): drafts=%q custom_keywords=%t\n", account, imapRes.DraftsFolder, imapRes.CustomKeywords); err != nil {
		return err
	}

	if *testSMTP {
		if acct.SMTPHost == "" || acct.SMTPUsername == "" {
			return fmt.Errorf("account %q has incomplete SMTP configuration", account)
		}
		if sealer == nil {
			return errors.New("CREDENTIALS_KEY is not set")
		}
		key := mail.SMTPCredentialKey(acct.Account)
		cred, err := st.GetCredential(userCtx, user, key)
		if err != nil {
			return fmt.Errorf("read %s: %w", key, err)
		}
		plain, err := sealer.Open(user, key, cred.Ciphertext, cred.Nonce)
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", key, err)
		}
		smtpCfg := mail.SMTPConfig{
			Host:       acct.SMTPHost,
			Port:       acct.SMTPPort,
			TLSMode:    acct.SMTPTLS,
			Username:   acct.SMTPUsername,
			Secret:     string(plain),
			AuthMethod: mail.AuthPlain,
		}
		if err := prov.TestSMTP(ctx, smtpCfg); err != nil {
			return fmt.Errorf("smtp test failed: %w", err)
		}
		if _, err := fmt.Fprintf(stdout, "smtp ok (%s)\n", account); err != nil {
			return err
		}
	}
	return nil
}

func runMailDelete(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	user, account, rest, err := parseMailUserAndAccount(args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New(mailUsage)
	}
	if err := st.DeleteMailAccount(identity.WithUser(ctx, user), user, account); err != nil {
		return fmt.Errorf("delete mail account %q: %w", account, err)
	}
	_, err = fmt.Fprintf(stdout, "deleted mail account %s for user %d\n", account, user)
	return err
}

func parseOwnerAddresses(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		parsed, err := netmail.ParseAddress(trimmed)
		if err != nil || parsed.Address == "" || !strings.Contains(parsed.Address, "@") {
			return nil, fmt.Errorf("invalid email in --owner-addresses: %q", trimmed)
		}
		norm := strings.ToLower(strings.TrimSpace(parsed.Address))
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out, nil
}
