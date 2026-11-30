package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	netmail "net/mail"
	"slices"
	"strings"

	"github.com/epierre/nestor/internal/config"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
)

const mailContactsUsage = `usage:
  nestor credentials mail-contacts upsert <user-id> <email> [--name <display-name>] [--capabilities schedule_meeting,intake_request] [--max-replies-per-day 10] [--enabled true|false]
  nestor credentials mail-contacts list <user-id>
  nestor credentials mail-contacts disable <user-id> <email>
  nestor credentials mail-contacts delete <user-id> <email>`

func runMailContacts(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(mailContactsUsage)
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	st, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	return runMailContactsCommand(ctx, st, args, stdout)
}

func runMailContactsCommand(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New(mailContactsUsage)
	}
	switch args[0] {
	case "upsert":
		return runMailContactsUpsert(ctx, st, args[1:], stdout)
	case "list":
		return runMailContactsList(ctx, st, args[1:], stdout)
	case "disable":
		return runMailContactsDisable(ctx, st, args[1:], stdout)
	case "delete":
		return runMailContactsDelete(ctx, st, args[1:], stdout)
	default:
		return errors.New(mailContactsUsage)
	}
}

func parseUserAndEmail(args []string) (identity.UserID, string, []string, error) {
	if len(args) < 2 {
		return 0, "", nil, errors.New(mailContactsUsage)
	}
	user, err := parseMailUserID(args[0])
	if err != nil {
		return 0, "", nil, err
	}
	parsed, err := netmail.ParseAddress(strings.TrimSpace(args[1]))
	if err != nil || parsed.Address == "" || !strings.Contains(parsed.Address, "@") {
		return 0, "", nil, fmt.Errorf("invalid email address %q", args[1])
	}
	return user, strings.ToLower(strings.TrimSpace(parsed.Address)), args[2:], nil
}

func runMailContactsUpsert(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	user, email, rest, err := parseUserAndEmail(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("mail-contacts upsert", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "display name")
	capsRaw := fs.String("capabilities", "schedule_meeting,intake_request", "comma-separated capabilities")
	maxReplies := fs.Int("max-replies-per-day", 10, "max replies per day")
	enabled := fs.Bool("enabled", true, "whether contact is enabled")
	if err := fs.Parse(rest); err != nil {
		return fmt.Errorf("parse mail-contacts upsert flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	caps, err := parseContactCapabilities(*capsRaw)
	if err != nil {
		return err
	}
	saved, err := st.UpsertTrustedContact(identity.WithUser(ctx, user), user, store.TrustedEmailContact{
		Email:            email,
		DisplayName:      strings.TrimSpace(*name),
		Enabled:          *enabled,
		Capabilities:     caps,
		MaxRepliesPerDay: *maxReplies,
	})
	if err != nil {
		return fmt.Errorf("upsert trusted contact: %w", err)
	}
	_, err = fmt.Fprintf(stdout, "saved trusted contact %s for user %d (enabled=%t capabilities=%s)\n",
		saved.Email, user, saved.Enabled, strings.Join(saved.Capabilities, ","))
	return err
}

func runMailContactsList(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New(mailContactsUsage)
	}
	user, err := parseMailUserID(args[0])
	if err != nil {
		return err
	}
	contacts, err := st.ListTrustedContacts(identity.WithUser(ctx, user), user)
	if err != nil {
		return fmt.Errorf("list trusted contacts: %w", err)
	}
	if len(contacts) == 0 {
		_, err := fmt.Fprintf(stdout, "no trusted contacts for user %d\n", user)
		return err
	}
	for _, c := range contacts {
		if _, err := fmt.Fprintf(stdout, "%s\tname=%q\tenabled=%t\tcapabilities=%s\tmax_replies_per_day=%d\n",
			c.Email, c.DisplayName, c.Enabled, strings.Join(c.Capabilities, ","), c.MaxRepliesPerDay,
		); err != nil {
			return err
		}
	}
	return nil
}

func runMailContactsDisable(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	user, email, rest, err := parseUserAndEmail(args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New(mailContactsUsage)
	}
	uCtx := identity.WithUser(ctx, user)
	c, err := st.GetTrustedContact(uCtx, user, email)
	if err != nil {
		return fmt.Errorf("lookup trusted contact %q: %w", email, err)
	}
	c.Enabled = false
	if _, err := st.UpsertTrustedContact(uCtx, user, c); err != nil {
		return fmt.Errorf("disable trusted contact %q: %w", email, err)
	}
	_, err = fmt.Fprintf(stdout, "disabled trusted contact %s for user %d\n", email, user)
	return err
}

func runMailContactsDelete(ctx context.Context, st store.Store, args []string, stdout io.Writer) error {
	user, email, rest, err := parseUserAndEmail(args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New(mailContactsUsage)
	}
	if err := st.DeleteTrustedContact(identity.WithUser(ctx, user), user, email); err != nil {
		return fmt.Errorf("delete trusted contact %q: %w", email, err)
	}
	_, err = fmt.Fprintf(stdout, "deleted trusted contact %s for user %d\n", email, user)
	return err
}

func parseContactCapabilities(raw string) ([]string, error) {
	seen := make(map[string]struct{})
	var caps []string
	for _, part := range strings.Split(raw, ",") {
		c := strings.TrimSpace(part)
		if c == "" {
			continue
		}
		if c != store.CapabilityScheduleMeeting && c != store.CapabilityIntakeRequest {
			return nil, fmt.Errorf("unknown capability %q (want %s or %s)", c, store.CapabilityScheduleMeeting, store.CapabilityIntakeRequest)
		}
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			caps = append(caps, c)
		}
	}
	if len(caps) == 0 {
		return nil, errors.New("at least one capability is required")
	}
	slices.Sort(caps)
	return caps, nil
}
