package radiologo

import "testing"

func TestCleanName(t *testing.T) {
	for _, c := range []struct{ in, clean, country string }{
		{"NL | Radio Example 10", "Radio Example 10", "NL"},
		{"NL| Radio Example FM", "Radio Example FM", "NL"},
		{"XXYZ: Station X", "Station X", "XXYZ"},
		{"DE - Station Y", "Station Y", "DE"},
		{"NL Example Radio", "Example Radio", "NL"},
		{"XYZ-3", "XYZ-3", ""},
		{"QRS-Info Radio", "QRS-Info Radio", ""},
		{"XYZ 3", "XYZ 3", ""},
		{"QRS 4 Region", "QRS 4 Region", ""},
		{"Radio Example", "Radio Example", ""},
		{"NLradio", "NLradio", ""},
		{"##### CATEGORY #####", "", ""},
		{"  # Header", "", ""},
	} {
		clean, country := CleanName(c.in)
		if clean != c.clean || country != c.country {
			t.Errorf("CleanName(%q) = (%q,%q), want (%q,%q)", c.in, clean, country, c.clean, c.country)
		}
	}
}
