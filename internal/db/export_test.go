package db

import (
	"maps"

	"go.kenn.io/agentsview/internal/parser"
)

var TranscriptContainsForTest = transcriptContains

func InstallDataVersionScopesForTest(scopes map[int][]parser.AgentType) func() {
	previous, previousSession, previousUsageOnly := dataVersionScopes, dataVersionSessionScopes, dataVersionUsageOnlyScopes
	dataVersionScopes = scopes
	dataVersionSessionScopes = nil
	dataVersionUsageOnlyScopes = nil
	return func() {
		dataVersionScopes, dataVersionSessionScopes, dataVersionUsageOnlyScopes = previous, previousSession, previousUsageOnly
	}
}

// EmptyDataVersionScopesAfterForTest keeps the real scopes and conditions but
// makes every version after the given one reparse nothing, so a test of one
// version's scope does not break when a later version is added.
func EmptyDataVersionScopesAfterForTest(version int) func() {
	previous := dataVersionScopes
	scopes := maps.Clone(dataVersionScopes)
	for later := version + 1; later <= dataVersion; later++ {
		scopes[later] = []parser.AgentType{}
	}
	dataVersionScopes = scopes
	return func() { dataVersionScopes = previous }
}

func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := dataVersionSessionScopes
	dataVersionSessionScopes = scopes
	return func() { dataVersionSessionScopes = previous }
}
