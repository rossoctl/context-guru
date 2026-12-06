package bob

// ModelPath is the fake of Bob's model route.
const ModelPath = "/inference/v1/chat/completions"

func IsProfile(method, path string) bool { return method == "GET" && path == "/admin/v1/profile" }
