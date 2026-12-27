package config

import (
	"strings"
	"testing"
)

// TestEventsDisabledByDefault: a config with no events block loads, and the stream is off.
func TestEventsDisabledByDefault(t *testing.T) {
	c, err := LoadBytes([]byte("preset: off\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Events.Enabled {
		t.Fatalf("events should be off by default")
	}
}

// TestEventsDisabledSkipsValidation: a disabled block with no endpoint or key still loads. A parked
// configuration is legitimate, the same rule CacheConfig.validate uses for disabled flags.
func TestEventsDisabledSkipsValidation(t *testing.T) {
	_, err := LoadBytes([]byte("events:\n  enabled: false\n"))
	if err != nil {
		t.Fatalf("a disabled events block must load: %v", err)
	}
}

// TestEventsEnabledRequiresEndpoint: with the stream on, a missing endpoint is a load error.
func TestEventsEnabledRequiresEndpoint(t *testing.T) {
	_, err := LoadBytes([]byte("events:\n  enabled: true\n  hash_key_file: /k\n  hash_key_id: k1\n"))
	if err == nil || !strings.Contains(err.Error(), "endpoint is required") {
		t.Fatalf("expected endpoint-required error, got %v", err)
	}
}

// TestEventsEnabledRequiresHTTPS: an http endpoint on a non-loopback host is refused, because the
// bearer token would cross the network in clear.
func TestEventsEnabledRequiresHTTPS(t *testing.T) {
	_, err := LoadBytes([]byte("events:\n  enabled: true\n  endpoint: http://collector.example:4318\n  hash_key_file: /k\n  hash_key_id: k1\n"))
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected https error, got %v", err)
	}
}

// TestEventsEnabledAllowsHTTPLoopback: http is allowed for a loopback host, so a test collector works.
func TestEventsEnabledAllowsHTTPLoopback(t *testing.T) {
	_, err := LoadBytes([]byte("events:\n  enabled: true\n  endpoint: http://127.0.0.1:4318\n  hash_key_file: /k\n  hash_key_id: k1\n"))
	if err != nil {
		t.Fatalf("http loopback endpoint should load: %v", err)
	}
}

// TestEventsEnabledRequiresHashKeyFile: with the stream on, a missing key file is a load error,
// because every id in a record is a keyed hash.
func TestEventsEnabledRequiresHashKeyFile(t *testing.T) {
	_, err := LoadBytes([]byte("events:\n  enabled: true\n  endpoint: https://c.example:4318\n  hash_key_id: k1\n"))
	if err == nil || !strings.Contains(err.Error(), "hash_key_file is required") {
		t.Fatalf("expected hash_key_file-required error, got %v", err)
	}
}

// TestEventsEnabledRejectsBadHashKeyID: a hash_key_id that breaks the §6.1 format is refused.
func TestEventsEnabledRejectsBadHashKeyID(t *testing.T) {
	_, err := LoadBytes([]byte("events:\n  enabled: true\n  endpoint: https://c.example:4318\n  hash_key_file: /k\n  hash_key_id: 'Bad ID!'\n"))
	if err == nil || !strings.Contains(err.Error(), "hash_key_id") {
		t.Fatalf("expected hash_key_id format error, got %v", err)
	}
}

// TestEventsEnabledValid: a complete, valid events block loads and its fields round-trip.
func TestEventsEnabledValid(t *testing.T) {
	c, err := LoadBytes([]byte("events:\n  enabled: true\n  endpoint: https://c.example:4318\n  token: secret\n  hash_key_file: /etc/cg/hash.key\n  hash_key_id: prod-1\n"))
	if err != nil {
		t.Fatalf("valid events block should load: %v", err)
	}
	e := c.Events
	if !e.Enabled || e.Endpoint != "https://c.example:4318" || e.Token != "secret" ||
		e.HashKeyFile != "/etc/cg/hash.key" || e.HashKeyID != "prod-1" {
		t.Fatalf("events fields did not round-trip: %+v", e)
	}
}

// TestEventsPrefixAtMessagesDisabledByDefault: a config with no events.prefix_at_messages key
// loads with the flag off, matching the accountant option's own default (accountant#243).
func TestEventsPrefixAtMessagesDisabledByDefault(t *testing.T) {
	c, err := LoadBytes([]byte("preset: off\n"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Events.PrefixAtMessages {
		t.Fatalf("events.prefix_at_messages should be off by default")
	}
}

// TestEventsPrefixAtMessagesRoundTrips: setting events.prefix_at_messages true round-trips, the
// same way the other events.* fields do.
func TestEventsPrefixAtMessagesRoundTrips(t *testing.T) {
	c, err := LoadBytes([]byte("events:\n  enabled: true\n  endpoint: https://c.example:4318\n  hash_key_file: /etc/cg/hash.key\n  hash_key_id: prod-1\n  prefix_at_messages: true\n"))
	if err != nil {
		t.Fatalf("valid events block should load: %v", err)
	}
	if !c.Events.PrefixAtMessages {
		t.Fatalf("events.prefix_at_messages did not round-trip")
	}
}
