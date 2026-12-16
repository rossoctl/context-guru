package accwire

import (
	"bytes"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
)

// The fingerprint of a change (accountant#200, Option B). A host that reports a change also reports the
// hash of the item before it and after it. The accountant then checks a carried change against the bytes
// that really went out, and does not guess from sizes and positions.
//
// Every hash here is accountant.ItemHash over the item's wire element WITHOUT its cache marks. That is the
// bytes that Parse gives accountant.NewBodyCounted, so ItemHash(el) equals Body.Pos[i].Item for the same
// element, also when the element carries cache_control.

// ItemHash is the hash of one wire element (a tool, a system block, a message or a Responses input item)
// as the accountant keeps it in PosHash.Item: the marks are left out.
func ItemHash(el []byte) uint64 {
	if bytes.Contains(el, []byte("cache_control")) {
		el = WithoutCacheMarks(el, gjson.ParseBytes(el))
	}
	return accountant.ItemHash(el)
}

// SetFingerprint sets BeforeHash and AfterHash of an in-place change of one whole item. before and after are
// the item's wire bytes, as the change read them and made them. A nil side sets nothing: both or neither.
func SetFingerprint(op *accountant.Operation, before, after []byte) {
	if before == nil || after == nil {
		return
	}
	op.BeforeHash, op.AfterHash = ItemHash(before), ItemHash(after)
}

// SetRelabel marks op as the relabel of its item's cache mark to ttl: it sets SetsTTL, and the hashes of the
// item. A relabel changes the marks only, so the two hashes are equal.
func SetRelabel(op *accountant.Operation, ttl string, before, after []byte) {
	op.SetsTTL = ttl
	SetFingerprint(op, before, after)
}

// SetSpliceLists sets InsertedHashes, RemovedHashes and RemovedSizes of a MessageSplice. removed are the wire
// bytes of the items the splice read and removed, as it read them. inserted are the bytes of the items it
// inserted. It sets nothing when a count does not match the splice, or when the sizes do not add up to
// SizeBefore: a list that is not well-formed is never sent. It reports whether it set the lists.
func SetSpliceLists(op *accountant.Operation, removed, inserted [][]byte) bool {
	s := op.MessageSplice
	if s == nil || op.DryRun || len(removed) != s.Removed || len(inserted) != s.Inserted {
		return false
	}
	var ins []uint64
	for _, el := range inserted {
		ins = append(ins, ItemHash(el))
	}
	var rem []uint64
	var sizes []int32
	sum := 0
	for _, el := range removed {
		rem = append(rem, ItemHash(el))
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
