package apply

import (
	"github.com/rossoctl/context-guru/components"
	"github.com/rossoctl/context-guru/components/reformat"
)

// envelopeAdapter supplies only wire-shape readers. The decisions about which
// declarations to remove, and how to report them, remain shared.
type envelopeAdapter interface {
	pendingCallFor([]byte, map[string]bool, map[string]bool) bool
	proseRegion([]byte) string
	skillListingPath([]byte) (string, string)
	// cgSkills says Context Guru's own skills are handled on this wire (apply/cgskills.go): the chat wire
	// only.
	cgSkills() bool
}

// transformEnvelope is the shared host for components that operate on fields
// outside the normalized message view. Shape differences belong in the small
// wire readers used by the transforms, not in separate component algorithms.
// It runs before an adapter records any write-back path or byte offset.
//
// cgRemoved is how many of Context Guru's own skills (package cgskills) it took out of the listing. That
// is no saving: it is returned apart from the filtered-declaration counters, which a host reads as one.
func transformEnvelope(body []byte, pipe *components.Pipeline, bypass bool, wire envelopeAdapter) (out []byte, toolSchema bool, filteredTokens, filteredDecls, filteredBytes, cgRemoved int) {
	out = body
	if bypass || pipe == nil {
		return
	}
	if pipe.Has("toolschema") {
		out, toolSchema = reformat.CompactToolSchemas(out)
	}
	if tf, ok := pipe.Find("toolfilter").(interface{ Removed() []string }); ok {
		var declBytes, skillBytes int
		out, filteredTokens, filteredDecls, declBytes = filterDeclarationsWithAdapter(out, tf.Removed(), wire)
		var skillTokens, skillDecls int
		out, skillTokens, skillDecls, skillBytes = filterSkillListingWithAdapter(out, tf.Removed(), wire)
		filteredTokens += skillTokens
		filteredDecls += skillDecls
		// The bytes of the removed declarations and skill lines, as serialized: the same removal that filteredTokens
		// counts (#1533). Not the body shrink, which would include any re-serialization of the body.
		filteredBytes = declBytes + skillBytes
	}
	// After the user's own list, so a skill the user already removed is not counted twice. It runs with or
	// without a toolfilter: the `off` preset has none.
	out, cgRemoved = removeCGSkills(out, pipe, wire)
	return
}
