package accrec

// BuildToolUseBy counts §6.6's resp.tool_use_by (docs/events/events.md) from the response's own
// tool-call names, in the same raw-name space trigger.tool_results_by and tools.decl use (the
// events module's own toolKeyMap resolves each key to its real tool key against Host.ToolDecls,
// exactly as it already does for the trigger side; this package never computes a tool key).
//
// names is proxy's own Usage.ToolUseNames: a best-effort read off the (possibly sniffed, not
// exhaustive) response bytes, already used today to classify what a thread waits on
// (waitcause.ClassifyWaitingFor). It is not re-derived here, only counted: a nil or empty names
// gives a nil map (E4: the module emits no resp.tool_use_by attribute for an empty map, so no
// behavior changes between "no tool calls" and "not known" -- the spec's own type has no presence
// flag for this field, so this host reports what it has rather than add one of its own).
func BuildToolUseBy(names []string) map[string]int {
	if len(names) == 0 {
		return nil
	}
	by := make(map[string]int, len(names))
	for _, n := range names {
		if n == "" {
			continue
		}
		by[n]++
	}
	if len(by) == 0 {
		return nil
	}
	return by
}
