package mail

import "github.com/epierre/nestor/internal/mailtext"

// MaxOutputBytes caps formatted mail tool output at 32 KiB.
const MaxOutputBytes = mailtext.MaxOutputBytes

// SanitizeText strips control characters (except \n and \t) and Unicode directional/separator
// spoofing characters from untrusted email headers, filenames, and bodies.
func SanitizeText(s string) string {
	return mailtext.SanitizeText(s)
}

// HTMLToText parses untrusted HTML, drops scripts/styles/comments/hidden elements, and returns
// sanitized plain text.
func HTMLToText(htmlSrc string) string {
	return mailtext.HTMLToText(htmlSrc)
}

// TruncateOutput caps s at maxBytes on a valid UTF-8 rune boundary, appending an omission marker
// when truncated.
func TruncateOutput(s string, maxBytes int) (string, bool) {
	return mailtext.TruncateOutput(s, maxBytes)
}
