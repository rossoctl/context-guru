package fakeclient

// Signals of the fake client. Each one is in the index of the test.
const (
	Header  = "x-fake-session-id"
	Marker  = "[Fake interrupted by user"
	Tool    = "FakeTool"
	Missing = "x-fake-not-in-the-index" // want `the c1 index lacks the agent string "x-fake-not-in-the-index"`
	Short   = "abc"
	Generic = "usage"
)
