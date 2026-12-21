package accrec

import (
	"testing"

	"github.com/rossoctl/accountant/host/thinkcount"
)

func TestBuildResponseBlocksBytesAlwaysFilled(t *testing.T) {
	bytes, _ := BuildResponseBlocks(0, thinkcount.Response{})
	if bytes == nil || *bytes != 0 {
		t.Errorf("bytes = %v, want a real 0, not absent", bytes)
	}
}

func TestBuildResponseBlocksBytesNonZero(t *testing.T) {
	bytes, _ := BuildResponseBlocks(1234, thinkcount.Response{})
	if bytes == nil || *bytes != 1234 {
		t.Errorf("bytes = %v, want 1234", bytes)
	}
}

func TestBuildResponseBlocksThinkingCountsOpaques(t *testing.T) {
	_, thinking := BuildResponseBlocks(0, thinkcount.Response{Opaques: []string{"sig1", "sig2"}})
	if thinking == nil || *thinking != 2 {
		t.Errorf("thinking = %v, want 2 (one per opaque signature)", thinking)
	}
}

func TestBuildResponseBlocksThinkingRealZeroWhenNoBlocks(t *testing.T) {
	_, thinking := BuildResponseBlocks(500, thinkcount.Response{})
	if thinking == nil || *thinking != 0 {
		t.Errorf("thinking = %v, want a real 0 (no thinking blocks), not absent", thinking)
	}
}
