package mail

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
)

type bodyPartCandidate struct {
	path     []int
	isHTML   bool
	encoding string
	charset  string
}

type attachmentCandidate struct {
	meta              AttachmentMeta
	path              []int
	encoding          string
	isNamedInlineText bool
	bodyCand          *bodyPartCandidate
}

func inspectBodyStructure(bs imap.BodyStructure) ([]AttachmentMeta, *bodyPartCandidate) {
	atts, chosen := walkBodyStructure(bs)
	if len(atts) == 0 {
		return nil, chosen
	}
	metas := make([]AttachmentMeta, len(atts))
	for i, a := range atts {
		metas[i] = a.meta
	}
	return metas, chosen
}

// walkBodyStructure classifies MIME parts identically for mail_read, mail-indexer,
// mail_read_attachment, mail_create_draft, and mail_send so part_id inventories match everywhere.
func walkBodyStructure(bs imap.BodyStructure) ([]attachmentCandidate, *bodyPartCandidate) {
	if bs == nil {
		return nil, nil
	}
	var (
		candidates   []attachmentCandidate
		unnamedPlain *bodyPartCandidate
		unnamedHTML  *bodyPartCandidate
	)
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		sp, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		partPath := slices.Clone(path)
		if len(partPath) == 0 {
			partPath = []int{1}
		}
		mimeType := strings.ToLower(strings.TrimSpace(sp.MediaType()))
		filename := SanitizeText(sp.Filename())
		disp := sp.Disposition()
		isAttachment := disp != nil && strings.EqualFold(disp.Value, "attachment")
		if isAttachment || mimeType == "message/rfc822" || (filename != "" && mimeType != "text/plain" && mimeType != "text/html") {
			candidates = append(candidates, attachmentCandidate{
				meta: AttachmentMeta{
					PartID:    formatPartPath(partPath),
					Filename:  filename,
					MIMEType:  mimeType,
					SizeBytes: int64(sp.Size),
				},
				path:     partPath,
				encoding: sp.Encoding,
			})
			return false
		}
		cand := &bodyPartCandidate{
			path:     partPath,
			isHTML:   mimeType == "text/html",
			encoding: sp.Encoding,
			charset:  paramCI(sp.Params, "charset"),
		}
		if mimeType == "text/plain" || mimeType == "text/html" {
			if filename != "" {
				// Inline named text parts become attachments whenever an unnamed text body exists;
				// only if a message has no unnamed body at all is the first named one used as body.
				candidates = append(candidates, attachmentCandidate{
					meta: AttachmentMeta{
						PartID:    formatPartPath(partPath),
						Filename:  filename,
						MIMEType:  mimeType,
						SizeBytes: int64(sp.Size),
					},
					path:              partPath,
					encoding:          sp.Encoding,
					isNamedInlineText: true,
					bodyCand:          cand,
				})
				return false
			}
			switch mimeType {
			case "text/plain":
				if unnamedPlain == nil {
					unnamedPlain = cand
				}
			case "text/html":
				if unnamedHTML == nil {
					unnamedHTML = cand
				}
			}
		}
		return false
	})

	chosen := unnamedPlain
	if chosen == nil {
		chosen = unnamedHTML
	}
	if chosen == nil {
		for i, c := range candidates {
			if c.isNamedInlineText && c.bodyCand != nil {
				chosen = c.bodyCand
				candidates = append(candidates[:i], candidates[i+1:]...)
				break
			}
		}
	}
	return candidates, chosen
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

func parsePartPath(partID string) ([]int, error) {
	trimmed := strings.TrimSpace(partID)
	if trimmed == "" || trimmed != partID {
		return nil, fmt.Errorf("%w: invalid part_id %q", ErrAttachmentNotFound, partID)
	}
	segs := strings.Split(trimmed, ".")
	out := make([]int, len(segs))
	for i, s := range segs {
		if s == "" {
			return nil, fmt.Errorf("%w: invalid part_id %q", ErrAttachmentNotFound, partID)
		}
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 || strconv.Itoa(n) != s {
			return nil, fmt.Errorf("%w: invalid part_id %q", ErrAttachmentNotFound, partID)
		}
		out[i] = n
	}
	return out, nil
}

func paramCI(params map[string]string, key string) string {
	for k, v := range params {
		if strings.EqualFold(k, key) {
			return strings.ToLower(strings.TrimSpace(v))
		}
	}
	return ""
}
