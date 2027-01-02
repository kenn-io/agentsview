//go:build pgtest

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/artifact"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawtest"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPGRawParityCommand(t *testing.T) {
	dsn := os.Getenv("TEST_PG_URL")
	if dsn == "" {
		t.Skip("TEST_PG_URL not configured")
	}
	hostedCfg, hostedAdmin := hostedRuntimeConfig(t)
	hostedRuntime, err := postgres.OpenHosted(
		t.Context(), hostedCfg.PG.URL, hostedCfg.PG.Schema, hostedCfg.PG.RawTenant, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hostedRuntime.Close()) })

	nonce := make([]byte, 8)
	_, err = rand.Read(nonce)
	require.NoError(t, err)
	legacySchema := "legacy_parity_cmd_" + hex.EncodeToString(nonce)
	legacyAdmin, err := postgres.Open(t.Context(), dsn, legacySchema, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, err := legacyAdmin.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+legacySchema+`" CASCADE`)
		assert.NoError(t, err)
		assert.NoError(t, legacyAdmin.Close())
	})
	require.NoError(t, postgres.EnsureSchema(t.Context(), legacyAdmin, legacySchema))

	// Populate legacy via pg push and hosted via raw capture + worker derivation.
	root := t.TempDir()
	rawtest.Claude(t, root)
	rawtest.ClaudeChild(t, root)
	oracle, engine := rawtest.Oracle(t, parser.AgentClaude, root, "", "")
	require.Equal(t, 2, rawtest.SyncOracle(t, engine))

	syncer, err := postgres.New(t.Context(), dsn, legacySchema, oracle, "capture-device", false, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, syncer.Close()) })
	_, err = syncer.Push(t.Context(), true, nil)
	require.NoError(t, err)

	version := rawProcessingVersion()
	metadata, err := postgres.NewHostedRawIngestStore(hostedRuntime, hostedCfg.PG.RawTenant, version)
	require.NoError(t, err)
	identity, err := rawsync.NewAuthIdentity(hostedCfg.PG.RawTenant, "dev-cli-parity")
	require.NoError(t, err)
	_, err = hostedRuntime.ExecContext(
		t.Context(),
		`INSERT INTO raw_devices(device_id,display_name,credential_sha256,created_at) VALUES($1,'synthetic cli device',$2,clock_timestamp())`,
		identity.DeviceID, make([]byte, 32),
	)
	require.NoError(t, err)

	provider, ok := providers.New(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.True(t, sources.Complete)

	cpDir := t.TempDir()
	cp, err := rawcheckpoint.OpenWithOptions(t.Context(), filepath.Join(cpDir, "checkpoint.db"), rawcheckpoint.Options{
		SpoolDir: filepath.Join(cpDir, "spool"), MaxOutboxBytes: 4 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cp.Close()) })
	require.NoError(t, cp.SetDevice(t.Context(), identity.DeviceID))

	repo, err := artifact.OpenRepository(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, repo.Close()) })
	objects, err := rawsync.NewArtifactObjectStore(repo.Content())
	require.NoError(t, err)
	limits := rawsync.DefaultManifestLimits()
	service, err := rawsync.NewService(objects, metadata, limits, version)
	require.NoError(t, err)

	dispatch, err := rawderive.NewProviderParser(providers.Factories(), "hosted-worker")
	require.NoError(t, err)
	sink, err := postgres.NewRawProjectionStore(t.Context(), hostedRuntime, postgres.RawProjectionOptions{Tenant: hostedCfg.PG.RawTenant})
	require.NoError(t, err)
	worker, err := rawderive.NewWorker(rawderive.WorkerConfig{
		Queue: metadata, Manifests: rawderive.ManifestLoader{Store: objects, Limits: limits},
		Materializer: rawderive.Materializer{Store: objects, BaseDir: t.TempDir(), MaxTotalBytes: 4 << 20},
		Parser:       dispatch, Projection: sink, Owner: "worker-cli", BatchSize: 1,
		LeaseDuration: time.Minute, HeartbeatInterval: 10 * time.Second, AttemptTimeout: time.Minute,
		RetryBase: time.Second, RetryMax: time.Minute, MaxAttempts: 3,
	})
	require.NoError(t, err)

	for _, source := range sources.Sources {
		capture, err := rawcapture.New(cp).Capture(t.Context(), provider, source)
		require.NoError(t, err)
		require.Equal(t, rawcapture.StatusCaptured, capture.Status)
		manifest, found, err := cp.FinalizeNextManifest(t.Context(), identity.DeviceID)
		require.NoError(t, err)
		require.True(t, found)
		for _, entry := range manifest.Entries {
			for _, obj := range entry.Objects {
				missing, err := service.MissingObjects(t.Context(), identity, parser.AgentClaude, []rawsync.ObjectRef{obj})
				require.NoError(t, err)
				if len(missing) == 0 {
					continue
				}
				file, err := os.Open(cp.ObjectPath(obj))
				require.NoError(t, err)
				_, uploadErr := service.FinalizeObject(t.Context(), identity, parser.AgentClaude, obj, file)
				require.NoError(t, file.Close())
				require.NoError(t, uploadErr)
			}
		}
		commit, err := service.CommitManifest(t.Context(), identity, manifest)
		require.NoError(t, err)
		require.NoError(t, cp.BindFinalizedCommit(t.Context(), identity.DeviceID, manifest.CaptureID, commit))
		_, err = cp.AcknowledgeGeneration(t.Context(), identity.DeviceID, manifest.CaptureID, commit)
		require.NoError(t, err)
		res, err := worker.RunBatch(t.Context())
		require.NoError(t, err)
		require.Equal(t, rawderive.BatchResult{Claimed: 1, Succeeded: 1}, res)
	}

	// Write config.toml with legacy, hosted, and a misconfigured hosted-without-raw_tenant target.
	t.Setenv("AGENTSVIEW_DATA_DIR", hostedCfg.DataDir)
	t.Setenv("AGENTSVIEW_PG_URL", "")
	t.Setenv("AGENTSVIEW_PG_SCHEMA", "")
	configText := fmt.Sprintf(`
default_pg = "hosted"

[pg.legacy]
url = %q
schema = %q

[pg.hosted]
url = %q
schema = %q
raw_tenant = %q

[pg.hosted_as_legacy]
url = %q
schema = %q
`, dsn, legacySchema, hostedCfg.PG.URL, hostedCfg.PG.Schema, hostedCfg.PG.RawTenant, dsn, hostedCfg.PG.Schema)
	require.NoError(t, os.WriteFile(filepath.Join(hostedCfg.DataDir, "config.toml"), []byte(configText), 0o600))

	runParity := func(args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		cmd := newRootCommand()
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(append([]string{"replica", "pg", "raw-parity"}, args...))
		err := cmd.ExecuteContext(t.Context())
		return stdout.String(), stderr.String(), err
	}

	// 1. Clean pass exits 0 and emits JSON report with pass=true.
	out, errOut, err := runParity("--legacy", "legacy", "--json")
	require.NoError(t, err, out+errOut)
	assert.Empty(t, errOut)
	var report postgres.RawParityReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	assert.True(t, report.Pass)
	assert.Equal(t, 2, report.Counts.Equal)
	assert.Empty(t, report.Discrepancies)
	assert.NotContains(t, out, root)
	assert.NotContains(t, out, dsn)

	// 2. Reject a different target name pointing at a hosted-owned schema.
	_, _, err = runParity("--legacy", "hosted_as_legacy", "hosted")
	require.ErrorContains(t, err, "hosted-owned schema")

	// 3. Mutate one hosted session column -> emits pure JSON report and returns silent exit code 2.
	_, err = hostedAdmin.ExecContext(t.Context(),
		`UPDATE "`+hostedCfg.PG.Schema+`".sessions SET git_branch = 'drifted-cli' WHERE provenance_kind = 'raw' AND id IN (SELECT session_id FROM "`+hostedCfg.PG.Schema+`".raw_session_branches WHERE member_id = $1)`,
		rawtest.ClaudeID,
	)
	require.NoError(t, err)
	out, errOut, err = runParity("--legacy", "legacy", "--json")
	require.Error(t, err)
	assert.Empty(t, errOut)
	var exitErr *cli.ExitError
	require.True(t, errors.As(err, &exitErr), "expected cliExitError, got %T: %v", err, err)
	assert.Equal(t, rawParityFailExitCode, exitErr.Code)
	assert.True(t, exitErr.Silent)

	var failReport postgres.RawParityReport
	require.NoError(t, json.Unmarshal([]byte(out), &failReport), out)
	assert.False(t, failReport.Pass)
	assert.Equal(t, 1, failReport.Counts.Equal)
	assert.Equal(t, 1, failReport.Counts.Differs)
	require.Len(t, failReport.Discrepancies, 1)
	assert.Contains(t, failReport.Discrepancies[0].Differing, "sessions.git_branch")
}
