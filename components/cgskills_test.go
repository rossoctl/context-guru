package components_test

import (
	"testing"

	"github.com/rossoctl/context-guru/components"
	_ "github.com/rossoctl/context-guru/components/all"
)

// TestKeepCGSkills: the pipeline answers from its mode and from whether tool deferral is on. A pipeline
// built by hand has no mode set and reads auto.
func TestKeepCGSkills(t *testing.T) {
	mk := func(doc string) *components.Pipeline {
		t.Helper()
		c, err := components.New("toolfilter", []byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		return components.NewPipeline([]components.Component{c}, nil)
	}
	for _, tc := range []struct {
		name string
		p    *components.Pipeline
		mode string
		keep bool
	}{
		{"nil pipeline", nil, "", false},
		{"no component", components.NewPipeline(nil, nil), "", false},
		{"no component, keep", components.NewPipeline(nil, nil), "keep", true},
		{"toolfilter, deferral off", mk(""), "", false},
		{"toolfilter, deferral on", mk("defer: auto\n"), "", true},
		{"toolfilter, deferral on, remove", mk("defer: auto\n"), "remove", false},
		{"toolfilter, deferral off, keep", mk(""), "keep", true},
		{"a value the builder never checked fails open", mk(""), "bogus", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.p != nil {
				tc.p.SetCGSkills(tc.mode)
			}
			if got := tc.p.KeepCGSkills(); got != tc.keep {
				t.Errorf("KeepCGSkills = %v, want %v", got, tc.keep)
			}
		})
	}
}

// TestPipelineEmpty: a pipeline with no component is `off`, which edits nothing.
func TestPipelineEmpty(t *testing.T) {
	var nilPipe *components.Pipeline
	if !nilPipe.Empty() || !components.NewPipeline(nil, nil).Empty() {
		t.Error("a nil or component-less pipeline must be empty")
	}
	c, err := components.New("toolfilter", []byte(""))
	if err != nil {
		t.Fatal(err)
	}
	if components.NewPipeline([]components.Component{c}, nil).Empty() {
		t.Error("a pipeline with a component is not empty")
	}
}
