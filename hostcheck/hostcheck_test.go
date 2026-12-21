package hostcheck

import (
	"reflect"
	"testing"
)

type sample struct {
	A string
	B *int
	c int // unexported: never a host input
}

func TestUnclassifiedListsFieldsWithNoEntry(t *testing.T) {
	reg := Registry{"A": {Kind: Required, Effect: "x"}}
	got := Unclassified(reflect.TypeOf(sample{}), reg)
	if len(got) != 1 || got[0] != "B" {
		t.Errorf("Unclassified = %v, want [B]", got)
	}
	full := Registry{"A": {Kind: Required, Effect: "x"}, "B": {Kind: Optional, Effect: "y"}}
	if got := Unclassified(reflect.TypeOf(sample{}), full); len(got) != 0 {
		t.Errorf("Unclassified = %v, want none", got)
	}
}

func TestUnclassifiedSkipsUnexportedFields(t *testing.T) {
	reg := Registry{"A": {Kind: Required, Effect: "x"}, "B": {Kind: Optional, Effect: "y"}}
	if got := Unclassified(reflect.TypeOf(sample{}), reg); len(got) != 0 {
		t.Errorf("Unclassified = %v, want none (c is unexported)", got)
	}
}

func TestStaleListsEntriesWithNoField(t *testing.T) {
	reg := Registry{"A": {Kind: Required, Effect: "x"}, "Gone": {Kind: Optional, Effect: "y"}}
	got := Stale(reflect.TypeOf(sample{}), reg)
	if len(got) != 1 || got[0] != "Gone" {
		t.Errorf("Stale = %v, want [Gone]", got)
	}
}

func TestCheckReportsOnlyUnsetRequiredFields(t *testing.T) {
	reg := Registry{
		"A": {Kind: Required, Effect: "no A"},
		"B": {Kind: Optional, Effect: "falls back"},
	}
	n := 1
	got := Check(reflect.ValueOf(sample{A: "", B: &n}), reg)
	if len(got) != 1 || got[0] != "A unset: no A" {
		t.Errorf("Check = %v, want [\"A unset: no A\"]", got)
	}
	if got := Check(reflect.ValueOf(sample{A: "x", B: &n}), reg); len(got) != 0 {
		t.Errorf("Check = %v, want none", got)
	}
}

func TestCheckAcceptsAPointer(t *testing.T) {
	reg := Registry{"A": {Kind: Required, Effect: "no A"}}
	v := &sample{}
	if got := Check(reflect.ValueOf(v), reg); len(got) != 1 {
		t.Errorf("Check(ptr) = %v, want one finding", got)
	}
	var nilV *sample
	if got := Check(reflect.ValueOf(nilV), reg); got != nil {
		t.Errorf("Check(nil ptr) = %v, want nil", got)
	}
}

func TestWarnIsANoOpWhenNothingIsMissing(t *testing.T) {
	// Exercises the no-panic, no-op path; Warn's logging is covered by the owning packages'
	// Prepare/Finish/Keeper.Start integration (it needs no assertion here beyond "does not panic").
	Warn("sample.Type", nil)
	Warn("sample.Type", []string{"A unset: no A"})
}
