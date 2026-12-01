package components

import (
	"context"
	"testing"
)

func TestBilledElsewhereMark(t *testing.T) {
	if BilledElsewhere(context.Background()) {
		t.Fatal("a plain context carries the mark")
	}
	ctx := WithBilledElsewhere(context.Background())
	if !BilledElsewhere(ctx) {
		t.Fatal("the marked context does not carry the mark")
	}
	type k struct{}
	if !BilledElsewhere(context.WithValue(ctx, k{}, 1)) {
		t.Fatal("a child context lost the mark")
	}
}
