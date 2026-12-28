package h7host

import (
	"net/http"
	"strings"

	"h7liba"
	"h7libb"
	"h7libc"
	"h7libg"
	"h7libo"
	"proxy/h7host2"
)

// Hit calls 3 library packages. Each result feeds the next call.
func Hit(s string) string { // want `Hit runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record in a fixed order; move the sequence into a library function so every host in this module gets it`
	r := h7liba.Parse(s)
	ok := h7libb.Decide(r.N)
	return h7libc.Record(ok)
}

// HitNested has the three calls inside each other, with no local variable.
func HitNested(s string) string { // want `HitNested runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record`
	return h7libc.Record(h7libb.Decide(h7liba.Parse(s).N))
}

// HitReceiver links the first step to the second through a method receiver.
func HitReceiver(s string) string { // want `HitReceiver runs library steps h7liba\.Parse -> h7liba\.Req\.Do -> h7libb\.Decide -> h7libc\.Record`
	n := h7liba.Parse(s).Do()
	return h7libc.Record(h7libb.Decide(n))
}

// HitThroughHostAndStd passes the value through a std function and a host function.
func HitThroughHostAndStd(s string) string { // want `HitThroughHostAndStd runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record`
	r := h7liba.Parse(strings.TrimSpace(s))
	n := local(r)
	return h7libc.Record(h7libb.Decide(n))
}

func local(r h7liba.Req) int { return r.N + 1 }

// HitClosure has the middle step inside a function literal.
func HitClosure(s string) string { // want `HitClosure runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record`
	r := h7liba.Parse(s)
	f := func() bool { return h7libb.Decide(r.N) }
	return h7libc.Record(f())
}

// HitTuple takes the first value from a multi-value assignment.
func HitTuple(s string) string { // want `HitTuple runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record`
	var r, err = h7liba.Parse(s), error(nil)
	_ = err
	ok := h7libb.Decide(r.N)
	return h7libc.Record(ok)
}

// HitField links the steps through a field that the host writes.
func HitField(s string) string { // want `HitField runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record`
	var in struct{ N int }
	in.N = h7liba.Parse(s).N
	return h7libc.Record(h7libb.Decide(in.N))
}

// Marked is a hit that a marker covers.
//
//arch:ok h7 the order is pinned by a test
func Marked(s string) string {
	r := h7liba.Parse(s)
	return h7libc.Record(h7libb.Decide(r.N))
}

// FanOut calls 3 library packages and no result feeds another call. Not a chain.
func FanOut() (int, int, int) {
	return h7liba.Parse("a").N, h7libb.Count(), h7libc.Count()
}

// TwoPackages has a chain of 3 steps in 2 packages.
func TwoPackages(s string) bool {
	r := h7liba.Other(h7liba.Parse(s))
	return h7libb.Decide(r.N)
}

// TwoSteps has a chain of 2 steps.
func TwoSteps(s string) string {
	return h7libc.Record(h7libb.Decide(len(s)))
}

// Overwrite loses the first result before the next step: not a chain from the first call.
func Overwrite(s string) string {
	n := h7liba.Parse(s).N
	n = 5
	return h7libc.Record(h7libb.Decide(n))
}

// ThroughGenericHelper has a generic helper in the middle. It passes the value on and is no step.
func ThroughGenericHelper(s string) bool {
	n := h7liba.Parse(s).N
	n = h7libg.Pass(n)
	return h7libb.Decide(n)
}

// ThroughGenericMethod uses a generic method: not a step.
func ThroughGenericMethod(s string) string {
	var rep h7libg.Report
	rep.Gate(h7libc.Record(h7libb.Decide(len(s))))
	return rep.Label
}

// ThroughHostPackage has a function of another host package in the middle. It is no step, so the
// chain has 2 steps.
func ThroughHostPackage(s string) bool {
	r := h7liba.Parse(s)
	return h7libb.Decide(h7host2.Mid(r))
}

// Handler is a plain handler: decode, one call, encode. Its chain has 3 steps. Not a hit.
func Handler(w http.ResponseWriter, r *http.Request) {
	req := h7liba.Parse(r.URL.Path)
	res := h7libb.Decide(req.N)
	w.Write([]byte(h7libc.Record(res)))
}

// BigHandler is a handler with a chain of 4 steps. It does more than one call.
func BigHandler(w http.ResponseWriter, r *http.Request) { // want `BigHandler runs library steps h7liba\.Parse -> h7liba\.Req\.Do -> h7libb\.Decide -> h7libc\.Record`
	req := h7liba.Parse(r.URL.Path)
	res := h7libb.Decide(req.Do())
	w.Write([]byte(h7libc.Record(res)))
}

// Server has a handler method with the same rule.
type Server struct{}

func (Server) serve(w http.ResponseWriter, r *http.Request) { // want `Server\.serve runs library steps`
	req := h7liba.Parse(r.URL.Path)
	res := h7libb.Decide(req.Do())
	w.Write([]byte(h7libc.Record(res)))
}

// NotAHandler has the request but one more parameter. The handler rule does not apply.
func NotAHandler(w http.ResponseWriter, r *http.Request, s string) { // want `NotAHandler runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record`
	req := h7liba.Parse(s)
	w.Write([]byte(h7libc.Record(h7libb.Decide(req.N))))
}

// TieNames has two chains with the same packages, the same length and the same first step. The
// names decide: Decide comes before Decide2, although Decide2 is read first.
func TieNames(s string) string { // want `TieNames runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Both in a fixed order`
	x := h7liba.Parse(s)
	return h7libc.Both(h7libb.Decide2(x.N), h7libb.Decide(x.N))
}

// TiePosition has two chains with the same packages and the same length. The first step that
// stands earlier in the source decides, not the names: Decide2 sorts after Decide.
func TiePosition(s string) string { // want `TiePosition runs library steps h7liba\.Parse -> h7libb\.Decide2 -> h7libc\.Both in a fixed order`
	x := h7liba.Parse(s)
	y := h7liba.Parse(s + "x")
	return h7libc.Both(h7libb.Decide(y.N), h7libb.Decide2(x.N))
}

// TieSteps has a chain of 3 steps and a chain of 4 steps in the same 3 packages. The longer one wins.
func TieSteps(s string) string { // want `TieSteps runs library steps h7liba\.Parse -> h7liba\.Other -> h7libb\.Decide -> h7libc\.Both in a fixed order`
	x := h7liba.Parse(s)
	y := h7liba.Other(x)
	return h7libc.Both(h7libb.Decide(y.N), h7libb.Decide(x.N))
}

// OptionChain feeds a callback factory into an option constructor and the option into New. The
// two constructors build function values for New: they are no steps. The chain is New -> Decide.
func OptionChain(n int) bool {
	t := h7libo.New(h7libo.WithHook(h7liba.Hook(n)))
	return h7libb.Decide(t.N)
}

// FuncValueViaVariable keeps the callback factory in a variable. The call is no argument, so it
// stays a step: Hook -> New -> Decide. WithHook stands in the argument list of New, so it is no step.
// Only a call that stands directly in an argument list is a value for its callee.
func FuncValueViaVariable(n int) bool { // want `FuncValueViaVariable runs library steps h7liba\.Hook -> h7libo\.New -> h7libb\.Decide`
	h := h7liba.Hook(n)
	t := h7libo.New(h7libo.WithHook(h))
	return h7libb.Decide(t.N)
}

// RealWithCallbackArg has a real chain of 3 steps. A callback in the argument list of another
// call is no step, and the chain keeps its 3 steps.
func RealWithCallbackArg(s string) string { // want `RealWithCallbackArg runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record in a fixed order`
	r := h7liba.Parse(s)
	h7libo.Each(h7liba.Hook(r.N))
	return h7libc.Record(h7libb.Decide(r.N))
}

// FuncNameArg passes a library function as a value. It is not called here: no step.
func FuncNameArg() bool {
	return h7libb.Decide(h7libo.Run(h7libc.Count))
}

// MethodValueArg passes a method value x.M. It is not called here: no step. If it counted, the
// chain Do -> Run -> Decide would be a hit.
func MethodValueArg() bool {
	var r h7liba.Req
	return h7libb.Decide(h7libo.Run(r.Do))
}

// ClosureReturnIsNotAnInput gives Run a literal. The body calls Parse, but Run runs the literal,
// so Parse does not feed Run. The chain is Run -> Decide.
func ClosureReturnIsNotAnInput(s string) bool {
	return h7libb.Decide(h7libo.Run(func() int { return h7liba.Parse(s).N }))
}

// ClosureBodyChain has a chain of 3 steps inside the literal. The host fixes that order, so it
// is a hit.
func ClosureBodyChain(s string) int { // want `ClosureBodyChain runs library steps h7liba\.Parse -> h7libb\.Decide -> h7libc\.Record in a fixed order`
	return h7libo.Run(func() int {
		return len(h7libc.Record(h7libb.Decide(h7liba.Parse(s).N)))
	})
}

// ClosureCapture has a literal that returns a value of the host. That value reaches Run, so the
// chain Parse -> Run -> Decide -> Record stays.
func ClosureCapture(s string) string { // want `ClosureCapture runs library steps h7liba\.Parse -> h7libo\.Run -> h7libb\.Decide -> h7libc\.Record in a fixed order`
	r := h7liba.Parse(s)
	ok := h7libb.Decide(h7libo.Run(func() int { return r.N }))
	return h7libc.Record(ok)
}
