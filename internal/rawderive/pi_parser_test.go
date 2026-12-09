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

// On a Windows client whose directory folds case, a reference to CHILD.jsonl
// names the child's own file, so capture omits no parent and ships only the
// child. Replay folds case when it resolves Windows client paths, so the
// absolute reference resolves onto the child's own entry. That must not make
// the session its own parent: the reference keeps its filename identity.
func TestProviderParserHostedPiWindowsCaseVariantOfChildIsNotParent(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentOMO, parser.AgentStepCode, parser.AgentPrimeAgent} {
		t.Run(string(agent), func(t *testing.T) {
			primary := "project/child.jsonl"
			if agent == parser.AgentPrimeAgent {
				primary = "child.jsonl"
			}
			sourceKey := `C:\captures\` + strings.ReplaceAll(primary, "/", `\`)
			reference := strings.TrimSuffix(sourceKey, "child.jsonl") + "CHILD.jsonl"
			manifest, objects := hostedCaseManifest(t, agent, sourceKey, map[string]string{
				primary: `{"type":"session","id":"child","parentSession":` + strconv.Quote(reference) + "}\n",
			})
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			provider, _ := parser.NewProvider(agent, parser.ProviderConfig{})
			assert.Equal(t, provider.Definition().IDPrefix+"CHILD", hosted.Outcome.Results[0].Result.Session.ParentSessionID)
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

// Stored parent references name client paths replay cannot probe, so hosted
// derivation resolves them only against what capture shipped. A structural
// entry alone is no evidence that a case-different reference named it: a
// case-sensitive client may lack that file. Local parsing keeps the reference's
// filename identity, so replay must not borrow the structural parent's header
// ID, and it must not infer the parent from an ordinary open on a
// case-insensitive host either. An exact readable sibling, an exact resolved
// parent or a distinct parent keeps its precedence over the structural entry.
// Windows client keys fold case, so their reference reaches the structural
// entry, and the reference's own spelling still names a headerless parent unless
// that is the child's own ID, which is never a parent. Capture on a
// case-insensitive client
// records the unreadable sibling, the child and the structural parent, but the
// replay plan must still probe the sibling by its original name. Parent
// references are literal paths, so a '#' in one is part of the filename and
// never selects a source inside a shared container: a missing
// "parent.jsonl#old.jsonl" must not fall back to the captured "parent.jsonl",
// while a captured file really named with the '#' still resolves exactly.
// Each row lists the agents whose layout it applies to.
func TestProviderParserHostedStoredParentReference(t *testing.T) {
	const (
		structural      = `{"type":"session","id":"actual-parent"}`
		headerless      = `{"type":"session"}`
		otherStructural = `{"type":"session","id":"different-structural-id"}`
		notSession      = "not a session header"
	)
	piFamily := []parser.AgentType{parser.AgentPi, parser.AgentOMO}
	omp := []parser.AgentType{parser.AgentOMP}
	for _, tc := range []struct {
		name    string
		agents  []parser.AgentType
		windows bool
		childID string // defaults to "child"
		// reference is relative to the client root; foreign replaces it with a
		// literal path outside that root.
		reference, foreign string
		structural         string
		// sibling is the body of Parent.jsonl beside the child; extra adds
		// entries by relative name.
		sibling string
		extra   map[string]string
		// want is the parent's raw ID without the provider prefix.
		want string
		rel  parser.RelationshipType
	}{
		{
			name: "structural header ID is not borrowed", agents: piFamily, reference: "project/Parent.jsonl",
			structural: `{"type":"session","id":"parent-header"}`, want: "Parent", rel: parser.RelSubagent,
		},
		{
			name: "headerless structural parent", agents: piFamily, reference: "project/Parent.jsonl",
			structural: headerless, want: "Parent", rel: parser.RelSubagent,
		},
		{
			name: "V1 explicit parent outranks structural", agents: piFamily, reference: "other/parent.jsonl",
			structural: `{"type":"session","id":"structural-id"}`, extra: map[string]string{"other/parent.jsonl": headerless},
			want: "parent", rel: parser.RelSubagent,
		},
		{
			name: "missing reference", agents: omp, reference: "project/Parent.jsonl",
			structural: structural, rel: parser.RelSubagent,
		},
		{
			name: "headerless structural parent", agents: omp, reference: "project/Parent.jsonl",
			structural: headerless, rel: parser.RelSubagent,
		},
		{
			name: "Windows headerless parent", agents: omp, windows: true, reference: "project/Parent.jsonl",
			structural: headerless, want: "Parent", rel: parser.RelSubagent,
		},
		{
			name: "Windows fallback is the child's own ID", agents: omp, windows: true, childID: "Parent",
			reference: "project/Parent.jsonl", structural: headerless, want: "parent", rel: parser.RelSubagent,
		},
		{
			name: "distinct parent wins", agents: omp, reference: "elsewhere/Parent.jsonl", structural: structural,
			extra: map[string]string{"elsewhere/Parent.jsonl": `{"type":"session","id":"distinct-id"}`},
			want:  "distinct-id", rel: parser.RelSubagent,
		},
		{
			name: "hash-suffixed reference is literal", agents: omp, reference: "project/parent.jsonl#old.jsonl",
			structural: structural, rel: parser.RelSubagent,
		},
		{
			name: "captured file named with the hash", agents: omp, reference: "project/parent.jsonl#old.jsonl",
			structural: structural, extra: map[string]string{"project/parent.jsonl#old.jsonl": `{"type":"session","id":"hash-named-parent"}`},
			want: "hash-named-parent", rel: parser.RelSubagent,
		},
		// A Windows reference can differ from the structural spelling only by
		// case while the structural parent is not a readable session. Replay
		// resolves the reference onto the structural spelling, but the sibling
		// probe must still use the basename the client stored, exactly as local
		// parsing does. With no readable structural parent the child is not a
		// subagent.
		{
			name: "non-session structural header", agents: omp, windows: true, reference: "project/Parent.jsonl",
			structural: notSession, sibling: `{"type":"session","id":"sibling-id"}`, want: "sibling-id",
		},
		{
			name: "non-session first record", agents: omp, windows: true, reference: "project/Parent.jsonl",
			structural: `{"type":"message"}`, sibling: `{"type":"session","id":"sibling-id"}`, want: "sibling-id",
		},
		// The stale or foreign reference resolves to no manifest entry unless a
		// row says otherwise, so a readable sibling is the only lookup that can
		// name the parent.
		{
			name: "V1 sibling header without an ID", agents: piFamily, windows: true, foreign: `C:\old\Parent.jsonl`,
			structural: otherStructural, sibling: `{"type":"session","version":1}`, want: "Parent", rel: parser.RelSubagent,
		},
		{
			name: "sibling header ID matching its filename", agents: piFamily, windows: true, foreign: `C:\old\Parent.jsonl`,
			structural: otherStructural, sibling: `{"type":"session","id":"Parent"}`, want: "Parent", rel: parser.RelSubagent,
		},
		{
			name: "sibling with a distinct header ID", agents: piFamily, windows: true, foreign: `C:\old\Parent.jsonl`,
			structural: otherStructural, sibling: `{"type":"session","id":"sibling-id"}`, want: "sibling-id", rel: parser.RelSubagent,
		},
		{
			name: "malformed sibling keeps captured spelling", agents: piFamily, windows: true, reference: "project/Parent.jsonl",
			structural: `{"type":"session","id":"parent-header"}`, sibling: notSession, want: "parent-header", rel: parser.RelSubagent,
		},
	} {
		for _, agent := range tc.agents {
			t.Run(string(agent)+"/"+tc.name, func(t *testing.T) {
				childEntry := "project/parent/task/run-0/session.jsonl"
				if agent == parser.AgentOMP {
					childEntry = "project/parent/worker.jsonl"
				}
				clientPath := func(relative string) string {
					if tc.windows {
						return `C:\captures\` + strings.ReplaceAll(relative, "/", `\`)
					}
					return "/captures/" + relative
				}
				reference := tc.foreign
				if reference == "" {
					reference = clientPath(tc.reference)
				}
				childID := tc.childID
				if childID == "" {
					childID = "child"
				}
				bodies := map[string]string{
					childEntry:             `{"type":"session","id":"` + childID + `","parentSession":` + strconv.Quote(reference) + "}\n",
					"project/parent.jsonl": tc.structural + "\n",
				}
				if tc.sibling != "" {
					bodies[childEntry[:strings.LastIndex(childEntry, "/")]+"/Parent.jsonl"] = tc.sibling + "\n"
				}
				for name, body := range tc.extra {
					bodies[name] = body + "\n"
				}
				manifest, objects := hostedCaseManifest(t, agent, clientPath(childEntry), bodies)
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				got := hosted.Outcome.Results[0].Result.Session
				provider, _ := parser.NewProvider(agent, parser.ProviderConfig{})
				want := ""
				if tc.want != "" {
					want = provider.Definition().IDPrefix + tc.want
				}
				assert.Equal(t, want, got.ParentSessionID)
				assert.Equal(t, tc.rel, got.RelationshipType)
			})
		}
	}
}

// Hosted replay matches uploaded entries only by the spelling the client
// recorded. A manifest that ships Parent.jsonl beside a parent/ run directory
// comes from a case-sensitive client with no structural parent.jsonl, or from
// a case-insensitive client that kept the explicit reference's spelling for the
// one file both lookups read. The structural spelling names no uploaded entry
// either way, so replay rebuilds the uploaded plan and never infers a subagent
// from a case-folded name, on a case-sensitive or case-insensitive server.
func TestProviderParserHostedParentMatchesRecordedSpellingOnly(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
		child string
		rel   parser.RelationshipType
	}{
		{parser.AgentPi, "project/parent/task/run-0/session.jsonl", parser.RelFork},
		{parser.AgentOMO, "project/parent/task/run-0/session.jsonl", parser.RelFork},
		{parser.AgentOMP, "project/parent/worker.jsonl", ""},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			bodies := map[string]string{
				tc.child:               `{"type":"session","id":"child","parentSession":"/captures/project/Parent.jsonl"}` + "\n",
				"project/Parent.jsonl": `{"type":"session","id":"parent-header"}` + "\n",
			}
			manifest, objects := hostedCaseManifest(t, tc.agent, "/captures/"+tc.child, bodies)
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			provider, _ := parser.NewProvider(tc.agent, parser.ProviderConfig{})
			assert.Equal(t, provider.Definition().IDPrefix+"parent-header", got.ParentSessionID)
			assert.Equal(t, tc.rel, got.RelationshipType)
		})
	}
}

// A capture that could not record a transcript's parent beside its entries
// says so in the manifest, and replay leaves that parent unresolved: OMP gets no
// parent and other Pi-family providers keep the reference's filename identity.
// Neither a retained file in the child's directory nor a case-folded Windows
// spelling stands in for it. Without the omission the same files resolve as
// before: a Windows reference that differs from a captured entry only by case is
// a verified alias of that file, and a stale reference that names a parent
// elsewhere falls back to the OMP structural parent.
func TestProviderParserHostedOmittedParentStaysUnresolved(t *testing.T) {
	const structural = `{"type":"session","id":"structural-header"}`
	for _, tc := range []struct {
		name               string
		agent              parser.AgentType
		sourceKey, primary string
		reference          string
		other              string // a second captured entry holding structural
		omitted            bool
		want               string
		rel                parser.RelationshipType
	}{
		{
			name: "OMP directories differ by case", agent: parser.AgentOMP,
			sourceKey: "/captures/A/parent/worker.jsonl", primary: "A/parent/worker.jsonl",
			reference: "/captures/a/parent.jsonl", other: "A/parent.jsonl",
			omitted: true, want: "", rel: parser.RelSubagent,
		},
		{
			name: "OMP Windows reference folds onto a different file", agent: parser.AgentOMP,
			sourceKey: `C:\captures\A\parent\worker.jsonl`, primary: "A/parent/worker.jsonl",
			reference: `C:\captures\a\parent.jsonl`, other: "A/parent.jsonl",
			omitted: true, want: "", rel: parser.RelSubagent,
		},
		{
			name: "OMP Windows verified case alias", agent: parser.AgentOMP,
			sourceKey: `C:\captures\A\parent\worker.jsonl`, primary: "A/parent/worker.jsonl",
			reference: `C:\captures\a\parent.jsonl`, other: "A/parent.jsonl",
			want: "omp:structural-header", rel: parser.RelSubagent,
		},
		{
			name: "OMP stale reference elsewhere", agent: parser.AgentOMP,
			sourceKey: "/captures/A/parent/worker.jsonl", primary: "A/parent/worker.jsonl",
			reference: "/moved/project/parent.jsonl", other: "A/parent.jsonl",
			want: "omp:structural-header", rel: parser.RelSubagent,
		},
		{
			name: "Pi Windows reference folds onto a different file", agent: parser.AgentPi,
			sourceKey: `C:\captures\project\child.jsonl`, primary: "project/child.jsonl",
			reference: `C:\captures\sibling\PARENT.jsonl`, other: "sibling/parent.jsonl",
			omitted: true, want: "pi:PARENT", rel: parser.RelFork,
		},
		{
			name: "Pi Windows verified case alias", agent: parser.AgentPi,
			sourceKey: `C:\captures\project\child.jsonl`, primary: "project/child.jsonl",
			reference: `C:\captures\sibling\PARENT.jsonl`, other: "sibling/parent.jsonl",
			want: "pi:structural-header", rel: parser.RelFork,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest, objects := hostedCaseManifest(t, tc.agent, tc.sourceKey, map[string]string{
				tc.primary: `{"type":"session","id":"child","parentSession":` + strconv.Quote(tc.reference) + "}\n",
				tc.other:   structural + "\n",
			})
			if tc.omitted {
				manifest = withParentOmitted(t, manifest)
			}
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			assert.Equal(t, tc.want, got.ParentSessionID)
			assert.Equal(t, tc.rel, got.RelationshipType)
		})
	}
}

// A readable parent candidate that capture cannot record beside the entries it
// already holds ends the lineage lookup, and the child still uploads. A
// candidate whose directory differs from the child's only by letter case would
// merge with it on a case-insensitive server and stay apart on a
// case-sensitive one. A sibling whose name differs from the child's only by
// letter case exists only on a case-sensitive client and cannot share a
// manifest with it. Capturing a lower-priority candidate instead would hand
// replay a parent local parsing never chose, so replay rebuilds the uploaded
// plan and keeps the reference's filename identity on every server.
func TestProviderParserHostedUnrecordableParentEndsLookup(t *testing.T) {
	const parentBody = `{"type":"session","id":"parent-header"}`
	for _, tc := range []struct {
		name             string
		agent            parser.AgentType
		child, reference string
		// files are written after the child, in order.
		files         [][2]string
		caseSensitive bool
		// entries lists the captured manifest paths when capture keeps more
		// than the child.
		entries []string
		want    string // hosted parent without the provider prefix
		rel     parser.RelationshipType
	}{
		{
			name: "Pi parent directory differs by case", agent: parser.AgentPi,
			child: "A/x/child.jsonl", reference: "a/parent.jsonl",
			files: [][2]string{{"a/parent.jsonl", parentBody}}, want: "parent", rel: parser.RelFork,
		},
		{
			name: "OMP parent directory differs by case", agent: parser.AgentOMP,
			child: "A/child.jsonl", reference: "a/parent.jsonl",
			files: [][2]string{{"a/parent.jsonl", parentBody}},
		},
		{
			// OMP captures the structural parent before the explicit one. The
			// dropped explicit parent must not fall back to that unrelated file,
			// whose path differs from the reference only by letter case.
			name: "OMP explicit parent directory differs by case from the structural parent", agent: parser.AgentOMP,
			child: "A/parent/worker.jsonl", reference: "a/parent.jsonl",
			files: [][2]string{
				{"a/parent.jsonl", parentBody},
				{"A/parent.jsonl", `{"type":"session","id":"unrelated"}`},
			},
			caseSensitive: true, entries: []string{"A/parent/worker.jsonl", "A/parent.jsonl"}, rel: parser.RelSubagent,
		},
		{
			name: "Pi sibling differs from the child by case", agent: parser.AgentPi,
			child: "project/child.jsonl", reference: "other/CHILD.jsonl",
			files: [][2]string{
				{"project/CHILD.jsonl", `{"type":"session","id":"sibling-header"}`},
				{"other/CHILD.jsonl", parentBody},
			},
			caseSensitive: true, want: "CHILD", rel: parser.RelFork,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			child := filepath.Join(root, filepath.FromSlash(tc.child))
			reference := filepath.Join(root, filepath.FromSlash(tc.reference))
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			if tc.caseSensitive {
				if _, err := os.Stat(filepath.Join(filepath.Dir(child), strings.ToUpper(filepath.Base(child)))); err == nil {
					t.Skip("requires a case-sensitive filesystem")
				}
			}
			for _, file := range tc.files {
				writePiDeriveFixture(t, filepath.Join(root, filepath.FromSlash(file[0])), file[1]+"\n")
			}
			provider, ok := parser.NewProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, tc.agent, provider, sources[0])
			var paths []string
			for _, entry := range manifest.Manifest.Entries {
				paths = append(paths, entry.Path)
			}
			wantPaths := tc.entries
			if wantPaths == nil {
				wantPaths = []string{tc.child}
			}
			assert.ElementsMatch(t, wantPaths, paths)
			assert.True(t, manifest.Manifest.ParentOmitted, "capture records the parent it could not ship")
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			want := ""
			if tc.want != "" {
				want = provider.Definition().IDPrefix + tc.want
			}
			assert.Equal(t, want, got.ParentSessionID)
			assert.Equal(t, tc.rel, got.RelationshipType)
		})
	}
}

// Capture marks a parent omitted exactly when the parent file local parsing
// selects is not among the captured entries, whatever kept it out. A collision
// on another dependency leaves a captured parent's identity intact, while an
// OMP explicit parent outside the configured root is omitted, so replay cannot
// substitute the structural parent for it. A reference to a file that no
// longer exists still falls back to the structural parent local parsing picks,
// and that parent is captured. Paths prefixed "outside/" live beside the root.
func TestProviderParserHostedParentOmissionFollowsLocalSelection(t *testing.T) {
	for _, tc := range []struct {
		name             string
		agent            parser.AgentType
		child, reference string
		files            [][2]string // written after the child, in order
		caseSensitive    bool
		entries          []string
		omitted          bool
		want             string // hosted parent without the provider prefix
		rel              parser.RelationshipType
	}{
		{
			name: "Pi delegated child keeps its explicit parent beside a case-distinct structural parent", agent: parser.AgentPi,
			child: "project/parent/task/run-0/session.jsonl", reference: "project/Parent.jsonl",
			files: [][2]string{
				{"project/Parent.jsonl", `{"type":"session","id":"explicit-parent"}`},
				{"project/parent.jsonl", `{"type":"session","id":"structural-parent"}`},
			},
			caseSensitive: true,
			entries:       []string{"project/parent/task/run-0/session.jsonl", "project/Parent.jsonl"},
			want:          "explicit-parent", rel: parser.RelFork,
		},
		{
			name: "OMO delegated child keeps its explicit parent beside a case-distinct structural parent", agent: parser.AgentOMO,
			child: "project/parent/task/run-0/session.jsonl", reference: "project/Parent.jsonl",
			files: [][2]string{
				{"project/Parent.jsonl", `{"type":"session","id":"explicit-parent"}`},
				{"project/parent.jsonl", `{"type":"session","id":"structural-parent"}`},
			},
			caseSensitive: true,
			entries:       []string{"project/parent/task/run-0/session.jsonl", "project/Parent.jsonl"},
			want:          "explicit-parent", rel: parser.RelFork,
		},
		{
			name: "OMP explicit parent outside the configured root", agent: parser.AgentOMP,
			child: "A/parent/worker.jsonl", reference: "outside/parent.jsonl",
			files: [][2]string{
				{"outside/parent.jsonl", `{"type":"session","id":"outside-parent"}`},
				{"A/parent.jsonl", `{"type":"session","id":"structural-parent"}`},
			},
			entries: []string{"A/parent/worker.jsonl", "A/parent.jsonl"},
			omitted: true, rel: parser.RelSubagent,
		},
		{
			name: "OMP missing reference falls back to the captured structural parent", agent: parser.AgentOMP,
			child: "A/parent/worker.jsonl", reference: "outside/parent.jsonl",
			files: [][2]string{
				{"A/parent.jsonl", `{"type":"session","id":"structural-parent"}`},
			},
			entries: []string{"A/parent/worker.jsonl", "A/parent.jsonl"},
			want:    "structural-parent", rel: parser.RelSubagent,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "root")
			locate := func(name string) string {
				if rest, ok := strings.CutPrefix(name, "outside/"); ok {
					return filepath.Join(base, "outside", filepath.FromSlash(rest))
				}
				return filepath.Join(root, filepath.FromSlash(name))
			}
			child := locate(tc.child)
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(locate(tc.reference))+"}\n")
			if tc.caseSensitive {
				if _, err := os.Stat(filepath.Join(filepath.Dir(child), strings.ToUpper(filepath.Base(child)))); err == nil {
					t.Skip("requires a case-sensitive filesystem")
				}
			}
			for _, file := range tc.files {
				writePiDeriveFixture(t, locate(file[0]), file[1]+"\n")
			}
			provider, ok := parser.NewProvider(tc.agent, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
			require.NoError(t, err)
			require.Len(t, sources, 1)
			manifest, objects := manifestFromCapturePlan(t, tc.agent, provider, sources[0])
			var paths []string
			for _, entry := range manifest.Manifest.Entries {
				paths = append(paths, entry.Path)
			}
			assert.ElementsMatch(t, tc.entries, paths)
			assert.Equal(t, tc.omitted, manifest.Manifest.ParentOmitted)
			require.NoError(t, os.RemoveAll(base))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			want := ""
			if tc.want != "" {
				want = provider.Definition().IDPrefix + tc.want
			}
			assert.Equal(t, want, got.ParentSessionID)
			assert.Equal(t, tc.rel, got.RelationshipType)
		})
	}
}

// A client's filesystem decides what capture ships for a reference that
// differs from the structural parent only by letter case, and replay cannot ask
// that filesystem again. Local parsing keeps what the client could verify.
// Replay reaches the identity the manifest can prove, which for OMP is no
// parent: its shipped structural entry is ambiguous between a verified alias and
// a missing file. Windows client keys fold case in stable-path resolution, so a
// verified case-only alias there keeps its resolvable local identity. A
// case-sensitive client may hold only the explicitly spelled parent, whose
// entries match what a verified case-only alias would need under that spelling,
// so replay keeps resolving the exact reference without a structural parent.
// Only the rows marked replay run hosted derivation: the manifest-level replay
// tests own the other rows' stored-reference inputs, so those rows check only
// what a real filesystem makes local parsing resolve. The OMP header-less alias
// row and the Pi and OMO missing-reference rows have no parser-layer owner,
// because their outcome depends on how the host filesystem spells the
// reference. The OMP missing-reference outcome is owned by the lineage table in
// TestPiProviderOMPStructuralLineageHonorsExplicitParents.
func TestProviderParserHostedCaseReferenceClientRoundTrip(t *testing.T) {
	const withHeader = `{"type":"session","id":"parent-header"}`
	const headerless = `{"type":"session"}`
	const (
		structuralOnly = "structural" // parent.jsonl holds the body; the reference spells it with other case
		hardLink       = "hard link"  // Parent.jsonl and parent.jsonl are two entries for one file
		explicitOnly   = "explicit"   // only Parent.jsonl exists, so it needs a case-sensitive filesystem
		absent         = "absent"     // the reference names parent.jsonl, which does not exist
	)
	for _, tc := range []struct {
		name          string
		agent         parser.AgentType
		parent        string
		layout        string
		insensitive   bool // the client filesystem folds case
		local, hosted string
		rel           parser.RelationshipType // local and hosted relationship
		replay        bool                    // also derive the captured manifest and compare the hosted identity
	}{
		{"OMP case-insensitive alias with header ID", parser.AgentOMP, withHeader, structuralOnly, true, "omp:parent-header", "", parser.RelSubagent, true},
		{"OMP case-insensitive alias without header ID", parser.AgentOMP, headerless, structuralOnly, true, "omp:Parent", "", parser.RelSubagent, false},
		{"OMP case-colliding hard links", parser.AgentOMP, headerless, hardLink, false, "omp:Parent", "", parser.RelSubagent, true},
		{"Pi missing reference", parser.AgentPi, withHeader, structuralOnly, false, "pi:Parent", "", parser.RelSubagent, false},
		{"OMO missing reference", parser.AgentOMO, withHeader, structuralOnly, false, "omo:Parent", "", parser.RelSubagent, false},
		{"OMP explicit parent only", parser.AgentOMP, headerless, explicitOnly, false, "omp:Parent", "omp:Parent", "", true},
		{"Pi case-distinct parent is a fork, not a subagent", parser.AgentPi, withHeader, explicitOnly, false, "pi:parent-header", "pi:parent-header", parser.RelFork, true},
		{"Pi missing parent is a fork, not a subagent", parser.AgentPi, "", absent, false, "pi:parent", "pi:parent", parser.RelFork, true},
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
			switch tc.layout {
			case hardLink:
				writePiDeriveFixture(t, reference, tc.parent+"\n")
				if err := os.Link(reference, structural); err != nil {
					t.Skip("requires case-sensitive paths and hard-link support")
				}
			case explicitOnly:
				writePiDeriveFixture(t, reference, tc.parent+"\n")
				if _, err := os.Stat(structural); err == nil {
					t.Skip("requires a case-sensitive filesystem")
				}
			case absent:
				reference = structural
			default:
				writePiDeriveFixture(t, structural, tc.parent+"\n")
			}
			writePiDeriveFixture(t, child, `{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
			if tc.layout == structuralOnly {
				structuralInfo, err := os.Stat(structural)
				require.NoError(t, err)
				referenceInfo, referenceErr := os.Stat(reference)
				aliased := referenceErr == nil && os.SameFile(structuralInfo, referenceInfo)
				if aliased != tc.insensitive {
					t.Skipf("requires a filesystem with case-insensitive=%v", tc.insensitive)
				}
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
			assert.Equal(t, tc.rel, localSession.RelationshipType)
			if !tc.replay {
				return
			}

			manifest, objects := manifestFromCapturePlan(t, tc.agent, provider, sources[0])
			assert.False(t, manifest.Manifest.ParentOmitted, "a case spelling of a captured file omits no parent")
			require.NoError(t, os.RemoveAll(root))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			got := hosted.Outcome.Results[0].Result.Session
			wantHosted := tc.hosted
			if runtime.GOOS == "windows" && tc.insensitive {
				wantHosted = tc.local
			}
			assert.Equal(t, wantHosted, got.ParentSessionID)
			assert.Equal(t, tc.rel, got.RelationshipType)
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

// hostedParentThroughRootAlias captures and replays a child whose parentSession
// is spelled through an alternate spelling of the configured root, and returns
// the hosted parent ID and the capture plan. An empty reference writes a
// standalone child.
func hostedParentThroughRootAlias(t *testing.T, agent parser.AgentType, root, child, reference string) (string, parser.RawCapturePlan) {
	t.Helper()
	body := `{"type":"session","id":"child"`
	if reference != "" {
		body += `,"parentSession":` + strconv.Quote(reference)
	}
	writePiDeriveFixture(t, child, body+"}\n")
	provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.RawCaptureSourcesForChangedPath(t.Context(), provider, parser.ChangedPathRequest{Path: child})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	manifest, objects := manifestFromPlan(t, agent, plan)
	hosted := derivePiManifest(t, manifest, objects)
	require.Len(t, hosted.Outcome.Results, 1)
	return hosted.Outcome.Results[0].Result.Session.ParentSessionID, plan
}

// A parent reference can spell the configured root through a symlink or, on a
// case-insensitive filesystem, by case alone. Capture registers the alternate
// spelling as a root alias, and replay resolves the reference through it.
func TestProviderParserHostedPiRootAliasResolution(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		configured := filepath.Join(t.TempDir(), "sessions")
		if err := os.Symlink(root, configured); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		third := filepath.Join(t.TempDir(), "alternate")
		if err := os.Symlink(root, third); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		// An internal symlink makes the file's physical path differ from the
		// spelling the reference uses, in name and in depth. Replay resolves
		// the spelling, so the entry takes that name and holds the physical
		// bytes.
		writePiDeriveFixture(t, filepath.Join(root, "realdir", "dir.jsonl"), "{\"type\":\"session\",\"id\":\"dir-header\"}\n")
		writePiDeriveFixture(t, filepath.Join(root, "real", "deep", "file.jsonl"), "{\"type\":\"session\",\"id\":\"file-header\"}\n")
		if err := os.Symlink(filepath.Join(root, "realdir"), filepath.Join(root, "linkdir")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		if err := os.Symlink(filepath.Join(root, "real", "deep", "file.jsonl"), filepath.Join(root, "alias.jsonl")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		for _, tc := range []struct {
			name      string
			reference string
			parent    string
			// entry and local name the captured parent entry and its bytes.
			entry, local string
		}{
			{"standalone", "", "", "", ""},
			{"configured parent", filepath.Join(configured, "parents", "parent.jsonl"), "pi:parent-header", "", ""},
			{"alternate parent", filepath.Join(root, "parents", "parent.jsonl"), "pi:parent-header", "", ""},
			{"third spelling", filepath.Join(third, "parents", "parent.jsonl"), "pi:parent-header", "", ""},
			{"internal directory link", filepath.Join(root, "linkdir", "dir.jsonl"), "pi:dir-header", "linkdir/dir.jsonl", "realdir/dir.jsonl"},
			{"internal file link", filepath.Join(root, "alias.jsonl"), "pi:file-header", "alias.jsonl", "real/deep/file.jsonl"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				writePiDeriveFixture(t, filepath.Join(root, "parents", "parent.jsonl"), "{\"type\":\"session\",\"id\":\"parent-header\"}\n")
				got, plan := hostedParentThroughRootAlias(t, parser.AgentPi, configured, filepath.Join(configured, "project", "child.jsonl"), tc.reference)
				assert.Equal(t, tc.parent, got)
				if tc.entry == "" {
					return
				}
				// Only the alternate spelling that replay needs is carried.
				assert.Equal(t, []string{filepath.Clean(root)}, plan.RootAliases)
				var local string
				for _, entry := range plan.Entries {
					if entry.Path == tc.entry {
						local = entry.LocalPath
					}
				}
				want, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(tc.local)))
				require.NoError(t, err)
				assert.Equal(t, want, local)
			})
		}
	})

	t.Run("case-only", func(t *testing.T) {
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
		if err := os.Symlink(filepath.Join(root, "other"), filepath.Join(root, "linked")); err != nil {
			t.Skipf("symlink not supported: %v", err)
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
			{"internal link", parser.AgentPi, "project/child.jsonl", filepath.Join(alternate, "linked", "needed.jsonl"), "pi:parent-header"},
			{"structural parent already captured", parser.AgentOMP, "project/parent/worker.jsonl", filepath.Join(alternate, "project", "parent.jsonl"), "omp:structural-header"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, _ := hostedParentThroughRootAlias(t, tc.agent, root, filepath.Join(root, filepath.FromSlash(tc.child)), tc.reference)
				assert.Equal(t, tc.parent, got)
			})
		}
	})
}

func TestClientSourceRootFilesystemRoots(t *testing.T) {
	for _, tc := range []struct {
		source    string
		root      string
		separator string
	}{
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

// A "link/.." parent reference passes through an in-root directory symlink and
// then "..". The filesystem resolves that spelling through the link, so local
// parsing reads one file, while a lexical clean names another. Capture must
// carry the file local parsing read under the lexical name replay resolves,
// with or without an unrelated file at the lexical name.
//
// The lexical name can also be the structural parent of a delegated Pi/OMO
// run, and replay derives the delegated relationship from an entry at that
// name. Capture must not claim that name for any other file. When it would, the
// reference and the conflicting structural dependency are both omitted and
// hosted falls back to filename identity instead of inventing or misbinding the
// relationship. A same-file spelling and a nonstructural reference still match
// local exactly. OMP reads its structural parent first and never reaches this
// conflict, so its rows are the nonstructural controls.
func TestProviderParserHostedSymlinkDotDotParent(t *testing.T) {
	// Win32 path APIs may clean ".." before traversing a link, so the physical
	// resolution this test pins is POSIX behavior.
	if runtime.GOOS == "windows" {
		t.Skip("Windows may clean .. lexically before following a symlink")
	}
	const structural = "proj/parent.jsonl"
	runFor := func(agent parser.AgentType) string {
		if agent == parser.AgentOMP {
			return "proj/parent/worker.jsonl"
		}
		return "proj/parent/runA/run-0/session.jsonl"
	}
	structuralBody := func(id string) string { return `{"type":"session","id":"` + id + `"}` + "\n" }
	delegated := []parser.AgentType{parser.AgentPi, parser.AgentOMO}
	for _, tc := range []struct {
		name   string
		agents []parser.AgentType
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
		// decoy writes an unrelated file at the lexical spelling proj/<reference>.
		decoy bool
		// aliasRoot configures the root through a symlink while the reference
		// spells the real root, so a captured reference needs a root alias.
		aliasRoot bool
		// wantAlias is whether that alias is carried: only a parent that replay
		// needs through it may register one.
		wantAlias bool
		// wantEntries names the captured manifest entries: "run", "structural"
		// and "reference" stand for the child, proj/parent.jsonl and
		// proj/<reference>.
		wantEntries []string
		wantParent  string // "" for no hosted parent
		wantRel     parser.RelationshipType
		// wantLocal, when set, is the parent local parsing must name, and
		// wantLocalRel its relationship when set.
		wantLocal    string
		wantLocalRel parser.RelationshipType
	}{
		{
			name: "missing structural parent", agents: delegated, reference: "parent.jsonl",
			wantEntries: []string{"run"},
			wantParent:  "parent", wantRel: parser.RelFork,
		},
		{
			// The guard compares files, not headers: a weaker guard that only
			// treats a valid session header as a conflict would capture the
			// explicit file under the structural name here.
			name: "structural parent without a session header", agents: delegated, reference: "parent.jsonl",
			structuralBody: "not a session\n",
			wantEntries:    []string{"run"},
			wantParent:     "parent", wantRel: parser.RelFork,
		},
		{
			// Neither file may take the other's identity or name.
			name: "distinct readable structural parent", agents: delegated, reference: "parent.jsonl",
			structuralBody: structuralBody("structural"),
			wantEntries:    []string{"run"},
			wantParent:     "parent", wantRel: parser.RelFork,
		},
		{
			name: "same file as the structural parent", agents: delegated, reference: "parent.jsonl",
			structuralBody: structuralBody("same"), sameFile: true,
			wantEntries: []string{"structural", "run"},
			wantParent:  "same", wantRel: parser.RelSubagent,
		},
		{
			// Local keeps the structural subagent relation on the filename
			// identity. Capturing the structural file would let replay bind the
			// missing reference to its header id.
			name: "missing explicit physical target", agents: delegated, reference: "parent.jsonl",
			structuralBody:  structuralBody("structural"),
			missingExplicit: true,
			wantEntries:     []string{"run"},
			wantParent:      "parent", wantRel: parser.RelFork,
			wantLocal: "parent", wantLocalRel: parser.RelSubagent,
		},
		{
			// The spelling's physical path differs from its lexical one, yet it
			// is the structural parent's own file, so replay may use it.
			name: "alternate root same file as the structural parent", agents: delegated, reference: "parent.jsonl",
			structuralBody: structuralBody("same"), sameFile: true, aliasRoot: true, wantAlias: true,
			wantEntries: []string{"structural", "run"},
			wantParent:  "same", wantRel: parser.RelSubagent,
		},
		{
			// An alternate-root spelling is not covered by the configured-root
			// conflict guard. Only the same-file check keeps the decoy from
			// claiming the structural name, so the structural entry keeps its
			// own file and no alias is registered for the decoy.
			name: "alternate root distinct readable structural parent", agents: delegated, reference: "parent.jsonl",
			structuralBody: structuralBody("structural"), aliasRoot: true,
			wantEntries: []string{"structural", "run"},
			wantParent:  "parent", wantRel: parser.RelSubagent,
		},
		{
			// OMP reads its structural parent first, so the same decoy stays off
			// the wire on that path too. Local parsing selects that explicit
			// file, which capture did not ship, so the manifest marks the parent
			// omitted and replay does not substitute the structural parent.
			name: "alternate root decoy", agents: []parser.AgentType{parser.AgentOMP}, reference: "parent.jsonl",
			structuralBody: structuralBody("structural"), aliasRoot: true,
			wantEntries: []string{"structural", "run"},
			wantParent:  "", wantRel: parser.RelSubagent,
			wantLocal: "explicit",
		},
		{
			name: "nonstructural reference", agents: []parser.AgentType{parser.AgentPi, parser.AgentOMO, parser.AgentOMP}, reference: "other.jsonl",
			structuralBody: structuralBody("structural"),
			wantEntries:    []string{"reference", "structural", "run"},
			wantParent:     "explicit", wantRel: parser.RelSubagent,
			wantLocal: "explicit",
		},
		{
			// The lexical decoy is never captured: the entry named after the
			// reference carries the file local parsing read through the link.
			name: "nonstructural reference with a lexical decoy", agents: []parser.AgentType{parser.AgentPi, parser.AgentOMP}, reference: "other.jsonl",
			structuralBody: structuralBody("structural"), decoy: true,
			wantEntries: []string{"reference", "structural", "run"},
			wantParent:  "explicit", wantRel: parser.RelSubagent,
			wantLocal: "explicit",
		},
	} {
		for _, agent := range tc.agents {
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
					writePiDeriveFixture(t, physical, structuralBody("explicit"))
				}
				if tc.decoy {
					writePiDeriveFixture(t, filepath.Join(dir, tc.reference), structuralBody("lexical-decoy"))
				}
				// The reference is built by hand because filepath.Join would clean it.
				reference := dir + "/link/../" + tc.reference
				if !tc.missingExplicit {
					// Prove this host resolves the raw spelling through the link
					// before asserting what local parsing and capture do with it.
					rawInfo, err := os.Stat(reference)
					require.NoError(t, err)
					physicalInfo, err := os.Stat(physical)
					require.NoError(t, err)
					if !os.SameFile(rawInfo, physicalInfo) {
						t.Skip("host does not resolve .. through the symlink")
					}
				}
				run := runFor(agent)
				child := filepath.Join(root, filepath.FromSlash(run))
				writePiDeriveFixture(t, child,
					`{"type":"session","id":"child","parentSession":`+strconv.Quote(reference)+"}\n")
				configured := root
				if tc.aliasRoot {
					configured = filepath.Join(t.TempDir(), "sessions")
					if err := os.Symlink(root, configured); err != nil {
						t.Skipf("symlink not supported: %v", err)
					}
					child = filepath.Join(configured, filepath.FromSlash(run))
				}
				provider, ok := parser.NewProvider(agent, parser.ProviderConfig{Roots: []string{configured}, Machine: "collector"})
				require.True(t, ok)
				sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: child})
				require.NoError(t, err)
				require.Len(t, sources, 1)
				prefix := provider.Definition().IDPrefix
				if tc.wantLocal != "" {
					local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: sources[0]})
					require.NoError(t, err)
					require.Len(t, local.Results, 1)
					assert.Equal(t, prefix+tc.wantLocal, local.Results[0].Result.Session.ParentSessionID)
					if tc.wantLocalRel != "" {
						assert.Equal(t, tc.wantLocalRel, local.Results[0].Result.Session.RelationshipType)
					}
				}

				plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])
				require.NoError(t, err)
				require.True(t, supported)
				var wantAliases []string
				if tc.wantAlias {
					wantAliases = []string{root}
				}
				assert.ElementsMatch(t, wantAliases, plan.RootAliases)
				manifest, objects := manifestFromPlan(t, agent, plan)
				var captured, wantEntries []string
				for _, entry := range manifest.Manifest.Entries {
					captured = append(captured, entry.Path)
				}
				for _, entry := range tc.wantEntries {
					wantEntries = append(wantEntries, map[string]string{
						"run": run, "structural": structural, "reference": "proj/" + tc.reference,
					}[entry])
				}
				assert.ElementsMatch(t, wantEntries, captured)
				require.NoError(t, os.RemoveAll(root))
				hosted := derivePiManifest(t, manifest, objects)
				require.Len(t, hosted.Outcome.Results, 1)
				got := hosted.Outcome.Results[0].Result.Session
				wantParent := ""
				if tc.wantParent != "" {
					wantParent = prefix + tc.wantParent
				}
				assert.Equal(t, wantParent, got.ParentSessionID)
				assert.Equal(t, tc.wantRel, got.RelationshipType)
			})
		}
	}
}
