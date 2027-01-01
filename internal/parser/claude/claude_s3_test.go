package claude

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestDiscoverClaudeS3FoldsToolResultMetadata(t *testing.T) {
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })

	sessionMtime := time.Unix(100, 0)
	sidecarMtime := time.Unix(200, 0)
	parser.ListS3Objects = func(root string) ([]parser.S3Object, error) {
		require.Equal(t, "s3://bucket/laptop/raw/claude", root)
		return []parser.S3Object{
			{
				URI: "s3://bucket/laptop/raw/claude/" +
					"proj/session.jsonl",
				Size:         11,
				LastModified: sessionMtime,
				Fingerprint:  "s3-meta:session",
			},
			{
				URI: "s3://bucket/laptop/raw/claude/" +
					"proj/session/tool-results/out.txt",
				Size:         22,
				LastModified: sidecarMtime,
				Fingerprint:  "s3-meta:sidecar",
			},
		}, nil
	}

	got := ClaudeProjectSessionFiles("s3://bucket/laptop/raw/claude")
	require.Len(t, got, 1)
	assert.Equal(t,
		"s3://bucket/laptop/raw/claude/proj/session.jsonl",
		got[0].Path,
	)
	assert.Equal(t, int64(33), got[0].SourceSize)
	assert.Equal(t, sidecarMtime.UnixNano(), got[0].SourceMtime)
	assert.Contains(t, got[0].SourceFingerprint, "session")
	assert.Contains(t, got[0].SourceFingerprint, "sidecar")
}

func TestDiscoverClaudeS3RequiresSubagentsUnderParentSession(t *testing.T) {
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })

	mtime := time.Unix(100, 0)
	parser.ListS3Objects = func(root string) ([]parser.S3Object, error) {
		require.Equal(t, "s3://bucket/laptop/raw/claude", root)
		return []parser.S3Object{
			{
				URI: "s3://bucket/laptop/raw/claude/" +
					"proj/subagents/agent-orphan.jsonl",
				Size:         11,
				LastModified: mtime,
			},
			{
				URI: "s3://bucket/laptop/raw/claude/" +
					"proj/parent-session/subagents/workflows/wf-1/agent-good.jsonl",
				Size:         22,
				LastModified: mtime,
			},
		}, nil
	}

	got := ClaudeProjectSessionFiles("s3://bucket/laptop/raw/claude")

	require.Len(t, got, 1)
	assert.Equal(
		t,
		"s3://bucket/laptop/raw/claude/"+
			"proj/parent-session/subagents/workflows/wf-1/agent-good.jsonl",
		got[0].Path,
	)
}

// TestClaudeSubagentTranscriptPathsS3 covers the S3 branch of the on-demand
// subagent enumeration behind `session usage`: an s3:// Claude session lists
// its subagents/ prefix instead of walking a local directory, so delegated
// spend from S3-sourced sessions is refreshed like local spend.
func TestClaudeSubagentTranscriptPathsS3(t *testing.T) {
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })

	const root = "s3://bucket/laptop/raw/claude"
	sessionPath := root + "/-home-proj/sess-1.jsonl"
	tests := []struct {
		name       string
		path       string
		list       func(t *testing.T, prefix string) ([]parser.S3Object, error)
		want       []string
		wantListed bool
	}{
		{
			name: "lists the session's subagents prefix and flat 2.0 siblings",
			path: sessionPath,
			list: func(t *testing.T, prefix string) ([]parser.S3Object, error) {
				t.Helper()

				assert.Equal(t, root+"/-home-proj", prefix)
				return []parser.S3Object{
					{URI: root + "/-home-proj/sess-1.jsonl"},
					{URI: root + "/-home-proj/agent-flat.jsonl"},
					{URI: root + "/-home-proj/agent-flat.meta.json"},
					{URI: root + "/-home-proj/sess-1/subagents/agent-b.jsonl"},
					{URI: root + "/-home-proj/sess-1/subagents/agent-b.meta.json"},
					{URI: root + "/-home-proj/sess-1/subagents/notes.jsonl"},
					{URI: root + "/-home-proj/sess-1/subagents/workflows/wf-1/agent-a.jsonl"},
					{URI: root + "/-home-proj/sess-2/subagents/agent-other.jsonl"},
				}, nil
			},
			want: []string{
				root + "/-home-proj/agent-flat.jsonl",
				root + "/-home-proj/sess-1/subagents/agent-b.jsonl",
				root + "/-home-proj/sess-1/subagents/workflows/wf-1/agent-a.jsonl",
			},
			wantListed: true,
		},
		{
			name: "a subagent lists the enclosing root tree",
			path: root + "/-home-proj/sess-1/subagents/agent-b.jsonl",
			list: func(t *testing.T, prefix string) ([]parser.S3Object, error) {
				t.Helper()

				assert.Equal(t,
					root+"/-home-proj/sess-1/subagents", prefix)
				return []parser.S3Object{
					{URI: root + "/-home-proj/sess-1/subagents/agent-b.jsonl"},
					{URI: root + "/-home-proj/sess-1/subagents/workflows/wf-1/agent-a.jsonl"},
				}, nil
			},
			want: []string{
				root + "/-home-proj/sess-1/subagents/workflows/wf-1/agent-a.jsonl",
			},
			wantListed: true,
		},
		{
			name: "a listing error reads as no subagents",
			path: sessionPath,
			list: func(_ *testing.T, _ string) ([]parser.S3Object, error) {
				return nil, errors.New("store unavailable")
			},
			wantListed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listed := false
			parser.ListS3Objects = func(prefix string) ([]parser.S3Object, error) {
				listed = true
				require.NotNil(t, tt.list,
					"unexpected S3 listing for %s", tt.path)
				return tt.list(t, prefix)
			}
			got := ClaudeSubagentTranscriptPaths(tt.path)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantListed, listed)
		})
	}
}

func TestDiscoverAndStatClaudeS3FoldsSubagentMeta(t *testing.T) {
	oldList := parser.ListS3Objects
	oldStat := parser.StatS3ObjectFunc
	t.Cleanup(func() {
		parser.ListS3Objects = oldList
		parser.StatS3ObjectFunc = oldStat
	})

	sessionMtime := time.Unix(100, 0)
	metaMtime := time.Unix(250, 0)
	subURI := "s3://bucket/laptop/raw/claude/proj/parent-1/subagents/agent-a1.jsonl"
	metaURI := "s3://bucket/laptop/raw/claude/proj/parent-1/subagents/agent-a1.meta.json"
	topURI := "s3://bucket/laptop/raw/claude/proj/parent-1.jsonl"
	topMetaURI := "s3://bucket/laptop/raw/claude/proj/parent-1.meta.json"

	parser.ListS3Objects = func(root string) ([]parser.S3Object, error) {
		if root == "s3://bucket/laptop/raw/claude" {
			return []parser.S3Object{
				{URI: topURI, Size: 10, LastModified: sessionMtime, Fingerprint: "s3-meta:top"},
				{URI: topMetaURI, Size: 99, LastModified: metaMtime, Fingerprint: "s3-meta:topmeta"},
				{URI: subURI, Size: 20, LastModified: sessionMtime, Fingerprint: "s3-meta:sub"},
				{URI: metaURI, Size: 30, LastModified: metaMtime, Fingerprint: "s3-meta:submeta"},
			}, nil
		}
		return nil, nil
	}
	parser.StatS3ObjectFunc = func(uri string) (parser.S3Object, error) {
		switch uri {
		case subURI:
			return parser.S3Object{URI: subURI, Size: 20, LastModified: sessionMtime, Fingerprint: "s3-meta:sub"}, nil
		case metaURI:
			return parser.S3Object{URI: metaURI, Size: 30, LastModified: metaMtime, Fingerprint: "s3-meta:submeta"}, nil
		default:
			return parser.S3Object{}, errors.New("not found")
		}
	}

	got := ClaudeProjectSessionFiles("s3://bucket/laptop/raw/claude")
	require.Len(t, got, 2)
	byPath := map[string]parser.DiscoveredFile{}
	for _, f := range got {
		byPath[f.Path] = f
	}
	assert.Equal(t, int64(10), byPath[topURI].SourceSize, "top-level session must ignore sibling .meta.json")
	assert.Equal(t, int64(50), byPath[subURI].SourceSize)
	assert.Equal(t, metaMtime.UnixNano(), byPath[subURI].SourceMtime)
	assert.Contains(t, byPath[subURI].SourceFingerprint, "submeta")

	statted, err := StatClaudeS3Session(subURI)
	require.NoError(t, err)
	assert.Equal(t, int64(50), statted.Size)
	assert.Equal(t, metaMtime, statted.LastModified)
	assert.Contains(t, statted.Fingerprint, "submeta")
}

func BenchmarkClaudeS3SidecarMatching(b *testing.B) {
	const root = "s3://bucket/laptop/raw/claude"
	for _, count := range []int{10000, 100000} {
		for _, mixed := range []bool{false, true} {
			b.Run(fmt.Sprintf("objects=%d/mixed=%t", count, mixed), func(b *testing.B) {
				objects := make([]parser.S3Object, 0, count)
				for i := 0; len(objects) < count; i++ {
					base := fmt.Sprintf("%s/proj/session-%06d", root, i)
					objects = append(objects, parser.S3Object{URI: base + ".jsonl", Size: 10})
					if mixed && i%5 == 0 && len(objects) < count {
						if i%10 == 0 {
							objects = append(objects, parser.S3Object{URI: base + "/tool-results/out.txt", Size: 2})
						} else if len(objects)+1 < count {
							subagent := base + "/subagents/agent-one"
							objects = append(objects, parser.S3Object{URI: subagent + ".jsonl", Size: 10}, parser.S3Object{URI: subagent + ".meta.json", Size: 2})
						}
					}
				}
				oldList := parser.ListS3Objects
				parser.ListS3Objects = func(string) ([]parser.S3Object, error) { return objects, nil }
				b.Cleanup(func() { parser.ListS3Objects = oldList })
				b.ResetTimer()
				for b.Loop() {
					_, _ = parser.S3PrefixScan(root, ClaudeS3Scanner())
				}
			})
		}
	}
}

func linearClaudeSidecars(uri string, all []parser.S3Object) []parser.S3Object {
	var result []parser.S3Object
	for _, root := range claudeS3SidecarRoots(uri) {
		prefix := strings.TrimSuffix(root, "/") + "/"
		for _, object := range all {
			if strings.HasPrefix(object.URI, prefix) {
				result = append(result, object)
			}
		}
	}
	if meta, ok := ClaudeS3SubagentMetaURI(uri); ok {
		for _, object := range all {
			if object.URI == meta {
				result = append(result, object)
				break
			}
		}
	}
	return result
}

func TestClaudeS3SidecarMatcherMatchesLinearScan(t *testing.T) {
	const root = "s3://bucket/laptop/raw/claude"
	paths := []string{
		"proj/abc.jsonl", "proj/abc0.jsonl", "proj/abc.meta.json",
		"proj/abc/tool-results/z", "proj/abc/tool-results/a", "proj/abc/tool-results-old/x", "proj/abc/tool-resultsX",
		"proj/abc/subagents/agent-one.jsonl", "proj/abc/subagents/agent-one.meta.json", "proj/abc/subagents/agent-one.meta.json",
		"proj/abc/subagents/agent-one/tool-results/x", "proj/abc/subagents/workflows/wf/agent-two.jsonl",
		"proj/abc/subagents/workflows/wf/agent-two/tool-results/x", "proj/abc0/tool-results/x",
	}
	objects := make([]parser.S3Object, len(paths))
	for i, path := range paths {
		objects[i] = parser.S3Object{URI: root + "/" + path, Size: int64(i + 1), LastModified: time.Unix(int64(i+1), 0), Fingerprint: fmt.Sprintf("value-%d", i)}
	}
	rand.New(rand.NewSource(42)).Shuffle(len(objects), func(i, j int) { objects[i], objects[j] = objects[j], objects[i] })
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })
	changed := slices.Clone(objects[:len(objects)/2])
	changed[0].Size++
	changed[0].Fingerprint = "changed"
	for _, listing := range [][]parser.S3Object{objects, changed} {
		parser.ListS3Objects = func(string) ([]parser.S3Object, error) { return listing, nil }
		original := slices.Clone(listing)
		matcher := claudeS3SidecarMatcher(listing)
		for _, obj := range listing {
			rel, ok := parser.S3RelativePath(root, obj.URI)
			if !ok || !keepClaudeS3Session(rel, strings.Split(rel, "/")) {
				continue
			}
			want, got := linearClaudeSidecars(obj.URI, listing), matcher(obj.URI)
			compare := func(a, b parser.S3Object) int { return strings.Compare(a.URI, b.URI) }
			slices.SortStableFunc(want, compare)
			slices.SortStableFunc(got, compare)
			assert.Equal(t, want, got, obj.URI)
		}
		assert.Equal(t, original, listing)
		scanner := ClaudeS3Scanner()
		got, err := parser.S3PrefixScan(root, scanner)
		require.NoError(t, err)
		scanner.Sidecars = func(all []parser.S3Object) func(string) []parser.S3Object {
			return func(uri string) []parser.S3Object { return linearClaudeSidecars(uri, all) }
		}
		wantFiles, err := parser.S3PrefixScan(root, scanner)
		require.NoError(t, err)
		assert.Equal(t, wantFiles, got)
	}
}
