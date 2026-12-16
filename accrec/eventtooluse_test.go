package accrec

import (
	"reflect"
	"testing"
)

func TestBuildToolUseByCountsByName(t *testing.T) {
	got := BuildToolUseBy([]string{"Read", "Bash", "Read"})
	want := map[string]int{"Read": 2, "Bash": 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestBuildToolUseByNilOnNoCalls(t *testing.T) {
	for _, names := range [][]string{nil, {}, {""}} {
		if got := BuildToolUseBy(names); got != nil {
			t.Errorf("names=%v: got %v, want nil", names, got)
		}
	}
}
