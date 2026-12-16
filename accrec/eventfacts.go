package accrec

import (
	"time"

	"github.com/rossoctl/accountant/events"
)

// TimingIn carries the raw §6.4 instants a host's own per-request timing struct holds (see
// proxy/reqtiming.go's reqTiming, which this mirrors field-for-field; accrec never imports proxy,
// so the host converts its struct into this one at the call site).
type TimingIn struct {
	T0, LastReqByte, Forward, FirstByte, FirstToken, End time.Time
	Connect                                              time.Duration
	ConnectReused                                        bool
}

// RouteIn carries the §6.2/§6.3 host facts a request-path capture already has without a new
// timing-shaped seam (docs/accountant/events-integration-plan.md, Sub-plan C2). Tenant and
// Project are raw identifiers; the events module hashes them (never sent in clear).
type RouteIn struct {
	Tenant, Project           string
	Provider, ModelRequested  string
	ClientName, ClientVersion string
}

// BuildHostFacts fills events.HostFacts from what a request-path capture has today. Every field
// not listed here is left at its zero value, which the events module's own E4 rule ("absent is
// unknown", not "false" or "zero") treats as legitimately not-yet-known, not wrong data — this is
// a deliberately partial first fill. See docs/accountant/events-integration-plan.md, Sub-plan C,
// for what is not wired yet: route dialect/host-hash/params, resp.bytes/resp.blk.text/.thinking,
// the money figures cost.amount/.estimated/.source/.provenance/.currency/.refused, limits,
// cache-host, ops-host, the CG engine group and plugins. resp.error_kind is filled from
// resp.ErrorKind when it is not "" (Sub-plan C4); resp.stop_reason and resp.sse_buffered (Sub-plan
// C5) likewise. Body structure (Sub-plan C6), trigger (C6c/C6d), tool decls (C6d), per-section
// tokens (C7), resp.tool_use_by (C8) and tokens.output/.reasoning (C9) are filled by
// proxy/eventsemit.go's own caller, after this constructor returns, not here.
func BuildHostFacts(route RouteIn, resp ResponseIn, timing TimingIn) events.HostFacts {
	hf := events.HostFacts{
		Identity: events.IdentityFacts{
			TenantHash:  route.Tenant,
			ProjectHash: route.Project,
		},
		Route: events.RouteFacts{
			ClientName:     route.ClientName,
			ClientVersion:  route.ClientVersion,
			Provider:       route.Provider,
			ModelRequested: route.ModelRequested,
		},
		Timing: buildTimingFacts(timing),
		Response: events.ResponseFacts{
			Status:      resp.Status,
			SSEBuffered: resp.SSEBuffered,
		},
	}
	if resp.ErrorKind != "" {
		kind := resp.ErrorKind
		hf.Response.ErrorKind = &kind
	}
	if resp.StopReason != "" {
		reason := resp.StopReason
		hf.Response.StopReason = &reason
	}
	return hf
}

// buildTimingFacts maps reqTiming's raw instants onto events.md §6.4's exact anchor pairs:
// body_read_ms is t0 to the last request byte, pipeline_ms is the last request byte to the
// forward, ttfb_ms/first_token_ms/response_end_ms are each the forward to their own point, and
// total_ms is t0 to the last byte sent to the client. connect_ms is the dial+TLS duration itself,
// absent when the connection was pooled (reused).
func buildTimingFacts(t TimingIn) events.TimingFacts {
	tf := events.TimingFacts{
		BodyReadMS: msBetween(t.T0, t.LastReqByte),
		TotalMS:    msBetween(t.T0, t.End),
	}
	tf.PipelineMS = msPtr(t.LastReqByte, t.Forward)
	tf.TTFBMS = msPtr(t.Forward, t.FirstByte)
	tf.FirstTokenMS = msPtr(t.Forward, t.FirstToken)
	tf.ResponseEndMS = msPtr(t.Forward, t.End)
	if !t.ConnectReused && t.Connect > 0 {
		ms := int(t.Connect.Milliseconds())
		tf.ConnectMS = &ms
	}
	return tf
}

// msBetween is body_read_ms/total_ms: always reported, 0 when a point is missing rather than
// absent (events.md §6.4 marks both as a plain int, not int?).
func msBetween(from, to time.Time) int {
	if from.IsZero() || to.IsZero() {
		return 0
	}
	return int(to.Sub(from).Milliseconds())
}

// msPtr is every other §6.4 duration: nil (absent) when either point is missing, for example
// pipeline_ms on a denied request that was never forwarded.
func msPtr(from, to time.Time) *int {
	if from.IsZero() || to.IsZero() {
		return nil
	}
	ms := int(to.Sub(from).Milliseconds())
	return &ms
}
