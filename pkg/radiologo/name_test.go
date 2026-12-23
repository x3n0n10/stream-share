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
		{"[NL] EXAMPLE RADIO NL", "EXAMPLE RADIO", "NL"},
		{"(nl) Example Radio [NL]", "Example Radio", "nl"},
		{"|NL| Example Radio", "Example Radio", "NL"},
		{"★ NL ★ Example Radio ★", "Example Radio", "NL"},
		{"EXAMPLE RADIO NL", "EXAMPLE RADIO", "NL"},
		{"VIP | Example Radio (BE)", "Example Radio", "BE"},
		{"[NL] RADIO NL", "RADIO NL", "NL"},
		{"EXAMPLE FM", "EXAMPLE FM", ""},
		{"[NL] EXAMPLE FM", "EXAMPLE FM", "NL"},
		{"NL | X-example 90's & 100.7", "X-example 90's & 100.7", "NL"},
		{"Example é Radio", "Example é Radio", ""},
		{"[NL]", "", "NL"},
		{"[NL] 100 NL", "100", "NL"},
		{"[NL] 100% NL", "100% NL", "NL"},
		{"##### CATEGORY #####", "", ""},
		{"  # Header", "", ""},
	} {
		clean, country := CleanName(c.in)
		if clean != c.clean || country != c.country {
			t.Errorf("CleanName(%q) = (%q,%q), want (%q,%q)", c.in, clean, country, c.clean, c.country)
		}
	}
}
