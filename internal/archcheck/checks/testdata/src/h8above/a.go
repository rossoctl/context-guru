package h8above

// The import below reaches a host only through a marked import. The marker breaks the chain: no want.
import "h8marked"

var _ = h8marked.Z
