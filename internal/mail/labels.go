package mail

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/epierre/nestor/internal/tools"
)

const maxLabelsPerCall = 20

var labelAtomPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidateLabel enforces FairEmail-compatible lowercase ASCII IMAP keyword atom syntax.
func ValidateLabel(label string) error {
	if !labelAtomPattern.MatchString(label) {
		return fmt.Errorf("%w: label %q must be 1..64 lowercase ASCII chars matching ^[a-z0-9][a-z0-9_-]*$", tools.ErrValidation, label)
	}
	return nil
}

// ValidateLabelUpdates validates, deduplicates, and checks overlap on add/remove keyword lists.
func ValidateLabelUpdates(add, remove []string) (cleanAdd, cleanRemove []string, err error) {
	if len(add) == 0 && len(remove) == 0 {
		return nil, nil, fmt.Errorf("%w: at least one of add or remove must be non-empty", tools.ErrValidation)
	}
	if len(add) > maxLabelsPerCall {
		return nil, nil, fmt.Errorf("%w: at most %d labels allowed in add", tools.ErrValidation, maxLabelsPerCall)
	}
	if len(remove) > maxLabelsPerCall {
		return nil, nil, fmt.Errorf("%w: at most %d labels allowed in remove", tools.ErrValidation, maxLabelsPerCall)
	}

	addSet := make(map[string]struct{}, len(add))
	for _, raw := range add {
		if err := ValidateLabel(raw); err != nil {
			return nil, nil, err
		}
		if _, dup := addSet[raw]; !dup {
			addSet[raw] = struct{}{}
			cleanAdd = append(cleanAdd, raw)
		}
	}

	remSet := make(map[string]struct{}, len(remove))
	for _, raw := range remove {
		if err := ValidateLabel(raw); err != nil {
			return nil, nil, err
		}
		if _, overlap := addSet[raw]; overlap {
			return nil, nil, fmt.Errorf("%w: label %q cannot appear in both add and remove", tools.ErrValidation, raw)
		}
		if _, dup := remSet[raw]; !dup {
			remSet[raw] = struct{}{}
			cleanRemove = append(cleanRemove, raw)
		}
	}
	return cleanAdd, cleanRemove, nil
}

// FilterCustomKeywords returns sorted, deduplicated non-system IMAP flags (excluding '\' flags).
func FilterCustomKeywords(flags []string) []string {
	if len(flags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(flags))
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		f = strings.TrimSpace(f)
		if f == "" || strings.HasPrefix(f, `\`) {
			continue
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}
