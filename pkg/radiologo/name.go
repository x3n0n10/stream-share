// Package radiologo finds a station logo in the background: first the
// provider's own icon, then Radio Browser.
package radiologo

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var (
	sepPrefix   = regexp.MustCompile(`^([A-Za-z]{2,4})(?: *[|:]| +- +)\s*(\S.*)$`)
	spacePrefix = regexp.MustCompile(`^([A-Z]{2}) +(\S.*)$`)
)

// CleanName strips a provider prefix and returns it as the country hint: 2-4
// letters before a separator (| : or a spaced -), or exactly 2 upper-case
// letters before a space. A name starting with '#' is a category header and
// returns ("", "").
func CleanName(name string) (clean, country string) {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "#") {
		return "", ""
	}
	if m := sepPrefix.FindStringSubmatch(name); m != nil {
		return strings.TrimSpace(m[2]), m[1]
	}
	if m := spacePrefix.FindStringSubmatch(name); m != nil {
		return strings.TrimSpace(m[2]), m[1]
	}
	return name, ""
}

// countryHint maps a prefix to a Radio Browser country code; only real
// 2-letter codes are sent.
func countryHint(code string) string {
	code = strings.ToUpper(code)
	if code == "UK" {
		return "GB"
	}
	if len(code) == 2 {
		return code
	}
	return ""
}

// normalise lower-cases, folds accents, turns punctuation into spaces and
// collapses spaces.
func normalise(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// station is a Radio Browser result that has a favicon.
type station struct{ Name, Favicon string }

// pick returns the best result for q, or nil: an exact normalised match first,
// then (only when prefixOK) a name starting with q and a space.
func pick(q string, results []station, prefixOK bool) *station {
	nq := normalise(q)
	var prefix *station
	for i, s := range results {
		nn := normalise(s.Name)
		if nn == nq {
			return &results[i]
		}
		if prefixOK && prefix == nil && strings.HasPrefix(nn, nq+" ") {
			prefix = &results[i]
		}
	}
	return prefix
}
