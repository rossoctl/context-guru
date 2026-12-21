package respfacts

import (
	"fmt"
	"testing"
)

// sseUsage builds a stream from raw usage objects, one data event each.
func sseUsage(usages ...string) []byte {
	s := ""
	for i, u := range usages {
		if i == 0 {
			s += fmt.Sprintf("data: {\"type\":\"message_start\",\"message\":{\"usage\":%s}}\n\n", u)
			continue
		}
		s += fmt.Sprintf("data: {\"type\":\"message_delta\",\"usage\":%s}\n\n", u)
	}
	return []byte(s)
}

const split1h = `"cache_creation_input_tokens":5520,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":5520}`

func TestParseSSEUsageKeepsOneHourWhenFinalEventHasNoSplit(t *testing.T) {
	raw := sseUsage(
		`{"input_tokens":10,`+split1h+`}`,
		`{"input_tokens":10,"output_tokens":5,`+split1h+`}`,
		`{"input_tokens":10,"cache_creation_input_tokens":5520}`,
	)
	u, miss, _ := ParseSSEUsage(raw)
	if miss != MissNone || u.CacheWrite != 5520 || u.CacheWrite1h != 5520 {
		t.Errorf("got %+v miss=%v; want CacheWrite=5520 CacheWrite1h=5520", u, miss)
	}
}

// TestParseSSEUsageLaterSmallerCacheWriteNeverLowersTheMerge pins an intentional policy change
// (context-guru#1599 Part 1, delta 4, accountant#150 phase 5 item 2): CacheWrite and CacheWrite1h
// are now each the MAXIMUM seen across every event of the stream, via accountant/host/usage.Merger,
// the same policy this package already used for Output (a later event that reports LESS must not
// lower what an earlier one already established — see TestStreamedUsageReadsTheTrueSplit's "output
// keeps the larger count" case). This test used to pin the OPPOSITE rule: a later event with its own
// input count wholesale REPLACED the running tiers, so a smaller later total "won" and a stale 1h
// split was dropped. That rule is gone on purpose, not by oversight: Merger has no equality gate and
// never trusts a later, smaller cache-write total over an earlier, larger one.
func TestParseSSEUsageLaterSmallerCacheWriteNeverLowersTheMerge(t *testing.T) {
	raw := sseUsage(
		`{"input_tokens":10,`+split1h+`}`,
		`{"input_tokens":10,"cache_creation_input_tokens":999}`,
	)
	u, _, _ := ParseSSEUsage(raw)
	if u.CacheWrite != 5520 || u.CacheWrite1h != 5520 {
		t.Errorf("got %+v; want the earlier, larger CacheWrite=5520 and CacheWrite1h=5520 kept, not the later, smaller 999/0", u)
	}
}

func TestParseSSEUsageNoSplitAnywhereKeepsZeroOneHour(t *testing.T) {
	raw := sseUsage(
		`{"input_tokens":10,"cache_creation_input_tokens":5520}`,
		`{"input_tokens":10,"cache_creation_input_tokens":5520}`,
	)
	u, _, _ := ParseSSEUsage(raw)
	if u.CacheWrite != 5520 || u.CacheWrite1h != 0 {
		t.Errorf("got %+v; want CacheWrite=5520 CacheWrite1h=0", u)
	}
}
