package proxy

import (
	"net/http"

	"github.com/rossoctl/context-guru/credmask"
)

// The generic masking, zeroing and id logic lives in the library package credmask, so the Cortex
// plugin host can share it (accountant#150 Track B). Only the host-coupled input selection stays
// here: which auth slots are held, the proxy's own-token scrub, and the server-held rule. See
// credmask.ID's doc comment for why that selection does not belong in the library.

// heldAuth is the caller's credential as the keep-alive holds it: only the auth slots, only after
// the proxy's own token has been scrubbed out of them, and masked. nil when the upstream injects a
// server-held key, because then there is nothing of the caller's to hold.
func heldAuth(up upstream, reqHeaders http.Header) []credmask.HeldHeader {
	if up.setKey != nil {
		return nil
	}
	slots := http.Header{}
	for _, name := range authHeaders {
		for _, v := range reqHeaders.Values(name) {
			slots.Add(name, v)
		}
	}
	scrubToken(slots)
	return credmask.MaskHeaders(slots)
}

// credKey is a per-process id for the credential a hold pings with (keepalive.Record.Cred): an
// HMAC over the FULL auth header values (credmask.ID). "" when the upstream injects a server-held
// key, because heldAuth holds nothing then. Unlike main's, the id carries no tenant prefix:
// package keepalive scopes it by the record's tenant itself.
func credKey(up upstream, reqHeaders http.Header) string {
	auth := heldAuth(up, reqHeaders)
	defer credmask.ZeroHeaders(auth)
	return credmask.ID(auth)
}
