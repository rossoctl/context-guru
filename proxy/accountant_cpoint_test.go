package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rossoctl/accountant"
	acmetrics "github.com/rossoctl/accountant/metrics"

	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/internal/testutil"
)

// metaTap keeps the RequestMeta of each observation the accountant's metrics sink gets.
type metaTap struct {
	mu    sync.Mutex
	metas []accountant.RequestMeta
}

func (m *metaTap) Observe(o acmetrics.Observation) {
	m.mu.Lock()
	m.metas = append(m.metas, o.Meta)
	m.mu.Unlock()
}

func (m *metaTap) first(t *testing.T) accountant.RequestMeta {
	t.Helper()
	testutil.WaitForState(t, "an observation",
		func() bool { m.mu.Lock(); defer m.mu.Unlock(); return len(m.metas) > 0 },
		func() string { return "none" })
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.metas[0]
}

// The proxy passes the window and the client's own compaction point to the accountant (R58), from the values it
// resolved for this request's client. It passes a point only when the point is below the window.
func TestProxyPassesTheClientCompactionPointToTheAccountant(t *testing.T) {
	up := billedUpstream(t)
	defer up.Close()
	const model = "aws/claude-sonnet-5"
	for _, c := range []struct {
		name          string
		ua            string
		edit          func(*Options)
		wantW, wantCP int
	}{
		{"claude code with a lowered window", "claude-cli/2.1.319 (external, cli)",
			func(o *Options) { o.ClaudeCompact = compactionpoint.ClaudeCode{EnvWindow: "200k"} }, 1_000_000, 167_000},
		{"bob compacts at about half", "bobshell/1.0",
			func(o *Options) { o.BobCompact = compactionpoint.Bob{Read: true} }, 1_000_000, 100_000},
		{"claude code with auto-compact off: the window only", "claude-cli/2.1.319 (external, cli)",
			func(o *Options) { o.ClaudeCompact = compactionpoint.ClaudeCode{EnvDisableAuto: "1"} }, 1_000_000, 0},
		{"claude code default, point = window", "claude-cli/2.1.319 (external, cli)", nil, 1_000_000, 0},
		{"unknown client", "curl/8", nil, 1_000_000, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			tap := &metaTap{}
			h := noDashHandler(t, up.URL, func(o *Options) {
				o.MetricsSink = tap
				o.Windows = oneMillionWindow{}
				if c.edit != nil {
					c.edit(o)
				}
			})
			srv := httptest.NewServer(h.Mux())
			defer srv.Close()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anthropic/v1/messages",
				strings.NewReader(string(anthropicRequest(model))))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", c.ua)
			req.Header.Set("x-context-guru-session", "sess-cp")
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			m := tap.first(t)
			if m.Window != c.wantW || m.CompactionPoint != c.wantCP {
				t.Errorf("window %d, point %d; want %d, %d", m.Window, m.CompactionPoint, c.wantW, c.wantCP)
			}
		})
	}
}
