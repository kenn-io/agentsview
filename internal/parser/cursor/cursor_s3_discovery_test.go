package cursor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestCursorSourceSetDiscoversS3Sessions(t *testing.T) {
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })

	root := "s3://bucket/laptop/raw/cursor"
	jsonlURI := root + "/demo-proj/11111111-1111-4111-8111-111111111111.jsonl"
	txtURI := root + "/demo-proj/22222222-2222-4222-8222-222222222222.txt"
	ignored := root + "/demo-proj/notes.md"
	mtime := time.Unix(100, 0)
	parser.ListS3Objects = func(got string) ([]parser.S3Object, error) {
		require.Equal(t, root, got)
		return []parser.S3Object{
			{
				URI: jsonlURI, Size: 11, LastModified: mtime,
				Fingerprint: "s3-meta:jsonl",
			},
			{
				URI: txtURI, Size: 7, LastModified: mtime,
				Fingerprint: "s3-meta:txt",
			},
			{
				URI: ignored, Size: 3, LastModified: mtime,
				Fingerprint: "s3-meta:md",
			},
		}, nil
	}

	sources, err := newCursorSourceSet([]string{root}).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	byPath := make(map[string]parser.SourceRef, len(sources))
	for _, src := range sources {
		byPath[src.DisplayPath] = src
		assert.Equal(t, parser.AgentCursor, src.Provider)
		assert.Equal(t, "demo-proj", src.ProjectHint)
		s3, ok := src.Opaque.(parser.S3DiscoveredSource)
		require.True(t, ok)
		assert.Equal(t, "laptop", s3.Machine)
		assert.Equal(t, "demo-proj", s3.Project)
	}
	require.Contains(t, byPath, jsonlURI)
	require.Contains(t, byPath, txtURI)
	assert.Equal(t, int64(11), byPath[jsonlURI].Opaque.(parser.S3DiscoveredSource).Size)
	assert.Equal(t, int64(7), byPath[txtURI].Opaque.(parser.S3DiscoveredSource).Size)
}

func TestCursorSourceSetDiscoverEachYieldsS3Sessions(t *testing.T) {
	oldList := parser.ListS3Objects
	t.Cleanup(func() { parser.ListS3Objects = oldList })

	root := "s3://bucket/laptop/raw/cursor"
	sessionURI := root + "/demo-proj/11111111-1111-4111-8111-111111111111.jsonl"
	parser.ListS3Objects = func(string) ([]parser.S3Object, error) {
		return []parser.S3Object{{
			URI:          sessionURI,
			Size:         11,
			LastModified: time.Unix(100, 0),
			Fingerprint:  "s3-meta:jsonl",
		}}, nil
	}

	var got []parser.SourceRef
	err := newCursorSourceSet([]string{root}).DiscoverEach(
		t.Context(),
		func(src parser.SourceRef) error {
			got = append(got, src)
			return nil
		},
	)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, sessionURI, got[0].DisplayPath)
	assert.Equal(t, parser.AgentCursor, got[0].Provider)
}

func TestCursorWatchPlanSkipsS3Roots(t *testing.T) {
	t.Parallel()
	local := t.TempDir()
	plan, err := newCursorSourceSet([]string{
		local,
		"s3://bucket/laptop/raw/cursor",
	}).WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, local, plan.Roots[0].Path)
}

func TestCursorS3ListingFailure(t *testing.T) {
	parsertest.CheckS3ListingFailure(t, parser.AgentCursor, "/proj/11111111-1111-4111-8111-111111111111.jsonl", newTestProvider)
}
