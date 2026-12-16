package accrec

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"syscall"
)

// ResponseIn carries the §6.6 Response facts a host knows when the request ends: the status sent
// to the client, resp.error_kind when the request failed, resp.stop_reason (Sub-plan C5), and
// resp.sse_buffered. ErrorKind/StopReason are "" when not known; SSEBuffered is nil when the
// request was never streamed, or when the dashboard is off (observeSSE runs on the dashboard
// capture alone, so the dashboard-off path never learns it, even for a streamed request). The
// events module then writes no attribute for any of them (E4: absent is unknown).
type ResponseIn struct {
	Status      int
	ErrorKind   string
	StopReason  string
	SSEBuffered *bool
}

// UpstreamErrorKind classifies the error of an upstream call that got no response into
// resp.error_kind. It never returns the error text (§6.6: "Never the error text"). It returns "" for
// a nil error. A failure that none of the cases names is "upstream_error".
//
// clientGone is the host's own answer to "did the client's request context end?". A host can
// cancel an upstream call itself (for example a watchdog for a silent upstream), so a
// context.Canceled alone does not prove the client left: without clientGone it is the host's own
// deadline, upstream_timeout. A transport cause (DNS, TLS, the connection refused) wins over
// clientGone: it names the real failure, and the client leaving at the same moment does not change
// what actually went wrong.
func UpstreamErrorKind(err error, clientGone bool) string {
	if err == nil {
		return ""
	}
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	var recErr tls.RecordHeaderError
	var netErr net.Error
	switch {
	case errors.As(err, &dnsErr):
		return "upstream_dns"
	case errors.As(err, &certErr), errors.As(err, &hostErr), errors.As(err, &authErr),
		errors.As(err, &invalidErr), errors.As(err, &recErr):
		return "upstream_tls"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "upstream_refused"
	case clientGone:
		return "client_canceled"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return "upstream_timeout"
	default:
		return "upstream_error"
	}
}

// StatusErrorKind maps an upstream answer's status to resp.error_kind, for the two statuses §6.6
// names: 429 is rate_limited, 529 (the provider's overloaded answer) is overloaded. Every other
// status returns "": resp.status already carries it, and a guess would break E4.
func StatusErrorKind(status int) string {
	switch status {
	case 429:
		return "rate_limited"
	case 529:
		return "overloaded"
	default:
		return ""
	}
}
