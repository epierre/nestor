// Package mailindex implements local FR/EN/DE language detection, attachment text extraction,
// and incremental IMAP indexing into PostgreSQL.
package mailindex

import (
	"strings"
	"unicode"
)

const (
	LangFrench  = "french"
	LangEnglish = "english"
	LangGerman  = "german"
	LangSimple  = "simple"
)

var (
	frenchStopwords = map[string]bool{
		"le": true, "la": true, "les": true, "un": true, "une": true, "des": true,
		"du": true, "de": true, "et": true, "est": true, "sont": true, "pour": true,
		"dans": true, "avec": true, "sur": true, "par": true, "pas": true, "plus": true,
		"vous": true, "nous": true, "votre": true, "notre": true, "cette": true, "ce": true,
		"qui": true, "que": true, "aux": true, "au": true, "mais": true, "ou": true,
		"bonjour": true, "merci": true, "cordialement": true, "facture": true, "disponible": true,
	}
	englishStopwords = map[string]bool{
		"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
		"from": true, "your": true, "you": true, "have": true, "has": true, "are": true,
		"was": true, "were": true, "will": true, "been": true, "not": true, "but": true,
		"all": true, "can": true, "our": true, "out": true, "please": true, "attached": true,
		"hello": true, "regards": true, "thanks": true, "invoice": true, "review": true,
	}
	germanStopwords = map[string]bool{
		"der": true, "die": true, "das": true, "und": true, "mit": true, "für": true,
		"von": true, "den": true, "dem": true, "des": true, "ein": true, "eine": true,
		"einer": true, "einem": true, "einen": true, "ist": true, "sind": true, "nicht": true,
		"auf": true, "aus": true, "bei": true, "sie": true, "wir": true, "ihre": true,
		"ihr": true, "bitte": true, "anbei": true, "vielen": true, "dank": true, "rechnung": true,
		"hallo": true, "grüße": true, "freundlichen": true, "finden": true, "über": true,
	}
)

// DetectLanguage classifies text locally as "french", "english", "german", or "simple".
func DetectLanguage(text string) string {
	var fr, en, de int
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
	for _, w := range fields {
		if frenchStopwords[w] {
			fr++
		}
		if englishStopwords[w] {
			en++
		}
		if germanStopwords[w] {
			de++
		}
	}

	// Distinctive diacritic tie-breaking (weighted lightly so proper names don't dominate).
	for _, r := range text {
		switch r {
		case 'é', 'è', 'ê', 'à', 'ç', 'ù', 'î', 'œ':
			fr++
		case 'ä', 'ö', 'ü', 'ß', 'Ä', 'Ö', 'Ü':
			de++
		}
	}

	type langScore struct {
		lang  string
		score int
	}
	scores := []langScore{
		{LangFrench, fr},
		{LangEnglish, en},
		{LangGerman, de},
	}
	best := scores[0]
	second := 0
	for _, s := range scores[1:] {
		if s.score > best.score {
			second = best.score
			best = s
		} else if s.score > second {
			second = s.score
		}
	}
	if best.score < 3 || best.score <= second {
		return LangSimple
	}
	return best.lang
}
