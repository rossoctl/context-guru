// Package acadapter is the context-guru glue between context-guru's own call sites and the shared
// host runtime github.com/rossoctl/accountant/host (accountant#150, migration phase 5).
//
// The host module is deliberately generic: it names no host, no injector and no component
// (host/boundary_test.go, host/doc.go). context-guru's real call sites, by contrast, speak
// context-guru's own concepts: its operator prefix "context-guru.", its ChangeID namespace "cg:",
// its own expand and adjudicate injector tools, its primary-thread name (thread.Primary, "")
// and bifrost's ModelProvider. This package holds exactly the small, context-guru-specific
// conversions a future wiring step needs to swap a context-guru package for the matching host
// package, so that swap is mechanical.
//
// This package is LEAF glue. Nothing in context-guru imports it yet: the proxy, accwire, accrec,
// providerusage, respfacts and apply keep running on their own code (phase 5 item 1 adds the
// library; a later PR wires the proxy to it, phase 5 item 2, and deletes the moved code, item 3).
// It imports github.com/rossoctl/accountant, github.com/rossoctl/accountant/host/... and
// context-guru's own packages; none of those import it back.
//
// What each host package needed:
//
//   - host/wire: an Owner callback that names context-guru's expand/adjudicate injectors, plus
//     EnvelopeOps bound to context-guru's prefix and namespace. See wire.go.
//   - host/record: the primary-thread-to-"main" mapping (ThreadID, ThreadOf, PingKey), which depends
//     on context-guru's own thread identifiers and so cannot live in the generic package. See
//     thread.go.
//   - host/usage: a conversion between providerusage.Tiers and usage.Tiers that copies the five
//     counts, and to accountant.Usage. usage.Tiers also has Present; providerusage.Tiers has none, so
//     the conversion sets Present only for a nonzero count. The two parsers differ on a deferred
//     cache split (context-guru#1610) and on a malformed 1h split; usage_test.go pins both. See usage.go.
//   - host/providerfacts: a classifier from bifrost's ModelProvider to providerfacts.Provider (the
//     wire dialect), which is a context-guru/bifrost concept the generic table cannot read for
//     itself. See providerfacts.go.
//   - host/skip: NO adapter. context-guru's accrec.Rejected and accrec.ShouldCompute already match
//     skip.Rejected and skip.Reason's reason strings, so a caller can use skip directly. skip_test.go
//     proves it; there is no skip.go on purpose.
//   - host/snapshot: NO adapter here. context-guru's on-disk state format (accrec/state.go,
//     proxy/accountant_state.go) is incompatible with snapshot.Payload, and a one-time cold start on
//     the switch was already decided for the shared package. A context-guru legacy reader is out of
//     scope for this adapter-only PR; the proxy-wiring PR accepts the one-time cold start.
package acadapter
