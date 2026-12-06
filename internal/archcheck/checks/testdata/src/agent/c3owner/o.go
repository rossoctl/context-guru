package c3owner

import (
	"net/http"

	"agent"
)

// An agent package owns its route: c3 reads nothing here.
func Own(r *http.Request) agent.Client {
	if r.URL.Path == "/own/route" {
		return agent.Client{Name: agent.ClientCodex}
	}
	return agent.Client{}
}
