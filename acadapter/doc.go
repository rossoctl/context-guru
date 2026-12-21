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
// This package is LEAF glue. It imports github.com/rossoctl/accountant, github.com/rossoctl/
// accountant/host/... and context-guru's own packages; none of those import it back.
// context-guru#1599 Part 1 (accountant#150 phase 5 item 2) wired accrec (EnvelopeOps) and
// respfacts (usage parsing) onto it; accwire, providerusage and apply still keep their own code,
// either because this package's host/wire equivalent has no cover for what they need (accwire's
// MessageOps, WireIndex, Sections, fingerprint.go) or because that move is a later PR (providerusage's
// own callers in keepalive and cheapmodel).
//
// What each host package needed:
//
//   - host/wire: an Owner callback that names context-guru's expand/adjudicate injectors, plus
//     EnvelopeOps bound to context-guru's prefix and namespace. See wire.go.
//   - host/record: the primary-thread-to-"main" mapping (ThreadID, ThreadOf, PingKey), which depends
//     on context-guru's own thread identifiers and so cannot live in the generic package. See
//     thread.go.
//   - host/usage: a field-for-field conversion between providerusage.Tiers and usage.Tiers (the
//     structs are identical), and to accountant.Usage. See usage.go.
//   - host/providerfacts: a classifier from bifrost's ModelProvider to providerfacts.Provider (the
//     wire dialect), which is a context-guru/bifrost concept the generic table cannot read for
//     itself. See providerfacts.go.
//   - host/skip: NO adapter. context-guru's accrec.Rejected and accrec.ShouldCompute already match
//     skip.Rejected and skip.Reason's reason strings, so a caller can use skip directly. skip_test.go
//     proves it; there is no skip.go on purpose.
//   - host/snapshot: NO adapter here; accrec/state.go and proxy/accountant_state.go call
//     snapshot.Save/Load/Payload directly (context-guru#1599 Part 1). The on-disk format changed
//     with that move; a process crossing the upgrade cold-starts once, the tradeoff decided ahead
//     of time for the shared package (same as Cortex's own adoption, cortex#2325).
package acadapter
