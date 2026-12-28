// Package hostcheck classifies the fields of a host input struct — apply.Opts,
// keepalive.Options, keepalive.Record, keepalive.TouchInput, keepalive.SweepAtPingInput,
// lifecycle.Pre, lifecycle.Fin, lifecycle.ModeInput (and lifecycle.Request, which ModeInput's
// check covers field by field) — so a
// host that leaves one unset is told so, instead of getting a silent, degraded answer (#1796,
// split from #1616).
//
// Every field of one of those types gets exactly one Class: Required (every host that wants the
// field's feature must set it), Optional (a stated fallback applies), or ProxyOnly (only the
// proxy has a reason to set it; every other host's zero value is fine). A reflection test in each
// owning package (apply, keepalive, lifecycle) calls Registered against the real struct type, so
// a new field with no entry in the package's Registry fails CI — see Registered's doc.
package hostcheck

import (
	"fmt"
	"log/slog"
	"reflect"
	"sort"
)

// Kind is a host input field's classification.
type Kind int

const (
	// Required means every host that wants the field's feature must set it. Check reports it
	// when it is the zero value.
	Required Kind = iota
	// Optional means a documented fallback applies when the field is the zero value. Check never
	// reports it.
	Optional
	// ProxyOnly means only the proxy (or a host with the proxy's own concept) has a reason to set
	// the field. Check never reports it.
	ProxyOnly
)

func (k Kind) String() string {
	switch k {
	case Required:
		return "required"
	case Optional:
		return "optional"
	case ProxyOnly:
		return "proxy-only"
	default:
		return "unknown"
	}
}

// Class is one field's classification. Effect is required text: for Required, what happens when
// the field is left unset (the text Check reports). For Optional and ProxyOnly, why the class fits
// (the fallback, or the proxy-only reason).
type Class struct {
	Kind   Kind
	Effect string
}

// Registry maps a struct field's Go name to its Class. One Registry per owning type.
type Registry map[string]Class

// Unclassified returns the exported field names of t (a struct type, or a pointer to one) that
// reg has no entry for, in declaration order. A package's reflection test calls this on its own
// host-input types and fails when the result is non-empty, so a new field cannot ship without the
// author deciding its class.
func Unclassified(t reflect.Type, reg Registry) []string {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue // unexported: not a host input
		}
		if _, ok := reg[f.Name]; !ok {
			out = append(out, f.Name)
		}
	}
	return out
}

// Stale returns the names in reg that t has no field for — a Registry entry for a field that was
// renamed or removed. A package's reflection test calls this alongside Unclassified so a
// registry cannot silently drift from the struct it classifies.
func Stale(t reflect.Type, reg Registry) []string {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	have := map[string]bool{}
	if t.Kind() == reflect.Struct {
		for i := 0; i < t.NumField(); i++ {
			have[t.Field(i).Name] = true
		}
	}
	var out []string
	for name := range reg {
		if !have[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Check reports every Required field of v (a struct or a pointer to one) that is currently the
// zero value, each as "<field> unset: <effect>", in declaration order. v's type must be the one
// reg classifies; a field reg has no entry for is skipped (the reflection test is what catches
// that, not Check — Check must never panic on a host's real input at runtime).
func Check(v reflect.Value, reg Registry) []string {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil
	}
	t := v.Type()
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue
		}
		class, ok := reg[f.Name]
		if !ok || class.Kind != Required {
			continue
		}
		fv := v.Field(i)
		if !fv.IsZero() {
			continue
		}
		out = append(out, fmt.Sprintf("%s unset: %s", f.Name, class.Effect))
	}
	return out
}

// Warn logs one WARN naming label and the missing fields, when missing is non-empty. A host calls
// it once at start, with the type's Check result run against the input it wired, so a missing
// required field is a log line instead of a feature that silently never fires (#1796).
func Warn(label string, missing []string) {
	if len(missing) == 0 {
		return
	}
	slog.Warn("context-guru: a host input is missing a required field; the feature it reads degrades with no error",
		"type", label, "missing", missing)
}
