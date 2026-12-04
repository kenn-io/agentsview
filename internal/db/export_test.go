package db

import "go.kenn.io/agentsview/internal/parser"

var TranscriptContainsForTest = transcriptContains

func InstallDataVersionScopesForTest(scopes map[int][]parser.AgentType) func() {
	previous, previousUsageOnly := dataVersionScopes, dataVersionUsageOnlyScopes
	dataVersionScopes = scopes
	dataVersionUsageOnlyScopes = nil
	return func() {
		dataVersionScopes, dataVersionUsageOnlyScopes = previous, previousUsageOnly
	}
}

func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := dataVersionSessionScopes
	dataVersionSessionScopes = scopes
	return func() { dataVersionSessionScopes = previous }
}
