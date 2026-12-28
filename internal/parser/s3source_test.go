package parser

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseS3URI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		uri, bucket, key string
	}{
		{"s3://bucket/a/b.jsonl", "bucket", "a/b.jsonl"},
		{"s3://bucket/", "bucket", ""},
		{"s3://bucket", "bucket", ""},
		{"s3://b/c/d/e.jsonl", "b", "c/d/e.jsonl"},
	}
	for _, c := range cases {
		b, k := parseS3URI(c.uri)
		assert.Equal(t, c.bucket, b, c.uri)
		assert.Equal(t, c.key, k, c.uri)
	}
}

func TestS3MachineFromRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		root, provider, want string
	}{
		{"s3://bkt/harvest/laptop/raw/claude", "claude", "laptop"},
		{"s3://bkt/x/y/coder-gpu1/raw/codex", "codex", "coder-gpu1"},
		{"s3://bkt/archive/raw/laptop/raw/claude", "claude", "laptop"},
		{"s3://bkt/host/raw/qwen", "qwen", "host"}, // generalizes beyond claude/codex
		{"s3://bkt/host/raw/qwen", "codex", ""},    // provider segment must match
		{"s3://bkt/raw/claude", "claude", ""},      // nothing before "raw"
		{"s3://bkt/sessions/claude", "claude", ""}, // no "raw" segment
		{"s3://bkt", "claude", ""},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, S3MachineForProvider(c.root, c.provider), c.root)
	}
}

func TestS3CredentialsIncludeSessionToken(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-key")
	t.Setenv("AWS_SESSION_TOKEN", "session-token")

	got, err := s3Credentials().Retrieve(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "access-key", got.AccessKeyID)
	assert.Equal(t, "secret-key", got.SecretAccessKey)
	assert.Equal(t, "session-token", got.SessionToken)
}

func TestS3ClientRejectsNonLoopbackHTTPEndpoint(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-key")
	t.Setenv("AWS_S3_ENDPOINT", "http://example.com:9000")
	t.Setenv("AGENTSVIEW_ALLOW_INSECURE_S3_ENDPOINT", "")

	_, err := s3Client(t.Context(), "bucket")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "insecure S3 endpoint")
}

func TestS3ClientAllowsLoopbackHTTPEndpoint(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-key")
	t.Setenv("AWS_S3_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AGENTSVIEW_ALLOW_INSECURE_S3_ENDPOINT", "")

	_, err := s3Client(t.Context(), "bucket")

	require.NoError(t, err)
}

func TestS3ClientAllowsExplicitUnsafeHTTPEndpoint(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-key")
	t.Setenv("AWS_S3_ENDPOINT", "http://example.com:9000")
	t.Setenv("AGENTSVIEW_ALLOW_INSECURE_S3_ENDPOINT", "true")
	t.Setenv("AWS_REGION", "us-east-1")

	_, err := s3Client(t.Context(), "bucket")

	require.NoError(t, err)
}

// TestS3PrefixScanGeneralizesByScanner exercises the shared scan with an
// arbitrary provider and a caller-supplied Keep/Project, demonstrating that S3
// discovery over the .../<machine>/raw/<provider> layout is general-purpose and
// not limited to the Claude/Codex configurations.
func TestS3PrefixScanGeneralizesByScanner(t *testing.T) {
	oldList := ListS3Objects
	t.Cleanup(func() { ListS3Objects = oldList })

	root := "s3://bucket/host/raw/qwen"
	keepURI := root + "/proj/keep.jsonl"
	mtime := time.Unix(100, 0)
	ListS3Objects = func(got string) ([]S3Object, error) {
		require.Equal(t, root, got)
		return []S3Object{
			{URI: keepURI, Size: 7, LastModified: mtime, Fingerprint: "s3-meta:keep"},
			{URI: root + "/proj/skip.txt", Size: 9, LastModified: mtime},
		}, nil
	}

	got, err := S3PrefixScan(root, S3SessionScanner{
		Agent: AgentQwen,
		Keep: func(rel string, _ []string) bool {
			return strings.HasSuffix(rel, ".jsonl")
		},
		Project: func(_ string, segs []string) string { return segs[0] },
	})
	require.NoError(t, err)

	require.Len(t, got, 1)
	assert.Equal(t, keepURI, got[0].Path)
	assert.Equal(t, AgentQwen, got[0].Agent)
	// Machine is derived from the layout for an arbitrary provider segment.
	assert.Equal(t, "host", got[0].Machine)
	assert.Equal(t, "proj", got[0].Project)
	assert.Equal(t, int64(7), got[0].SourceSize)
	assert.Equal(t, mtime.UnixNano(), got[0].SourceMtime)
	assert.Contains(t, got[0].SourceFingerprint, "keep")
}

func TestS3SourceRefFromDiscoveredFile(t *testing.T) {
	t.Parallel()
	uri := "s3://bucket/laptop/raw/codex/sessions/2026/06/abc.jsonl"
	file := DiscoveredFile{
		Path:              uri,
		Agent:             AgentCodex,
		Project:           "proj",
		Machine:           "laptop",
		SourceSize:        4096,
		SourceMtime:       1718900000000000000,
		SourceFingerprint: "fp-1",
	}

	ref := S3SourceRefFromDiscoveredFile(
		"s3://bucket/laptop/raw/codex", file,
	)

	// The s3 URI is the stable identity across every key field so dedup and
	// fingerprinting agree on one source.
	assert.Equal(t, AgentCodex, ref.Provider)
	assert.Equal(t, "s3://bucket/laptop/raw/codex", ref.ConfiguredRoot)
	assert.Equal(t, uri, ref.Key)
	assert.Equal(t, uri, ref.DisplayPath)
	assert.Equal(t, uri, ref.FingerprintKey)
	assert.Equal(t, "proj", ref.ProjectHint)

	// The durable object metadata rides in the Opaque payload for the engine to
	// thread back into the DiscoveredFile.
	opaque, ok := ref.Opaque.(S3DiscoveredSource)
	require.True(t, ok, "Opaque must be an S3DiscoveredSource")
	assert.Equal(t, S3DiscoveredSource{
		URI:         uri,
		Project:     "proj",
		Machine:     "laptop",
		Size:        4096,
		MtimeNS:     1718900000000000000,
		Fingerprint: "fp-1",
	}, opaque)
}

func TestS3ClientOmitsEndpointSecrets(t *testing.T) {
	t.Setenv("AGENTSVIEW_ALLOW_INSECURE_S3_ENDPOINT", "false")
	for _, endpoint := range []string{"https://user:secret@example.com", "https://example.com?X-Amz-Signature=secret", "http://user:secret@example.com", "invalid://user:secret@example.com"} {
		t.Setenv("AWS_S3_ENDPOINT", endpoint)
		_, err := s3Client(t.Context(), "bucket")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestS3ClientLimitsSilentConnections(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_S3_ENDPOINT", "")
	cl, err := s3Client(t.Context(), "bucket")
	require.NoError(t, err)

	client, ok := cl.Options().HTTPClient.(interface{ GetReadTimeout() (time.Duration, bool) })
	require.True(t, ok)
	timeout, set := client.GetReadTimeout()
	assert.True(t, set)
	assert.Equal(t, time.Minute, timeout)
}
