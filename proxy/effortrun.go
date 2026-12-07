package proxy

import (
	"net/http"

	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/store"
)

// effortRun is the host's view of one request that carries an effort marker. The decisions are the
// library's (effortoffer.Apply, effortoffer.RetryRefused). The host keeps the facts it needs to
// send a retry and to log.
type effortRun struct {
	res    effortoffer.Result
	before []byte      // the body from before the marker
	key    string      // thread.Key of the request
	hdr    http.Header // the client's own headers, from before the beta was added
}

// retryRefused is effortoffer.RetryRefused with the host's own send: the retry carries the client's
// own headers, so it sends no beta.
func (e *effortRun) retryRefused(h *Handler, r *http.Request, up upstream, st store.Store, resp *http.Response, err error, body []byte) (*http.Response, error, []byte, bool) {
	return effortoffer.RetryRefused(resp, err, body, effortoffer.Refusal{
		Before: e.before, Res: e.res, Store: st, ThreadKey: e.key,
		Do: func(b []byte) (*http.Response, error) { return h.doUpstream(e.request(r), up, b) },
	})
}

// retract takes this request's markers out of the totals: the body that went upstream has none.
func (e *effortRun) retract() { effortoffer.Retract(e.res) }

// request returns r with the client's own headers: the retry must not send the beta.
func (e *effortRun) request(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Header = e.hdr
	return r2
}
