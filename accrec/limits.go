package accrec

import "github.com/rossoctl/context-guru/compactionpoint"

// ClientLimits turns what a host resolved for one request into the accountant's RequestMeta.Window and
// RequestMeta.CompactionPoint (R58). The accountant gets numbers only. The rules are in
// compactionpoint.Limits.ForAccountant. A host that has an apply.Trace copies Trace.Limits instead.
func ClientLimits(window int, exact bool, p compactionpoint.Point) (w, cp int) {
	return compactionpoint.PointLimits(window, exact, p).ForAccountant()
}
