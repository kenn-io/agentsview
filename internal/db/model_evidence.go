package db

import (
	"go.kenn.io/agentsview/internal/usagefacts"
)

// SyntheticModel marks provider records that name no model.
const SyntheticModel = "<synthetic>"

// modelIdentifiedPredicate excludes empty, synthetic, and placeholder models.
func modelIdentifiedPredicate(col string) string {
	return col + " != '' AND " + col + " != '" + SyntheticModel +
		"' AND " + col + " != '" + usagefacts.UnknownModel + "' AND " + col + " != 'unknown'"
}

// MessageModelEvidence keeps messages (aliased m) a model answered. A user
// message carries the turn's selected model, which proves nothing about use,
// so only messages usage accounting counts, by tokens or by assistant role,
// qualify, under an identified model. It mirrors usageMessageSourceEligibility
// and usageMatchingMessageSourceEligibility with their shared model checks
// applied once.
var MessageModelEvidence = "(m.token_usage != '' OR m.role = 'assistant') AND " +
	modelIdentifiedPredicate("m.model")

// UsageModelEvidence keeps usage events (aliased ue) as usage accounting
// counts them (usageEventSourceEligibility), under an identified model.
var UsageModelEvidence = modelIdentifiedPredicate("ue.model")
