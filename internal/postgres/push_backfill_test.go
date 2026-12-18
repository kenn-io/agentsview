package postgres

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFullPushBackfillKeysFrozen(t *testing.T) {
	t.Parallel()
	// New PostgreSQL backfills must run as targeted passes in push_backfill.go
	// rather than forcing a full archive push.
	wantLegacy := []string{
		sessionAliasBackfillStateKey,
		sessionProvenanceBackfillStateKey,
		transcriptRevisionBackfillStateKey,
		messageDialogueBackfillStateKey,
		timestampNormalizationBackfillStateKey,
	}
	assert.Equal(t, wantLegacy, fullPushBackfillKeys)
	for key := range targetedBackfillKeys {
		assert.False(t, slices.Contains(fullPushBackfillKeys, key),
			"targeted backfill key %s must not be in fullPushBackfillKeys", key)
	}
}

func TestCanRetireTargetedBackfillRun(t *testing.T) {
	t.Parallel()
	current := fullPushRun{
		TargetFingerprint:  "fp-1",
		ArchiveID:          "arch-1",
		DatabaseGeneration: "gen-1",
		MarkerID:           "marker-1",
		DataVersion:        207,
	}
	v50Run := fullPushRun{
		Reason:             "backfilling external parents",
		TargetFingerprint:  "fp-1",
		ArchiveID:          "arch-1",
		DatabaseGeneration: "gen-1",
		MarkerID:           "marker-1",
		DataVersion:        206,
		Backfills: []string{
			commitLinksBackfillStateKey,
			externalParentBackfillStateKey,
			relationshipProvenanceBackfillStateKey,
		},
	}
	withIdentity := func(r fullPushRun) fullPushRun {
		r.TargetFingerprint = current.TargetFingerprint
		r.ArchiveID = current.ArchiveID
		r.DatabaseGeneration = current.DatabaseGeneration
		r.MarkerID = current.MarkerID
		r.DataVersion = 206
		return r
	}
	tests := []struct {
		name          string
		run           fullPushRun
		full          bool
		requestedFull bool
		filtered      bool
		lastPush      string
		boundary      string
		want          bool
	}{
		{
			name:     "unfiltered 0.50 backfill run with watermark and bumped DataVersion",
			run:      v50Run,
			lastPush: "2026-12-01T00:00:00Z",
			want:     true,
		},
		{
			name:     "unfiltered commit links only run",
			run:      withIdentity(fullPushRun{Reason: "backfilling commit links", Backfills: []string{commitLinksBackfillStateKey}}),
			lastPush: "2026-12-01T00:00:00Z",
			want:     true,
		},
		{
			name: "mismatched database generation cannot retire",
			run: func() fullPushRun {
				r := v50Run
				r.DatabaseGeneration = "gen-old"
				return r
			}(),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name: "mismatched archive ID cannot retire",
			run: func() fullPushRun {
				r := v50Run
				r.ArchiveID = "arch-old"
				return r
			}(),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name: "mismatched target fingerprint cannot retire",
			run: func() fullPushRun {
				r := v50Run
				r.TargetFingerprint = "fp-other"
				return r
			}(),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name:     "filtered run cannot retire because watermark was cleared",
			run:      v50Run,
			filtered: true,
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name:          "explicit --full keeps full push",
			run:           v50Run,
			requestedFull: true,
			lastPush:      "2026-12-01T00:00:00Z",
			want:          false,
		},
		{
			name:     "already promoted to full",
			run:      v50Run,
			full:     true,
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name: "missing watermark and boundary",
			run:  v50Run,
			want: false,
		},
		{
			name:     "requested full push reason",
			run:      withIdentity(fullPushRun{Reason: "requested", Backfills: v50Run.Backfills}),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name:     "PG reset reason",
			run:      withIdentity(fullPushRun{Reason: "PG push marker missing", Backfills: v50Run.Backfills}),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name: "includes legacy full-push backfill key",
			run: withIdentity(fullPushRun{
				Reason: "backfilling external parents",
				Backfills: []string{
					externalParentBackfillStateKey,
					sessionAliasBackfillStateKey,
				},
			}),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
		{
			name:     "empty backfills list",
			run:      withIdentity(fullPushRun{Reason: "backfilling external parents"}),
			lastPush: "2026-12-01T00:00:00Z",
			want:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, canRetireTargetedBackfillRun(
				tt.run, current, tt.full, tt.requestedFull, tt.filtered, tt.lastPush, tt.boundary,
			))
		})
	}
}
