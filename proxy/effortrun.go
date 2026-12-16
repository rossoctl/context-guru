package proxy

import (
	"net/http"

	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/store"
)

// effortRun is the host's view of one request that carries an effort marker. The decisions are the
// library's (effortoffer.Run: the beta, the body without the marker, the refusal flag). The host keeps
// only the client's own headers, to send a retry without the beta, and the library's value.
type effortRun struct {
	*effortoffer.Run
	hdr http.Header // the client's own headers, from before the beta was added
}

// addBeta sets the beta on the request. The client's own headers stay in hdr for a retry.
func (e *effortRun) addBeta(r *http.Request) {
	r.Header.Set("Anthropic-Beta", e.BetaHeader(r.Header.Values("Anthropic-Beta")))
}

// retryRefused is effortoffer.RetryRefused with the host's own send: the retry carries the client's
// own headers, so it sends no beta.
func (e *effortRun) retryRefused(h *Handler, r *http.Request, up upstream, st store.Store, resp *http.Response, err error, body []byte) (*http.Response, error, []byte, bool) {
	return effortoffer.RetryRefused(resp, err, body, e.Refusal(st,
		func(b []byte) (*http.Response, error) { return h.doUpstream(e.request(r), up, b) }))
}

// request returns r with the client's own headers: the retry must not send the beta.
func (e *effortRun) request(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Header = e.hdr
	return r2
}
