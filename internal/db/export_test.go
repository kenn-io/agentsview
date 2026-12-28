package db

import (
	"maps"

	"go.kenn.io/agentsview/internal/parser"
)

var TranscriptContainsForTest = transcriptContains

func InstallDataVersionScopesForTest(scopes map[int][]parser.AgentType) func() {
	previous, previousSession, previousUsageOnly, previousUsageOnlyProviders := DataVersionScopes, dataVersionSessionScopes, dataVersionUsageOnlyScopes, DataVersionUsageOnlyProviders
	DataVersionScopes = scopes
	dataVersionSessionScopes = nil
	dataVersionUsageOnlyScopes = nil
	DataVersionUsageOnlyProviders = nil
	return func() {
		DataVersionScopes, dataVersionSessionScopes, dataVersionUsageOnlyScopes, DataVersionUsageOnlyProviders = previous, previousSession, previousUsageOnly, previousUsageOnlyProviders
	}
}

// EmptyDataVersionScopesAfterForTest keeps the real scopes and conditions but
// makes every version after the given one reparse nothing, so a test of one
// version's scope does not break when a later version is added.
func EmptyDataVersionScopesAfterForTest(version int) func() {
	previous, previousUsageOnlyProviders := DataVersionScopes, DataVersionUsageOnlyProviders
	scopes := maps.Clone(DataVersionScopes)
	usageOnlyProviders := maps.Clone(DataVersionUsageOnlyProviders)
	for later := version + 1; later <= DataVersion; later++ {
		scopes[later] = []parser.AgentType{}
		delete(usageOnlyProviders, later)
	}
	DataVersionScopes = scopes
	DataVersionUsageOnlyProviders = usageOnlyProviders
	return func() {
		DataVersionScopes = previous
		DataVersionUsageOnlyProviders = previousUsageOnlyProviders
	}
}

func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := dataVersionSessionScopes
	dataVersionSessionScopes = scopes
	return func() { dataVersionSessionScopes = previous }
}
