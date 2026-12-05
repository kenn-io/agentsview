package db

import "go.kenn.io/agentsview/internal/parser"

var TranscriptContainsForTest = transcriptContains

func InstallDataVersionScopesForTest(scopes map[int][]parser.AgentType) func() {
	previous, previousUsageOnly, previousSessionScopes := dataVersionScopes, dataVersionUsageOnlyScopes, dataVersionSessionScopes
	dataVersionScopes = scopes
	dataVersionUsageOnlyScopes = nil
	// Synthetic parser scopes in tests must not inherit production-only
	// session predicates for the same version. Tests that exercise a predicate
	// install it explicitly with InstallDataVersionSessionScopesForTest.
	dataVersionSessionScopes = nil
	return func() {
		dataVersionScopes, dataVersionUsageOnlyScopes, dataVersionSessionScopes = previous, previousUsageOnly, previousSessionScopes
	}
}

func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := dataVersionSessionScopes
	dataVersionSessionScopes = scopes
	return func() { dataVersionSessionScopes = previous }
}
