package apply

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	bschemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/rossoctl/accountant"
	"github.com/rossoctl/context-guru/accwire"
	"github.com/rossoctl/context-guru/schema"
)

// slotEdit is the final edit that the writeback made for one req.Input slot: a text written at a path inside the
// message (a tool_result block), or the whole message. The fingerprint replays the edits one by one, in the order of
// the operations, to find the bytes of a message between two operations.
type slotEdit struct {
	rel   string // anthropicToolText: the path inside the message
	text  string
	whole []byte // wholeMessage: the new bytes of the message
}

func (e slotEdit) apply(cur []byte) ([]byte, bool) {
	if e.whole != nil {
		return e.whole, true
	}
	nb, err := sjson.SetBytes(cur, e.rel, e.text)
	return nb, err == nil
}

// fpExtra is what the writeback knows beyond the two bodies. A nil fpExtra gives the fingerprint of the bodies alone.
type fpExtra struct {
	// edits is the final edit of each slot, set by the equal-count writeback.
	edits map[int]slotEdit
	// spliceRead is the bytes of each wire message in the removed range of the splice, as the splicing component
	// read them (after every earlier component), set by the OnSpliceInput hook.
	spliceRead map[int][]byte
}

// spliceReadHook returns the components.Ctx.OnSpliceInput hook. It rebuilds, for each wire message that lies
// whole inside the removed run, the bytes the splicing component read: the original message with the text of each of
// its slots as that component saw it. It uses the writeback's own rules (a tool text slot is a text written at its path,
// a whole message slot is its marshal when bifrost round-trips it). A message it cannot rebuild is left out, and
// the splice then gets no lists.
func spliceReadHook(msgs []gjson.Result, slots []slot, x *fpExtra) func(at int, removed []bschemas.ChatMessage) {
	return func(at int, removed []bschemas.ChatMessage) {
		// Only the FIRST splice is read. opsFromRun reports only the first splice of a run and drops a second one, and a
		// second count-changing component reads the input AFTER the first splice: its indexes are not the client's
		// slots, so the rebuild below would map them to the wrong messages. (Today a second splice also fails wireSizes
		// and gives up every operation, but the lists must not depend on that.)
		if x.spliceRead != nil {
			return
		}
		x.spliceRead = map[int][]byte{}
		inRange := func(j int) bool { return j >= at && j < at+len(removed) }
		byWire := map[int][]int{}
		var order []int
		for j := at; j < at+len(removed) && j < len(slots); j++ {
			bi, _, ok := splitSlotPath(slots[j].path)
			if !ok {
				continue
			}
			if _, seen := byWire[bi]; !seen {
				order = append(order, bi)
			}
			byWire[bi] = append(byWire[bi], j)
		}
		for _, bi := range order {
			if bi < 0 || bi >= len(msgs) {
				continue
			}
			whole := true
			for j := range slots { // every slot of this wire message must be in the run
				if b, _, ok := splitSlotPath(slots[j].path); ok && b == bi && !inRange(j) {
					whole = false
					break
				}
			}
			if !whole {
				continue
			}
			cur, ok := []byte(msgs[bi].Raw), true
			for _, j := range byWire[bi] {
				s, m := slots[j], removed[j-at]
				switch s.kind {
				case anthropicSiblingText:
					continue
				case anthropicToolText:
					newText := s.writeTail(schema.MessageText(m))
					if newText == s.preText {
						continue
					}
					_, rel, _ := splitSlotPath(s.path)
					nb, err := sjson.SetBytes(cur, rel, newText)
					if err != nil {
						ok = false
					}
					cur = nb
				default:
					post, err := json.Marshal(m)
					if err != nil {
						ok = false
						break
					}
					if bytes.Equal(post, s.pre) {
						continue
					}
					if !s.lossless() {
						ok = false
						break
					}
					cur = post
				}
				if !ok {
					break
				}
			}
			if ok {
				x.spliceRead[bi] = cur
			}
		}
	}
}

// slotOf is the req.Input slot of an operation, from its ChangeID (cg:<component>:<slot>:<hash>).
func slotOf(o accountant.Operation) (int, bool) {
	p := strings.SplitN(o.ChangeID, ":", 4)
	if len(p) != 4 || p[0] != "cg" {
		return 0, false
	}
	n, err := strconv.Atoi(p[2])
	return n, err == nil
}

// chainFingerprint sets the hashes of 2 or more operations on one message. It replays the slots' final edits in the
// order of the operations, from the message as the pipeline read it, and it sets the hashes only when the last state
// is exactly the forwarded message. Each link's AfterHash is then the next link's BeforeHash. It reports false, and
// sets nothing, when a slot appears twice (one slot changed by 2 components: its middle text is not seen), when an
// edit is not known, or when the replay does not end at the forwarded bytes.
func chainFingerprint(ops []accountant.Operation, ks []int, inB, outB []byte, x *fpExtra) bool {
	if x == nil || x.edits == nil {
		return false
	}
	states := [][]byte{inB}
	cur := inB
	seen := map[int]bool{}
	for _, k := range ks {
		slot, ok := slotOf(ops[k])
		e, known := x.edits[slot]
		if !ok || !known || seen[slot] {
			return false
		}
		seen[slot] = true
		if cur, ok = e.apply(cur); !ok {
			return false
		}
		states = append(states, cur)
	}
	if !bytes.Equal(cur, outB) {
		return false
	}
	for n, k := range ks {
		accwire.SetFingerprint(&ops[k], states[n], states[n+1])
	}
	return true
}
