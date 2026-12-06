package m1kind

import "github.com/rossoctl/context-guru/components"

func init() { components.Register("alpha", newAlpha) } // row kind: none

func newAlpha(raw []byte) (any, error) { return nil, nil }
