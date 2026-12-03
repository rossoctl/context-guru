package eventsexport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// This file is an OTLP/HTTP exporter for logs that sends JSON. The standard exporter
// (go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp) sends protobuf, and its generated
// types link gRPC and protobuf (+11.5 MB), which the default build must not (see
// proxyapp/depguard_test.go). It is the same reason the metrics push ships its own JSON exporter
// (proxyapp/metricspush/otlpjson.go); this file is the logs counterpart. It uses the standard library
// plus the logs SDK types only, which link neither gRPC nor protobuf.
//
// The rules of OTLP/JSON that matter here:
//   - a 64-bit integer is a decimal string ("12"), not a number;
//   - a time is Unix nanoseconds, also as a decimal string;
//   - field names are lowerCamelCase;
//   - an attribute value is an object with one key: stringValue, intValue, doubleValue or boolValue.

const exportTimeout = 10 * time.Second

// jsonLogExporter implements sdklog.Exporter: it encodes a batch of records to OTLP/JSON and POSTs
// them to the collector's /v1/logs path.
type jsonLogExporter struct {
	url    string
	token  string
	client *http.Client
	closed atomic.Bool
}

// newJSONLogExporter builds the exporter for a collector base URL (the /v1/logs path is appended).
func newJSONLogExporter(baseURL, token string, timeout time.Duration) *jsonLogExporter {
	return &jsonLogExporter{
		url:    baseURL + "/v1/logs",
		token:  token,
		client: &http.Client{Timeout: timeout},
	}
}

func (e *jsonLogExporter) ForceFlush(context.Context) error { return nil }

func (e *jsonLogExporter) Shutdown(context.Context) error {
	e.closed.Store(true)
	e.client.CloseIdleConnections()
	return nil
}

// Export encodes the records and sends them once. The SDK's batch processor owns the queue and the
// schedule, so there is no retry loop here: an error is reported to the registered error handler.
func (e *jsonLogExporter) Export(ctx context.Context, records []sdklog.Record) error {
	if e.closed.Load() {
		return sdklog.ErrExporterShutdown
	}
	if len(records) == 0 {
		return nil
	}
	body, err := json.Marshal(encodeLogs(records))
	if err != nil {
		return fmt.Errorf("otlp json logs: encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16)) // drain a little so the connection can be reused
	return fmt.Errorf("otlp json logs: collector answered status %d: %s", resp.StatusCode, snippet)
}

var _ sdklog.Exporter = (*jsonLogExporter)(nil)

// --- OTLP/JSON shapes (only the fields we send) ---

type jLogsRequest struct {
	ResourceLogs []jResourceLogs `json:"resourceLogs"`
}

type jResourceLogs struct {
	Resource  jResource    `json:"resource"`
	ScopeLogs []jScopeLogs `json:"scopeLogs"`
}

type jResource struct {
	Attributes []jKV `json:"attributes,omitempty"`
}

type jScopeLogs struct {
	Scope      jScope       `json:"scope"`
	LogRecords []jLogRecord `json:"logRecords"`
}

type jScope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type jLogRecord struct {
	TimeUnixNano         string `json:"timeUnixNano,omitempty"`
	ObservedTimeUnixNano string `json:"observedTimeUnixNano,omitempty"`
	SeverityNumber       int    `json:"severityNumber,omitempty"`
	SeverityText         string `json:"severityText,omitempty"`
	// EventName is the OTLP log record event_name (the §6 event name the Emitter sets). A collector
	// that predates the field ignores it.
	EventName  string `json:"eventName,omitempty"`
	Body       *jAny  `json:"body,omitempty"`
	Attributes []jKV  `json:"attributes,omitempty"`
}

type jKV struct {
	Key   string `json:"key"`
	Value jAny   `json:"value"`
}

type jAny struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
}

// encodeLogs groups the batch by resource and scope and builds the OTLP/JSON request. Every record
// this package sends shares one resource and one scope (the provider has one of each), so the grouping
// collapses to a single resourceLogs/scopeLogs in practice; it is written generally so a stray scope
// or resource is never dropped.
func encodeLogs(records []sdklog.Record) jLogsRequest {
	// Preserve first-seen order for both resources and scopes, so the output is deterministic.
	type scopeBucket struct {
		scope   jScope
		records []jLogRecord
	}
	type resBucket struct {
		res    jResource
		scopes []*scopeBucket
		byName map[string]*scopeBucket
	}
	var order []*resBucket
	resIndex := map[string]*resBucket{}
	resKey := func(r sdklog.Record) string {
		// A stable key from the resource's attributes; the provider has one resource, so this is a
		// single bucket in practice.
		res := r.Resource()
		if res == nil {
			return ""
		}
		return res.Encoded(attribute.DefaultEncoder())
	}
	for i := range records {
		r := records[i]
		rk := resKey(r)
		rb := resIndex[rk]
		if rb == nil {
			rb = &resBucket{res: jResource{Attributes: resourceKVs(r)}, byName: map[string]*scopeBucket{}}
			resIndex[rk] = rb
			order = append(order, rb)
		}
		sc := r.InstrumentationScope()
		sk := sc.Name + "\x00" + sc.Version
		sb := rb.byName[sk]
		if sb == nil {
			sb = &scopeBucket{scope: jScope{Name: sc.Name, Version: sc.Version}}
			rb.byName[sk] = sb
			rb.scopes = append(rb.scopes, sb)
		}
		sb.records = append(sb.records, encodeRecord(r))
	}
	out := jLogsRequest{}
	for _, rb := range order {
		rl := jResourceLogs{Resource: rb.res}
		for _, sb := range rb.scopes {
			rl.ScopeLogs = append(rl.ScopeLogs, jScopeLogs{Scope: sb.scope, LogRecords: sb.records})
		}
		out.ResourceLogs = append(out.ResourceLogs, rl)
	}
	return out
}

func encodeRecord(r sdklog.Record) jLogRecord {
	rec := jLogRecord{
		TimeUnixNano:         nanos(r.Timestamp()),
		ObservedTimeUnixNano: nanos(r.ObservedTimestamp()),
		SeverityNumber:       int(r.Severity()),
		SeverityText:         r.SeverityText(),
		EventName:            r.EventName(),
	}
	if b := r.Body(); b.Type() != attribute.INVALID {
		v := anyValue(b)
		rec.Body = &v
	}
	attrs := make([]jKV, 0, r.AttributesLen())
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		attrs = append(attrs, jKV{Key: string(kv.Key), Value: anyValue(kv.Value)})
		return true
	})
	rec.Attributes = attrs
	return rec
}

func resourceKVs(r sdklog.Record) []jKV {
	res := r.Resource()
	if res == nil {
		return nil
	}
	return iterKVs(res.Iter())
}

func iterKVs(it attribute.Iterator) []jKV {
	var out []jKV
	for it.Next() {
		a := it.Attribute()
		out = append(out, jKV{Key: string(a.Key), Value: anyValue(a.Value)})
	}
	return out
}

func anyValue(v attribute.Value) jAny {
	switch v.Type() {
	case attribute.BOOL:
		b := v.AsBool()
		return jAny{BoolValue: &b}
	case attribute.INT64:
		s := strconv.FormatInt(v.AsInt64(), 10)
		return jAny{IntValue: &s}
	case attribute.FLOAT64:
		f := finite(v.AsFloat64())
		return jAny{DoubleValue: &f}
	}
	s := v.Emit() // strings, and the slice types as their text form
	return jAny{StringValue: &s}
}

// nanos gives a time as Unix nanoseconds in a decimal string. A zero time is left out.
func nanos(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return strconv.FormatInt(t.UnixNano(), 10)
}

// finite keeps NaN and infinity out of the JSON, which cannot carry them.
func finite(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}
