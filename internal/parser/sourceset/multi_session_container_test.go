package sourceset

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

const fakeContainerHash = "container-hash"

func fakeContainerResults(container string) []parser.ParseResult {
	var results []parser.ParseResult
	for _, id := range []string{"alpha", "beta", "gamma"} {
		results = append(results, parser.ParseResult{Session: parser.ParsedSession{
			ID:    "zed:" + id,
			Agent: parser.AgentZed,
			File:  parser.FileInfo{Path: parser.VirtualSourcePath(container, id)},
		}})
	}
	return results
}

// newFakeContainerProvider wraps a minimal container source set in the
// production factory so ParseEach sees the same concrete types the engine does.
func newFakeContainerProvider(t *testing.T, container string, opts ...MultiSessionOption) parser.Provider {
	t.Helper()
	base := []MultiSessionOption{
		WithContainerDiscovery(func(string) []string { return []string{container} }),
		WithWatchRoots(func([]string) []parser.WatchRoot { return nil }),
		WithChangedPathClassifier(func(string, string, bool) (MultiSessionMatch, bool) {
			return MultiSessionMatch{}, false
		}),
		WithMemberLookup(func(context.Context, string, string) (MultiSessionMatch, bool) {
			return MultiSessionMatch{}, false
		}),
		WithFingerprint(func(MultiSessionSource) (parser.SourceFingerprint, error) {
			return parser.SourceFingerprint{}, nil
		}),
		WithMemberParse(func(src MultiSessionSource, _ parser.ParseRequest) (*parser.ParseResult, error) {
			return &parser.ParseResult{Session: parser.ParsedSession{
				ID: "zed:" + src.MemberID, Agent: parser.AgentZed,
				File: parser.FileInfo{Path: src.Path},
			}}, nil
		}),
		WithContainerHashStamping(),
	}
	factory := NewMultiSessionProviderFactory(
		parser.AgentDef{Type: parser.AgentZed, IDPrefix: "zed:"},
		parser.Capabilities{},
		func(cfg parser.ProviderConfig) MultiSessionContainerSourceSet {
			return NewMultiSessionContainerSourceSet(parser.AgentZed, cfg.Roots, append(base, opts...)...)
		},
	)
	return factory.NewProvider(parser.ProviderConfig{Roots: []string{filepath.Dir(container)}})
}

func fakeContainerRequest(container, memberID string) parser.ParseRequest {
	src := MultiSessionSource{
		Root: filepath.Dir(container), Path: container,
		Container: container, MemberID: memberID,
	}
	if memberID != "" {
		src.Path = parser.VirtualSourcePath(container, memberID)
	}
	return parser.ParseRequest{
		Source:      parser.SourceRef{Provider: parser.AgentZed, Key: src.Path, Opaque: src},
		Fingerprint: parser.SourceFingerprint{Hash: fakeContainerHash},
	}
}

func fakeContainerPath(t *testing.T) string {
	t.Helper()
	container := filepath.Join(t.TempDir(), "threads.db")
	require.NoError(t, os.WriteFile(container, nil, 0o600))
	return container
}

func TestMultiSessionContainerParseEachMatchesParse(t *testing.T) {
	tests := []struct {
		name     string
		memberID string
		opt      func(container string) MultiSessionOption
	}{
		{name: "container parse", opt: func(container string) MultiSessionOption {
			return WithContainerParse(func(MultiSessionSource, parser.ParseRequest) ([]parser.ParseResult, error) {
				return fakeContainerResults(container), nil
			})
		}},
		{name: "context container parse", opt: func(container string) MultiSessionOption {
			return WithContextContainerParse(func(context.Context, MultiSessionSource, parser.ParseRequest) ([]parser.ParseResult, error) {
				return fakeContainerResults(container), nil
			})
		}},
		{name: "container parse each", opt: func(container string) MultiSessionOption {
			return WithContextContainerParseEach(func(
				_ context.Context, _ MultiSessionSource, _ parser.ParseRequest, yield func(parser.ParseResult) error,
			) error {
				for _, r := range fakeContainerResults(container) {
					if err := yield(r); err != nil {
						return err
					}
				}
				return nil
			})
		}},
		{name: "container parse outcome", opt: func(container string) MultiSessionOption {
			return WithContainerParseOutcome(func(context.Context, MultiSessionSource, parser.ParseRequest) (parser.ParseOutcome, error) {
				outcome := parser.ParseOutcome{ResultSetComplete: true, ForceReplace: true}
				for _, r := range fakeContainerResults(container) {
					outcome.Results = append(outcome.Results, parser.ParseResultOutcome{
						Result: r, DataVersion: parser.DataVersionCurrent,
					})
				}
				return outcome, nil
			})
		}},
		{name: "member parse", memberID: "alpha", opt: func(container string) MultiSessionOption {
			return WithContainerParse(func(MultiSessionSource, parser.ParseRequest) ([]parser.ParseResult, error) {
				return fakeContainerResults(container), nil
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := fakeContainerPath(t)
			provider := newFakeContainerProvider(t, container, tt.opt(container))
			req := fakeContainerRequest(container, tt.memberID)

			collected, err := provider.Parse(t.Context(), req)
			require.NoError(t, err)
			require.NotEmpty(t, collected.Results)

			outcome, got, err := collectEach(t, provider, req)
			require.NoError(t, err)
			assert.Equal(t, collected.Results, got)
			for _, r := range got {
				assert.Equal(t, fakeContainerHash, r.Result.Session.File.Hash, r.Result.Session.ID)
			}
			assert.Nil(t, outcome.Results)
			collected.Results = nil
			assert.Equal(t, collected, outcome)
		})
	}
}

func TestMultiSessionContainerParseEachCompleteness(t *testing.T) {
	emptyEach := WithContextContainerParseEach(func(
		context.Context, MultiSessionSource, parser.ParseRequest, func(parser.ParseResult) error,
	) error {
		return nil
	})

	t.Run("zero yields with the container present", func(t *testing.T) {
		container := fakeContainerPath(t)
		provider := newFakeContainerProvider(t, container, emptyEach)
		outcome, got, err := collectEach(t, provider, fakeContainerRequest(container, ""))
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.True(t, outcome.ResultSetComplete)
		assert.True(t, outcome.ForceReplace)
		assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	})

	t.Run("zero yields with the container removed", func(t *testing.T) {
		container := fakeContainerPath(t)
		provider := newFakeContainerProvider(t, container, emptyEach)
		require.NoError(t, os.Remove(container))
		outcome, got, err := collectEach(t, provider, fakeContainerRequest(container, ""))
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.True(t, outcome.ResultSetComplete)
		assert.False(t, outcome.ForceReplace)
		assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	})

	t.Run("outcome option flags pass through", func(t *testing.T) {
		container := fakeContainerPath(t)
		want := parser.ParseOutcome{
			ExcludedSessionIDs: []string{"zed:excluded"},
			SkipReason:         parser.SkipUnsupportedSource,
		}
		provider := newFakeContainerProvider(t, container, WithContainerParseOutcome(
			func(context.Context, MultiSessionSource, parser.ParseRequest) (parser.ParseOutcome, error) {
				outcome := want
				outcome.Results = []parser.ParseResultOutcome{{
					Result: fakeContainerResults(container)[0], DataVersion: parser.DataVersionCurrent,
				}}
				return outcome, nil
			},
		))
		outcome, got, err := collectEach(t, provider, fakeContainerRequest(container, ""))
		require.NoError(t, err)
		assert.Len(t, got, 1)
		assert.Equal(t, want, outcome)
	})

	t.Run("yield error returns unchanged", func(t *testing.T) {
		container := fakeContainerPath(t)
		provider := newFakeContainerProvider(t, container, WithContextContainerParseEach(func(
			_ context.Context, _ MultiSessionSource, _ parser.ParseRequest, yield func(parser.ParseResult) error,
		) error {
			for _, r := range fakeContainerResults(container) {
				if err := yield(r); err != nil {
					return err
				}
			}
			return nil
		}))
		sentinel := errors.New("stop")
		calls := 0
		outcome, err := ParseEach(t.Context(), provider, fakeContainerRequest(container, ""),
			func(parser.ParseResultOutcome) error {
				calls++
				return sentinel
			})
		require.ErrorIs(t, err, sentinel)
		assert.Same(t, sentinel, err)
		assert.Equal(t, 1, calls)
		assert.Equal(t, parser.ParseOutcome{}, outcome)
	})
}

// TestSQLiteContainerPathForEventIgnoresFramelessWAL pins the shared rule
// every SQLite container provider routes events through: while the database
// exists, a "-wal" event for a missing or header-only WAL (what a read
// connection creates on open and deletes on close) resolves to nothing, and
// a WAL holding frames, the database itself, or a deleted database's WAL
// still resolves to the container.
func TestSQLiteContainerPathForEventIgnoresFramelessWAL(t *testing.T) {
	tests := []struct {
		name   string
		noDB   bool
		wal    []byte
		event  string
		wantOK bool
	}{
		{name: "missing WAL", event: "-wal"},
		{name: "empty WAL", wal: []byte{}, event: "-wal"},
		{name: "header-only WAL", wal: make([]byte, 32), event: "-wal"},
		{name: "WAL with frames", wal: []byte(testkit.WALWithFrames), event: "-wal", wantOK: true},
		{name: "database file", event: "", wantOK: true},
		{name: "journal", event: "-journal", wantOK: true},
		{name: "deleted database WAL", noDB: true, event: "-wal", wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(root, "threads", "threads.db")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
			if !tt.noDB {
				require.NoError(t, os.WriteFile(dbPath, []byte("db"), 0o644))
			}
			if tt.wal != nil {
				require.NoError(t, os.WriteFile(dbPath+"-wal", tt.wal, 0o644))
			}
			got, ok := SQLiteContainerPathForEvent(
				root, dbPath+tt.event, "threads/threads.db", true,
			)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, dbPath, got)
			}
		})
	}
}

func collectEach(
	t *testing.T, provider parser.Provider, req parser.ParseRequest,
) (parser.ParseOutcome, []parser.ParseResultOutcome, error) {
	t.Helper()
	var got []parser.ParseResultOutcome
	outcome, err := ParseEach(t.Context(), provider, req, func(r parser.ParseResultOutcome) error {
		got = append(got, r)
		return nil
	})
	return outcome, got, err
}
