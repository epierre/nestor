package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// SyncFolderInfo describes one selectable non-trash/non-junk IMAP folder.
type SyncFolderInfo struct {
	Name       string
	SpecialUse []string
}

// SyncFolderState describes the read-only EXAMINE snapshot of a folder.
type SyncFolderState struct {
	UIDValidity   uint32
	HighestModSeq uint64
	CondStore     bool
	AllUIDs       []uint32
}

// SyncAttachmentPart holds metadata and optionally downloaded bytes for one attachment part.
type SyncAttachmentPart struct {
	PartID    string
	Filename  string
	MIMEType  string
	SizeBytes int64
	Encoding  string
	Raw       []byte
	TooLarge  bool
}

// SyncMessage holds one parsed message batch item fetched via EXAMINE + BODY.PEEK.
type SyncMessage struct {
	UID         uint32
	UIDValidity uint32
	Date        time.Time
	From        string
	To          []string
	Cc          []string
	Subject     string
	MessageID   string
	InReplyTo   string
	References  []string
	Flags       []string
	ModSeq      uint64
	Body        string
	Attachments []SyncAttachmentPart
}

// SyncFlagUpdate reports updated flags for one UID from a CONDSTORE or flag refresh fetch.
type SyncFlagUpdate struct {
	UID    uint32
	Flags  []string
	ModSeq uint64
}

// SyncProvider abstracts read-only incremental IMAP operations needed by mail-indexer.
type SyncProvider interface {
	ListSyncFolders(ctx context.Context, cfg IMAPConfig) ([]SyncFolderInfo, error)
	ExamineFolder(ctx context.Context, cfg IMAPConfig, folder string) (SyncFolderState, error)
	FetchMessageBatch(
		ctx context.Context,
		cfg IMAPConfig,
		folder string,
		uids []uint32,
		condstore bool,
		maxAttBytes int64,
		shouldFetchAtt func(mimeType, filename string, sizeBytes int64) bool,
	) ([]SyncMessage, error)
	FetchAttachmentPart(ctx context.Context, cfg IMAPConfig, folder string, uid uint32, partID string, maxBytes int64) (raw []byte, tooLarge bool, err error)
	FetchFlagsSince(ctx context.Context, cfg IMAPConfig, folder string, maxUID uint32, sinceModSeq uint64, condstore bool) (updates []SyncFlagUpdate, highestModSeq uint64, err error)
}

var _ SyncProvider = (*IMAPSMTPProvider)(nil)

func isSkippedSyncMailbox(box *imap.ListData) bool {
	if slices.Contains(box.Attrs, imap.MailboxAttrNonExistent) ||
		slices.Contains(box.Attrs, imap.MailboxAttrNoSelect) ||
		slices.Contains(box.Attrs, imap.MailboxAttrTrash) ||
		slices.Contains(box.Attrs, imap.MailboxAttrJunk) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(box.Mailbox))
	switch lower {
	case "trash", "deleted", "deleted items", "deleted messages", "[gmail]/trash",
		"junk", "spam", "junk e-mail", "[gmail]/spam":
		return true
	}
	return false
}

// ListSyncFolders implements SyncProvider using LIST "" "*" RETURN (SPECIAL-USE) and skips
// non-selectable, Trash, and Junk folders.
func (p *IMAPSMTPProvider) ListSyncFolders(ctx context.Context, cfg IMAPConfig) ([]SyncFolderInfo, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer closeIMAP(client, cancel)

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
		return nil, fmt.Errorf("list sync folders: %w", err)
	}

	var out []SyncFolderInfo
	for _, box := range boxes {
		if isSkippedSyncMailbox(box) {
			continue
		}
		var special []string
		for _, attr := range box.Attrs {
			special = append(special, string(attr))
		}
		out = append(out, SyncFolderInfo{
			Name:       SanitizeText(box.Mailbox),
			SpecialUse: special,
		})
	}
	slices.SortFunc(out, func(a, b SyncFolderInfo) int {
		if a.Name == defaultFolder && b.Name != defaultFolder {
			return -1
		}
		if b.Name == defaultFolder && a.Name != defaultFolder {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// ExamineFolder implements SyncProvider using read-only EXAMINE (never modifying \Seen) and
// UID SEARCH ALL sorted ascending.
func (p *IMAPSMTPProvider) ExamineFolder(ctx context.Context, cfg IMAPConfig, folder string) (SyncFolderState, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return SyncFolderState{}, err
	}
	defer closeIMAP(client, cancel)

	caps, err := client.Capability().Wait()
	if err != nil {
		caps = client.Caps()
	}
	hasCondStore := caps.Has(imap.CapCondStore)
	sel, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true, CondStore: hasCondStore}).Wait()
	if err != nil {
		return SyncFolderState{}, fmt.Errorf("examine %s: %w", folder, err)
	}

	searchData, err := client.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	if err != nil {
		return SyncFolderState{}, fmt.Errorf("uid search %s: %w", folder, err)
	}
	rawUIDs := searchData.AllUIDs()
	uids := make([]uint32, len(rawUIDs))
	for i, u := range rawUIDs {
		uids[i] = uint32(u)
	}
	slices.Sort(uids)

	return SyncFolderState{
		UIDValidity:   sel.UIDValidity,
		HighestModSeq: sel.HighestModSeq,
		CondStore:     hasCondStore && sel.HighestModSeq > 0,
		AllUIDs:       uids,
	}, nil
}

// FetchMessageBatch implements SyncProvider using EXAMINE + BODY.PEEK without altering \Seen.
func (p *IMAPSMTPProvider) FetchMessageBatch(
	ctx context.Context,
	cfg IMAPConfig,
	folder string,
	uids []uint32,
	condstore bool,
	maxAttBytes int64,
	shouldFetchAtt func(mimeType, filename string, sizeBytes int64) bool,
) ([]SyncMessage, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	var (
		client *imapclient.Client
		cancel context.CancelFunc
		err    error
	)
	if shouldFetchAtt != nil {
		client, cancel, err = p.dialIMAPTransfer(ctx, cfg)
	} else {
		client, cancel, err = p.dialIMAP(ctx, cfg)
	}
	if err != nil {
		return nil, err
	}
	defer closeIMAP(client, cancel)

	sel, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true, CondStore: condstore}).Wait()
	if err != nil {
		return nil, fmt.Errorf("examine %s: %w", folder, err)
	}

	var set imap.UIDSet
	for _, u := range uids {
		set.AddNum(imap.UID(u))
	}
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
		ModSeq:        condstore,
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch message batch: %w", err)
	}

	out := make([]SyncMessage, 0, len(msgs))
	for _, m := range msgs {
		var detailPlaceholder MessageDetail
		detailPlaceholder.UID = uint32(m.UID)
		detailPlaceholder.Date = m.InternalDate
		if m.Envelope != nil {
			if !m.Envelope.Date.IsZero() {
				detailPlaceholder.Date = m.Envelope.Date
			}
			detailPlaceholder.Subject = SanitizeText(m.Envelope.Subject)
			detailPlaceholder.From = formatEnvelopeAddresses(m.Envelope.From)
			detailPlaceholder.To = envelopeAddressStrings(m.Envelope.To)
			detailPlaceholder.Cc = envelopeAddressStrings(m.Envelope.Cc)
			if m.Envelope.MessageID != "" {
				detailPlaceholder.MessageID = wrapMsgID(m.Envelope.MessageID)
			}
			if len(m.Envelope.InReplyTo) > 0 {
				detailPlaceholder.InReplyTo = wrapMsgID(m.Envelope.InReplyTo[0])
			}
		}
		if hdrBytes := m.FindBodySection(headerSection); len(hdrBytes) > 0 {
			parseThreadingHeaders(hdrBytes, &detailPlaceholder)
		}

		var attMeta []attachmentCandidate
		var chosen *bodyPartCandidate
		if m.BodyStructure != nil {
			attMeta, chosen = walkBodyStructure(m.BodyStructure)
		}

		var msgSet imap.UIDSet
		msgSet.AddNum(m.UID)

		var bodyText string
		if chosen != nil {
			bodySection := &imap.FetchItemBodySection{
				Part:    chosen.path,
				Partial: &imap.SectionPartial{Offset: 0, Size: p.maxBodyBytes()},
				Peek:    true,
			}
			bodyMsgs, err := client.Fetch(msgSet, &imap.FetchOptions{
				BodySection: []*imap.FetchItemBodySection{bodySection},
			}).Collect()
			if err != nil {
				return nil, fmt.Errorf("fetch body uid %d: %w", m.UID, err)
			}
			if len(bodyMsgs) > 0 {
				rawPart := bodyMsgs[0].FindBodySection(bodySection)
				decoded, err := decodeMIMEPart(rawPart, chosen.encoding, chosen.charset)
				if err != nil {
					decoded = string(rawPart)
				}
				if chosen.isHTML {
					bodyText = HTMLToText(decoded)
				} else {
					bodyText = SanitizeText(decoded)
				}
			}
		}

		atts := make([]SyncAttachmentPart, 0, len(attMeta))
		for _, am := range attMeta {
			part := SyncAttachmentPart{
				PartID:    am.meta.PartID,
				Filename:  am.meta.Filename,
				MIMEType:  am.meta.MIMEType,
				SizeBytes: am.meta.SizeBytes,
				Encoding:  am.encoding,
			}
			if shouldFetchAtt != nil && shouldFetchAtt(am.meta.MIMEType, am.meta.Filename, am.meta.SizeBytes) {
				raw, tooLarge, err := fetchPartOnClient(client, msgSet, am.path, am.encoding, maxAttBytes)
				if err != nil {
					return nil, fmt.Errorf("fetch attachment %s uid %d: %w", am.meta.PartID, m.UID, err)
				}
				part.Raw = raw
				part.TooLarge = tooLarge
			}
			atts = append(atts, part)
		}

		out = append(out, SyncMessage{
			UID:         uint32(m.UID),
			UIDValidity: sel.UIDValidity,
			Date:        detailPlaceholder.Date,
			From:        detailPlaceholder.From,
			To:          detailPlaceholder.To,
			Cc:          detailPlaceholder.Cc,
			Subject:     detailPlaceholder.Subject,
			MessageID:   detailPlaceholder.MessageID,
			InReplyTo:   detailPlaceholder.InReplyTo,
			References:  detailPlaceholder.References,
			Flags:       normalizeSyncFlags(m.Flags),
			ModSeq:      m.ModSeq,
			Body:        bodyText,
			Attachments: atts,
		})
	}
	slices.SortFunc(out, func(a, b SyncMessage) int {
		if a.UID < b.UID {
			return -1
		}
		if a.UID > b.UID {
			return 1
		}
		return 0
	})
	return out, nil
}

// FetchAttachmentPart implements SyncProvider by fetching and decoding a single attachment MIME
// part via EXAMINE + BODY.PEEK[<part>].
func (p *IMAPSMTPProvider) FetchAttachmentPart(
	ctx context.Context,
	cfg IMAPConfig,
	folder string,
	uid uint32,
	partID string,
	maxBytes int64,
) ([]byte, bool, error) {
	if _, err := parsePartPath(partID); err != nil {
		return nil, false, err
	}
	client, cancel, err := p.dialIMAPTransfer(ctx, cfg)
	if err != nil {
		return nil, false, err
	}
	defer closeIMAP(client, cancel)

	if folder == "" {
		folder = defaultFolder
	}
	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, false, fmt.Errorf("examine %s: %w", folder, err)
	}
	var set imap.UIDSet
	set.AddNum(imap.UID(uid))

	msgs, err := client.Fetch(set, &imap.FetchOptions{
		UID:           true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}).Collect()
	if err != nil {
		return nil, false, fmt.Errorf("fetch attachment structure: %w", err)
	}
	if len(msgs) == 0 {
		return nil, false, ErrMessageNotFound
	}
	atts, _ := walkBodyStructure(msgs[0].BodyStructure)
	var (
		matched  attachmentCandidate
		foundAtt bool
	)
	for _, a := range atts {
		if a.meta.PartID == partID {
			matched = a
			foundAtt = true
			break
		}
	}
	if !foundAtt {
		return nil, false, fmt.Errorf("%w: part %q on uid %d", ErrAttachmentNotFound, partID, uid)
	}
	return fetchPartOnClient(client, set, matched.path, matched.encoding, maxBytes)
}

// FetchAttachment implements Provider by fetching one verified attachment part via EXAMINE +
// BODY.PEEK[<part>].
func (p *IMAPSMTPProvider) FetchAttachment(ctx context.Context, cfg IMAPConfig, req FetchAttachmentRequest) (FetchedAttachment, error) {
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = maxAttachmentFetchBytes
	}
	out, err := p.FetchAttachments(ctx, cfg, FetchAttachmentsRequest{
		Folder: req.Folder,
		Items: []FetchAttachmentsItem{{
			ExpectedUIDValidity: req.ExpectedUIDValidity,
			UID:                 req.UID,
			PartID:              req.PartID,
		}},
		MaxTotalBytes: maxBytes,
	})
	if errors.Is(err, ErrAttachmentTooLarge) && len(out) == 1 {
		return out[0], nil
	}
	if err != nil {
		return FetchedAttachment{}, err
	}
	return out[0], nil
}

// FetchAttachments implements Provider by batching reads across one EXAMINE session on req.Folder.
func (p *IMAPSMTPProvider) FetchAttachments(ctx context.Context, cfg IMAPConfig, req FetchAttachmentsRequest) ([]FetchedAttachment, error) {
	if len(req.Items) == 0 {
		return nil, nil
	}
	var uidSet imap.UIDSet
	seenUID := make(map[uint32]bool, len(req.Items))
	for _, item := range req.Items {
		if item.UID == 0 {
			return nil, fmt.Errorf("%w: uid must be >= 1", ErrMessageNotFound)
		}
		if _, err := parsePartPath(item.PartID); err != nil {
			return nil, err
		}
		if !seenUID[item.UID] {
			seenUID[item.UID] = true
			uidSet.AddNum(imap.UID(item.UID))
		}
	}

	folder := req.Folder
	if folder == "" {
		folder = defaultFolder
	}
	client, cancel, err := p.dialIMAPTransfer(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer closeIMAP(client, cancel)

	sel, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, fmt.Errorf("examine %s: %w", folder, err)
	}
	for _, item := range req.Items {
		if item.ExpectedUIDValidity != 0 && item.ExpectedUIDValidity != sel.UIDValidity {
			return nil, fmt.Errorf("%w: folder %s uidvalidity is %d, expected %d", ErrUIDValidityMismatch, folder, sel.UIDValidity, item.ExpectedUIDValidity)
		}
	}

	hdrSec := &imap.FetchItemBodySection{
		Specifier:    imap.PartSpecifierHeader,
		HeaderFields: []string{"MESSAGE-ID"},
		Peek:         true,
	}
	msgs, err := client.Fetch(uidSet, &imap.FetchOptions{
		UID:           true,
		Envelope:      true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{hdrSec},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch attachment metadata: %w", err)
	}

	type fetchedMsgMeta struct {
		msgID      string
		attsByPart map[string]attachmentCandidate
	}
	metaByUID := make(map[uint32]fetchedMsgMeta, len(msgs))
	for _, m := range msgs {
		var det MessageDetail
		if m.Envelope != nil && m.Envelope.MessageID != "" {
			det.MessageID = wrapMsgID(m.Envelope.MessageID)
		}
		if hdrBytes := m.FindBodySection(hdrSec); len(hdrBytes) > 0 {
			parseThreadingHeaders(hdrBytes, &det)
		}
		atts, _ := walkBodyStructure(m.BodyStructure)
		byPart := make(map[string]attachmentCandidate, len(atts))
		for _, a := range atts {
			byPart[a.meta.PartID] = a
		}
		metaByUID[uint32(m.UID)] = fetchedMsgMeta{
			msgID:      det.MessageID,
			attsByPart: byPart,
		}
	}

	resolved := make([]attachmentCandidate, len(req.Items))
	msgIDs := make([]string, len(req.Items))
	for i, item := range req.Items {
		mm, ok := metaByUID[item.UID]
		if !ok {
			return nil, fmt.Errorf("%w: uid %d in %s", ErrMessageNotFound, item.UID, folder)
		}
		cand, ok := mm.attsByPart[item.PartID]
		if !ok {
			return nil, fmt.Errorf("%w: part %q on uid %d", ErrAttachmentNotFound, item.PartID, item.UID)
		}
		resolved[i] = cand
		msgIDs[i] = mm.msgID
	}

	maxTotal := req.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = maxAttachmentFetchBytes
	}

	out := make([]FetchedAttachment, 0, len(req.Items))
	var totalDecoded int64
	for i, item := range req.Items {
		cand := resolved[i]
		remaining := maxTotal - totalDecoded
		if remaining < 0 {
			remaining = 0
		}
		var singleSet imap.UIDSet
		singleSet.AddNum(imap.UID(item.UID))
		raw, tooLarge, err := fetchPartOnClient(client, singleSet, cand.path, cand.encoding, remaining)
		if err != nil {
			return out, fmt.Errorf("fetch attachment %s uid %d: %w", item.PartID, item.UID, err)
		}
		att := FetchedAttachment{
			Folder:      folder,
			UIDValidity: sel.UIDValidity,
			UID:         item.UID,
			MessageID:   msgIDs[i],
			PartID:      cand.meta.PartID,
			Filename:    cand.meta.Filename,
			MIMEType:    cand.meta.MIMEType,
			SizeBytes:   cand.meta.SizeBytes,
			Encoding:    cand.encoding,
			TooLarge:    tooLarge,
		}
		if tooLarge {
			out = append(out, att)
			return out, ErrAttachmentTooLarge
		}
		att.Raw = raw
		totalDecoded += int64(len(raw))
		out = append(out, att)
	}
	return out, nil
}

// FetchFlagsSince implements SyncProvider using CONDSTORE CHANGEDSINCE when supported, or a full
// (UID FLAGS) sweep across 1:maxUID otherwise.
func (p *IMAPSMTPProvider) FetchFlagsSince(
	ctx context.Context,
	cfg IMAPConfig,
	folder string,
	maxUID uint32,
	sinceModSeq uint64,
	condstore bool,
) ([]SyncFlagUpdate, uint64, error) {
	if maxUID == 0 {
		return nil, 0, nil
	}
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return nil, 0, err
	}
	defer closeIMAP(client, cancel)

	sel, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true, CondStore: condstore}).Wait()
	if err != nil {
		return nil, 0, fmt.Errorf("examine %s: %w", folder, err)
	}

	var set imap.UIDSet
	set.AddRange(1, imap.UID(maxUID))
	opts := &imap.FetchOptions{
		UID:    true,
		Flags:  true,
		ModSeq: condstore,
	}
	if condstore && sinceModSeq > 0 {
		opts.ChangedSince = sinceModSeq
	}
	msgs, err := client.Fetch(set, opts).Collect()
	if err != nil {
		return nil, 0, fmt.Errorf("fetch flags: %w", err)
	}

	updates := make([]SyncFlagUpdate, 0, len(msgs))
	highest := sel.HighestModSeq
	for _, m := range msgs {
		if m.ModSeq > highest {
			highest = m.ModSeq
		}
		updates = append(updates, SyncFlagUpdate{
			UID:    uint32(m.UID),
			Flags:  normalizeSyncFlags(m.Flags),
			ModSeq: m.ModSeq,
		})
	}
	return updates, highest, nil
}

func wireCapForEncoding(encoding string, maxBytes int64) int64 {
	if maxBytes < 0 {
		maxBytes = 0
	}
	var capBytes int64
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		// Cover 4/3 expansion plus CRLFs every >=48 input bytes (64 or 76 char lines) and slack.
		capBytes = maxBytes*4/3 + (maxBytes/48)*2 + 128*1024
	case "quoted-printable":
		// Cover worst-case 3x (=XX) expansion plus soft line breaks (=\r\n) every >=24 input bytes.
		capBytes = maxBytes*3 + maxBytes/8 + 128*1024
	default:
		capBytes = maxBytes + 64*1024
	}
	if capBytes < maxBytes {
		return maxBytes + 128*1024
	}
	return capBytes
}

func fetchPartOnClient(client *imapclient.Client, set imap.UIDSet, path []int, encoding string, maxBytes int64) ([]byte, bool, error) {
	wireCap := wireCapForEncoding(encoding, maxBytes)
	section := &imap.FetchItemBodySection{
		Part:    path,
		Partial: &imap.SectionPartial{Offset: 0, Size: wireCap},
		Peek:    true,
	}
	msgs, err := client.Fetch(set, &imap.FetchOptions{
		BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, false, err
	}
	if len(msgs) == 0 {
		return nil, false, ErrMessageNotFound
	}
	raw := msgs[0].FindBodySection(section)
	decoded, err := decodeBinaryPart(raw, encoding, maxBytes)
	if err != nil {
		return nil, false, err
	}
	if int64(len(decoded)) > maxBytes {
		return nil, true, nil
	}
	return decoded, false, nil
}

func decodeBinaryPart(raw []byte, encoding string, maxBytes int64) ([]byte, error) {
	var r io.Reader = bytes.NewReader(raw)
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, r)
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	}
	out, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		// Fall back to raw bytes only when no transfer-decoding was requested.
		if strings.TrimSpace(encoding) == "" || strings.EqualFold(encoding, "7bit") || strings.EqualFold(encoding, "8bit") || strings.EqualFold(encoding, "binary") {
			if int64(len(raw)) > maxBytes+1 {
				return raw[:maxBytes+1], nil
			}
			return raw, nil
		}
		return nil, err
	}
	return out, nil
}

func normalizeSyncFlags(flags []imap.Flag) []string {
	if len(flags) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(flags))
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		s := strings.TrimSpace(SanitizeText(string(f)))
		if s == "" || strings.EqualFold(s, `\Recent`) {
			continue
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}
