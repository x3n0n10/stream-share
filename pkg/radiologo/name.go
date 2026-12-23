// Package radiologo finds a station logo in the background: first the
// provider's own icon, then Radio Browser.
package radiologo

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var (
	sepPrefix   = regexp.MustCompile(`^[^\pL\pN]*([A-Za-z]{2,4})(?: *[|:\])}]| +- +)(.*)$`)
	spacePrefix = regexp.MustCompile(`^([A-Z]{2}) +(\S.*)$`)
	codeSuffix  = regexp.MustCompile(`^(.*\S) +([A-Za-z]{2})$`)
)

// suffixCodes are the codes taken off the end of a name on their own. It leaves
// out codes that usually mean something else there, such as FM, AM, TV and IN.
var suffixCodes = strings.Fields("NL BE DE FR UK GB IE US CA AU NZ ES PT IT CH AT LU DK SE NO FI PL CZ SK HU RO BG GR TR HR RS SI AL UA RU MA BR MX")

// CleanName strips symbols and the provider's country code from a name and
// returns the code as the country hint. In front, a code is 2-4 letters before
// a separator (| : a closing bracket or a spaced -), or exactly 2 upper-case
// letters before a space. At the end it is the same code again or one of
// suffixCodes. A name starting with '#' is a category header and returns
// ("", "").
func CleanName(name string) (clean, country string) {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "#") {
		return "", ""
	}
	if m := sepPrefix.FindStringSubmatch(name); m != nil {
		country, clean = m[1], stripSymbols(m[2])
	} else {
		clean = stripSymbols(name)
		if m := spacePrefix.FindStringSubmatch(clean); m != nil {
			country, clean = m[1], m[2]
		}
	}
	// "Radio NL" and "100% NL" keep their code, it is part of the name
	if m := codeSuffix.FindStringSubmatch(clean); m != nil && !strings.EqualFold(m[1], "radio") && !strings.HasSuffix(m[1], "%") &&
		(strings.EqualFold(m[2], country) || slices.Contains(suffixCodes, m[2])) {
		clean = m[1]
		if countryHint(country) == "" {
			country = m[2]
		}
	}
	return clean, country
}

// stripSymbols turns symbols into spaces and collapses spaces. Punctuation
// inside a word stays ("Q-music", "90's", "100.7"), and so do "&" and
// "%", because Radio Browser searches for the literal text.
func stripSymbols(s string) string {
	rs := []rune(s)
	word := func(i int) bool {
		return i >= 0 && i < len(rs) && (unicode.IsLetter(rs[i]) || unicode.IsDigit(rs[i]) || unicode.Is(unicode.Mn, rs[i]))
	}
	var b strings.Builder
	for i, r := range rs {
		if word(i) || r == '&' || r == '%' || strings.ContainsRune("-'’.,/+", r) && word(i-1) && word(i+1) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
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

// compact is a normalised name without spaces: "Q-music" and "QMUSIC", or
// "Radio 538" and "RADIO538", are the same.
func compact(normalised string) string { return strings.ReplaceAll(normalised, " ", "") }

// core is a normalised name's compact form without the words radio and fm, which providers add,
// drop and move around. A core under 3 characters says too little and is "".
func core(normalised string) string {
	var b strings.Builder
	for _, w := range strings.Fields(normalised) {
		if w != "radio" && w != "fm" {
			b.WriteString(w)
		}
	}
	if utf8.RuneCountInString(b.String()) < 3 {
		return ""
	}
	return b.String()
}

// rank returns the results that match q, best first: the same compact name,
// then (only when full) the same core, then a name starting with q and a space.
func rank(q string, results []station, full bool) []station {
	nq := normalise(q)
	cq, kq := compact(nq), core(nq)
	if cq == "" {
		return nil
	}
	var same, sameCore, prefix []station
	for _, s := range results {
		name := normalise(s.Name)
		switch {
		case compact(name) == cq:
			same = append(same, s)
		case full && kq != "" && core(name) == kq:
			sameCore = append(sameCore, s)
		case full && strings.HasPrefix(name, nq+" "):
			prefix = append(prefix, s)
		}
	}
	return slices.Concat(same, sameCore, prefix)
}
