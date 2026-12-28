package sourcefile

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
		e := &Processor{Writer: &sessionwrite.Writer{}}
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
		e := &Processor{Writer: &sessionwrite.Writer{}}
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		e.InvalidateVerifiedSource(parser.AgentCodex, path)
		e.promoteVerifiedSource(capture)

		_, fresh := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		assert.False(t, fresh)
	})

	t.Run("global clear vetoes stale promotion", func(t *testing.T) {
		e := &Processor{Writer: &sessionwrite.Writer{}}
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		e.ClearVerifiedSources()
		e.promoteVerifiedSource(capture)

		_, fresh := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		assert.False(t, fresh)
	})

	t.Run("unrelated invalidation does not veto promotion", func(t *testing.T) {
		e := &Processor{Writer: &sessionwrite.Writer{}}
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path, signature,
		)
		e.InvalidateVerifiedSource(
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
	e := &Processor{Writer: &sessionwrite.Writer{}}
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
	e := &Processor{Writer: &sessionwrite.Writer{}}
	keepSignature := verifiedSourceSignatureForTest(1)
	dropSignature := verifiedSourceSignatureForTest(2)

	firstPass := e.BeginVerifiedSourcePass()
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
	e.FinishVerifiedSourcePass(firstPass, true)
	require.Len(t, e.VerifiedSources, 2)

	secondPass := e.BeginVerifiedSourcePass()
	_, keepFresh = e.captureVerifiedSource(
		parser.AgentCodex, "archive/keep.jsonl", keepSignature,
	)
	require.True(t, keepFresh)
	e.FinishVerifiedSourcePass(secondPass, true)

	require.Len(t, e.VerifiedSources, 1)
	_, ok := e.VerifiedSources[sessionwrite.VerifiedSourceKey{
		Agent: parser.AgentCodex, Path: "archive/keep.jsonl",
	}]
	assert.True(t, ok)

	incompletePass := e.BeginVerifiedSourcePass()
	e.FinishVerifiedSourcePass(incompletePass, false)
	assert.Len(t, e.VerifiedSources, 1,
		"an incomplete pass must not prune trusted sources")
}

func TestVerifiedSourceGateInvalidationSurvivesActivePassPruning(t *testing.T) {
	t.Parallel()
	const path = "archive/session.jsonl"
	e := &Processor{Writer: &sessionwrite.Writer{}}
	signature := verifiedSourceSignatureForTest(1)

	pass := e.BeginVerifiedSourcePass()
	capture, _ := e.captureVerifiedSource(
		parser.AgentCodex, path, signature,
	)
	e.InvalidateVerifiedSource(parser.AgentCodex, path)
	e.FinishVerifiedSourcePass(pass, true)

	require.Len(t, e.VerifiedSources, 1,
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
	e := &Processor{Writer: &sessionwrite.Writer{}}
	firstPass := e.BeginVerifiedSourcePass()
	for i := range initialCount {
		path := "archive/provider/session-" + strconv.Itoa(i) + ".jsonl"
		capture, _ := e.captureVerifiedSource(
			parser.AgentCodex, path,
			verifiedSourceSignatureForTest(int64(i)),
		)
		e.promoteVerifiedSource(capture)
	}
	e.FinishVerifiedSourcePass(firstPass, true)
	require.Len(t, e.VerifiedSources, initialCount)

	secondPass := e.BeginVerifiedSourcePass()
	for i := range activeCount {
		path := "archive/provider/session-" + strconv.Itoa(i) + ".jsonl"
		e.captureVerifiedSource(
			parser.AgentCodex, path,
			verifiedSourceSignatureForTest(int64(i)),
		)
	}
	e.FinishVerifiedSourcePass(secondPass, true)
	assert.Len(t, e.VerifiedSources, activeCount,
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
				e := &Processor{Writer: &sessionwrite.Writer{}}
				pass := e.BeginVerifiedSourcePass()
				for i, path := range paths {
					capture, _ := e.captureVerifiedSource(
						parser.AgentCodex, path,
						verifiedSourceSignatureForTest(int64(i)),
					)
					e.promoteVerifiedSource(capture)
				}
				e.FinishVerifiedSourcePass(pass, true)
				require.Len(b, e.VerifiedSources, count)
			}
		})
	}
}
