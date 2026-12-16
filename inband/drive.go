package inband

// Drive runs the round-cap/bail continuation loop that answers a turn and, as long as the
// answer asks for a follow-up, resends it and answers again. It is the host-agnostic half of
// the loop: the host decides HOW to send a request and HOW to turn a raw upstream response into
// the message Answer reasons over (DriveRequest.Send and DriveRequest.Aggregate); this package
// decides WHETHER to send another one and WHEN to give up.
//
// Round 0 is already answered by the time Drive runs: DriveRequest.Turn carries it, with Msg
// already the first response, aggregated if that round was an event stream. Drive calls Answer
// on it, and on every later round in turn, until a round's Result carries no follow-up, bails,
// or the round cap is spent.
//
// A round's raw response is fetched (via Send) BEFORE the cap is checked, exactly as a host's
// own inline loop would do it: the capped round's bytes are what a caller still needs to hand
// back to its client (DriveResult.Body), even though that round's Result never gets computed
// (Answer never runs on a round the cap already spent).
type DriveRequest struct {
	Turn
	// Send resends a follow-up request body upstream and returns the raw response bytes (or an
	// error). An error here is terminal: Drive stops and reports Bail, keeping the last
	// successfully-sent round's Body. The host decides what an error means for its own
	// transport (a 502, a terminated stream, or a request the host already answered itself —
	// the host folds any of those into one error return here).
	Send func(body []byte) (raw []byte, err error)
	// Aggregate turns one round's raw response into the Msg Answer reads. Nil means raw IS the
	// message already (the host's own transport never needs reconstruction, or the round wasn't
	// an event stream). A false ok means the raw bytes could not be reconstructed into a message
	// (an aggregation failure) — Drive stops and reports Bail, same as a Send error.
	Aggregate func(wire string, raw []byte) (msg []byte, ok bool)
	// MaxRounds caps the number of rounds Answer gets to run on. 0 means MaxExpandRounds.
	MaxRounds int
}

// DriveResult is the outcome of the whole continuation loop, plus every round's own Result so
// the host can still do its own per-round accounting (searches, strays, expand counts) exactly
// as if it had called Answer itself in its own loop.
type DriveResult struct {
	// Body is the last round's raw response bytes: round 0's for a one-round answer, or the
	// most recent Send's for a loop that ran longer. Nil when Drive never ran a round of its
	// own (round 0 already decided), in which case the host's own round-0 bytes are reused.
	Body []byte
	// Rounds holds one inband.Result per round Answer actually ran on, in order. Its length is
	// at most MaxRounds; it is one short of the number of Sends in the round-cap case (the
	// capped round's bytes come back in Body, but Answer never ran on them).
	Rounds []Result
	// Bail: the loop ended without an answer, for any reason — Answer itself said so, a Send or
	// Aggregate failed, or the round cap was spent. The host hands its last response over
	// unchanged, exactly as on an Answer-level bail.
	Bail bool
	// Capped is true when Bail is true because the round cap was spent, specifically — as
	// opposed to Answer declining, or an Aggregate failure. The host's own round-cap-only
	// bookkeeping (for example, a leaked-search note) reads this.
	Capped bool
	// Resolved is the sum of every round's Result.Resolved.
	Resolved int
}

// Drive runs the continuation loop described above.
func Drive(req DriveRequest) DriveResult {
	max := req.MaxRounds
	if max <= 0 {
		max = MaxExpandRounds
	}
	turn := req.Turn
	var out DriveResult

	result := Answer(turn)
	out.Rounds = append(out.Rounds, result)
	out.Resolved += result.Resolved

	round := 0
	for !result.Bail && result.Next != nil {
		round++
		raw, err := req.Send(result.Next)
		if err != nil {
			out.Bail = true
			return out
		}
		out.Body = raw
		if round >= max {
			out.Bail, out.Capped = true, true
			return out
		}
		msg := raw
		if req.Aggregate != nil {
			m, ok := req.Aggregate(turn.Wire, raw)
			if !ok {
				out.Bail = true
				return out
			}
			msg = m
		}
		turn.Msg, turn.Body = msg, result.Next
		result = Answer(turn)
		out.Rounds = append(out.Rounds, result)
		out.Resolved += result.Resolved
	}
	out.Bail = result.Bail
	return out
}
