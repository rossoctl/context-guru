package schema

import "net/http"

// IsRefusal reports whether an upstream status is a refusal of the request body: a 400 or a 422.
// A host resends a refused request once without what the library added to it (the effort marker,
// then tool deferral). This is the one place that says which statuses count, so
// lifecycle.Retries, effortoffer.RetryRefused and inband.RetryRefused agree. A status of 0 (a
// transport error) is no refusal.
func IsRefusal(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}
