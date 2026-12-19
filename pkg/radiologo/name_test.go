package radiologo

import "testing"

func TestCleanName(t *testing.T) {
	for _, c := range []struct{ in, clean, country string }{
		{"NL| Radio Example FM", "Radio Example FM", "NL"},
		{"NL: Radio Example FM", "Radio Example FM", "NL"},
		{"NLD - Radio Example", "Radio Example", "NLD"},
		{"DE Radio Example", "Radio Example", "DE"},
		{"Radio Example", "Radio Example", ""},
		{"BBC", "BBC", ""},
	} {
		clean, country := CleanName(c.in)
		if clean != c.clean || country != c.country {
			t.Errorf("CleanName(%q) = (%q,%q), want (%q,%q)", c.in, clean, country, c.clean, c.country)
		}
	}
}

func TestMatches(t *testing.T) {
	for _, c := range []struct {
		q, cand string
		want    bool
	}{
		{"Radio Example FM", "RADIO EXAMPLE", true},
		{"Example Radio", "Example Other", false},
		{"Example 1", "Example 104.5 Rock", false},
		{"Example Rock", "Example Rock 104.5", true},
		{"Café Zoé", "cafe zoe", true},
	} {
		if got := Matches(c.q, c.cand); got != c.want {
			t.Errorf("Matches(%q,%q) = %v, want %v", c.q, c.cand, got, c.want)
		}
	}
}
