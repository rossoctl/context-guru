package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/internal/inbandtest"
)

// TestHasContentDeltaAnthropic: content_block_delta is a specific marker, always a real delta.
func TestHasContentDeltaAnthropic(t *testing.T) {
	chunk := []byte(`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}

`)
	if !hasContentDelta(chunk) {
		t.Fatal("content_block_delta must count as a content delta")
	}
}

// TestHasContentDeltaOpenAIResponses: output_text.delta is a specific marker, always a real delta.
func TestHasContentDeltaOpenAIResponses(t *testing.T) {
	chunk := []byte(inbandtest.RSEv("response.output_text.delta", `"delta":"hi"`))
	if !hasContentDelta(chunk) {
		t.Fatal("output_text.delta must count as a content delta")
	}
}

// TestHasContentDeltaOpenAIChat covers the dialect with no specific marker: every chunk shares the
// "delta" key, so only a non-empty "content" value may count (round-trip of the GLM/Claude review
// finding: the role-only opener and the empty finish chunk must NOT match).
func TestHasContentDeltaOpenAIChat(t *testing.T) {
	cases := []struct {
		name  string
		chunk string
		want  bool
	}{
		{"role-only opener", inbandtest.CCRole("1"), false},
		{"empty finish chunk", inbandtest.CCFinish("1", "stop"), false},
		{"tool-call start", inbandtest.CCCallStart("1", 0, "call_1", "f"), false},
		{"tool-call args", inbandtest.CCCallArgs("1", 0, `{"x":1}`), false},
		{"real content", inbandtest.CCText("1", "hi"), true},
		{"reasoning content, no content key", inbandtest.CCReason("1", "thinking"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasContentDelta([]byte(c.chunk)); got != c.want {
				t.Errorf("hasContentDelta(%q) = %v, want %v", c.chunk, got, c.want)
			}
		})
	}
}

func TestNoteFirstTokenOnce(t *testing.T) {
	tm := &reqTiming{}
	first := time.Now()
	tm.noteFirstToken(first)
	tm.noteFirstToken(first.Add(time.Second))
	if !tm.firstToken.Equal(first) {
		t.Fatalf("firstToken = %v, want the first call's time %v (later calls must not move it)", tm.firstToken, first)
	}
}

func TestNoteFirstTokenNilSafe(t *testing.T) {
	var tm *reqTiming
	tm.noteFirstToken(time.Now()) // must not panic
}

func TestConnectRecorderResult(t *testing.T) {
	t.Run("fresh dial", func(t *testing.T) {
		r := &connectRecorder{}
		r.got.Store(true)
		r.connectNs.Store(1_000_000)
		r.tlsNs.Store(2_000_000)
		d, reused := r.result()
		if reused {
			t.Error("a fresh dial must not report reused")
		}
		if d != 3*time.Millisecond {
			t.Errorf("d = %v, want 3ms", d)
		}
	})
	t.Run("pooled connection", func(t *testing.T) {
		r := &connectRecorder{}
		r.got.Store(true)
		r.reused.Store(true)
		d, reused := r.result()
		if !reused || d != 0 {
			t.Errorf("result() = (%v, %v), want (0, true)", d, reused)
		}
	})
	t.Run("no trace fired", func(t *testing.T) {
		r := &connectRecorder{}
		d, reused := r.result()
		if !reused || d != 0 {
			t.Errorf("result() = (%v, %v), want (0, true)", d, reused)
		}
	})
	// A mixed-round regression found on PR #1628 round-2 review: an earlier round reused a pooled
	// connection, but a LATER round had to dial fresh. result() must report the real measured dial,
	// not discard it just because `reused` was set by an earlier round on the same recorder (one
	// recorder covers every round of a request).
	t.Run("earlier round reused, later round dialed fresh", func(t *testing.T) {
		r := &connectRecorder{}
		r.got.Store(true)
		r.reused.Store(true) // round 1: GotConn reported a reused connection
		r.connectNs.Store(4_000_000)
		r.tlsNs.Store(1_000_000) // round 2: a real, measured fresh dial
		d, reused := r.result()
		if reused || d != 5*time.Millisecond {
			t.Errorf("result() = (%v, %v), want (5ms, false) -- a real measured dial must win over an earlier round's reused flag", d, reused)
		}
	})
}

// streamRecOnFirstToken runs streamRecOn against a test upstream serving body with the given
// Content-Type, and returns whether firstToken ended up stamped.
func streamRecOnFirstToken(t *testing.T, contentType, body string, isSSE bool) bool {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Write([]byte(body))
	}))
	defer up.Close()
	resp, err := http.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	tm := &reqTiming{}
	h := &Handler{}
	h.streamRecOn(rec, resp, nil, agent.Client{}, agent.Base{}, nil, tm, isSSE)
	return !tm.firstToken.IsZero()
}

// TestStreamRecOnFirstTokenNotStampedOnBufferedJSON is the round-2 review's finding 2 (PR #1628):
// a non-streaming OpenAI Chat body carries the literal text `"content":"<answer>"`, which
// hasContentDelta's own Chat Completions check (added to fix round 1's finding) would otherwise
// mistake for a content delta. isSSE must gate the scan so a buffered body never sets firstToken.
func TestStreamRecOnFirstTokenNotStampedOnBufferedJSON(t *testing.T) {
	body := `{"choices":[{"message":{"role":"assistant","content":"the answer is 4"}}]}`
	if got := streamRecOnFirstToken(t, "application/json", body, false /* isSSE */); got {
		t.Error("firstToken was stamped on a buffered (non-stream) JSON body, want it to stay zero")
	}
}

// TestStreamRecOnFirstTokenStampedOnRealSSEStream: the positive case, so the isSSE gate is
// actually exercised both ways, not just proven safe.
func TestStreamRecOnFirstTokenStampedOnRealSSEStream(t *testing.T) {
	body := inbandtest.CCText("1", "hi")
	if got := streamRecOnFirstToken(t, "text/event-stream", body, true /* isSSE */); !got {
		t.Error("firstToken was not stamped on a real SSE content delta")
	}
}
