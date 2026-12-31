package accrec

import "github.com/rossoctl/accountant"

// ModelKey reduces a model id to the accountant's model-key form, so the gateway form
// (aws/..., us.anthropic.claude-...-v1:0) and the dated form (claude-sonnet-4-5-20250929)
// of one model count as the same model.key on an emitted event (context-guru#1913). It wraps
// accountant.ModelKeyOf so the proxy and the ping path cannot drift apart. An empty id gives "".
func ModelKey(modelID string) string {
	return accountant.ModelKeyOf(modelID)
}
