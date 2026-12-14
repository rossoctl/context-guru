package accrec

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

// wrapURL wraps err the way http.Client.Do returns it, so each case is checked through the real
// wrapper chain (*url.Error, then *net.OpError).
func wrapURL(err error) error {
	return &url.Error{Op: "Post", URL: "https://upstream.example/v1/messages", Err: &net.OpError{Op: "dial", Net: "tcp", Err: err}}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestUpstreamErrorKind(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		clientGone bool
		want       string
	}{
		{"nil", nil, false, ""},
		{"client gone", fmt.Errorf("round: %w", context.Canceled), true, "client_canceled"},
		{"host cancel", fmt.Errorf("round: %w", context.Canceled), false, "upstream_timeout"},
		{"dns", wrapURL(&net.DNSError{Err: "no such host", Name: "upstream.example"}), false, "upstream_dns"},
		{"refused", wrapURL(os.NewSyscallError("connect", syscall.ECONNREFUSED)), false, "upstream_refused"},
		{"tls", wrapURL(x509.UnknownAuthorityError{}), false, "upstream_tls"},
		{"deadline", wrapURL(context.DeadlineExceeded), false, "upstream_timeout"},
		{"net timeout", wrapURL(timeoutErr{}), false, "upstream_timeout"},
		{"other", errors.New("boom"), false, "upstream_error"},
		// A transport cause wins over clientGone: round-1 review on #1710 (reviewer 1) noted the
		// original order hid the real failure behind client_canceled when both were true.
		{"transport wins over client gone", wrapURL(os.NewSyscallError("connect", syscall.ECONNREFUSED)), true, "upstream_refused"},
	}
	for _, c := range cases {
		if got := UpstreamErrorKind(c.err, c.clientGone); got != c.want {
			t.Errorf("%s: UpstreamErrorKind = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestStatusErrorKind(t *testing.T) {
	for status, want := range map[int]string{200: "", 400: "", 429: "rate_limited", 500: "", 529: "overloaded"} {
		if got := StatusErrorKind(status); got != want {
			t.Errorf("StatusErrorKind(%d) = %q, want %q", status, got, want)
		}
	}
}
