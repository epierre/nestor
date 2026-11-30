package mail

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/tools"
)

func TestValidateLabelAtom(t *testing.T) {
	valid := []string{
		"receipt",
		"tax-2026",
		"inbox_triage",
		"a",
		"09-waiting_reply",
		strings.Repeat("a", 64),
	}
	for _, label := range valid {
		if err := ValidateLabel(label); err != nil {
			t.Errorf("ValidateLabel(%q) = %v, want nil", label, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		`\Deleted`,
		`\Seen`,
		`\Flagged`,
		"Tax",
		"UPPER",
		"tax 2026",
		"tax\t2026",
		"tax\n2026",
		"-leading-dash",
		"_leading-under",
		"dot.name",
		"café",
		"(paren)",
		"*",
		"a%b",
		strings.Repeat("a", 65),
	}
	for _, label := range invalid {
		err := ValidateLabel(label)
		if !errors.Is(err, tools.ErrValidation) {
			t.Errorf("ValidateLabel(%q) = %v, want tools.ErrValidation", label, err)
		}
	}

	// ValidateLabelUpdates checks normalization/dedup/overlap/empty.
	add, remove, err := ValidateLabelUpdates([]string{"receipt", "tax-2026", "receipt"}, []string{"waiting"})
	if err != nil {
		t.Fatalf("ValidateLabelUpdates valid: %v", err)
	}
	if !reflect.DeepEqual(add, []string{"receipt", "tax-2026"}) || !reflect.DeepEqual(remove, []string{"waiting"}) {
		t.Errorf("got add=%v remove=%v", add, remove)
	}

	if _, _, err := ValidateLabelUpdates(nil, nil); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("empty updates err = %v, want ErrValidation", err)
	}
	if _, _, err := ValidateLabelUpdates([]string{"receipt"}, []string{"receipt"}); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("overlapping updates err = %v, want ErrValidation", err)
	}
	if _, _, err := ValidateLabelUpdates([]string{"receipt", `\Deleted`}, nil); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("system flag in add err = %v, want ErrValidation", err)
	}

	tooMany := make([]string, 21)
	for i := range tooMany {
		tooMany[i] = "lbl-" + string(rune('a'+i))
	}
	if _, _, err := ValidateLabelUpdates(tooMany, nil); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("too many labels err = %v, want ErrValidation", err)
	}

	// FilterCustomKeywords drops \System flags and sorts/deduplicates custom atoms.
	filtered := FilterCustomKeywords([]string{`\Seen`, "waiting", `\Flagged`, "receipt", "waiting", "$MDNSent"})
	wantFiltered := []string{"$MDNSent", "receipt", "waiting"}
	if !reflect.DeepEqual(filtered, wantFiltered) {
		t.Errorf("FilterCustomKeywords = %v, want %v", filtered, wantFiltered)
	}
}
