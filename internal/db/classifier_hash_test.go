package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func resetClassifierPatterns() {
	db.SetUserAutomationPrefixes(nil)
	db.SetUserAutomationSubstrings(nil)
	db.SetUserAutomationExactMatches(nil)
}

func TestClassifierHashStable(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)
	db.SetUserAutomationPrefixes([]string{"foo", "bar"})
	a := db.ClassifierHash()
	b := db.ClassifierHash()
	assert.Equal(t, a, b, "hash unstable")
}

func TestClassifierHashChangesWithUserPrefixes(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)
	resetClassifierPatterns()
	base := db.ClassifierHash()
	db.SetUserAutomationPrefixes([]string{"You are analyzing an essay"})
	with := db.ClassifierHash()
	assert.NotEqual(t, base, with,
		"hash did not change when user prefixes changed")
}

func TestClassifierHashChangesWithUserSubstrings(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)
	db.SetUserAutomationSubstrings(nil)
	base := db.ClassifierHash()
	db.SetUserAutomationSubstrings([]string{"embedded marker"})
	with := db.ClassifierHash()
	assert.NotEqual(t, base, with,
		"hash did not change when user substrings changed")
}

func TestClassifierHashChangesWithUserExactMatches(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)
	db.SetUserAutomationExactMatches(nil)
	base := db.ClassifierHash()
	db.SetUserAutomationExactMatches([]string{"Give a one-word answer: YES"})
	with := db.ClassifierHash()
	assert.NotEqual(t, base, with,
		"hash did not change when user exact matches changed")
}

func TestClassifierHashOrderIndependent(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)
	db.SetUserAutomationPrefixes([]string{"alpha", "beta", "gamma"})
	a := db.ClassifierHash()
	db.SetUserAutomationPrefixes([]string{"gamma", "alpha", "beta"})
	b := db.ClassifierHash()
	assert.Equal(t, a, b, "hash not order-independent")
}

// TestClassifierHashTagSeparation guards against the case
// where two different categorizations produce the same hash
// because the tag prefix was dropped from the encoding.
func TestClassifierHashTagSeparation(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)
	db.SetUserAutomationPrefixes([]string{"Warmup"})
	got := db.ClassifierHash()
	resetClassifierPatterns()
	bareBuiltins := db.ClassifierHash()
	assert.NotEqual(t, got, bareBuiltins,
		"user prefix 'Warmup' collided with built-in exact-match 'Warmup'")
}

func TestClassifierHashSeparatesUserCategories(t *testing.T) {
	t.Cleanup(resetClassifierPatterns)

	db.SetUserAutomationPrefixes([]string{"You are analyzing an essay"})
	prefixHash := db.ClassifierHash()

	resetClassifierPatterns()
	db.SetUserAutomationSubstrings([]string{"You are analyzing an essay"})
	substringHash := db.ClassifierHash()

	resetClassifierPatterns()
	db.SetUserAutomationExactMatches([]string{"You are analyzing an essay"})
	exactHash := db.ClassifierHash()

	assert.NotEqual(t, prefixHash, substringHash)
	assert.NotEqual(t, prefixHash, exactHash)
	assert.NotEqual(t, substringHash, exactHash)
}
