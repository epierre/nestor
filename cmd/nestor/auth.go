package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
)

var (
	_ httpauth.Store      = (*postgres.Store)(nil)
	_ httpauth.AdminStore = (*postgres.Store)(nil)
)

const authUsage = `usage:
  nestor auth list
  nestor auth set-password <user-id> <login-name>   (reads password from stdin)
  nestor auth disable <user-id>
  nestor auth revoke-sessions <user-id>`

type authStoreOpener func(ctx context.Context, dbURL string) (httpauth.AdminStore, func(), error)

func defaultOpenAuthStore(ctx context.Context, dbURL string) (httpauth.AdminStore, func(), error) {
	st, err := postgres.Open(ctx, dbURL)
	if err != nil {
		return nil, nil, fmt.Errorf("open store: %w", err)
	}
	return st, st.Close, nil
}

func runAuth(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout io.Writer) error {
	return runAuthWithOpener(ctx, args, getenv, stdin, stdout, defaultOpenAuthStore)
}

type authCommand struct {
	action    string
	userID    identity.UserID
	loginName string
}

func parseAuthCommand(args []string) (authCommand, error) {
	if len(args) == 0 {
		return authCommand{}, errors.New(authUsage)
	}
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") {
			return authCommand{}, errors.New(authUsage)
		}
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return authCommand{}, errors.New(authUsage)
		}
		return authCommand{action: "list"}, nil
	case "set-password":
		if len(args) != 3 {
			return authCommand{}, errors.New(authUsage)
		}
		uid, err := parseUserIDArg(args[1])
		if err != nil {
			return authCommand{}, err
		}
		loginName, err := httpauth.ValidateLoginName(args[2])
		if err != nil {
			return authCommand{}, err
		}
		return authCommand{action: "set-password", userID: uid, loginName: loginName}, nil
	case "disable", "revoke-sessions":
		if len(args) != 2 {
			return authCommand{}, errors.New(authUsage)
		}
		uid, err := parseUserIDArg(args[1])
		if err != nil {
			return authCommand{}, err
		}
		return authCommand{action: args[0], userID: uid}, nil
	default:
		return authCommand{}, errors.New(authUsage)
	}
}

func parseUserIDArg(raw string) (identity.UserID, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("user ID must be a positive integer, got %q", raw)
	}
	return identity.UserID(id), nil
}

func runAuthWithOpener(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdin io.Reader,
	stdout io.Writer,
	open authStoreOpener,
) error {
	cmd, err := parseAuthCommand(args)
	if err != nil {
		return err
	}

	var password string
	if cmd.action == "set-password" {
		raw, readErr := io.ReadAll(io.LimitReader(stdin, 4096))
		if readErr != nil {
			return fmt.Errorf("read password from stdin: %w", readErr)
		}
		password = string(bytes.TrimRight(raw, "\r\n"))
		if err := httpauth.ValidatePassword(password); err != nil {
			return err
		}
	}

	dbURL := strings.TrimSpace(getenv("DATABASE_URL"))
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	st, closeFn, err := open(ctx, dbURL)
	if err != nil {
		return err
	}
	defer closeFn()

	switch cmd.action {
	case "list":
		users, err := st.ListAuthUsers(ctx, time.Now().UTC())
		if err != nil {
			return err
		}
		return writeAuthUsersTable(stdout, users)
	case "set-password":
		hash, err := httpauth.HashPassword(password)
		if err != nil {
			return err
		}
		if err := st.UpsertWebCredential(ctx, cmd.userID, cmd.loginName, hash); err != nil {
			return err
		}
		slog.InfoContext(identity.WithUser(ctx, cmd.userID), "http auth admin", "event", "web_credential_updated", "login_name", cmd.loginName)
		_, err = fmt.Fprintf(stdout, "updated web login %s for user %d and revoked active sessions\n", cmd.loginName, cmd.userID)
		return err
	case "disable":
		revoked, err := st.DisableWebCredential(ctx, cmd.userID)
		if err != nil {
			return err
		}
		slog.InfoContext(identity.WithUser(ctx, cmd.userID), "http auth admin", "event", "web_credential_disabled", "revoked_sessions", revoked)
		_, err = fmt.Fprintf(stdout, "disabled web login for user %d (revoked %d session(s))\n", cmd.userID, revoked)
		return err
	case "revoke-sessions":
		revoked, err := st.DeleteUserHTTPSessions(ctx, cmd.userID)
		if err != nil {
			return err
		}
		slog.InfoContext(identity.WithUser(ctx, cmd.userID), "http auth admin", "event", "http_sessions_revoked", "revoked_sessions", revoked)
		_, err = fmt.Fprintf(stdout, "revoked %d session(s) for user %d\n", revoked, cmd.userID)
		return err
	default:
		return errors.New(authUsage)
	}
}

func writeAuthUsersTable(w io.Writer, users []store.AuthUserSummary) error {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "USER_ID\tDISPLAY_NAME\tUSER_STATUS\tLOGIN_NAME\tWEB_STATUS\tACTIVE_SESSIONS"); err != nil {
		return err
	}
	for _, u := range users {
		userStatus := "active"
		if u.UserDisabled {
			userStatus = "disabled"
		}
		loginName := "-"
		webStatus := "unset"
		if u.HasCredential {
			loginName = escapeTerminal(u.LoginName)
			webStatus = "active"
			if u.WebDisabled {
				webStatus = "disabled"
			}
		}
		if _, err := fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%d\n",
			u.UserID,
			escapeTerminal(u.DisplayName),
			userStatus,
			loginName,
			webStatus,
			u.ActiveSessions,
		); err != nil {
			return err
		}
	}
	return tw.Flush()
}
