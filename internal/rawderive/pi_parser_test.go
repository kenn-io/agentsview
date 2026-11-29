package rawderive

import (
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

func TestProviderParserHostedPiNormalizedAbsoluteParent(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "project/child.jsonl")
	parent := filepath.Join(root, "other/parent.jsonl")
	reference := root + string(filepath.Separator) + "project" + string(filepath.Separator) + ".." + string(filepath.Separator) + "other" + string(filepath.Separator) + string(filepath.Separator) + "parent.jsonl"
	writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
	provider, _ := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, "pi:parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
}

func TestProviderParserHostedPiIgnoresSameSuffixCompanion(t *testing.T) {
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
			provider, _ := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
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

func TestProviderParserHostedPiCapturePreservesCaseInsensitiveParentAliases(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "project", "Parent.jsonl")
			structuralParent := filepath.Join(root, "project", "parent.jsonl")
			writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
			parentInfo, err := os.Stat(parent)
			require.NoError(t, err)
			structuralInfo, err := os.Stat(structuralParent)
			if err != nil || !os.SameFile(parentInfo, structuralInfo) {
				t.Skip("requires a case-insensitive filesystem")
			}

			child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)

			plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])
			require.NoError(t, err)
			require.True(t, supported)
			var paths []string
			for _, entry := range plan.Entries {
				paths = append(paths, entry.Path)
			}
			assert.ElementsMatch(t, []string{
				"project/parent.jsonl",
				"project/parent/task/run-0/session.jsonl",
			}, paths, "capture must keep the structural spelling needed for hosted replay")
		})
	}
}

// A structural entry alone is no evidence that a case-different reference named
// it: a case-sensitive client may lack that file. Local parsing keeps the
// reference's filename identity, so replay must not borrow the structural
// parent's header ID, whatever the replay filesystem's case sensitivity.
func TestProviderParserHostedPiUnverifiedCaseReferenceKeepsFilenameIdentity(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			clientRoot := t.TempDir()
			parent := filepath.Join(clientRoot, "project", "Parent.jsonl")
			child := filepath.Join(clientRoot, "project", "parent", "task", "run-0", "session.jsonl")
			parentBody := []byte(`{"type":"session","id":"parent-header"}` + "\n")
			childBody := []byte(`{"type":"session","id":"child","parentSession":` + strconv.Quote(parent) + "}\n")
			parentObject := objectRefForBytes(t, parentBody)
			childObject := objectRefForBytes(t, childBody)
			objects := map[rawsync.ObjectRef][]byte{parentObject: parentBody, childObject: childBody}
			manifest := parserTestManifest(t, agent, child, []rawsync.Entry{
				{Path: "project/parent.jsonl", Type: "file", Length: int64(len(parentBody)), Objects: []rawsync.ObjectRef{parentObject}},
				{Path: "project/parent/task/run-0/session.jsonl", Type: "file", Length: int64(len(childBody)), Objects: []rawsync.ObjectRef{childObject}},
			})
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{})
			require.True(t, ok)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, provider.Definition().IDPrefix+"Parent", got.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, got.RelationshipType)
		})
	}
}

// On a case-sensitive client a reference that differs from the structural
// parent only by letter case names nothing, so local parsing falls back to the
// reference's filename and replay must reach the same identity.
func TestProviderParserHostedPiCaseDistinctMissingReferenceRoundTrip(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			structural := filepath.Join(root, "project", "parent.jsonl")
			reference := filepath.Join(root, "project", "Parent.jsonl")
			child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
			writePiDeriveFixture(t, structural, `{"type":"session","id":"actual-parent"}`+"\n")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			if _, err := os.Stat(reference); err == nil {
				t.Skip("requires a case-sensitive filesystem")
			}
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			localSession := local.Results[0].Result.Session
			assert.Equal(t, provider.Definition().IDPrefix+"Parent", localSession.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, localSession.RelationshipType)

			manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, localSession.ParentSessionID, got.ParentSessionID)
			assert.Equal(t, localSession.RelationshipType, got.RelationshipType)
		})
	}
}

// Two case-different hard links are distinct directory entries, so capture
// keeps only the structural one. The omitted reference cannot be represented
// without ambiguity, and replay leaves the parent empty rather than guessing.
func TestProviderParserHostedOMPCaseCollidingHardLinksOmitReferencedParent(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "project", "Parent.jsonl")
	structuralParent := filepath.Join(root, "project", "parent.jsonl")
	writePiDeriveFixture(t, parent, `{"type":"session"}`+"\n")
	if err := os.Link(parent, structuralParent); err != nil {
		t.Skip("requires case-sensitive paths and hard-link support")
	}
	child := filepath.Join(root, "project", "parent", "worker.jsonl")
	writePiDeriveFixture(t, child, `{"type":"session","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, ok := parser.NewProvider(parser.AgentOMP, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	assert.Equal(t, "omp:Parent", local.Results[0].Result.Session.ParentSessionID)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentOMP, provider, sources[0])
	var paths []string
	for _, entry := range manifest.Manifest.Entries {
		paths = append(paths, entry.Path)
	}
	assert.ElementsMatch(t, []string{"project/parent.jsonl", "project/parent/worker.jsonl"}, paths)
	require.NoError(t, os.RemoveAll(root))

	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result.Session
	assert.Empty(t, got.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, got.RelationshipType)
}

func TestProviderParserHostedOMPV1StoredAliasKeepsOriginalFilenameIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, childID, reference, distinctPath, distinct, want string
	}{
		{"headerless parent", "child", `C:\sessions\project\Parent.jsonl`, "", "", "omp:Parent"},
		{"fallback is the child's own ID", "Parent", `C:\sessions\project\Parent.jsonl`, "", "", "omp:parent"},
		// An exact readable parent keeps precedence even when its header ID
		// matches the headerless structural parent's filename identity.
		{"distinct resolved parent", "child", `C:\sessions\elsewhere\Parent.jsonl`, "elsewhere/Parent.jsonl", `{"type":"session","id":"parent"}`, "omp:parent"},
		{"readable sibling wins", "child", `C:\previous\project\Parent.jsonl`, "project/parent/Parent.jsonl", `{"type":"session","id":"sibling-id"}`, "omp:sibling-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parentBody := []byte(`{"type":"session"}` + "\n")
			childBody := []byte(`{"type":"session","id":"` + tc.childID + `","parentSession":` +
				strconv.Quote(tc.reference) + "}\n")
			parentObject := objectRefForBytes(t, parentBody)
			childObject := objectRefForBytes(t, childBody)
			objects := map[rawsync.ObjectRef][]byte{parentObject: parentBody, childObject: childBody}
			entries := []rawsync.Entry{
				{Path: "project/parent.jsonl", Type: "file", Length: int64(len(parentBody)), Objects: []rawsync.ObjectRef{parentObject}},
				{Path: "project/parent/worker.jsonl", Type: "file", Length: int64(len(childBody)), Objects: []rawsync.ObjectRef{childObject}},
			}
			if tc.distinct != "" {
				body := []byte(tc.distinct + "\n")
				object := objectRefForBytes(t, body)
				objects[object] = body
				entries = append(entries, rawsync.Entry{Path: tc.distinctPath, Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{object}})
			}
			manifest := parserTestManifest(t, parser.AgentOMP, `C:\sessions\project\parent\worker.jsonl`, entries)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, tc.want, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

func TestProviderParserHostedPiFamilyV1ParentKeepsOriginalFilenameIdentity(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "project", "Parent.jsonl")
			child := filepath.Join(root, "project", "parent", "task", "run-0", "session.jsonl")
			parentBody := []byte(`{"type":"session"}` + "\n")
			childBody := []byte(`{"type":"session","id":"child","parentSession":` + strconv.Quote(parent) + "}\n")
			writePiDeriveFixture(t, parent, string(parentBody))
			writePiDeriveFixture(t, child, string(childBody))
			provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(
				t.Context(), provider, parser.ChangedPathRequest{Path: child},
			)
			require.NoError(t, err)
			require.Len(t, sources, 1)
			local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			assert.Equal(t, provider.Definition().IDPrefix+"Parent", local.Results[0].Result.Session.ParentSessionID)

			parentObject := objectRefForBytes(t, parentBody)
			childObject := objectRefForBytes(t, childBody)
			objects := map[rawsync.ObjectRef][]byte{
				parentObject: parentBody,
				childObject:  childBody,
			}
			manifest := parserTestManifest(t, agent, child, []rawsync.Entry{
				{Path: "project/parent.jsonl", Type: "file", Length: int64(len(parentBody)), Objects: []rawsync.ObjectRef{parentObject}},
				{Path: "project/parent/task/run-0/session.jsonl", Type: "file", Length: int64(len(childBody)), Objects: []rawsync.ObjectRef{childObject}},
			})
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, provider.Definition().IDPrefix+"Parent", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

// A case-insensitive client lets the explicit reference name the structural
// parent with different letter case. The manifest keeps the structural entry,
// which a case-sensitive client lacking the reference ships identically, so
// replay cannot tell the two apart. It keeps the subagent relationship and
// omits the parent link instead of guessing it.
func TestProviderParserHostedOMPCaseInsensitiveParentAliasOmitsAmbiguousParent(t *testing.T) {
	for _, tc := range []struct{ name, parent, want string }{
		{"header ID", `{"type":"session","id":"parent-header"}`, "omp:parent-header"},
		{"headerless parent", `{"type":"session"}`, "omp:Parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			structural := filepath.Join(root, "project", "parent.jsonl")
			reference := filepath.Join(root, "project", "Parent.jsonl")
			child := filepath.Join(root, "project", "parent", "worker.jsonl")
			writePiDeriveFixture(t, structural, tc.parent+"\n")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			structuralInfo, err := os.Stat(structural)
			require.NoError(t, err)
			referenceInfo, err := os.Stat(reference)
			if err != nil || !os.SameFile(structuralInfo, referenceInfo) {
				t.Skip("requires a case-insensitive filesystem")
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
			assert.Equal(t, tc.want, localSession.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, localSession.RelationshipType)

			manifest, objects := manifestFromCapturePlan(t, parser.AgentOMP, provider, sources[0])
			var paths []string
			for _, entry := range manifest.Manifest.Entries {
				paths = append(paths, entry.Path)
			}
			assert.ElementsMatch(t, []string{"project/parent.jsonl", "project/parent/worker.jsonl"}, paths)
			assert.Empty(t, manifest.Manifest.RootAliases)
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Empty(t, got.ParentSessionID)
			assert.Equal(t, localSession.RelationshipType, got.RelationshipType)
		})
	}
}

// On a case-sensitive client a missing explicit reference leaves the parent
// empty locally while the structural parent still marks the child a subagent.
func TestProviderParserHostedOMPCaseDistinctMissingReferenceRoundTrip(t *testing.T) {
	root := t.TempDir()
	structural := filepath.Join(root, "project", "parent.jsonl")
	reference := filepath.Join(root, "project", "Parent.jsonl")
	child := filepath.Join(root, "project", "parent", "worker.jsonl")
	writePiDeriveFixture(t, structural, `{"type":"session","id":"actual-parent"}`+"\n")
	writePiDeriveFixture(t, filepath.Join(root, "project", "other.jsonl"), `{"type":"session","id":"unrelated"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
	if _, err := os.Stat(reference); err == nil {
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
	assert.Empty(t, localSession.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, localSession.RelationshipType)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentOMP, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result.Session
	assert.Equal(t, localSession.ParentSessionID, got.ParentSessionID)
	assert.Equal(t, localSession.RelationshipType, got.RelationshipType)
}

// hostedOMPCaseManifest builds a manifest from relative entry names to bodies,
// keyed by the client path of its worker entry.
func hostedOMPCaseManifest(
	t *testing.T, sourceKey string, bodies map[string]string,
) (rawsync.CanonicalManifest, map[rawsync.ObjectRef][]byte) {
	t.Helper()
	var entries []rawsync.Entry
	objects := map[rawsync.ObjectRef][]byte{}
	for name, body := range bodies {
		ref := objectRefForBytes(t, []byte(body))
		objects[ref] = []byte(body)
		entries = append(entries, rawsync.Entry{Path: name, Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{ref}})
	}
	return parserTestManifest(t, parser.AgentOMP, sourceKey, entries), objects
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
	var paths []string
	for _, entry := range manifest.Manifest.Entries {
		paths = append(paths, entry.Path)
	}
	assert.ElementsMatch(t, []string{"project/Parent.jsonl", "project/parent/worker.jsonl"}, paths)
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
// readable sibling or distinct parent keeps its precedence.
func TestProviderParserHostedOMPUnverifiedCaseReferenceLeavesParentEmpty(t *testing.T) {
	structural := `{"type":"session","id":"actual-parent"}`
	for _, tc := range []struct {
		name, reference, parent, want string
		extra                         map[string]string
	}{
		{"missing reference", "/captures/project/Parent.jsonl", structural, "", nil},
		{"headerless structural parent", "/captures/project/Parent.jsonl", `{"type":"session"}`, "", nil},
		{"readable sibling wins", "/captures/project/Parent.jsonl", structural, "omp:sibling-id", map[string]string{
			"project/parent/Parent.jsonl": `{"type":"session","id":"sibling-id"}`,
		}},
		{"distinct parent wins", "/captures/elsewhere/Parent.jsonl", structural, "omp:distinct-id", map[string]string{
			"elsewhere/Parent.jsonl": `{"type":"session","id":"distinct-id"}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := map[string]string{
				"project/parent/worker.jsonl": `{"type":"session","id":"child","parentSession":` + strconv.Quote(tc.reference) + "}\n",
				"project/parent.jsonl":        tc.parent + "\n",
			}
			for name, body := range tc.extra {
				bodies[name] = body + "\n"
			}
			manifest, objects := hostedOMPCaseManifest(t, "/captures/project/parent/worker.jsonl", bodies)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, tc.want, got.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, got.RelationshipType)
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
// identity local parsing gives it: the filename for Pi-family providers and no
// parent for OMP. Its captured bytes still travel with the manifest.
func TestProviderParserHostedPiCaptureOversizedParentMatchesLocalIdentity(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
		want  string
	}{
		{parser.AgentPi, "pi:parent"},
		{parser.AgentOMP, ""},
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
			parentInfo, err := os.Stat(parent)
			require.NoError(t, err)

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
			require.Len(t, manifest.Manifest.Entries, 2, "the referenced parent must remain in the capture manifest")
			var captured []byte
			for _, entry := range manifest.Manifest.Entries {
				if entry.Path == "project/parent.jsonl" {
					assert.Equal(t, parentInfo.Size(), entry.Length)
					require.Len(t, entry.Objects, 1)
					captured = objects[entry.Objects[0]]
				}
			}
			require.Len(t, captured, int(parentInfo.Size()), "the original parent bytes must be captured")
			assert.True(t, strings.HasSuffix(string(captured), parentHeader))
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifestWithMaxTotalBytes(t, manifest, objects, 128<<20)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, tc.want, local.ParentSessionID, "local parsing keeps its historical identity")
			assert.Equal(t, local.ParentSessionID, got.ParentSessionID, "hosted replay must match local parsing")
			assert.Equal(t, local.RelationshipType, got.RelationshipType)
		})
	}
}

func TestProviderParserHostedPiOmitsUnsafeAndAmbiguousParents(t *testing.T) {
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

func TestProviderParserHostedPiV1ExplicitParentKeepsLocalPrecedence(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	child := filepath.Join(root, "project/parent/task/run-0/session.jsonl")
	explicit := filepath.Join(root, "other/parent.jsonl")
	writePiDeriveFixture(t, explicit, `{"type":"session"}`+"\n")
	writePiDeriveFixture(t, filepath.Join(root, "project/parent.jsonl"), `{"type":"session","id":"structural-id"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(explicit)+"}\n")
	provider, _ := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, "pi:parent", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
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

func TestProviderParserHostedPiSymlinkRootManifestVersion(t *testing.T) {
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
		version   int
		parent    bool
	}{
		{"standalone", "", 1, false},
		{"configured parent", filepath.Join(configured, "parents", "parent.jsonl"), 1, true},
		{"alternate parent", filepath.Join(root, "parents", "parent.jsonl"), 2, true},
		{"third spelling", filepath.Join(third, "parents", "parent.jsonl"), 2, true},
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
			assert.Equal(t, tc.version, manifest.Manifest.SchemaVersion)
			if tc.version == 2 {
				assert.Equal(t, []string{filepath.Dir(filepath.Dir(tc.reference))}, manifest.Manifest.RootAliases)
			} else {
				assert.Empty(t, manifest.Manifest.RootAliases)
			}
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			if tc.parent {
				assert.Equal(t, "pi:parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
			}
		})
	}
}

func TestClientSourceRootFilesystemRoots(t *testing.T) {
	for _, tc := range []struct{ source, root, separator string }{
		{"/project/child.jsonl", "/", "/"},
		{`C:\project\child.jsonl`, `C:`, `\`},
		{"C:/project/child.jsonl", "C:", "/"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			root, separator := clientSourceRoot(tc.source, "project/child.jsonl")
			assert.Equal(t, tc.root, root)
			assert.Equal(t, tc.separator, separator)
		})
	}
}

// hostedPiLineageManifest builds the three-entry manifest of a pi-subagents
// child, a sibling beside it, and the structural parent, keyed by a Windows
// client path.
func hostedPiLineageManifest(
	t *testing.T, agent parser.AgentType, reference, siblingBody, structuralBody string,
) (rawsync.CanonicalManifest, map[rawsync.ObjectRef][]byte) {
	t.Helper()
	bodies := map[string]string{
		"project/parent/task/run-0/session.jsonl": `{"type":"session","id":"child","parentSession":` + strconv.Quote(reference) + "}\n",
		"project/parent/task/run-0/Parent.jsonl":  siblingBody + "\n",
		"project/parent.jsonl":                    structuralBody + "\n",
	}
	var entries []rawsync.Entry
	objects := map[rawsync.ObjectRef][]byte{}
	for name, body := range bodies {
		ref := objectRefForBytes(t, []byte(body))
		objects[ref] = []byte(body)
		entries = append(entries, rawsync.Entry{Path: name, Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{ref}})
	}
	return parserTestManifest(t, agent, `C:\captures\project\parent\task\run-0\session.jsonl`, entries), objects
}

func TestProviderParserHostedPiFamilyReadableSiblingIdentityBeatsStructuralParent(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		for _, tc := range []struct{ name, sibling, want string }{
			{"V1 header without an ID", `{"type":"session","version":1}`, "Parent"},
			{"header ID matching its filename", `{"type":"session","id":"Parent"}`, "Parent"},
			{"distinct header ID", `{"type":"session","id":"sibling-id"}`, "sibling-id"},
		} {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				// The stale reference resolves to no manifest entry, so the
				// readable sibling is the only lookup that can name the parent.
				manifest, objects := hostedPiLineageManifest(t, agent, `C:\old\Parent.jsonl`,
					tc.sibling, `{"type":"session","id":"different-structural-id"}`)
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

func TestProviderParserHostedPiFamilyMalformedSiblingKeepsCapturedSpelling(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO} {
		t.Run(string(agent), func(t *testing.T) {
			// Capture on a case-insensitive client records the unreadable
			// sibling, the child, and the structural parent. The Windows key
			// resolves the reference onto the structural spelling, but the
			// replay plan must still probe the sibling by its original name.
			manifest, objects := hostedPiLineageManifest(t, agent, `C:\captures\project\Parent.jsonl`,
				"not a session header", `{"type":"session","id":"parent-header"}`)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			provider, _ := parser.NewProvider(agent, parser.ProviderConfig{})
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}

func TestProviderParserHostedPiCaseOnlyRootSpellingManifestVersion(t *testing.T) {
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
		version   int
	}{
		{"needed parent", parser.AgentPi, "project/child.jsonl", filepath.Join(alternate, "other", "needed.jsonl"), "pi:parent-header", 2},
		{"needed OMP parent", parser.AgentOMP, "project/child.jsonl", filepath.Join(alternate, "other", "needed.jsonl"), "omp:parent-header", 2},
		{"configured spelling", parser.AgentPi, "project/child.jsonl", filepath.Join(root, "other", "needed.jsonl"), "pi:parent-header", 1},
		{"structural parent already captured", parser.AgentOMP, "project/parent/worker.jsonl", filepath.Join(alternate, "project", "parent.jsonl"), "omp:structural-header", 1},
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
			// Windows compares path elements without regard to case, so the
			// alternate spelling is already inside the configured root and the
			// capture needs no alias. POSIX hosts compare case exactly and need v2.
			version := tc.version
			if runtime.GOOS == "windows" {
				version = 1
			}
			assert.Equal(t, version, manifest.Manifest.SchemaVersion)
			if version == 2 {
				assert.Equal(t, []string{alternate}, manifest.Manifest.RootAliases)
			} else {
				assert.Empty(t, manifest.Manifest.RootAliases)
			}
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			assert.Equal(t, tc.parent, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
		})
	}
}
