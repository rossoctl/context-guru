package lifecycle

import "net/http"

// RetryStep is the next resend of a refused round-0 request.
type RetryStep int

const (
	// RetryNone: send nothing more. The answer in hand goes to the client.
	RetryNone RetryStep = iota
	// RetryEffort: send the body from before the effort marker, without the beta header.
	RetryEffort
	// RetryDeferral: send the request from before tool deferral (it has no marker either).
	RetryDeferral
)

// Retries is what a round-0 request carries that a refusal can blame, and that a resend has not
// yet taken out. The order of the resends is fixed here, so no host codes it by hand:
//
//  1. the effort marker first: its original is the body from before the marker, so it keeps tool
//     deferral on, and a refusal that is deferral's shows again on the next step;
//  2. tool deferral second: its original has no marker either, so it drops both.
//
// The host asks Next after each answer, sends what it names, and calls After with the step.
type Retries struct {
	// Marker: the request carries an effort marker (Prepared.EffortOffer.Applied > 0).
	Marker bool
	// Deferral: tool deferral changed the request.
	Deferral bool
}

// Next gives the next resend for an answer. status is the HTTP status of the last answer, and 0
// when the send failed in transport. Only a 400 or a 422 is a refusal.
func (r Retries) Next(status int) RetryStep {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return RetryNone
	}
	switch {
	case r.Marker:
		return RetryEffort
	case r.Deferral:
		return RetryDeferral
	}
	return RetryNone
}

// After gives what the request still carries once step was sent.
func (r Retries) After(step RetryStep) Retries {
	switch step {
	case RetryEffort:
		r.Marker = false
	case RetryDeferral:
		r.Marker, r.Deferral = false, false
	}
	return r
}
