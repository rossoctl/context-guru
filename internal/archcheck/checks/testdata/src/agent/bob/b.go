package bob

// ModelPath is the fake of Bob's model route. It must equal ModelPath in the real agent/bob/bob.go
// byte for byte: c3 compares a constant with the real value (bob.ModelPath), not with this one.
const ModelPath = "/inference/v1/chat/completions"

func IsProfile(method, path string) bool { return method == "GET" && path == "/admin/v1/profile" }
