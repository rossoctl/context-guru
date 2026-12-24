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

func TestBilledElsewhereCallback(t *testing.T) {
	ReportBilledElsewhereUnbooked(context.Background(), PrefixUsage{Fresh: 1})

	var got PrefixUsage
	calls := 0
	ctx := WithBilledElsewhereCallback(context.Background(), func(_ context.Context, usage PrefixUsage) {
		calls++
		got = usage
	})
	ctx = WithBilledElsewhere(ctx)
	type k struct{}
	ctx = context.WithValue(ctx, k{}, 1)

	want := PrefixUsage{CacheRead: 19595, Fresh: 40, Output: 90}
	ReportBilledElsewhereUnbooked(ctx, want)
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if got != want {
		t.Fatalf("got = %+v, want %+v", got, want)
	}
}
