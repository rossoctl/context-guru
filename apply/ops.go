package apply

import (
	"encoding/json"
	"strconv"

	"github.com/tidwall/gjson"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/components"
)

// changeID is the accountant ChangeID of one change: cg:<component>:<idx>:<hash>. idx is the
// req.Input index (the slot, the start of a splice), so two identical tool outputs that one
// component rewrites in one request get two ids (unique_change would fire on one id). The index is
// stable across the turns of a transcript that grows by appending, which is the only case in which
// a change stays active: a client edit or compaction at or before the position ends the change in
// the library anyway (doc.go decision 4). The slot index and not the wire index, because several
// slots can share one wire message (an Anthropic user message with several tool_result blocks).
// The hash is of the text as the client sent it (components.changesOf).
func changeID(component string, c components.Change) string {
	return changeIDAt(component, c.Idx, c.Hash)
}

// changeIDAt is changeID for an index given apart from the change. A change made after a splice names
// the slot of the body the client sent (the one before the splice), not the shifted index it was
// reported under: the same message then gets the same ChangeID on the request that asked for the
// summary and on every request that replays it, so the library replaces the active change and does
// not count the message twice.
func changeIDAt(component string, idx int, hash string) string {
	return "cg:" + component + ":" + strconv.Itoa(idx) + ":" + hash
}

// OpsFromRun turns a run's per-message changes into accountant operations, in pipeline
// order. The sizes are the components' TEXT sizes; the caller must convert them to wire bytes
// (wireSizes) before the operations reach the library. wire maps a req.Input index to the wire message index (wireGroups). applied is false when
// the rewritten body was not the one forwarded; a report that ran in observe mode is DryRun too,
// whatever applied says: its operations are computed but never sent.
//
// A reverted or skipped report changed nothing upstream and reports nothing. The first report that
// changed the message count carries one splice change, mapped to a MessageSplice operation when it
// covers whole wire messages (else dropped). Every report after it indexes the req.Input the splice
// left. A change on a message the splice kept is mapped back to the slot and wire message it came from
// and reported in the forwarded space, with the ChangeID of the pre-splice slot. A change on the
// inserted message, or after a splice that was itself dropped or a second splice, cannot be placed and
// is dropped, never guessed.
func OpsFromRun(rr components.RunReport, wire []int, applied bool) (ops []accountant.Operation, dropped int) {
	return opsFromRun(rr, wire, applied, nil)
}

// opsFromRun is OpsFromRun plus keep: when non-nil, a change whose req.Input index it rejects is
// counted as dropped. The equal-count writeback passes the set of messages that really reached the
// forwarded body, so an operation never describes a rewrite that is not on the wire.
func opsFromRun(rr components.RunReport, wire []int, applied bool, keep func(idx int) bool) (ops []accountant.Operation, dropped int) {
	countChanged := false
	// after is the first splice, once one is mapped: a later component indexes the req.Input that
	// splice left, so its changes are moved back to the slots (and wire messages) they came from.
	var after *spliceMap
	for _, r := range rr.Components {
		if r.Skipped || r.Reverted {
			continue
		}
		for _, c := range r.Changes {
			if c.Splice != nil {
				if countChanged {
					// A second splice: its indexes are in a space this code does not track, so
					// nothing after it can be placed either.
					after = nil
					dropped++
					continue
				}
				op, ok := spliceOp(r, c, wire, applied)
				if !ok {
					dropped++
					continue
				}
				ops = append(ops, op)
				after = &spliceMap{slot: c.Splice, wire: *op.MessageSplice}
				continue
			}
			if after != nil && wire != nil && c.Idx >= 0 && (keep == nil || keep(c.Idx)) {
				if wi, p, ok := after.postWire(c.Idx, wire); ok {
					ops = append(ops, accountant.Operation{
						Kind:       accountant.KindRewrite,
						Operator:   accwire.Operator(r.Component),
						DryRun:     !applied || r.Mode == components.ModeObserve,
						At:         accountant.Position{Section: accountant.SectionMessages, Index: wi},
						SizeBefore: accountant.Size{Bytes: c.BytesBefore},
						SizeAfter:  accountant.Size{Bytes: c.BytesAfter},
						ChangeID:   changeIDAt(r.Component, p, c.Hash),
					})
					continue
				}
			}
			if wire == nil || countChanged || c.Idx < 0 || c.Idx >= len(wire) || (keep != nil && !keep(c.Idx)) {
				dropped++
				continue
			}
			ops = append(ops, accountant.Operation{
				Kind:       accountant.KindRewrite,
				Operator:   accwire.Operator(r.Component),
				DryRun:     !applied || r.Mode == components.ModeObserve,
				At:         accountant.Position{Section: accountant.SectionMessages, Index: wire[c.Idx]},
				SizeBefore: accountant.Size{Bytes: c.BytesBefore},
				SizeAfter:  accountant.Size{Bytes: c.BytesAfter},
				ChangeID:   changeID(r.Component, c),
			})
		}
		if r.CountChanged {
			countChanged = true
		}
	}
	return ops, dropped
}

// spliceMap is the first splice of a run in both spaces: the slot ranges (req.Input) the component
// reported and the wire ranges spliceOp derived from them.
type spliceMap struct {
	slot *components.Splice
	wire accountant.MessageSplice
}

// postWire maps a req.Input index AFTER the splice to the wire index of that message in the body
// after the splice, which is the space the library expects a later operation in (it undoes the
// splices of the operations before it). It also returns the slot of the body the pipeline read (the
// ChangeID's index). pre is the wire map of the body the pipeline read. It reports
// false for a slot inside the inserted range (the summary itself: the splice's own sizes already hold a
// later rewrite of it) and for a slot that is not in the wire map.
func (m *spliceMap) postWire(j int, pre []int) (wireIdx, slot int, ok bool) {
	var p int
	switch {
	case j < m.slot.At:
		p = j
	case j < m.slot.At+m.slot.Inserted:
		return 0, 0, false
	default:
		p = j - m.slot.Inserted + m.slot.Removed
	}
	if p < 0 || p >= len(pre) {
		return 0, 0, false
	}
	w := pre[p]
	if w >= m.wire.At+m.wire.Removed {
		return w - m.wire.Removed + m.wire.Inserted, p, true
	}
	if w < m.wire.At {
		return w, p, true
	}
	return 0, 0, false
}

// spliceOp maps a run's splice, in req.Input (slot) space, to a MessageSplice operation in wire
// space. It reports false when the range does not cover whole wire messages: several slots can
// share one wire message, and a splice that cuts one in two cannot be expressed in messages.
func spliceOp(r components.Report, c components.Change, wire []int, applied bool) (accountant.Operation, bool) {
	sp := c.Splice
	n := len(wire)
	if wire == nil || sp.At < 0 || sp.Removed < 0 || sp.Inserted < 0 || sp.At+sp.Removed > n {
		return accountant.Operation{}, false
	}
	// A boundary is clean when the slots on either side of it belong to different wire messages.
	// The range is [At, At+Removed); an insertion (Removed == 0) is the empty range at At.
	if sp.At > 0 && sp.At < n && wire[sp.At-1] == wire[sp.At] {
		return accountant.Operation{}, false
	}
	end := sp.At + sp.Removed
	if sp.Removed > 0 && end < n && wire[end-1] == wire[end] {
		return accountant.Operation{}, false
	}
	if !denseAcross(wire, sp.At, end) {
		return accountant.Operation{}, false
	}
	var at, removed int
	switch {
	case sp.Removed > 0:
		at = wire[sp.At]
		removed = wire[end-1] - wire[sp.At] + 1
	case sp.At < n:
		at = wire[sp.At]
	default:
		// An append: one past the last wire message, not len(slots).
		at = 0
		if n > 0 {
			at = wire[n-1] + 1
		}
	}
	op := accountant.Operation{
		Kind:          accountant.KindRewrite,
		Operator:      accwire.Operator(r.Component),
		DryRun:        !applied || r.Mode == components.ModeObserve,
		At:            accountant.Position{Section: accountant.SectionMessages, Index: at},
		SizeBefore:    accountant.Size{Bytes: c.BytesBefore},
		SizeAfter:     accountant.Size{Bytes: c.BytesAfter},
		ChangeID:      changeID(r.Component, c),
		MessageSplice: &accountant.MessageSplice{At: at, Removed: removed, Inserted: sp.Inserted},
	}
	return op, true
}

// denseAcross reports whether wire has no hole over the slots [at, end) and the pairs bordering
// that range. normalize skips a message it cannot parse and gives it no slot, so wire can read
// {0, 3, 3, 4}: wire messages 1 and 2 are in the body but not in req.Input. A splice that crosses
// or touches such a hole would count wire messages the component never held, and the position of
// what it inserted would be ambiguous, so the caller drops it. Every consecutive pair wire[k-1],
// wire[k] for k in [max(at,1), min(end,len-1)] must differ by 0 or 1. An append at the end has no
// pair to check, so a trailing unparseable message cannot be detected here (known limit).
func denseAcross(wire []int, at, end int) bool {
	lo := at
	if lo < 1 {
		lo = 1
	}
	hi := end
	if hi > len(wire)-1 {
		hi = len(wire) - 1
	}
	for k := lo; k <= hi; k++ {
		if d := wire[k] - wire[k-1]; d < 0 || d > 1 {
			return false
		}
	}
	return true
}

// wireSizes replaces the text sizes OpsFromRun puts on ops with WIRE-byte sizes: the bytes of the
// JSON message elements, which is what the host measures the bodies in (proxy cfBodies). The
// library's sum check compares the two, so text sizes fail it on every request (escaping, role and
// ids are in the wire bytes and not in the text).
//
// inLen(i) is the length of wire message i of the body the pipeline read, outLen(i) the length of
// wire message i of the body forwarded. inTotal and outTotal are the bytes of all messages of each.
//
// Per wire message, the first operation's SizeBefore is the message before and the last one's
// SizeAfter the message after; with several operations on one message (several components, or
// several slots), the boundaries between them split the wire delta in proportion to each
// operation's text delta, so the chain is contiguous and its total exact. A splice's SizeBefore is
// the bytes of the wire messages it removed, its SizeAfter the bytes of those it inserted. An
// operation on a message a later splice removed keeps an approximate size (its text delta). The
// library does not end it: the net check below fails instead, and every operation is dropped.
//
// It reports false when the sizes do not reconcile: the operations' net change must equal
// inTotal - outTotal. A message that changed with no operation (a metadata-only write, a cache
// anchor, a rewritten survivor of a splice) makes it false, and the caller then drops every
// operation, so the event falls back to the legacy figures rather than publish a figure the bytes
// do not support.
func wireSizes(ops []accountant.Operation, inLen, outLen func(i int) (int, bool), inTotal, outTotal int) bool {
	// opsFromRun maps changes through the FIRST splice and drops everything after a second, so a list it
	// builds holds at most one splice and "the last" is "the first". A caller that builds a list with
	// two splices must change both places together.
	var sp *accountant.MessageSplice
	spAt := -1
	for k, o := range ops {
		if o.MessageSplice != nil {
			sp, spAt = o.MessageSplice, k
		}
	}
	// inIdx is outIdx the other way, for an operation reported AFTER the splice: its position is in the
	// forwarded space, and the message it rewrote is read from the body the pipeline read at this index.
	inIdx, outIdx := spliceIndexes(sp)
	net := 0
	groups := map[int][]int{} // wire index -> op indices, in pipeline order
	var order []int
	for k := range ops {
		o := &ops[k]
		if o.MessageSplice != nil {
			b, a := 0, 0
			for i := o.MessageSplice.At; i < o.MessageSplice.At+o.MessageSplice.Removed; i++ {
				n, ok := inLen(i)
				if !ok {
					return false
				}
				b += n
			}
			for i := o.MessageSplice.At; i < o.MessageSplice.At+o.MessageSplice.Inserted; i++ {
				n, ok := outLen(i)
				if !ok {
					return false
				}
				a += n
			}
			o.SizeBefore, o.SizeAfter = accountant.Size{Bytes: b}, accountant.Size{Bytes: a}
			net += b - a
			continue
		}
		// The group key is the message in the space of the body read. A later operation is in the
		// forwarded space and is moved back, so it chains with an earlier one on the same message.
		key := o.At.Index
		if spAt >= 0 && k > spAt {
			key = inIdx(key)
		}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], k)
	}
	for _, wi := range order {
		ks := groups[wi]
		b, ok := inLen(wi)
		if !ok {
			return false
		}
		oi := outIdx(wi)
		if oi < 0 {
			// Removed by the later splice: the library ends these operations (see above).
			cur := b
			for _, k := range ks {
				d := ops[k].SizeBefore.Bytes - ops[k].SizeAfter.Bytes
				next := max(cur-d, 0)
				ops[k].SizeBefore, ops[k].SizeAfter = accountant.Size{Bytes: cur}, accountant.Size{Bytes: next}
				cur = next
			}
			continue
		}
		a, ok := outLen(oi)
		if !ok {
			return false
		}
		chain(ops, ks, b, a)
		net += b - a
	}
	return net == inTotal-outTotal
}

// shiftingSplice is true when an operation is a splice that inserts a different number of messages
// than it removed: every message after it moves to a new wire index.
func shiftingSplice(ops []accountant.Operation) bool {
	for _, o := range ops {
		if o.MessageSplice != nil && o.MessageSplice.Removed != o.MessageSplice.Inserted {
			return true
		}
	}
	return false
}

// chain gives the operations ks, all on one wire message of b bytes before and a bytes after,
// contiguous wire sizes from b to a, splitting b - a in proportion to their text deltas. With no
// text delta at all, the whole wire delta goes to the last operation.
func chain(ops []accountant.Operation, ks []int, b, a int) {
	t := 0
	for _, k := range ks {
		t += ops[k].SizeBefore.Bytes - ops[k].SizeAfter.Bytes
	}
	w, cum, cur := b-a, 0, b
	for n, k := range ks {
		next := a
		if n < len(ks)-1 {
			next = b
			if t != 0 {
				cum += ops[k].SizeBefore.Bytes - ops[k].SizeAfter.Bytes
				next = b - int(int64(w)*int64(cum)/int64(t))
			}
			next = max(next, 0)
		}
		ops[k].SizeBefore, ops[k].SizeAfter = accountant.Size{Bytes: cur}, accountant.Size{Bytes: next}
		cur = next
	}
}

// tailOp is the operation for the tail mark (markTail): a rewrite of the last message, from its wire
// bytes before the mark to its wire bytes after. It is the last operation of the request, so a
// pipeline operation on the same message ends where this one starts. The ChangeID comes from the
// message as it was before the mark, without any cache mark, so the same message gets the same ChangeID
// on every request. The client's own mark on an earlier block can move between two requests while the
// message stays the same; a hash of the marked bytes gave the same change a new ChangeID (#1579, as #1138).
func tailOp(before, after []byte) (accountant.Operation, bool) {
	b, a := gjson.GetBytes(before, "messages").Array(), gjson.GetBytes(after, "messages").Array()
	if len(b) == 0 || len(b) != len(a) {
		return accountant.Operation{}, false
	}
	last := len(b) - 1
	op := accountant.Operation{
		Kind:       accountant.KindRewrite,
		Operator:   accwire.Operator(accwire.OpTailBreakpoint),
		At:         accountant.Position{Section: accountant.SectionMessages, Index: last},
		SizeBefore: accountant.Size{Bytes: len(b[last].Raw)},
		SizeAfter:  accountant.Size{Bytes: len(a[last].Raw)},
		ChangeID:   accwire.ContentChangeID("cg:tailbreakpoint:", json.RawMessage(b[last].Raw)),
	}
	accwire.SetFingerprint(&op, []byte(b[last].Raw), []byte(a[last].Raw))
	return op, true
}

// anchorOp is the operation for the splice anchor (anchorCacheBreakpoint): a rewrite of the one
// message whose tool_result got the mark, from its bytes in the rebuilt body to its bytes after. It is
// placed in the forwarded space, after the pipeline's operations, as tailOp is.
func anchorOp(before, after []byte) (accountant.Operation, bool) {
	b, a := gjson.GetBytes(before, "messages").Array(), gjson.GetBytes(after, "messages").Array()
	if len(b) == 0 || len(b) != len(a) {
		return accountant.Operation{}, false
	}
	at := -1
	for i := range b {
		if b[i].Raw != a[i].Raw {
			if at >= 0 {
				return accountant.Operation{}, false
			}
			at = i
		}
	}
	if at < 0 {
		return accountant.Operation{}, false
	}
	op := accountant.Operation{
		Kind:       accountant.KindRewrite,
		Operator:   accwire.Operator(accwire.OpCacheAnchor),
		At:         accountant.Position{Section: accountant.SectionMessages, Index: at},
		SizeBefore: accountant.Size{Bytes: len(b[at].Raw)},
		SizeAfter:  accountant.Size{Bytes: len(a[at].Raw)},
		ChangeID:   accwire.ContentChangeID("cg:cacheanchor:", json.RawMessage(b[at].Raw)),
	}
	accwire.SetFingerprint(&op, []byte(b[at].Raw), []byte(a[at].Raw))
	return op, true
}

// spliceIndexes maps a wire index across the splice sp (nil: no splice). inIdx takes an index in the forwarded
// space to the body the pipeline read. outIdx takes an index in the body the pipeline read to the forwarded
// space, and gives -1 for a message that the splice removed.
func spliceIndexes(sp *accountant.MessageSplice) (inIdx, outIdx func(i int) int) {
	inIdx = func(i int) int {
		if sp == nil || i < sp.At {
			return i
		}
		return i - sp.Inserted + sp.Removed
	}
	outIdx = func(i int) int {
		switch {
		case sp == nil || i < sp.At:
			return i
		case i >= sp.At+sp.Removed:
			return i - sp.Removed + sp.Inserted
		}
		return -1 // removed by the splice
	}
	return inIdx, outIdx
}

// rawAt is the wire bytes of message i of msgs, for fingerprintOps.
func rawAt(msgs []gjson.Result) func(i int) ([]byte, bool) {
	return func(i int) ([]byte, bool) {
		if i < 0 || i >= len(msgs) {
			return nil, false
		}
		return []byte(msgs[i].Raw), true
	}
}

// fingerprintOps adds the fingerprint (accountant#200, Option B) to the pipeline's operations, after wireSizes
// has accepted their sizes. in and out give the wire bytes of a message of the body the pipeline read and of
// the body it produced. x, when not nil, adds what the writeback knows. It sends only what it can prove:
//   - a rewrite that is the only operation on its message gets BeforeHash and AfterHash, the message as the
//     pipeline read it and as it left it;
//   - several operations on one message get a hash on every link, when x holds the final edit of each slot and
//     the replay of the edits, in the order of the operations, ends at the forwarded message (chainFingerprint).
//     Otherwise they get none, and the size rules decide, as before;
//   - a rewrite that a splice removed gets none;
//   - a splice gets InsertedHashes, RemovedHashes and RemovedSizes. The removed items are the messages as the
//     splice READ them, after the earlier operations: x.spliceRead gives them. Without it, the splice gets lists
//     only when no earlier operation changed a message in its removed range. Else it gets none, and
//     accwire.SpliceListsAllOrNothing takes the lists off every splice of the request.
//
// A DryRun operation gets nothing: its body is not the one forwarded.
func fingerprintOps(ops []accountant.Operation, in, out func(i int) ([]byte, bool), x *fpExtra) {
	if !accwire.FingerprintsOn() {
		return
	}
	var sp *accountant.MessageSplice
	spAt := -1
	for k, o := range ops {
		if o.MessageSplice != nil {
			sp, spAt = o.MessageSplice, k
		}
	}
	inIdx, outIdx := spliceIndexes(sp)
	groups := map[int][]int{}
	for k := range ops {
		o := &ops[k]
		if o.DryRun || o.MessageSplice != nil {
			continue
		}
		// in and out give MESSAGE bytes, and the key is a message index. Every op that reaches here is a messages op
		// (opsFromRun, the Responses input items); a tools or system op would share a key with a message of the same index.
		if o.At.Section != accountant.SectionMessages {
			continue
		}
		key := o.At.Index
		if spAt >= 0 && k > spAt {
			key = inIdx(key)
		}
		groups[key] = append(groups[key], k)
	}
	for k := range ops {
		o := &ops[k]
		s := o.MessageSplice
		if s == nil || o.DryRun {
			continue
		}
		var removed, inserted [][]byte
		ok := true
		for i := s.At; i < s.At+s.Removed && ok; i++ {
			if b, have := x.readOf(i); have {
				removed = append(removed, b)
				continue
			}
			touched := false
			for key, ks := range groups {
				// An operation before the splice is in the space of the body read: its message may sit in the removed range.
				if key == i && ks[0] < k {
					touched = true
				}
			}
			var b []byte
			if b, ok = in(i); ok && !touched {
				removed = append(removed, b)
			} else {
				ok = false
			}
		}
		for i := s.At; i < s.At+s.Inserted && ok; i++ {
			var b []byte
			b, ok = out(i)
			inserted = append(inserted, b)
		}
		if ok {
			rebaseRemoved(ops, k, groups, removed, in)
		}
		if ok && accwire.SetSpliceLists(o, removed, inserted) {
			accwire.FingerprintStats.SpliceListed.Add(1)
		} else {
			accwire.FingerprintStats.SpliceBare.Add(1)
		}
	}
	for key, ks := range groups {
		oi := outIdx(key)
		if oi < 0 {
			continue
		}
		b, ok1 := in(key)
		a, ok2 := out(oi)
		if !ok1 || !ok2 {
			continue
		}
		if len(ks) == 1 {
			accwire.SetFingerprint(&ops[ks[0]], b, a)
			continue
		}
		if chainFingerprint(ops, ks, b, a, x) {
			accwire.FingerprintStats.ChainHashed.Add(1)
		} else {
			accwire.FingerprintStats.ChainBare.Add(1)
		}
	}
}

// readOf is the bytes the splice read of wire message i, when the hook rebuilt them.
func (x *fpExtra) readOf(i int) ([]byte, bool) {
	if x == nil {
		return nil, false
	}
	b, ok := x.spliceRead[i]
	return b, ok
}

// rebaseRemoved makes the sizes follow what the splice read. When an earlier operation shrank a message in the removed
// range, the splice read the shrunk message: its SizeBefore is the sum of the bytes it read, and the earlier operation
// ends at those bytes (RemovedSizes must add up to SizeBefore, and an operation on the message must be contiguous
// with the splice). wireSizes gave both the sizes of the client's message, which the splice never saw.
func rebaseRemoved(ops []accountant.Operation, k int, groups map[int][]int, removed [][]byte, in func(i int) ([]byte, bool)) {
	s := ops[k].MessageSplice
	sum, changed := 0, false
	for n, b := range removed {
		sum += len(b)
		if orig, ok := in(s.At + n); ok && len(orig) != len(b) {
			changed = true
		}
	}
	if !changed {
		return
	}
	ops[k].SizeBefore = accountant.Size{Bytes: sum}
	for n, b := range removed {
		i := s.At + n
		ks := groups[i]
		if len(ks) == 0 || ks[0] > k {
			continue
		}
		if orig, ok := in(i); ok {
			chain(ops, ks, len(orig), len(b))
		}
	}
}

// AppliedCallsByChange maps the ChangeID of each splice operation of rr (OpsFromRun) to the model call whose
// result the splice put in the body (components.Report.AppliedCall): for example a summary that an earlier
// call made. A report that was skipped or reverted, or that names no call, has no entry. Only the splice
// change is named: the call's result is the inserted message, and a later change of the same run is a
// rewrite of its own. nil when no report names a call.
func AppliedCallsByChange(rr components.RunReport) map[string]string {
	var out map[string]string
	for _, r := range rr.Components {
		if r.Skipped || r.Reverted || r.AppliedCall == "" {
			continue
		}
		for _, c := range r.Changes {
			if c.Splice == nil {
				continue
			}
			if out == nil {
				out = map[string]string{}
			}
			out[changeID(r.Component, c)] = r.AppliedCall
		}
	}
	return out
}
