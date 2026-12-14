package accrec

import (
	"github.com/rossoctl/accountant/host/record"
)

// The ping, tier and sibling stores live in the accountant's host/record, once for every host. These
// aliases keep the names the proxy and the tests use. Each store holds metadata only: hashes, sizes,
// times, tiers and ping facts, never content.
type (
	// PingStore holds the latest keep-alive ping facts of each thread (record.PingStore).
	PingStore = record.PingStore
	// TierStore holds the tier each thread's last write was billed at (record.TierStore).
	TierStore = record.TierStore
	// SiblingStore holds each thread's last forwarded body, for EntryFacts.SharedWarm (record.SiblingStore).
	SiblingStore = record.SiblingStore
	// SiblingRef names one request's entry in a SiblingStore (record.SiblingRef).
	SiblingRef = record.SiblingRef
)

// NewPingStore returns an empty PingStore.
func NewPingStore() *PingStore { return record.NewPingStore() }

// NewTierStore returns an empty TierStore.
func NewTierStore() *TierStore { return record.NewTierStore() }

// NewSiblingStore returns an empty SiblingStore.
func NewSiblingStore() *SiblingStore { return record.NewSiblingStore() }

// PingKey is the key the ping and tier stores keep one thread under (record.PingKey).
func PingKey(session, threadID string) string { return record.PingKey(session, threadID) }
