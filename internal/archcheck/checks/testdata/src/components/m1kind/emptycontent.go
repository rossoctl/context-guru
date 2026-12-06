package m1kind

import "github.com/rossoctl/context-guru/components"

func init() { components.Register("emptycontent", newEmpty) } // want `component emptycontent: docs/data-dependence/components/emptycontent.md says it keeps customer content, but no content reaches`

func newEmpty(raw []byte) (any, error) { return nil, nil }
