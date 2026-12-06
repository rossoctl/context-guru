package agent

// A fake of the client type and names that c3 reads. The real ones are in agent/identify.go.
const (
	ClientBob   = "bob"
	ClientCodex = "codex"
)

type Client struct{ Name string }
