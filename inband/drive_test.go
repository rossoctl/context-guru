package inband

import (
	"errors"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/store"
)

func TestDriveNoExpandCallsIsOneRoundNoSend(t *testing.T) {
	st := store.NewMemory(store.Options{})
	sendCalls := 0
	res := Drive(DriveRequest{
		Turn: turn(st, msg(`{"type":"text","text":"hi"}`), Sinks{}),
		Send: func(body []byte) ([]byte, error) {
			sendCalls++
			return nil, nil
		},
	})
	if !res.Bail || res.Capped || sendCalls != 0 || len(res.Rounds) != 1 {
		t.Fatalf("result %+v, sendCalls %d", res, sendCalls)
	}
}

func TestDriveResolvesInOneRoundTrip(t *testing.T) {
	st := store.NewMemory(store.Options{})
	st.Put("HASH", []byte("THE ORIGINAL"))
	var sent [][]byte
	res := Drive(DriveRequest{
		Turn: turn(st, msg(expandUse("tu1", "HASH")), Sinks{}),
		Send: func(body []byte) ([]byte, error) {
			sent = append(sent, body)
			// The follow-up resolved the call; the model answers plainly next round.
			return msg(`{"type":"text","text":"done"}`), nil
		},
	})
	// The second round's plain text answer is a normal, un-bailed conclusion: the host still
	// gets Bail=true here because that is how a host is told "hand the last response over as
	// is" — the model answered plainly, so there's nothing left to continue.
	if !res.Bail || res.Capped || len(sent) != 1 || res.Resolved != 1 || len(res.Rounds) != 2 {
		t.Fatalf("result %+v, sent %d", res, len(sent))
	}
	if !strings.Contains(string(sent[0]), "THE ORIGINAL") {
		t.Fatalf("follow-up lacks the resolved original: %s", sent[0])
	}
}

func TestDriveHitsTheRoundCapAndBails(t *testing.T) {
	st := store.NewMemory(store.Options{})
	st.Put("HASH", []byte("THE ORIGINAL"))
	sendCalls := 0
	res := Drive(DriveRequest{
		Turn: turn(st, msg(expandUse("tu1", "HASH")), Sinks{}),
		Send: func(body []byte) ([]byte, error) {
			sendCalls++
			// The model keeps calling expand forever: never a plain answer.
			return msg(expandUse("tu1", "HASH")), nil
		},
		MaxRounds: 2,
	})
	if !res.Bail || !res.Capped || sendCalls != 2 || len(res.Rounds) != 2 {
		t.Fatalf("result %+v, sendCalls %d", res, sendCalls)
	}
	if res.Body == nil {
		t.Fatal("Body must carry the capped round's raw bytes")
	}
}

func TestDriveBailsWithoutPanicWhenAggregateFails(t *testing.T) {
	st := store.NewMemory(store.Options{})
	st.Put("HASH", []byte("THE ORIGINAL"))
	sendCalls := 0
	res := Drive(DriveRequest{
		Turn: turn(st, msg(expandUse("tu1", "HASH")), Sinks{}),
		Send: func(body []byte) ([]byte, error) {
			sendCalls++
			// Raw bytes an SSE aggregator could not reconstruct into a message.
			return []byte("not a reconstructable event stream"), nil
		},
		Aggregate: func(wire string, raw []byte) ([]byte, bool) {
			return nil, false
		},
	})
	// An Aggregate failure bails like any other — but NOT via the round cap: Answer never ran
	// on this round at all, so Capped must stay false (the host's cap-only bookkeeping, e.g. a
	// leaked-search note, must not fire here).
	if !res.Bail || res.Capped || sendCalls != 1 || len(res.Rounds) != 1 {
		t.Fatalf("result %+v, sendCalls %d", res, sendCalls)
	}
	if res.Body == nil {
		t.Fatal("Body must carry the round's raw bytes even though they could not be aggregated")
	}
}

func TestDriveBailsWithoutPanicWhenSendFails(t *testing.T) {
	st := store.NewMemory(store.Options{})
	st.Put("HASH", []byte("THE ORIGINAL"))
	boom := errors.New("upstream boom")
	res := Drive(DriveRequest{
		Turn: turn(st, msg(expandUse("tu1", "HASH")), Sinks{}),
		Send: func(body []byte) ([]byte, error) {
			return nil, boom
		},
	})
	if !res.Bail || res.Capped {
		t.Fatalf("result %+v", res)
	}
}
