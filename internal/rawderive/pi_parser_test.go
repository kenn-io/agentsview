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
			require.Len(t, local.Results[0].Result.Messages, 3)
			assert.Equal(t, "capture this", local.Results[0].Result.Messages[0].Content)
			require.Len(t, local.Results[0].Result.Messages[1].ToolCalls, 1)
			assert.Equal(t, "bash", local.Results[0].Result.Messages[1].ToolCalls[0].ToolName)
			require.Len(t, local.Results[0].Result.Messages[2].ToolResults, 1)
			assert.Equal(t, `[{"type":"text","text":"hello"}]`, local.Results[0].Result.Messages[2].ToolResults[0].ContentRaw)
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

			manifest, objects := manifestFromCapturePlan(t, agent, provider, sources[0])
			require.Len(t, manifest.Manifest.Entries, 2)
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", got.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, got.RelationshipType)
		})
	}
}

func TestProviderParserHostedPiCaptureResolvesParentThroughConfiguredRootSymlink(t *testing.T) {
	canonicalRoot := t.TempDir()
	configuredRoot := filepath.Join(t.TempDir(), "sessions")
	if err := os.Symlink(canonicalRoot, configuredRoot); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	parent := filepath.Join(canonicalRoot, "parents", "parent.jsonl")
	child := filepath.Join(canonicalRoot, "project", "child.jsonl")
	writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")

	provider, ok := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{configuredRoot}})
	require.True(t, ok)
	configuredChild := filepath.Join(configuredRoot, "project", "child.jsonl")
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: configuredChild})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	assert.Equal(t, "pi:parent-header", local.Results[0].Result.Session.ParentSessionID)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.Len(t, manifest.Manifest.Entries, 2)
	assert.Equal(t, []string{canonicalRoot}, manifest.Manifest.RootAliases)
	require.NoError(t, os.RemoveAll(canonicalRoot))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, local.Results[0].Result.Session.ParentSessionID, hosted.Outcome.Results[0].Result.Session.ParentSessionID)
}

func TestProviderParserHostedPiCaseSensitiveReplayUsesCaseDistinctParentPaths(t *testing.T) {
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
			// Model a case-insensitive capture: the manifest keeps the structural
			// spelling once, while the child retains its original client reference.
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", got.ParentSessionID)
			assert.Equal(t, parser.RelSubagent, got.RelationshipType)
		})
	}
}

func TestProviderParserHostedOMPV1KeepsOriginalFilenameIdentity(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "project", "Parent.jsonl")
	structuralParent := filepath.Join(root, "project", "parent.jsonl")
	parentBody := `{"type":"session"}` + "\n"
	writePiDeriveFixture(t, parent, parentBody)
	if err := os.Link(parent, structuralParent); err != nil {
		t.Skip("requires case-sensitive paths and hard-link support")
	}
	child := filepath.Join(root, "project", "parent", "worker.jsonl")
	childBody := `{"type":"session","parentSession":` + strconv.Quote(parent) + "}\n"
	writePiDeriveFixture(t, child, childBody)
	provider, ok := parser.NewProvider(parser.AgentOMP, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	assert.Equal(t, "omp:Parent", local.Results[0].Result.Session.ParentSessionID)

	parentBytes := []byte(parentBody)
	childBytes := []byte(childBody)
	parentObject := objectRefForBytes(t, parentBytes)
	childObject := objectRefForBytes(t, childBytes)
	objects := map[rawsync.ObjectRef][]byte{parentObject: parentBytes, childObject: childBytes}
	manifest := parserTestManifest(t, parser.AgentOMP, child, []rawsync.Entry{
		{Path: "project/parent.jsonl", Type: "file", Length: int64(len(parentBytes)), Objects: []rawsync.ObjectRef{parentObject}},
		{Path: "project/parent/worker.jsonl", Type: "file", Length: int64(len(childBytes)), Objects: []rawsync.ObjectRef{childObject}},
	})
	require.NoError(t, os.RemoveAll(root))

	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	got := hosted.Outcome.Results[0].Result.Session
	assert.Equal(t, local.Results[0].Result.Session.ParentSessionID, got.ParentSessionID)
	assert.Equal(t, "omp:Parent", got.ParentSessionID)
	assert.Equal(t, parser.RelSubagent, got.RelationshipType)
}

func TestProviderParserHostedOMPV1StoredAliasKeepsOriginalFilenameIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, childID, reference, distinct, want string
	}{
		{"headerless parent", "child", `C:\sessions\project\Parent.jsonl`, "", "omp:Parent"},
		{"fallback is the child's own ID", "Parent", `C:\sessions\project\Parent.jsonl`, "", "omp:parent"},
		// An exact readable parent keeps precedence even when its header ID
		// matches the headerless structural parent's filename identity.
		{"distinct resolved parent", "child", `C:\sessions\other\Parent.jsonl`, `{"type":"session","id":"parent"}`, "omp:parent"},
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
				entries = append(entries, rawsync.Entry{Path: "other/Parent.jsonl", Type: "file", Length: int64(len(body)), Objects: []rawsync.ObjectRef{object}})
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

func TestProviderParserHostedOMPCaptureResolvesCaseInsensitiveParentAlias(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "project", "parent.jsonl")
	child := filepath.Join(root, "project", "parent", "worker.jsonl")
	writePiDeriveFixture(t, parent, `{"type":"session","id":"parent-header"}`+"\n")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(filepath.Join(root, "project", "Parent.jsonl"))+"}\n")
	provider, ok := parser.NewProvider(parser.AgentOMP, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	// Ordinary local parsing compares names exactly. A case-insensitive
	// filesystem resolves the alias; a case-sensitive one has no such parent.
	wantLocal := ""
	if _, err := os.Stat(filepath.Join(root, "project", "Parent.jsonl")); err == nil {
		wantLocal = "omp:parent-header"
	}
	assert.Equal(t, wantLocal, local.Results[0].Result.Session.ParentSessionID)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentOMP, provider, sources[0])
	require.Len(t, manifest.Manifest.Entries, 2, "capture contains one structural parent and the child")
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, "omp:parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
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
			if missingParent {
				assert.Equal(t, "pi:parent", localSession.ParentSessionID, "path-based fork identity remains available")
			} else {
				assert.Equal(t, "pi:parent-header", localSession.ParentSessionID)
			}
			assert.Equal(t, parser.RelFork, localSession.RelationshipType)

			manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			hostedSession := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, localSession.ParentSessionID, hostedSession.ParentSessionID)
			assert.Equal(t, parser.RelFork, hostedSession.RelationshipType)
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

func TestProviderParserHostedPiCaptureResolvesParentAfterOversizedLeadingLine(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "project", "parent.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(parent), 0o700))
	file, err := os.Create(parent)
	require.NoError(t, err)
	require.NoError(t, file.Truncate((64<<20)+1))
	_, err = file.Seek(0, 2)
	require.NoError(t, err)
	_, err = file.WriteString("\n" + `{"type":"session","id":"stored-parent-header"}` + "\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())

	child := filepath.Join(root, "project", "child.jsonl")
	writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, ok := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	local, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, local.Results, 1)
	// Ordinary local parsing keeps the strict header scan, so an oversized
	// leading record falls back to the parent's filename. Capture and hosted
	// replay below tolerate it and use the persisted header ID.
	assert.Equal(t, "pi:parent", local.Results[0].Result.Session.ParentSessionID)

	manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
	require.Len(t, manifest.Manifest.Entries, 2, "the referenced parent must remain in the capture manifest")
	require.NoError(t, os.RemoveAll(root))
	hosted := derivePiManifestWithMaxTotalBytes(t, manifest, objects, 128<<20)
	require.Len(t, hosted.Outcome.Results, 1)
	assert.Equal(t, "pi:stored-parent-header", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
}

func TestProviderParserHostedPiOmitsUnsafeAndAmbiguousParents(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		name := "outside root"
		if ambiguous {
			name = "ambiguous suffix"
		}
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			child := filepath.Join(root, "project", "child.jsonl")
			parent := filepath.Join(t.TempDir(), "parent.jsonl")
			if ambiguous {
				suffix := strings.TrimLeft(strings.TrimPrefix(child, filepath.VolumeName(child)), string(filepath.Separator))
				parent = filepath.Join(root, suffix)
			}
			writePiDeriveFixture(t, parent, `{"type":"session","id":"unavailable-parent"}`+"\n")
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n"+
				`{"type":"message","id":"u1","message":{"role":"user","content":"retained"}}`+"\n")
			provider, _ := parser.NewProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, parser.AgentPi, provider, sources[0])
			assert.Equal(t, 1, manifest.Manifest.SchemaVersion)
			require.Len(t, manifest.Manifest.Entries, 1)
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			result := hosted.Outcome.Results[0].Result
			assert.Equal(t, "pi:child", result.Session.ID)
			assert.Equal(t, "pi:"+strings.TrimSuffix(filepath.Base(parent), ".jsonl"), result.Session.ParentSessionID)
			require.Len(t, result.Messages, 1)
			assert.Equal(t, "retained", result.Messages[0].Content)
		})
	}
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
			assert.Equal(t, tc.version, int(manifest.Manifest.SchemaVersion))
			if tc.name == "third spelling" {
				assert.Equal(t, []string{third}, manifest.Manifest.RootAliases)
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
		root, separator := clientSourceRoot(tc.source, "project/child.jsonl")
		assert.Equal(t, tc.root, root)
		assert.Equal(t, tc.separator, separator)
	}
}
