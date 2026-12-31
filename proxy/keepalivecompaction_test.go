package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/keepalive"
)

// #1843: the proxy hands the client-compaction flag to the keeper. A compaction request is no ping target and
// drops the thread's earlier target. The same request without the flag is a target (control).
func TestRecordTouchSkipsAClientCompactionPrefix(t *testing.T) {
	for _, tc := range []struct {
		name       string
		compaction bool
		wantHeld   bool
	}{
		{"a normal request is a target", false, true},
		{"a client compaction is no target, and the old one goes", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _, clock := testKeeper(t, Limits{})
			now := clock.now()
			tn := &Tenancy{ID: "t1", Cache: kaPolicy()}
			send := func(ts time.Time, compaction bool) {
				r := httptest.NewRequest(http.MethodPost, "/anthropic/v1/messages", strings.NewReader(""))
				r.Header.Set("Authorization", "Bearer sk-caller-secret")
				k.recordTouch("", 0, 0, tn, "sess-1", "", ts, time.Time{}, []byte(kaBody), upstream{base: "http://up", path: "/v1/messages"}, r,
					bschemas.Anthropic, "/v1/messages", http.StatusOK, Usage{CacheRead: 48576, CacheWrite: 1200}, true, nil, compaction, "", "")
			}
			send(now.Add(-2*time.Second), false)
			send(now.Add(-time.Second), false)
			if _, held := k.Keeper.Entry(keepalive.Key{Tenant: "t1", Session: "sess-1"}); !held {
				t.Fatal("setup: the earlier request is not a target")
			}
			send(now, tc.compaction)
			if _, held := k.Keeper.Entry(keepalive.Key{Tenant: "t1", Session: "sess-1"}); held != tc.wantHeld {
				t.Fatalf("held = %v, want %v", held, tc.wantHeld)
			}
		})
	}
}
