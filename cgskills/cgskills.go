// Package cgskills holds the rules for Context Guru's own Claude Code skills, the `cg-skills`
// plugin.
//
// The skills cost tokens. Each one adds a line (name and description) to the skills listing of
// every request. A skill the model loads adds its whole body, and every later request carries it
// again. So Context Guru keeps them in the model's context only in the `ultrahigh` preset. In every lower
// preset except `off` Context Guru takes their lines out of the listing. `off` forwards every request
// untouched, so it removes nothing.
//
// # How a cg-skill is known
//
// By its name, never by its text. Claude Code lists a plugin's skill as `<plugin>:<skill>`, so every
// skill of the `cg-skills` plugin starts with `cg-skills:`. The plugin name is ours. No other plugin
// can have it in the same install, and nothing reads a description or a body to decide. A skill
// that is not in that plugin is never touched.
//
// # Where the decision is made
//
// Here and in apply, which every host calls (the proxy, the bifrost adapter, Cortex). The proxy
// holds none of it. The setting is the config key `cg_skills`; see Keep.
package cgskills

import (
	"fmt"
	"strings"
)

// Plugin is the name of the plugin that ships the cg-skills.
const Plugin = "cg-skills"

// Prefix starts the listed name of every cg-skill: the plugin name, a colon.
const Prefix = Plugin + ":"

// Is reports whether a listed skill name is a cg-skill. It reads the name only.
func Is(name string) bool { return strings.HasPrefix(name, Prefix) }

// The values of the config key `cg_skills`. `auto`, the default (the empty string means it), keeps the
// cg-skills when tool deferral is on (the `ultrahigh` preset) and removes them otherwise. `keep` keeps them in
// every preset. `remove` removes them in every preset, `ultrahigh` too.
const (
	modeAuto   = "auto"
	modeKeep   = "keep"
	modeRemove = "remove"
)

// Keep is the one decision on whether the cg-skills stay in the listing. mode is the config key
// `cg_skills`; deferOn says tool deferral is on, which is what the `ultrahigh` preset sets. An unknown
// mode is an error, so a typo in a document is a loud failure when the document is written.
func Keep(mode string, deferOn bool) (bool, error) {
	switch mode {
	case "", modeAuto:
		return deferOn, nil
	case modeKeep:
		return true, nil
	case modeRemove:
		return false, nil
	}
	return false, fmt.Errorf("cg_skills is %q; want auto, keep or remove", mode)
}

// Row is what the cg-skills add to ONE forwarded request. It holds counts and sizes only: no name,
// no description, no body text. The host that prices the request reads it; this package prices
// nothing.
//
// A row is about the request as it goes upstream. After the removal that is the whole truth: a
// request in a lower preset has no listing lines left, so those fields read 0. A skill body that is
// already in the transcript stays, because the history is the client's and is never edited, so the
// loaded fields can be above 0 in any preset.
//
// Sizes come in two units, as for a removed declaration. Bytes are as the body writes them (JSON
// escapes count). They are the input to the accountant's request ratio, the one way to turn bytes
// into tokens. Tokens are Context Guru's own count, for a display; they are not for pricing.
type Row struct {
	// Model is the model id of the request. A cg-skill is priced at the rates of this model.
	Model string `json:"model,omitempty"`
	// ListingEntries is the number of cg-skill lines in the skills listing. These lines are sent on
	// every request.
	ListingEntries int `json:"listing_entries,omitempty"`
	ListingBytes   int `json:"listing_bytes,omitempty"`
	ListingTokens  int `json:"listing_tokens,omitempty"`
	// LoadedSkills is the number of cg-skill bodies the transcript holds: the model loaded the skill
	// with the Skill tool, and the body came back as a message. Every request after the load carries
	// it again.
	LoadedSkills int `json:"loaded_skills,omitempty"`
	LoadedBytes  int `json:"loaded_bytes,omitempty"`
	LoadedTokens int `json:"loaded_tokens,omitempty"`
	// Removed is the number of listing lines this request had taken out. It is not a saving and no
	// host books it as one: the lines exist only because Context Guru ships them.
	Removed int `json:"removed,omitempty"`
}

// Present reports whether the request carries any cg-skill text.
func (r Row) Present() bool { return r.ListingEntries > 0 || r.LoadedSkills > 0 }
