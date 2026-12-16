package proxy

import (
	"strings"
	"testing"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/thread"
)

// #1760. The relabel of the top-level cache_control (automatic caching) to 1 hour carries the Option B
// fingerprint, anchored on the last element of the request, where the accountant puts the breakpoint.

// rootBody is a body with automatic caching (a top-level cache_control) and no block marks. root is the
// raw cache_control object, or "" for none.
func rootBody(root string) []byte {
	rc := ""
	if root != "" {
		rc = `"cache_control":` + root + `,`
	}
	return []byte(`{"model":"aws/claude-opus-5",` + rc + `"system":[{"type":"text","text":"head"}],` +
		`"tools":[{"name":"t1","input_schema":{"type":"object"}}],` +
		`"messages":[{"role":"user","content":"one"},{"role":"user","content":"` + strings.Repeat("three ", 2000) + `"}]}`)
}

func rootOps(ops []accountant.Operation) (out []accountant.Operation) {
	for _, o := range ops {
		if strings.HasPrefix(o.ChangeID, "cg:headttl:") || strings.Contains(o.ChangeID, "headttl:root") {
			out = append(out, o)
		}
	}
	return out
}

func TestRootRelabelAnchorsOnLastMessageWithFingerprint(t *testing.T) {
	c := rootBody(`{"type":"ephemeral"}`)
	_, ops := relabelled(t, c, thread.Primary)
	r := rootOps(ops)
	if len(r) != 1 {
		t.Fatalf("want one root op, got %+v", ops)
	}
	o := r[0]
	if o.At.Section != accountant.SectionMessages || o.At.Index != 1 {
		t.Errorf("anchor %+v, want the last message", o.At)
	}
	if o.SetsTTL != "1h" || o.BeforeHash == 0 || o.BeforeHash != o.AfterHash || o.SizeBefore != o.SizeAfter {
		t.Errorf("SetsTTL %q hashes %x %x sizes %v %v", o.SetsTTL, o.BeforeHash, o.AfterHash, o.SizeBefore, o.SizeAfter)
	}
}

func TestRootRelabelAnchorsOnLastSectionThatHasOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want accountant.Position
	}{
		{"no messages: last system block", `{"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"a"},{"type":"text","text":"b"}],"tools":[{"name":"t"}],"messages":[]}`,
			accountant.Position{Section: accountant.SectionSystem, Index: 1}},
		{"only tools", `{"cache_control":{"type":"ephemeral"},"tools":[{"name":"t"},{"name":"u"}],"messages":[]}`,
			accountant.Position{Section: accountant.SectionTools, Index: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := []byte(tc.body)
			fw := []byte(strings.Replace(tc.body, `"type":"ephemeral"}`, `"type":"ephemeral","ttl":"1h"}`, 1))
			r := rootOps(envelopeOps(c, fw))
			if len(r) != 1 || r[0].At != tc.want {
				t.Fatalf("got %+v, want anchor %+v", r, tc.want)
			}
		})
	}
}

func TestRootRelabelBookingAcrossRequests(t *testing.T) {
	u1 := Usage{CacheWrite: 3000, CacheWrite1h: 3000}
	for _, tc := range []struct {
		name       string
		next       []byte // the client body of request 2
		stops      bool   // the host forwards request 2 as the client sent it
		wantActive int
	}{
		{"active: the host keeps relabelling", rootBody(`{"type":"ephemeral"}`), false, 1},
		{"stopped: the client root mark is 5 minutes", rootBody(`{"type":"ephemeral"}`), true, 0},
		{"stopped: the client root mark is gone", rootBody(""), true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c1 := rootBody(`{"type":"ephemeral"}`)
			f1, ops1 := relabelled(t, c1, thread.Primary)
			f2 := c2fwd(t, tc.next, tc.stops)
			with, without := logRun(t, tc.name, []fpStep{{c1, f1, ops1, u1}, {tc.next, f2, nil, Usage{CacheRead: 3000}}})
			if with[1].ActiveOps != tc.wantActive || len(with[1].Checks) != 0 {
				t.Errorf("fingerprints on: active %d (want %d), checks %+v", with[1].ActiveOps, tc.wantActive, with[1].Checks)
			}
			if len(without[1].Checks) != 0 {
				t.Errorf("fingerprints off: checks %+v", without[1].Checks)
			}
			// Off must give today's result: the size rules see equal sizes, so a stopped relabel stays
			// active (the bug). Pin it so a change of the off path shows.
			if tc.stops && without[1].ActiveOps != 1 {
				t.Errorf("fingerprints off: active %d, today's result is 1", without[1].ActiveOps)
			}
		})
	}
}

// c2fwd is the forwarded body of request 2: the relabelled body, or the client body when the host stopped.
func c2fwd(t *testing.T, client []byte, stops bool) []byte {
	t.Helper()
	if stops {
		return client
	}
	f, _ := relabelled(t, client, thread.Primary)
	return f
}

func TestRootRelabelClientAlreadySendsOneHour(t *testing.T) {
	c := rootBody(`{"type":"ephemeral","ttl":"1h"}`)
	f, ops := relabelled(t, c, thread.Primary)
	if r := rootOps(ops); len(r) != 0 {
		t.Fatalf("a 1-hour client root mark is not a relabel: %+v", r)
	}
	with, without := logRun(t, "client 1h", []fpStep{
		{c, f, ops, Usage{CacheWrite: 3000, CacheWrite1h: 3000}},
		{c, f, nil, Usage{CacheRead: 3000}},
	})
	for i := range with {
		if len(with[i].Checks) != 0 || len(without[i].Checks) != 0 {
			t.Errorf("step %d: checks with %+v without %+v", i, with[i].Checks, without[i].Checks)
		}
	}
}

func TestRootRelabelFingerprintsOffGivesNoSetsTTL(t *testing.T) {
	accwire.SetFingerprints(false)
	defer accwire.SetFingerprints(true)
	_, ops := relabelled(t, rootBody(`{"type":"ephemeral"}`), thread.Primary)
	r := rootOps(ops)
	if len(r) != 1 || r[0].SetsTTL != "" || r[0].BeforeHash != 0 || r[0].SizeBefore != r[0].SizeAfter {
		t.Fatalf("off must report the plain op: %+v", r)
	}
}
