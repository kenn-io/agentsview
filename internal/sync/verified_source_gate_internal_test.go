package sync

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func verifiedSourceSignatureForTest(seed int64) sessionwrite.VerifiedSourceSignature {
	return sessionwrite.VerifiedSourceSignature{
		Size: seed + 10, Mtime: seed + 20,
		Inode: seed + 30, Device: seed + 40,
		ChangeTime: seed + 50, SidecarSize: seed + 60,
		SidecarMtime: seed + 70, SidecarInode: seed + 80,
		SidecarDevice: seed + 90, SidecarChangeTime: seed + 100,
	}
}

func TestVerifiedSourceGatePromotionAndInvalidation(t *testing.T) {
	const path = "archive/session-a.jsonl"
	signature := verifiedSourceSignatureForTest(1)

	t.Run("promotion trusts the captured signature", func(t *testing.T) {
		e := &Engine{}
		capture, fresh := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		assert.False(t, fresh)
		e.promoteVerifiedSource(capture)

		_, fresh = e.captureVerifiedSource(parser.AgentCodex, path, signature)
		assert.True(t, fresh)
		_, fresh = e.captureVerifiedSource(
			parser.AgentCodex, path, verifiedSourceSignatureForTest(2),
		)
		assert.False(t, fresh, "a changed signature must re-verify")
	})

	t.Run("path invalidation vetoes stale promotion", func(t *testing.T) {
		e := &Engine{}
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		e.invalidateVerifiedSource(parser.AgentCodex, path)
		e.promoteVerifiedSource(capture)

		_, fresh := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		assert.False(t, fresh)
	})

	t.Run("global clear vetoes stale promotion", func(t *testing.T) {
		e := &Engine{}
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		e.clearVerifiedSources()
		e.promoteVerifiedSource(capture)

		_, fresh := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		assert.False(t, fresh)
	})

	t.Run("unrelated invalidation does not veto promotion", func(t *testing.T) {
		e := &Engine{}
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		e.invalidateVerifiedSource(
			parser.AgentCodex, "archive/session-b.jsonl",
		)
		e.promoteVerifiedSource(capture)

		_, fresh := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		assert.True(t, fresh)
	})
}

func TestVerifiedSourceGateSeparatesAgentsAtSharedPath(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	path := "archive/shared.jsonl"
	signature := verifiedSourceSignatureForTest(1)
	capture, fresh := e.captureVerifiedSource(
		parser.AgentCodex, path, signature,
	)
	require.False(t, fresh)
	e.promoteVerifiedSource(capture)

	_, fresh = e.captureVerifiedSource(parser.AgentTraeX, path, signature)
	assert.False(t, fresh)
}

func TestVerifiedSourceGateFullPassPruning(t *testing.T) {
	t.Parallel()
	e := &Engine{}
	keepSignature := verifiedSourceSignatureForTest(1)
	dropSignature := verifiedSourceSignatureForTest(2)

	firstPass := e.beginVerifiedSourcePass()
	keepCapture, keepFresh := e.captureVerifiedSource(
		parser.AgentCodex, "archive/keep.jsonl", keepSignature,
	)
	dropCapture, dropFresh := e.captureVerifiedSource(
		parser.AgentCodex, "archive/drop.jsonl", dropSignature,
	)
	require.False(t, keepFresh)
	require.False(t, dropFresh)
	e.promoteVerifiedSource(keepCapture)
	e.promoteVerifiedSource(dropCapture)
	e.finishVerifiedSourcePass(firstPass, true)
	require.Len(t, e.verifiedSources, 2)

	secondPass := e.beginVerifiedSourcePass()
	_, keepFresh = e.captureVerifiedSource(
		parser.AgentCodex, "archive/keep.jsonl", keepSignature,
	)
	require.True(t, keepFresh)
	e.finishVerifiedSourcePass(secondPass, true)

	require.Len(t, e.verifiedSources, 1)
	_, ok := e.verifiedSources[sessionwrite.VerifiedSourceKey{
		Agent: parser.AgentCodex, Path: "archive/keep.jsonl",
	}]
	assert.True(t, ok)

	incompletePass := e.beginVerifiedSourcePass()
	e.finishVerifiedSourcePass(incompletePass, false)
	assert.Len(t, e.verifiedSources, 1,
		"an incomplete pass must not prune trusted sources")
}

func TestVerifiedSourceGateInvalidationSurvivesActivePassPruning(t *testing.T) {
	t.Parallel()
	const path = "archive/session.jsonl"
	e := &Engine{}
	signature := verifiedSourceSignatureForTest(1)

	pass := e.beginVerifiedSourcePass()
	capture, _ := e.captureVerifiedSource(
		parser.AgentCodex, path, signature,
	)
	e.invalidateVerifiedSource(parser.AgentCodex, path)
	e.finishVerifiedSourcePass(pass, true)

	require.Len(t, e.verifiedSources, 1,
		"the invalidation record must survive its active pass")
	e.promoteVerifiedSource(capture)
	_, fresh := e.captureVerifiedSource(parser.AgentCodex, path, signature)
	assert.False(t, fresh,
		"pruning must not erase the generation that vetoes stale promotion")
}

func TestVerifiedSourceGatePrunesToActiveSet(t *testing.T) {
	t.Parallel()
	const (
		initialCount = 100
		activeCount  = 10
	)
	e := &Engine{}
	firstPass := e.beginVerifiedSourcePass()
	for i := range initialCount {
		path := "archive/provider/session-" + strconv.Itoa(i) + ".jsonl"
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path,
			verifiedSourceSignatureForTest(int64(i)),
		)
		e.promoteVerifiedSource(capture)
	}
	e.finishVerifiedSourcePass(firstPass, true)
	require.Len(t, e.verifiedSources, initialCount)

	secondPass := e.beginVerifiedSourcePass()
	for i := range activeCount {
		path := "archive/provider/session-" + strconv.Itoa(i) + ".jsonl"
		e.captureVerifiedSource(
			parser.AgentCodex, path,
			verifiedSourceSignatureForTest(int64(i)),
		)
	}
	e.finishVerifiedSourcePass(secondPass, true)
	assert.Len(t, e.verifiedSources, activeCount,
		"pruning must return retained state to the active set")
}

func BenchmarkVerifiedSourceGatePopulate(b *testing.B) {
	for _, count := range []int{100, 10_000} {
		b.Run("entries_"+strconv.Itoa(count), func(b *testing.B) {
			paths := make([]string, count)
			for i := range count {
				paths[i] = "archive/provider/session-" + strconv.Itoa(i) + ".jsonl"
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				e := &Engine{}
				pass := e.beginVerifiedSourcePass()
				for i, path := range paths {
					capture, _ := e.captureVerifiedSource(
						parser.AgentCodex, path,
						verifiedSourceSignatureForTest(int64(i)),
					)
					e.promoteVerifiedSource(capture)
				}
				e.finishVerifiedSourcePass(pass, true)
				require.Len(b, e.verifiedSources, count)
			}
		})
	}
}
