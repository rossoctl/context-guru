// Package gjson is a stub of github.com/tidwall/gjson for the archcheck testdata.
package gjson

type Result struct{}

func Get(json, path string) Result             { return Result{} }
func GetBytes(json []byte, path string) Result { return Result{} }
func (Result) Get(path string) Result          { return Result{} }
func (Result) String() string                  { return "" }
