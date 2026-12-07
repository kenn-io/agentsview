package db

import "go.kenn.io/agentsview/internal/parser"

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

func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := dataVersionSessionScopes
	dataVersionSessionScopes = scopes
	return func() { dataVersionSessionScopes = previous }
}
