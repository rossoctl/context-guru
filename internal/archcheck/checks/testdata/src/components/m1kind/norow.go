package m1kind

import "github.com/rossoctl/context-guru/components"

func init() { components.Register("norow", newNoRow) } // want `the m1 index has no row for component "norow"`

func newNoRow(raw []byte) (any, error) { return nil, nil }
