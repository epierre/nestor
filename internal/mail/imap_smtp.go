package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
	"github.com/epierre/nestor/internal/store"
)

const (
	defaultProviderTimeout   = 20 * time.Second
	defaultMaxBodyFetchBytes = 2 << 20 // 2 MiB cap for fetched text/plain or text/html part
)

// IMAPSMTPProvider implements Provider over standard TLS-verified IMAP and SMTP.
type IMAPSMTPProvider struct {
	Timeout           time.Duration
	MaxBodyFetchBytes int64
}

// NewIMAPSMTPProvider returns an IMAPSMTPProvider with bounded timeouts and body fetch caps.
func NewIMAPSMTPProvider() *IMAPSMTPProvider {
	return &IMAPSMTPProvider{
		Timeout:           defaultProviderTimeout,
		MaxBodyFetchBytes: defaultMaxBodyFetchBytes,
	}
}

func (p *IMAPSMTPProvider) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return defaultProviderTimeout
}

func (p *IMAPSMTPProvider) maxBodyBytes() int64 {
	if p.MaxBodyFetchBytes > 0 {
		return p.MaxBodyFetchBytes
	}
	return defaultMaxBodyFetchBytes
}

func (p *IMAPSMTPProvider) operationContext(ctx context.Context) (context.Context, context.CancelFunc, time.Time) {
	t := p.timeout()
	if dl, ok := ctx.Deadline(); ok {
		return ctx, func() {}, dl
	}
	c, cancel := context.WithTimeout(ctx, t)
	dl, _ := c.Deadline()
	return c, cancel, dl
}

func tlsConfigFor(host string, override *tls.Config) *tls.Config {
	if override != nil {
		cp := override.Clone()
		if cp.MinVersion == 0 {
			cp.MinVersion = tls.VersionTLS12
		}
		return cp
	}
	return &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}
}

func saslClientFor(method AuthMethod, username, secret string) (sasl.Client, error) {
	switch method {
	case "", AuthPlain:
		return sasl.NewPlainClient("", username, secret), nil
	case AuthXOAUTH2:
		return nil, errors.New("xoauth2 authentication is not implemented yet")
	default:
		return nil, fmt.Errorf("unsupported auth method %q", method)
	}
}

func (p *IMAPSMTPProvider) dialIMAP(ctx context.Context, cfg IMAPConfig) (*imapclient.Client, context.CancelFunc, error) {
	opCtx, cancel, deadline := p.operationContext(ctx)
	tlsCfg := tlsConfigFor(cfg.Host, cfg.TLSConfig)
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: p.timeout()},
		Config:    tlsCfg,
	}
	conn, err := dialer.DialContext(opCtx, "tcp", fmtPortAddr(cfg.Host, cfg.Port))
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("dial imap %s:%d: %w", cfg.Host, cfg.Port, err)
	}
	_ = conn.SetDeadline(deadline)

	client := imapclient.New(conn, nil)
	if err := client.WaitGreeting(); err != nil {
		_ = client.Close()
		cancel()
		return nil, nil, fmt.Errorf("imap greeting: %w", err)
	}

	switch cfg.AuthMethod {
	case "", AuthPlain:
		if err := client.Login(cfg.Username, cfg.Secret).Wait(); err != nil {
			_ = client.Close()
			cancel()
			return nil, nil, errors.New("imap authentication failed")
		}
	default:
		sc, err := saslClientFor(cfg.AuthMethod, cfg.Username, cfg.Secret)
		if err != nil {
			_ = client.Close()
			cancel()
			return nil, nil, err
		}
		if err := client.Authenticate(sc); err != nil {
			_ = client.Close()
			cancel()
			return nil, nil, errors.New("imap authentication failed")
		}
	}
	return client, cancel, nil
}

func closeIMAP(c *imapclient.Client, cancel context.CancelFunc) {
	if c != nil {
		_ = c.Logout().Wait()
		_ = c.Close()
	}
	if cancel != nil {
		cancel()
	}
}

// ListMessages implements Provider using EXAMINE (read-only) so \Seen flags never change.
func (p *IMAPSMTPProvider) ListMessages(ctx context.Context, cfg IMAPConfig, req ListRequest) ([]MessageSummary, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer closeIMAP(client, cancel)

	folder := req.Folder
	if folder == "" {
		folder = defaultFolder
	}
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, fmt.Errorf("examine %s: %w", folder, err)
	}

	var criteria imap.SearchCriteria
	if req.UnreadOnly {
		criteria.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	searchData, err := client.UIDSearch(&criteria, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("uid search %s: %w", folder, err)
	}
	uids := searchData.AllUIDs()
	if len(uids) == 0 {
		return nil, nil
	}

	// Sort ascending then pick newest `limit` UIDs, returning newest first.
	slices.Sort(uids)
	limit := req.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if len(uids) > limit {
		uids = uids[len(uids)-limit:]
	}
	var set imap.UIDSet
	set.AddNum(uids...)

	msgs, err := client.Fetch(set, &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch message summaries: %w", err)
	}

	out := make([]MessageSummary, 0, len(msgs))
	for _, m := range msgs {
		var fromStr, subject string
		date := m.InternalDate
		if m.Envelope != nil {
			if !m.Envelope.Date.IsZero() {
				date = m.Envelope.Date
			}
			subject = SanitizeText(m.Envelope.Subject)
			fromStr = formatEnvelopeAddresses(m.Envelope.From)
		}
		var atts []AttachmentMeta
		if m.BodyStructure != nil {
			atts, _ = inspectBodyStructure(m.BodyStructure)
		}
		out = append(out, MessageSummary{
			UID:            uint32(m.UID),
			Date:           date,
			From:           fromStr,
			Subject:        subject,
			Unread:         !hasIMAPFlag(m.Flags, imap.FlagSeen),
			HasAttachments: len(atts) > 0,
			Keywords:       flagsToKeywords(m.Flags),
		})
	}
	slices.SortFunc(out, func(a, b MessageSummary) int {
		if a.UID > b.UID {
			return -1
		}
		if a.UID < b.UID {
			return 1
		}
		return 0
	})
	return out, nil
}

// ReadMessage implements Provider using EXAMINE + BODY.PEEK without downloading attachments.
func (p *IMAPSMTPProvider) ReadMessage(ctx context.Context, cfg IMAPConfig, req ReadRequest) (MessageDetail, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return MessageDetail{}, err
	}
	defer closeIMAP(client, cancel)

	folder := req.Folder
	if folder == "" {
		folder = defaultFolder
	}
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return MessageDetail{}, fmt.Errorf("examine %s: %w", folder, err)
	}

	var set imap.UIDSet
	set.AddNum(imap.UID(req.UID))

	headerSection := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"MESSAGE-ID", "IN-REPLY-TO", "REFERENCES"},
		Peek:         true,
	}
	msgs, err := client.Fetch(set, &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{headerSection},
	}).Collect()
	if err != nil {
		return MessageDetail{}, fmt.Errorf("fetch message %d: %w", req.UID, err)
	}
	if len(msgs) == 0 {
		return MessageDetail{}, ErrMessageNotFound
	}
	m := msgs[0]

	detail := MessageDetail{
		UID:      uint32(m.UID),
		Date:     m.InternalDate,
		Unread:   !hasIMAPFlag(m.Flags, imap.FlagSeen),
		Keywords: flagsToKeywords(m.Flags),
	}
	if m.Envelope != nil {
		if !m.Envelope.Date.IsZero() {
			detail.Date = m.Envelope.Date
		}
		detail.Subject = SanitizeText(m.Envelope.Subject)
		detail.From = formatEnvelopeAddresses(m.Envelope.From)
		detail.To = envelopeAddressStrings(m.Envelope.To)
		detail.Cc = envelopeAddressStrings(m.Envelope.Cc)
		if m.Envelope.MessageID != "" {
			detail.MessageID = wrapMsgID(m.Envelope.MessageID)
		}
		if len(m.Envelope.InReplyTo) > 0 {
			detail.InReplyTo = wrapMsgID(m.Envelope.InReplyTo[0])
		}
	}

	if hdrBytes := m.FindBodySection(headerSection); len(hdrBytes) > 0 {
		parseThreadingHeaders(hdrBytes, &detail)
	}

	var chosen *bodyPartCandidate
	if m.BodyStructure != nil {
		detail.Attachments, chosen = inspectBodyStructure(m.BodyStructure)
	}
	if chosen != nil {
		bodySection := &imap.FetchItemBodySection{
			Part:    chosen.path,
			Partial: &imap.SectionPartial{Offset: 0, Size: p.maxBodyBytes()},
			Peek:    true,
		}
		bodyMsgs, err := client.Fetch(set, &imap.FetchOptions{
			BodySection: []*imap.FetchItemBodySection{bodySection},
		}).Collect()
		if err != nil {
			return MessageDetail{}, fmt.Errorf("fetch body part: %w", err)
		}
		if len(bodyMsgs) > 0 {
			rawPart := bodyMsgs[0].FindBodySection(bodySection)
			decoded, err := decodeMIMEPart(rawPart, chosen.encoding, chosen.charset)
			if err != nil {
				decoded = string(rawPart)
			}
			if chosen.isHTML {
				detail.Body = HTMLToText(decoded)
			} else {
				detail.Body = SanitizeText(decoded)
			}
		}
	}
	return detail, nil
}

// UpdateLabels implements Provider by checking PERMANENTFLAGS for \* and issuing UID STORE.
func (p *IMAPSMTPProvider) UpdateLabels(ctx context.Context, cfg IMAPConfig, req UpdateLabelsRequest) ([]string, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer closeIMAP(client, cancel)

	folder := req.Folder
	if folder == "" {
		folder = defaultFolder
	}
	sel, err := client.Select(folder, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", folder, err)
	}
	if !hasIMAPFlag(sel.PermanentFlags, imap.FlagWildcard) {
		return nil, ErrCustomKeywordsUnsupported
	}

	var set imap.UIDSet
	set.AddNum(imap.UID(req.UID))

	if len(req.Add) > 0 {
		flags := make([]imap.Flag, len(req.Add))
		for i, l := range req.Add {
			flags[i] = imap.Flag(l)
		}
		if err := client.Store(set, &imap.StoreFlags{
			Op:     imap.StoreFlagsAdd,
			Silent: true,
			Flags:  flags,
		}, nil).Close(); err != nil {
			return nil, fmt.Errorf("add labels: %w", err)
		}
	}
	if len(req.Remove) > 0 {
		flags := make([]imap.Flag, len(req.Remove))
		for i, l := range req.Remove {
			flags[i] = imap.Flag(l)
		}
		if err := client.Store(set, &imap.StoreFlags{
			Op:     imap.StoreFlagsDel,
			Silent: true,
			Flags:  flags,
		}, nil).Close(); err != nil {
			return nil, fmt.Errorf("remove labels: %w", err)
		}
	}

	msgs, err := client.Fetch(set, &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch updated labels: %w", err)
	}
	if len(msgs) == 0 {
		return nil, ErrMessageNotFound
	}
	return flagsToKeywords(msgs[0].Flags), nil
}

// AppendDraft implements Provider by discovering \Drafts (RFC 6154) or "Drafts" and APPENDing.
func (p *IMAPSMTPProvider) AppendDraft(ctx context.Context, cfg IMAPConfig, req AppendDraftRequest) (AppendDraftResult, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return AppendDraftResult{}, err
	}
	defer closeIMAP(client, cancel)

	folder, err := findDraftsMailbox(client)
	if err != nil {
		return AppendDraftResult{}, err
	}

	app := client.Append(folder, int64(len(req.Raw)), &imap.AppendOptions{
		Flags: []imap.Flag{imap.FlagDraft, imap.FlagSeen},
	})
	if _, err := app.Write(req.Raw); err != nil {
		_ = app.Close()
		return AppendDraftResult{}, fmt.Errorf("write draft payload: %w", err)
	}
	if err := app.Close(); err != nil {
		return AppendDraftResult{}, fmt.Errorf("close draft append: %w", err)
	}
	data, err := app.Wait()
	if err != nil {
		return AppendDraftResult{}, fmt.Errorf("append draft to %s: %w", folder, err)
	}
	var uid uint32
	if data != nil {
		uid = uint32(data.UID)
	}
	return AppendDraftResult{Folder: folder, UID: uid}, nil
}

// TestIMAP implements Provider by verifying login, Drafts discovery, and custom keyword support.
func (p *IMAPSMTPProvider) TestIMAP(ctx context.Context, cfg IMAPConfig) (IMAPTestResult, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return IMAPTestResult{}, err
	}
	defer closeIMAP(client, cancel)

	drafts, _ := findDraftsMailbox(client)
	sel, err := client.Select(defaultFolder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return IMAPTestResult{}, fmt.Errorf("examine %s: %w", defaultFolder, err)
	}
	return IMAPTestResult{
		DraftsFolder:   drafts,
		CustomKeywords: hasIMAPFlag(sel.PermanentFlags, imap.FlagWildcard),
	}, nil
}

func (p *IMAPSMTPProvider) dialSMTP(ctx context.Context, cfg SMTPConfig) (*smtp.Client, context.CancelFunc, error) {
	opCtx, cancel, deadline := p.operationContext(ctx)
	addr := fmtPortAddr(cfg.Host, cfg.Port)
	tlsCfg := tlsConfigFor(cfg.Host, cfg.TLSConfig)
	netDialer := &net.Dialer{Timeout: p.timeout()}

	var (
		client *smtp.Client
		err    error
	)
	switch cfg.TLSMode {
	case "", store.SMTPTLSImplicit:
		tlsDialer := &tls.Dialer{NetDialer: netDialer, Config: tlsCfg}
		conn, dialErr := tlsDialer.DialContext(opCtx, "tcp", addr)
		if dialErr != nil {
			cancel()
			return nil, nil, fmt.Errorf("dial smtp %s: %w", addr, dialErr)
		}
		_ = conn.SetDeadline(deadline)
		client = smtp.NewClient(conn)
	case store.SMTPTLSStartTLS:
		conn, dialErr := netDialer.DialContext(opCtx, "tcp", addr)
		if dialErr != nil {
			cancel()
			return nil, nil, fmt.Errorf("dial smtp %s: %w", addr, dialErr)
		}
		_ = conn.SetDeadline(deadline)
		client, err = smtp.NewClientStartTLS(conn, tlsCfg)
		if err != nil {
			_ = conn.Close()
			cancel()
			return nil, nil, fmt.Errorf("smtp starttls %s: %w", addr, err)
		}
	default:
		cancel()
		return nil, nil, fmt.Errorf("unsupported smtp tls mode %q", cfg.TLSMode)
	}

	client.CommandTimeout = p.timeout()
	client.SubmissionTimeout = p.timeout()

	sc, err := saslClientFor(cfg.AuthMethod, cfg.Username, cfg.Secret)
	if err != nil {
		_ = client.Close()
		cancel()
		return nil, nil, err
	}
	if err := client.Auth(sc); err != nil {
		_ = client.Close()
		cancel()
		return nil, nil, errors.New("smtp authentication failed")
	}
	return client, cancel, nil
}

func closeSMTP(c *smtp.Client, cancel context.CancelFunc) {
	if c != nil {
		_ = c.Quit()
		_ = c.Close()
	}
	if cancel != nil {
		cancel()
	}
}

// SendMessage implements Provider via authenticated TLS/STARTTLS SMTP submission.
func (p *IMAPSMTPProvider) SendMessage(ctx context.Context, cfg SMTPConfig, req SendRequest) (SendResult, error) {
	client, cancel, err := p.dialSMTP(ctx, cfg)
	if err != nil {
		return SendResult{}, err
	}
	defer closeSMTP(client, cancel)

	if err := client.SendMail(req.From, req.Recipients, bytes.NewReader(req.Raw)); err != nil {
		return SendResult{}, fmt.Errorf("smtp send: %w", err)
	}
	return SendResult{MessageID: req.MessageID}, nil
}

// TestSMTP implements Provider by verifying TLS/STARTTLS, authentication, and NOOP without sending.
func (p *IMAPSMTPProvider) TestSMTP(ctx context.Context, cfg SMTPConfig) error {
	client, cancel, err := p.dialSMTP(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeSMTP(client, cancel)

	if err := client.Noop(); err != nil {
		return fmt.Errorf("smtp noop: %w", err)
	}
	return nil
}

func findDraftsMailbox(client *imapclient.Client) (string, error) {
	caps, err := client.Capability().Wait()
	if err != nil {
		caps = client.Caps()
	}
	listOpts := &imap.ListOptions{}
	if caps.Has(imap.CapSpecialUse) || caps.Has(imap.CapIMAP4rev2) {
		listOpts.ReturnSpecialUse = true
	}
	boxes, err := client.List("", "*", listOpts).Collect()
	if err != nil && listOpts.ReturnSpecialUse {
		boxes, err = client.List("", "*", &imap.ListOptions{}).Collect()
	}
	if err != nil {
		return "", fmt.Errorf("list mailboxes: %w", err)
	}
	var fallback string
	for _, box := range boxes {
		if slices.Contains(box.Attrs, imap.MailboxAttrNonExistent) || slices.Contains(box.Attrs, imap.MailboxAttrNoSelect) {
			continue
		}
		if slices.Contains(box.Attrs, imap.MailboxAttrDrafts) {
			return box.Mailbox, nil
		}
		if fallback == "" && strings.EqualFold(box.Mailbox, "Drafts") {
			fallback = box.Mailbox
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", ErrDraftsFolderNotFound
}

func hasIMAPFlag(flags []imap.Flag, target imap.Flag) bool {
	for _, f := range flags {
		if strings.EqualFold(string(f), string(target)) {
			return true
		}
	}
	return false
}

func flagsToKeywords(flags []imap.Flag) []string {
	raw := make([]string, len(flags))
	for i, f := range flags {
		raw[i] = string(f)
	}
	return FilterCustomKeywords(raw)
}

func formatEnvelopeAddresses(addrs []imap.Address) string {
	parts := envelopeAddressStrings(addrs)
	return strings.Join(parts, ", ")
}

func envelopeAddressStrings(addrs []imap.Address) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		email := SanitizeText(a.Addr())
		name := strings.TrimSpace(SanitizeText(a.Name))
		if name != "" && email != "" {
			out = append(out, fmt.Sprintf("%s <%s>", name, email))
		} else if email != "" {
			out = append(out, email)
		} else if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func wrapMsgID(raw string) string {
	s := strings.TrimSpace(SanitizeText(raw))
	if s == "" {
		return ""
	}
	if !strings.HasPrefix(s, "<") {
		s = "<" + s
	}
	if !strings.HasSuffix(s, ">") {
		s = s + ">"
	}
	return s
}

func parseThreadingHeaders(hdrBytes []byte, detail *MessageDetail) {
	e, err := message.Read(bytes.NewReader(append(slices.Clone(hdrBytes), "\r\n"...)))
	if err != nil {
		return
	}
	mh := gomail.Header{Header: e.Header}
	if detail.MessageID == "" {
		if id, err := mh.MessageID(); err == nil && id != "" {
			detail.MessageID = wrapMsgID(id)
		}
	}
	if detail.InReplyTo == "" {
		if ids, err := mh.MsgIDList("In-Reply-To"); err == nil && len(ids) > 0 {
			detail.InReplyTo = wrapMsgID(ids[0])
		}
	}
	if ids, err := mh.MsgIDList("References"); err == nil && len(ids) > 0 {
		refs := make([]string, 0, len(ids))
		for _, id := range ids {
			if w := wrapMsgID(id); w != "" {
				refs = append(refs, w)
			}
		}
		detail.References = refs
	}
}

type bodyPartCandidate struct {
	path     []int
	isHTML   bool
	encoding string
	charset  string
}

func inspectBodyStructure(bs imap.BodyStructure) ([]AttachmentMeta, *bodyPartCandidate) {
	var (
		attachments []AttachmentMeta
		plainPart   *bodyPartCandidate
		htmlPart    *bodyPartCandidate
	)
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		sp, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		mimeType := strings.ToLower(sp.MediaType())
		filename := SanitizeText(sp.Filename())
		disp := sp.Disposition()
		isAttachment := disp != nil && strings.EqualFold(disp.Value, "attachment")
		if isAttachment || (filename != "" && mimeType != "text/plain" && mimeType != "text/html") {
			attachments = append(attachments, AttachmentMeta{
				PartID:    formatPartPath(path),
				Filename:  filename,
				MIMEType:  mimeType,
				SizeBytes: int64(sp.Size),
			})
			return false
		}
		if len(path) == 0 {
			path = []int{1}
		}
		cand := &bodyPartCandidate{
			path:     slices.Clone(path),
			isHTML:   mimeType == "text/html",
			encoding: sp.Encoding,
			charset:  paramCI(sp.Params, "charset"),
		}
		switch mimeType {
		case "text/plain":
			if plainPart == nil {
				plainPart = cand
			}
		case "text/html":
			if htmlPart == nil {
				htmlPart = cand
			}
		}
		return false
	})
	if plainPart != nil {
		return attachments, plainPart
	}
	return attachments, htmlPart
}

func formatPartPath(path []int) string {
	if len(path) == 0 {
		return "1"
	}
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = strconv.Itoa(p)
	}
	return strings.Join(parts, ".")
}

func paramCI(params map[string]string, key string) string {
	for k, v := range params {
		if strings.EqualFold(k, key) {
			return strings.ToLower(strings.TrimSpace(v))
		}
	}
	return ""
}

func decodeMIMEPart(raw []byte, encoding, charset string) (string, error) {
	var r io.Reader = bytes.NewReader(raw)
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	}
	if charset != "" && charset != "utf-8" && charset != "us-ascii" && message.CharsetReader != nil {
		if cr, err := message.CharsetReader(charset, r); err == nil && cr != nil {
			r = cr
		}
	}
	decoded, err := io.ReadAll(io.LimitReader(r, defaultMaxBodyFetchBytes))
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}
