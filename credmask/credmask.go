// Package credmask masks a caller's credential while a host holds it in memory between requests
// (keep-alive, and the cheap-model refs that async work keeps), and builds a per-process id for a
// held credential. It is a library package: a host (the proxy, the Cortex plugin) imports it; it
// never imports a host. imports_test.go enforces that.
//
// Be precise about what the mask buys: a heap or core dump, a crash report, a `/proc/<pid>/mem`
// read or a stray `strings` over a snapshot yields masked bytes instead of a working key — the
// accidental-capture class, the realistic one. It does NOT stop an attacker with code execution in
// this process: the key is in the same address space. It is obfuscation at rest, not encryption.
//
// The package is generic: it never reads an auth-header name, a server-held key or any other host
// concept. Which header values a host masks, holds and feeds to ID is the host's own choice.
// Credential custody is each host's own business, which is why this logic was host-specific until
// it became shared code.
package credmask

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
)

// maskKey keys the XOR mask: random per process, in memory only, never logged or stored.
var maskKey = func() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("credmask: no entropy for the credential mask: " + err.Error())
	}
	return b
}()

// Mask masks or unmasks a buffer in place — XOR is its own inverse, so one function does both.
func Mask(b []byte) {
	for i := range b {
		b[i] ^= maskKey[i%len(maskKey)]
	}
}

// Zero overwrites a buffer. Dropping the reference is not enough: the bytes sit in the heap until a
// collection that may never come, and a dump taken in between still has them.
func Zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// HeldHeader is one header value held masked. The Name is not a secret; the Val is.
type HeldHeader struct {
	Name string
	Val  []byte
}

// Clone returns a copy whose value can be zeroized without touching the original.
func (h HeldHeader) Clone() HeldHeader {
	return HeldHeader{Name: h.Name, Val: append([]byte(nil), h.Val...)}
}

// MaskHeaders captures every value in hs, masked.
func MaskHeaders(hs http.Header) []HeldHeader {
	var out []HeldHeader
	for name, vs := range hs {
		for _, v := range vs {
			b := []byte(v)
			Mask(b)
			out = append(out, HeldHeader{Name: name, Val: b})
		}
	}
	return out
}

// ZeroHeaders overwrites every held value.
func ZeroHeaders(hs []HeldHeader) {
	for _, h := range hs {
		Zero(h.Val)
	}
}

// idKey keys ID's HMAC: random per process, in memory only, never logged or stored.
var idKey = func() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("credmask: no entropy for the credential id key: " + err.Error())
	}
	return b
}()

// ID is a per-process, opaque id for a held credential: an HMAC-SHA256 (idKey) over the held header
// values, each as `Name\x00Val`, sorted and joined with `\x01`, truncated to 16 bytes, hex. The
// values are hashed in their masked form (Mask is a bijection), so two sets collide only if they
// are the same set, and no plaintext copy is made. ID returns "" when held is empty.
//
// ID is pure: it hashes whatever it is given and never looks at a host concept. The decision of
// WHICH header values go into held — and when that set is empty — is the host's, by design. This
// keeps the one real behavior difference between the two hosts out of the shared code:
//
//   - The proxy host (proxy/credmask.go heldAuth) feeds the caller's auth slots only, with the
//     proxy's own token scrubbed out, and feeds nothing (so ID is "") when the upstream injects a
//     server-held key, because then there is nothing of the caller's to hold.
//   - The Cortex plugin host feeds the caller's auth slots too, but gives "" only when the request
//     carries no auth header at all; it pings with the caller's own credential, so it keeps an id
//     even for a server-held route.
//
// Neither rule belongs in this package. A host keeps its own input selection as a thin wrapper
// around ID. The Cortex plugin's own migration (accountant#150 Track B2) decides whether to keep
// its current server-held rule; this package imposes no choice on it.
func ID(held []HeldHeader) string {
	if len(held) == 0 {
		return ""
	}
	parts := make([]string, 0, len(held))
	for _, h := range held {
		parts = append(parts, h.Name+"\x00"+string(h.Val))
	}
	sort.Strings(parts)
	m := hmac.New(sha256.New, idKey)
	m.Write([]byte(strings.Join(parts, "\x01")))
	return hex.EncodeToString(m.Sum(nil)[:16])
}
