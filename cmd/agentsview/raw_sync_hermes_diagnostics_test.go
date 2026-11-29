package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawwatch"
)

type hermesDiagnosticCase struct {
	name string
	root func(t *testing.T, base string) string
	// warning returns the guidance the user must see for root.
	warning func(root string) string
	// captured is how many homes still upload despite the warning.
	captured int64
}

func hermesDiagnosticCases() []hermesDiagnosticCase {
	return []hermesDiagnosticCase{
		{
			name: "bare sessions root with its own database",
			root: func(t *testing.T, base string) string {
				t.Helper()
				home := filepath.Join(base, "agents", "sessions")
				writeHermesProfileState(t, home, "home-session")
				return home
			},
			warning: func(root string) string {
				return "hermes: raw capture skipped " + root + ": it holds its own state.db or sessions directory; configure " + filepath.Join(root, "state.db") + " to upload it as a Hermes home"
			},
		},
		{
			name: "home over the manifest entry limit",
			root: func(t *testing.T, base string) string {
				t.Helper()
				home := filepath.Join(base, "home")
				writeHermesProfileState(t, home, "home-session")
				dir := filepath.Join(home, "sessions")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				for i := range 4096 {
					require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("s%05d.jsonl", i)), []byte("{}\n"), 0o600))
				}
				return home
			},
			warning: func(root string) string {
				return "hermes: raw capture skipped " + root + ": Hermes home has at least 4097 manifest entries; the per-home limit is 4096"
			},
		},
		{
			name: "sessions link outside the home",
			root: func(t *testing.T, base string) string {
				t.Helper()
				home := filepath.Join(base, "home")
				writeHermesProfileState(t, home, "home-session")
				outside := filepath.Join(base, "outside", "sessions")
				require.NoError(t, os.MkdirAll(outside, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(outside, "one.jsonl"), []byte("{}\n"), 0o600))
				requireSymlinkOrSkip(t, outside, filepath.Join(home, "sessions"))
				return filepath.Join(home, "sessions")
			},
			warning: func(root string) string {
				outside := filepath.Join(filepath.Dir(filepath.Dir(root)), "outside", "sessions")
				return "hermes: raw capture skipped " + root + ": transcripts in " + outside + " are outside the home and are not uploaded; add " + outside + " to hermes_sessions_dirs to upload them"
			},
			captured: 1,
		},
		{
			name: "sessions link outside the home whose target is missing",
			root: func(t *testing.T, base string) string {
				t.Helper()
				home := filepath.Join(base, "home")
				writeHermesProfileState(t, home, "home-session")
				outside := filepath.Join(base, "outside", "sessions")
				require.NoError(t, os.MkdirAll(outside, 0o700))
				requireSymlinkOrSkip(t, outside, filepath.Join(home, "sessions"))
				require.NoError(t, os.RemoveAll(filepath.Dir(outside)))
				return filepath.Join(home, "sessions")
			},
			warning: func(root string) string {
				outside := filepath.Join(filepath.Dir(filepath.Dir(root)), "outside", "sessions")
				return "hermes: raw capture skipped " + root + ": transcripts in " + outside + " are outside the home and are not uploaded; add " + outside + " to hermes_sessions_dirs to upload them"
			},
			captured: 1,
		},
		{
			name: "linked database",
			root: func(t *testing.T, base string) string {
				t.Helper()
				home := filepath.Join(base, "home")
				require.NoError(t, os.MkdirAll(filepath.Join(home, "sessions"), 0o700))
				store := filepath.Join(base, "store")
				writeHermesProfileState(t, store, "store-session")
				requireSymlinkOrSkip(t, filepath.Join(store, "state.db"), filepath.Join(home, "state.db"))
				return home
			},
			warning: func(root string) string {
				return "hermes: raw capture skipped " + root + ": " + filepath.Join(root, "state.db") + " is not a regular file; replace it with the Hermes database file or remove it"
			},
		},
		{
			name: "sessions is a file",
			root: func(t *testing.T, base string) string {
				t.Helper()
				home := filepath.Join(base, "home")
				writeHermesProfileState(t, home, "home-session")
				require.NoError(t, os.WriteFile(filepath.Join(home, "sessions"), []byte("not a directory"), 0o600))
				return home
			},
			warning: func(root string) string {
				return "hermes: raw capture skipped " + root + ": " + filepath.Join(root, "sessions") + " is not a directory; remove or rename it"
			},
		},
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buf
}

// Backfill and watch report a skipped Hermes root only as incomplete
// discovery, without local paths. The discovery warning on stderr names the
// root and what to change, while JSON output stays free of local paths.
func TestRawSyncHermesSkippedRootWarnsOnStderr(t *testing.T) {
	for _, tc := range hermesDiagnosticCases() {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			root := tc.root(t, base)
			cfg := loadHermesRootConfig(t, root)
			backfill := rawSyncBackfillConfig{
				RunID: "skipped", DeviceID: "device-a", Server: "https://sync.example.test",
				Providers: []string{"hermes"}, Format: "json", BatchSize: defaultRawSyncBackfillBatch,
			}
			selected, err := selectRawSyncBackfillProviders(cfg, backfill.Providers)
			require.NoError(t, err)
			checkpoint, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "backfill.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, checkpoint.Close()) })
			require.NoError(t, checkpoint.SetDevice(t.Context(), backfill.DeviceID))
			spec, err := rawSyncBackfillSpec(t.Context(), checkpoint, backfill, selected)
			require.NoError(t, err)
			want := tc.warning(root)

			logs := captureLog(t)
			var output bytes.Buffer
			err = runRawSyncBackfillAttempt(t.Context(), &output, backfill, checkpoint, spec,
				[]parser.Provider{selected[0].Provider}, &acceptingRawSyncBackfillTransport{})
			require.EqualError(t, err, "raw-sync backfill incomplete")
			var progress rawcheckpoint.BackfillProgress
			require.NoError(t, json.Unmarshal(output.Bytes(), &progress))
			assert.False(t, progress.Complete)
			assert.Equal(t, int64(1), progress.Failures["discovery_incomplete"])
			assert.Equal(t, tc.captured, progress.Captured)
			assert.NotContains(t, output.String(), base, "JSON output names no local path")
			assert.Contains(t, logs.String(), want)

			logs.Reset()
			store, err := rawcheckpoint.Open(t.Context(), filepath.Join(t.TempDir(), "watch.db"))
			require.NoError(t, err)
			defer store.Close()
			require.NoError(t, store.SetDevice(t.Context(), "device-a"))
			providers, _, err := rawSyncProvidersAndRoots(t.Context(), cfg)
			require.NoError(t, err)
			capturer := rawcapture.New(store)
			worker := rawwatch.NewWorker(providers, capturer, rawwatch.NewAuditor(store, capturer, 64), nil)
			// Each periodic audit does bounded work and resumes the scan, so
			// a large home is reached after several passes.
			for pass := 0; pass < 200 && !bytes.Contains(logs.Bytes(), []byte(want)); pass++ {
				require.NoError(t, worker.AuditAll(t.Context()), "watch keeps running with the root skipped")
			}
			assert.Contains(t, logs.String(), want)
			assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte(want)), "one warning per completed discovery pass")
		})
	}
}
