// Package mailtext provides dependency-free sanitization, HTML-to-text conversion, and UTF-8
// truncation helpers shared between mail tools, intake, delegation, and attachment extraction.
package mailtext

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// MaxOutputBytes caps formatted mail tool output at 32 KiB.
const MaxOutputBytes = 32 * 1024

var (
	excessBlankLines = regexp.MustCompile(`\n{3,}`)
	zeroFontPattern  = regexp.MustCompile(`^0+(?:\.0+)?(?:px|pt|em|rem|%)?$`)
)

// SanitizeText strips control characters (except \n and \t) and Unicode directional/separator
// spoofing characters from untrusted email headers, filenames, and bodies.
func SanitizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isDisallowedTextRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isDisallowedTextRune(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	if unicode.Is(unicode.Cc, r) {
		return true
	}
	if r == '\u2028' || r == '\u2029' {
		return true
	}
	// Strip Unicode bidi controls (LRM, RLM, ALM, LRE..RLO, LRI..PDI).
	if r == '\u061C' || r == '\u200E' || r == '\u200F' ||
		(r >= '\u202A' && r <= '\u202E') ||
		(r >= '\u2066' && r <= '\u2069') {
		return true
	}
	return false
}

// HTMLToText parses untrusted HTML, drops scripts/styles/comments/hidden elements, and returns
// sanitized plain text.
func HTMLToText(htmlSrc string) string {
	doc, err := html.Parse(strings.NewReader(htmlSrc))
	if err != nil {
		return SanitizeText(htmlSrc)
	}
	var b strings.Builder
	extractVisibleText(doc, &b)
	cleaned := SanitizeText(b.String())
	lines := strings.Split(cleaned, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	joined := strings.Join(lines, "\n")
	joined = excessBlankLines.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}

func extractVisibleText(n *html.Node, b *strings.Builder) {
	if n == nil {
		return
	}
	switch n.Type {
	case html.CommentNode, html.DoctypeNode:
		return
	case html.TextNode:
		b.WriteString(n.Data)
		return
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if isIgnoredHTMLElement(tag) || hasHiddenHTMLAttr(n.Attr) {
			return
		}
		if tag == "br" {
			b.WriteByte('\n')
			return
		}
		block := isBlockHTMLElement(tag)
		if block {
			ensureNewline(b)
		}
		if tag == "li" {
			b.WriteString("- ")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			extractVisibleText(c, b)
		}
		if block {
			ensureNewline(b)
		}
		return
	default:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			extractVisibleText(c, b)
		}
	}
}

func ensureNewline(b *strings.Builder) {
	s := b.String()
	if s != "" && !strings.HasSuffix(s, "\n") {
		b.WriteByte('\n')
	}
}

func isIgnoredHTMLElement(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "template", "head", "title", "svg":
		return true
	default:
		return false
	}
}

func isBlockHTMLElement(tag string) bool {
	switch tag {
	case "p", "div", "section", "article", "header", "footer", "blockquote",
		"pre", "li", "tr", "table", "h1", "h2", "h3", "h4", "h5", "h6", "hr":
		return true
	default:
		return false
	}
}

func hasHiddenHTMLAttr(attrs []html.Attribute) bool {
	for _, a := range attrs {
		key := strings.ToLower(strings.TrimSpace(a.Key))
		val := strings.ToLower(strings.TrimSpace(a.Val))
		switch key {
		case "hidden":
			return true
		case "aria-hidden":
			if val == "true" {
				return true
			}
		case "style":
			if isHiddenCSS(val) {
				return true
			}
		}
	}
	return false
}

func isHiddenCSS(style string) bool {
	for _, decl := range strings.Split(style, ";") {
		prop, val, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		prop = strings.TrimSpace(prop)
		val = strings.TrimSpace(val)
		val = strings.TrimSuffix(val, "!important")
		val = strings.TrimSpace(val)
		switch prop {
		case "display":
			if val == "none" {
				return true
			}
		case "visibility":
			if val == "hidden" || val == "collapse" {
				return true
			}
		case "opacity":
			if val == "0" || val == "0.0" {
				return true
			}
		case "font-size":
			if zeroFontPattern.MatchString(val) {
				return true
			}
		}
	}
	return false
}

// TruncateUTF8Bytes caps s at maxBytes on a valid UTF-8 rune boundary without appending a marker.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// TruncateOutput caps s at maxBytes on a valid UTF-8 rune boundary, appending an omission marker
// when truncated.
func TruncateOutput(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 {
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		suffix := fmt.Sprintf("\n[truncated: %d bytes omitted]", len(s)-cut)
		if cut+len(suffix) <= maxBytes {
			return s[:cut] + suffix, true
		}
		over := cut + len(suffix) - maxBytes
		cut = max(0, cut-over)
	}
	suffix := fmt.Sprintf("\n[truncated: %d bytes omitted]", len(s))
	if len(suffix) <= maxBytes {
		return suffix, true
	}
	return suffix[:maxBytes], true
}
