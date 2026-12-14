package accrec

import (
	"testing"
	"time"
)

func TestBuildHostFactsFillsIdentityRouteAndResponse(t *testing.T) {
	got := BuildHostFacts(RouteIn{
		Tenant: "acme", Project: "proj1",
		Provider: "anthropic", ModelRequested: "claude-3",
		ClientName: "claude-code", ClientVersion: "2.1.0",
	}, ResponseIn{Status: 200}, TimingIn{})

	if got.Identity.TenantHash != "acme" || got.Identity.ProjectHash != "proj1" {
		t.Errorf("Identity = %+v, want Tenant/Project passed through raw", got.Identity)
	}
	if got.Route.Provider != "anthropic" || got.Route.ModelRequested != "claude-3" ||
		got.Route.ClientName != "claude-code" || got.Route.ClientVersion != "2.1.0" {
		t.Errorf("Route = %+v, want the given provider/model/client fields", got.Route)
	}
	if got.Response.Status != 200 {
		t.Errorf("Response.Status = %d, want 200", got.Response.Status)
	}
	if got.Response.ErrorKind != nil {
		t.Errorf("Response.ErrorKind = %q, want nil (absent, E4) when no failure is known", *got.Response.ErrorKind)
	}
}

func TestBuildHostFactsSetsErrorKindWhenKnown(t *testing.T) {
	got := BuildHostFacts(RouteIn{}, ResponseIn{Status: 502, ErrorKind: "upstream_refused"}, TimingIn{})
	if got.Response.ErrorKind == nil || *got.Response.ErrorKind != "upstream_refused" {
		t.Errorf("Response.ErrorKind = %v, want upstream_refused", got.Response.ErrorKind)
	}
}

func TestBuildHostFactsSetsStopReasonWhenKnown(t *testing.T) {
	got := BuildHostFacts(RouteIn{}, ResponseIn{Status: 200, StopReason: "end_turn"}, TimingIn{})
	if got.Response.StopReason == nil || *got.Response.StopReason != "end_turn" {
		t.Errorf("Response.StopReason = %v, want end_turn", got.Response.StopReason)
	}
}

func TestBuildHostFactsStopReasonAbsentWhenEmpty(t *testing.T) {
	got := BuildHostFacts(RouteIn{}, ResponseIn{Status: 200}, TimingIn{})
	if got.Response.StopReason != nil {
		t.Errorf("Response.StopReason = %q, want nil (absent, E4)", *got.Response.StopReason)
	}
}

func TestBuildHostFactsPassesThroughSSEBuffered(t *testing.T) {
	yes := true
	got := BuildHostFacts(RouteIn{}, ResponseIn{Status: 200, SSEBuffered: &yes}, TimingIn{})
	if got.Response.SSEBuffered == nil || !*got.Response.SSEBuffered {
		t.Errorf("Response.SSEBuffered = %v, want true", got.Response.SSEBuffered)
	}
	got = BuildHostFacts(RouteIn{}, ResponseIn{Status: 200}, TimingIn{})
	if got.Response.SSEBuffered != nil {
		t.Errorf("Response.SSEBuffered = %v, want nil (never streamed)", got.Response.SSEBuffered)
	}
}

func TestBuildTimingFactsAnchorPairs(t *testing.T) {
	base := time.UnixMilli(1_000_000)
	timing := TimingIn{
		T0:          base,
		LastReqByte: base.Add(10 * time.Millisecond),
		Forward:     base.Add(15 * time.Millisecond),
		FirstByte:   base.Add(50 * time.Millisecond),
		FirstToken:  base.Add(60 * time.Millisecond),
		End:         base.Add(100 * time.Millisecond),
		Connect:     20 * time.Millisecond,
	}
	got := buildTimingFacts(timing)

	if got.BodyReadMS != 10 {
		t.Errorf("BodyReadMS = %d, want 10 (t0 to last request byte)", got.BodyReadMS)
	}
	if got.TotalMS != 100 {
		t.Errorf("TotalMS = %d, want 100 (t0 to end)", got.TotalMS)
	}
	if got.PipelineMS == nil || *got.PipelineMS != 5 {
		t.Errorf("PipelineMS = %v, want 5 (last request byte to forward)", got.PipelineMS)
	}
	if got.TTFBMS == nil || *got.TTFBMS != 35 {
		t.Errorf("TTFBMS = %v, want 35 (forward to first byte)", got.TTFBMS)
	}
	if got.FirstTokenMS == nil || *got.FirstTokenMS != 45 {
		t.Errorf("FirstTokenMS = %v, want 45 (forward to first token)", got.FirstTokenMS)
	}
	if got.ResponseEndMS == nil || *got.ResponseEndMS != 85 {
		t.Errorf("ResponseEndMS = %v, want 85 (forward to end)", got.ResponseEndMS)
	}
	if got.ConnectMS == nil || *got.ConnectMS != 20 {
		t.Errorf("ConnectMS = %v, want 20", got.ConnectMS)
	}
}

func TestBuildTimingFactsConnectAbsentWhenReused(t *testing.T) {
	got := buildTimingFacts(TimingIn{Connect: 20 * time.Millisecond, ConnectReused: true})
	if got.ConnectMS != nil {
		t.Errorf("ConnectMS = %v, want nil (pooled connection, §6.4: absent when reused)", got.ConnectMS)
	}
}

func TestBuildTimingFactsOptionalFieldsAbsentWhenPointsMissing(t *testing.T) {
	// A denied request never forwarded: no pipeline/connect/ttfb/first-token/response-end point
	// exists, only t0 and end (the proxy still finishes the response itself).
	base := time.UnixMilli(1_000_000)
	got := buildTimingFacts(TimingIn{T0: base, End: base.Add(5 * time.Millisecond)})

	if got.PipelineMS != nil {
		t.Errorf("PipelineMS = %v, want nil (never forwarded)", got.PipelineMS)
	}
	if got.TTFBMS != nil {
		t.Errorf("TTFBMS = %v, want nil (no forward point)", got.TTFBMS)
	}
	if got.FirstTokenMS != nil {
		t.Errorf("FirstTokenMS = %v, want nil (no forward point)", got.FirstTokenMS)
	}
	if got.ResponseEndMS != nil {
		t.Errorf("ResponseEndMS = %v, want nil (no forward point)", got.ResponseEndMS)
	}
	if got.ConnectMS != nil {
		t.Errorf("ConnectMS = %v, want nil (zero duration)", got.ConnectMS)
	}
	if got.BodyReadMS != 0 {
		t.Errorf("BodyReadMS = %d, want 0 (no last-request-byte point; §6.4 keeps this mandatory, 0 not nil)", got.BodyReadMS)
	}
	if got.TotalMS != 5 {
		t.Errorf("TotalMS = %d, want 5 (t0 to end)", got.TotalMS)
	}
}
