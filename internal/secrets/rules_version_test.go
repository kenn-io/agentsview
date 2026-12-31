package secrets

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestActiveRulesVersionsSupersedePreRevocationStamps pins that stamp values
// written by binaries predating in-write scan-freshness revocation (v5 and v6 rules,
// where a transcript append left the stamp intact and a failed deferred
// rescan could strand it stale) never read as fresh again. These exact hashes
// are permanently untrustworthy: a session carrying one may have unscanned
// content behind a current-looking stamp, and rows copied later from a
// machine still running an old binary carry them too, so they must be stale
// by value — a one-time local migration could not catch those.
//
// This test lives apart from rules_test.go so it can change without
// re-uploading that file's secret-shaped scanner fixtures, which trip push
// protection on every new blob that contains them.
func TestActiveRulesVersionsSupersedePreRevocationStamps(t *testing.T) {
	preRevocationStamps := []string{
		// RulesVersion() and DefiniteRulesVersion() at rulesAlgorithmVersion = 5.
		"e225bbcfceb82b9720efe31903afdae4967689808fc609db52a57004dc4aaecf",
		"acc42f2fabeffb3b28743e2657bf3ef78500f5a66b6c2db73148a17bc2637c40",
		// RulesVersion() at rulesAlgorithmVersion = 6.
		"5ed31683d8eea0bb1c18862fad98d9bc31b431ae6d63d1459da8e5cdd7df35f2",
		// DefiniteRulesVersion() at rulesAlgorithmVersion = 6.
		"0a7d7777baa25ea72b7fb79d79db8052dee1f7a2fa1e28a5384feb2ad8ac3478",
	}
	for _, stale := range preRevocationStamps {
		assert.NotContains(t, ActiveRulesVersions(), stale,
			"a pre-revocation stamp must never satisfy a freshness check")
	}
}

func TestReplaceableRulesVersionsIncludesVersion5(t *testing.T) {
	for _, stamp := range []string{
		"e225bbcfceb82b9720efe31903afdae4967689808fc609db52a57004dc4aaecf",
		"acc42f2fabeffb3b28743e2657bf3ef78500f5a66b6c2db73148a17bc2637c40",
	} {
		assert.Contains(t, ReplaceableRulesVersions(), stamp)
	}
}

// TestShippedRulesVersionsStayInHistoricalCatalog pins that the current full
// and definite stamps are recorded in supersededRulesVersions. A session
// scanned by this binary keeps its stamp after the rules change, and the
// next binary must still recognize that stamp as an earlier shipped scan
// whose findings it may replace; otherwise it treats the stamp as possibly
// newer, skips the session, and recall extraction stays blocked until a
// manual backfill. Any change to the rules or rulesAlgorithmVersion changes
// these hashes, so this fails until the new ones are added to the catalog.
func TestShippedRulesVersionsStayInHistoricalCatalog(t *testing.T) {
	for name, current := range map[string]string{
		"full":     RulesVersion(),
		"definite": DefiniteRulesVersion(),
	} {
		assert.Contains(t, ReplaceableRulesVersions(), current,
			"the current %s stamp must be replaceable", name)
		assert.Contains(t, supersededRulesVersions, current,
			"the current %s stamp must be in the historical catalog so a later rules change still accepts it", name)
	}
}
