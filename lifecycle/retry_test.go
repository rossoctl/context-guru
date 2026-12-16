package lifecycle

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/inband"
)

func TestRetriesOrder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		r      Retries
		status int
		want   RetryStep
	}{
		{"both, 400: effort first", Retries{true, true}, 400, RetryEffort},
		{"both, 422: effort first", Retries{true, true}, 422, RetryEffort},
		{"effort only", Retries{Marker: true}, 400, RetryEffort},
		{"deferral only", Retries{Deferral: true}, 400, RetryDeferral},
		{"neither", Retries{}, 400, RetryNone},
		{"200 is no refusal", Retries{true, true}, 200, RetryNone},
		{"500 is no refusal", Retries{true, true}, 500, RetryNone},
		{"transport error", Retries{true, true}, 0, RetryNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.r.Next(tc.status); got != tc.want {
				t.Fatalf("Next = %d, want %d", got, tc.want)
			}
		})
	}
}

// With both on, a request that keeps being refused gets effort, then deferral, then nothing.
func TestRetriesWalk(t *testing.T) {
	r := Retries{Marker: true, Deferral: true}
	var got []RetryStep
	for i := 0; i < 5; i++ {
		s := r.Next(400)
		if s == RetryNone {
			break
		}
		got = append(got, s)
		r = r.After(s)
	}
	if len(got) != 2 || got[0] != RetryEffort || got[1] != RetryDeferral {
		t.Fatalf("steps = %v", got)
	}
	if r != (Retries{}) {
		t.Fatalf("left %+v", r)
	}
}

// A deferral resend sends the original, which has no marker: it drops both.
func TestRetriesDeferralDropsTheMarkerToo(t *testing.T) {
	if got := (Retries{true, true}).After(RetryDeferral); got != (Retries{}) {
		t.Fatalf("got %+v", got)
	}
	if got := (Retries{true, true}).After(RetryEffort); got != (Retries{Deferral: true}) {
		t.Fatalf("got %+v", got)
	}
}

// When Next names a step, the library's resend function for that step retries. It retries for
// every status, so the 3 places share one refusal rule (schema.IsRefusal).
func TestRetriesNextMatchesTheResendFunctions(t *testing.T) {
	answer := func(status int) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("x"))}
	}
	send := func([]byte) (*http.Response, error) { return answer(200), nil }
	for status := 0; status < 600; status++ {
		var resp *http.Response
		if status > 0 {
			resp = answer(status)
		}
		eff := Retries{Marker: true}.Next(status) == RetryEffort
		_, _, _, gotEff := effortoffer.RetryRefused(resp, nil, nil, effortoffer.Refusal{Do: send})
		if eff != gotEff {
			t.Fatalf("status %d: Next names effort %v, RetryRefused retried %v", status, eff, gotEff)
		}
		if status > 0 {
			resp = answer(status)
		}
		def := Retries{Deferral: true}.Next(status) == RetryDeferral
		_, _, _, gotDef := inband.RetryRefused(resp, nil, nil, inband.Refused{Do: send})
		if def != gotDef {
			t.Fatalf("status %d: Next names deferral %v, RetryRefused retried %v", status, def, gotDef)
		}
	}
}
