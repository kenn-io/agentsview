package rawderive

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/rawsync"
)

func writePiDeriveFixture(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func derivePiManifest(t *testing.T, manifest rawsync.CanonicalManifest, objects map[rawsync.ObjectRef][]byte) ParsedManifest {
	t.Helper()
	materialized, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(providers.Factories(), "hosted-worker")
	require.NoError(t, err)
	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)
	require.NoError(t, err)
	return hosted
}

func hostedCaseManifest(
	t *testing.T, agent parser.AgentType, sourceKey string, bodies map[string]string,
) (rawsync.CanonicalManifest, map[rawsync.ObjectRef][]byte) {
	t.Helper()
	var entries []rawsync.Entry
	objects := map[rawsync.ObjectRef][]byte{}
	for name, body := range bodies {
		ref := objectRefForBytes(t, []byte(body))
		objects[ref] = []byte(body)
		entries = append(entries, rawsync.Entry{Path: name, Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{ref}})
	}
	return parserTestManifest(t, agent, sourceKey, entries), objects
}

func TestProviderParserHostedPiFamilyParents(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			dir := root
			if agent != parser.AgentPrimeAgent {
				dir = filepath.Join(root, "project")
			}
			child := filepath.Join(dir, "child.jsonl")
			parent := filepath.Join(dir, "parent-file.jsonl")
			if agent != parser.AgentPrimeAgent {
				parent = filepath.Join(root, "elsewhere", "parent-file.jsonl")
			}
			// Reciprocal parents have identical manifest membership; the matcher must emit only the child.
			writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header","parentSession":`+strconv.Quote(child)+"}\n")
			body := `{"type":"session","id":"child-header","cwd":"/work/project","parentSession":` + strconv.Quote(parent) + "}\n" +
				`{"type":"message","id":"u1","message":{"role":"user","content":"capture this"}}` + "\n" +
				`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"running"},{"type":"toolCall","id":"call1","name":"bash","arguments":{"command":"echo hello"}}]}}` + "\n" +
				`{"type":"message","id":"r1","parentId":"a1","message":{"role":"toolResult","toolCallId":"call1","content":[{"type":"text","text":"hello"}]}}` + "\n"
			writePiDeriveFixture(t, child, body)

			provider, ok := providers.New(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "collector"})
			require.True(t, ok)
			sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)

			manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result
			assert.Equal(t, local.Results[0].Result.Messages, got.Messages)
			assert.Equal(t, provider.Definition().IDPrefix+"child-header", got.Session.ID)
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", got.Session.ParentSessionID)
			expected := local.Results[0].Result.Session
			expected.Machine = got.Session.Machine
			expected.File = got.Session.File
			assert.Equal(t, expected, got.Session)
			assert.Equal(t, child, got.Session.File.Path)
		})
	}
}

func TestProviderParserHostedPiMetadataStaysLexical(t *testing.T) {
	worker := t.TempDir()
	cwd := filepath.Join(worker, "visible-folder")
	require.NoError(t, os.MkdirAll(filepath.Join(worker, ".git"), 0o700))
	writePiDeriveFixture(t, filepath.Join(worker, ".git", "config"), "[remote \"origin\"]\n url = https://example.invalid/worker-secret.git\n")
	writePiDeriveFixture(t, filepath.Join(cwd, "SKILL.md"), "---\nname: worker-only-skill\n---\n")
	stale := filepath.Join(worker, "stale-parent.jsonl")

	root := t.TempDir()
	child := filepath.Join(root, "child.jsonl")
	body := `{"type":"session","id":"child","cwd":` + strconv.Quote(cwd) + `,"parentSession":` + strconv.Quote(stale) + "}\n" +
		`{"type":"message","id":"a1","message":{"role":"assistant","content":[{"type":"toolCall","id":"read1","name":"read","arguments":{"path":"SKILL.md"}}]}}` + "\n"
	writePiDeriveFixture(t, child, body)

	provider, ok := providers.New(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	// Worker happens to hold a file at the uncaptured client path; replay must ignore it.
	writePiDeriveFixture(t, stale, `{"type":"session","id":"worker-only-parent"}`+"\n")

	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result
	assert.Equal(t, "visible_folder", got.Session.Project)
	assert.Equal(t, "pi:stale-parent", got.Session.ParentSessionID)
	assert.Empty(t, got.Messages[0].ToolCalls[0].SkillName)
}

func TestProviderParserHostedPiSameSuffixCompanion(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			primary := "project/session.jsonl"
			if agent == parser.AgentPrimeAgent {
				primary = "session.jsonl"
			}
			child := filepath.Join(root, filepath.FromSlash(primary))
			parent := filepath.Join(root, "other", filepath.FromSlash(primary))
			writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header","parentSession":"./"}`+"\n")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")

			provider, ok := providers.New(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, provider.Definition().IDPrefix+"child", hosted.Outcome.Results[0].Result.Session.ID)
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

func TestProviderParserHostedStoredParentReference(t *testing.T) {
	const structural = `{"type":"session","id":"actual-parent"}`
	for _, tc := range []struct {
		name      string
		agent     parser.AgentType
		reference string
		extra     map[string]string
		want      string
		rel       parser.RelationshipType
	}{
		{
			name:  "Pi V1 explicit parent outranks structural",
			agent: parser.AgentPi, reference: "other/parent.jsonl",
			extra: map[string]string{"other/parent.jsonl": `{"type":"session"}`},
			want:  "parent", rel: parser.RelSubagent,
		},
		{
			name:  "OMP hash-suffixed reference stays literal and does not strip to container",
			agent: parser.AgentOMP, reference: "project/parent.jsonl#old.jsonl",
			rel: parser.RelSubagent,
		},
		{
			name:  "OMP captured file containing hash resolves literally",
			agent: parser.AgentOMP, reference: "project/parent.jsonl#old.jsonl",
			extra: map[string]string{"project/parent.jsonl#old.jsonl": `{"type":"session","id":"hash-named-parent"}`},
			want:  "hash-named-parent", rel: parser.RelSubagent,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			childEntry := "project/parent/task/run-0/session.jsonl"
			if tc.agent == parser.AgentOMP {
				childEntry = "project/parent/worker.jsonl"
			}
			bodies := map[string]string{
				childEntry:             `{"type":"session","id":"child","parentSession":` + strconv.Quote("/captures/"+tc.reference) + "}\n",
				"project/parent.jsonl": structural + "\n",
			}
			for name, body := range tc.extra {
				bodies[name] = body + "\n"
			}
			manifest, objects := hostedCaseManifest(t, tc.agent, "/captures/"+childEntry, bodies)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			provider, _ := providers.New(tc.agent, parser.ProviderConfig{})
			want := ""
			if tc.want != "" {
				want = provider.Definition().IDPrefix + tc.want
			}
			assert.Equal(t, want, got.ParentSessionID)
			assert.Equal(t, tc.rel, got.RelationshipType)
		})
	}
}

func TestProviderParserHostedPiWindowsAndPOSIXParentLookup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sourceKey func(primary string) string
		parentRef func(parent string) string
	}{
		{
			name:      "windows drive backslash case folding",
			sourceKey: func(primary string) string { return `C:\captures\` + strings.ReplaceAll(primary, "/", `\`) },
			parentRef: func(parent string) string { return `c:\CAPTURES\` + strings.ReplaceAll(parent, "/", `\`) },
		},
		{
			name:      "windows unc backslash source with forward-slash parent",
			sourceKey: func(primary string) string { return `\\server\share\` + strings.ReplaceAll(primary, "/", `\`) },
			parentRef: func(parent string) string { return "//server/share/" + parent },
		},
		{
			name:      "windows unc backslash source with case-differing forward-slash parent",
			sourceKey: func(primary string) string { return `\\server\share\` + strings.ReplaceAll(primary, "/", `\`) },
			parentRef: func(parent string) string { return "//SERVER/Share/" + parent },
		},
		{
			name:      "posix leading double-slash exact case resolves",
			sourceKey: func(primary string) string { return "//posix/share/" + primary },
			parentRef: func(parent string) string { return "//posix/share/" + parent },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
				t.Run(string(agent), func(t *testing.T) {
					primary, parent := "project/child.jsonl", "other/parent-file.jsonl"
					if agent == parser.AgentPrimeAgent {
						primary, parent = "child.jsonl", "parent-file.jsonl"
					}
					manifest, objects := hostedCaseManifest(t, agent, tc.sourceKey(primary), map[string]string{
						primary: `{"type":"session","id":"child","parentSession":` + strconv.Quote(tc.parentRef(parent)) + "}\n",
						parent:  `{"type":"session","id":"stored-parent-header"}` + "\n",
					})
					hosted := derivePiManifest(t, manifest, objects)
					require.Len(t, hosted.Outcome.Results, 1)
					provider, _ := providers.New(agent, parser.ProviderConfig{})
					assert.Equal(t, provider.Definition().IDPrefix+"stored-parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
				})
			}
		})
	}

	t.Run("windows subagent resolves case-differing structural parent", func(t *testing.T) {
		for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
			t.Run(string(agent), func(t *testing.T) {
				primary := "project/parent/task/run-0/session.jsonl"
				parent := "project/Parent.jsonl"
				manifest, objects := hostedCaseManifest(t, agent, `C:\captures\`+strings.ReplaceAll(primary, "/", `\`), map[string]string{
					primary: `{"type":"session","id":"child","parentSession":` + strconv.Quote(`C:\captures\project\Parent.jsonl`) + "}\n",
					parent:  `{"type":"session","id":"stored-parent-header"}` + "\n",
				})
				materialized, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })

				paths := newStablePathMap(manifest, materialized)
				lowerStructural := filepath.Join(materialized.Root(), "project", "parent.jsonl")
				wantParent, err := materialized.EntryPath(parent)
				require.NoError(t, err)
				resolved, ok := paths.resolve(lowerStructural)
				require.True(t, ok, "windows source must fold case for materialized structural parent paths")
				assert.Equal(t, wantParent, resolved)

				dispatch, err := NewProviderParser(providers.Factories(), "hosted-worker")
				require.NoError(t, err)
				hosted, err := dispatch.Parse(t.Context(), manifest, materialized)
				require.NoError(t, err)
				require.Len(t, hosted.Outcome.Results, 1)
				provider, _ := providers.New(agent, parser.ProviderConfig{})
				got := hosted.Outcome.Results[0].Result.Session
				assert.Equal(t, provider.Definition().IDPrefix+"stored-parent-header", got.ParentSessionID)
				assert.Equal(t, parser.RelSubagent, got.RelationshipType)
			})
		}
	})

	t.Run("posix leading double-slash stays case-sensitive", func(t *testing.T) {
		for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode} {
			t.Run(string(agent), func(t *testing.T) {
				primary, parent := "project/child.jsonl", "other/parent-file.jsonl"
				manifest, objects := hostedCaseManifest(t, agent, "//posix/share/"+primary, map[string]string{
					primary: `{"type":"session","id":"child","parentSession":` + strconv.Quote("//POSIX/Share/"+parent) + "}\n",
					parent:  `{"type":"session","id":"stored-parent-header"}` + "\n",
				})
				materialized, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: 1 << 20}).Materialize(t.Context(), manifest)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
				dispatch, err := NewProviderParser(providers.Factories(), "hosted-worker")
				require.NoError(t, err)
				_, err = dispatch.Parse(t.Context(), manifest, materialized)
				require.ErrorIs(t, err, rawsync.ErrInvalid)

				paths := newStablePathMap(manifest, materialized)
				_, ok := paths.resolve(filepath.Join(materialized.Root(), "other", "Parent-File.jsonl"))
				assert.False(t, ok, "posix sources must keep materialized lookups case-sensitive")
			})
		}
	})
}

func TestProviderParserHostedPiMalformedOrEmptySkipsNoSession(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP} {
		for _, tc := range []struct {
			name string
			body string
		}{
			{"empty", ""},
			{"invalid json", "not valid json\n"},
			{"missing session header", `{"type":"message","id":"u1","message":{"role":"user","content":"orphan"}}` + "\n"},
		} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				manifest, objects := hostedCaseManifest(t, agent, "/captures/project/malformed.jsonl", map[string]string{
					"project/malformed.jsonl": tc.body,
				})
				hosted := derivePiManifest(t, manifest, objects)
				assert.Empty(t, hosted.Outcome.Results)
				assert.True(t, hosted.Outcome.ResultSetComplete)
				assert.Equal(t, parser.SkipNoSession, hosted.Outcome.SkipReason)
			})
		}
	}
}
