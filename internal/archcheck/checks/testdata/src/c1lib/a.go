package c1lib

var (
	exact    = "x-fake-session-id"                   // want `"x-fake-session-id" is a fake signal \(agent/fakeclient/f.go\); use agent.Identify`
	inside   = "got [Fake interrupted by user: stop" // want `"\[Fake interrupted by user" is a fake signal`
	tool     = "FakeTool"                            // want `"FakeTool" is a fake signal`
	tooLong  = "FakeToolbox"                         // a word signal matches a whole literal only
	lower    = "faketool"                            // case differs: not a hit
	generic  = "usage"                               // a skipped string is never a signal
	shortOne = "abc"                                 // shorter than 4 bytes
	field    = "x-fake-session-id-2"                 // want `"x-fake-session-id" is a fake signal`
	nothing  = "hello world"

	//arch:ok c1 the dashboard shows this header name to the user
	marked = "x-fake-session-id"

	same = "x-fake-session-id" //arch:ok c1 same line marker
)

const multi = "a\nx-fake-session-id on a second line\n" // want `"x-fake-session-id" is a fake signal`
