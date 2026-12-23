package eventsexport

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
)

type captureExporter struct {
	mu   sync.Mutex
	recs []sdklog.Record
}

func (c *captureExporter) Export(_ context.Context, recs []sdklog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range recs {
		c.recs = append(c.recs, r.Clone())
	}
	return nil
}
func (*captureExporter) Shutdown(context.Context) error   { return nil }
func (*captureExporter) ForceFlush(context.Context) error { return nil }

// A real accountant.request record carries more than the SDK's default 128 attributes. The ones
// past the 128th (cg.ka.*, cg.expand.*) must still be exported.
func TestLoggerProviderKeepsEveryAttribute(t *testing.T) {
	exp := &captureExporter{}
	lp := newLoggerProvider(resource.Empty(), sdklog.NewSimpleProcessor(exp))
	defer func() { _ = lp.Shutdown(context.Background()) }()

	const n = 200
	var rec log.Record
	for i := 0; i < n; i++ {
		rec.AddAttributes(attribute.Int(fmt.Sprintf("a%03d", i), i))
	}
	rec.AddAttributes(attribute.Bool("cg.ka.held", true))
	lp.Logger("test").Emit(context.Background(), rec)

	if len(exp.recs) != 1 {
		t.Fatalf("exported %d records, want 1", len(exp.recs))
	}
	got := exp.recs[0]
	if got.AttributesLen() != n+1 || got.DroppedAttributes() != 0 {
		t.Fatalf("attributes = %d, dropped = %d; want %d and 0", got.AttributesLen(), got.DroppedAttributes(), n+1)
	}
	found := false
	got.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == "cg.ka.held" {
			found = true
		}
		return true
	})
	if !found {
		t.Fatal("cg.ka.held, the last attribute, was dropped")
	}
}
