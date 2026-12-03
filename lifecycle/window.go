package lifecycle

import (
	"context"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/compactionpoint"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/schema"
)

// ResolveWindow is a model's context window and whether the figure is published for that model
// rather than guessed from its family. exact is false for both "unknown" and "a guess": a caller
// that must not act on a guess must not act on an unknown either. A nil resolver gives (0, false).
// Every path of every host reads the window here, so they cannot disagree.
func ResolveWindow(ctx context.Context, r modelinfo.Resolver, model string) (window int, exact bool) {
	if r == nil {
		return 0, false
	}
	w, ex, ok := modelinfo.Exact(r, ctx, model)
	if !ok {
		return 0, false
	}
	return w, ex
}

// ResolveCompactionPoint is C for a model: the compaction point the operator states for it, else the
// built-in table of compactionpoint. window is ResolveWindow's figure.
func ResolveCompactionPoint(ctx context.Context, r modelinfo.Resolver, model string, window int) compactionpoint.Point {
	stated := 0
	if n, found := modelinfo.OperatorCompactionPoint(r, ctx, model); found {
		stated = n
	}
	return compactionpoint.Resolve(model, stated, window)
}

// CompactionSource is everything a host knows for the choice of C. A host fills it from its own
// flags, env and files and calls For for each request. The Claude settings come from a
// compactionpoint.ClaudeReader in Settings, which re-reads at most every 5 minutes (#1629). Bob and
// Codex settings are still read once by the host (ReadBob, ReadCodex take an injected opener). The
// host passes the opener, because only the host can open files.
type CompactionSource struct {
	// UserSettings is true when the user's own client settings apply: a local host, for a request
	// of a client. A hosted host never has them (false).
	UserSettings bool
	// Settings are the user's own settings, read once at start-up.
	Settings compactionpoint.Settings
	// BobWindow gives Bob's own window for a model (0 = not seen). May be nil.
	BobWindow func(model string) int
	// Operator is the operator's table (compaction_point). May be nil.
	Operator modelinfo.Resolver
	// LearnStore is the tenant's store, where the learned points live (#1629). Nil learns nothing.
	// Route is the host's short name for the provider and the wire of the request.
	LearnStore compactionpoint.KV
	Route      string
	// Learner reads the learned points. The zero value uses the real clock.
	Learner compactionpoint.Learner
}

// For is C for one request of client cl (agent.Identify, from the headers, computed once) to model,
// with window from ResolveWindow. Order: the user's own setting for that client, when it changes C;
// else the point learned from the client's own compactions (#1629); else the operator's compaction_point;
// else the assumption (a Claude Code model with a native 1M window, #1629); else the built-in table. A client with no setting, or no
// User-Agent, gets the operator's value or the table. Fail open: an odd value gives the table.
func (s CompactionSource) For(ctx context.Context, cl agent.Client, model string, window int) compactionpoint.Point {
	key := compactionpoint.LearnKeyFor(cl, model, s.Route)
	if s.UserSettings {
		if p, ok := s.Settings.Pick(compactionpoint.ClientOf(cl), model, window, s.BobWindow); ok {
			// The setting wins. A learned value that disagrees is counted and logged, not used.
			s.Learner.NoteDisagreement(s.LearnStore, key, p)
			return p
		}
	}
	if p, ok := s.Learner.Point(s.LearnStore, key, window); ok {
		return p
	}
	// The operator's own statement beats a guess.
	if n, found := modelinfo.OperatorCompactionPoint(s.Operator, ctx, model); found && n > 0 {
		return compactionpoint.Resolve(model, n, window)
	}
	// Assumption (#1629): a Claude Code model with a native 1M window, no setting, nothing learned.
	// A local host reads the user's files. A hosted host has none and assumes the client's default.
	client := compactionpoint.ClientOf(cl)
	assume := compactionpoint.AssumeHosted
	if s.UserSettings {
		assume = func(c compactionpoint.Client, m string, w int) (compactionpoint.Point, bool) {
			return s.Settings.Assume(c, m, w)
		}
	}
	if p, ok := assume(client, model, window); ok {
		return p
	}
	return compactionpoint.For(model)
}

// LearnRoute is the route part of a learned point's key: the provider and the wire of the upstream path.
// The read (CompactionSource.Route) and the write (Fin.Learn) both take it from here, so the two keys
// cannot differ.
func LearnRoute(provider, upstreamPath string) string {
	return compactionpoint.RouteOf(provider, schema.WireFor(provider, upstreamPath))
}
