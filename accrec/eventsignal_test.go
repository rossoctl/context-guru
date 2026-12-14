package accrec

import "testing"

func TestBuildSignalMapsWireEventToEnum(t *testing.T) {
	for wire, want := range map[string]string{
		"SessionEnd": "session_end", "SessionStart": "session_start", "Notification": "notification",
	} {
		got := BuildSignal("t1", "s1", wire, "other", true, 1)
		if got.Event != want {
			t.Errorf("BuildSignal(%q, ...).Event = %q, want %q", wire, got.Event, want)
		}
	}
}

func TestBuildSignalUnknownEventIsAbsentNotGuessed(t *testing.T) {
	if got := BuildSignal("t1", "s1", "SomethingElse", "other", false, 0).Event; got != "" {
		t.Errorf("Event = %q, want \"\" (absent, E4) for a name outside the closed set", got)
	}
}

func TestBuildSignalKindPassesThroughUnmapped(t *testing.T) {
	if got := BuildSignal("t1", "s1", "SessionEnd", "logout", true, 1).Kind; got != "logout" {
		t.Errorf("Kind = %q, want \"logout\" unchanged (already keepalive.NormalizeSignal's vocabulary)", got)
	}
}

func TestBuildSignalEffect(t *testing.T) {
	cases := []struct {
		applied bool
		retired int
		want    string
	}{
		{true, 1, "retired"},
		{true, 0, "recorded"},
		{false, 0, "recorded"},
	}
	for _, c := range cases {
		if got := BuildSignal("t1", "s1", "SessionEnd", "other", c.applied, c.retired).Effect; got != c.want {
			t.Errorf("applied=%v retired=%d: Effect = %q, want %q", c.applied, c.retired, got, c.want)
		}
	}
}
