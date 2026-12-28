package sourceset

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/parsertest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

type memberTokenFixture struct {
	root    string
	dbPath  string
	members []MultiSessionMemberToken
}

func newMemberTokenFixture(t *testing.T) memberTokenFixture {
	t.Helper()
	root := t.TempDir()
	dbPath := filepath.Join(root, "store.db")
	require.NoError(t, os.WriteFile(dbPath, nil, 0o644))
	var members []MultiSessionMemberToken
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		token := "t-" + id
		if id == "d" {
			token = ""
		}
		members = append(members, MultiSessionMemberToken{
			Path: parser.VirtualSourcePath(dbPath, id), MemberID: id, Token: token,
		})
	}
	return memberTokenFixture{root: root, dbPath: dbPath, members: members}
}

func (f memberTokenFixture) path(id string) string {
	return parser.VirtualSourcePath(f.dbPath, id)
}

func (f memberTokenFixture) sourceSet(
	listErr error, onList func(), withTokens bool, absent map[string]bool,
) MultiSessionContainerSourceSet {
	classify := func(root, path string, allowMissing bool) (MultiSessionMatch, bool) {
		return ClassifySQLiteContainerPath(root, path, "store.db", allowMissing, true,
			func(p string) (string, string, bool) {
				return parser.ParseVirtualSourcePathForBase(p, "store.db")
			})
	}
	opts := []MultiSessionOption{
		WithContainerDiscovery(func(string) []string { return []string{f.dbPath} }),
		WithWatchRoots(func([]string) []parser.WatchRoot { return nil }),
		WithChangedPathClassifier(classify),
		WithMemberLookup(func(context.Context, string, string) (MultiSessionMatch, bool) {
			return MultiSessionMatch{}, false
		}),
		WithFingerprint(func(MultiSessionSource) (parser.SourceFingerprint, error) {
			return parser.SourceFingerprint{}, nil
		}),
		WithContainerParse(func(MultiSessionSource, parser.ParseRequest) ([]parser.ParseResult, error) {
			return nil, nil
		}),
		WithMemberParse(func(MultiSessionSource, parser.ParseRequest) (*parser.ParseResult, error) {
			return nil, nil
		}),
		WithBatchMemberPresence(func(
			_ context.Context, _ MultiSessionSource, members []MultiSessionSource,
		) map[string]bool {
			present := make(map[string]bool, len(members))
			for _, member := range members {
				present[member.Path] = !absent[member.MemberID]
			}
			return present
		}),
	}
	if withTokens {
		opts = append(opts, WithMemberChangeTokens(
			func(
				_ context.Context, _ MultiSessionSource,
				yield func(MultiSessionMemberToken) error,
			) error {
				if onList != nil {
					onList()
				}
				if listErr != nil {
					return listErr
				}
				for _, member := range f.members {
					if err := yield(member); err != nil {
						return err
					}
				}
				return nil
			},
			func(hash string) (string, bool) {
				token, ok := strings.CutPrefix(hash, "ok:")
				return token, ok && token != ""
			},
		))
	}
	return NewMultiSessionContainerSourceSet(parser.AgentCursorIDE, []string{f.root}, opts...)
}

func TestMultiSessionChangedPathMemberTokens(t *testing.T) {
	storedRows := func(f memberTokenFixture) []parser.StoredMemberFreshness {
		return []parser.StoredMemberFreshness{
			{Path: f.path("a"), FingerprintHash: "ok:t-a"},
			{Path: f.path("b"), FingerprintHash: "ok:old"},
			{Path: f.path("d"), FingerprintHash: "ok:"},
			{Path: f.path("e"), FingerprintHash: "bare"},
		}
	}
	errPager := func(context.Context, string, int) ([]parser.StoredMemberFreshness, bool, error) {
		return nil, false, errors.New("pager failed")
	}

	tests := []struct {
		name        string
		withoutOpt  bool
		listErr     error
		nilPager    bool
		emptyStored bool
		pagerErr    bool
		eventKind   string
		memberPath  string
		removeDB    bool
		absent      map[string]bool
		storedPaths []string
		stored      func(f memberTokenFixture) []parser.StoredMemberFreshness
		pageSize    int
		want        func(f memberTokenFixture) []string
	}{
		{
			name: "only changed members",
			want: func(f memberTokenFixture) []string {
				return []string{f.path("b"), f.path("c"), f.path("d"), f.path("e")}
			},
		},
		{
			name: "suppressed members omitted whatever their token",
			stored: func(f memberTokenFixture) []parser.StoredMemberFreshness {
				return []parser.StoredMemberFreshness{
					{Path: f.path("a"), FingerprintHash: "ok:t-a"},
					{Path: f.path("b"), FingerprintHash: "ok:old", Suppressed: true},
					{Path: f.path("c"), Suppressed: true},
				}
			},
			want: func(f memberTokenFixture) []string {
				return []string{f.path("d"), f.path("e")}
			},
		},
		{
			name: "only suppressed rows across pages keeps container",
			stored: func(f memberTokenFixture) []parser.StoredMemberFreshness {
				var rows []parser.StoredMemberFreshness
				for _, id := range []string{"a", "b", "c"} {
					rows = append(rows, parser.StoredMemberFreshness{Path: f.path(id), Suppressed: true})
				}
				return rows
			},
			pageSize: 2,
			want:     func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name: "unsuppressed row past a suppressed page merges from the start",
			stored: func(f memberTokenFixture) []parser.StoredMemberFreshness {
				return []parser.StoredMemberFreshness{
					{Path: f.path("a"), Suppressed: true},
					{Path: f.path("b"), FingerprintHash: "ok:t-b"},
				}
			},
			pageSize: 1,
			want: func(f memberTokenFixture) []string {
				return []string{f.path("c"), f.path("d"), f.path("e")}
			},
		},
		{
			name:     "nil pager keeps container",
			nilPager: true,
			want:     func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:      "remove event keeps container",
			eventKind: "remove",
			want:      func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:       "member path unchanged",
			memberPath: "a",
			want:       func(f memberTokenFixture) []string { return []string{f.path("a")} },
		},
		{
			name:     "missing container keeps container",
			removeDB: true,
			want:     func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:        "empty stored side keeps container",
			emptyStored: true,
			want:        func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:     "pager error keeps container",
			pagerErr: true,
			want:     func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:    "listing error keeps container",
			listErr: errors.New("listing failed"),
			want:    func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:       "without option pager ignored",
			withoutOpt: true,
			want:       func(f memberTokenFixture) []string { return []string{f.dbPath} },
		},
		{
			name:        "tombstones appended",
			absent:      map[string]bool{"f": true},
			storedPaths: []string{"f"},
			want: func(f memberTokenFixture) []string {
				return []string{f.path("b"), f.path("c"), f.path("d"), f.path("e"), f.path("f")}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newMemberTokenFixture(t)
			set := f.sourceSet(tt.listErr, nil, !tt.withoutOpt, tt.absent)
			req := parser.ChangedPathRequest{
				Path:                      f.dbPath,
				EventKind:                 "write",
				AllowWatermarkOnlySources: true,
			}
			if tt.eventKind != "" {
				req.EventKind = tt.eventKind
			}
			if tt.memberPath != "" {
				req.Path = f.path(tt.memberPath)
			}
			for _, id := range tt.storedPaths {
				req.StoredSourcePaths = append(req.StoredSourcePaths, f.path(id))
			}
			switch {
			case tt.nilPager:
			case tt.pagerErr:
				req.StoredMemberFreshnessPage = errPager
			case tt.emptyStored:
				req.StoredMemberFreshnessPage = freshnessPager(nil, 0)
			case tt.stored != nil:
				req.StoredMemberFreshnessPage = freshnessPager(tt.stored(f), tt.pageSize)
			default:
				req.StoredMemberFreshnessPage = freshnessPager(storedRows(f), 0)
			}
			if tt.removeDB {
				require.NoError(t, os.Remove(f.dbPath))
			}
			sources, err := set.SourcesForChangedPath(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, tt.want(f), parsertest.SourceKeys(sources))
		})
	}

	t.Run("canceled context", func(t *testing.T) {
		f := newMemberTokenFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		set := f.sourceSet(context.Canceled, cancel, true, nil)
		_, err := set.SourcesForChangedPath(ctx, parser.ChangedPathRequest{
			Path:                      f.dbPath,
			EventKind:                 "write",
			AllowWatermarkOnlySources: true,
			StoredMemberFreshnessPage: freshnessPager(storedRows(f), 0),
		})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("stored freshness container", func(t *testing.T) {
		f := newMemberTokenFixture(t)
		set := f.sourceSet(nil, nil, true, nil)
		testkit.WriteSourceFile(t, f.dbPath+"-wal", testkit.WALWithFrames)
		for _, path := range []string{f.dbPath, f.dbPath + "-wal"} {
			container, ok := set.StoredMemberFreshnessContainer(path)
			assert.True(t, ok, path)
			assert.Equal(t, f.dbPath, container, path)
		}
		for _, path := range []string{f.dbPath + "-shm", f.path("a")} {
			_, ok := set.StoredMemberFreshnessContainer(path)
			assert.False(t, ok, path)
		}
		_, ok := f.sourceSet(nil, nil, false, nil).StoredMemberFreshnessContainer(f.dbPath)
		assert.False(t, ok)
	})
}

func TestStoredMemberFreshnessCursorLookup(t *testing.T) {
	t.Parallel()
	rows := []parser.StoredMemberFreshness{
		{Path: "c#1", CoveredThroughNS: 100},
		{Path: "c#2", CoveredThroughNS: 100},
		{Path: "c#4", CoveredThroughNS: 100},
		{Path: "c#5", CoveredThroughNS: 100, Suppressed: true},
	}
	cursor := StoredMemberFreshnessCursor{Pager: freshnessPager(rows, 2)}
	ctx := t.Context()

	row, ok, err := cursor.Lookup(ctx, "c#1")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "c#1", row.Path)

	_, ok, err = cursor.Lookup(ctx, "c#3")
	require.NoError(t, err)
	assert.False(t, ok, "path between two stored pages is absent")

	row, ok, err = cursor.Lookup(ctx, "c#5")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "c#5", row.Path)

	_, ok, err = cursor.Lookup(ctx, "c#6")
	require.NoError(t, err)
	assert.False(t, ok)

	failing := StoredMemberFreshnessCursor{
		Pager: func(context.Context, string, int) ([]parser.StoredMemberFreshness, bool, error) {
			return nil, false, errors.New("pager failed")
		},
	}
	_, _, err = failing.Lookup(ctx, "c#1")
	require.Error(t, err)

	for _, tc := range []struct {
		path      string
		watermark int64
		want      bool
	}{
		{"c#1", 99, true},
		{"c#2", 100, true},
		{"c#4", 101, false},
		{"c#5", 101, true},
		{"c#6", 0, false},
	} {
		c := StoredMemberFreshnessCursor{Pager: freshnessPager(rows, 2)}
		got, err := c.Covers(ctx, tc.path, tc.watermark)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, tc.path)
	}
}

func freshnessPager(
	rows []parser.StoredMemberFreshness, pageSize int,
) parser.StoredMemberFreshnessPager {
	sorted := append([]parser.StoredMemberFreshness(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return func(
		_ context.Context, afterPath string, limit int,
	) ([]parser.StoredMemberFreshness, bool, error) {
		if pageSize > 0 && pageSize < limit {
			limit = pageSize
		}
		start := sort.Search(len(sorted), func(i int) bool {
			return sorted[i].Path > afterPath
		})
		end := min(start+limit, len(sorted))
		return append([]parser.StoredMemberFreshness(nil), sorted[start:end]...),
			end == len(sorted), nil
	}
}
