package accrec

import "time"

// TZOffsetMin gives the request's own UTC offset, in minutes, for events.TimingFacts.TZOffsetMin,
// when local is true: the host runs on the user's own machine, so start's zone says something about
// the user. It is nil otherwise (a hosted or central host has no zone of its own user), and nil on a
// zero start. A wrong 0 is worse than an absent value, so the caller passes local only when it can
// prove the host is the user's own machine (context-guru#1911).
func TZOffsetMin(start time.Time, local bool) *int {
	if !local || start.IsZero() {
		return nil
	}
	_, off := start.Zone()
	v := off / 60
	return &v
}
