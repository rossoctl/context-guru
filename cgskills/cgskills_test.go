package cgskills

import "testing"

func TestIs(t *testing.T) {
	for name, want := range map[string]bool{
		"cg-skills:subagent-effort": true,
		"cg-skills:effort-offer":    true,
		"cg-skills:":                true,
		"cg-skills":                 false, // no colon: not a plugin skill
		"cg-skillsX:thing":          false,
		"my-cg-skills:thing":        false,
		"context-guru:insights":     false,
		"dataviz":                   false,
		"":                          false,
		"CG-SKILLS:x":               false, // names are exact
	} {
		if got := Is(name); got != want {
			t.Errorf("Is(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestKeep(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		deferOn bool
		keep    bool
		bad     bool
	}{
		{"", false, false, false},
		{"", true, true, false},
		{"auto", false, false, false},
		{"auto", true, true, false},
		{"keep", false, true, false},
		{"keep", true, true, false},
		{"remove", false, false, false},
		{"remove", true, false, false},
		{"always", false, false, true},
		{"Keep", true, false, true},
	} {
		got, err := Keep(tc.mode, tc.deferOn)
		if (err != nil) != tc.bad || got != tc.keep {
			t.Errorf("Keep(%q, %v) = %v, %v; want %v, bad=%v", tc.mode, tc.deferOn, got, err, tc.keep, tc.bad)
		}
	}
}

func TestPresent(t *testing.T) {
	if (Row{}).Present() || (Row{Removed: 3, Model: "m"}).Present() {
		t.Error("a row with no listing line and no loaded body is not present")
	}
	if !(Row{ListingEntries: 1}).Present() || !(Row{LoadedSkills: 1}).Present() {
		t.Error("a row with a listing line or a loaded body is present")
	}
}
