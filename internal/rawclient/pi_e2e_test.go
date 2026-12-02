package rawclient_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawupload"
)

func TestPiRawSyncCaptureUploadDeriveLifecycle(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			ctx := t.Context()
			httpServer, auth, objects := NewRawSyncServerForTest(t)
			enrollment, err := auth.EnrollDevice(ctx, "tenant-pi-test", "collector-test")
			require.NoError(t, err)
			checkpoint, err := rawcheckpoint.Open(ctx, filepath.Join(t.TempDir(), "checkpoint.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, checkpoint.Close()) })
			require.NoError(t, checkpoint.SetDevice(ctx, enrollment.Identity.DeviceID))
			client, err := rawclient.NewClient(rawclient.Config{BaseURL: httpServer.URL, DeviceID: enrollment.Identity.DeviceID, Credential: enrollment.Credential, HTTPClient: httpServer.Client(), ChunkBytes: 128})
			require.NoError(t, err)
			uploader := rawupload.New(checkpoint, client, enrollment.Identity.DeviceID)
			capturer := rawcapture.New(checkpoint)
			root := t.TempDir()
			childRel := "project/child.jsonl"
			parentRel := "project/parent-file.jsonl"
			switch agent {
			case parser.AgentPi, parser.AgentOMO:
				childRel = "project/parent-file/task/run-0/session.jsonl"
			case parser.AgentOMP:
				childRel = "project/parent-file/agent.jsonl"
			case parser.AgentPrimeAgent:
				childRel = "child.jsonl"
				parentRel = "parent-file.jsonl"
			default:
			}
			child := filepath.Join(root, filepath.FromSlash(childRel))
			parent := filepath.Join(root, filepath.FromSlash(parentRel))
			write := func(path, body string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			}
			write(parent, `{"type":"session","id":"parent-header"}`+"\n")
			title := ""
			if agent == parser.AgentOMP {
				title = `{"type":"title","title":"Title one"}` + "\n"
			}
			// Structural parents apply to nested Pi/OMO/OMP; flat siblings use parentSession.
			parentHint := ""
			if agent == parser.AgentStepCode || agent == parser.AgentPrimeAgent {
				parentHint = `,"parentSession":"parent-file.jsonl"`
			}
			content := title + `{"type":"session","id":"child-header","cwd":"/work/project"` + parentHint + "}\n" +
				`{"type":"message","id":"u1","message":{"role":"user","content":"capture this"}}` + "\n" +
				`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"toolCall","id":"call1","name":"bash","arguments":{"command":"echo hello"}}]}}` + "\n" +
				`{"type":"message","id":"r1","parentId":"a1","message":{"role":"toolResult","toolCallId":"call1","content":"hello"}}` + "\n"
			write(child, content)
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "collector"})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(ctx, provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			source := sources[0]
			capture, err := capturer.Capture(ctx, provider, source)
			require.NoError(t, err)
			require.Equal(t, rawcapture.StatusCaptured, capture.Status)
			upload := func(wantGeneration int64) rawsync.CanonicalManifest {
				result, found, err := uploader.UploadNext(ctx)
				require.NoError(t, err)
				require.True(t, found)
				assert.Equal(t, wantGeneration, result.Generation)
				_, reader, err := objects.OpenManifest(ctx, enrollment.Identity, result.ManifestID)
				require.NoError(t, err)
				payload, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				manifest, err := rawsync.ParseCanonicalManifest(enrollment.Identity, result.ManifestID, payload, rawsync.DefaultManifestLimits())
				require.NoError(t, err)
				assert.Equal(t, agent, manifest.Manifest.Provider)
				assert.Equal(t, source.Key, manifest.Manifest.SourceKey)
				return manifest
			}
			// Provider parent resolution is owned by the rawderive replay tests; this
			// only proves the uploaded manifest and stored objects derive a session.
			assertHostedDerives := func(manifest rawsync.CanonicalManifest) {
				// Derivation cannot consult the original collector tree.
				offline := root + "-offline"
				require.NoError(t, os.Rename(root, offline))
				defer func() { require.NoError(t, os.Rename(offline, root)) }()
				materialized, err := (rawderive.Materializer{Store: objects, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(ctx, manifest)
				require.NoError(t, err)
				defer func() { require.NoError(t, materialized.Cleanup()) }()
				dispatch, err := rawderive.NewProviderParser(parser.ProviderFactories(), "worker")
				require.NoError(t, err)
				hosted, err := dispatch.Parse(ctx, manifest, materialized)
				require.NoError(t, err)
				require.Len(t, hosted.Outcome.Results, 1)
				assert.Equal(t, provider.Definition().IDPrefix+"child-header", hosted.Outcome.Results[0].Result.Session.ID)
			}
			manifest := upload(1)
			require.Len(t, manifest.Manifest.Entries, 2)
			assertHostedDerives(manifest)
			appendLine := `{"type":"message","id":"u2","message":{"role":"user","content":"appended"}}` + "\n"
			content += appendLine
			write(child, content)
			write(parent, `{"type":"session","id":"parent-header"}`+"\n"+appendLine)
			appended, err := capturer.Capture(ctx, provider, source)
			require.NoError(t, err)
			assert.Equal(t, rawcapture.StatusCaptured, appended.Status)
			appendedManifest := upload(2)
			for _, path := range []string{childRel, parentRel} {
				firstObjects := piManifestEntry(t, manifest.Manifest.Entries, path).Objects
				laterObjects := piManifestEntry(t, appendedManifest.Manifest.Entries, path).Objects
				require.Greater(t, len(laterObjects), len(firstObjects))
				assert.Equal(t, firstObjects, laterObjects[:len(firstObjects)])
			}
		})
	}
}

func piManifestEntry(t *testing.T, entries []rawsync.Entry, path string) rawsync.Entry {
	t.Helper()
	for _, entry := range entries {
		if entry.Path == path {
			return entry
		}
	}
	require.FailNow(t, "missing captured entry", path)
	return rawsync.Entry{}
}
