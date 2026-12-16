package credmask

import (
	"bytes"
	"net/http"
	"testing"
)

const fakeSecret = "sk-test-SECRET-123"

// MaskHeaders output differs from the plaintext and unmasks back to it; ZeroHeaders wipes it.
func TestMaskHeadersMasksAndUnmasks(t *testing.T) {
	h := http.Header{"Authorization": {"Bearer " + fakeSecret}}
	held := MaskHeaders(h)
	if len(held) != 1 {
		t.Fatalf("want 1 held header, got %d", len(held))
	}
	if bytes.Contains(held[0].Val, []byte(fakeSecret)) || string(held[0].Val) == "Bearer "+fakeSecret {
		t.Fatal("the held value is still plaintext")
	}
	c := held[0].Clone()
	Mask(c.Val) // XOR twice gives the plaintext back
	if string(c.Val) != "Bearer "+fakeSecret {
		t.Errorf("unmask gave %q", c.Val)
	}
	ZeroHeaders([]HeldHeader{c})
	if !bytes.Equal(c.Val, make([]byte, len(c.Val))) {
		t.Error("ZeroHeaders left bytes behind")
	}
}

// Clone copies the value, so zeroing the copy does not touch the original.
func TestCloneIsIndependent(t *testing.T) {
	orig := HeldHeader{Name: "Authorization", Val: []byte("masked")}
	c := orig.Clone()
	Zero(c.Val)
	if string(orig.Val) != "masked" {
		t.Errorf("zeroing the clone changed the original to %q", orig.Val)
	}
}

// Mask is its own inverse and Zero wipes.
func TestMaskZero(t *testing.T) {
	b := []byte("Bearer " + fakeSecret)
	Mask(b)
	if string(b) == "Bearer "+fakeSecret {
		t.Fatal("Mask left the plaintext")
	}
	Mask(b)
	if string(b) != "Bearer "+fakeSecret {
		t.Errorf("Mask twice gave %q", b)
	}
	Zero(b)
	if !bytes.Equal(b, make([]byte, len(b))) {
		t.Error("Zero left bytes behind")
	}
}

// ID is "" for an empty set, stable for the same set, order-independent, and different for a
// different credential.
func TestID(t *testing.T) {
	if got := ID(nil); got != "" {
		t.Errorf("ID(nil) = %q, want \"\"", got)
	}
	if got := ID([]HeldHeader{}); got != "" {
		t.Errorf("ID(empty) = %q, want \"\"", got)
	}

	set := func() []HeldHeader {
		return MaskHeaders(http.Header{
			"Authorization": {"Bearer " + fakeSecret},
			"X-Api-Key":     {fakeSecret},
		})
	}
	a := ID(set())
	if a == "" {
		t.Fatal("ID of a non-empty set is empty")
	}
	if b := ID(set()); a != b {
		t.Errorf("ID is not stable: %q vs %q", a, b)
	}

	// Reversed input order gives the same id (parts are sorted).
	rev := MaskHeaders(http.Header{"X-Api-Key": {fakeSecret}, "Authorization": {"Bearer " + fakeSecret}})
	if got := ID(rev); got != a {
		t.Errorf("ID depends on header order: %q vs %q", got, a)
	}

	// A different credential gives a different id.
	other := ID(MaskHeaders(http.Header{"Authorization": {"Bearer other-key"}}))
	if other == a {
		t.Error("ID collided for different credentials")
	}
}
