package rawderive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
	"go.kenn.io/agentsview/internal/rawsync"
)

func hermesCronStateDBBytes(t *testing.T) []byte {
	t.Helper()
	home := t.TempDir()
	db := hermesfixture.OpenState(t, home)
	_, err := db.ExecContext(t.Context(), `
INSERT INTO sessions(id, source, message_count, title) VALUES('cron_job-a_20261007_120000', 'cron', 1, 'Scheduled');
INSERT INTO messages(session_id, role, content) VALUES('cron_job-a_20261007_120000', 'user', 'scheduled question');
PRAGMA journal_mode=DELETE;`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	data, err := os.ReadFile(filepath.Join(home, "state.db"))
	require.NoError(t, err)
	return data
}

func TestProviderParserHermesCronKeepsClientPlatformGrouping(t *testing.T) {
	transcript := []byte("{\"role\":\"session_meta\",\"platform\":\"cron\"}\n{\"role\":\"user\",\"content\":\"scheduled question\"}\n")
	stateDB := hermesCronStateDBBytes(t)
	for _, tc := range []struct{ name, key, group string }{
		{"unix", "/fixture/hermes/state.db", "job-a:02383368"},
		{"unix root", "/state.db", "job-a:8a5edab2"},
		{"unix literal backslash", `/fixture/a\b/hermes/state.db`, "job-a:80071ef7"},
		{"unix leading backslash", `/\fixture/hermes/state.db`, "job-a:02383368"},
		{"windows drive", `C:\Users\fixture\hermes\state.db`, "job-a:476c55f1"},
		{"windows drive root", `C:\state.db`, "job-a:28f709d7"},
		{"windows share", `\\server\share\hermes\state.db`, "job-a:f29e3e98"},
		{"windows share root", `\\server\share\state.db`, "job-a:af69ebc6"},
	} {
		for _, mode := range []struct {
			name     string
			path     string
			contents []byte
		}{
			{"transcript only", "sessions/cron_job-a_20261007_120000.jsonl", transcript},
			{"database", "state.db", stateDB},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				object := objectRefForBytes(t, mode.contents)
				manifest := parserTestManifest(t, parser.AgentHermes, tc.key, []rawsync.Entry{{
					Path: mode.path, Type: "file", Length: int64(len(mode.contents)), Objects: []rawsync.ObjectRef{object},
				}})
				materialized, err := (Materializer{Store: &materializerStore{objects: map[rawsync.ObjectRef][]byte{object: mode.contents}}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
				dispatcher, err := NewProviderParser(providers.Factories(), "capture-device")
				require.NoError(t, err)
				parsed, err := dispatcher.Parse(t.Context(), manifest, materialized)
				require.NoError(t, err)
				require.Len(t, parsed.Outcome.Results, 1)
				assert.Equal(t, tc.group, parsed.Outcome.Results[0].Result.Session.GroupKey)
			})
		}
	}

	// Two distinct captures of a transcript-only root home must keep one
	// stable cron group key rather than embedding the manifest ID.
	t.Run("unix root transcript stability across captures", func(t *testing.T) {
		first := []byte("{\"role\":\"session_meta\",\"platform\":\"cron\"}\n{\"role\":\"user\",\"content\":\"first run\"}\n")
		second := []byte("{\"role\":\"session_meta\",\"platform\":\"cron\"}\n{\"role\":\"user\",\"content\":\"second run\"}\n")
		var groups []string
		for _, body := range [][]byte{first, second} {
			object := objectRefForBytes(t, body)
			manifest := parserTestManifest(t, parser.AgentHermes, "/state.db", []rawsync.Entry{{
				Path: "sessions/cron_job-a_20261007_120000.jsonl", Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{object},
			}})
			materialized, err := (Materializer{Store: &materializerStore{objects: map[rawsync.ObjectRef][]byte{object: body}}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
			dispatcher, err := NewProviderParser(providers.Factories(), "capture-device")
			require.NoError(t, err)
			parsed, err := dispatcher.Parse(t.Context(), manifest, materialized)
			require.NoError(t, err)
			require.Len(t, parsed.Outcome.Results, 1)
			groups = append(groups, parsed.Outcome.Results[0].Result.Session.GroupKey)
		}
		assert.Equal(t, []string{"job-a:8a5edab2", "job-a:8a5edab2"}, groups)
	})
}
