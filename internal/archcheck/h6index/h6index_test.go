package h6index

import "testing"

// A file with cg_skeleton && !cg_record builds under neither the plain load nor the combined
// load. The index must still see its import.
func TestGenerateSeesAnImportOfOneTagCombination(t *testing.T) {
	text, err := Generate("testdata/tagunion")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if got["internal/only"] != Public {
		t.Errorf("internal/only = %q, want %q: the index misses an import under cg_skeleton && !cg_record", got["internal/only"], Public)
	}
	if got["internal/plain"] != HostOnly {
		t.Errorf("internal/plain = %q, want %q", got["internal/plain"], HostOnly)
	}
}

func TestTestdataIsAWholePathElement(t *testing.T) {
	if !IsInternal("internal/mytestdatabase") {
		t.Error("internal/mytestdatabase is skipped")
	}
	if IsInternal("internal/x/testdata/y") {
		t.Error("internal/x/testdata/y is not skipped")
	}
	if !IsPublic("mytestdatabase") || IsPublic("x/testdata/y") {
		t.Error("IsPublic does not match testdata as a whole path element")
	}
}
