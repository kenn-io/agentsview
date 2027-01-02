package remotesync

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestRemoteCodexAliasTitleSurvivesArchiveImport(t *testing.T) {
	base := t.TempDir()
	primary := filepath.Join(base, "primary", "sessions")
	alias := filepath.Join(base, "alternate", "sessions")
	require.NoError(t, os.MkdirAll(primary, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(alias), 0o755))
	require.NoError(t, os.Symlink(primary, alias))
	const id = "019f0000-0000-7000-8000-000000000009"
	transcript := filepath.Join(primary, "rollout-2026-09-03T10-00-00-"+id+".jsonl")
	require.NoError(t, os.WriteFile(transcript, []byte(
		`{"timestamp":"2026-09-03T10:00:00Z","type":"session_meta","payload":{"id":"`+id+`","cwd":"/work"}}`+"\n"+
			`{"timestamp":"2026-09-03T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Original prompt"}]}}`+"\n",
	), 0o600))
	index := filepath.Join(filepath.Dir(alias), parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(index, []byte(
		`{"id":"`+id+`","thread_name":"Renamed in alternate home"}`+"\n",
	), 0o600))
	// The physical parent's index belongs only to a separately configured
	// archive root. It must not override the sessions root's explicit home.
	archiveRoot := filepath.Join(filepath.Dir(primary), "archived_sessions")
	require.NoError(t, os.MkdirAll(archiveRoot, 0o755))
	otherIndex := filepath.Join(filepath.Dir(primary), parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(otherIndex, []byte(
		`{"id":"`+id+`","thread_name":"Unassociated title"}`+"\n",
	), 0o600))
	require.NoError(t, os.Chtimes(otherIndex, time.Now().Add(time.Hour), time.Now().Add(time.Hour)))

	targets, err := ResolveTargets(t.Context(), config.Config{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {primary, archiveRoot}},
		ProviderMetadata: map[parser.AgentType]map[string][]string{
			parser.AgentCodex: {primary: {filepath.Dir(alias)}, archiveRoot: {filepath.Dir(primary)}},
		},
	})
	require.NoError(t, err)
	// Exercise the same request and target split used by remote HTTP sync.
	requestJSON, err := json.Marshal(ArchiveRequest{TargetSet: targets})
	require.NoError(t, err)
	var request ArchiveRequest
	require.NoError(t, json.Unmarshal(requestJSON, &request))
	targets = request.TargetSet
	manifest, err := BuildManifest(t.Context(), targets)
	require.NoError(t, err)
	var paths []string
	for _, entry := range manifest.Files {
		paths = append(paths, entry.Path)
	}
	assert.ElementsMatch(t, []string{transcript, index, otherIndex}, paths)

	dirScoped, _ := targets.SplitFileScoped()
	selected, ok := SelectAllowedTargets(targets, dirScoped)
	require.True(t, ok)
	var archive bytes.Buffer
	require.NoError(t, WriteArchive(t.Context(), &archive, selected))
	extracted := t.TempDir()
	_, err = ExtractTarStream(t.Context(), &archive, extracted)
	require.NoError(t, err)
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	localProvider, ok := providers.New(parser.AgentCodex, parser.ProviderConfig{
		Roots: []string{primary}, MetadataDirs: map[string][]string{primary: {filepath.Dir(alias)}},
	})
	require.True(t, ok)
	localMetadata := localProvider.(interface{ Metadata() codex.CodexMetadata }).Metadata()
	stats, err := (Importer{Host: "remote", DB: database}).ImportExtracted(t.Context(), selected, extracted)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	session, err := database.GetSessionFull(t.Context(), "remote~codex:"+id)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.SessionName)
	assert.Equal(t, "Renamed in alternate home", *session.SessionName)
	name, present, err := localMetadata.ReadThreadName(transcript, id)
	require.NoError(t, err)
	assert.True(t, present)
	assert.Equal(t, "Renamed in alternate home", name, "import cannot replace another provider's configuration")
	// Even an empty association must not revive the physical parent's index.
	require.NoError(t, os.Remove(index))
	emptyTargets, err := ResolveTargets(t.Context(), config.Config{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {primary, archiveRoot}},
		ProviderMetadata: map[parser.AgentType]map[string][]string{
			parser.AgentCodex: {primary: {filepath.Dir(alias)}, archiveRoot: {filepath.Dir(primary)}},
		},
	})
	require.NoError(t, err)
	_, err = (Importer{Host: "empty", DB: database}).ImportExtracted(t.Context(), emptyTargets, extracted)
	require.NoError(t, err)
	session, err = database.GetSessionFull(t.Context(), "empty~codex:"+id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SessionName)
}

func TestHTTPMirrorCodexIndexRemoval(t *testing.T) {
	for _, removal := range []string{"delete", "truncate", "remove-home"} {
		for _, unrelated := range []int{1, 40} {
			t.Run(fmt.Sprintf("%s/unrelated-%d", removal, unrelated), func(t *testing.T) {
				remote := newMirrorTestRemote(t)
				base := t.TempDir()
				primary := filepath.Join(base, "primary")
				alternate := filepath.Join(base, "alternate")
				root := filepath.Join(primary, "sessions")
				require.NoError(t, os.MkdirAll(root, 0o755))
				require.NoError(t, os.MkdirAll(alternate, 0o755))
				const id = "019f0000-0000-7000-8000-000000000009"
				for i := 0; i <= unrelated; i++ {
					uuid := id
					if i > 0 {
						uuid = fmt.Sprintf("019f0000-0000-7000-8001-%012d", i)
					}
					transcript := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+uuid+".jsonl")
					require.NoError(t, os.WriteFile(transcript, []byte(
						`{"timestamp":"2026-09-03T10:00:00Z","type":"session_meta","payload":{"id":"`+uuid+`","cwd":"/work"}}`+"\n"+
							`{"timestamp":"2026-09-03T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Original prompt"}]}}`+"\n",
					), 0o600))
				}
				primaryIndex := filepath.Join(primary, parser.CodexSessionIndexFilename)
				alternateIndex := filepath.Join(alternate, parser.CodexSessionIndexFilename)
				require.NoError(t, os.WriteFile(primaryIndex, []byte(`{"id":"`+id+`","thread_name":"Primary title"}`+"\n"), 0o600))
				require.NoError(t, os.WriteFile(alternateIndex, []byte(`{"id":"`+id+`","thread_name":"Alternate title"}`+"\n"), 0o600))
				stamp := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
				require.NoError(t, os.Chtimes(primaryIndex, stamp, stamp))
				require.NoError(t, os.Chtimes(alternateIndex, stamp.Add(time.Hour), stamp.Add(time.Hour)))
				cfg := config.Config{
					AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {root}},
					ProviderMetadata: map[parser.AgentType]map[string][]string{parser.AgentCodex: {root: {primary, alternate}}},
				}
				var err error
				remote.targets, err = ResolveTargets(t.Context(), cfg)
				require.NoError(t, err)
				database, hs := newMirrorSync(t, remote, t.TempDir())
				_, err = hs.Run(t.Context())
				require.NoError(t, err)
				session, err := database.GetSessionFull(t.Context(), "devbox~codex:"+id)
				require.NoError(t, err)
				require.NotNil(t, session.SessionName)
				require.Equal(t, "Alternate title", *session.SessionName)

				require.NoError(t, os.WriteFile(alternateIndex, []byte(`{"id":"`+id+`","thread_name":"Renamed alternate title"}`+"\n"), 0o600))
				stats, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 1, stats.SessionsSynced)
				session, err = database.GetSessionFull(t.Context(), "devbox~codex:"+id)
				require.NoError(t, err)
				require.NotNil(t, session.SessionName)
				require.Equal(t, "Renamed alternate title", *session.SessionName)

				switch removal {
				case "delete":
					require.NoError(t, os.Remove(alternateIndex))
				case "truncate":
					require.NoError(t, os.WriteFile(alternateIndex, nil, 0o600))
				case "remove-home":
					cfg.ProviderMetadata[parser.AgentCodex][root] = []string{primary}
				}
				remote.targets, err = ResolveTargets(t.Context(), cfg)
				require.NoError(t, err)
				// Leave the mirrored change pending, then replay it after the old
				// index contents are gone from disk.
				prepared, err := hs.Prepare(t.Context())
				require.NoError(t, err)
				require.NoError(t, prepared.Close())
				stats, err = hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 1, stats.ExactSources, "index changes must not schedule unrelated sessions")
				assert.Zero(t, stats.FallbackProviders)
				assert.Equal(t, 1, stats.SessionsSynced)
				session, err = database.GetSessionFull(t.Context(), "devbox~codex:"+id)
				require.NoError(t, err)
				require.NotNil(t, session.SessionName)
				assert.Equal(t, "Primary title", *session.SessionName)
				stats, err = hs.Run(t.Context())
				require.NoError(t, err)
				assert.Zero(t, stats.SessionsSynced, "the completed change must not repeat")

				require.NoError(t, os.Remove(primaryIndex))
				cfg.ProviderMetadata[parser.AgentCodex][root] = []string{primary}
				remote.targets, err = ResolveTargets(t.Context(), cfg)
				require.NoError(t, err)
				_, err = hs.Run(t.Context())
				require.NoError(t, err)
				session, err = database.GetSessionFull(t.Context(), "devbox~codex:"+id)
				require.NoError(t, err)
				require.NotNil(t, session.SessionName)
				assert.Equal(t, "Primary title", *session.SessionName, "absence of every title is not a rename to empty")
			})
		}
	}
}

func TestHTTPMirrorCodexIndexRemovalRenamesRevertPages(t *testing.T) {
	const (
		thread = "019f0000-0000-7000-8000-000000000009"
		page   = "019f0000-0000-7000-8000-00000000000a"
	)
	remote := newMirrorTestRemote(t)
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	alternate := filepath.Join(base, "alternate")
	root := filepath.Join(primary, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.MkdirAll(alternate, 0o755))
	transcript := func(extra string) []byte {
		return []byte(`{"timestamp":"2026-09-03T10:00:00Z","type":"session_meta","payload":{"id":"` + thread + `","cwd":"/work"` + extra + `}}` + "\n" +
			`{"timestamp":"2026-09-03T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Prompt"}]}}` + "\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "rollout-2026-09-03T10-00-00-"+thread+".jsonl"), transcript(""), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "rollout-2026-09-03T11-00-00-"+thread+"_"+page+".jsonl"),
		transcript(`,"history_mode":"paginated","history_base":{"thread_id":"`+thread+`"}`), 0o600))
	primaryIndex := filepath.Join(primary, parser.CodexSessionIndexFilename)
	alternateIndex := filepath.Join(alternate, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(primaryIndex, []byte(`{"id":"`+thread+`","thread_name":"Primary title"}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(alternateIndex, []byte(`{"id":"`+thread+`","thread_name":"Alternate title"}`+"\n"), 0o600))
	stamp := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(primaryIndex, stamp, stamp))
	require.NoError(t, os.Chtimes(alternateIndex, stamp.Add(time.Hour), stamp.Add(time.Hour)))
	var err error
	remote.targets, err = ResolveTargets(t.Context(), config.Config{
		AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {root}},
		ProviderMetadata: map[parser.AgentType]map[string][]string{parser.AgentCodex: {root: {primary, alternate}}},
	})
	require.NoError(t, err)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	ids := []string{"devbox~codex:" + thread, "devbox~codex:" + thread + "_" + page}
	assertNames := func(want string) {
		t.Helper()
		for _, id := range ids {
			session, err := database.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, session, "session %s", id)
			require.NotNil(t, session.SessionName, "name of %s", id)
			assert.Equal(t, want, *session.SessionName, "name of %s", id)
		}
	}
	assertNames("Alternate title")

	require.NoError(t, os.Remove(alternateIndex))
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, stats.SessionsSynced, "removing an index entry reparses the thread and its revert page")
	assertNames("Primary title")
}

func TestHTTPMirrorCodexIndexChangeKeepsPendingFullReparse(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted=%t", deleted), func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			base := t.TempDir()
			root := filepath.Join(base, "sessions")
			require.NoError(t, os.MkdirAll(root, 0o755))
			const id = "019f0000-0000-7000-8000-000000000009"
			transcript := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+id+".jsonl")
			const otherID = "019f0000-0000-7000-8000-00000000000a"
			other := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+otherID+".jsonl")
			meta := testjsonl.CodexSessionMetaJSON(id, "/work", "", "2026-09-03T10:00:00Z")
			// A same-length rewrite with an appended answer looks like an append without a full reparse.
			tail := testjsonl.CodexMsgJSON("assistant", "Earlier response", "2026-09-03T10:00:02Z")
			prompt := func(text string) string { return testjsonl.CodexMsgJSON("user", text, "2026-09-03T10:00:01Z") }
			answer := testjsonl.CodexMsgJSON("assistant", "New response", "2026-09-03T10:00:03Z")
			index := filepath.Join(base, parser.CodexSessionIndexFilename)
			writeIndex := func(title, otherTitle string) {
				t.Helper()
				require.NoError(t, os.WriteFile(index, []byte(`{"id":"`+id+`","thread_name":"`+title+`"}`+"\n"+`{"id":"`+otherID+`","thread_name":"`+otherTitle+`"}`+"\n"), 0o600))
			}
			require.NoError(t, os.WriteFile(transcript, []byte(testjsonl.JoinJSONL(meta, prompt("Original prompt"), tail)), 0o600))
			require.NoError(t, os.WriteFile(other, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(otherID, "/work", "", "2026-09-03T10:00:00Z"), prompt("Other prompt"))), 0o600))
			writeIndex("Original title", "Original title")
			var err error
			remote.targets, err = ResolveTargets(t.Context(), config.Config{
				AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {root}},
				ProviderMetadata: map[parser.AgentType]map[string][]string{parser.AgentCodex: {root: {base}}},
			})
			require.NoError(t, err)
			database, hs := newMirrorSync(t, remote, t.TempDir())
			_, err = hs.Run(t.Context())
			require.NoError(t, err)

			require.NoError(t, os.WriteFile(transcript, []byte(testjsonl.JoinJSONL(meta, prompt("Modified prompt"), tail, answer)), 0o600))
			prepared, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			if deleted {
				require.NoError(t, os.Remove(transcript))
				writeIndex("Changed title", "Original title")
			} else {
				writeIndex("Original title", "Changed title")
			}
			requests := len(remote.archiveRequests)
			stats, err := hs.Run(t.Context())
			require.NoError(t, err)
			if deleted {
				assert.Zero(t, stats.SessionsSynced)
				return
			}
			require.Len(t, remote.archiveRequests, requests+1)
			assert.Equal(t, []string{index}, remote.archiveRequests[requests].DeltaFiles)
			messages, err := database.GetAllMessages(t.Context(), "devbox~codex:"+id)
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, "Modified prompt", messages[0].Content)
			assert.Equal(t, "Earlier response", messages[1].Content)
			assert.Equal(t, "New response", messages[2].Content)
			stats, err = hs.Run(t.Context())
			require.NoError(t, err)
			assert.Zero(t, stats.SessionsSynced)
		})
	}
}

// Codex moves a transcript when it archives the session, which can happen after
// the remote listed the file and before it sends it.
func TestHTTPMirrorTranscriptThatMovedMeanwhileRereadsNoOthers(t *testing.T) {
	remote := newMirrorTestRemote(t)
	root := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	write := func(n int) string {
		t.Helper()
		id := fmt.Sprintf("019f0000-0000-7000-8000-00000000000%d", n)
		path := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+id+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(id, "/work", "", "2026-09-03T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "Prompt", "2026-09-03T10:00:01Z"))), 0o600))
		return path
	}
	for n := range 3 {
		write(n)
	}
	remote.targets = TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}}
	_, hs := newMirrorSync(t, remote, t.TempDir())
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, stats.SessionsSynced)

	moved := write(3)
	write(4)
	remote.onArchive = func(ArchiveRequest) { _ = os.Remove(moved) }
	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced, "only the transcript that arrived is new")
	assert.Zero(t, stats.FallbackProviders)
	assert.Zero(t, stats.FallbackSources)
}
