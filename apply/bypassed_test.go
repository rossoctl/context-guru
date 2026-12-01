package apply

import (
	"net/http"
	"testing"
)

func TestBypassed(t *testing.T) {
	cases := []struct {
		name string
		set  bool
		val  string
		want bool
	}{
		{"true", true, "true", true},
		{"TRUE", true, "TRUE", true},
		{"one", true, "1", true},
		{"zero", true, "0", false},
		{"false", true, "false", false},
		{"empty", true, "", false},
		{"yes", true, "yes", false},
		{"missing", false, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{}
			if c.set {
				h.Set(BypassHeader, c.val)
			}
			if got := Bypassed(h); got != c.want {
				t.Fatalf("Bypassed(%q) = %v, want %v", c.val, got, c.want)
			}
		})
	}
}
