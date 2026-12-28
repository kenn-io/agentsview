package exportdb

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/artifactdb"
	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAllSessionExportKeepsTerminationCutoffAcrossPages(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
		// Keep the older activity timestamps within the valid 2000..2100 range.
		time.Sleep(time.Hour)
		for _, id := range []string{"active-a", "active-b"} {
			ts := time.Now().UTC().Add(-9 * time.Minute).Format(time.RFC3339)
			coretest.InsertExportSession(t, d.DB, db.Session{
				ID: id, Project: "termination", StartedAt: &ts, EndedAt: &ts,
			})
		}
		pages, err := d.exportAllSessionSummaries(t.Context(), SessionExportOptions{
			Filter: db.SessionFilter{Project: "termination", Termination: "active"},
			Limit:  1,
		}, func(page int, _ *sql.Tx) error {
			if page == 1 {
				// Both sessions age out of the active window during the export.
				time.Sleep(2 * time.Minute)
			}
			return nil
		}, nil)
		require.NoError(t, err)
		var ids []string
		for _, page := range pages {
			for _, row := range page.Rows {
				ids = append(ids, row.ID)
			}
		}
		assert.Equal(t, []string{"active-a", "active-b"}, ids)
	})
}

func TestSessionSummaryExportRowsAreContentFreeAndMetadataScoped(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	seedSessionExportPricing(t, d.DB)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:          "alpha",
			Machine:          "laptop",
			RootPath:         "/repo/alpha/worktrees/feature",
			GitRemote:        "https://github.com/acme/alpha.git",
			GitRemoteName:    "origin",
			WorktreeName:     "feature",
			WorktreeRootPath: "/repo/alpha",
			ObservedAt:       time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert alpha project identity")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:    "unreturned",
			Machine:    "laptop",
			RootPath:   "/repo/unreturned",
			GitRemote:  "https://github.com/acme/unreturned.git",
			ObservedAt: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert unrelated project identity")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:          "alpha",
			Machine:          "laptop",
			RootPath:         "/repo/alpha/main",
			GitRemote:        "https://github.com/acme/alpha.git",
			GitRemoteName:    "origin",
			WorktreeName:     "main",
			WorktreeRootPath: "/repo/alpha/main",
			ObservedAt:       time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert alpha main project identity")

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:                   "alpha-parent",
		Project:              "alpha",
		Machine:              "laptop",
		Agent:                "claude",
		StartedAt:            coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:              coretest.Ptr("2026-05-01T10:10:00Z"),
		MessageCount:         3,
		UserMessageCount:     1,
		TotalOutputTokens:    90,
		PeakContextTokens:    1200,
		HasTotalOutputTokens: true,
		HasPeakContextTokens: true,
		Cwd:                  "/repo/alpha/worktrees/feature/pkg",
		GitBranch:            "feature/export-contracts",
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "alpha-parent", Ordinal: 0, Role: "user",
			Timestamp: "2026-05-01T10:00:30Z",
		},
		db.Message{
			SessionID: "alpha-parent", Ordinal: 1, Role: "assistant",
			Timestamp: "2026-05-01T10:01:00Z",
			Model:     "model-computed",
			TokenUsage: jsontext.Value(
				`{"input_tokens":1000,"output_tokens":500,` +
					`"cache_creation_input_tokens":200,` +
					`"cache_read_input_tokens":300}`),
			HasContextTokens: true, HasOutputTokens: true,
		},
		db.Message{
			SessionID: "alpha-parent", Ordinal: 2, Role: "assistant",
			Timestamp: "2026-05-01T10:02:00Z",
			Model:     "model-reported",
			TokenUsage: jsontext.Value(
				`{"input_tokens":20,"output_tokens":10}`),
			HasContextTokens: true, HasOutputTokens: true,
		},
	)

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "alpha-child",
		Project:          "alpha",
		Machine:          "laptop",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T10:02:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:05:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
		ParentSessionID:  coretest.Ptr("alpha-parent"),
		RelationshipType: "subagent",
		IsAutomated:      true,
		Cwd:              "/repo/alpha/worktrees/feature/sub",
	})
	reported := money.MustParseDollars("0.0123")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "alpha-child", []db.UsageEvent{{
		Source:          "provider",
		Model:           "model-reported",
		InputTokens:     200,
		OutputTokens:    40,
		ReasoningTokens: 7,
		Cost:            &reported,
		OccurredAt:      "2026-05-01T10:04:00Z",
	}}), "replace usage events")

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "beta-root",
		Project:          "beta",
		Machine:          "desktop",
		Agent:            "codex",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T09:30:00Z"),
		MessageCount:     1,
		UserMessageCount: 2,
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "beta-root", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-05-01T09:10:00Z",
		Model:     "model-reported",
		TokenUsage: jsontext.Value(
			`{"input_tokens":10,"output_tokens":20}`),
		HasContextTokens: true, HasOutputTokens: true,
	})

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{IncludeChildren: true},
		Limit:  10,
		Format: "json",
	})
	require.NoError(t, err, "ExportSessionSummaries")
	require.Len(t, result.Rows, 3, "export rows")

	rows := sessionExportRowsByID(result.Rows)
	parent := rows["alpha-parent"]
	require.NotNil(t, parent.ModelUsage, "parent model usage")
	assert.Equal(t, "alpha-parent", parent.ID)
	assert.Equal(t, "alpha", parent.Project)
	assert.Equal(t, "laptop", parent.Machine)
	assert.Equal(t, "/repo/alpha/worktrees/feature/pkg", parent.Cwd)
	assert.Equal(t, "feature/export-contracts", parent.GitBranch)
	assert.Equal(t, 3, parent.MessageCount)
	assert.Equal(t, 1, parent.UserMessageCount)
	assert.Equal(t, 2, parent.AssistantMessageCount)
	assert.Equal(t, 1, parent.TurnCount)
	require.NotNil(t, parent.DurationSeconds, "duration_seconds")
	assert.Equal(t, int64(600), *parent.DurationSeconds)
	assert.Equal(t, export.SessionClassificationInteractive, parent.Classification)
	assert.False(t, parent.IsAutomated)
	assert.Nil(t, parent.ParentSessionID)
	assert.Nil(t, parent.RelationshipType)
	assert.Equal(t, []string{"model-computed", "model-reported"}, parent.ModelUsage.Models)
	assert.Equal(t, 1020, parent.ModelUsage.InputTokens)
	assert.Equal(t, 510, parent.ModelUsage.OutputTokens)
	assert.Equal(t, 200, parent.ModelUsage.CacheCreationInputTokens)
	assert.Equal(t, 300, parent.ModelUsage.CacheReadInputTokens)
	assert.True(t, parent.ModelUsage.HasCost)
	require.Contains(t, parent.ModelUsage.ByModel, "model-computed")
	assert.Equal(t, 1000, parent.ModelUsage.ByModel["model-computed"].InputTokens)
	assert.Equal(t, export.CostSourceComputed,
		parent.ModelUsage.ByModel["model-computed"].CostSource)
	require.Contains(t, parent.ModelUsage.ByModel, "model-reported")
	assert.Equal(t, 20, parent.ModelUsage.ByModel["model-reported"].InputTokens)
	assert.Equal(t, export.CostSourceComputed,
		parent.ModelUsage.ByModel["model-reported"].CostSource)
	require.NotNil(t, parent.Worktree, "parent worktree")
	assert.Equal(t, coretest.Ptr("feature"), parent.Worktree.Name)
	assert.Equal(t, coretest.Ptr("/repo/alpha"), parent.Worktree.RootPath)

	child := rows["alpha-child"]
	require.NotNil(t, child.ModelUsage, "child model usage")
	assert.Equal(t, export.SessionClassificationAutomated, child.Classification)
	assert.True(t, child.IsAutomated)
	require.NotNil(t, child.ParentSessionID, "child parent_session_id")
	assert.Equal(t, "alpha-parent", *child.ParentSessionID)
	require.NotNil(t, child.RelationshipType, "child relationship_type")
	assert.Equal(t, "subagent", *child.RelationshipType)
	assert.Equal(t, 7, child.ModelUsage.ReasoningTokens)
	assert.Equal(t, reported, child.ModelUsage.Cost)
	assert.True(t, child.ModelUsage.HasCost)
	require.NotNil(t, child.Worktree, "child worktree")
	assert.Equal(t, coretest.Ptr("feature"), child.Worktree.Name)
	assert.Equal(t, coretest.Ptr("/repo/alpha"), child.Worktree.RootPath)

	beta := rows["beta-root"]
	require.NotNil(t, beta.ModelUsage, "beta model usage")
	assert.Equal(t, "desktop", beta.Machine)
	assert.Nil(t, beta.Worktree)

	require.NotNil(t, result.Pricing, "pricing block")
	assert.ElementsMatch(t, []string{"model-computed", "model-reported"},
		sortedSetKeysFromMap(result.Pricing.Models))
	assert.Equal(t, export.CostSourceComputed,
		result.Pricing.Models["model-computed"].CostSource)
	assert.Equal(t, export.CostSourceMixed,
		result.Pricing.Models["model-reported"].CostSource)
	projectLabels := make([]string, 0, len(result.Projects))
	for key, project := range result.Projects {
		assert.NotContains(t, key, "alpha")
		assert.NotContains(t, key, "beta")
		projectLabels = append(projectLabels, project.DisplayLabel)
	}
	assert.ElementsMatch(t, []string{"alpha", "beta"}, projectLabels)
	assertContentFreeJSON(t, result)

	for _, row := range result.Rows {
		assertJSONHasKey(t, row, "parent_session_id")
		assertJSONHasKey(t, row, "relationship_type")
		assertContentFreeJSON(t, row)
	}
}

func TestSessionSummaryExportKeepsFirstConclusiveProjectIdentity(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "stable-project-session",
		Project:          "/Users/alice/private/project",
		Machine:          "laptop",
		Agent:            "codex",
		Cwd:              "/Users/alice/private/project/pkg",
		StartedAt:        coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:01:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})
	first := export.ProjectIdentityObservation{
		SessionID:            "stable-project-session",
		Project:              "/Users/alice/private/project",
		Machine:              "laptop",
		RootPath:             "/Users/alice/private/project",
		GitRemote:            "https://github.com/acme/project.git",
		GitRemoteName:        "origin",
		RepositoryPath:       "/Users/alice/private/project",
		WorktreeRootPath:     "/Users/alice/private/project",
		WorktreeRelationship: export.WorktreeMain,
		CheckoutState:        export.CheckoutBranch,
		GitBranch:            "main",
		ObservedAt:           time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC),
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, first))

	missingDirectoryRefresh := first
	missingDirectoryRefresh.RootPath = "/Users/alice/private/project/pkg"
	missingDirectoryRefresh.GitRemote = ""
	missingDirectoryRefresh.GitRemoteName = ""
	missingDirectoryRefresh.RemoteResolution = export.ProjectResolutionUnknown
	missingDirectoryRefresh.ObservedAt = first.ObservedAt.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, missingDirectoryRefresh))

	afterMissing, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, afterMissing.Rows, 1)
	require.NotNil(t, afterMissing.Rows[0].ProjectReference.Identity)
	assert.Equal(t, "github.com/acme/project",
		afterMissing.Rows[0].ProjectReference.Identity.NormalizedRemote,
		"missing-directory refresh must not overwrite a resolved snapshot")

	// A live checkout remote change on the same checkout adopts the new remote.
	changedRemoteRefresh := first
	changedRemoteRefresh.GitRemote = "https://gitlab.com/acme/other.git"
	changedRemoteRefresh.ObservedAt = first.ObservedAt.Add(2 * time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, changedRemoteRefresh))

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.NotNil(t, result.Rows[0].ProjectReference.Identity)
	assert.Equal(t, "gitlab.com/acme/other",
		result.Rows[0].ProjectReference.Identity.NormalizedRemote)
	assert.Empty(t, result.Rows[0].ProjectReference.Identity.RootKey,
		"a checkout-derived path remains unverified")
	assert.Equal(t, export.WorktreeMain,
		result.Rows[0].ProjectReference.Worktree.Relationship)
	assert.Equal(t, export.CheckoutBranch,
		result.Rows[0].ProjectReference.Checkout.State)
	assert.Equal(t, "main", result.Rows[0].ProjectReference.Checkout.Branch)
	assert.Empty(t, result.Rows[0].ProjectReference.DisplayLabel)
	project := result.Projects[result.Rows[0].ProjectReference.ProjectKey]
	require.NotNil(t, project.Identity)
	assert.Empty(t, project.Identity.RootKey,
		"remote-backed catalog entries must not select a row-dependent root")

	payload, err := json.Marshal(result)
	require.NoError(t, err)
	assert.NotContains(t, string(payload), "/Users/alice")
}

func TestSessionSummaryExportCatalogMarksConflictingSessionIdentitiesAmbiguous(
	t *testing.T,
) {
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	for i, remote := range []string{
		"https://github.com/acme/first.git",
		"https://github.com/acme/second.git",
	} {
		id := fmt.Sprintf("shared-project-%d", i)
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID: id, Project: "shared-project", Machine: "laptop", Agent: "codex",
			StartedAt: coretest.Ptr(fmt.Sprintf("2026-05-01T10:0%d:00Z", i)),
			EndedAt:   coretest.Ptr(fmt.Sprintf("2026-05-01T10:0%d:30Z", i)),
		})
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: id, Project: "shared-project", Machine: "laptop",
				RootPath: "/workspace/shared-project", GitRemote: remote,
				GitRemoteName: "origin", RepositoryPath: "/workspace/shared-project",
				WorktreeRootPath:     "/workspace/shared-project",
				WorktreeRelationship: export.WorktreeMain,
				ObservedAt:           time.Date(2026, 5, 1, 10, i, 0, 0, time.UTC),
			},
		))
	}

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	require.Len(t, result.Projects, 1)
	for _, row := range result.Rows {
		require.NotNil(t, row.ProjectReference.Identity)
		assert.Equal(t, row.ProjectReference.ProjectKey,
			result.Rows[0].ProjectReference.ProjectKey)
	}
	for _, project := range result.Projects {
		assert.Equal(t, export.ProjectResolutionAmbiguous, project.Resolution)
		assert.Nil(t, project.Identity)
	}
}

func TestSessionSummaryExportKeepsConclusiveMachineRootSnapshot(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "machine-root-session", Project: "local-app", Machine: "laptop",
		Agent: "codex", Cwd: "/workspace/local-app",
		StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:   coretest.Ptr("2026-05-01T10:01:00Z"),
	})
	first := export.ProjectIdentityObservation{
		SessionID: "machine-root-session", Project: "local-app",
		Machine: "laptop", RootPath: "/workspace/local-app",
		RepositoryPath:   "/workspace/local-app",
		RemoteResolution: export.ProjectResolutionUnknown,
		PathExact:        true,
		ObservedAt:       time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC),
	}
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, first))

	// A subsequent unknown refresh does not discard a resolved machine_root snapshot.
	missing := first
	missing.RepositoryPath = ""
	missing.PathExact = false
	missing.RemoteResolution = export.ProjectResolutionUnknown
	missing.ObservedAt = first.ObservedAt.Add(30 * time.Minute)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, missing))
	beforeRemote, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, beforeRemote.Rows, 1)
	require.NotNil(t, beforeRemote.Rows[0].ProjectReference.Identity)
	assert.Equal(t, export.ProjectKindMachineRoot, beforeRemote.Rows[0].ProjectReference.Identity.Kind)
	assert.Empty(t, beforeRemote.Rows[0].ProjectReference.Identity.NormalizedRemote)

	// Adding a live remote to the same checkout promotes machine_root to git_remote.
	changed := first
	changed.GitRemote = "https://github.com/acme/local-app.git"
	changed.GitRemoteName = "origin"
	changed.WorktreeRootPath = first.RootPath
	changed.PathExact = false
	changed.RemoteResolution = export.ProjectResolutionResolved
	changed.ObservedAt = first.ObservedAt.Add(time.Hour)
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, changed))

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.NotNil(t, result.Rows[0].ProjectReference.Identity)
	assert.Equal(t, export.ProjectKindGitRemote,
		result.Rows[0].ProjectReference.Identity.Kind)
	assert.Equal(t, "github.com/acme/local-app",
		result.Rows[0].ProjectReference.Identity.NormalizedRemote)
}

func TestSessionSummaryExportWithoutSnapshotDoesNotDeriveFromCWD(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "no-snapshot", Project: "app", Machine: "laptop",
		Agent: "codex", Cwd: "/workspace/app/private/subdir",
		StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:   coretest.Ptr("2026-05-01T10:01:00Z"),
	})

	result, err := d.ExportSessionSummaries(
		t.Context(), SessionExportOptions{Limit: 10},
	)
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	assert.Equal(t, export.ProjectResolutionUnknown,
		result.Rows[0].ProjectReference.Resolution)
	assert.Nil(t, result.Rows[0].ProjectReference.Identity)
}

func TestSessionSummaryExportIncludesReasoningOnlyUsageRows(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	seedSessionExportPricing(t, d.DB)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:        "reasoning-only",
		Project:   "alpha",
		Machine:   "laptop",
		Agent:     "codex",
		StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:   coretest.Ptr("2026-05-01T10:01:00Z"),
	})
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "reasoning-only", []db.UsageEvent{{
		Source:          "provider",
		Model:           "model-computed",
		ReasoningTokens: 25,
		OccurredAt:      "2026-05-01T10:00:30Z",
	}}), "replace usage events")

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Limit:  10,
		Format: "json",
	})
	require.NoError(t, err, "ExportSessionSummaries")
	require.Len(t, result.Rows, 1)

	usage := result.Rows[0].ModelUsage
	require.NotNil(t, usage, "reasoning-only usage must contribute")
	assert.Equal(t, []string{"model-computed"}, usage.Models)
	assert.Zero(t, usage.InputTokens)
	assert.Zero(t, usage.OutputTokens)
	assert.Equal(t, 25, usage.ReasoningTokens)
	assert.True(t, usage.HasCost)
	assert.Equal(t, money.MustParseDollars("0.0005"), usage.Cost)
	require.Contains(t, usage.ByModel, "model-computed")
	assert.Equal(t, 25, usage.ByModel["model-computed"].ReasoningTokens)
	assert.Equal(t, export.CostSourceComputed,
		usage.ByModel["model-computed"].CostSource)

	require.NotNil(t, result.Pricing)
	require.Contains(t, result.Pricing.Models, "model-computed")
	assert.Equal(t, export.CostSourceComputed,
		result.Pricing.Models["model-computed"].CostSource)
}

func TestSessionSummaryExportIncludesMessageReasoningTokens(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	seedSessionExportPricing(t, d.DB)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:        "message-reasoning",
		Project:   "alpha",
		Machine:   "laptop",
		Agent:     "codex",
		StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:   coretest.Ptr("2026-05-01T10:01:00Z"),
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "message-reasoning",
		Ordinal:   0,
		Role:      "assistant",
		Timestamp: "2026-05-01T10:00:30Z",
		Model:     "model-computed",
		TokenUsage: jsontext.Value(
			`{"input_tokens":10,"output_tokens":0,"reasoning_tokens":25}`),
	})

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Limit:  10,
		Format: "json",
	})
	require.NoError(t, err, "ExportSessionSummaries")
	require.Len(t, result.Rows, 1)

	usage := result.Rows[0].ModelUsage
	require.NotNil(t, usage, "message reasoning usage must contribute")
	assert.Equal(t, []string{"model-computed"}, usage.Models)
	assert.Equal(t, 10, usage.InputTokens)
	assert.Zero(t, usage.OutputTokens)
	assert.Equal(t, 25, usage.ReasoningTokens)
	assert.True(t, usage.HasCost)
	assert.Equal(t, money.MustParseDollars("0.0006"), usage.Cost)
	require.Contains(t, usage.ByModel, "model-computed")
	assert.Equal(t, 25, usage.ByModel["model-computed"].ReasoningTokens)
}

func TestSessionSummaryExportRequiresExistingDatabaseID(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "missing-db-id",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "codex",
		StartedAt:        coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:01:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})
	_, err := d.RawWriter().ExecContext(t.Context(), `
		DELETE FROM archive_metadata WHERE key = ?`,
		db.ArchiveMetadataDatabaseIDKey,
	)
	require.NoError(t, err)

	_, err = d.ExportSessionSummaries(t.Context(), SessionExportOptions{
		Limit: 10,
	})
	require.ErrorIs(t, err, db.ErrDatabaseIDMissing)
}

func TestSessionSummaryExportIdentitySurvivesRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := testDB(t)
	require.NoError(t, source.SetArchiveIdentityForTest(ctx, "archive-a", strings.Repeat("a", 64)))
	require.NoError(t, source.SetDatabaseIDForTest(ctx, "generation-one"))
	coretest.InsertExportSession(t, source.DB, db.Session{
		ID: "retained-session", Project: "project-a", UserMessageCount: 1,
		EndedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
	})
	before, err := source.ExportSessionSummaries(ctx, SessionExportOptions{})
	require.NoError(t, err)
	require.Len(t, before.Rows, 1)
	require.NoError(t, source.CloseConnections(ctx))

	rebuilt := testDB(t)
	require.NoError(t, rebuilt.SetDatabaseIDForTest(ctx, "generation-two"))
	require.NoError(t, projectdb.New(rebuilt.DB).CopyArchiveIdentityFrom(t.Context(), source.Path()))
	count, err := rebuilddb.New(rebuilt.DB).CopyOrphanedDataFrom(t.Context(), source.Path())
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, rebuilddb.New(rebuilt.DB).CopySessionMetadataFrom(t.Context(), source.Path()))
	after, err := rebuilt.ExportSessionSummaries(ctx, SessionExportOptions{})
	require.NoError(t, err)
	require.Len(t, after.Rows, 1)
	assert.Equal(t, "archive-a", before.ArchiveID)
	assert.Equal(t, "archive-a", after.ArchiveID)
	assert.Equal(t, "generation-one", before.DatabaseID)
	assert.Equal(t, "generation-two", after.DatabaseID)
	assert.Equal(t, "retained-session", after.Rows[0].ID)
	assert.Equal(t, before.Rows[0].ProjectReference.ProjectKey, after.Rows[0].ProjectReference.ProjectKey)
}

func TestSessionSummaryExportEmptyArchiveRequiresIdentity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.RawWriter().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key = ?`, db.ArchiveMetadataArchiveIDKey)
	require.NoError(t, err)
	_, err = d.ExportSessionSummaries(t.Context(), SessionExportOptions{})
	require.ErrorIs(t, err, db.ErrArchiveIDMissing)
	var count int
	require.NoError(t, d.RawWriter().QueryRowContext(t.Context(), `SELECT count(*) FROM archive_metadata WHERE key = ?`,
		db.ArchiveMetadataArchiveIDKey).Scan(&count))
	assert.Zero(t, count, "export must not initialize missing identity")
}

func TestAllSessionExportIdentityUsesRowSnapshot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.SetArchiveIdentityForTest(ctx, "archive-before", strings.Repeat("a", 64)))
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "generation-before"))
	for _, id := range []string{"session-a", "session-b"} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID: id, Project: "project-a", UserMessageCount: 1,
			EndedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
		})
	}
	_, err := d.Writer().Exec(ctx, `UPDATE sessions
		SET transcript_revision = '7', local_modified_at = '2026-05-01T10:01:00Z'`)
	require.NoError(t, err)
	pages, err := d.exportAllSessionSummaries(ctx, SessionExportOptions{Limit: 1}, func(page int, _ *sql.Tx) error {
		if page == 1 {
			if _, err := d.Writer().Exec(ctx, `UPDATE sessions
				SET transcript_revision = '8', local_modified_at = '2026-05-01T10:02:00Z'`); err != nil {
				return err
			}
			if err := d.SetArchiveIdentityForTest(ctx, "archive-after", strings.Repeat("b", 64)); err != nil {
				return err
			}
			return d.SetDatabaseIDForTest(ctx, "generation-after")
		}
		return nil
	}, nil)
	require.NoError(t, err)
	require.Len(t, pages, 2)
	for _, page := range pages {
		assert.Equal(t, "archive-before", page.ArchiveID)
		assert.Equal(t, "generation-before", page.DatabaseID)
		require.Len(t, page.Rows, 1)
		assert.Equal(t, "7", page.Rows[0].TranscriptRevision)
		require.NotNil(t, page.Rows[0].LocalModifiedAt)
		assert.Equal(t, "2026-05-01T10:01:00Z", *page.Rows[0].LocalModifiedAt)
	}
	current, err := d.ExportSessionSummaries(ctx, SessionExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "archive-after", current.ArchiveID)
	assert.Equal(t, "generation-after", current.DatabaseID)
	for _, row := range current.Rows {
		assert.Equal(t, "8", row.TranscriptRevision)
		require.NotNil(t, row.LocalModifiedAt)
		assert.Equal(t, "2026-05-01T10:02:00Z", *row.LocalModifiedAt)
	}
}

func TestAllSessionExportMaterializesActivitySort(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	d.RawReader().SetMaxOpenConns(1)
	d.RawReader().SetMaxIdleConns(1)

	project := "activity-cache"
	rootID := "activity-a"
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:        "activity-a",
		Project:   project,
		StartedAt: coretest.Ptr("2026-05-01T09:00:00Z"),
		EndedAt:   coretest.Ptr("2026-05-01T10:00:00-04:00"),
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:        "activity-b",
		Project:   project,
		StartedAt: coretest.Ptr("2026-05-01T09:00:00Z"),
		EndedAt:   coretest.Ptr("2026-05-01T14:00:00Z"),
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:        "activity-missing-ended",
		Project:   project,
		StartedAt: coretest.Ptr("2026-05-01T09:00:00Z"),
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "activity-missing-ended",
		Ordinal:   0,
		Role:      "user",
		Content:   "activity",
		Timestamp: "2026-05-01T14:00:00+00:00",
	})

	for _, session := range []db.Session{
		{
			ID:               "child-subagent",
			Project:          project,
			StartedAt:        coretest.Ptr("2026-05-01T12:00:00Z"),
			EndedAt:          coretest.Ptr("2026-05-01T13:00:00Z"),
			ParentSessionID:  &rootID,
			RelationshipType: "subagent",
		},
		{
			ID:               "child-fork",
			Project:          project,
			StartedAt:        coretest.Ptr("2026-05-01T11:00:00Z"),
			EndedAt:          coretest.Ptr("2026-05-01T12:00:00Z"),
			ParentSessionID:  &rootID,
			RelationshipType: "fork",
		},
		{
			ID:               "child-continuation",
			Project:          project,
			StartedAt:        coretest.Ptr("2026-05-01T10:00:00Z"),
			EndedAt:          coretest.Ptr("2026-05-01T11:00:00Z"),
			ParentSessionID:  &rootID,
			RelationshipType: "continuation",
		},
		{
			ID:              "imported-migrated",
			Project:         project,
			StartedAt:       coretest.Ptr("2026-05-01T12:00:00Z"),
			EndedAt:         coretest.Ptr("2026-05-01T12:30:00Z"),
			SourceSessionID: "remote-session",
			SourceVersion:   "remote-v1",
		},
		{
			ID:        "source-missing",
			Project:   project,
			StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"),
			EndedAt:   coretest.Ptr("2026-05-01T11:30:00Z"),
		},
		{
			ID:        "trashed",
			Project:   project,
			StartedAt: coretest.Ptr("2026-05-01T15:00:00Z"),
			EndedAt:   coretest.Ptr("2026-05-01T16:00:00Z"),
		},
		{
			ID:        "tombstoned",
			Project:   project,
			StartedAt: coretest.Ptr("2026-05-01T17:00:00Z"),
			EndedAt:   coretest.Ptr("2026-05-01T18:00:00Z"),
		},
	} {
		coretest.InsertExportSession(t, d.DB, session)
	}
	require.NoError(t, d.SoftDeleteSession(ctx, "trashed"), "soft-delete trashed session")
	require.NoError(t, d.DeleteSession(ctx, "tombstoned"), "tombstone session")
	_, err := d.Writer().Exec(ctx,
		`UPDATE sessions SET source_missing_at = ? WHERE id = ?`,
		"2026-05-01T19:00:00Z", "source-missing",
	)
	require.NoError(t, err, "mark source-missing session")

	filter := db.SessionFilter{Project: project, IncludeChildren: true}
	expectedIDs := []string{
		"activity-a",
		"activity-b",
		"activity-missing-ended",
		"child-subagent",
		"imported-migrated",
		"child-fork",
		"source-missing",
		"child-continuation",
	}
	var tableSQL, indexSQL string
	var populationCounts []int
	var watermarkQuery, firstPageQuery, laterPageQuery string
	var watermarkPlan, firstPagePlan, laterPagePlan []string
	var observedQueries []struct {
		query string
		args  []any
	}
	// Observe executed SQL so the plan assertions cannot drift from production.
	observe := func(query string, args []any) {
		observedQueries = append(observedQueries, struct {
			query string
			args  []any
		}{query: query, args: args})
	}
	explainPlan := func(tx *sql.Tx, query string, queryArgs []any) []string {
		rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, queryArgs...)
		require.NoError(t, err, "explain session export query")
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail),
				"scan session export query plan")
			details = append(details, detail)
		}
		require.NoError(t, rows.Err(), "iterate session export query plan")
		return details
	}
	assertNoActivityTable := func() {
		var count int
		require.NoError(t, d.RawReader().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_temp_master
			 WHERE type = 'table' AND name = ?`, sessionExportActivityTable,
		).Scan(&count), "inspect reader temp schema after export")
		assert.Zero(t, count, "activity table must not survive the export")
	}

	pages, err := d.exportAllSessionSummaries(ctx, SessionExportOptions{
		Filter: filter,
		Limit:  1,
	}, func(page int, tx *sql.Tx) error {
		var currentTableSQL, currentIndexSQL string
		require.NoError(t, tx.QueryRowContext(ctx,
			`SELECT sql FROM sqlite_temp_master
			 WHERE type = 'table' AND name = ?`, sessionExportActivityTable,
		).Scan(&currentTableSQL), "inspect activity table")
		require.NoError(t, tx.QueryRowContext(ctx,
			`SELECT sql FROM sqlite_temp_master
			 WHERE type = 'index' AND name = ?`, sessionExportActivityIndex,
		).Scan(&currentIndexSQL), "inspect activity index")
		var population int
		require.NoError(t, tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM `+sessionExportActivityTable,
		).Scan(&population), "count materialized activity rows")
		populationCounts = append(populationCounts, population)
		if page == 1 {
			tableSQL = currentTableSQL
			indexSQL = currentIndexSQL
			require.Len(t, observedQueries, 2,
				"watermark and first page must be observed")
			watermarkQuery = observedQueries[0].query
			firstPageQuery = observedQueries[1].query
			watermarkPlan = explainPlan(
				tx, watermarkQuery, observedQueries[0].args,
			)
			firstPagePlan = explainPlan(
				tx, firstPageQuery, observedQueries[1].args,
			)
		}
		if page == 2 {
			require.Len(t, observedQueries, 3,
				"later page must be observed")
			laterPageQuery = observedQueries[2].query
			laterPagePlan = explainPlan(
				tx, laterPageQuery, observedQueries[2].args,
			)
		}
		require.Equal(t, len(expectedIDs), population,
			"one populated activity table must serve every page")
		require.Equal(t, tableSQL, currentTableSQL,
			"all pages must use one temp table")
		require.Equal(t, indexSQL, currentIndexSQL,
			"all pages must use one temp index")
		return nil
	}, observe)
	require.NoError(t, err, "materialized all-session export")
	assertNoActivityTable()
	require.Len(t, pages, len(expectedIDs), "one page per session")
	var gotIDs []string
	var gotActivities []string
	for _, page := range pages {
		gotIDs = append(gotIDs, sessionExportRowIDs(page.Rows)...)
		for _, row := range page.Rows {
			gotActivities = append(gotActivities, row.LastActivityAt)
		}
	}
	assert.Equal(t, expectedIDs, gotIDs)
	assert.Equal(t, []string{
		"2026-05-01T10:00:00-04:00",
		"2026-05-01T14:00:00Z",
		"2026-05-01T14:00:00+00:00",
		"2026-05-01T13:00:00Z",
		"2026-05-01T12:30:00Z",
		"2026-05-01T12:00:00Z",
		"2026-05-01T11:30:00Z",
		"2026-05-01T11:00:00Z",
	}, gotActivities)
	assert.Equal(t, []int{len(expectedIDs)}, slices.Compact(populationCounts))
	require.Contains(t, tableSQL, sessionExportActivityTable)
	require.Contains(t, tableSQL, "last_activity_at")
	require.Contains(t, tableSQL, "last_activity_sort")
	require.Contains(t, indexSQL, sessionExportActivityIndex)
	require.Contains(t, indexSQL, "last_activity_sort DESC, id ASC")
	for _, query := range []string{
		watermarkQuery, firstPageQuery, laterPageQuery,
	} {
		require.Contains(t, query, sessionExportActivityTable)
		require.Contains(t, query, sessionExportActivityIndex)
		require.NotContains(t, query, sessionExportLastActivityExpr())
		require.NotContains(t, query, sessionExportLastActivitySortExpr())
	}
	planText := func(details []string) string {
		return strings.ToLower(strings.Join(details, " | "))
	}
	for _, plan := range [][]string{
		watermarkPlan, firstPagePlan, laterPagePlan,
	} {
		require.Contains(t, planText(plan),
			strings.ToLower("USING INDEX "+sessionExportActivityIndex),
			"materialized query must use the activity sort index")
	}
	t.Logf("activity table SQL: %s", strings.Join(strings.Fields(tableSQL), " "))
	t.Logf("activity index SQL: %s", strings.Join(strings.Fields(indexSQL), " "))
	t.Logf("watermark SQL: %s", strings.Join(strings.Fields(watermarkQuery), " "))
	t.Logf("watermark plan: %s", strings.Join(watermarkPlan, " | "))
	t.Logf("first page SQL: %s", strings.Join(strings.Fields(firstPageQuery), " "))
	t.Logf("first page plan: %s", strings.Join(firstPagePlan, " | "))
	t.Logf("later page SQL: %s", strings.Join(strings.Fields(laterPageQuery), " "))
	t.Logf("later page plan: %s", strings.Join(laterPagePlan, " | "))

	expression, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: filter,
		Limit:  len(expectedIDs),
	})
	require.NoError(t, err, "expression-based single-page export")
	assertNoActivityTable()
	assert.Equal(t, expectedIDs, sessionExportRowIDs(expression.Rows))
	for i, row := range expression.Rows {
		assert.Equal(t, gotActivities[i], row.LastActivityAt)
	}

	firstCursor := pages[0].NextCursor
	require.NotEmpty(t, firstCursor, "first page cursor")
	resumed, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{
		Cursor:          firstCursor,
		UseCursorFilter: true,
		Limit:           1,
	})
	require.NoError(t, err, "cursor-owned all-session export")
	assertNoActivityTable()
	var resumedIDs []string
	for _, page := range resumed {
		resumedIDs = append(resumedIDs, sessionExportRowIDs(page.Rows)...)
	}
	assert.Equal(t, expectedIDs[1:], resumedIDs)

	filteredPages, err := d.exportAllSessionSummaries(ctx, SessionExportOptions{
		Filter: filter,
		Limit:  1,
	}, func(page int, tx *sql.Tx) error {
		if page == 1 {
			var count int
			require.NoError(t, tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM `+sessionExportActivityTable,
			).Scan(&count), "count filtered activity rows")
			require.Equal(t, len(expectedIDs), count)
		}
		return nil
	}, nil)
	require.NoError(t, err, "filtered all-session export")
	assertNoActivityTable()
	assert.Equal(t, expectedIDs, func() []string {
		var ids []string
		for _, page := range filteredPages {
			ids = append(ids, sessionExportRowIDs(page.Rows)...)
		}
		return ids
	}())

	emptyPages, err := d.exportAllSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "no-such-project"},
		Limit:  1,
	}, func(page int, tx *sql.Tx) error {
		require.Equal(t, 1, page)
		var count int
		require.NoError(t, tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM `+sessionExportActivityTable,
		).Scan(&count), "count empty activity rows")
		assert.Zero(t, count)
		return nil
	}, nil)
	require.NoError(t, err, "empty all-session export")
	assertNoActivityTable()
	require.Len(t, emptyPages, 1)
	assert.Empty(t, emptyPages[0].Rows)

	callbackErr := errors.New("after-page callback failed")
	_, err = d.exportAllSessionSummaries(ctx, SessionExportOptions{
		Filter: filter,
		Limit:  1,
	}, func(int, *sql.Tx) error {
		return callbackErr
	}, nil)
	require.ErrorIs(t, err, callbackErr)
	assertNoActivityTable()

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = d.exportAllSessionSummaries(cancelCtx, SessionExportOptions{
		Filter: filter,
		Limit:  1,
	}, func(page int, _ *sql.Tx) error {
		if page == 1 {
			cancel()
		}
		return nil
	}, nil)
	require.ErrorIs(t, err, context.Canceled)
	// A cancelled reader must allow a fresh export to open cleanly.
	_, err = d.ExportAllSessionSummaries(ctx, SessionExportOptions{
		Filter: filter,
		Limit:  1,
	})
	require.NoError(t, err, "export after cancelled transaction")
	assertNoActivityTable()
}

func TestSessionSummaryExportUsesMessageActivityForOpenSessions(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "open-active",
		Project:          "activity",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T10:00:00Z"),
		MessageCount:     2,
		UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "open-active",
			Ordinal:   0,
			Role:      "user",
			Timestamp: "2026-05-01T10:00:00Z",
		},
		db.Message{
			SessionID: "open-active",
			Ordinal:   1,
			Role:      "assistant",
			Timestamp: "2026-05-01T10:20:00Z",
		},
	)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "closed-stale",
		Project:          "activity",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:10:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "activity"},
		Limit:  1,
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"open-active"}, sessionExportRowIDs(first.Rows))
	row := first.Rows[0]
	assert.Equal(t, "2026-05-01T10:20:00Z", row.LastActivityAt)
	require.NotNil(t, row.DurationSeconds, "open session duration_seconds")
	assert.Equal(t, int64(1200), *row.DurationSeconds)

	payload, err := d.decodeSessionExportCursor(first.NextCursor)
	require.NoError(t, err, "decode cursor")
	assert.Equal(t, "2026-05-01T10:20:00Z", payload.Watermark)
	assert.Equal(t, "2026-05-01T10:20:00Z", payload.LastActivityAt)

	second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "activity"},
		Cursor: first.NextCursor,
		Limit:  1,
	})
	require.NoError(t, err, "second page")
	assert.Equal(t, []string{"closed-stale"}, sessionExportRowIDs(second.Rows))
}

func TestSessionSummaryExportOrdersLastActivityByParsedInstant(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "whole-second",
		Project:          "activity-sort",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:00:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "fractional-later",
		Project:          "activity-sort",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T10:00:00.123Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:00:00.123Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "activity-sort"},
		Limit:  1,
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"fractional-later"}, sessionExportRowIDs(first.Rows))
	require.NotEmpty(t, first.NextCursor)
	assert.Equal(t, "2026-05-01T10:00:00.123Z", first.Rows[0].LastActivityAt)

	second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "activity-sort"},
		Cursor: first.NextCursor,
		Limit:  1,
	})
	require.NoError(t, err, "second page")
	require.Equal(t, []string{"whole-second"}, sessionExportRowIDs(second.Rows))
	assert.Equal(t, "2026-05-01T10:00:00Z", second.Rows[0].LastActivityAt)
}

func TestSessionSummaryExportClosedSessionActivityPrefersEndedAt(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "closed-with-late-message",
		Project:          "activity",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:10:00Z"),
		MessageCount:     2,
		UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "closed-with-late-message",
			Ordinal:   0,
			Role:      "user",
			Timestamp: "2026-05-01T09:00:00Z",
		},
		db.Message{
			SessionID: "closed-with-late-message",
			Ordinal:   1,
			Role:      "assistant",
			Timestamp: "2026-05-01T10:30:00Z",
		},
	)

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "activity"},
		Limit:  10,
	})
	require.NoError(t, err, "ExportSessionSummaries")
	require.Len(t, result.Rows, 1)
	row := result.Rows[0]
	assert.Equal(t, "2026-05-01T10:10:00Z", row.LastActivityAt)
	require.NotNil(t, row.DurationSeconds, "duration_seconds")
	assert.Equal(t, int64(4200), *row.DurationSeconds)
}

func TestSessionSummaryExportActiveSinceUsesMessageAwareActivity(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "open-active-after-cutoff",
		Project:          "activity-filter",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		MessageCount:     2,
		UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "open-active-after-cutoff",
			Ordinal:   0,
			Role:      "user",
			Timestamp: "2026-05-01T09:00:00Z",
		},
		db.Message{
			SessionID: "open-active-after-cutoff",
			Ordinal:   1,
			Role:      "assistant",
			Timestamp: "2026-05-01T10:30:00Z",
		},
	)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "open-inactive-before-cutoff",
		Project:          "activity-filter",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project:     "activity-filter",
			ActiveSince: "2026-05-01T10:00:00Z",
		},
		Limit: 10,
	})
	require.NoError(t, err, "ExportSessionSummaries")
	require.Equal(t, []string{"open-active-after-cutoff"}, sessionExportRowIDs(result.Rows))
	assert.Equal(t, "2026-05-01T10:30:00Z", result.Rows[0].LastActivityAt)
}

func TestSessionSummaryExportActiveSinceIncludeChildrenKeepsOlderChildrenOfActiveRoot(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "active-root",
		Project:          "activity-tree",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		MessageCount:     2,
		UserMessageCount: 1,
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "active-root",
			Ordinal:   0,
			Role:      "user",
			Timestamp: "2026-05-01T09:00:00Z",
		},
		db.Message{
			SessionID: "active-root",
			Ordinal:   1,
			Role:      "assistant",
			Timestamp: "2026-05-01T10:30:00Z",
		},
	)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "older-child",
		Project:          "activity-tree",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:10:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T09:20:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
		ParentSessionID:  coretest.Ptr("active-root"),
		RelationshipType: "subagent",
	})

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project:         "activity-tree",
			ActiveSince:     "2026-05-01T10:00:00Z",
			IncludeChildren: true,
		},
		Limit: 10,
	})
	require.NoError(t, err, "ExportSessionSummaries")
	assert.Equal(t, []string{"active-root", "older-child"},
		sessionExportRowIDs(result.Rows))
}

func TestSessionSummaryExportActiveSinceIncludeChildrenDoesNotPromoteActiveChildOfInactiveRoot(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "inactive-root",
		Project:          "activity-tree",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:00:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "active-child",
		Project:          "activity-tree",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T09:10:00Z"),
		MessageCount:     2,
		UserMessageCount: 1,
		ParentSessionID:  coretest.Ptr("inactive-root"),
		RelationshipType: "subagent",
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "active-child",
			Ordinal:   0,
			Role:      "user",
			Timestamp: "2026-05-01T09:10:00Z",
		},
		db.Message{
			SessionID: "active-child",
			Ordinal:   1,
			Role:      "assistant",
			Timestamp: "2026-05-01T10:30:00Z",
		},
	)

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project:         "activity-tree",
			ActiveSince:     "2026-05-01T10:00:00Z",
			IncludeChildren: true,
		},
		Limit: 10,
	})
	require.NoError(t, err, "ExportSessionSummaries")
	assert.Empty(t, result.Rows)
}

func TestSessionSummaryExportDoesNotFallbackWorktreeWithoutPathMatch(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project:          "alpha",
			Machine:          "local",
			RootPath:         "/repo/alpha/worktrees/feature",
			GitRemote:        "https://github.com/acme/alpha.git",
			GitRemoteName:    "origin",
			WorktreeName:     "feature",
			WorktreeRootPath: "/repo/alpha/worktrees/feature",
			ObservedAt:       time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		}), "upsert project identity")
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "outside-worktree",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "claude",
		Cwd:              "/tmp/outside-alpha",
		StartedAt:        coretest.Ptr("2026-05-01T10:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T10:01:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Limit:  10,
	})
	require.NoError(t, err, "ExportSessionSummaries")
	require.Len(t, result.Rows, 1)
	assert.Nil(t, result.Rows[0].Worktree)
}

func TestSessionSummaryExportDefaultLimitIsMaxSessionLimit(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	for i := range db.MaxSessionLimit + 1 {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               "default-limit-" + sortableInt(i),
			Project:          "limit",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr("2026-05-01T00:00:00Z"),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}

	result, err := d.ExportSessionSummaries(t.Context(), SessionExportOptions{})
	require.NoError(t, err, "ExportSessionSummaries")
	assert.Len(t, result.Rows, db.MaxSessionLimit)
	assert.NotEmpty(t, result.NextCursor)
}

func TestSessionExportCursorEmbedsSnapshotAndPaginatesStably(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "cursor-db"),
		"set database id")

	for _, row := range []struct {
		id, ended string
	}{
		{"page-a", "2026-05-01T10:00:00Z"},
		{"page-b", "2026-05-01T09:00:00Z"},
		{"page-c", "2026-05-01T08:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "alpha",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "other-project",
		Project:          "beta",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T07:00:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Limit:  2,
		Format: "json",
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"page-a", "page-b"}, sessionExportRowIDs(first.Rows))
	require.NotEmpty(t, first.NextCursor)

	payload, err := d.decodeSessionExportCursor(first.NextCursor)
	require.NoError(t, err, "decode export cursor")
	assert.Equal(t, "cursor-db", payload.DatabaseID)
	assert.Equal(t, "alpha", payload.Filters.Project)
	assert.Equal(t, "last_activity_at DESC, id ASC", payload.Order)
	assert.NotEmpty(t, payload.Watermark)
	assert.Equal(t, "2026-05-01T09:00:00Z", payload.LastActivityAt)
	assert.Equal(t, "page-b", payload.LastID)
	assert.Equal(t, 2, payload.Limit)
	assert.Equal(t, 3, payload.SnapshotCount)
	assert.NotEmpty(t, payload.SnapshotDigest)
	assert.Equal(t, 2, payload.PrefixCount)
	assert.NotEmpty(t, payload.PrefixDigest)

	second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Cursor: first.NextCursor,
		Limit:  10,
		Format: "json",
	})
	require.NoError(t, err, "second page")
	require.Equal(t, []string{"page-c"}, sessionExportRowIDs(second.Rows))

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "insert-under-watermark-after-cursor",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T08:30:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "insert-above-watermark",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2099-01-01T00:00:00Z"),
		EndedAt:          coretest.Ptr("2099-01-01T00:00:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Cursor: first.NextCursor,
		Limit:  10,
		Format: "json",
	})
	require.Error(t, err, "changed watermarked set should reset cursor")
	assert.ErrorIs(t, err, ErrSessionExportCursorReset,
		"expected reset error, got %v", err)
}

func TestSessionExportCursorPrefixUsesSameSnapshotAsPageQuery(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	for _, row := range []struct {
		id, ended string
	}{
		{"page-a", "2026-05-01T10:00:00Z"},
		{"page-b", "2026-05-01T09:00:00Z"},
		{"page-c", "2026-05-01T08:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "snapshot",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}

	where, args := buildSessionExportFilterForAlias(
		db.SessionFilter{Project: "snapshot"}, "",
	)
	tx, err := d.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err, "begin read snapshot")
	defer func() { require.NoError(t, tx.Rollback(), "rollback read snapshot") }()

	_, watermarkSort, err := d.sessionExportWatermarkFrom(
		ctx, tx, where, args, sessionExportActivitySource{}, sessionExportOrder,
	)
	require.NoError(t, err, "snapshot watermark")
	rows, err := d.querySessionExportRowsFrom(
		ctx, tx, where, args, watermarkSort, sessionExportCursorPayload{}, 2,
		sessionExportActivitySource{},
	)
	require.NoError(t, err, "snapshot page")
	require.Len(t, rows, 3, "page query returns limit plus one")
	emittedRows := rows[:2]
	require.Equal(t, []string{"page-a", "page-b"},
		sessionExportRowIDs(emittedRows))

	last := emittedRows[len(emittedRows)-1]
	snapshotCount, snapshotDigest, err := d.sessionExportPrefixFingerprint(
		ctx, tx, where, args, watermarkSort, last.lastActivitySort, last.ID)
	require.NoError(t, err, "snapshot prefix before mutation")
	require.Equal(t, 2, snapshotCount)

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "page-c",
		Project:          "snapshot",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T09:30:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})

	liveCount, _, err := d.sessionExportPrefixFingerprint(
		ctx, d.Reader(), where, args, watermarkSort, last.lastActivitySort, last.ID)
	require.NoError(t, err, "live prefix after mutation")
	assert.Equal(t, 3, liveCount,
		"live reads now include the row that moved before the emitted cursor")

	afterCount, afterDigest, err := d.sessionExportPrefixFingerprint(
		ctx, tx, where, args, watermarkSort, last.lastActivitySort, last.ID)
	require.NoError(t, err, "snapshot prefix after mutation")
	assert.Equal(t, snapshotCount, afterCount)
	assert.Equal(t, snapshotDigest, afterDigest)
}

func TestSessionExportUsageUsesPageReadSnapshot(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	seedSessionExportPricing(t, d.DB)
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "usage-snapshot", Project: "alpha", Machine: "local",
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "usage-snapshot", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-05-01T10:00:00Z", Model: "model-computed",
		TokenUsage:       jsontext.Value(`{"input_tokens":100,"output_tokens":10}`),
		HasContextTokens: true,
		HasOutputTokens:  true,
	})

	tx, err := d.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err, "begin page snapshot")
	defer func() { require.NoError(t, tx.Rollback(), "rollback page snapshot") }()
	var messageCount int
	require.NoError(t, tx.QueryRowContext(ctx,
		`SELECT count(*) FROM messages WHERE session_id = ?`,
		"usage-snapshot").Scan(&messageCount), "establish page snapshot")
	require.Equal(t, 1, messageCount)

	_, err = d.Writer().ExecContext(ctx, `
		UPDATE messages
		SET token_usage = '{"input_tokens":900,"output_tokens":90}'
		WHERE session_id = ?`, "usage-snapshot")
	require.NoError(t, err, "mutate live usage after page snapshot")

	rows := []SessionSummaryRow{{ID: "usage-snapshot"}}
	_, err = d.attachSessionExportUsageWithCache(ctx, tx, rows, nil)
	require.NoError(t, err, "attach usage from page snapshot")
	require.NotNil(t, rows[0].ModelUsage)
	assert.Equal(t, 100, rows[0].ModelUsage.InputTokens)
	assert.Equal(t, 10, rows[0].ModelUsage.OutputTokens)
}

func TestSessionSummaryExportSelectsCompleteClaudeSnapshotBeforeDedup(t *testing.T) {
	for _, tc := range []struct {
		name                string
		excludedPeer, paged bool
	}{
		{"both sessions in scope", false, false},
		{"excluded subagent peer", true, false},
		{"peer on another page", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
			ctx := t.Context()
			seedSessionExportPricing(t, d.DB)
			parentID := "a-parent"
			coretest.InsertExportSession(t, d.DB, db.Session{
				ID: parentID, Project: "snapshot", Machine: "local", Agent: "claude",
				StartedAt: coretest.Ptr("2026-05-01T10:00:00Z"), EndedAt: coretest.Ptr("2026-05-01T12:00:00Z"),
			})
			child := db.Session{
				ID: "z-child", Project: "snapshot", Machine: "local", Agent: "claude",
				StartedAt: coretest.Ptr("2026-05-01T10:01:00Z"), EndedAt: coretest.Ptr("2026-05-01T11:00:00Z"),
			}
			if tc.excludedPeer {
				child.ParentSessionID = &parentID
				child.RelationshipType = "subagent"
			}
			coretest.InsertExportSession(t, d.DB, child)
			coretest.InsertMessages(t, d.DB,
				db.Message{
					SessionID: parentID, Ordinal: 0, Role: "assistant",
					Timestamp: "2026-05-01T10:00:00Z", Model: "model-computed",
					ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
					TokenUsage: jsontext.Value(`{"input_tokens":100,"output_tokens":5,"server_tool_use":{"web_search_requests":2}}`),
				},
				db.Message{
					SessionID: child.ID, Ordinal: 0, Role: "assistant",
					Timestamp: "2026-05-01T10:01:00Z", Model: "model-computed",
					ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
					TokenUsage: jsontext.Value(`{"input_tokens":1000,"output_tokens":100}`),
				},
			)
			opts := SessionExportOptions{Filter: db.SessionFilter{Project: "snapshot"}, Limit: 10, Format: "json"}
			var exported []SessionSummaryRow
			if tc.paged {
				opts.Limit = 1
				pages, err := d.ExportAllSessionSummaries(ctx, opts)
				require.NoError(t, err)
				require.Len(t, pages, 2)
				require.Len(t, pages[0].Rows, 1)
				require.Len(t, pages[1].Rows, 1)
				assert.Equal(t, parentID, pages[0].Rows[0].ID)
				assert.Equal(t, child.ID, pages[1].Rows[0].ID)
				exported = append(exported, pages[0].Rows...)
				exported = append(exported, pages[1].Rows...)
			} else {
				result, err := d.ExportSessionSummaries(ctx, opts)
				require.NoError(t, err)
				exported = result.Rows
			}
			rows := sessionExportRowsByID(exported)
			require.Contains(t, rows, parentID)
			parent := rows[parentID].ModelUsage
			require.NotNil(t, parent)
			assert.Equal(t, 1000, parent.InputTokens)
			assert.Equal(t, 100, parent.OutputTokens)
			assert.Equal(t, money.Money{Microdollars: 32_000}, parent.Cost)
			assert.True(t, parent.HasCost)
			require.Contains(t, parent.ByModel, "model-computed")
			assert.Equal(t, money.Money{Microdollars: 32_000}, parent.ByModel["model-computed"].Cost)
			if tc.excludedPeer {
				require.Len(t, exported, 1)
				assert.NotContains(t, rows, child.ID)
			} else {
				require.Len(t, exported, 2)
				require.Contains(t, rows, child.ID)
				peer := rows[child.ID].ModelUsage
				require.NotNil(t, peer)
				assert.Zero(t, peer.InputTokens)
				assert.Zero(t, peer.OutputTokens)
				assert.Zero(t, peer.Cost.Microdollars)
				assert.False(t, peer.HasCost)
			}
		})
	}
}

func TestSessionExportCopilotReportedCostReplacesSessionEstimates(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{ModelPattern: "copilot-model-a", InputPerMTok: money.MustParseDollars("10")},
		{ModelPattern: "copilot-model-b", InputPerMTok: money.MustParseDollars("20")},
	}))
	coretest.InsertExportSession(t, d.DB, db.Session{
		ID: "copilot:export-authoritative", Project: "alpha", Machine: "local",
		Agent: "copilot", StartedAt: coretest.Ptr("2026-06-16T10:00:00Z"),
		EndedAt: coretest.Ptr("2026-06-16T10:10:00Z"), UserMessageCount: 1,
	})
	reportedCost := money.MustParseDollars("0.03")
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx,
		"copilot:export-authoritative",
		[]db.UsageEvent{
			{
				Source: "shutdown", Model: "copilot-model-a",
				InputTokens: 1_000_000,
				OccurredAt:  "2026-06-16T10:05:00Z", DedupKey: "first",
			},
			{
				Source: "shutdown", Model: "copilot-model-b",
				InputTokens: 1_000_000,
				Cost:        &reportedCost, CostStatus: "exact",
				CostSource: usagedb.CopilotReportedCostSource,
				OccurredAt: "2026-06-16T10:10:00Z", DedupKey: "final",
			},
		},
	))

	result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{IncludeChildren: true}, Limit: 10, Format: "json",
	})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.NotNil(t, result.Rows[0].ModelUsage)
	assert.True(t, result.Rows[0].ModelUsage.HasCost)
	assert.Equal(t, reportedCost, result.Rows[0].ModelUsage.Cost)
	assert.Equal(t, money.MustParseDollars("0.01"),
		result.Rows[0].ModelUsage.ByModel["copilot-model-a"].Cost)
	assert.Equal(t, money.MustParseDollars("0.02"),
		result.Rows[0].ModelUsage.ByModel["copilot-model-b"].Cost)
	assert.Equal(t, result.Rows[0].ModelUsage.Cost,
		money.MustAdd(
			result.Rows[0].ModelUsage.ByModel["copilot-model-a"].Cost,
			result.Rows[0].ModelUsage.ByModel["copilot-model-b"].Cost,
		))
	assert.Equal(t, export.CostSourceComputed,
		result.Rows[0].ModelUsage.ByModel["copilot-model-a"].CostSource)
	assert.Equal(t, export.CostSourceComputed,
		result.Rows[0].ModelUsage.ByModel["copilot-model-b"].CostSource)
	require.NotNil(t, result.Pricing)
	assert.Equal(t, export.CostSourceMixed, result.Pricing.CostSource)
}

func TestAllSessionExportKeepsOnePricingSnapshotAcrossPages(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "snapshot-model", InputPerMTok: money.MustParseDollars("1"),
	}}))
	for i, endedAt := range []string{
		"2026-05-01T10:00:00Z", "2026-05-01T09:00:00Z",
	} {
		id := fmt.Sprintf("pricing-page-%d", i)
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID: id, Project: "alpha", Machine: "local",
			EndedAt: &endedAt, UserMessageCount: 1,
		})
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID: id, Ordinal: 0, Role: "assistant",
			Timestamp: endedAt, Model: "snapshot-model",
			TokenUsage:       jsontext.Value(`{"input_tokens":1000000}`),
			HasContextTokens: true,
		})
	}

	pages, err := d.exportAllSessionSummaries(ctx, SessionExportOptions{
		Limit: 1, Filter: db.SessionFilter{IncludeChildren: true},
	}, func(page int, _ *sql.Tx) error {
		if page != 1 {
			return nil
		}
		return d.UpsertModelPricing([]db.ModelPricing{{
			ModelPattern: "snapshot-model", InputPerMTok: money.MustParseDollars("99"),
		}})
	}, nil)
	require.NoError(t, err)
	require.Len(t, pages, 2)
	require.NotEmpty(t, pages[0].NextCursor)
	internalCursor, err := d.decodeSessionExportCursor(pages[0].NextCursor)
	require.NoError(t, err)
	assert.Zero(t, internalCursor.SnapshotCount)
	assert.Empty(t, internalCursor.SnapshotDigest)
	assert.Zero(t, internalCursor.PrefixCount)
	assert.Empty(t, internalCursor.PrefixDigest)
	require.NotNil(t, pages[0].Pricing)
	require.NotNil(t, pages[1].Pricing)
	assert.Equal(t, pages[0].Pricing.Digest, pages[1].Pricing.Digest)
	for _, page := range pages {
		require.Len(t, page.Rows, 1)
		require.NotNil(t, page.Rows[0].ModelUsage)
		assert.Equal(t, money.MustParseDollars("1.0"), page.Rows[0].ModelUsage.Cost)
	}
}

func TestAllSessionExportHonorsCancellation(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Limit: 1})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestSessionExportIDOrderEmpty(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	opts := SessionExportOptions{SchemaVersion: export.SessionSummaryIDOrderSchemaVersion}
	result, err := d.ExportSessionSummaries(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, export.SessionSummaryIDOrderSchemaVersion, result.SchemaVersion)
	assert.Empty(t, result.Rows)
}

func TestSessionExportIDOrderRejectsFutureCursorVersion(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	_, err := d.ExportSessionSummaries(ctx, SessionExportOptions{SchemaVersion: 9})
	require.ErrorContains(t, err, "unsupported session export schema version: 9")
	for _, id := range []string{"a", "b"} {
		coretest.InsertExportSession(t, d.DB, db.Session{ID: id, Project: "alpha"})
	}
	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{SchemaVersion: export.SessionSummaryIDOrderSchemaVersion, Limit: 1})
	require.NoError(t, err)
	payload, err := d.decodeSessionExportCursor(first.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, export.SessionSummaryIDOrderSchemaVersion, payload.SchemaVersion)
	payload.SchemaVersion = 9
	cursor, err := d.encodeSessionExportCursor(payload)
	require.NoError(t, err)
	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: cursor, UseCursorFilter: true})
	assert.ErrorIs(t, err, ErrSessionExportCursorConflict)
}

func TestSessionExportIDOrderPreexistingLateMatcher(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertExportSession(t, d.DB, db.Session{ID: id, Project: "alpha", MessageCount: 4, UserMessageCount: 2})
	}
	coretest.InsertExportSession(t, d.DB, db.Session{ID: "z-running", Project: "alpha", MessageCount: 1, UserMessageCount: 1})
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET created_at = CASE WHEN id = 'z-running' THEN '2020-01-02T00:00:00.000Z' ELSE '2020-01-01T00:00:00.000Z' END`)
	require.NoError(t, err)
	opts := SessionExportOptions{SchemaVersion: export.SessionSummaryIDOrderSchemaVersion, Limit: 1, Filter: db.SessionFilter{ExcludeOneShot: true}}
	result, err := d.ExportSessionSummaries(ctx, opts)
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	coretest.InsertExportSession(t, d.DB, db.Session{ID: "z-running", Project: "alpha", MessageCount: 4, UserMessageCount: 2})
	seen := []string{result.Rows[0].ID}
	for result.NextCursor != "" {
		result, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: result.NextCursor, UseCursorFilter: true, Limit: 1})
		require.NoError(t, err)
		for _, row := range result.Rows {
			seen = append(seen, row.ID)
		}
	}
	assert.Contains(t, seen, "z-running")
}

func TestSessionExportIDOrderContinuesDuringActivity(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	seedSessionExportPricing(t, d.DB)
	// 20 sessions in pages of 5 take four reads, so activity lands between
	// every pair of pages.
	const sessions, pageSize = 20, 5
	for i := range sessions {
		coretest.InsertExportSession(t, d.DB, db.Session{ID: fmt.Sprintf("session-%04d", i), Project: "alpha", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z")})
	}
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET created_at = '2020-01-01T00:00:00.000Z'`)
	require.NoError(t, err)
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "session-0010", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-01-01T00:00:00Z", Model: "model-computed",
		TokenUsage: jsontext.Value(`{"input_tokens":1000}`), HasContextTokens: true,
	})
	opts := SessionExportOptions{SchemaVersion: export.SessionSummaryIDOrderSchemaVersion, Limit: pageSize}
	finished := false
	seen := make(map[string]bool)
	for page := range 5 {
		result, err := d.ExportSessionSummaries(ctx, opts)
		require.NoError(t, err)
		assert.Equal(t, export.SessionSummaryIDOrderSchemaVersion, result.SchemaVersion)
		assert.NotEmpty(t, result.ArchiveID)
		assert.NotEmpty(t, result.DatabaseID)
		assert.NotEmpty(t, result.Projects)
		assert.NotNil(t, result.Pricing)
		require.LessOrEqual(t, len(result.Rows), pageSize)
		for _, row := range result.Rows {
			assert.False(t, seen[row.ID], row.ID)
			seen[row.ID] = true
			if row.ID == "session-0010" {
				require.NotNil(t, row.ModelUsage)
				require.Contains(t, row.ModelUsage.ByModel, "model-computed")
				assert.Equal(t, 1000, row.ModelUsage.ByModel["model-computed"].InputTokens)
			}
		}
		if result.NextCursor == "" {
			finished = true
			break
		}
		opts.Cursor = result.NextCursor
		opts.SchemaVersion = export.SessionSummarySchemaVersion
		for _, id := range []string{result.Rows[0].ID, "session-0019"} {
			coretest.InsertExportSession(t, d.DB, db.Session{ID: id, Project: "alpha", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z"), EndedAt: coretest.Ptr("2026-12-01T00:00:00Z")})
		}
		coretest.InsertExportSession(t, d.DB, db.Session{ID: fmt.Sprintf("zzz-new-%d", page), Project: "alpha"})
	}
	assert.True(t, finished)
	require.Len(t, seen, sessions)
	for i := range sessions {
		assert.True(t, seen[fmt.Sprintf("session-%04d", i)])
	}
}

func TestSessionExportCursorResetsWhenRowMovesBeforeCursor(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "cursor-db"),
		"set database id")

	for _, row := range []struct {
		id, ended string
	}{
		{"page-a", "2026-05-01T10:00:00Z"},
		{"page-b", "2026-05-01T09:00:00Z"},
		{"page-c", "2026-05-01T08:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "alpha",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}
	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Limit:  2,
		Format: "json",
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"page-a", "page-b"}, sessionExportRowIDs(first.Rows))
	require.NotEmpty(t, first.NextCursor)

	coretest.InsertExportSession(t, d.DB, db.Session{
		ID:               "page-c",
		Project:          "alpha",
		Machine:          "local",
		Agent:            "claude",
		StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
		EndedAt:          coretest.Ptr("2026-05-01T09:30:00Z"),
		MessageCount:     1,
		UserMessageCount: 1,
	})
	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Cursor: first.NextCursor,
		Limit:  10,
		Format: "json",
	})
	require.Error(t, err, "moved row should reset cursor")
	assert.ErrorIs(t, err, ErrSessionExportCursorReset,
		"expected reset error, got %v", err)
}

func TestSessionExportCursorResetsWhenUnemittedRowMovesAboveWatermark(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "cursor-db"),
		"set database id")

	for _, row := range []struct {
		id, ended string
	}{
		{"page-a", "2026-05-01T10:00:00Z"},
		{"page-b", "2026-05-01T09:00:00Z"},
		{"page-c", "2026-05-01T08:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "watermark-reset",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}
	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "watermark-reset"},
		Limit:  1,
		Format: "json",
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"page-a"}, sessionExportRowIDs(first.Rows))
	require.NotEmpty(t, first.NextCursor)

	_, err = d.Writer().ExecContext(ctx,
		`UPDATE sessions SET ended_at = ? WHERE id = ?`,
		"2026-05-01T11:00:00Z", "page-c",
	)
	require.NoError(t, err)

	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "watermark-reset"},
		Cursor: first.NextCursor,
		Limit:  1,
		Format: "json",
	})
	require.Error(t, err, "moved suffix row should reset cursor")
	assert.ErrorIs(t, err, ErrSessionExportCursorReset,
		"expected reset error, got %v", err)
}

func TestSessionExportCursorRejectsWrongDatabaseAndChangedFilters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d1 := testDB(t)
	d2 := testDB(t)
	require.NoError(t, d1.SetDatabaseIDForTest(ctx, "db-one"), "set db one")
	require.NoError(t, d2.SetDatabaseIDForTest(ctx, "db-two"), "set db two")
	// Two archives on the same install share the config cursor_secret; the
	// wrong-database reset path applies to that case. Cursors from another
	// install fail signature verification instead.
	sharedSecret := []byte("session-export-shared-install-secret")
	d1.SetCursorSecret(sharedSecret)
	d2.SetCursorSecret(sharedSecret)
	for _, d := range []*db.DB{d1.DB, d2.DB} {
		coretest.InsertExportSession(t, d, db.Session{
			ID:               "cursor-reset-row",
			Project:          "alpha",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr("2026-05-01T10:00:00Z"),
			MessageCount:     1,
			UserMessageCount: 1,
		})
		coretest.InsertExportSession(t, d, db.Session{
			ID:               "cursor-reset-row-2",
			Project:          "alpha",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr("2026-05-01T09:00:00Z"),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}
	first, err := d1.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Limit:  1,
		Format: "json",
	})
	require.NoError(t, err, "first page")
	require.NotEmpty(t, first.NextCursor)

	_, err = d2.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Cursor: first.NextCursor,
		Limit:  1,
		Format: "json",
	})
	require.Error(t, err, "wrong database cursor")
	require.ErrorIs(t, err, ErrSessionExportCursorReset,
		"expected reset error, got %v", err)

	_, err = d1.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "beta"},
		Cursor: first.NextCursor,
		Limit:  1,
		Format: "json",
	})
	require.Error(t, err, "changed filter cursor")
	require.ErrorIs(t, err, ErrSessionExportCursorConflict,
		"expected conflict error, got %v", err)

	formatChanged, err := d1.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Cursor: first.NextCursor,
		Limit:  1,
		Format: "human",
	})
	require.NoError(t, err, "changed format should not affect cursor identity")
	assert.Equal(t, []string{"cursor-reset-row-2"}, sessionExportRowIDs(formatChanged.Rows))
}

func TestSessionExportCursorAllowsEquivalentFilters(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	for _, row := range []struct {
		id, machine, outcome, ended string
	}{
		{"filter-a", "local", "success", "2026-05-01T10:00:00Z"},
		{"filter-b", "laptop", "failed", "2026-05-01T09:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "filter",
			Machine:          row.machine,
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
			Outcome:          row.outcome,
			HealthGrade:      coretest.Ptr("A"),
		})
		require.NoError(t, d.UpdateSessionSignals(ctx, row.id, db.SessionSignalUpdate{
			Outcome:     row.outcome,
			HealthGrade: coretest.Ptr("A"),
		}), "update filter signals %s", row.id)
	}

	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project:          "filter",
			Machine:          " local, laptop ",
			Outcome:          []string{"success", "failed"},
			HealthGrade:      []string{"A", "B"},
			ExcludeAutomated: true,
		},
		Limit: 1,
	})
	require.NoError(t, err, "first page")
	require.NotEmpty(t, first.NextCursor)

	second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project:        "filter",
			Machine:        "laptop,local",
			Outcome:        []string{"failed", "success"},
			HealthGrade:    []string{"B", "A"},
			AutomatedScope: "human",
		},
		Cursor: first.NextCursor,
		Limit:  1,
	})
	require.NoError(t, err, "equivalent filters should not conflict")
	assert.Equal(t, []string{"filter-b"}, sessionExportRowIDs(second.Rows))
}

func TestSessionExportCursorPreservesTimezoneFilter(t *testing.T) {
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	for _, row := range []struct {
		id, started, ended string
	}{
		{"new-york-late", "2024-06-17T02:30:00Z", "2024-06-17T03:00:00Z"},
		{"new-york-earlier", "2024-06-17T01:30:00Z", "2024-06-17T02:00:00Z"},
		{"utc-only", "2024-06-16T01:30:00Z", "2024-06-16T02:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "timezone-cursor",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr(row.started),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}

	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project:  "timezone-cursor",
			Date:     "2024-06-16",
			Timezone: " America/New_York ",
		},
		Limit: 1,
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"new-york-late"}, sessionExportRowIDs(first.Rows))
	require.NotEmpty(t, first.NextCursor)

	t.Run("cursor owned filter", func(t *testing.T) {
		second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
			Cursor:          first.NextCursor,
			UseCursorFilter: true,
			Limit:           1,
		})
		require.NoError(t, err, "resume with embedded filter")
		assert.Equal(t,
			[]string{"new-york-earlier"}, sessionExportRowIDs(second.Rows))
		assert.Empty(t, second.NextCursor)
	})

	t.Run("equivalent timezone", func(t *testing.T) {
		second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
			Filter: db.SessionFilter{
				Project:  "timezone-cursor",
				Date:     "2024-06-16",
				Timezone: "America/New_York",
			},
			Cursor: first.NextCursor,
			Limit:  1,
		})
		require.NoError(t, err, "resume with equivalent timezone")
		assert.Equal(t,
			[]string{"new-york-earlier"}, sessionExportRowIDs(second.Rows))
	})

	t.Run("changed timezone", func(t *testing.T) {
		_, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
			Filter: db.SessionFilter{
				Project:  "timezone-cursor",
				Date:     "2024-06-16",
				Timezone: "UTC",
			},
			Cursor: first.NextCursor,
			Limit:  1,
		})
		require.Error(t, err, "changed timezone")
		assert.ErrorIs(t, err, ErrSessionExportCursorConflict)
	})
}

func TestSessionExportCursorTreatsDefaultAndExplicitUTCAsEquivalent(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	for _, row := range []struct {
		id, started, ended string
	}{
		{"utc-later", "2024-06-16T03:00:00Z", "2024-06-16T04:00:00Z"},
		{"utc-earlier", "2024-06-16T01:00:00Z", "2024-06-16T02:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID: row.id, Project: "utc-cursor", Machine: "local", Agent: "claude",
			StartedAt: new(row.started), EndedAt: new(row.ended),
			MessageCount: 1, UserMessageCount: 1,
		})
	}

	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "utc-cursor", Date: "2024-06-16"},
		Limit:  1,
	})
	require.NoError(t, err, "first page")
	require.Equal(t, []string{"utc-later"}, sessionExportRowIDs(first.Rows))
	require.NotEmpty(t, first.NextCursor)

	second, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{
			Project: "utc-cursor", Date: "2024-06-16", Timezone: "UTC",
		},
		Cursor: first.NextCursor,
		Limit:  1,
	})
	require.NoError(t, err, "explicit UTC should match the default timezone")
	assert.Equal(t, []string{"utc-earlier"}, sessionExportRowIDs(second.Rows))
}

func TestSessionExportCursorTamperingReturnsInvalidCursor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "tamper-db"), "set database id")
	for _, row := range []struct {
		id, ended string
	}{
		{"tamper-a", "2026-05-01T10:00:00Z"},
		{"tamper-b", "2026-05-01T09:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "tamper",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}
	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "tamper"},
		Limit:  1,
	})
	require.NoError(t, err, "first page")

	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "tamper"},
		Cursor: tamperSessionExportCursorDatabaseID(t, first.NextCursor, "other-db"),
		Limit:  1,
	})
	require.Error(t, err, "tampered cursor")
	require.ErrorIs(t, err, listingdb.ErrInvalidCursor,
		"expected invalid cursor, got %v", err)
	assert.NotErrorIs(t, err, ErrSessionExportCursorReset,
		"tampered cursor must not be treated as a valid wrong-database cursor")
}

func TestSessionExportCursorRejectsForgeryWithKnownKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	require.NoError(t, d.SetDatabaseIDForTest(ctx, "forge-db"), "set database id")
	for _, row := range []struct {
		id, ended string
	}{
		{"forge-a", "2026-05-01T10:00:00Z"},
		{"forge-b", "2026-05-01T09:00:00Z"},
	} {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               row.id,
			Project:          "forge",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(row.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}
	first, err := d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "forge"},
		Limit:  1,
	})
	require.NoError(t, err, "first page")
	require.NotEmpty(t, first.NextCursor, "next cursor")

	// A consumer holding a cursor must not be able to widen its scope by
	// rewriting the payload and re-signing with a publicly known key, such
	// as the constant this cursor was signed with before per-install
	// secrets.
	parts := strings.Split(first.NextCursor, ".")
	require.Len(t, parts, 2, "cursor parts")
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err, "decode cursor payload")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(data, &payload), "unmarshal payload")
	payload["filters"] = map[string]any{}
	forged, err := json.Marshal(payload)
	require.NoError(t, err, "marshal forged payload")
	mac := hmac.New(sha256.New, []byte("agentsview-session-summary-export-v1"))
	mac.Write(forged)
	forgedCursor := base64.RawURLEncoding.EncodeToString(forged) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{
		Cursor:          forgedCursor,
		UseCursorFilter: true,
		Limit:           1,
	})
	require.Error(t, err, "forged cursor")
	assert.ErrorIs(t, err, listingdb.ErrInvalidCursor,
		"expected invalid cursor, got %v", err)
}

func seedSessionExportPricing(t *testing.T, d *db.DB) {
	t.Helper()
	require.NoError(t, usagedb.New(d).UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         "model-computed",
			InputPerMTok:         money.MustParseDollars("10"),
			OutputPerMTok:        money.MustParseDollars("20"),
			CacheCreationPerMTok: money.MustParseDollars("30"),
			CacheReadPerMTok:     money.MustParseDollars("1"),
		},
		{
			ModelPattern:         "model-reported",
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("2"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("0.5"),
		},
		{
			ModelPattern:         "unreturned-model",
			InputPerMTok:         money.MustParseDollars("100"),
			OutputPerMTok:        money.MustParseDollars("200"),
			CacheCreationPerMTok: money.MustParseDollars("300"),
			CacheReadPerMTok:     money.MustParseDollars("50"),
		},
	}), "upsert pricing")
}

func sessionExportRowsByID(rows []SessionSummaryRow) map[string]SessionSummaryRow {
	out := make(map[string]SessionSummaryRow, len(rows))
	for _, row := range rows {
		out[row.ID] = row
	}
	return out
}

func sessionExportRowIDs(rows []SessionSummaryRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

func sortedSetKeysFromMap[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func tamperSessionExportCursorDatabaseID(
	t *testing.T, cursor, databaseID string,
) string {
	t.Helper()

	parts := strings.Split(cursor, ".")
	require.Len(t, parts, 2, "cursor parts")
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err, "decode cursor payload")
	var payload map[string]any
	require.NoError(t, json.Unmarshal(data, &payload), "unmarshal cursor payload")
	payload["database_id"] = databaseID
	tampered, err := json.Marshal(payload)
	require.NoError(t, err, "marshal tampered cursor payload")
	return base64.RawURLEncoding.EncodeToString(tampered) + "." + parts[1]
}

func assertJSONHasKey(t *testing.T, v any, key string) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err, "marshal value")
	var obj map[string]any
	require.NoError(t, json.Unmarshal(data, &obj), "unmarshal object")
	assert.Contains(t, obj, key)
}

func assertContentFreeJSON(t *testing.T, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err, "marshal content-free JSON")
	var decoded any
	require.NoError(t, json.Unmarshal(data, &decoded), "unmarshal content-free JSON")
	assertNoBannedJSONKeys(t, decoded)
}

func assertNoBannedJSONKeys(t *testing.T, v any) {
	t.Helper()
	banned := map[string]struct{}{
		"message": {}, "messages": {}, "prompt": {}, "response": {},
		"content": {}, "text": {}, "transcript": {},
	}
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if _, ok := banned[k]; ok {
				assert.Failf(t, "banned JSON key", "found key %q", k)
			}
			assertNoBannedJSONKeys(t, child)
		}
	case []any:
		for _, child := range x {
			assertNoBannedJSONKeys(t, child)
		}
	}
}

func sortableInt(v int) string {
	return string(rune('a'+(v/100)%10)) +
		string(rune('a'+(v/10)%10)) +
		string(rune('a'+v%10))
}

func TestSessionExportV7SinglePassFingerprintsMatchAndAvoidRescan(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()

	// Include tied last_activity_at values to exercise the id tiebreaker across
	// page boundaries.
	fixtures := []struct {
		id, ended string
	}{
		{"s-01", "2026-05-01T10:00:00Z"},
		{"s-02", "2026-05-01T09:00:00Z"},
		{"s-03", "2026-05-01T09:00:00Z"},
		{"s-04", "2026-05-01T08:00:00Z"},
		{"s-05", "2026-05-01T07:00:00Z"},
	}
	for _, f := range fixtures {
		coretest.InsertExportSession(t, d.DB, db.Session{
			ID:               f.id,
			Project:          "alpha",
			Machine:          "local",
			Agent:            "claude",
			StartedAt:        coretest.Ptr("2026-05-01T00:00:00Z"),
			EndedAt:          coretest.Ptr(f.ended),
			MessageCount:     1,
			UserMessageCount: 1,
		})
	}

	runPage := func(cursor string) (SessionExportResult, []string) {
		var observed []string
		tx, err := d.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		res, err := d.exportSessionSummariesTx(ctx, tx, SessionExportOptions{
			Filter: db.SessionFilter{Project: "alpha"},
			Cursor: cursor,
			Limit:  2,
			Format: "json",
		}, true, sessionExportActivitySource{
			observe: func(q string, _ []any) {
				observed = append(observed, q)
			},
		})
		require.NoError(t, err)
		return res, observed
	}

	countFingerprintQueries := func(queries []string) int {
		n := 0
		for _, q := range queries {
			if strings.Contains(q, "SELECT id,") && strings.Contains(q, "AS last_activity_sort") {
				n++
			}
		}
		return n
	}

	// Page 1: 1 snapshot scan, 0 prefix scans (prefix hashed from page rows).
	p1, q1 := runPage("")
	require.Equal(t, []string{"s-01", "s-02"}, sessionExportRowIDs(p1.Rows))
	require.NotEmpty(t, p1.NextCursor)
	assert.Equal(t, 1, countFingerprintQueries(q1), "page 1 should run only one fingerprint scan")

	// Page 2: 1 combined snapshot+prefix scan (reused for next cursor, 0 extra scans).
	p2, q2 := runPage(p1.NextCursor)
	require.Equal(t, []string{"s-03", "s-04"}, sessionExportRowIDs(p2.Rows))
	require.NotEmpty(t, p2.NextCursor)
	assert.Equal(t, 1, countFingerprintQueries(q2), "page 2 should run only one fingerprint scan")

	// Independently compute page 2's expected snapshot and prefix digests from
	// raw SQLite rows using the exact v7 wire encoding (`%.17f\x00activity\x00id\x00`)
	// without reusing production hashing helpers.
	c2, err := d.decodeSessionExportCursor(p2.NextCursor)
	require.NoError(t, err)
	wantSnapHash := sha256.New()
	wantPrefHash := sha256.New()
	wantSnapCount, wantPrefCount := 0, 0
	rawRows, err := d.Reader().QueryContext(ctx, `
		SELECT id, ended_at, julianday(ended_at) AS sort_val
		FROM sessions
		WHERE project = 'alpha' AND deleted_at IS NULL AND julianday(ended_at) <= ?
		ORDER BY sort_val DESC, id ASC`, c2.WatermarkSort)
	require.NoError(t, err)
	defer rawRows.Close()
	for rawRows.Next() {
		var id, act string
		var sortVal float64
		require.NoError(t, rawRows.Scan(&id, &act, &sortVal))
		entry := fmt.Appendf(nil, "%.17f\x00%s\x00%s\x00", sortVal, act, id)
		wantSnapHash.Write(entry)
		wantSnapCount++
		if wantPrefCount < 4 {
			wantPrefHash.Write(entry)
			wantPrefCount++
		}
	}
	require.NoError(t, rawRows.Err())
	wantSnapDigest := hex.EncodeToString(wantSnapHash.Sum(nil))
	wantPrefDigest := hex.EncodeToString(wantPrefHash.Sum(nil))
	assert.Equal(t, wantSnapCount, c2.SnapshotCount)
	assert.Equal(t, wantSnapDigest, c2.SnapshotDigest)
	assert.Equal(t, wantPrefCount, c2.PrefixCount)
	assert.Equal(t, wantPrefDigest, c2.PrefixDigest)

	// Page 3: final page, 1 combined scan, no next cursor.
	p3, q3 := runPage(p2.NextCursor)
	require.Equal(t, []string{"s-05"}, sessionExportRowIDs(p3.Rows))
	assert.Empty(t, p3.NextCursor)
	assert.Equal(t, 1, countFingerprintQueries(q3), "page 3 should run only one fingerprint scan")

	// Legacy prefix-only cursor (no SnapshotDigest) still verifies and advances.
	legacyPayload, err := d.decodeSessionExportCursor(p1.NextCursor)
	require.NoError(t, err)
	legacyPayload.SnapshotCount = 0
	legacyPayload.SnapshotDigest = ""
	legacyCursor, err := d.encodeSessionExportCursor(legacyPayload)
	require.NoError(t, err)
	p2Legacy, q2Legacy := runPage(legacyCursor)
	require.Equal(t, []string{"s-03", "s-04"}, sessionExportRowIDs(p2Legacy.Rows))
	c2Legacy, err := d.decodeSessionExportCursor(p2Legacy.NextCursor)
	require.NoError(t, err)
	assert.Equal(t, wantPrefCount, c2Legacy.PrefixCount)
	assert.Equal(t, wantPrefDigest, c2Legacy.PrefixDigest)
	assert.Equal(t, 2, countFingerprintQueries(q2Legacy), "prefix-only cursor runs 1 prefix verify + 1 snapshot build")

	// Mutating a prefix row still triggers cursor_reset on page 2.
	_, err = d.Writer().ExecContext(ctx,
		`UPDATE sessions SET ended_at = '2026-05-01T09:30:00Z' WHERE id = 's-02'`)
	require.NoError(t, err)
	_, err = d.ExportSessionSummaries(ctx, SessionExportOptions{
		Filter: db.SessionFilter{Project: "alpha"},
		Cursor: p1.NextCursor,
		Limit:  2,
		Format: "json",
	})
	require.ErrorIs(t, err, ErrSessionExportCursorReset)
}

func TestSessionExportStartFolders(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	for _, s := range []db.Session{
		{ID: "a", Machine: "local", Agent: "claude", StartCwd: "/old", Cwd: "/later", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z")},
		{ID: "b", Machine: "local", Agent: "codex", StartCwd: "/b/Desktop", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z")},
		{ID: "foreign", Machine: "other-machine", Agent: "codex", StartCwd: "/foreign", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z")},
	} {
		coretest.InsertExportSession(t, d.DB, s)
	}
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "a", Machine: "local", Agent: "claude", StartCwd: "/a/Desktop", Cwd: "/new", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z"), MessageCount: 1}))
	unknownHost, err := d.ExportSessionSummaries(ctx, SessionExportOptions{StartFolders: true})
	require.NoError(t, err)
	for _, row := range unknownHost.Rows {
		assert.Empty(t, row.StartFolder)
	}
	d.SetReportingMachine("this-machine")
	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{StartFolders: true, Limit: 1})
	require.NoError(t, err)
	rows := map[string]SessionSummaryRow{}
	for _, page := range pages {
		for _, row := range page.Rows {
			rows[row.ID] = row
		}
	}
	assert.Equal(t, "/a/Desktop", rows["a"].StartFolder)
	assert.Equal(t, "/b/Desktop", rows["b"].StartFolder)
	assert.Empty(t, rows["foreign"].StartFolder)
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, "origin-a"))
	restored, err := d.ExportSessionSummaries(ctx, SessionExportOptions{StartFolders: true})
	require.NoError(t, err)
	for _, row := range restored.Rows {
		assert.Empty(t, row.StartFolder)
	}
}

func TestSessionExportFilterStartingFolder(t *testing.T) {
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	require.NoError(t, artifactdb.New(d.DB).ConfigureArtifactLocalMachine(ctx, "this-machine"))
	for _, s := range []db.Session{
		{ID: "a", Machine: "local", StartCwd: "/a", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z"), MessageCount: 1},
		{ID: "b", Machine: "local", StartCwd: "/b", StartedAt: coretest.Ptr("2026-01-02T00:00:00Z"), MessageCount: 1},
		{ID: "foreign", Machine: "other-machine", StartCwd: "/a", StartedAt: coretest.Ptr("2026-01-01T00:00:00Z"), MessageCount: 1},
	} {
		coretest.InsertExportSession(t, d.DB, s)
	}
	opts := SessionExportOptions{Filter: db.SessionFilter{StartFolders: []string{"/b", "/a", "/a"}}, Limit: 1}
	t.Run("unmapped machine", func(t *testing.T) {
		result, err := d.ExportSessionSummaries(ctx, opts)
		require.NoError(t, err)
		assert.Empty(t, result.Rows)
	})
	d.SetReportingMachine("this-machine")
	for _, schema := range []int{export.SessionSummarySchemaVersion, export.SessionSummaryIDOrderSchemaVersion} {
		opts.SchemaVersion = schema
		t.Run(fmt.Sprintf("schema %d", schema), func(t *testing.T) {
			t.Run("cursor versions", func(t *testing.T) {
				legacyOpts := opts
				legacyOpts.Filter.StartFolders = nil
				legacy, err := d.ExportSessionSummaries(ctx, legacyOpts)
				require.NoError(t, err)
				legacyPayload, err := d.decodeSessionExportCursor(legacy.NextCursor)
				require.NoError(t, err)
				folder, err := d.ExportSessionSummaries(ctx, opts)
				require.NoError(t, err)
				folderPayload, err := d.decodeSessionExportCursor(folder.NextCursor)
				require.NoError(t, err)
				assert.NotEqual(t, legacyPayload.SchemaVersion, folderPayload.SchemaVersion)
				folderPayload.SchemaVersion = -1
				folderPayload.Filters.StartFolders = nil
				folderCursor, err := d.encodeSessionExportCursor(folderPayload)
				require.NoError(t, err)
				_, err = d.decodeSessionExportCursor(folderCursor)
				require.Error(t, err)
			})
			t.Run("filter results", func(t *testing.T) {
				pages, err := d.ExportAllSessionSummaries(ctx, opts)
				require.NoError(t, err)
				var ids []string
				for _, page := range pages {
					ids = append(ids, sessionExportRowIDs(page.Rows)...)
				}
				assert.ElementsMatch(t, []string{"a", "b"}, ids)
				first, err := d.ExportSessionSummaries(ctx, opts)
				require.NoError(t, err)
				require.Len(t, first.Rows, 1)
			})
			t.Run("cursor resumes equivalent filter", func(t *testing.T) {
				first, err := d.ExportSessionSummaries(ctx, opts)
				require.NoError(t, err)
				require.NotEmpty(t, first.NextCursor)
				nextOpts := opts
				nextOpts.Cursor = first.NextCursor
				nextOpts.Filter.StartFolders = []string{"/a", "/b"}
				next, err := d.ExportSessionSummaries(ctx, nextOpts)
				require.NoError(t, err)
				require.Len(t, next.Rows, 1)
				assert.ElementsMatch(t, []string{"a", "b"}, []string{first.Rows[0].ID, next.Rows[0].ID})
				fromCursor, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Cursor: first.NextCursor, UseCursorFilter: true, Limit: 1})
				require.NoError(t, err)
				assert.Equal(t, sessionExportRowIDs(next.Rows), sessionExportRowIDs(fromCursor.Rows))
			})
		})
	}
}

func TestSessionExportFilterStartingFolderIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, legacyFolder, legacyProject string
		identity                          bool
		wantErr                           bool
		want                              []string
	}{
		{name: "matching legacy", legacyFolder: "/home", wantErr: true},
		{name: "unrelated legacy", legacyFolder: "/other", want: []string{"current", "former", "uppercase"}},
		{name: "legacy excluded by project", legacyFolder: "/home", legacyProject: "other", want: []string{"current", "former", "uppercase"}},
		{name: "known identity", legacyFolder: "/home", identity: true, want: []string{"current", "former", "uppercase"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
			ctx := t.Context()
			d.SetReportingMachine("abcdef0123456789abcdef0123456789")
			require.NoError(t, d.SetSyncState(ctx, "machine_alias:former", "abcdef0123456789abcdef0123456789"))
			if tc.identity {
				require.NoError(t, d.SetSyncState(ctx, "artifact_local_installation_id", "11111111111111111111111111111111"))
			}
			for _, s := range []db.Session{
				{ID: "current", Machine: "abcdef0123456789abcdef0123456789", StartCwd: "/home"},
				{ID: "former", Machine: "former", StartCwd: "/home"},
				{ID: "uppercase", Machine: "ABCDEF0123456789ABCDEF0123456789", StartCwd: "/home"},
				{ID: "foreign", Machine: "foreign", StartCwd: "/home"},
				{ID: "legacy", Machine: "local", StartCwd: tc.legacyFolder},
			} {
				s.Project = "p"
				if s.ID == "legacy" && tc.legacyProject != "" {
					s.Project = tc.legacyProject
				}
				s.StartedAt = coretest.Ptr("2026-01-01T00:00:00Z")
				s.MessageCount = 1
				coretest.InsertExportSession(t, d.DB, s)
			}
			result, err := d.ExportSessionSummaries(ctx, SessionExportOptions{StartFolders: true, Filter: db.SessionFilter{Project: "p", StartFolders: []string{"/home"}}})
			if tc.wantErr {
				require.ErrorContains(t, err, "archive local installation identity")
				return
			}
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, sessionExportRowIDs(result.Rows))
			for _, row := range result.Rows {
				assert.Equal(t, "/home", row.StartFolder, row.ID)
			}
		})
	}
}

func TestSessionExportRejectsInvalidUTF8StartFolder(t *testing.T) {
	t.Parallel()
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	_, err := d.ExportSessionSummaries(t.Context(), SessionExportOptions{Filter: db.SessionFilter{StartFolders: []string{string([]byte{0xff})}}})
	require.ErrorContains(t, err, "valid UTF-8")
}

func TestSessionExportProjectRoot(t *testing.T) {
	d := New(analyticsdb.New(usagedb.New(coretest.TestSessionExportDB(t))))
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `INSERT OR REPLACE INTO pg_sync_state (key, value) VALUES ('artifact_local_installation_id', 'this-machine')`)
	require.NoError(t, err)
	d.SetReportingMachine("this-machine")
	cases := []struct {
		id, agent, machine, root, repo, remote, want string
		kind                                         export.WorktreeRelationship
		resolution                                   export.ProjectResolution
	}{
		{id: "local", agent: "grok", machine: "local", root: "/b/project", repo: "/b/project", want: "/b/project"},
		{id: "uppercase", agent: "grok", machine: "THIS-MACHINE", root: "/uppercase", repo: "/uppercase", want: "/uppercase"},
		{id: "uppercase-unverified", machine: "THIS-MACHINE", root: "/uppercase-unverified", repo: "/uppercase-unverified"},
		{id: "literal-backslash", agent: "grok", machine: "local", root: `/work/a\b`, repo: `/work/a\b`, want: `/work/a\b`},
		{id: "linked", agent: "grok", machine: "local", root: "/linked", repo: "/main", kind: export.WorktreeLinked, want: "/main"},
		{id: "cloud", agent: "codex-cloud", machine: "local", root: "/cloud", repo: "/cloud"},
		{id: "remote", machine: "local", root: "/remote", repo: "/remote", remote: "https://github.com/example/repo"},
		{id: "foreign", agent: "grok", machine: "other-machine", root: "/foreign", repo: "/foreign"},
		{id: "ambiguous", machine: "local", root: "/ambiguous", repo: "/ambiguous", resolution: export.ProjectResolutionAmbiguous},
		{id: "unverified", machine: "local", root: "/unverified", repo: "/unverified"},
		{id: "missing", machine: "local"},
	}
	for _, tc := range cases {
		agent := tc.agent
		if agent == "" {
			agent = "codex"
		}
		coretest.InsertExportSession(t, d.DB, db.Session{ID: tc.id, Project: tc.id, Machine: tc.machine, Agent: agent, StartCwd: "/a/start", Cwd: tc.root, StartedAt: coretest.Ptr("2026-07-28T12:00:00Z")})
		if tc.root != "" {
			obs := export.ProjectIdentityObservation{SessionID: tc.id, Project: tc.id, Machine: tc.machine, RootPath: tc.root, RepositoryPath: tc.repo, GitRemote: tc.remote, WorktreeRelationship: tc.kind, RemoteResolution: tc.resolution, PathExact: agent == "grok"}
			if tc.id == "linked" {
				obs.WorktreeRootPath = tc.root
			}
			if tc.id == "remote" {
				obs.RepositoryPath, obs.PathExact, obs.SourceRecorded = "", true, true
			}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
		}
	}
	for _, mode := range []string{"bulk", "paginated"} {
		for _, fields := range [][]string{{"id", "project_root", "project"}, {"project_root"}, {"id", "project", "project_root", "start_folder"}} {
			t.Run(mode+"/"+strings.Join(fields, ","), func(t *testing.T) {
				opts := SessionExportOptions{Fields: fields, Limit: 1}
				var rows []SessionSummaryRow
				if mode == "bulk" {
					pages, err := d.ExportAllSessionSummaries(ctx, opts)
					require.NoError(t, err)
					for _, page := range pages {
						if !slices.Contains(fields, "project") {
							assert.Empty(t, page.Projects)
						}
						rows = append(rows, page.Rows...)
					}
				} else {
					for {
						page, err := d.ExportSessionSummaries(ctx, opts)
						require.NoError(t, err)
						if !slices.Contains(fields, "project") {
							assert.Empty(t, page.Projects)
						}
						rows = append(rows, page.Rows...)
						if page.NextCursor == "" {
							break
						}
						opts.Cursor = page.NextCursor
					}
				}
				got := sessionExportRowsByID(rows)
				require.Len(t, got, len(cases))
				for _, tc := range cases {
					assert.Equal(t, tc.want, got[tc.id].ProjectRoot, tc.id)
				}
				if slices.Contains(fields, "project") {
					// A path-only unverified snapshot may have no identity at all.
					if identity := got["unverified"].ProjectReference.Identity; identity != nil {
						assert.Empty(t, identity.RootKey)
					}
					if identity := got["uppercase-unverified"].ProjectReference.Identity; identity != nil {
						assert.Empty(t, identity.RootKey)
					}
					if assert.NotNil(t, got["local"].ProjectReference.Identity) {
						assert.NotEmpty(t, got["local"].ProjectReference.Identity.RootKey)
					}
					if assert.NotNil(t, got["uppercase"].ProjectReference.Identity) {
						assert.NotEmpty(t, got["uppercase"].ProjectReference.Identity.RootKey)
					}
					if assert.NotNil(t, got["remote"].ProjectReference.Identity) {
						assert.NotEmpty(t, got["remote"].ProjectReference.Identity.RootKey)
					}
				}
				if mode == "paginated" && slices.Contains(fields, "start_folder") {
					assert.Equal(t, "/a/start", got["local"].StartFolder)
					assert.Nil(t, got["cloud"].ProjectReference.Identity)
				}
			})
		}
	}
	d.SetReportingMachine("")
	page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Fields: []string{"project_root"}, Limit: 100})
	require.NoError(t, err)
	for _, row := range page.Rows {
		assert.Empty(t, row.ProjectRoot)
	}
	d.SetReportingMachine("this-machine")
	for _, fields := range [][]string{nil, {"id", "project"}} {
		page, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Fields: fields, Limit: 100})
		require.NoError(t, err)
		for _, row := range page.Rows {
			assert.Empty(t, row.ProjectRoot)
		}
	}
}

func TestSessionExportFiltersEqualRejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	equal, err := sessionExportFiltersEqual(
		sessionExportCursorFilters{Project: "\xff"},
		sessionExportCursorFilters{Project: "\xfe"},
	)
	require.Error(t, err)
	assert.False(t, equal)
}
