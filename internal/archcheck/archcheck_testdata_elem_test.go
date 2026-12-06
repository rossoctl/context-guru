package archcheck

import "testing"

func TestInTestdataMatchesAWholePathElement(t *testing.T) {
	for dir, want := range map[string]bool{
		"internal/mytestdatabase": false,
		"x/testdata/y":            true,
		"testdata":                true,
		"testdata/a":              true,
		"a/testdata":              true,
		"a/testdatax":             false,
		"":                        false,
	} {
		if got := InTestdata(dir); got != want {
			t.Errorf("InTestdata(%q) = %v, want %v", dir, got, want)
		}
	}
}
