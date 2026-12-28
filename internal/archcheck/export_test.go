package archcheck

// These names let the external test package run the real update and the real HEAD reader.
var (
	UpdateForTest            = update
	CommittedBaselineForTest = committedBaseline
)
