package logs

import (
	"path"
	"strings"
)

const maskedFieldValue = "********"

// FieldScrubber masks the structured journald fields an operator named. There
// is no built-in list on purpose: a structured field is there because their own
// code or runtime put it there — Docker's journald driver copies container
// environment variables in under their own names with --log-opt env= — so
// guessing which are secrets would be us overruling a choice they made.
//
// Patterns are globs over the field name, not substrings: "PGPASSWORD" matches
// that name alone, "*PASSWORD*" matches the family. The command-line scrubber
// matches substrings against a built-in word list, which is the other half of
// the same job on a channel we collect on our own initiative.
type FieldScrubber struct {
	patterns []string
}

// NewFieldScrubber builds a scrubber for the given globs. Nil or empty masks
// nothing; the patterns are validated at config load, so a malformed one never
// reaches here.
func NewFieldScrubber(patterns []string) *FieldScrubber {
	if len(patterns) == 0 {
		return nil
	}
	lower := make([]string, 0, len(patterns))
	for _, p := range patterns {
		lower = append(lower, strings.ToLower(p))
	}
	return &FieldScrubber{patterns: lower}
}

// Mask returns the value to ship for a field, masked when its name matches.
// Journald field names are uppercase by convention and the agent lowercases
// them for the attributes map, so the match is case-insensitive.
func (s *FieldScrubber) Mask(name, value string) string {
	if s == nil {
		return value
	}
	name = strings.ToLower(name)
	for _, p := range s.patterns {
		if ok, err := path.Match(p, name); ok && err == nil {
			return maskedFieldValue
		}
	}
	return value
}
