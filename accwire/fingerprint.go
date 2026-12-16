package accwire

import (
	"sync/atomic"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	hostwire "github.com/rossoctl/accountant/host/wire"
)

// The fingerprint of a change (accountant#200, Option B). A host that reports a change also reports the
// hash of the item before it and after it. The accountant then checks a carried change against the bytes
// that really went out, and does not guess from sizes and positions.
//
// Every hash here is accountant.ItemHash over the item's wire element WITHOUT its cache marks. That is the
// bytes that Parse gives accountant.NewBodyCounted, so ItemHash(el) equals Body.Pos[i].Item for the same
// element, also when the element carries cache_control.

// Fingerprints is the switch for every field of this file. It is off until a host turns it on. The proxy turns it on
// at start. While it is off, no function here sets a field, and the operations are as they were before Option B.
var fingerprints atomic.Bool

// SetFingerprints turns the fingerprint fields on or off, for the whole process.
func SetFingerprints(on bool) { fingerprints.Store(on) }

// FingerprintsOn says whether the fingerprint fields are on.
func FingerprintsOn() bool { return fingerprints.Load() }

// stripMarks is the stripper of every HASH here and of the body parse (body.go): the accountant's
// host/wire.WithoutCacheMarks, the one its Parse uses. Parse reads a message with isMessage set, where a cachePoint key
// on the message itself is data. host/wire exports only the form for a tool or a system entry, so the two differ only
// for a message that holds a top-level cachePoint object, which no wire this package reads sends. The body parse and
// every fingerprint use this one function, so they always agree with each other.
//
// ChangeIDs keep their own, older stripper (accwire.WithoutCacheMarks, used by ContentChangeID in changeid.go). Changing it
// would change the ChangeID of a message that has a cachePoint block or an escaped cache_control key, and a ChangeID
// that moves between two requests breaks the carry of a change (#1138, #1595). The two never feed one comparison.
func stripMarks(body []byte, v gjson.Result) []byte {
	return hostwire.WithoutCacheMarks(body, v)
}

// ItemHashOf is the hash of one tool or system entry as the accountant keeps it in PosHash.Item: the entry's bytes
// without its cache marks, hashed with accountant.ItemHash. v is the entry inside body.
func ItemHashOf(body []byte, v gjson.Result) uint64 {
	return accountant.ItemHash(stripMarks(body, v))
}

// MessageHashOf is ItemHashOf for one message (or one Responses input item).
func MessageHashOf(body []byte, v gjson.Result) uint64 {
	return accountant.ItemHash(stripMarks(body, v))
}

func hashEl(el []byte) uint64 {
	return accountant.ItemHash(stripMarks(el, gjson.ParseBytes(el)))
}

// ItemHash is the hash of one wire element (a tool, a system block, a message or a Responses input item), given as
// its own bytes, as the accountant keeps it in PosHash.Item: the marks are left out.
func ItemHash(el []byte) uint64 { return hashEl(el) }

// SetFingerprint sets BeforeHash and AfterHash of an in-place change of one whole item. before and after are
// the item's wire bytes, as the change read them and made them. A nil side sets nothing: both or neither.
// A removal (an empty after) sets nothing: the rule is for a rewrite of one whole item.
func SetFingerprint(op *accountant.Operation, before, after []byte) {
	if !fingerprints.Load() || len(before) == 0 || len(after) == 0 {
		return
	}
	op.BeforeHash, op.AfterHash = hashEl(before), hashEl(after)
}

// SetRelabel marks op as the relabel of its item's cache mark to ttl: it sets SetsTTL, and the hashes of the
// item. A relabel changes the marks only, so the two hashes are equal.
func SetRelabel(op *accountant.Operation, ttl string, before, after []byte) {
	if !fingerprints.Load() {
		return
	}
	op.SetsTTL = ttl
	SetFingerprint(op, before, after)
}

// FingerprintInPlace is SetFingerprint on a copy of op, for a host that builds its operations as values.
func FingerprintInPlace(op accountant.Operation, before, after []byte) accountant.Operation {
	SetFingerprint(&op, before, after)
	return op
}

// FingerprintRelabel is SetRelabel on a copy of op: the change moves or relabels a cache mark to ttl ("5m" or "1h").
func FingerprintRelabel(op accountant.Operation, ttl string, before, after []byte) accountant.Operation {
	SetRelabel(&op, ttl, before, after)
	return op
}

// FingerprintSplice is SetSpliceLists on a copy of op. It returns op unchanged when a list would be malformed.
func FingerprintSplice(op accountant.Operation, removed, inserted [][]byte) accountant.Operation {
	SetSpliceLists(&op, removed, inserted)
	return op
}

// SetSpliceLists sets InsertedHashes, RemovedHashes and RemovedSizes of a MessageSplice. removed are the wire
// bytes of the items the splice read and removed, as it read them. inserted are the bytes of the items it
// inserted. It sets nothing when a count does not match the splice, or when the sizes do not add up to
// SizeBefore: a list that is not well-formed is never sent. It reports whether it set the lists.
func SetSpliceLists(op *accountant.Operation, removed, inserted [][]byte) bool {
	s := op.MessageSplice
	if !fingerprints.Load() || s == nil || op.DryRun || len(removed) != s.Removed || len(inserted) != s.Inserted {
		return false
	}
	var ins []uint64
	for _, el := range inserted {
		ins = append(ins, hashEl(el))
	}
	var rem []uint64
	var sizes []int32
	sum := 0
	for _, el := range removed {
		rem = append(rem, hashEl(el))
		sizes = append(sizes, int32(len(el)))
		sum += len(el)
	}
	if s.Removed > 0 && sum != op.SizeBefore.Bytes {
		return false
	}
	op.InsertedHashes, op.RemovedHashes, op.RemovedSizes = ins, rem, sizes
	return true
}

// spliceListsOK says whether a splice carries well-formed lists, as the accountant reads them.
func spliceListsOK(op accountant.Operation) bool {
	s := op.MessageSplice
	if s.Inserted > 0 {
		if len(op.InsertedHashes) != s.Inserted {
			return false
		}
		for _, h := range op.InsertedHashes {
			if h == 0 {
				return false
			}
		}
	}
	if s.Removed > 0 {
		if len(op.RemovedHashes) != s.Removed || len(op.RemovedSizes) != s.Removed {
			return false
		}
		sum := 0
		for i, h := range op.RemovedHashes {
			if h == 0 || op.RemovedSizes[i] < 0 {
				return false
			}
			sum += int(op.RemovedSizes[i])
		}
		if sum != op.SizeBefore.Bytes {
			return false
		}
	}
	return true
}

// SpliceListsAllOrNothing keeps the splice lists of a request all or nothing, as the accountant needs. When
// every splice that is not a DryRun carries well-formed lists, it changes nothing. When one lacks them, the
// library cannot see what that splice inserted, so it takes the lists off every splice of ops. It never leaves
// a partial set. A host calls it once, on the full list of one request, after every source has added its
// operations (the pipeline, the restore insertion, the envelope and message edits). It changes ops in place
// and reports whether the lists stay.
func SpliceListsAllOrNothing(ops []accountant.Operation) bool {
	whole := true
	for _, o := range ops {
		if o.MessageSplice != nil && !o.DryRun && !spliceListsOK(o) {
			whole = false
			break
		}
	}
	if whole {
		return true
	}
	for i := range ops {
		if ops[i].MessageSplice != nil {
			ops[i].InsertedHashes, ops[i].RemovedHashes, ops[i].RemovedSizes = nil, nil, nil
		}
	}
	return false
}

// FingerprintStats counts, for the life of the process, what the host could and could not fingerprint. A test or
// a debug page reads them to see how often the lists are sent. They are counts only.
var FingerprintStats struct {
	SpliceListed atomic.Int64 // a splice that got its lists
	SpliceBare   atomic.Int64 // a splice that could not get them (the lists are then off for its request)
	ChainHashed  atomic.Int64 // a chain of 2 or more ops on one message that got hashes on every link
	ChainBare    atomic.Int64 // a chain that did not
}
