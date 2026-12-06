package h7host2

import "h7liba"

// Mid is a function of another host package. It is not a library step.
func Mid(r h7liba.Req) int { return r.N }
