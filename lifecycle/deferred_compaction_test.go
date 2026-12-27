package lifecycle

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/offload"
	"github.com/rossoctl/context-guru/schema"
	"github.com/rossoctl/context-guru/store"
)

// countingModel is a summarizer model that counts its calls. It takes a message array, as the
// cache-aware summarizer needs.
type countingModel struct{ calls atomic.Int64 }

func (m *countingModel) Complete(context.Context, string) (string, error) {
	m.calls.Add(1)
	return "<summary>ok</summary>", nil
}

func (m *countingModel) CompleteMessages(context.Context, string, []bschemas.ChatMessage) (string, error) {
	m.calls.Add(1)
	return "<summary>ok</summary>", nil
}

func textMsg(role bschemas.ChatMessageRole, text string) bschemas.ChatMessage {
	m := bschemas.ChatMessage{Role: role}
	schema.SetMessageText(&m, text)
	return m
}

func toolPair(id string) []bschemas.ChatMessage {
	tool := "bash"
	a := textMsg(bschemas.ChatMessageRoleAssistant, "working")
	a.ChatAssistantMessage = &bschemas.ChatAssistantMessage{ToolCalls: []bschemas.ChatAssistantMessageToolCall{
		{ID: &id, Function: bschemas.ChatAssistantMessageToolCallFunction{Name: &tool, Arguments: `{"c":"x"}`}},
	}}
	r := textMsg(bschemas.ChatMessageRoleTool, strings.Repeat("line of tool output\n", 30))
	r.ChatToolMessage = &bschemas.ChatToolMessage{ToolCallID: &id}
	return []bschemas.ChatMessage{a, r}
}

// holdColdDeferral runs one cold request through the cache-aware summarizer, so it holds a deferred
// commission for the thread. It returns the model that commission would call.
func holdColdDeferral(t *testing.T, session string) *countingModel {
	t.Helper()
	comp, err := components.New("cache_aware_summarizer",
		[]byte("keep_last_turns: 1\nmin_tokens: 10\ninstruction_role: user\ntrigger:\n  min_request_frac: 0\n  cache_state: any\n"))
	if err != nil {
		t.Fatal(err)
	}
	model := &countingModel{}
	const ttl = 5 * 60 * 1000
	c := &components.Ctx{Ctx: context.Background(), Session: session, Store: store.NewMemory(store.Options{MaxEntries: 400}),
		MaxCachedIdx: -1, CacheTTLMs: ttl, IdleMs: ttl + 60*1000, ColdCache: true,
		Model: components.ModelSpec{Static: model}}
	msgs := []bschemas.ChatMessage{textMsg(bschemas.ChatMessageRoleUser, "fix the failing tests")}
	for i := 1; i <= 3; i++ {
		msgs = append(msgs, toolPair("t"+strconv.Itoa(i))...)
	}
	var rep components.Report
	if _, err := comp.(components.Offload).Offload(&bschemas.BifrostChatRequest{Input: msgs}, &rep, c); err != nil {
		t.Fatal(err)
	}
	if rep.Events["cold_commission_deferred"] == 0 {
		t.Fatalf("precondition: the request must hold a cold deferral (gates %v, events %v)", rep.Gates, rep.Events)
	}
	if model.calls.Load() != 0 {
		t.Fatal("precondition: the call must wait for the host hook")
	}
	return model
}

// Finish releases a held cold summary when the finished request is an ordinary one, and drops it when
// the request is the client's own compaction: the summary would cover a transcript the client is about
// to replace, so its paid call would never be applied.
func TestFinishDropsAHeldSummaryOnACompactionAndReleasesItOtherwise(t *testing.T) {
	for _, tc := range []struct {
		name       string
		compaction bool
		wantCalls  int64
	}{
		{"ordinary request: released", false, 1},
		{"client compaction: dropped", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := "lc-deferred-" + strconv.FormatBool(tc.compaction)
			model := holdColdDeferral(t, session)

			Finish(Fin{Session: session, Forwarded: true, Compaction: tc.compaction})
			offload.WaitForSummaryForTest(session, 5*time.Second)

			if got := model.calls.Load(); got != tc.wantCalls {
				t.Errorf("model calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}
