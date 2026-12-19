// Package radiologo finds a station logo in the background: first the
// provider's own icon, then Radio Browser.
package radiologo

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// CleanName strips a provider prefix ("XX|", "XX:", "XX -", "XX " with XX a 2-3
// letter upper-case code) and returns the code as a country hint.
func CleanName(name string) (clean, country string) {
	name = strings.TrimSpace(name)
	i := 0
	for i < len(name) && i < 3 && name[i] >= 'A' && name[i] <= 'Z' {
		i++
	}
	if i < 2 || i == len(name) {
		return name, ""
	}
	rest := strings.TrimLeft(name[i:], " ")
	switch {
	case strings.HasPrefix(rest, "|"), strings.HasPrefix(rest, ":"):
		rest = rest[1:]
	case strings.HasPrefix(rest, "-"):
		rest = rest[1:]
		if !strings.HasPrefix(rest, " ") && len(rest) > 0 { // "NL-Foo" is not a prefix
			return name, ""
		}
	case len(rest) == len(name)-i: // no separator at all, needs a space ("DE Radio")
		return name, ""
	}
	if rest = strings.TrimSpace(rest); rest == "" {
		return name, ""
	}
	return rest, name[:i]
}

// words lower-cases, folds accents and drops punctuation; with strip it also
// drops the words radio/fm.
func words(s string, strip bool) []string {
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
	var out []string
	for _, w := range strings.Fields(b.String()) {
		if !strip || (w != "radio" && w != "fm") {
			out = append(out, w)
		}
	}
	return out
}

func hasRun(hay, needle []string) bool {
	for i := 0; i+len(needle) <= len(hay); i++ {
		j := 0
		for j < len(needle) && hay[i+j] == needle[j] {
			j++
		}
		if j == len(needle) {
			return true
		}
	}
	return false
}

// Matches reports whether two station names are equal after normalising
// (radio/fm dropped), or one contains the other as whole words.
func Matches(query, candidate string) bool {
	if q, c := words(query, true), words(candidate, true); len(q) > 0 && slices.Equal(q, c) {
		return true
	}
	q, c := words(query, false), words(candidate, false)
	return len(q) > 0 && len(c) > 0 && (hasRun(q, c) || hasRun(c, q))
}
