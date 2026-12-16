package effortoffer

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type memKV map[string][]byte

func (m memKV) Get(k string) ([]byte, bool) { v, ok := m[k]; return v, ok }
func (m memKV) Put(k string, v []byte)      { m[k] = v }

func resp(status int) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"error":"x"}`))}
}

func TestRetryRefused(t *testing.T) {
	before := []byte(`{"before":true}`)
	res := Result{Applied: 1, Fresh: true, PrefixBytes: 10, PrefixTokensKept: 3}
	for _, tc := range []struct {
		name        string
		first       int
		retry       int
		wantRetried bool
		wantFlag    bool
	}{
		{"400, the retry is accepted", 400, 200, true, true},
		{"422, the retry is accepted", 422, 200, true, true},
		{"400, the retry fails too: the marker was not the cause", 400, 400, true, false},
		{"200 passes", 200, 0, false, false},
		{"500 passes", 500, 0, false, false},
		{"401 passes", 401, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := memKV{}
			t0 := Stats()
			Apply0 := func() { appliedTotal.Add(1); freshTotal.Add(1); freshBytes.Add(10); freshTokens.Add(3) }
			Apply0() // what Apply booked for the request
			var sent []byte
			got, err, body, retried := RetryRefused(resp(tc.first), nil, []byte("with"), Refusal{
				Before: before, Res: res, Store: kv, ThreadKey: "s",
				Do: func(b []byte) (*http.Response, error) { sent = b; return resp(tc.retry), nil },
			})
			if err != nil || retried != tc.wantRetried {
				t.Fatalf("retried = %v, err = %v", retried, err)
			}
			if Refused(kv, "s") != tc.wantFlag || Refused(kv, "other") {
				t.Fatalf("flag = %v, want %v (and none for another thread)", Refused(kv, "s"), tc.wantFlag)
			}
			if tc.wantRetried {
				if string(sent) != string(before) || string(body) != string(before) || got.StatusCode != tc.retry {
					t.Fatalf("sent %q, body %q, status %d", sent, body, got.StatusCode)
				}
				if now := Stats(); now != t0 {
					t.Fatalf("totals %+v, want %+v after the retract", now, t0)
				}
			} else if sent != nil || got.StatusCode != tc.first || string(body) != "with" {
				t.Fatalf("a non-refusal was retried: sent %q status %d", sent, got.StatusCode)
			}
		})
	}
}

func TestRefusedWithNoStore(t *testing.T) {
	if Refused(nil, "s") {
		t.Fatal("a nil store remembered a refusal")
	}
	NoteRefused(nil, "s") // must not panic
}

func TestRetractZeroResultChangesNothing(t *testing.T) {
	t0 := Stats()
	Retract(Result{})
	if Stats() != t0 {
		t.Fatal("totals moved")
	}
}

func TestSettle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker bool
		status int
		want   bool
	}{
		{"marker-free resend accepted", true, 200, true},
		{"accepted with 399", true, 399, true},
		{"resend failed with 400", true, 400, false},
		{"resend failed with 500", true, 500, false},
		{"transport error", true, 0, false},
		{"last resend was not the marker's", false, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := memKV{}
			if got := Settle(kv, "s", tc.marker, tc.status); got != tc.want {
				t.Fatalf("Settle = %v, want %v", got, tc.want)
			}
			if Refused(kv, "s") != tc.want || Refused(kv, "other") {
				t.Fatalf("flag = %v", Refused(kv, "s"))
			}
		})
	}
	Settle(nil, "s", true, 200) // a nil store must not panic
}
