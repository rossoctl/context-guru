package accwire

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/adjudicate"
	"github.com/rossoctl/context-guru/expand"
	"github.com/rossoctl/context-guru/schema"
)

// The envelope is the part of a request no pipeline component sees: the tools array, the system
// array, and the cache marks. The proxy changes it in several places (apply's toolschema,
// toolfilter, headttl and tail mark; expand.Inject and adjudicate.Inject after the
// pipeline), and none of them reports an operation. The library's sum check then fails on the
// tools and system sections, and the event books no saving.
//
// envelopeOps reports each change from the two bodies instead: the client body and the body that
// went upstream. A reporter that diffs bodies cannot miss a rewrite that forgot to report itself,
// which is why it is one function here and not a report in each of the seven places.
//
// The forms are the shared cases' (accountant test/cases):
//   - a declaration the forwarded body added is a rewrite at its forwarded index, SizeBefore 0
//     (rewrite/expand-first-injection/break-once/5m);
//   - declarations it removed are one rewrite with a span for each, at the client indexes, SizeAfter
//     0 (rewrite/four-operations/hot/5m);
//   - a declaration both bodies carry with different bytes is a rewrite in place
//     (rewrite/toolschema-mid-session/break-then-saving/5m);
//   - a system block whose bytes changed in place (a ttl label, a moved mark) is a rewrite in place.
//
// Every ChangeID is derived from what changed, never from the turn, so the same change gets the
// same ChangeID on every request and the library's "a reported operation replaces the active one
// with its ChangeID" keeps it applied once.

// envelopeOwner names the operator of a tools change. expand and adjudicate inject a declaration
// under a name only they use; every other tools change is the envelope rewrite of apply, which the
// pipeline's own report attributes to toolschema (a rewrite in place) or toolfilter (a removal).
func envelopeOwner(name string, added, removed bool) string {
	switch {
	case added && name == expand.ToolName:
		return OpExpand
	case added && name == adjudicate.ToolName:
		return OpAdjudicate
	case removed:
		return "toolfilter"
	default:
		return "toolschema"
	}
}

// envelopeOps lists the operations that explain the tools and system sections' difference between
// the client body and the forwarded body. It returns nil when either body has no conversation
// (Body gives an empty Body for it). On the Responses wire the system section is instructions.
func (k kind) envelopeOps(client, forwarded []byte) []accountant.Operation {
	if !k.scan(client).messages.IsArray() || !k.scan(forwarded).messages.IsArray() {
		return nil
	}
	ops := toolsOps(gjson.GetBytes(client, "tools").Array(), gjson.GetBytes(forwarded, "tools").Array())
	ops = append(ops, systemOps(k.systemBlocks(client), k.systemBlocks(forwarded))...)
	return append(ops, k.rootTTLOps(client, forwarded)...)
}

// rootTTLOps reports the relabel of the TOP-LEVEL cache_control to 1h (automatic caching, #1279). The
// root mark sits in no section, so no section diff finds it: RelabelAllTTL1h changes it and nothing
// else reports it, and the library would book neither the 1h premium nor the rescue. The change moves
// no section bytes, so the operation has the same size before and after, which keeps the sum check whole.
//
// The ANCHOR is the LAST element of the last section that has one (messages, then system, then tools),
// where the accountant's wire.Parse puts the breakpoint of automatic caching (lastPosition). Its TTL rule
// (Q12 step 1b) looks for a forwarded mark with the set TTL at that mapped position, so an anchor anywhere
// else would end the change at once. The op is a relabel: SetsTTL "1h" and equal hashes of the anchor
// element (#1760).
//
// The ChangeID comes from a different element: the FIRST element of the first section that has one (system,
// tools, messages), as before #1760. A conversation appends a message each turn, so the last element is
// new each turn. An ID from it would end the carried op every turn (fingerprints on) or add one active op
// per turn (off). The first element is stable, so each turn's report replaces the carried one on both
// paths, and an op that an older version reported is replaced too.
//
// Difference from the accountant: its lastPosition skips a standalone Bedrock cachePoint entry of
// system or tools, and this count does not. No wire sends a top-level cache_control with such entries,
// and a body with messages anchors on a message. A wire that sends both must change both places.
func (k kind) rootTTLOps(client, forwarded []byte) []accountant.Operation {
	if !headTTLRelabelled(string(client), string(forwarded)) {
		return nil
	}
	sec := k.scan(client)
	msgs := sec.messages.Array()
	var at accountant.Position
	var last string
	if len(msgs) > 0 {
		at, last = accountant.Position{Section: accountant.SectionMessages, Index: len(msgs) - 1}, msgs[len(msgs)-1].Raw
	} else if sys := k.systemBlocks(client); len(sys) > 0 {
		at, last = accountant.Position{Section: accountant.SectionSystem, Index: len(sys) - 1}, sys[len(sys)-1]
	} else if tools := sec.tools.Array(); len(tools) > 0 {
		at, last = accountant.Position{Section: accountant.SectionTools, Index: len(tools) - 1}, tools[len(tools)-1].Raw
	} else {
		return nil
	}
	// The ID element: the first of system, tools, messages.
	id := ""
	if sys := k.systemBlocks(client); len(sys) > 0 {
		id = sys[0]
	} else if tools := sec.tools.Array(); len(tools) > 0 {
		id = tools[0].Raw
	} else {
		id = msgs[0].Raw
	}
	op := envelopeOpID(OpHeadTTL, at, len(last), len(last), ContentChangeID("headttl:root:", json.RawMessage(id)))
	return []accountant.Operation{FingerprintRelabel(op, "1h", []byte(last), []byte(last))}
}

// toolsOps matches declarations by schema.ToolDeclName, the name the inventory and the removal use: the
// function name on any wire, else the connector's server, else its type. An unnamed declaration (an Anthropic server tool carries a
// type, and a name too, but a malformed one may not) is matched by its position in the unnamed ones.
// A name that repeats is matched by its occurrence: the second "x" of the client body is the second
// "x" of the forwarded body, so an append or an in-place rewrite keeps matching the bytes. A removal
// among repeated names cannot be placed (the declarations are indistinguishable, so which one went is
// unknown), and the reporter returns nil: the sum check then sends the event to the no-saving
// fallback, as for any change it cannot explain.
func toolsOps(cl, fw []gjson.Result) []accountant.Operation {
	repeated := false
	key := func(arr []gjson.Result) ([]string, map[string]int) {
		keys, at := make([]string, len(arr)), map[string]int{}
		seen := map[string]int{}
		for i, d := range arr {
			base := schema.ToolDeclName(d)
			if base == "" {
				base = "\x00" // unnamed declarations share one counter
			}
			// The first occurrence keeps the bare name, so the owner check and the ChangeID hash see
			// the name as before; a repeat gets its occurrence number.
			k := base
			if n := seen[base]; n > 0 {
				k = base + "\x00" + strconv.Itoa(n)
			}
			seen[base]++
			repeated = repeated || seen[base] > 1
			keys[i] = k
			at[k] = i
		}
		return keys, at
	}
	ck, cat := key(cl)
	fk, fat := key(fw)
	var ops []accountant.Operation
	var removed []accountant.Span
	removedBytes, removedNames := 0, []string(nil)
	for i, k := range ck {
		if _, ok := fat[k]; ok {
			continue
		}
		n := len(cl[i].Raw)
		removed = append(removed, accountant.Span{Section: accountant.SectionTools, From: i, To: i,
			SizeBefore: accountant.Size{Bytes: n}, SizeAfter: accountant.Size{Bytes: 0}})
		removedBytes += n
		removedNames = append(removedNames, k)
	}
	if len(removed) > 0 && repeated {
		return nil
	}
	if len(removed) > 0 {
		op := envelopeOp("toolfilter", accountant.Position{Section: accountant.SectionTools, Index: removed[0].From},
			removedBytes, 0, TextChangeID("decl-removed:", strings.Join(removedNames, "\x00")+"\x00"))
		if len(removed) > 1 {
			op.Spans = removed
		}
		ops = append(ops, op)
	}
	for i, k := range fk {
		j, inClient := cat[k]
		switch {
		case !inClient:
			ops = append(ops, envelopeOp(envelopeOwner(k, true, false),
				accountant.Position{Section: accountant.SectionTools, Index: i}, 0, len(fw[i].Raw), TextChangeID("decl-added:", k)))
		case cl[j].Raw != fw[i].Raw:
			at := accountant.Position{Section: accountant.SectionTools, Index: j}
			// apply rewrites the declaration first and relabels its mark to 1h last, so the rewrite ends
			// at the forwarded bytes without the ttl. Reported as one operation, the relabel would carry
			// no headttl ChangeID and the library would not book its premium.
			if mid, ok := withoutHeadTTL(cl[j].Raw, fw[i].Raw); ok {
				if mid != cl[j].Raw {
					ops = append(ops, fingerprinted(envelopeOp(envelopeOwner(k, false, false), at, len(cl[j].Raw), len(mid),
						TextChangeID("decl-rewritten:", k)), cl[j].Raw, mid))
				}
				ops = append(ops, relabelled(envelopeOpID(OpHeadTTL, at, len(mid), len(fw[i].Raw), TextChangeID("headttl:", k)), mid, fw[i].Raw))
				continue
			}
			ops = append(ops, fingerprinted(envelopeOp(envelopeOwner(k, false, false), at, len(cl[j].Raw), len(fw[i].Raw),
				TextChangeID("decl-rewritten:", k)), cl[j].Raw, fw[i].Raw))
		}
	}
	return ops
}

// systemBlocks is the system section as Body hashes it: a string system prompt is one block.
func (k kind) systemBlocks(raw []byte) []string {
	s := k.scan(raw).system // system, or a Responses body's instructions
	switch {
	case s.IsArray():
		var out []string
		s.ForEach(func(_, v gjson.Result) bool { out = append(out, v.Raw); return true })
		return out
	case s.Exists():
		return []string{s.Raw}
	}
	return nil
}

// systemOps explains the system section. The forwarded body has the client's blocks, any block
// possibly relabelled in place (headttl). Nothing in the proxy changes the system block count, so
// a count change is one this reporter cannot explain: the sum check says so.
func systemOps(cl, fw []string) []accountant.Operation {
	var ops []accountant.Operation
	if len(fw) != len(cl) {
		return nil
	}
	for i, j := 0, 0; i < len(cl); i, j = i+1, j+1 {
		pos := accountant.Position{Section: accountant.SectionSystem, Index: i}
		switch {
		case cl[i] == fw[j]:
		case headTTLRelabelled(cl[i], fw[j]):
			// The library finds the head by the prefix "headttl:" (design §4.4), not "cg:". Its state is per
			// thread, so the thread part of the spelled-out form is not needed to keep two heads apart.
			ops = append(ops, relabelled(envelopeOpID(OpHeadTTL, pos, len(cl[i]), len(fw[j]), TextChangeID("headttl:", textOf(cl[i]))), cl[i], fw[j]))
		default:
			// An in-place edit that is no relabel: the declaration filter taking a skill out of the listing.
			// Only the Responses wire keeps that listing in the system section (instructions, skills.LocateResponses);
			// the other wires keep it in messages, so their system blocks change in place only by the relabel.
			ops = append(ops, fingerprinted(envelopeOp("toolfilter", pos, len(cl[i]), len(fw[j]), TextChangeID("system-rewritten:", textOf(cl[i]))), cl[i], fw[j]))
		}
	}
	return ops
}

// withHeadTTL is client with its cache mark relabelled to 1h, when forwarded carries a 1h mark and the
// client's did not: the bytes upgradeHeadTTL leaves a block before anything else rewrites it. It is
// client itself when there is no relabel to explain.
//
// It relies on upgradeHeadTTL (apply/headttl.go) only ever relabelling a mark the client already
// sent. If that function learns to ADD a mark where the client had none, headTTLRelabelled is false
// for it, the relabel is absorbed into the split or the rewrite again, and the library never books
// the 1h premium. Change both together.
func withHeadTTL(client, forwarded string) string {
	if !headTTLRelabelled(client, forwarded) {
		return client
	}
	out, err := sjson.Set(client, "cache_control.ttl", "1h")
	if err != nil {
		return client
	}
	return out
}

// withoutHeadTTL splits a tools declaration's change at the relabel: mid is the forwarded declaration
// without the 1h label, the bytes the declaration's own rewrite produced. ok is false when the
// forwarded declaration carries no relabel. When relabelling the client's declaration gives the
// forwarded one exactly, mid is the client's, and the change is the relabel alone.
func withoutHeadTTL(client, forwarded string) (mid string, ok bool) {
	if !headTTLRelabelled(client, forwarded) {
		return "", false
	}
	if withHeadTTL(client, forwarded) == forwarded {
		return client, true
	}
	mid, err := sjson.Delete(forwarded, "cache_control.ttl")
	if err != nil {
		return "", false
	}
	return mid, true
}

// headTTLRelabelled is true when the forwarded mark asks for 1h and the client's did not.
func headTTLRelabelled(client, forwarded string) bool {
	cc := gjson.Get(client, "cache_control")
	return cc.IsObject() && cc.Get("ttl").String() != "1h" && gjson.Get(forwarded, "cache_control.ttl").String() == "1h"
}

func textOf(raw string) string {
	r := gjson.Parse(raw)
	if r.Type == gjson.String {
		return r.String()
	}
	return r.Get("text").String()
}

// envelopeOp is one rewrite with the ChangeID cg:<component>:<key>.
func envelopeOp(component string, at accountant.Position, before, after int, key string) accountant.Operation {
	return envelopeOpID(component, at, before, after, "cg:"+component+":"+key)
}

func envelopeOpID(component string, at accountant.Position, before, after int, changeID string) accountant.Operation {
	return accountant.Operation{
		Kind:       accountant.KindRewrite,
		Operator:   Operator(component),
		At:         at,
		SizeBefore: accountant.Size{Bytes: before},
		SizeAfter:  accountant.Size{Bytes: after},
		ChangeID:   changeID,
	}
}

// messageOps explains a change to the messages array that an edit AFTER the pipeline made, and that
// no component reported: tool deferral puts its names list at messages[1], either appended to a system
// message already there or as a new one (tooldefer placeList). before is the body the edit read and
// after the one it produced. A new message is a splice that inserts one; an appended list is a rewrite
// in place of that message. When the two arrays are the same length, it returns one rewrite op per changed
// message. Any other change (a different length by more than one, or a non-insertion) returns nil, and the sum check says so. The operator is
// the edit's own. The operator can also be a registered component (toolfilter, for the skill removal that runs
// before the pipeline). It does not collide with the component's pipeline operations, because the ChangeID
// keys differ: "msg-rewritten:<index>" here, and a content hash of the change there.
//
// The ChangeID of an in-place rewrite is the message index only. The bytes of b[i] are not part of it:
// they carry a cache mark in the pre-edit bytes (the tail breakpoint apply adds, or the client's own), and the mark moves from one request to the next while the
// deferral stays the same. A ChangeID that followed those bytes gave the same change a new ID on each
// move, the library could not replace the old operation, and the sum check failed (#1138).
func (k kind) messageOps(operator string, before, after []byte) []accountant.Operation {
	// scan's messages: a Responses body's input items, so the positions are Body's positions.
	b, a := k.scan(before).messages.Array(), k.scan(after).messages.Array()
	switch {
	case len(a) == len(b)+1:
		i := 0
		for i < len(b) && b[i].Raw == a[i].Raw {
			i++
		}
		for j := i; j < len(b); j++ {
			if b[j].Raw != a[j+1].Raw {
				return nil // not a single insertion
			}
		}
		op := envelopeOp(operator, accountant.Position{Section: accountant.SectionMessages, Index: i},
			0, len(a[i].Raw), "msg-inserted:"+strconv.Itoa(i))
		op.MessageSplice = &accountant.MessageSplice{At: i, Removed: 0, Inserted: 1}
		SetSpliceLists(&op, nil, [][]byte{[]byte(a[i].Raw)})
		return []accountant.Operation{op}
	case len(a) == len(b):
		var ops []accountant.Operation
		for i := range b {
			if b[i].Raw != a[i].Raw {
				ops = append(ops, fingerprinted(envelopeOp(operator, accountant.Position{Section: accountant.SectionMessages, Index: i},
					len(b[i].Raw), len(a[i].Raw), "msg-rewritten:"+strconv.Itoa(i)), []byte(b[i].Raw), []byte(a[i].Raw)))
			}
		}
		return ops
	}
	return nil
}

// fingerprinted sets the fingerprint of an in-place change from the item's bytes before and after it.
// before and after are a string or a []byte.
func fingerprinted[B, A string | []byte](op accountant.Operation, before B, after A) accountant.Operation {
	SetFingerprint(&op, []byte(before), []byte(after))
	return op
}

// relabelled is fingerprinted for a relabel to 1h: it also sets SetsTTL.
func relabelled[B, A string | []byte](op accountant.Operation, before B, after A) accountant.Operation {
	SetRelabel(&op, "1h", []byte(before), []byte(after))
	return op
}
