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

func TestParseSSEUsageDisagreeingFinalEventDropsStaleSplit(t *testing.T) {
	raw := sseUsage(
		`{"input_tokens":10,`+split1h+`}`,
		`{"input_tokens":10,"cache_creation_input_tokens":999}`,
	)
	u, _, _ := ParseSSEUsage(raw)
	if u.CacheWrite != 999 || u.CacheWrite1h != 0 {
		t.Errorf("got %+v; want CacheWrite=999 CacheWrite1h=0", u)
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
