package schema

// A source package: a wire name that the index lacks is reported, so that a stale index shows in the vet run.
var known = "stop_reason"
var fresh = "new_wire_field"       // want `the h3 index lacks the wire field "new_wire_field"`
var path = "usage.brand_new_token" // want `the h3 index lacks the wire field "brand_new_token"`
var plain = "type"
var label = "usage_at"
