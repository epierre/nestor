package extract

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/epierre/nestor/internal/store"
)

var (
	errZipTooLarge = errors.New("zip archive exceeds size or ratio limit")
	errZipInvalid  = errors.New("invalid or malformed office archive")
)

func extractOfficeArchive(kind attachmentKind, raw []byte) (string, string, bool) {
	if int64(len(raw)) > MaxAttachmentBytes {
		return "", store.AttachmentStatusTooLarge, false
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", store.AttachmentStatusFailed, false
	}
	if len(zr.File) > MaxZipEntries {
		return "", store.AttachmentStatusTooLarge, false
	}

	ratioLimit := int64(len(raw)) * MaxZipRatio
	if ratioLimit < 1<<20 {
		ratioLimit = 1 << 20
	}
	maxTotal := min(int64(MaxZipTotalBytes), ratioLimit)

	var entries []*zip.File
	for _, f := range zr.File {
		if officeEntryWanted(kind, f.Name) {
			entries = append(entries, f)
		}
	}
	slices.SortFunc(entries, func(a, b *zip.File) int {
		return strings.Compare(a.Name, b.Name)
	})

	var totalRead int64
	var b strings.Builder
	truncated := false
	for _, f := range entries {
		rc, err := f.Open()
		if err != nil {
			return "", store.AttachmentStatusFailed, false
		}
		entryCap := min(int64(MaxZipEntryBytes), maxTotal-totalRead)
		if entryCap <= 0 {
			_ = rc.Close()
			return "", store.AttachmentStatusTooLarge, false
		}
		data, err := io.ReadAll(io.LimitReader(rc, entryCap+1))
		_ = rc.Close()
		if err != nil {
			return "", store.AttachmentStatusFailed, false
		}
		totalRead += int64(len(data))
		if int64(len(data)) > entryCap || totalRead > maxTotal {
			return "", store.AttachmentStatusTooLarge, false
		}
		txt, err := extractXMLText(kind, data)
		if err != nil {
			return "", store.AttachmentStatusFailed, false
		}
		if txt != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(txt)
			if b.Len() >= MaxExtractedTextBytes {
				truncated = true
				break
			}
		}
	}
	return b.String(), store.AttachmentStatusOK, truncated
}

func officeEntryWanted(kind attachmentKind, name string) bool {
	clean := path.Clean(strings.TrimPrefix(name, "/"))
	switch kind {
	case kindDOCX:
		return clean == "word/document.xml" ||
			(strings.HasPrefix(clean, "word/header") && strings.HasSuffix(clean, ".xml")) ||
			(strings.HasPrefix(clean, "word/footer") && strings.HasSuffix(clean, ".xml"))
	case kindXLSX:
		return clean == "xl/sharedStrings.xml" ||
			(strings.HasPrefix(clean, "xl/worksheets/sheet") && strings.HasSuffix(clean, ".xml"))
	case kindPPTX:
		return (strings.HasPrefix(clean, "ppt/slides/slide") && strings.HasSuffix(clean, ".xml")) ||
			(strings.HasPrefix(clean, "ppt/notesSlides/notesSlide") && strings.HasSuffix(clean, ".xml"))
	case kindODT:
		return clean == "content.xml"
	default:
		return false
	}
}

func extractXMLText(kind attachmentKind, data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var b strings.Builder
	var captureDepth int

	isTextElement := func(local string) bool {
		switch kind {
		case kindDOCX:
			return local == "t" || local == "delText"
		case kindXLSX:
			return local == "t" || local == "v"
		case kindPPTX:
			return local == "t"
		case kindODT:
			return local == "p" || local == "h" || local == "span" || local == "s"
		default:
			return false
		}
	}

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			local := el.Name.Local
			if isTextElement(local) {
				captureDepth++
			}
			switch local {
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			}
		case xml.EndElement:
			local := el.Name.Local
			if isTextElement(local) && captureDepth > 0 {
				captureDepth--
			}
			switch local {
			case "p", "h", "row", "si", "t":
				if kind == kindXLSX && local == "t" {
					b.WriteByte(' ')
				} else if local != "t" {
					b.WriteByte('\n')
				}
			case "c":
				if kind == kindXLSX {
					b.WriteByte('\t')
				}
			}
		case xml.CharData:
			if captureDepth > 0 {
				b.Write(el)
			}
		}
	}
	return strings.TrimSpace(b.String()), nil
}
