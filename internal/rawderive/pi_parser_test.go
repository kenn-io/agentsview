package rawderive

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawsync"
)

func writePiDeriveFixture(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func derivePiManifest(t *testing.T, manifest rawsync.CanonicalManifest, objects map[rawsync.ObjectRef][]byte) ParsedManifest {
	t.Helper()
	return derivePiManifestWithMaxTotalBytes(t, manifest, objects, 1<<20)
}

func derivePiManifestWithMaxTotalBytes(
	t *testing.T,
	manifest rawsync.CanonicalManifest,
	objects map[rawsync.ObjectRef][]byte,
	maxTotalBytes int64,
) ParsedManifest {
	t.Helper()
	materialized, err := (Materializer{Store: &materializerStore{objects: objects}, BaseDir: t.TempDir(), MaxTotalBytes: maxTotalBytes}).Materialize(t.Context(), manifest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, materialized.Cleanup()) })
	dispatch, err := NewProviderParser(parser.ProviderFactories(), "hosted-worker")
	require.NoError(t, err)
	hosted, err := dispatch.Parse(t.Context(), manifest, materialized)
	require.NoError(t, err)
	return hosted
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
				parent = filepath.Join(root, "elsewhere/parent-file.jsonl")
			}
			// Reciprocal parents have identical manifest membership; the matcher must emit only the child.
			writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header","parentSession":`+strconv.Quote(child)+"}\n")
			body := `{"type":"session","id":"child-header","cwd":"/work/project","parentSession":` + strconv.Quote(parent) + "}\n" +
				`{"type":"message","id":"u1","message":{"role":"user","content":"capture this"}}` + "\n" +
				`{"type":"message","id":"a1","parentId":"u1","message":{"role":"assistant","content":[{"type":"text","text":"running"},{"type":"toolCall","id":"call1","name":"bash","arguments":{"command":"echo hello"}}]}}` + "\n" +
				`{"type":"message","id":"r1","parentId":"a1","message":{"role":"toolResult","toolCallId":"call1","content":[{"type":"text","text":"hello"}]}}` + "\n"
			writePiDeriveFixture(t, child, body)
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "collector"})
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

func TestProviderParserHostedPiWindowsParent(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			primary := "project/child.jsonl"
			parent := "other/parent-file.jsonl"
			if agent == parser.AgentPrimeAgent {
				primary = "child.jsonl"
				parent = "parent-file.jsonl"
			}
			storedParent := strings.ToUpper(`C:\captures\` + strings.ReplaceAll(parent, "/", `\`))
			bodies := map[string][]byte{
				primary: []byte(`{"type":"session","id":"child","parentSession":` + strconv.Quote(storedParent) + "}\n"),
				parent:  []byte(`{"type":"session","id":"stored-parent-header"}` + "\n"),
			}
			var entries []rawsync.Entry
			objects := map[rawsync.ObjectRef][]byte{}
			for name, body := range bodies {
				ref := objectRefForBytes(t, body)
				objects[ref] = body
				entries = append(entries, rawsync.Entry{Path: name, Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{ref}})
			}
			sourceKey := `C:\captures\` + strings.ReplaceAll(primary, "/", `\`)
			manifest := parserTestManifest(t, agent, sourceKey, entries)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			provider, _ := parser.NewProvider(agent, parser.ProviderConfig{})
			assert.Equal(t, provider.Definition().IDPrefix+"stored-parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

func TestProviderParserHostedPiMetadataStaysLexical(t *testing.T) {
	worker := t.TempDir()
	cwd := filepath.Join(worker, "visible-folder")
	require.NoError(t, os.MkdirAll(filepath.Join(worker, ".git"), 0o700))
	writePiDeriveFixture(t, filepath.Join(worker, ".git/config"), "[remote \"origin\"]\n url = https://example.invalid/worker-secret.git\n")
	writePiDeriveFixture(t, filepath.Join(cwd, "SKILL.md"), "---\nname: worker-only-skill\n---\n")
	stale := filepath.Join(worker, "stale-parent.jsonl")
	root := t.TempDir()
	child := filepath.Join(root, "child.jsonl")
	body := `{"type":"session","id":"child","cwd":` + strconv.Quote(cwd) + `,"parentSession":` + strconv.Quote(stale) + "}\n" +
		`{"type":"message","id":"a1","message":{"role":"assistant","content":[{"type":"toolCall","id":"read1","name":"read","arguments":{"path":"SKILL.md"}}]}}` + "\n"
	writePiDeriveFixture(t, child, body)
	provider, _ := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	assert.Equal(t, "worker-only-skill", local.Results[0].Result.Messages[0].ToolCalls[0].SkillName)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	// The worker happens to have a file at an uncaptured client reference.
	writePiDeriveFixture(t, stale, `{"type":"session","id":"worker-only-parent"}`+"\n")
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result
	assert.Equal(t, "visible_folder", got.Session.Project)
	assert.Equal(t, "pi:stale-parent", got.Session.ParentSessionID)
	assert.Empty(t, got.Messages[0].ToolCalls[0].SkillName)
}

// A structural entry alone is no evidence that a case-different reference named
// it: a case-sensitive client may lack that file. Local parsing keeps the
// reference's filename identity, so replay must not borrow the structural
// parent's header ID, and an exact resolved parent keeps its precedence.
func TestProviderParserHostedPiFamilyStoredParentReference(t *testing.T) {
	const childKey = "/captures/project/parent/task/run-0/session.jsonl"
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		for _, tc := range []struct {
			name, reference, structural, want string
			extra                             map[string]string
		}{
			{"structural header ID is not borrowed", "/captures/project/Parent.jsonl", `{"type":"session","id":"parent-header"}`, "Parent", nil},
			{"headerless structural parent", "/captures/project/Parent.jsonl", `{"type":"session"}`, "Parent", nil},
			{"V1 explicit parent outranks structural", "/captures/other/parent.jsonl", `{"type":"session","id":"structural-id"}`, "parent", map[string]string{
				"other/parent.jsonl": `{"type":"session"}`,
			}},
		} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				bodies := map[string]string{
					"project/parent/task/run-0/session.jsonl": `{"type":"session","id":"child","parentSession":` + strconv.Quote(tc.reference) + "}\n",
					"project/parent.jsonl":                    tc.structural + "\n",
				}
				for name, body := range tc.extra {
					bodies[name] = body + "\n"
				}
				manifest, objects := hostedCaseManifest(t, agent, childKey, bodies)
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				got := hosted.Outcome.Results[0].Result.Session
				provider, _ := parser.NewProvider(agent, parser.ProviderConfig{})
				assert.Equal(t, provider.Definition().IDPrefix+tc.want, got.ParentSessionID)
				assert.Equal(t, parser.RelSubagent, got.RelationshipType)
			})
		}
	}
}

// A client's filesystem decides what capture ships for a reference that
// differs from the structural parent only by letter case, and replay cannot ask
// that filesystem again. Local parsing keeps what the client could verify.
// Replay reaches the identity the manifest can prove, which for OMP is no
// parent: its shipped structural entry is ambiguous between a verified alias and
// a missing file. Windows client keys fold case in stable-path resolution, so a
// verified case-only alias there keeps its resolvable local identity. Only the
// rows marked replay run hosted derivation: the manifest-level replay tests own
// the other rows' stored-reference inputs, so those rows check only what a real
// filesystem makes local parsing resolve.
func TestProviderParserHostedCaseReferenceClientRoundTrip(t *testing.T) {
	const withHeader = `{"type":"session","id":"parent-header"}`
	const headerless = `{"type":"session"}`
	for _, tc := range []struct {
		name          string
		agent         parser.AgentType
		parent        string
		hardLink      bool // the structural spelling is a second directory entry for the referenced file
		insensitive   bool // the client filesystem folds case
		local, hosted string
		replay        bool // also derive the captured manifest and compare the hosted identity
	}{
		{"OMP case-insensitive alias with header ID", parser.AgentOMP, withHeader, false, true, "omp:parent-header", "", true},
		{"OMP case-insensitive alias without header ID", parser.AgentOMP, headerless, false, true, "omp:Parent", "", false},
		{"OMP case-colliding hard links", parser.AgentOMP, headerless, true, false, "omp:Parent", "", true},
		{"OMP missing reference", parser.AgentOMP, withHeader, false, false, "", "", false},
		{"Pi missing reference", parser.AgentPi, withHeader, false, false, "pi:Parent", "", false},
		{"OMO missing reference", parser.AgentOMO, withHeader, false, false, "omo:Parent", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			structural := filepath.Join(root, "project", "parent.jsonl")
			reference := filepath.Join(root, "project", "Parent.jsonl")
			child := filepath.Join(root, "project", "parent", "worker.jsonl")
			if tc.agent != parser.AgentOMP {
				child = filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
			}
			writePiDeriveFixture(t, filepath.Join(root, "project", "other.jsonl"), `{"type":"session","id":"unrelated"}`+"\n")
			if tc.hardLink {
				writePiDeriveFixture(t, reference, tc.parent+"\n")
				if err := os.Link(reference, structural); err != nil {
					t.Skip("requires case-sensitive paths and hard-link support")
				}
			} else {
				writePiDeriveFixture(t, structural, tc.parent+"\n")
			}
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			structuralInfo, err := os.Stat(structural)
			require.NoError(t, err)
			referenceInfo, referenceErr := os.Stat(reference)
			aliased := referenceErr == nil && os.SameFile(structuralInfo, referenceInfo)
			if !tc.hardLink && aliased != tc.insensitive {
				t.Skipf("requires a filesystem with case-insensitive=%v", tc.insensitive)
			}
			provider, ok := parser.NewProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			localSession := local.Results[0].Result.Session
			assert.Equal(t, tc.local, localSession.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, localSession.RelationshipType)
			if !tc.replay {
				return
			}

			manifest, objects := manifestFromCapturePlan(t, tc.agent, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			wantHosted := tc.hosted
			if _, windowsKey := windowsStablePathKey(child); windowsKey && tc.insensitive {
				wantHosted = tc.local
			}
			assert.Equal(t, wantHosted, got.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, got.RelationshipType)
		})
	}
}

// hostedCaseManifest builds a manifest from relative entry names to bodies,
// keyed by the client path of its child entry.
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

// A case-sensitive client may hold only the explicitly spelled parent. Its
// entries match what a verified case-only alias would need under that spelling,
// so replay must keep resolving the exact reference without a structural parent.
func TestProviderParserHostedOMPExplicitOnlyCaseReferenceRoundTrip(t *testing.T) {
	root := t.TempDir()
	reference := filepath.Join(root, "project", "Parent.jsonl")
	child := filepath.Join(root, "project", "parent", "worker.jsonl")
	writePiDeriveFixture(t, reference, `{"type":"session"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
	if _, err := os.Stat(filepath.Join(root, "project", "parent.jsonl")); err == nil {
		t.Skip("requires a case-sensitive filesystem")
	}
	provider, ok := parser.NewProvider(parser.AgentOMP, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	localSession := local.Results[0].Result.Session
	assert.Equal(t, "omp:Parent", localSession.ParentSessionID)
	assert.Empty(t, localSession.RelationshipType)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentOMP, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result.Session
	assert.Equal(t, localSession.ParentSessionID, got.ParentSessionID)
	assert.Equal(t, localSession.RelationshipType, got.RelationshipType)
}

// A structural entry alone is no evidence for a case-different reference: a
// case-sensitive client may simply lack that file. Replay must not infer the
// parent from an ordinary open on a case-insensitive host either, and an exact
// readable sibling or distinct parent keeps its precedence. Windows client keys
// fold case, so their reference reaches the structural entry, and the
// reference's own spelling still names a headerless parent. Parent references
// are literal paths, so a '#' in one is part of the filename and never selects
// a source inside a shared container: a missing "parent.jsonl#old.jsonl" must
// not fall back to the captured "parent.jsonl", while a captured file really
// named with the '#' still resolves exactly.
func TestProviderParserHostedOMPStoredParentReference(t *testing.T) {
	const posixKey = "/captures/project/parent/worker.jsonl"
	const windowsKey = `C:\sessions\project\parent\worker.jsonl`
	const structural = `{"type":"session","id":"actual-parent"}`
	const headerless = `{"type":"session"}`
	for _, tc := range []struct {
		name, key, childID, reference, parent, want string
		extra                                       map[string]string
	}{
		{"missing reference", posixKey, "child", "/captures/project/Parent.jsonl", structural, "", nil},
		{"headerless structural parent", posixKey, "child", "/captures/project/Parent.jsonl", headerless, "", nil},
		{"Windows headerless parent", windowsKey, "child", `C:\sessions\project\Parent.jsonl`, headerless, "omp:Parent", nil},
		{"Windows fallback is the child's own ID", windowsKey, "Parent", `C:\sessions\project\Parent.jsonl`, headerless, "omp:parent", nil},
		{"readable sibling wins", posixKey, "child", "/captures/project/Parent.jsonl", structural, "omp:sibling-id", map[string]string{
			"project/parent/Parent.jsonl": `{"type":"session","id":"sibling-id"}`,
		}},
		{"distinct parent wins", posixKey, "child", "/captures/elsewhere/Parent.jsonl", structural, "omp:distinct-id", map[string]string{
			"elsewhere/Parent.jsonl": `{"type":"session","id":"distinct-id"}`,
		}},
		{"hash-suffixed reference is literal", posixKey, "child", "/captures/project/parent.jsonl#old.jsonl", structural, "", nil},
		{"captured file named with the hash", posixKey, "child", "/captures/project/parent.jsonl#old.jsonl", structural, "omp:hash-named-parent", map[string]string{
			"project/parent.jsonl#old.jsonl": `{"type":"session","id":"hash-named-parent"}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := map[string]string{
				"project/parent/worker.jsonl": `{"type":"session","id":"` + tc.childID + `","parentSession":` + strconv.Quote(tc.reference) + "}\n",
				"project/parent.jsonl":        tc.parent + "\n",
			}
			for name, body := range tc.extra {
				bodies[name] = body + "\n"
			}
			manifest, objects := hostedCaseManifest(t, parser.AgentOMP, tc.key, bodies)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, tc.want, got.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, got.RelationshipType)
		})
	}
}

// A Windows client's stored reference can differ from the structural spelling
// only by case while the structural parent is not a readable session. Replay
// resolves the reference onto the structural spelling, but the sibling probe
// must still use the basename the client stored, exactly as local parsing does.
// With no readable structural parent the child is not a subagent.
func TestProviderParserHostedOMPStoredSiblingKeepsOriginalBasename(t *testing.T) {
	const windowsKey = `C:\sessions\project\parent\worker.jsonl`
	for _, tc := range []struct{ name, structural string }{
		{"non-session structural header", "not a session header"},
		{"non-session first record", `{"type":"message"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest, objects := hostedCaseManifest(t, parser.AgentOMP, windowsKey, map[string]string{
				"project/parent/worker.jsonl": `{"type":"session","id":"child","parentSession":` +
					strconv.Quote(`C:\sessions\project\Parent.jsonl`) + "}\n",
				"project/parent.jsonl":        tc.structural + "\n",
				"project/parent/Parent.jsonl": `{"type":"session","id":"sibling-id"}` + "\n",
			})
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, "omp:sibling-id", got.ParentSessionID)
			assert.Empty(t, got.RelationshipType)
		})
	}
}

func TestProviderParserHostedPiCaseDistinctParentDoesNotImplySubagent(t *testing.T) {
	for _, missingParent := range []bool{false, true} {
		t.Run(map[bool]string{false: "case-distinct parent", true: "missing parent"}[missingParent], func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "project", "Parent.jsonl")
			structuralParent := filepath.Join(root, "project", "parent.jsonl")
			if !missingParent {
				writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
				if _, err := os.Stat(structuralParent); err == nil {
					t.Skip("requires a case-sensitive filesystem")
				} else {
					require.ErrorIs(t, err, os.ErrNotExist)
				}
			}
			child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
			parentReference := parent
			if missingParent {
				parentReference = structuralParent
			}
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parentReference)+"}\n")
			provider, ok := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)

			local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			localSession := local.Results[0].Result.Session

			manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			hostedSession := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, localSession.ParentSessionID, hostedSession.ParentSessionID)
			assert.Equal(t, localSession.RelationshipType, hostedSession.RelationshipType)
		})
	}
}

func TestProviderParserHostedPiKeepsHeaderForkOutsideSubagentRuns(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "encoded-cwd", "parent.jsonl")
	child := filepath.Join(root, "custom", "run-abc", "run-0", "session.jsonl")
	writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, ok := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result.Session
	assert.Equal(t, "pi:parent-header", got.ParentSessionID)
	assert.Equal(t, parser.RelFork, got.RelationshipType)
}

// A readable, in-root parent whose header follows an oversized record keeps the
// identity local parsing gives it. The local parser tests own what that identity
// is for each provider; replay only has to match it.
func TestProviderParserHostedPiCaptureOversizedParentMatchesLocalIdentity(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
	}{
		{parser.AgentPi},
		{parser.AgentOMP},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "project", "parent.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(parent), 0o700))
			file, err := os.Create(parent)
			require.NoError(t, err)
			require.NoError(t, file.Truncate((64<<20)+1))
			_, err = file.Seek(0, 2)
			require.NoError(t, err)
			parentHeader := `{"type":"session","id":"stored-parent-header"}` + "\n"
			_, err = file.WriteString("\n" + parentHeader)
			require.NoError(t, err)
			require.NoError(t, file.Close())
			child := filepath.Join(root, "project", "child.jsonl")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			provider, ok := parser.NewProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			localOutcome, err := provider.Parse(t.Context(), parser.ParseRequest{
				Source: sources[0], Fingerprint: parser.SourceFingerprint{Key: child}, Machine: "hosted-worker",
			})
			require.NoError(t, err)
			require.Len(t, localOutcome.Results, 1)
			local := localOutcome.Results[0].Result.Session

			manifest, objects := manifestFromCapturePlan(t, tc.agent, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifestWithMaxTotalBytes(t, manifest, objects, 128<<20)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, local.ParentSessionID, got.ParentSessionID, "hosted replay must match local parsing")
			assert.Equal(t, local.RelationshipType, got.RelationshipType)
		})
	}
}

func TestProviderParserHostedPiSuffixAmbiguousParentKeepsFilenameIdentity(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	child := filepath.Join(root, "project", "child.jsonl")
	suffix := strings.TrimLeft(strings.TrimPrefix(child, filepath.VolumeName(child)), string(filepath.Separator))
	parent := filepath.Join(root, suffix)
	writePiDeriveFixture(t, parent, `{"type":"session","id":"unavailable-parent"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child-header","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, _ := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	result := hosted.Outcome.Results[0].Result
	assert.Equal(t, "pi:child-header", result.Session.ID)
	assert.Equal(t, "pi:child", result.Session.ParentSessionID)
}

func TestProviderParserHostedPiFilesystemRootReplay(t *testing.T) {
	child := []byte("{\"type\":\"session\",\"id\":\"child\",\"parentSession\":\"/other/parent.jsonl\"}\n")
	parent := []byte("{\"type\":\"session\",\"id\":\"parent-header\"}\n")
	childObject := objectRefForBytes(t, child)
	parentObject := objectRefForBytes(t, parent)
	manifest := parserTestManifest(t, parser.AgentPi, "/project/child.jsonl", []rawsync.Entry{
		{Path: "project/child.jsonl", Type: "file", Length: int64(len(child)), Objects: []rawsync.ObjectRef{childObject}},
		{Path: "other/parent.jsonl", Type: "file", Length: int64(len(parent)), Objects: []rawsync.ObjectRef{parentObject}},
	})
	hosted := derivePiManifest(t, manifest, map[rawsync.ObjectRef][]byte{childObject: child, parentObject: parent})
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, "pi:parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
}

func TestProviderParserHostedPiSymlinkRootResolution(t *testing.T) {
	root := t.TempDir()
	configured := filepath.Join(t.TempDir(), "sessions")
	if err := os.Symlink(root, configured); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	third := filepath.Join(t.TempDir(), "alternate")
	if err := os.Symlink(root, third); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	for _, tc := range []struct {
		name      string
		reference string
		parent    bool
	}{
		{"standalone", "", false},
		{"configured parent", filepath.Join(configured, "parents", "parent.jsonl"), true},
		{"alternate parent", filepath.Join(root, "parents", "parent.jsonl"), true},
		{"third spelling", filepath.Join(third, "parents", "parent.jsonl"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := filepath.Join(root, "parents", "parent.jsonl")
			child := filepath.Join(configured, "project", "child.jsonl")
			writePiDeriveFixture(t, parent, "{\"type\":\"session\",\"id\":\"parent-header\"}\n")
			body := "{\"type\":\"session\",\"id\":\"child\""
			if tc.parent {
				body += ",\"parentSession\":" + strconv.Quote(tc.reference)
			}
			writePiDeriveFixture(t, child, body+"}\n")
			provider, ok := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{configured}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			if tc.parent {
				assert.Equal(t, "pi:parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
			} else {
				assert.Empty(t, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
			}
		})
	}
}

func TestClientSourceRootFilesystemRoots(t *testing.T) {
	for _, tc := range []struct {
		source         string
		filesystemRoot bool
		root           string
		separator      string
	}{
		{"/project/child.jsonl", true, "/", "/"},
		{"/project/child.jsonl", false, "", ""},
		{`C:\project\child.jsonl`, true, `C:`, `\`},
		{`C:\project\child.jsonl`, false, `C:`, `\`},
		{"C:/project/child.jsonl", false, "C:", "/"},
	} {
		t.Run(fmt.Sprintf("%s/filesystemRoot=%t", tc.source, tc.filesystemRoot), func(t *testing.T) {
			root, separator := clientSourceRoot(tc.source, "project/child.jsonl", tc.filesystemRoot)
			assert.Equal(t, tc.root, root)
			assert.Equal(t, tc.separator, separator)
		})
	}
}

// The stale or foreign reference resolves to no manifest entry unless a row says
// otherwise, so a readable sibling is the only lookup that can name the parent.
func TestProviderParserHostedPiFamilyReadableSiblingLineage(t *testing.T) {
	const otherStructural = `{"type":"session","id":"different-structural-id"}`
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		for _, tc := range []struct{ name, reference, sibling, structural, want string }{
			{"V1 sibling header without an ID", `C:\old\Parent.jsonl`, `{"type":"session","version":1}`, otherStructural, "Parent"},
			{"sibling header ID matching its filename", `C:\old\Parent.jsonl`, `{"type":"session","id":"Parent"}`, otherStructural, "Parent"},
			{"sibling with a distinct header ID", `C:\old\Parent.jsonl`, `{"type":"session","id":"sibling-id"}`, otherStructural, "sibling-id"},
			// Capture on a case-insensitive client records the unreadable
			// sibling, the child, and the structural parent. The Windows key
			// resolves the reference onto the structural spelling, but the
			// replay plan must still probe the sibling by its original name.
			{"malformed sibling keeps captured spelling", `C:\captures\project\Parent.jsonl`, "not a session header", `{"type":"session","id":"parent-header"}`, "parent-header"},
		} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				manifest, objects := hostedCaseManifest(t, agent, `C:\captures\project\parent\task\run-0\session.jsonl`, map[string]string{
					"project/parent/task/run-0/session.jsonl": `{"type":"session","id":"child","parentSession":` + strconv.Quote(tc.reference) + "}\n",
					"project/parent/task/run-0/Parent.jsonl":  tc.sibling + "\n",
					"project/parent.jsonl":                    tc.structural + "\n",
				})
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				got := hosted.Outcome.Results[0].Result.Session
				provider, _ := parser.NewProvider(agent, parser.ProviderConfig{})
				assert.Equal(t, provider.Definition().IDPrefix+tc.want, got.ParentSessionID)
				assert.Equal(t, parser.RelSubagent, got.RelationshipType)
			})
		}
	}
}

func TestProviderParserHostedPiCaseOnlyRootSpellingResolution(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Sessions")
	alternate := filepath.Join(base, "sessions")
	writePiDeriveFixture(t, filepath.Join(root, "other", "needed.jsonl"), `{"type":"session","id":"parent-header"}`+"\n")
	writePiDeriveFixture(t, filepath.Join(root, "project", "parent.jsonl"), `{"type":"session","id":"structural-header"}`+"\n")
	rootInfo, err := os.Stat(root)
	require.NoError(t, err)
	alternateInfo, err := os.Stat(alternate)
	if err != nil || !os.SameFile(rootInfo, alternateInfo) {
		t.Skip("requires a case-insensitive filesystem")
	}
	for _, tc := range []struct {
		name      string
		agent     parser.AgentType
		child     string
		reference string
		parent    string
	}{
		{"needed parent", parser.AgentPi, "project/child.jsonl", filepath.Join(alternate, "other", "needed.jsonl"), "pi:parent-header"},
		{"needed OMP parent", parser.AgentOMP, "project/child.jsonl", filepath.Join(alternate, "other", "needed.jsonl"), "omp:parent-header"},
		{"configured spelling", parser.AgentPi, "project/child.jsonl", filepath.Join(root, "other", "needed.jsonl"), "pi:parent-header"},
		{"structural parent already captured", parser.AgentOMP, "project/parent/worker.jsonl", filepath.Join(alternate, "project", "parent.jsonl"), "omp:structural-header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := filepath.Join(root, filepath.FromSlash(tc.child))
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(tc.reference)+"}\n")
			provider, ok := parser.NewProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, tc.agent, provider, sources[0])
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, tc.parent, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

// A dependency that cannot be represented beside the primary without ambiguity
// is left out of the capture, so the stored manifest still validates and replay
// names no parent. A file that doubles as a parent directory of another entry
// under platform comparison is such a dependency. The parser tests own which
// capture entries and aliases the plan keeps.
func TestProviderParserHostedOMPOmitsParentThatCollidesWithPrimaryDirectory(t *testing.T) {
	probe := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(probe, "a"), nil, 0o600))
	if _, err := os.Stat(filepath.Join(probe, "A")); err == nil {
		t.Skip("requires a case-sensitive filesystem")
	}
	for _, tc := range []struct {
		name, primary, parent string
	}{
		{"parent file names the primary directory by case", "project/sub/worker.jsonl", "project/Sub"},
		{"primary file is a case-different parent directory", "project/x.jsonl", "project/X.jsonl/y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			parent := filepath.Join(root, filepath.FromSlash(tc.parent))
			primary := filepath.Join(root, filepath.FromSlash(tc.primary))
			writePiDeriveFixture(t, parent, `{"type":"session","id":"parent"}`+"\n")
			writePiDeriveFixture(t, primary,
				`{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			provider, ok := parser.NewProvider(parser.AgentOMP, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: primary})
			require.NoError(t, err)
			require.Len(t, sources, 1)

			// manifestFromCapturePlan validates the manifest as the server does.
			manifest, objects := manifestFromCapturePlan(t, parser.AgentOMP, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Empty(t, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

// An absolute parent reference can pass through an in-root directory symlink
// and then "..". The filesystem resolves that spelling through the link, so
// local parsing reads one file, while a lexical clean names another. Capture
// must carry the file local parsing read under the lexical name replay
// resolves, with or without an unrelated file at the lexical name.
func TestProviderParserHostedSymlinkDotDotParentMatchesLocal(t *testing.T) {
	// Win32 path APIs may clean ".." before traversing a link, so the physical
	// resolution this test pins is POSIX behavior.
	if runtime.GOOS == "windows" {
		t.Skip("Windows may clean .. lexically before following a symlink")
	}
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMP} {
		for _, decoy := range []bool{false, true} {
			name := string(agent) + "/without lexical decoy"
			if decoy {
				name = string(agent) + "/with lexical decoy"
			}
			t.Run(name, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				writePiDeriveFixture(t, filepath.Join(root, "sub", "x.jsonl"), `{"type":"session","id":"linked-parent"}`+"\n")
				require.NoError(t, os.MkdirAll(filepath.Join(root, "sub", "deeper"), 0o700))
				if err := os.Symlink(filepath.Join(root, "sub", "deeper"), filepath.Join(root, "link")); err != nil {
					t.Skipf("symlink not supported: %v", err)
				}
				if decoy {
					writePiDeriveFixture(t, filepath.Join(root, "x.jsonl"), `{"type":"session","id":"lexical-decoy"}`+"\n")
				}
				// The reference is built by hand because filepath.Join would clean it.
				reference := root + "/link/../x.jsonl"
				// Prove this host resolves the raw spelling through the link before
				// asserting what local parsing and capture do with it.
				rawInfo, err := os.Stat(reference)
				require.NoError(t, err)
				linkedInfo, err := os.Stat(filepath.Join(root, "sub", "x.jsonl"))
				require.NoError(t, err)
				if !os.SameFile(rawInfo, linkedInfo) {
					t.Skip("host does not resolve .. through the symlink")
				}
				child := filepath.Join(root, "project", "child.jsonl")
				writePiDeriveFixture(t, child,
					`{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
				provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "collector"})
				require.True(t, ok)
				sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: child})
				require.NoError(t, err)
				require.Len(t, sources, 1)
				local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: sources[0]})
				require.NoError(t, err)
				require.Len(t, local.Results, 1)
				want := provider.Definition().IDPrefix + "linked-parent"
				assert.Equal(t, want, local.Results[0].Result.Session.ParentSessionID)

				manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
				require.NoError(t, os.RemoveAll(root))
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				assert.Equal(t, want, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
			})
		}
	}
}

// A "link/.." parent reference can lexically name the structural parent of a
// delegated Pi/OMO run while the filesystem resolves it to another file.
// Replay derives the delegated relationship from an entry at the structural
// name, so capture must not claim that name for any other file. When it would,
// the reference and the conflicting structural dependency are both omitted and
// hosted falls back to filename identity instead of inventing or misbinding the
// relationship. A same-file spelling and a nonstructural reference still match
// local exactly.
func TestProviderParserHostedPiStructuralNameCollisionOmitsConflict(t *testing.T) {
	// Win32 path APIs may clean ".." before traversing a link, so the physical
	// resolution this test pins is POSIX behavior.
	if runtime.GOOS == "windows" {
		t.Skip("Windows may clean .. lexically before following a symlink")
	}
	const (
		run        = "proj/parent/runA/run-0/session.jsonl"
		structural = "proj/parent.jsonl"
		other      = "proj/other.jsonl"
	)
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		for _, tc := range []struct {
			name string
			// reference is the file name spelled after "link/.."; the link
			// resolves it to proj/sub/<reference>, holding the "explicit" session.
			reference string
			// structuralBody is the structural parent's file ("" when missing).
			structuralBody string
			// sameFile makes proj/sub/<reference> a symlink to the structural file
			// instead of a distinct file.
			sameFile bool
			// missingExplicit leaves proj/sub/<reference> unwritten, so the
			// reference names nothing on disk while its cleaned spelling is the
			// structural parent.
			missingExplicit bool
			wantEntries     []string
			wantParent      string
			wantRel         parser.RelationshipType
		}{
			{
				name: "missing structural parent", reference: "parent.jsonl",
				wantEntries: []string{run},
				wantParent:  "parent", wantRel: parser.RelFork,
			},
			{
				name: "structural parent without a session header", reference: "parent.jsonl",
				structuralBody: "not a session\n",
				wantEntries:    []string{run},
				wantParent:     "parent", wantRel: parser.RelFork,
			},
			{
				// Neither file may take the other's identity or name.
				name: "distinct readable structural parent", reference: "parent.jsonl",
				structuralBody: `{"type":"session","id":"structural"}` + "\n",
				wantEntries:    []string{run},
				wantParent:     "parent", wantRel: parser.RelFork,
			},
			{
				name: "same file as the structural parent", reference: "parent.jsonl",
				structuralBody: `{"type":"session","id":"same"}` + "\n", sameFile: true,
				wantEntries: []string{structural, run},
				wantParent:  "same", wantRel: parser.RelSubagent,
			},
			{
				// Local keeps the structural subagent relation on the filename
				// identity. Capturing the structural file would let replay bind the
				// missing reference to its header id.
				name: "missing explicit physical target", reference: "parent.jsonl",
				structuralBody:  `{"type":"session","id":"structural"}` + "\n",
				missingExplicit: true,
				wantEntries:     []string{run},
				wantParent:      "parent", wantRel: parser.RelFork,
			},
			{
				name: "nonstructural reference", reference: "other.jsonl",
				structuralBody: `{"type":"session","id":"structural"}` + "\n",
				wantEntries:    []string{other, structural, run},
				wantParent:     "explicit", wantRel: parser.RelSubagent,
			},
		} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				require.NoError(t, err)
				dir := filepath.Join(root, "proj")
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "deeper"), 0o700))
				if err := os.Symlink(filepath.Join(dir, "sub", "deeper"), filepath.Join(dir, "link")); err != nil {
					t.Skipf("symlink not supported: %v", err)
				}
				structuralPath := filepath.Join(root, filepath.FromSlash(structural))
				physical := filepath.Join(dir, "sub", tc.reference)
				if tc.structuralBody != "" {
					writePiDeriveFixture(t, structuralPath, tc.structuralBody)
				}
				if tc.sameFile {
					require.NoError(t, os.Symlink(structuralPath, physical))
				} else if !tc.missingExplicit {
					writePiDeriveFixture(t, physical, `{"type":"session","id":"explicit"}`+"\n")
				}
				// The reference is built by hand because filepath.Join would clean it.
				reference := dir + "/link/../" + tc.reference
				child := filepath.Join(root, filepath.FromSlash(run))
				writePiDeriveFixture(t, child,
					`{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
				provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "collector"})
				require.True(t, ok)
				sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: child})
				require.NoError(t, err)
				require.Len(t, sources, 1)
				if tc.missingExplicit {
					// Local parsing falls back to the reference's filename identity
					// and still recognizes the structural delegation.
					local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: sources[0]})
					require.NoError(t, err)
					require.Len(t, local.Results, 1)
					assert.Equal(t, provider.Definition().IDPrefix+"parent", local.Results[0].Result.Session.ParentSessionID)
					assert.Equal(t, parser.RelSubagent, local.Results[0].Result.Session.RelationshipType)
				}

				manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
				var captured []string
				for _, entry := range manifest.Manifest.Entries {
					captured = append(captured, entry.Path)
				}
				assert.ElementsMatch(t, tc.wantEntries, captured)
				require.NoError(t, os.RemoveAll(root))
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				got := hosted.Outcome.Results[0].Result.Session
				prefix := provider.Definition().IDPrefix
				assert.Equal(t, prefix+tc.wantParent, got.ParentSessionID)
				assert.Equal(t, tc.wantRel, got.RelationshipType)
			})
		}
	}
}
