package apply

// Context Guru's own skills (package cgskills): out of the skills listing in every preset below
// ultrahigh, and sized, for the accountant, in the requests that carry them.
//
// The `off` preset is a pure passthrough: its pipeline runs no component (Pipeline.Empty), and then this
// file does nothing at all. No line is removed and no row is made.
//
// # The removal reuses the declaration filter
//
// A cg-skill is a line of the skills listing, so removing it is the same edit as `skill__<name>` in
// toolfilter's `remove`: filterSkillListingWithAdapter, with its prose gate and its fail-open rules.
// This file only decides WHICH names to hand to it. It does not run a second filter. The decision is
// the name: a listed skill whose name starts with `cg-skills:` (cgskills.Is). No text is read.
//
// What it does not share is the books. The removal of a skill the user chose is a saving. The removal
// of a cg-skill is not: those lines exist only because Context Guru ships them, so taking them out
// returns the request to what it was without them. It is therefore NOT added to the filtered-declaration
// counters (Trace.FilteredDecl*), which the dashboard and the ledger read as a saving.
//
// The two books differ on purpose. A user's own `skill__cg-skills:<name>` in toolfilter's `remove` IS a saving:
// the user chose to remove a skill that was in their context. The automatic removal books none: it takes out
// what Context Guru itself would have added. If both name the same line, the user's entry runs first and
// books it, and the automatic step finds nothing left to count. It is counted
// in Trace.CGSkills.Removed, and the accountant sees no operation for it. Instead the client body the
// accountant reads loses the same lines (ClientForAccountant), so the two bodies tie and nothing is booked.
//
// # Determinism
//
// The only input is the configuration (Pipeline.KeepCGSkills), the same on every turn of a session. So
// the listing is the same on every turn, and the prefix is edited once, on the first request. A switch of
// the preset in a running session changes the listing, so it breaks the prompt cache once. That is the
// same one-time cost as switching `remove` on.
//
// # Only the chat wire
//
// The Responses wire keeps its listing in `instructions`, and the accountant reads an edit there as a
// toolfilter saving (accwire systemOps). No client of that wire lists cg-skills, so the step is off
// there (envelopeAdapter.cgSkills). That is the fallback: the request is untouched and the row is empty.

import (
	"bytes"
	"strings"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/cgskills"
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/effortoffer"
	"github.com/rossoctl/context-guru/internal/skills"
	"github.com/rossoctl/context-guru/internal/tokens"
	"github.com/tidwall/gjson"
)

// removeCGSkills takes the cg-skills out of the skills listing when the pipeline's config says so
// (Pipeline.KeepCGSkills is false), and returns how many lines went. The caller has handled a bypassed request. Fails open: any doubt returns the
// body untouched and 0.
func removeCGSkills(body []byte, pipe *components.Pipeline, wire envelopeAdapter) (out []byte, removed int) {
	if pipe.Empty() || !wire.cgSkills() || pipe.KeepCGSkills() {
		return body, 0
	}
	return dropCGSkillLines(body, wire)
}

// dropCGSkillLines is the removal itself, with no config check: every listed cg-skill line goes.
func dropCGSkillLines(body []byte, wire envelopeAdapter) (out []byte, removed int) {
	// Every request has no cg-skill, so the cheap byte search comes first: the prefix survives JSON
	// escaping, and a body without it needs no parse.
	if !bytes.Contains(body, []byte(cgskills.Prefix)) {
		return body, 0
	}
	var drop []string
	for _, e := range listedSkills(body, wire).l.Entries {
		if cgskills.Is(e.Name) {
			drop = append(drop, skills.RemovePrefix+e.Name)
		}
	}
	if len(drop) == 0 {
		return body, 0
	}
	out, _, removed, _ = filterSkillListingWithAdapter(body, drop, wire)
	return out, removed
}

// ClientForAccountant is the client body as the accountant must read it: the body the agent sent, less the
// cg-skills lines that removeCGSkills took out of this request (Trace.CGSkills.Removed, passed as removed).
//
// Only the chat wire: removed is above 0 only there (envelopeAdapter.cgSkills is false on the Responses
// wire), so the chat adapter is the right reader whenever this does any work.
//
// The accountant ties the client body to the forwarded body by section sizes (the sum check), and it
// prices each reported change as a saving. The removal of a cg-skill is no saving and no operation reports
// it, so the two bodies would differ by its bytes and the check would fail. Taking the same lines out of the
// client body makes the removal part of what the client "sent", as if the agent had not listed them.
// The accountant books nothing for it, and the pipeline's operations (which ran on the body without the
// lines) have their sizes against it.
//
// A user's own `skill__cg-skills:<name>` in toolfilter's `remove` takes a line out before the automatic step, so
// this finds more lines than removed. All of them go from the client body: the user's own removal is no more
// reported to the accountant than the automatic one (see #1732), and the request
// ties. Fewer lines than removed is a mismatch.
//
// Fails open: when the request removed none, or this finds fewer lines than it removed, it returns orig. The accountant then sees the old bodies, and the sum check says so as before.
func ClientForAccountant(orig []byte, removed int) (client []byte) {
	client = orig
	if removed <= 0 {
		return
	}
	defer func() {
		if recover() != nil {
			client = orig
		}
	}()
	if out, n := dropCGSkillLines(orig, chatEnvelopeAdapter{}); n >= removed {
		client = out
	}
	return
}

// AccountantClient is the client body as the accountant must read it for a request whose trace is tr: the
// body the agent sent, less the cg-skills lines the request had removed (ClientForAccountant), plus the effort
// guide block when apply added it (Trace.EffortGuide). It is ClientForAccountant for a host that also runs the
// effort experiment.
//
// The guide is no operation and no saving: it is text Context Guru adds. So the client body "sent" it, the
// two bodies tie by section sizes, and the accountant books nothing for it. Its bytes are in
// Trace.EffortGuide, for a later price. Fails open: when the guide cannot be added to orig, it returns orig as
// ClientForAccountant gave it, and the sum check says so as before.
func AccountantClient(orig []byte, tr Trace) []byte {
	client := ClientForAccountant(orig, tr.CGSkills.Removed)
	if tr.EffortGuide.Present() {
		if with, ok := effortoffer.WithGuide(client); ok {
			client = with
		}
	}
	return client
}

// listing is a parsed skills listing.
type listing struct{ l skills.Listing }

// listedSkills parses the listing of body, through the one finder the filter and the dashboard use. An
// empty result means there is none.
func listedSkills(body []byte, wire envelopeAdapter) listing {
	_, text := wire.skillListingPath(body)
	if text == "" {
		return listing{}
	}
	_, rest, _, ok := splitListing(text)
	if !ok {
		return listing{}
	}
	l := skills.Parse(rest)
	return listing{l: l}
}

// measureCGSkills sizes what the cg-skills add to a request: their lines in the listing, and the
// bodies of the cg-skills the model loaded. It reads the model id and skill NAMES. For a loaded
// skill it reads the size of the text part that carries the body, and never the text itself, except to
// tell it starts with the client's marker. Counts and sizes only, nothing kept. removed is how many
// listing lines removeCGSkills took out of this request.
func measureCGSkills(body []byte, pipe *components.Pipeline, client agent.Client, wire envelopeAdapter, removed int) (row cgskills.Row) {
	if pipe.Empty() || !wire.cgSkills() {
		return cgskills.Row{}
	}
	defer func() { // a size is a side figure: a panic here costs the figure, never the request
		if recover() != nil {
			row = cgskills.Row{Removed: removed} // only the measured figures reset; the removal did happen
		}
	}()
	if !bytes.Contains(body, []byte(cgskills.Prefix)) {
		return cgskills.Row{Removed: removed}
	}
	row.Removed = removed
	li := listedSkills(body, wire)
	for _, e := range li.l.Entries {
		if !cgskills.Is(e.Name) {
			continue
		}
		// The entry's own lines. The last entry of a listing also holds the blank line before the end marker, which
		// is a separator and not part of the entry. So ListingBytes can be 1 byte (2 as JSON) lower than the filter's
		// removedBytes for the same last line: the filter counts that blank line because it removes it, and this
		// row counts what a kept line adds. Nothing compares the two.
		txt := strings.TrimRight(li.l.Text(e), "\n")
		row.ListingEntries++
		row.ListingBytes += jsonStringLen(txt)
		row.ListingTokens += tokens.Count(txt)
	}
	row.LoadedSkills, row.LoadedBytes, row.LoadedTokens = loadedCGSkills(body, client.SkillLoad())
	if row.Present() {
		row.Model = gjson.GetBytes(body, "model").String()
	}
	return row
}

// loadedCGSkills finds the cg-skill bodies the transcript holds. A skill is loaded by a call of the Skill
// tool; its argument names the skill, and the body comes back as a text part of the user turn(s) that
// answer the call, starting with the client's marker (agent.SkillLoad). The name is read off the CALL, so
// no body text decides which skill it is.
//
// The k-th Skill call of an assistant turn owns the k-th body part after it. When the counts differ (a
// reload notice instead of a body, a compaction) the turn is skipped: it sizes nothing rather than
// the wrong part.
func loadedCGSkills(body []byte, rule agent.SkillLoad) (skillsLoaded, bytesLoaded, tokensLoaded int) {
	msgs := gjson.GetBytes(body, "messages").Array()
	for i, m := range msgs {
		if m.Get("role").String() != "assistant" {
			continue
		}
		var calls []bool // one per Skill call, true for a cg-skill
		any := false
		m.Get("content").ForEach(func(_, blk gjson.Result) bool {
			if blk.Get("type").String() == "tool_use" && blk.Get("name").String() == rule.Tool {
				is := cgskills.Is(rule.CallName(blk))
				calls, any = append(calls, is), any || is
			}
			return true
		})
		if !any {
			continue
		}
		var parts []string
		for j := i + 1; j < len(msgs) && msgs[j].Get("role").String() == "user"; j++ {
			c := msgs[j].Get("content")
			if c.Type == gjson.String {
				if hasMarker(c.String(), rule.BodyPrefix) {
					parts = append(parts, c.String())
				}
				continue
			}
			c.ForEach(func(_, blk gjson.Result) bool {
				if t := blk.Get("text"); blk.Get("type").String() == "text" && t.Type == gjson.String && hasMarker(t.String(), rule.BodyPrefix) {
					parts = append(parts, t.String())
				}
				return true
			})
		}
		if len(parts) != len(calls) {
			continue
		}
		for k, is := range calls {
			if is {
				skillsLoaded++
				bytesLoaded += jsonStringLen(parts[k])
				tokensLoaded += tokens.Count(parts[k])
			}
		}
	}
	return skillsLoaded, bytesLoaded, tokensLoaded
}

// hasMarker reports whether a text part starts with the client's skill-body marker. A part with no
// marker is not a body (the reload notice is one).
func hasMarker(text, prefix string) bool {
	if prefix == "" {
		return false
	}
	for i := 0; i < len(text) && i < 8; i++ { // skip leading white space only
		if c := text[i]; c != ' ' && c != '\n' && c != '\t' && c != '\r' {
			return len(text)-i >= len(prefix) && text[i:i+len(prefix)] == prefix
		}
	}
	return false
}
