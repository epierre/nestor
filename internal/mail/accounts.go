package mail

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/tools"
)

// Store is the user-scoped persistence surface required by the built-in mail tools.
type Store interface {
	GetMailAccount(ctx context.Context, user identity.UserID, account string) (store.MailAccount, error)
	ListMailAccounts(ctx context.Context, user identity.UserID) ([]store.MailAccount, error)
	GetCredential(ctx context.Context, user identity.UserID, key string) (store.Credential, error)
	CountMailSendsSince(ctx context.Context, user identity.UserID, account string, since time.Time) (int, error)
	RecordMailSend(ctx context.Context, user identity.UserID, account string, sentAt time.Time) error
	SearchIndexedMail(ctx context.Context, user identity.UserID, filter store.MailSearchFilter) ([]store.MailSearchHit, error)
	GetIndexedAttachment(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32, partID string) (store.IndexedAttachmentRecord, error)
	GetIndexedMessageAttachmentMeta(ctx context.Context, user identity.UserID, account, folder string, uidvalidity, uid uint32) (store.IndexedMessageMeta, error)
}

func resolveAccount(ctx context.Context, st Store, user identity.UserID, requested string) (store.MailAccount, error) {
	slug := strings.TrimSpace(requested)
	if slug != "" {
		if err := ValidateAccountSlug(slug); err != nil {
			return store.MailAccount{}, fmt.Errorf("%w: %v", tools.ErrValidation, err)
		}
		acct, err := st.GetMailAccount(ctx, user, slug)
		if errors.Is(err, store.ErrMailAccountNotFound) {
			return store.MailAccount{}, fmt.Errorf("%w: mail account %q not found", tools.ErrValidation, slug)
		}
		if err != nil {
			return store.MailAccount{}, err
		}
		return acct, nil
	}

	accounts, err := st.ListMailAccounts(ctx, user)
	if err != nil {
		return store.MailAccount{}, err
	}
	var personal []store.MailAccount
	var slugs []string
	for _, a := range accounts {
		slugs = append(slugs, a.Account)
		if a.Role == store.MailRolePersonal {
			personal = append(personal, a)
		}
	}
	if len(personal) == 1 {
		return personal[0], nil
	}
	if len(accounts) == 0 {
		return store.MailAccount{}, fmt.Errorf("%w: no mail accounts configured", tools.ErrValidation)
	}
	return store.MailAccount{}, fmt.Errorf("%w: account must be specified (configured accounts: %s)", tools.ErrValidation, strings.Join(slugs, ", "))
}

// OpenIMAPConfig decrypts acct's mail_imap_<account> credential and builds an IMAPConfig.
func OpenIMAPConfig(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID, acct store.MailAccount) (IMAPConfig, error) {
	if sealer == nil {
		return IMAPConfig{}, fmt.Errorf("%w: mail credentials unavailable (CREDENTIALS_KEY not set)", tools.ErrValidation)
	}
	if acct.IMAPHost == "" || acct.IMAPPort <= 0 || acct.IMAPUsername == "" {
		return IMAPConfig{}, fmt.Errorf("%w: account %q has incomplete IMAP configuration", tools.ErrValidation, acct.Account)
	}
	key := IMAPCredentialKey(acct.Account)
	secret, err := openAccountSecret(ctx, st, sealer, user, key)
	if err != nil {
		return IMAPConfig{}, err
	}
	return IMAPConfig{
		Host:       acct.IMAPHost,
		Port:       acct.IMAPPort,
		Username:   acct.IMAPUsername,
		Secret:     secret,
		AuthMethod: AuthPlain,
	}, nil
}

// OpenSMTPConfig verifies acct is a personal account with SMTP settings, decrypts
// mail_smtp_<account>, and builds an SMTPConfig.
func OpenSMTPConfig(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID, acct store.MailAccount) (SMTPConfig, error) {
	if acct.Role != store.MailRolePersonal {
		return SMTPConfig{}, fmt.Errorf("%w: mail_send only allows personal accounts, not %q (%s)", tools.ErrValidation, acct.Account, acct.Role)
	}
	if sealer == nil {
		return SMTPConfig{}, fmt.Errorf("%w: mail credentials unavailable (CREDENTIALS_KEY not set)", tools.ErrValidation)
	}
	if acct.SMTPHost == "" || acct.SMTPPort <= 0 || acct.SMTPUsername == "" {
		return SMTPConfig{}, fmt.Errorf("%w: account %q has incomplete SMTP configuration", tools.ErrValidation, acct.Account)
	}
	key := SMTPCredentialKey(acct.Account)
	secret, err := openAccountSecret(ctx, st, sealer, user, key)
	if err != nil {
		return SMTPConfig{}, err
	}
	tlsMode := acct.SMTPTLS
	if tlsMode == "" {
		tlsMode = store.SMTPTLSImplicit
	}
	return SMTPConfig{
		Host:       acct.SMTPHost,
		Port:       acct.SMTPPort,
		TLSMode:    tlsMode,
		Username:   acct.SMTPUsername,
		Secret:     secret,
		AuthMethod: AuthPlain,
	}, nil
}

func openAccountSecret(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID, key string) (string, error) {
	cred, err := st.GetCredential(ctx, user, key)
	if errors.Is(err, store.ErrCredentialNotFound) {
		return "", fmt.Errorf("%w: missing credential %s", tools.ErrValidation, key)
	}
	if err != nil {
		return "", err
	}
	plain, err := sealer.Open(user, key, cred.Ciphertext, cred.Nonce)
	if err != nil {
		return "", fmt.Errorf("%w: credential %s cannot be decrypted", tools.ErrValidation, key)
	}
	if len(plain) == 0 {
		return "", fmt.Errorf("%w: credential %s is empty", tools.ErrValidation, key)
	}
	return string(plain), nil
}

func hasDecryptableCredential(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID, key string) bool {
	if sealer == nil {
		return false
	}
	cred, err := st.GetCredential(ctx, user, key)
	if err != nil {
		return false
	}
	plain, err := sealer.Open(user, key, cred.Ciphertext, cred.Nonce)
	return err == nil && len(plain) > 0
}

func userHasAnyMailCredential(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID) bool {
	if sealer == nil {
		return false
	}
	accounts, err := st.ListMailAccounts(ctx, user)
	if err != nil {
		return false
	}
	for _, acct := range accounts {
		if hasDecryptableCredential(ctx, st, sealer, user, IMAPCredentialKey(acct.Account)) ||
			hasDecryptableCredential(ctx, st, sealer, user, SMTPCredentialKey(acct.Account)) {
			return true
		}
	}
	return false
}

func userHasIMAPCredential(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID) bool {
	if sealer == nil {
		return false
	}
	accounts, err := st.ListMailAccounts(ctx, user)
	if err != nil {
		return false
	}
	for _, acct := range accounts {
		if acct.IMAPHost != "" && acct.IMAPUsername != "" &&
			hasDecryptableCredential(ctx, st, sealer, user, IMAPCredentialKey(acct.Account)) {
			return true
		}
	}
	return false
}

func userHasPersonalSMTPCredential(ctx context.Context, st Store, sealer *credentials.Sealer, user identity.UserID) bool {
	if sealer == nil {
		return false
	}
	accounts, err := st.ListMailAccounts(ctx, user)
	if err != nil {
		return false
	}
	for _, acct := range accounts {
		if acct.Role == store.MailRolePersonal && acct.SMTPHost != "" && acct.SMTPUsername != "" &&
			hasDecryptableCredential(ctx, st, sealer, user, SMTPCredentialKey(acct.Account)) {
			return true
		}
	}
	return false
}
