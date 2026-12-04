package mail

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
)

// ScanInboxWindow implements Provider by opening a single read-only EXAMINE session on req.Folder
// (default "INBOX"), searching live non-\Deleted messages since req.Since - 24h, fetching
// UID/INTERNALDATE/ENVELOPE/FLAGS/BODYSTRUCTURE, and optionally fetching plain-text bodies via
// BODY.PEEK on the same session for UIDs returned by req.SelectBodiesFor without altering \Seen.
func (p *IMAPSMTPProvider) ScanInboxWindow(ctx context.Context, cfg IMAPConfig, req InboxScanRequest) (InboxScanResult, error) {
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return InboxScanResult{}, err
	}
	defer closeIMAP(client, cancel)

	folder := req.Folder
	if folder == "" {
		folder = defaultFolder
	}
	sel, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return InboxScanResult{}, fmt.Errorf("examine %s: %w", folder, err)
	}

	res := InboxScanResult{
		UIDValidity: sel.UIDValidity,
	}
	if sel.UIDNext > 1 {
		res.MaxUID = uint32(sel.UIDNext) - 1
	}

	criteria := &imap.SearchCriteria{
		NotFlag: []imap.Flag{imap.FlagDeleted},
	}
	if !req.Since.IsZero() {
		// Pad back by 24h to absorb RFC 3501 date-only SINCE timezone boundaries.
		criteria.Since = req.Since.Add(-24 * time.Hour)
	}
	searchData, err := client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return InboxScanResult{}, fmt.Errorf("uid search %s: %w", folder, err)
	}
	uids := searchData.AllUIDs()
	if len(uids) == 0 {
		return res, nil
	}
	slices.Sort(uids)
	if last := uint32(uids[len(uids)-1]); last > res.MaxUID {
		res.MaxUID = last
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
		return InboxScanResult{}, fmt.Errorf("fetch inbox headers: %w", err)
	}

	headers := make([]InboxMessageHeader, 0, len(msgs))
	chosenByUID := make(map[uint32]*bodyPartCandidate, len(msgs))
	indexByUID := make(map[uint32]int, len(msgs))

	for _, m := range msgs {
		uid := uint32(m.UID)
		if uid > res.MaxUID {
			res.MaxUID = uid
		}
		h := InboxMessageHeader{
			UID:          uid,
			InternalDate: m.InternalDate.UTC(),
			Date:         m.InternalDate.UTC(),
			Unread:       !hasIMAPFlag(m.Flags, imap.FlagSeen),
			Keywords:     flagsToKeywords(m.Flags),
		}
		if m.Envelope != nil {
			if !m.Envelope.Date.IsZero() {
				h.Date = m.Envelope.Date.UTC()
			}
			h.Subject = SanitizeText(m.Envelope.Subject)
			h.From = formatEnvelopeAddresses(m.Envelope.From)
			h.To = envelopeAddressStrings(m.Envelope.To)
			h.Cc = envelopeAddressStrings(m.Envelope.Cc)
			if m.Envelope.MessageID != "" {
				h.MessageID = wrapMsgID(m.Envelope.MessageID)
			}
		}
		if m.BodyStructure != nil {
			var chosen *bodyPartCandidate
			h.Attachments, chosen = inspectBodyStructure(m.BodyStructure)
			if chosen != nil {
				chosenByUID[uid] = chosen
			}
		}
		indexByUID[uid] = len(headers)
		headers = append(headers, h)
	}

	if req.SelectBodiesFor != nil && len(headers) > 0 {
		needUIDs := req.SelectBodiesFor(res.UIDValidity, headers)
		for _, uid := range needUIDs {
			idx, ok := indexByUID[uid]
			if !ok {
				continue
			}
			chosen := chosenByUID[uid]
			if chosen == nil {
				continue
			}
			var singleSet imap.UIDSet
			singleSet.AddNum(imap.UID(uid))
			bodySection := &imap.FetchItemBodySection{
				Part:    chosen.path,
				Partial: &imap.SectionPartial{Offset: 0, Size: p.maxBodyBytes()},
				Peek:    true,
			}
			bodyMsgs, err := client.Fetch(singleSet, &imap.FetchOptions{
				BodySection: []*imap.FetchItemBodySection{bodySection},
			}).Collect()
			if err != nil {
				return InboxScanResult{}, fmt.Errorf("body.peek uid %d: %w", uid, err)
			}
			if len(bodyMsgs) > 0 {
				rawPart := bodyMsgs[0].FindBodySection(bodySection)
				decoded, err := decodeMIMEPart(rawPart, chosen.encoding, chosen.charset)
				if err != nil {
					decoded = string(rawPart)
				}
				if chosen.isHTML {
					headers[idx].Body = HTMLToText(decoded)
				} else {
					headers[idx].Body = SanitizeText(decoded)
				}
			}
		}
	}

	res.Messages = headers
	return res, nil
}
