package remotesync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/warp"
	"go.kenn.io/agentsview/internal/parser/windsurf"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// backgroundWaitTimeout bounds waits on background goroutines that are
// expected to finish promptly. It is generous because cold windows-latest
// runners can stall a full resync for several seconds; the timeout only
// delays failure output when the code under test genuinely hangs.
const backgroundWaitTimeout = 30 * time.Second

type cancelAfterNextErrContext struct {
	context.Context
	cancel context.CancelFunc
	armed  atomic.Bool
}

func newCancelAfterNextErrContext(parent context.Context) *cancelAfterNextErrContext {
	ctx, cancel := context.WithCancel(parent)
	return &cancelAfterNextErrContext{Context: ctx, cancel: cancel}
}

func (c *cancelAfterNextErrContext) arm() { c.armed.Store(true) }

func (c *cancelAfterNextErrContext) Err() error {
	if c.armed.CompareAndSwap(true, false) {
		c.cancel()
		return nil
	}
	return c.Context.Err()
}

func newCurrentProtocolServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	return httptest.NewServer(currentProtocolHandler(t, handler))
}

// currentProtocolHandler answers as a current remote-sync daemon and asserts
// that each remote-sync request carries the protocol header. Any process on
// the host can connect to an httptest port. In CI, agentsview's startup probe
// from another test package lost a port race and reached one of these
// servers. The client under test calls only remote-sync endpoints, so other
// paths get a 404 without failing the test.
func currentProtocolHandler(t assert.TestingT, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/remote-sync/") {
			http.NotFound(w, r)
			return
		}
		assert.Equal(t, strconv.Itoa(ProtocolVersion), r.Header.Get(ProtocolHeader))
		SetProtocolHeader(w.Header())
		handler.ServeHTTP(w, r)
	})
}

// failureRecorder collects assertion failures so a test can check whether a
// helper reports one.
type failureRecorder struct {
	failures []string
}

func (r *failureRecorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func TestCurrentProtocolHandlerChecksOnlyRemoteSyncRequests(t *testing.T) {
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	serve := func(path string) (*failureRecorder, *httptest.ResponseRecorder) {
		failures := &failureRecorder{}
		response := httptest.NewRecorder()
		currentProtocolHandler(failures, served).ServeHTTP(response,
			httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		return failures, response
	}

	foreign, response := serve("/_agentsview/startup")
	assert.Equal(t, http.StatusNotFound, response.Code)
	assert.Empty(t, foreign.failures, "a probe from another process must not fail the test")

	unversioned, response := serve("/api/v1/remote-sync/targets")
	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.NotEmpty(t, unversioned.failures, "a remote-sync request without the protocol header must fail the test")
}

func TestHTTPSyncRejectsRemoteWithoutProtocolHandshake(t *testing.T) {
	archiveRequested := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"dirs":{"claude":["/sessions"]}}`))
		case "/api/v1/remote-sync/archive":
			archiveRequested = true
			w.Header().Set("Content-Type", "application/x-tar")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	_, err := RemoteSync{DB: dbtest.OpenTestDB(t), Host: "devbox", Source: HTTPSource{URL: ts.URL}}.Prepare(t.Context())

	require.ErrorContains(t, err, "remote sync protocol")
	assert.False(t, archiveRequested)
}

func TestHTTPSyncRejectsMismatchedRemoteProtocol(t *testing.T) {
	for _, version := range []string{"1", "2", strconv.Itoa(ProtocolVersion + 1)} {
		t.Run(version, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(ProtocolHeader, version)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(ts.Close)

			database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, err = PrepareAvailableRemoteSyncs(t.Context(), []RemoteSync{
				{Host: "devbox", DB: database, Source: HTTPSource{URL: ts.URL}},
			})
			require.ErrorContains(t, err, "incompatible")
			statuses, err := database.RemoteSyncStatuses(t.Context())
			require.NoError(t, err)
			assert.Contains(t, statuses["devbox"].LastError, "incompatible")
		})
	}
}

func TestRemoteSyncRecordsFailuresAndIgnoresCancellation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cleanup    bool
		canceled   bool
		prepareErr error
		wantRecord bool
	}{
		{name: "cleanup failure", cleanup: true, wantRecord: true},
		{name: "cancellation with cleanup failure", cleanup: true, canceled: true, wantRecord: true},
		{name: "prepare failure", prepareErr: os.ErrPermission, wantRecord: true},
		{name: "canceled error", prepareErr: context.Canceled},
		{name: "canceled context", canceled: true, prepareErr: errors.New("signal: killed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var database *archivedb.DB
			var hs RemoteSync
			if tc.cleanup {
				remote := newMirrorTestRemote(t)
				remote.writeSession(t, "session.jsonl", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "session")
				database, hs = newMirrorSync(t, remote, t.TempDir())
				prepared, err := hs.Prepare(t.Context())
				require.NoError(t, err)
				release := prepared.releaseLock
				prepared.releaseLock = func(*MirrorLockHandle) error { return os.ErrPermission }
				t.Cleanup(func() { prepared.releaseLock = release; require.NoError(t, prepared.Close()) })
				hs.runPrepare = func(context.Context) (*PreparedRemote, error) { return prepared, nil }
			} else {
				var err error
				database, err = archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, database.Close()) })
				hs = RemoteSync{Host: "host-a", DB: database}
				hs.runPrepare = func(context.Context) (*PreparedRemote, error) { return nil, tc.prepareErr }
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			_, err := hs.Run(ctx)
			if tc.cleanup {
				require.ErrorIs(t, err, os.ErrPermission)
				if tc.canceled {
					require.ErrorIs(t, err, context.Canceled)
				}
			} else {
				require.ErrorIs(t, err, tc.prepareErr)
			}
			statuses, err := database.RemoteSyncStatuses(t.Context())
			require.NoError(t, err)
			if tc.wantRecord {
				assert.NotEmpty(t, statuses[hs.Host].LastError)
			} else {
				assert.NotContains(t, statuses, hs.Host)
			}
		})
	}
}

// Expire the sync at a specific event without racing the clock on slow hosts.
type syncDeadlineContext struct{ context.Context }

func (c syncDeadlineContext) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

func TestRemoteSyncTimeLimit(t *testing.T) {
	t.Parallel()
	const (
		before = "remote sync ran out of time before importing sessions"
		during = "remote sync ran out of time while importing sessions or waiting for another save to finish"
	)
	for _, stage := range []string{"download", "import", "write turn"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			remote := newMirrorTestRemote(t)
			remote.writeSession(t, "session.jsonl", time.Now(), "session")
			database, hs := newMirrorSync(t, remote, t.TempDir())
			want := during
			var err error
			if stage == "write turn" {
				prepared, prepareErr := hs.Prepare(t.Context())
				require.NoError(t, prepareErr)
				hs.runPrepare = func(context.Context) (*PreparedRemote, error) { return prepared, nil }
				synctest.Test(t, func(t *testing.T) {
					pass, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					ctx := syncpkg.WithWriteTurn(pass, func(lockCtx context.Context) (func(), error) {
						// Block the first detached import wait until its grace period ends.
						if _, timed := lockCtx.Deadline(); !timed && pass.Err() == nil {
							<-lockCtx.Done()
							return nil, lockCtx.Err()
						}
						return func() {}, nil
					})
					_, err = hs.Run(ctx)
				})
			} else {
				pass, expire := context.WithCancel(t.Context())
				defer expire()
				if stage == "download" {
					want = before
					remote.serveArchive = func(http.ResponseWriter, *http.Request) { expire() }
				} else {
					hs.Progress = func(p syncpkg.Progress) {
						if p.SessionsTotal > 0 {
							expire()
						}
					}
				}
				_, err = hs.Run(syncDeadlineContext{pass})
			}
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, context.Canceled)
			assert.False(t, IsHostUnavailable(err))
			assert.Equal(t, want, FailureSummary(err))
			statuses, err := database.RemoteSyncStatuses(t.Context())
			require.NoError(t, err)
			assert.Equal(t, want, statuses[hs.Host].LastError)
		})
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Time{})
	t.Cleanup(cancel)
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		err     error
		want    string
		offline bool
	}{
		{"SSH process killed", expired, errors.New("ssh: signal: killed"), before, false},
		{"rejected token at deadline", expired, &StatusError{Code: http.StatusUnauthorized}, before, false},
		{"rejected token", t.Context(), &StatusError{Code: http.StatusUnauthorized}, "rejected the sync token", false},
		{"network timeout", t.Context(), context.DeadlineExceeded, "connection timed out", true},
		{"cleanup", expired, &PreparedCleanupError{cause: context.Canceled}, "cleanup failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hs := RemoteSync{runPrepare: func(context.Context) (*PreparedRemote, error) { return nil, tc.err }}
			_, err := hs.Run(tc.ctx)
			assert.Contains(t, FailureSummary(err), tc.want)
			assert.Equal(t, tc.offline, IsHostUnavailable(err))
		})
	}
}

func TestRemoteSyncRecordsOutcomeAfterBusySave(t *testing.T) {
	t.Parallel()
	database, hs := newMirrorSync(t, newMirrorTestRemote(t), t.TempDir())
	hs.runPrepare = func(ctx context.Context) (*PreparedRemote, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	synctest.Test(t, func(t *testing.T) {
		pass, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		ctx := syncpkg.WithWriteTurn(pass, func(lockCtx context.Context) (func(), error) {
			select {
			case <-lockCtx.Done():
				return nil, lockCtx.Err()
			case <-time.After(2 * time.Minute):
				return func() {}, nil
			}
		})
		_, err := hs.Run(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "remote sync ran out of time before importing sessions", statuses[hs.Host].LastError)
}

func TestRequestArchivePreservesEmptyDeltaSelection(t *testing.T) {
	var received ArchiveRequest
	server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &received)) {
			return
		}
		w.Header().Set("Content-Type", "application/x-tar")
	}))
	t.Cleanup(server.Close)

	response, err := (HTTPSource{URL: server.URL, Client: server.Client()}).requestArchive(
		t.Context(), ArchiveRequest{DeltaFiles: []string{}},
	)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.NotNil(t, received.DeltaFiles)
	assert.Empty(t, received.DeltaFiles)
}

func TestHTTPSyncDownloadsArchiveAndImports(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/wes/.claude/projects/test-project/session.jsonl": testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "http remote").
			String(),
	})
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer remote-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"dirs":{"claude":["/home/wes/.claude/projects"]}}`))
		case "/api/v1/remote-sync/archive":
			w.Header().Set("Content-Type", "application/x-tar")
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	stats, err := RemoteSync{
		Host:   "devbox",
		Source: HTTPSource{URL: ts.URL, Token: "remote-token"},
		DB:     database,
	}.Run(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, statuses["devbox"].LastSync)
}

func TestHTTPSyncReportsDownloadAndImportProgress(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/wes/.claude/projects/test-project/session.jsonl": testjsonl.NewSessionBuilder().
			AddClaudeUser("2024-01-01T00:00:00Z", "http remote progress").
			String(),
	})
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"dirs":{"claude":["/home/wes/.claude/projects"]}}`))
		case "/api/v1/remote-sync/archive":
			w.Header().Set("Content-Type", "application/x-tar")
			w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	var progress []syncpkg.Progress

	stats, err := RemoteSync{
		Host:   "devbox",
		Source: HTTPSource{URL: ts.URL, Token: "remote-token"},
		DB:     database,
		Progress: func(p syncpkg.Progress) {
			progress = append(progress, p)
		},
	}.Run(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	assert.Contains(t, progressDetails(progress),
		"Resolving agent directories on devbox")
	assert.Contains(t, progressDetails(progress),
		"Downloading session archive from devbox")
	assert.Contains(t, progressDetails(progress),
		"Extracting session archive from devbox")
	assert.Contains(t, progressDetails(progress),
		"Processing sessions from devbox")
	require.NotEmpty(t, progress, "expected progress events")
	assert.Equal(t, int64(len(archive)), maxBytesDone(progress))
	assert.Equal(t, int64(len(archive)), maxBytesTotal(progress))
}

func TestHTTPSyncReportsCompressedTransferThenExtraction(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/user/.claude/projects/test/session.jsonl": "compressed archive",
	})
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := gz.Write(archive)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/remote-sync/archive", r.URL.Path)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(ts.Close)

	var progress []syncpkg.Progress
	hs := RemoteSync{
		DB:     dbtest.OpenTestDB(t),
		Host:   "devbox",
		Source: HTTPSource{URL: ts.URL, Client: ts.Client()},
		Progress: func(p syncpkg.Progress) {
			progress = append(progress, p)
		},
	}
	mirrorRoot := filepath.Join(t.TempDir(), "remote-mirrors", "devbox")
	err = hs.downloadIntoMirror(
		t.Context(), TargetSet{}, []string{"session.jsonl"},
		false, mirrorRoot,
	)
	require.NoError(t, err)

	downloadLabel := "Downloading 1 changed files from devbox"
	extractLabel := "Extracting 1 changed files from devbox"
	assert.Equal(t, []string{downloadLabel, extractLabel},
		uniqueProgressDetails(progress))
	require.NotEmpty(t, progress)
	assert.Equal(t, int64(compressed.Len()), maxBytesDone(progress))
	assert.Equal(t, int64(compressed.Len()), maxBytesTotal(progress))
}

func TestHTTPSyncZstdArchivePreservesContentAndWireProgress(t *testing.T) {
	remotePath := "/srv/sessions/session.jsonl"
	name, err := safeRemotePathArchiveName(remotePath)
	require.NoError(t, err)
	archive := buildHTTPTestTar(t, map[string]string{name: "session content"})
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, encoder.Close()) })
	compressed := encoder.EncodeAll(archive, nil)

	for _, truncated := range []bool{false, true} {
		t.Run(fmt.Sprintf("truncated=%t", truncated), func(t *testing.T) {
			wire := compressed
			if truncated {
				wire = wire[:len(wire)-1]
			}
			ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "zstd, gzip", r.Header.Get("Accept-Encoding"))
				w.Header().Set("Content-Encoding", "zstd")
				w.Header().Set("Content-Length", strconv.Itoa(len(wire)))
				_, _ = w.Write(wire)
			}))
			t.Cleanup(ts.Close)
			var progress []syncpkg.Progress
			hs := RemoteSync{
				DB:     dbtest.OpenTestDB(t),
				Host:   "host-a",
				Source: HTTPSource{URL: ts.URL, Client: ts.Client()},
				Progress: func(p syncpkg.Progress) {
					progress = append(progress, p)
				},
			}
			root := filepath.Join(t.TempDir(), "mirror")
			err := hs.downloadIntoMirror(
				t.Context(), TargetSet{}, []string{remotePath}, false, root,
			)
			if truncated {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			content, err := os.ReadFile(remappedRemotePath(root, remotePath))
			require.NoError(t, err)
			assert.Equal(t, "session content", string(content))
			assert.Equal(t, int64(len(compressed)), maxBytesDone(progress))
			assert.Equal(t, int64(len(compressed)), maxBytesTotal(progress))
		})
	}
}

func TestHTTPSyncFullArchiveExtractsOnlyManifestFetchSet(t *testing.T) {
	wanted := "/var/lib/agentsview-test/sessions/wanted.jsonl"
	extra := "/var/lib/agentsview-test/sessions/appeared-after-manifest.jsonl"
	wantedName, err := safeRemotePathArchiveName(wanted)
	require.NoError(t, err)
	extraName, err := safeRemotePathArchiveName(extra)
	require.NoError(t, err)
	archive := buildHTTPTestTar(t, map[string]string{
		wantedName: "wanted", extraName: "not journaled",
	})
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(ts.Close)
	mirrorRoot := filepath.Join(t.TempDir(), "mirrors", "devbox")

	err = (RemoteSync{DB: dbtest.OpenTestDB(t), Host: "devbox", Source: HTTPSource{URL: ts.URL, Client: ts.Client()}}).downloadIntoMirror(
		t.Context(), TargetSet{}, []string{wanted}, true, mirrorRoot,
	)
	require.NoError(t, err)
	wantedLocal, err := safeRemappedRemotePath(mirrorRoot, wanted)
	require.NoError(t, err)
	extraLocal, err := safeRemappedRemotePath(mirrorRoot, extra)
	require.NoError(t, err)
	assert.FileExists(t, wantedLocal)
	assert.NoFileExists(t, extraLocal,
		"a full transfer must not mutate paths absent from the manifest delta")
}

func TestRemoteSyncReportsUnsupportedAgents(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.targets.UnsupportedAgents = []string{"Goose", "Trae"}
	_, hs := newMirrorSync(t, remote, t.TempDir())
	var skipped []string
	hs.Progress = func(p syncpkg.Progress) {
		if strings.HasPrefix(p.Detail, "Skipped ") {
			skipped = append(skipped, p.Detail)
		}
	}
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	assert.Equal(t, []string{"Skipped Goose, Trae on devbox: not supported by remote sync"}, skipped)
}

func TestPrepareHTTPSyncReportsManifestComparisonBeforeTransfer(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	_, hs := newMirrorSync(t, remote, t.TempDir())
	var progress []syncpkg.Progress
	hs.Progress = func(p syncpkg.Progress) {
		progress = append(progress, p)
	}

	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })

	assert.Equal(t, []string{
		"Resolving agent directories on devbox",
		"Fetching and comparing session manifest from devbox",
		"Compared session manifest from devbox: 1 total, 1 changed, 0 deleted",
		"Downloading session archive from devbox",
		"Extracting session archive from devbox",
		"Planning import from devbox: 1 pending paths",
		"Planned full import from devbox (bootstrap)",
	}, uniqueProgressDetails(progress))
}

func TestHTTPSyncLegacyCompressedTransferPreservesWireProgress(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/user/.claude/projects/test/session.jsonl": "legacy compressed",
	})
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := gz.Write(archive)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "zstd, gzip", r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(ts.Close)

	var progress []syncpkg.Progress
	hs := RemoteSync{
		DB:     dbtest.OpenTestDB(t),
		Host:   "devbox",
		Source: HTTPSource{URL: ts.URL, Client: ts.Client()},
		Progress: func(p syncpkg.Progress) {
			progress = append(progress, p)
		},
	}
	root, err := hs.downloadAndExtract(
		t.Context(), TargetSet{},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	body, err := os.ReadFile(filepath.Join(
		root, "home/user/.claude/projects/test/session.jsonl",
	))
	require.NoError(t, err)
	assert.Equal(t, "legacy compressed", string(body))
	assert.Equal(t, []string{
		"Downloading session archive from devbox",
		"Extracting session archive from devbox",
	}, uniqueProgressDetails(progress))
	assert.Equal(t, int64(compressed.Len()), maxBytesDone(progress))
	assert.Equal(t, int64(compressed.Len()), maxBytesTotal(progress))
}

func TestHTTPSyncRemovesSpooledArchive(t *testing.T) {
	tests := []struct {
		name          string
		archive       []byte
		contentLength int
		status        int
		wantErr       bool
	}{
		{
			name: "after successful extraction",
			archive: buildHTTPTestTar(t, map[string]string{
				"home/user/.claude/projects/test/session.jsonl": "complete",
			}),
		},
		{
			name: "after extraction failure",
			archive: tarWithoutEndMarker(t,
				"home/user/.claude/projects/test/session.jsonl", "truncated"),
			wantErr: true,
		},
		{
			name: "after response body read failure",
			archive: buildHTTPTestTar(t, map[string]string{
				"home/user/.claude/projects/test/session.jsonl": "incomplete response",
			}),
			contentLength: 1 << 20,
			wantErr:       true,
		},
		{
			name:          "after non-success response body read failure",
			archive:       []byte("upstream failure"),
			contentLength: 1 << 20,
			status:        http.StatusBadGateway,
			wantErr:       true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.contentLength > 0 {
					w.Header().Set("Content-Length", strconv.Itoa(tt.contentLength))
				}
				if tt.status > 0 {
					w.WriteHeader(tt.status)
				}
				_, _ = w.Write(tt.archive)
			}))
			t.Cleanup(ts.Close)
			parent := filepath.Join(t.TempDir(), "remote-mirrors")
			mirrorRoot := filepath.Join(parent, "devbox")

			err := (RemoteSync{DB: dbtest.OpenTestDB(t), Host: "devbox", Source: HTTPSource{URL: ts.URL, Client: ts.Client()}}).downloadIntoMirror(
				t.Context(), TargetSet{}, []string{"session.jsonl"},
				false, mirrorRoot,
			)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.status > 0 {
				var statusErr *StatusError
				require.ErrorAs(t, err, &statusErr)
				assert.Equal(t, tt.status, statusErr.Code)
			}
			entries, readErr := os.ReadDir(parent)
			if errors.Is(readErr, os.ErrNotExist) {
				return
			}
			require.NoError(t, readErr)
			for _, entry := range entries {
				assert.NotContains(t, entry.Name(), "agentsview-http-archive-",
					"owned spool artifacts must be removed")
			}
		})
	}
}

func TestHTTPSyncMirrorRetainsPostExtractionSpoolCleanup(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/user/session.jsonl": "complete",
	})
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(ts.Close)
	removeErr := errors.New("spool removal failed")
	removeCalls := 0
	hs := RemoteSync{DB: dbtest.OpenTestDB(t), Host: "devbox", Source: HTTPSource{URL: ts.URL, Client: ts.Client()}, removeArchiveSpool: func(path string) error {
		removeCalls++
		if removeCalls == 1 {
			return removeErr
		}
		return os.RemoveAll(path)
	}}
	mirrorRoot := filepath.Join(t.TempDir(), "mirrors", "devbox")

	err := hs.downloadIntoMirror(
		t.Context(), TargetSet{}, []string{"session.jsonl"},
		false, mirrorRoot,
	)

	require.ErrorIs(t, err, removeErr)
	var owner *downloadedArchiveCleanupError
	require.ErrorAs(t, err, &owner,
		"post-extraction cleanup must remain retryable")
	assert.FileExists(t, filepath.Join(mirrorRoot, "home/user/session.jsonl"))
	require.NoError(t, owner.RetryCleanup())
	assert.Equal(t, 2, removeCalls)
}

func TestHTTPSyncLegacyRetainsCleanupWithoutLeakingExtractedRoot(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/user/session.jsonl": "complete",
	})
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(ts.Close)
	tempParent := t.TempDir()
	setPortableTempDir(t, tempParent)
	removeErr := errors.New("spool removal failed")
	removeCalls := 0
	hs := RemoteSync{DB: dbtest.OpenTestDB(t), Host: "devbox", Source: HTTPSource{URL: ts.URL, Client: ts.Client()}, removeArchiveSpool: func(path string) error {
		removeCalls++
		if removeCalls == 1 {
			return removeErr
		}
		return os.RemoveAll(path)
	}}

	root, err := hs.downloadAndExtract(
		t.Context(), TargetSet{},
	)

	assert.Empty(t, root, "failed cleanup must not transfer root ownership")
	require.ErrorIs(t, err, removeErr)
	var owner *downloadedArchiveCleanupError
	require.ErrorAs(t, err, &owner,
		"post-extraction cleanup must remain retryable")
	require.NoError(t, owner.RetryCleanup())
	entries, readErr := os.ReadDir(tempParent)
	require.NoError(t, readErr)
	assert.Empty(t, entries,
		"retry must release both the spool and extracted legacy root")
}

func TestHTTPSyncLegacyRetainsSpoolWhenExtractionRootCreationFails(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/user/session.jsonl": "complete",
	})
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
		_, _ = w.Write(archive)
	}))
	t.Cleanup(ts.Close)
	validTemp := t.TempDir()
	setPortableTempDir(t, validTemp)
	invalidTemp := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(invalidTemp, []byte("block"), 0o600))
	removeErr := errors.New("spool cleanup failed")
	removeCalls := 0
	hs := RemoteSync{
		DB:     dbtest.OpenTestDB(t),
		Host:   "devbox",
		Source: HTTPSource{URL: ts.URL, Client: ts.Client()},
		Progress: func(p syncpkg.Progress) {
			if p.BytesDone == int64(len(archive)) {
				setPortableTempDir(t, invalidTemp)
			}
		},
		removeArchiveSpool: func(string) error {
			removeCalls++
			if removeCalls == 1 {
				return removeErr
			}
			return nil
		},
	}

	root, err := hs.downloadAndExtract(
		t.Context(), TargetSet{},
	)

	assert.Empty(t, root)
	require.ErrorContains(t, err, "create temp dir")
	require.ErrorIs(t, err, removeErr)
	var owner *downloadedArchiveCleanupError
	require.ErrorAs(t, err, &owner,
		"failed cleanup must retain the downloaded spool")
	require.NoError(t, owner.RetryCleanup())
	assert.Equal(t, 2, removeCalls)
}

func TestHTTPSyncRemovesSpooledArchiveOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	parent := filepath.Join(t.TempDir(), "remote-mirrors")
	stream := &ArchiveStream{Body: &cancelEOFBody{ctx: ctx}}
	hs := RemoteSync{Progress: func(p syncpkg.Progress) {
		if p.BytesDone > 0 {
			cancel()
		}
	}}

	archive, err := hs.downloadArchive(ctx, stream, "Downloading", parent)
	if archive != nil {
		t.Cleanup(func() { require.NoError(t, archive.Close()) })
	}
	require.ErrorIs(t, err, context.Canceled)
	entries, readErr := os.ReadDir(parent)
	require.NoError(t, readErr)
	assert.Empty(t, entries)
}

func TestDownloadArchiveCloseFailureRemovesIsolatedSpool(t *testing.T) {
	closeErr := errors.New("close response body")
	parent := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(parent, "existing"), []byte("keep"), 0o644,
	))
	stream := &ArchiveStream{Body: &closeErrorBody{
		Reader: bytes.NewReader([]byte("wire archive")),
		err:    closeErr,
	}}

	archive, err := (RemoteSync{}).downloadArchive(
		t.Context(), stream, "Downloading", parent,
	)

	assert.Nil(t, archive)
	require.ErrorIs(t, err, closeErr)
	entries, readErr := os.ReadDir(parent)
	require.NoError(t, readErr)
	require.Len(t, entries, 1)
	assert.Equal(t, "existing", entries[0].Name())
}

func TestDownloadedArchiveUsesIsolatedSpoolOutsideMirror(t *testing.T) {
	parent := t.TempDir()
	mirrorRoot := filepath.Join(parent, "devbox")
	require.NoError(t, os.Mkdir(mirrorRoot, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(parent, "existing"), []byte("keep"), 0o644,
	))
	stream := &ArchiveStream{
		Body: io.NopCloser(bytes.NewReader([]byte("wire archive"))),
	}

	archive, err := (RemoteSync{}).downloadArchive(
		t.Context(), stream, "Downloading", parent,
	)
	require.NoError(t, err)
	require.NotNil(t, archive)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })

	tempDir := filepath.Dir(archive.path)
	assert.DirExists(t, tempDir)
	assert.FileExists(t, archive.path)
	assert.Equal(t, parent, filepath.Dir(tempDir))
	assert.NotEqual(t, parent, tempDir)
	assert.False(t, within(mirrorRoot, archive.path),
		"spool must not be created inside the manifest mirror")
	require.NoError(t, archive.Close())
	entries, readErr := os.ReadDir(parent)
	require.NoError(t, readErr)
	require.Len(t, entries, 2)
	assert.Equal(t, []string{"devbox", "existing"},
		[]string{entries[0].Name(), entries[1].Name()})
}

func TestDownloadedArchiveExtractionCancellationMidEntry(t *testing.T) {
	body := make([]byte, 32<<10)
	state := uint32(1)
	for i := range body {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		body[i] = byte(state)
	}
	archiveBytes := buildHTTPTestTar(t, map[string]string{
		"home/user/large-session.jsonl": string(body),
	})
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := gz.Write(archiveBytes)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.Greater(t, compressed.Len(), 1024)
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	zstdArchive := encoder.EncodeAll(archiveBytes, nil)
	require.NoError(t, encoder.Close())

	tests := []struct {
		name     string
		wire     []byte
		encoding ArchiveEncoding
	}{
		{name: "plain", wire: archiveBytes},
		{name: "gzip", wire: compressed.Bytes(), encoding: ArchiveEncodingGzip},
		{name: "zstd", wire: zstdArchive, encoding: ArchiveEncodingZstd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spoolParent := t.TempDir()
			spoolDir := filepath.Join(spoolParent, "agentsview-http-archive-test")
			require.NoError(t, os.Mkdir(spoolDir, 0o700))
			require.NoError(t, os.WriteFile(
				filepath.Join(spoolDir, "owned"), []byte("spool"), 0o600,
			))
			reached := make(chan struct{})
			release := make(chan struct{})
			reader := &gatedArchiveReader{
				r:         bytes.NewReader(tt.wire),
				gateAfter: 768,
				reached:   reached,
				release:   release,
			}
			archive := &downloadedArchive{
				dir:      spoolDir,
				path:     filepath.Join(spoolDir, "archive"),
				encoding: tt.encoding,
				open:     func() (io.ReadCloser, error) { return reader, nil },
			}
			t.Cleanup(func() { require.NoError(t, archive.Close()) })
			dst := filepath.Join(t.TempDir(), "extracted")
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			released := false
			t.Cleanup(func() {
				if !released {
					close(release)
				}
			})
			errCh := make(chan error, 1)
			go func() {
				errCh <- archive.extract(ctx, dst, nil, "Extracting")
			}()

			select {
			case <-reached:
			case <-time.After(backgroundWaitTimeout):
				require.FailNow(t, "timed out waiting for extraction to enter file body")
			}
			cancel()
			close(release)
			released = true
			select {
			case err := <-errCh:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(backgroundWaitTimeout):
				require.FailNow(t, "timed out waiting for canceled extraction")
			}
			assert.NoFileExists(t, filepath.Join(dst, "home/user/large-session.jsonl"))
			require.NoError(t, archive.Close())
			assert.NoDirExists(t, spoolDir)
		})
	}
}

func TestPrepareHTTPSyncCancellationReleasesMirrorOwnership(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "large.jsonl",
		time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
		strings.Repeat("entry\n", 4096))
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	ctx, cancel := context.WithCancel(t.Context())
	extractionStarted := false
	hs.Progress = func(p syncpkg.Progress) {
		if strings.HasPrefix(p.Detail, "Extracting ") {
			extractionStarted = true
			cancel()
		}
	}

	prepared, err := hs.Prepare(ctx)

	assert.Nil(t, prepared)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, extractionStarted)
	mirrorRoot := MirrorDir(dataDir, "devbox")
	assertMirrorUnlocked(t, mirrorRoot)
	entries, readErr := os.ReadDir(filepath.Dir(mirrorRoot))
	require.NoError(t, readErr)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), "agentsview-http-archive-",
			"canceled preparation must release its spool ownership")
	}
}

func TestHTTPSyncLegacyCancellationCleansOwnedRoots(t *testing.T) {
	archive := buildHTTPTestTar(t, map[string]string{
		"home/user/large-session.jsonl": strings.Repeat("entry\n", 4096),
	})
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, err := gz.Write(archive)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	ts := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		_, _ = w.Write(compressed.Bytes())
	}))
	t.Cleanup(ts.Close)
	tempParent := t.TempDir()
	setPortableTempDir(t, tempParent)
	ctx, cancel := context.WithCancel(t.Context())
	hs := RemoteSync{
		DB:     dbtest.OpenTestDB(t),
		Host:   "devbox",
		Source: HTTPSource{URL: ts.URL, Client: ts.Client()},
		Progress: func(p syncpkg.Progress) {
			if strings.HasPrefix(p.Detail, "Extracting ") {
				cancel()
			}
		},
	}

	root, err := hs.downloadAndExtract(ctx, TargetSet{})

	assert.Empty(t, root)
	require.ErrorIs(t, err, context.Canceled)
	entries, readErr := os.ReadDir(tempParent)
	require.NoError(t, readErr)
	assert.Empty(t, entries,
		"canceled legacy extraction must remove its spool and extraction root")
}

type cancelEOFBody struct {
	ctx  context.Context
	sent bool
}

func (b *cancelEOFBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "partial response"), nil
	}
	<-b.ctx.Done()
	return 0, io.EOF
}

func (*cancelEOFBody) Close() error { return nil }

type closeErrorBody struct {
	io.Reader
	err error
}

func (b *closeErrorBody) Close() error { return b.err }

type gatedArchiveReader struct {
	r         *bytes.Reader
	gateAfter int
	read      int
	reached   chan struct{}
	release   chan struct{}
	gated     bool
}

func (r *gatedArchiveReader) Read(p []byte) (int, error) {
	if r.read >= r.gateAfter && !r.gated {
		r.gated = true
		close(r.reached)
		<-r.release
	}
	if len(p) > 256 {
		p = p[:256]
	}
	n, err := r.r.Read(p)
	r.read += n
	return n, err
}

func (*gatedArchiveReader) Close() error { return nil }

func progressDetails(progress []syncpkg.Progress) []string {
	out := make([]string, 0, len(progress))
	for _, p := range progress {
		if p.Detail != "" {
			out = append(out, p.Detail)
		}
	}
	return out
}

func uniqueProgressDetails(progress []syncpkg.Progress) []string {
	var out []string
	for _, detail := range progressDetails(progress) {
		if len(out) == 0 || out[len(out)-1] != detail {
			out = append(out, detail)
		}
	}
	return out
}

func maxBytesDone(progress []syncpkg.Progress) int64 {
	var maximum int64
	for _, p := range progress {
		if p.BytesDone > maximum {
			maximum = p.BytesDone
		}
	}
	return maximum
}

func maxBytesTotal(progress []syncpkg.Progress) int64 {
	var maximum int64
	for _, p := range progress {
		if p.BytesTotal > maximum {
			maximum = p.BytesTotal
		}
	}
	return maximum
}

func buildHTTPTestTar(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mtime := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	for name, body := range files {
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(body)),
			ModTime: mtime,
		}
		require.NoError(t, tw.WriteHeader(hdr))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// mirrorTestRemote is a fake remote daemon backed by a real directory
// tree, serving targets/manifest/archive with the same package
// functions the real server uses.
type mirrorTestRemote struct {
	dir               string // remote-side agent dir (absolute)
	targets           TargetSet
	archiveRequests   []ArchiveRequest
	archiveBody       []byte
	onArchive         func(ArchiveRequest)
	manifestStatus    int    // 0 = serve manifest; else respond with this status
	manifestHTML      bool   // true = mimic an old daemon's SPA catch-all
	onManifest        func() // called before serving a manifest response
	onManifestRequest func(*http.Request)
	deltaStatus       int
	// serveManifest and serveArchive, when set, replace the default
	// response for that endpoint. Set them before any request: the server
	// is already accepting connections, so swapping ts.Config.Handler
	// instead races with a request from another process.
	serveManifest http.HandlerFunc
	serveArchive  http.HandlerFunc
	ts            *httptest.Server
}

func newMirrorTestRemote(t *testing.T) *mirrorTestRemote {
	t.Helper()
	remote := &mirrorTestRemote{
		dir: filepath.Join(t.TempDir(), "claude-projects"),
	}
	require.NoError(t, os.MkdirAll(remote.dir, 0o755))
	remote.targets = TargetSet{
		Dirs: map[parser.AgentType][]string{parser.AgentClaude: {remote.dir}},
	}
	remote.ts = newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			if !assert.NoError(t, json.MarshalWrite(w, remote.targets)) {
				return
			}
		case "/api/v1/remote-sync/manifest":
			if remote.serveManifest != nil {
				remote.serveManifest(w, r)
				return
			}
			if remote.onManifest != nil {
				remote.onManifest()
			}
			if remote.onManifestRequest != nil {
				remote.onManifestRequest(r)
			}
			if remote.manifestStatus != 0 {
				http.Error(w, "no manifest here", remote.manifestStatus)
				return
			}
			if remote.manifestHTML {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(
					"<!doctype html><html><body>spa</body></html>",
				))
				return
			}
			// Mirror the real handler: build the manifest from the
			// requested targets; BuildManifest itself refuses targets
			// the manifest cannot model, which the handler surfaces as
			// 501 so the client falls back to the full archive.
			var req TargetSet
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
				return
			}
			manifest, err := BuildManifest(r.Context(), req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotImplemented)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			if !assert.NoError(t, json.MarshalWrite(gz, manifest)) {
				return
			}
			if !assert.NoError(t, gz.Close()) {
				return
			}
		case "/api/v1/remote-sync/archive":
			if remote.serveArchive != nil {
				remote.serveArchive(w, r)
				return
			}
			var req ArchiveRequest
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
				return
			}
			remote.archiveRequests = append(remote.archiveRequests, req)
			if remote.onArchive != nil {
				remote.onArchive(req)
			}
			if remote.deltaStatus != 0 && req.DeltaFiles != nil {
				http.Error(w, "delta failed", remote.deltaStatus)
				return
			}
			// Serve the requested target subset, as the real handler
			// does after SelectAllowedTargets.
			w.Header().Set("Content-Type", "application/x-tar")
			if remote.archiveBody != nil {
				_, _ = w.Write(remote.archiveBody)
				return
			}
			if req.DeltaFiles != nil {
				assert.NoError(t, WriteArchiveFiles(r.Context(),
					w, remote.targets, req.DeltaFiles))
			} else {
				assert.NoError(t, WriteArchive(r.Context(), w, req.TargetSet))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remote.ts.Close)
	return remote
}

// addFileScopedAgent registers a second agent whose targets are file
// scoped, mimicking Windsurf's curated export, and returns the remote
// file path. The file's content never parses as a session; partition
// tests assert transfer behavior, and Windsurf import correctness is
// covered by the server and sync tests.
func (r *mirrorTestRemote) addFileScopedAgent(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(r.dir), "scoped-agent")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "export.txt")
	require.NoError(t, os.WriteFile(path, []byte("file-scoped export\n"), 0o644))
	r.targets.Dirs[parser.AgentGemini] = []string{dir}
	r.targets.Files = map[parser.AgentType][]string{
		parser.AgentGemini: {path},
	}
	return path
}

func (r *mirrorTestRemote) addWindsurfFileScopedAgent(t *testing.T) string {
	t.Helper()
	return r.addWindsurfWorkspace(t, "replay")
}

func (r *mirrorTestRemote) addWindsurfWorkspace(t *testing.T, name string) string {
	t.Helper()

	userRoot := filepath.Join(filepath.Dir(r.dir), "Windsurf", "User")
	workspaceDir := filepath.Join(
		userRoot, "workspaceStorage", "workspace-"+name,
	)
	require.NoError(t, os.MkdirAll(workspaceDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(workspaceDir, "workspace.json"),
		[]byte(`{"folder":"file:///work/`+name+`"}`), 0o600,
	))
	stateDB := filepath.Join(workspaceDir, windsurf.WindsurfStateDBName)
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(
		t.Context(),
		`INSERT INTO ItemTable (key, value) VALUES (?, ?)`,
		"workbench.panel.aichat.view.aichat.chatdata",
		`{"version":1,"sessionId":"`+name+`-session","requests":[{"requestId":"request-1","message":{"text":"Question"},"response":[{"value":"Imported reply"}],"timestamp":1710000000000}]}`,
	)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	resolved := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentWindsurf: {userRoot},
		},
	})
	r.targets.Dirs[parser.AgentWindsurf] = resolved.Dirs[parser.AgentWindsurf]
	if r.targets.Files == nil {
		r.targets.Files = make(map[parser.AgentType][]string)
	}
	r.targets.Files[parser.AgentWindsurf] = resolved.Files[parser.AgentWindsurf]
	return stateDB
}

// writeSession writes a session file with one user message per text.
// Message timestamps are deterministic, so writing the same file again
// with the previous texts plus new ones is a byte-identical prefix
// append — the realistic mutation for JSONL session files, and one the
// engine's incremental parse handles.
func (r *mirrorTestRemote) writeSession(
	t *testing.T, name string, mtime time.Time, userTexts ...string,
) string {
	t.Helper()

	dir := filepath.Join(r.dir, "test-project")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	builder := testjsonl.NewSessionBuilder()
	for i, text := range userTexts {
		ts := time.Date(2024, 1, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339)
		builder = builder.AddClaudeUser(ts, text)
	}
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(builder.String()), 0o644))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	return path
}

func newMirrorSync(t *testing.T, remote *mirrorTestRemote, dataDir string) (*archivedb.DB, RemoteSync) {
	t.Helper()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	return database, RemoteSync{
		Host:    "devbox",
		Source:  HTTPSource{URL: remote.ts.URL, Token: "remote-token"},
		DataDir: dataDir,
		DB:      database,
	}
}

func TestHTTPMirrorJournalRetiresAfterActiveImport(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl", time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "journal import")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))

	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	disarmed, err := loadMirrorChangeJournal(journalPath)
	require.NoError(t, err)
	require.NotEmpty(t, disarmed.Entries)
	assert.Empty(t, disarmed.FullImportReason,
		"bootstrap is run-scoped rather than persisted journal state")
	for _, entry := range disarmed.Entries {
		assert.False(t, entry.InvalidateCache)
	}

	stats, err := prepared.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, JournalRetired, stats.JournalOutcome)
	assert.NoFileExists(t, journalPath)
}

func TestHTTPUnchangedMirrorBackfillsAntigravityTitles(t *testing.T) {
	for _, mode := range []string{"stale sidecar", "verification write failure", "unreadable titles"} {
		t.Run(mode, func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentAntigravity: {remote.dir}}
			dbtest.WriteAntigravityTitleTranscript(t, remote.dir, "hello")
			store := dbtest.SetAntigravityTitle(t, remote.dir, "Saved title")

			database, hs := newMirrorSync(t, remote, t.TempDir())
			first, err := hs.Run(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, first.SessionsSynced)
			const sessionID = "devbox~antigravity:" + dbtest.AntigravityTitleID
			sidecar := mirrorAntigravityTitlesPath(MirrorDir(hs.DataDir, hs.Host))
			journalWrites := 0
			hs.runPrepare = func(ctx context.Context) (*PreparedRemote, error) {
				return hs.prepare(ctx, func(prepared *PreparedRemote) {
					replace := prepared.replaceJournal
					prepared.replaceJournal = func(path string, journal MirrorChangeJournal) error {
						journalWrites++
						return replace(path, journal)
					}
				})
			}
			switch mode {
			case "stale sidecar":
				// Older imports kept the title store in the mirror but left sessions untitled.
				require.NoError(t, database.RefreshNativeSessionName(t.Context(), sessionID, nil))
				require.NoError(t, os.Remove(sidecar))
				before, err := database.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotNil(t, before)
				require.Nil(t, before.SessionName)
				version, err := database.RemoteImportDataVersion(t.Context(), hs.Host)
				require.NoError(t, err)
				require.Equal(t, db.CurrentDataVersion(), version)
				requests := len(remote.archiveRequests)

				second, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 1, second.SessionsSynced)
				assert.Empty(t, second.FullReason)
				assert.Zero(t, second.FilesDiscovered)
				assert.Zero(t, second.FilesProcessed)
				assert.Len(t, remote.archiveRequests, requests)
				after, err := database.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotNil(t, after)
				assert.Equal(t, new("Saved title"), after.SessionName)
				journalWrites = 0
				third, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, SyncStats{}, third)
				assert.Zero(t, journalWrites)
				assert.Len(t, remote.archiveRequests, requests)
				for _, data := range []string{"{", "{}"} {
					require.NoError(t, os.WriteFile(sidecar, []byte(data), 0o600))
					require.NoError(t, database.RefreshNativeSessionName(t.Context(), sessionID, nil))
					backfill, err := hs.Run(t.Context())
					require.NoError(t, err)
					assert.Equal(t, 1, backfill.SessionsSynced)
					session, err := database.GetSessionFull(t.Context(), sessionID)
					require.NoError(t, err)
					assert.Equal(t, new("Saved title"), session.SessionName)
					raw, err := os.ReadFile(sidecar)
					require.NoError(t, err)
					var record antigravityTitleVerification
					require.NoError(t, json.Unmarshal(raw, &record))
					assert.Equal(t, 2, record.Version)
					idle, err := hs.Run(t.Context())
					require.NoError(t, err)
					assert.Equal(t, SyncStats{}, idle)
				}

				newer := []byte(`{"version":3,"states":{}}`)
				require.NoError(t, os.WriteFile(sidecar, newer, 0o600))
				_, err = hs.Run(t.Context())
				require.NoError(t, err)
				unchanged, err := os.ReadFile(sidecar)
				require.NoError(t, err)
				assert.Equal(t, newer, unchanged)
				dbtest.SetAntigravityTitle(t, remote.dir, "Later title")
				updated, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 1, updated.SessionsSynced)
				unchanged, err = os.ReadFile(sidecar)
				require.NoError(t, err)
				assert.Equal(t, newer, unchanged)
				require.NoError(t, os.Remove(sidecar))
				fourth, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Zero(t, fourth.SessionsSynced)
				after, err = database.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				require.NotNil(t, after)
				assert.Equal(t, new("Later title"), after.SessionName)

			case "verification write failure":
				require.NoError(t, database.RefreshNativeSessionName(t.Context(), sessionID, nil))
				require.NoError(t, os.Remove(sidecar))
				require.NoError(t, os.Mkdir(sidecar, 0o700))
				requests := len(remote.archiveRequests)
				stats, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 1, stats.SessionsSynced)
				assert.Zero(t, stats.FilesDiscovered)
				assert.Zero(t, stats.FilesProcessed)
				assert.Len(t, remote.archiveRequests, requests)
				assert.Equal(t, JournalRetired, stats.JournalOutcome)
				session, err := database.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, new("Saved title"), session.SessionName)
				require.NoError(t, os.Remove(sidecar))
				_, err = hs.Run(t.Context())
				require.NoError(t, err)
				idle, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, SyncStats{}, idle)
			case "unreadable titles":
				mirrorStore, err := safeRemappedRemotePath(MirrorDir(hs.DataDir, hs.Host), store)
				require.NoError(t, err)
				savedStore, err := os.ReadFile(mirrorStore)
				require.NoError(t, err)
				info, err := os.Stat(mirrorStore)
				require.NoError(t, err)
				// Keep manifest markers so the import reads the damaged mirror without fetching a replacement.
				damaged := bytes.Clone(savedStore)
				// Corrupt the first B-tree page after SQLite's 100-byte database header.
				clear(damaged[100:])
				require.NoError(t, os.WriteFile(mirrorStore, damaged, 0o600))
				require.NoError(t, os.Chtimes(mirrorStore, info.ModTime(), info.ModTime()))
				require.NoError(t, os.Remove(sidecar))
				unreadable, err := hs.Run(t.Context())
				require.ErrorContains(t, err, "remote import processing incomplete")
				assert.Equal(t, 1, unreadable.Failed)
				requests := len(remote.archiveRequests)
				journalWrites = 0
				idle, err := hs.Run(t.Context())
				require.ErrorContains(t, err, "remote import processing incomplete")
				assert.Equal(t, 1, idle.Failed)
				assert.Equal(t, 0, idle.SessionsSynced)
				assert.Positive(t, journalWrites)
				assert.Len(t, remote.archiveRequests, requests)
				require.NoError(t, database.RefreshNativeSessionName(t.Context(), sessionID, nil))
				require.NoError(t, os.WriteFile(mirrorStore, savedStore, 0o600))
				require.NoError(t, os.Chtimes(mirrorStore, info.ModTime(), info.ModTime()))
				retried, err := hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, 1, retried.SessionsSynced)
				assert.Zero(t, retried.FilesDiscovered)
				assert.Zero(t, retried.FilesProcessed)
				assert.Len(t, remote.archiveRequests, requests)
				session, err := database.GetSessionFull(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, new("Saved title"), session.SessionName)
				idle, err = hs.Run(t.Context())
				require.NoError(t, err)
				assert.Equal(t, SyncStats{}, idle)
			}
		})
	}
}

func TestHTTPUnchangedMirrorBackfillsAntigravityCLITitles(t *testing.T) {
	remote := newMirrorTestRemote(t)
	cliRoot := filepath.Join(remote.dir, "instance-a", "antigravity-acp")
	conversations := filepath.Join(cliRoot, "conversations")
	require.NoError(t, os.MkdirAll(conversations, 0o700))
	dbPath := filepath.Join(conversations, dbtest.AntigravityTitleID+".db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	dbtest.WriteAntigravityTitleTranscript(t, cliRoot, "hello")
	dbtest.SetAntigravityTitle(t, cliRoot, "Saved CLI title")
	remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentAntigravityCLI: {cliRoot}}

	database, hs := newMirrorSync(t, remote, t.TempDir())
	first, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, first.SessionsSynced)
	const sessionID = "devbox~antigravity-cli:" + dbtest.AntigravityTitleID
	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new("Saved CLI title"), session.SessionName)

	// Simulate an existing mirror from before Antigravity CLI title import:
	// the title store is already mirrored, the session is untitled, and the
	// verification sidecar is missing.
	sidecar := mirrorAntigravityTitlesPath(MirrorDir(hs.DataDir, hs.Host))
	require.NoError(t, database.RefreshNativeSessionName(t.Context(), sessionID, nil))
	require.NoError(t, os.Remove(sidecar))
	requests := len(remote.archiveRequests)

	backfill, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, backfill.SessionsSynced)
	assert.Empty(t, backfill.FullReason)
	assert.Zero(t, backfill.FilesDiscovered)
	assert.Zero(t, backfill.FilesProcessed)
	assert.Len(t, remote.archiveRequests, requests)
	session, err = database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, new("Saved CLI title"), session.SessionName)

	idle, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SyncStats{}, idle)

	dbtest.SetAntigravityTitle(t, cliRoot, "Renamed CLI title")
	updated, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, updated.SessionsSynced)
	session, err = database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, new("Renamed CLI title"), session.SessionName)
}

func TestHTTPAntigravityCLISummaryMetadataChangeRefreshesSession(t *testing.T) {
	const parentID = "cccccccc-dddd-eeee-ffff-000000000000"
	remote := newMirrorTestRemote(t)
	cliRoot := filepath.Join(remote.dir, "instance-a", "antigravity-acp")
	conversations := filepath.Join(cliRoot, "conversations")
	require.NoError(t, os.MkdirAll(conversations, 0o700))
	dbPath := filepath.Join(conversations, dbtest.AntigravityTitleID+".db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	dbtest.WriteAntigravityTitleTranscript(t, cliRoot, "hello")

	writeSummary := func(title, workspaceURI, parent string) {
		t.Helper()
		storePath := filepath.Join(cliRoot, parser.AntigravitySummariesDBName)
		sconn, openErr := sql.Open("sqlite3", storePath)
		require.NoError(t, openErr)
		defer func() { require.NoError(t, sconn.Close()) }()
		_, execErr := sconn.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			workspace_uris TEXT NOT NULL DEFAULT '[]',
			parent_conversation_id TEXT NOT NULL DEFAULT ''
		)`)
		require.NoError(t, execErr)
		_, execErr = sconn.ExecContext(t.Context(),
			`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?)
			 ON CONFLICT(conversation_id) DO UPDATE SET
			   title = excluded.title,
			   workspace_uris = excluded.workspace_uris,
			   parent_conversation_id = excluded.parent_conversation_id`,
			dbtest.AntigravityTitleID, title, workspaceURI, parent,
		)
		require.NoError(t, execErr)
	}
	writeSummary("Initial title", `["file:///remote/old-proj"]`, "")
	remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentAntigravityCLI: {cliRoot}}

	database, hs := newMirrorSync(t, remote, t.TempDir())
	first, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, first.SessionsSynced)
	const sessionID = "devbox~antigravity-cli:" + dbtest.AntigravityTitleID
	before, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Equal(t, "old_proj", before.Project)
	assert.Nil(t, before.ParentSessionID)
	assert.Equal(t, new("Initial title"), before.SessionName)

	// Changing only workspace and parent in conversation_summaries.db must
	// refresh the archived session on the next delta sync.
	writeSummary("Initial title", `["file:///remote/new-proj"]`, parentID)
	metaDelta, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Empty(t, metaDelta.FullReason)
	assert.Equal(t, 1, metaDelta.FilesProcessed)
	assert.Zero(t, metaDelta.FallbackProviders)
	afterMeta, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, afterMeta)
	assert.Equal(t, "new_proj", afterMeta.Project)
	assert.Equal(t, new("devbox~antigravity-cli:"+parentID), afterMeta.ParentSessionID)
	assert.Equal(t, "subagent", afterMeta.RelationshipType)
	assert.Equal(t, new("Initial title"), afterMeta.SessionName)

	// Subsequent title-only edit still avoids reparsing the transcript.
	writeSummary("Renamed title", `["file:///remote/new-proj"]`, parentID)
	titleDelta, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Empty(t, titleDelta.FullReason)
	assert.Zero(t, titleDelta.FilesProcessed)
	assert.Zero(t, titleDelta.FallbackProviders)
	afterTitle, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, new("Renamed title"), afterTitle.SessionName)
	assert.Equal(t, afterMeta.FileHash, afterTitle.FileHash)

	idle, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SyncStats{}, idle)
}

func TestHTTPAntigravityAppliedStatesCoverMultipleRoots(t *testing.T) {
	remote := newMirrorTestRemote(t)
	var roots []string
	for i := range 2 {
		root := filepath.Join(remote.dir, fmt.Sprintf("root-%d", i))
		require.NoError(t, os.MkdirAll(root, 0o755))
		home := root
		if i == 0 {
			home = filepath.Join(root, "home")
			require.NoError(t, os.MkdirAll(home, 0o755))
		}
		dbtest.SetAntigravityTitle(t, home, "Saved title")
		roots = append(roots, home)
	}
	dbtest.WriteAntigravityTitleTranscript(t, roots[0], "hello")
	remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentAntigravity: roots, parser.AgentClaude: {remote.dir}}
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	sidecar := mirrorAntigravityTitlesPath(MirrorDir(hs.DataDir, hs.Host))
	raw, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	var record antigravityTitleVerification
	require.NoError(t, json.Unmarshal(raw, &record))
	assert.Len(t, record.States, 2)
	session, err := database.GetSessionFull(t.Context(), "devbox~antigravity:"+dbtest.AntigravityTitleID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new("Saved title"), session.SessionName)
	journalWrites := 0
	hs.runPrepare = func(ctx context.Context) (*PreparedRemote, error) {
		return hs.prepare(ctx, func(prepared *PreparedRemote) {
			replace := prepared.replaceJournal
			prepared.replaceJournal = func(path string, journal MirrorChangeJournal) error {
				journalWrites++
				return replace(path, journal)
			}
		})
	}
	idle, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SyncStats{}, idle)
	assert.Zero(t, journalWrites)
	remote.writeSession(t, "unrelated.jsonl", time.Now(), "unrelated provider")
	var titleReads, archiveTitleReads atomic.Int64
	ctx := parser.WithSharedContainerScanObserver(t.Context(), func() { titleReads.Add(1) })
	reader := database.Reader()
	var conns []*sql.Conn
	// Cover every archive reader so the import cannot bypass the query spy.
	for range 4 {
		conn, err := reader.Conn(t.Context())
		require.NoError(t, err)
		conns = append(conns, conn)
		require.NoError(t, conn.Raw(func(raw any) error {
			raw.(interface {
				RegisterAuthorizer(func(int, string, string, string) int)
			}).RegisterAuthorizer(func(op int, table, column, _ string) int {
				if op == sqlite3.SQLITE_READ && table == "sessions" && column == "session_name" {
					archiveTitleReads.Add(1)
				}
				return sqlite3.SQLITE_OK
			})
			return nil
		}))
	}
	for _, conn := range conns {
		require.NoError(t, conn.Close())
	}
	delta, err := hs.Run(ctx)
	require.NoError(t, err)
	assert.Empty(t, delta.FullReason)
	assert.Equal(t, 1, delta.FilesProcessed)
	assert.Zero(t, titleReads.Load())
	assert.Equal(t, int64(1), archiveTitleReads.Load(), "the unrelated session has one name lookup; unchanged Antigravity stores add none")
	remote.targets.Dirs[parser.AgentAntigravity] = roots[:1]
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	idle, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, SyncStats{}, idle)
}

func TestHTTPAntigravityClosedWALWriterSkipsIdleArchives(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentAntigravity: {remote.dir}}
	dbtest.WriteAntigravityTitleTranscript(t, remote.dir, "hello")
	store := dbtest.SetAntigravityTitle(t, remote.dir, "Saved title")
	writer, err := sql.Open("sqlite3", store)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), "PRAGMA journal_mode = WAL")
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), "UPDATE conversation_summaries SET title = 'WAL title'")
	require.NoError(t, err)
	_, hs := newMirrorSync(t, remote, t.TempDir())
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	reader, err := sql.Open("sqlite3", sqliteReadOnlyDSN(store))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	var count int
	require.NoError(t, reader.QueryRowContext(t.Context(), "SELECT count(*) FROM conversation_summaries").Scan(&count))
	wal, err := os.Stat(store + "-wal")
	require.NoError(t, err)
	require.LessOrEqual(t, wal.Size(), int64(32))
	// Reader WAL timestamps can advance without a writer changing any titles.
	remote.onManifest = func() {
		mtime := time.Now().Add(time.Second)
		assert.NoError(t, os.Chtimes(store+"-wal", mtime, mtime))
	}
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	requests := len(remote.archiveRequests)
	for range 3 {
		idle, err := hs.Run(t.Context())
		require.NoError(t, err)
		assert.Equal(t, SyncStats{}, idle)
		assert.Len(t, remote.archiveRequests, requests)
	}
}

func TestHTTPUnchangedMirrorImportsIntoNewDatabaseGeneration(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(
		t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC),
		"generation refresh",
	)
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	first, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, first.SessionsSynced)

	replacement, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "replacement.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, replacement.Close()) })
	require.NoError(t, replacement.CopySyncStateFrom(t.Context(), database.Path()))
	require.NoError(t, replacement.CopySessionMetadataFrom(t.Context(), database.Path()))
	hs.DB = replacement

	second, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportDataRebuild, second.FullReason)
	assert.Equal(t, 1, second.SessionsSynced,
		"an unchanged mirror must populate a replacement database")
	messages, err := replacement.GetMessages(
		t.Context(), "devbox~session", 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "generation refresh", messages[0].Content)
}

func TestHTTPCompatibilityVersionDoesNotForceFullImport(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl", time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "unchanged")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), hs.Host, db.ImageTextDataVersion-1))
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	require.NotNil(t, prepared.mirrorImport)
	if db.ScopedDataVersionProviders(db.ImageTextDataVersion-1, db.CurrentDataVersion()) == nil {
		t.Skip("a later data version requires a full rebuild")
	}
	assert.Empty(t, prepared.mirrorImport.fullReason)
	assert.False(t, prepared.mirrorImport.journal.FullImport)
	assert.False(t, prepared.mirrorImport.pending.Stats.PruneHostWideScope)
}

func TestHTTPMirrorJournalFlipFailureRetainsArmedWork(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remotePath := remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "flip retry")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		hs.Host, map[string]int64{remotePath: 1},
	))
	flipErr := errors.New("journal flip sentinel")
	writeCalls := 0
	var details []string
	hs.Progress = func(progress syncpkg.Progress) {
		if progress.Detail != "" {
			details = append(details, progress.Detail)
		}
	}

	prepared, err := hs.prepare(t.Context(), func(prepared *PreparedRemote) {
		replace := prepared.replaceJournal
		prepared.replaceJournal = func(path string, journal MirrorChangeJournal) error {
			writeCalls++
			if writeCalls == 2 {
				return flipErr
			}
			return replace(path, journal)
		}
	})
	require.ErrorIs(t, err, flipErr)
	assert.Nil(t, prepared)
	journal, loadErr := loadMirrorChangeJournal(
		mirrorJournalPath(MirrorDir(dataDir, hs.Host)),
	)
	require.NoError(t, loadErr)
	require.Len(t, journal.Entries, 1)
	assert.True(t, journal.Entries[0].InvalidateCache)
	cache, cacheErr := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, cacheErr)
	assert.Empty(t, cache, "pruning is durable before the failed flip")
	page, listErr := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, listErr)
	assert.Empty(t, page.Sessions)
	assert.Contains(t, strings.Join(details, "\n"),
		string(JournalAbortedBeforeProcessing))

	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, JournalRetired, stats.JournalOutcome)
	assert.Equal(t, 1, stats.SessionsSynced)
}

func TestHTTPMirrorJournalRetirementFailureIsObservable(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "retirement")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	retireErr := errors.New("retirement sentinel")
	prepared.retireJournal = func(string) error { return retireErr }

	stats, err := prepared.ImportActive(t.Context())
	require.ErrorIs(t, err, retireErr)
	assert.Equal(t, JournalRetirementFailed, stats.JournalOutcome)
	assert.FileExists(t, mirrorJournalPath(MirrorDir(dataDir, hs.Host)))
}

func TestHTTPMirrorJournalCancellationIsObservable(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "cancel")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stats, err := prepared.ImportActive(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, JournalCancelled, stats.JournalOutcome)
	assert.FileExists(t, mirrorJournalPath(MirrorDir(dataDir, hs.Host)))
}

func TestHTTPMirrorJournalCancellationAfterExecuteIsObservable(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "late cancel")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	ctx := newCancelAfterNextErrContext(t.Context())
	prepared.mirrorImport.pending.save = func(
		*archivedb.DB, *syncpkg.Engine, remotePathMap,
	) error {
		ctx.arm()
		return nil
	}

	stats, err := prepared.ImportActive(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, JournalCancelled, stats.JournalOutcome)
	assert.Equal(t, JournalCancelled, prepared.mirrorImport.outcome)
	assert.FileExists(t, mirrorJournalPath(MirrorDir(dataDir, hs.Host)))
}

func cancelAfterMirrorWrites(t *testing.T, hs RemoteSync) SyncStats {
	t.Helper()
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	prepared.mirrorImport.pending.save = func(*archivedb.DB, *syncpkg.Engine, remotePathMap) error {
		cancel() // The writes committed, but the journal has not retired.
		return nil
	}
	stats, err := prepared.ImportActive(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, JournalCancelled, stats.JournalOutcome)
	require.NoError(t, prepared.Close())
	return stats
}

func TestHTTPMirrorResumesCommittedSources(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"exact", "provider", "full", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			remote := newMirrorTestRemote(t)
			stamp := time.Unix(1700000000, 0)
			remote.writeSession(t, "one.jsonl", stamp, "original")
			remote.writeSession(t, "two.jsonl", stamp, "unchanged")
			database, hs := newMirrorSync(t, remote, t.TempDir())
			_, err := hs.Run(t.Context())
			require.NoError(t, err)

			switch mode {
			case "exact":
				remote.writeSession(t, "one.jsonl", stamp, "edited once")
				remote.writeSession(t, "two.jsonl", stamp, "also edited")
			case "provider":
				// Version 291 changed the Claude parser.
				require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), hs.Host, 290))
			case "full":
				hs.Full = true
			case "overflow":
				require.NoError(t, replaceMirrorChangeJournal(
					mirrorJournalPath(MirrorDir(hs.DataDir, hs.Host)), overflowMirrorChangeJournal(),
				))
			}
			require.Equal(t, 2, cancelAfterMirrorWrites(t, hs).SessionsSynced)

			// Rewrite an earlier message while growing the file at the same mtime.
			remote.writeSession(t, "one.jsonl", stamp, "edited twice", "new message")
			remote.writeSession(t, "three.jsonl", stamp, "new session")
			hs.Full = false
			stats, err := hs.Run(t.Context())
			require.NoError(t, err)
			assert.Equal(t, JournalRetired, stats.JournalOutcome)
			assert.Equal(t, 2, stats.SessionsSynced, "only the rewrite and new session need importing")
			messages, err := database.GetMessages(t.Context(), hs.Host+"~one", 0, 10, true)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, "edited twice", messages[0].Content)
			assert.Equal(t, "new message", messages[1].Content)
		})
	}
}

func TestHTTPMirrorResumeAfterBusySave(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "one.jsonl", time.Unix(1700000000, 0), "original")
	_, hs := newMirrorSync(t, remote, t.TempDir())
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	m := prepared.mirrorImport
	pass, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.pending.save = func(*archivedb.DB, *syncpkg.Engine, remotePathMap) error {
		cancel()
		return nil
	}
	stats, err := m.pending.Execute(pass)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, stats.SessionsSynced)
	m.outcome = stats.JournalOutcome
	synctest.Test(t, func(t *testing.T) {
		free := time.After(2 * time.Minute)
		acquired := false
		ctx := syncpkg.WithWriteTurn(pass, func(lockCtx context.Context) (func(), error) {
			select {
			case <-lockCtx.Done():
				return nil, lockCtx.Err()
			case <-free:
				acquired = true
				return func() {}, nil
			}
		})
		// The import exhausted its grace period waiting for another save.
		_, err := syncpkg.HoldWriteTurn(context.WithoutCancel(ctx))
		require.ErrorIs(t, err, context.Canceled)
		prepared.finishCheckpoint(ctx)
		assert.True(t, acquired, "saving the checkpoint must acquire the archive write lock")
	})
	require.NoError(t, prepared.Close())
	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Zero(t, stats.SessionsSynced)
}

func TestHTTPMirrorResumeRetriesFailedWriteWithExistingRow(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	stamp := time.Unix(1700000000, 0)
	for _, name := range []string{"healthy.jsonl", "retry.jsonl"} {
		remote.writeSession(t, name, stamp, "original")
	}
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_one_write BEFORE INSERT ON sessions
		WHEN NEW.id LIKE '%~retry'
		BEGIN SELECT RAISE(FAIL, 'injected failure'); END;`)
	require.NoError(t, err)
	for _, name := range []string{"healthy.jsonl", "retry.jsonl"} {
		remote.writeSession(t, name, stamp, "edited", "new message")
	}
	partial, err := hs.Run(t.Context())
	require.Error(t, err)
	require.Equal(t, JournalProcessingFailures, partial.JournalOutcome)
	require.Equal(t, 1, partial.SessionsSynced)
	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_one_write")
	require.NoError(t, err)
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, JournalRetired, stats.JournalOutcome)
	assert.Equal(t, 1, stats.FilesProcessed)
	messages, err := database.GetAllMessages(t.Context(), hs.Host+"~retry")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "edited", messages[0].Content)
}

func TestHTTPMirrorResumeRechecksArchiveAndExplicitRequests(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	stamp := time.Unix(1700000000, 0)
	remote.writeSession(t, "one.jsonl", stamp, "first")
	remote.writeSession(t, "two.jsonl", stamp, "second")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	require.Equal(t, 2, cancelAfterMirrorWrites(t, hs).SessionsSynced)
	require.NoError(t, database.SetSessionDataVersion(t.Context(), hs.Host+"~one", db.CurrentDataVersion()-1))
	require.Equal(t, 1, cancelAfterMirrorWrites(t, hs).SessionsSynced, "a demoted session still needs repair")
	hs.Full = true
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, stats.SessionsSynced, "a new explicit full request supersedes any checkpoint")
}

func TestHTTPMirrorInterruptedTransferDiscardsPreviousCheckpoint(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	stamp := time.Unix(1700000000, 0)
	remote.writeSession(t, "one.jsonl", stamp, "original")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	require.Equal(t, 1, cancelAfterMirrorWrites(t, hs).SessionsSynced)
	remote.writeSession(t, "one.jsonl", stamp, "replacement")
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	// Leave the replacement on disk with no new import.
	require.NoError(t, prepared.Close())
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, JournalRetired, stats.JournalOutcome)
	messages, err := database.GetAllMessages(t.Context(), hs.Host+"~one")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "replacement", messages[0].Content)
}

func TestHTTPMirrorResumeRechecksCodexTitles(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	const first = "019f0000-0000-7000-8000-000000000001"
	const second = "019f0000-0000-7000-8000-000000000002"
	for _, id := range []string{first, second} {
		path := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+id+".jsonl")
		body := testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(id, "/work", "", "2026-09-03T10:00:00Z"),
			testjsonl.CodexMsgJSON("user", "prompt", "2026-09-03T10:00:01Z"))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	writeIndex := func(title string) {
		t.Helper()
		body := fmt.Sprintf("{\"id\":%q,\"thread_name\":%q}\n{\"id\":%q,\"thread_name\":\"unchanged\"}\n", first, title, second)
		require.NoError(t, os.WriteFile(filepath.Join(home, parser.CodexSessionIndexFilename), []byte(body), 0o600))
	}
	writeIndex("original")
	var err error
	remote.targets, err = ResolveTargets(t.Context(), config.Config{
		AgentDirs:        map[parser.AgentType][]string{parser.AgentCodex: {root}},
		ProviderMetadata: map[parser.AgentType]map[string][]string{parser.AgentCodex: {root: {home}}},
	})
	require.NoError(t, err)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	hs.Full = true
	require.Equal(t, 2, cancelAfterMirrorWrites(t, hs).SessionsSynced)
	hs.Full = false
	writeIndex("renamed thread")
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	session, err := database.GetSessionFull(t.Context(), hs.Host+"~codex:"+first)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.SessionName)
	assert.Equal(t, "renamed thread", *session.SessionName)
}

func TestHTTPMirrorJournalAbsentNoWorkSkipsImport(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl", time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "no work")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	first, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	_, err = first.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, first.Close())

	second, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	stats, err := second.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Zero(t, stats.SessionsTotal)
	assert.Zero(t, stats.FilesProcessed)
	assert.NoFileExists(t, mirrorJournalPath(MirrorDir(dataDir, hs.Host)))
}

func TestHTTPExplicitFullImportsUnchangedMirror(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "explicit full")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	requests := len(remote.archiveRequests)

	hs.Full = true
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportExplicit, stats.FullReason)
	assert.Positive(t, stats.SessionsTotal)
	assert.Equal(t, 1, stats.SessionsSynced)
	assert.Zero(t, stats.Skipped,
		"explicit full must bypass the persisted remote skip cache")
	assert.Len(t, remote.archiveRequests, requests,
		"explicit full widens import scope, not transfer scope")
}

func TestHTTPExplicitFullCancellationRetainsScopeForOrdinarySync(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "original")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	hs.Full = true
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	stats, err := prepared.ImportActive(cancelled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, JournalCancelled, stats.JournalOutcome)
	require.NoError(t, prepared.Close())

	journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
	journal, err := loadMirrorChangeJournal(journalPath)
	require.NoError(t, err)
	require.True(t, journal.FullImport)
	assert.Equal(t, FullImportExplicit, journal.FullImportReason)

	hs.Full = false
	retried, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportExplicit, retried.FullReason)
	assert.Equal(t, 1, retried.SessionsTotal)
	assert.Equal(t, 1, retried.SessionsSynced)
	assert.Zero(t, retried.Skipped,
		"a source not reached before cancellation still requires a full parse")
	assert.NoFileExists(t, journalPath)
}

func TestHTTPMirrorWithRelativeDataDirImportsPendingChanges(t *testing.T) {
	workingDir := t.TempDir()
	t.Chdir(workingDir)
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "relative data dir")
	_, hs := newMirrorSync(t, remote, "relative-data")

	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	assert.True(t, filepath.IsAbs(prepared.Root()),
		"persistent mirror operations must share one absolute root")

	stats, err := prepared.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	assert.DirExists(t, filepath.Join(workingDir, "relative-data", "remote-mirrors"))
}

func TestHTTPExplicitFullReparsesEarlierRowsOfAppendedClaudeSession(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	remote.writeSession(t, "session.jsonl", base, "original")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	raw, err := sql.Open("agentsview_archive_sqlite3", database.Path())
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		UPDATE messages
		SET content = 'corrupted', content_length = length('corrupted')
		WHERE session_id = 'devbox~session' AND ordinal = 0`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	remote.writeSession(
		t, "session.jsonl", base.Add(time.Minute), "original", "appended",
	)
	hs.Full = true
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportExplicit, stats.FullReason)

	var content string
	require.NoError(t, database.Reader().QueryRow(
		t.Context(), `
		SELECT content FROM messages
		WHERE session_id = 'devbox~session' AND ordinal = 0`,
	).Scan(&content))
	assert.Equal(t, "original", content,
		"explicit full must replace earlier rows, not append onto stale data")
}

// Warp is a local streaming provider. Feed its synthetic payload directly to
// the importer tests without giving the remote exporter access to Warp homes.
func (r *mirrorTestRemote) serveWarpFixture(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, warp.WarpDBFilename)
	info, err := os.Stat(path)
	require.NoError(t, err)
	r.targets = TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentWarp: {dir}}}
	r.serveManifest = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, Manifest{Files: []ManifestEntry{
			{Path: path, Size: info.Size(), MtimeNS: info.ModTime().UnixNano()},
		}}))
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, writeArchiveFile(tw, path, info))
	require.NoError(t, tw.Close())
	r.archiveBody = buf.Bytes()
}

func TestHTTPExplicitFullReparsesUnchangedStreamingProvider(t *testing.T) {
	remote := newMirrorTestRemote(t)
	warpDir := filepath.Join(filepath.Dir(remote.dir), "warp")
	require.NoError(t, os.MkdirAll(warpDir, 0o755))
	warpDB, err := sql.Open("sqlite3", filepath.Join(warpDir, warp.WarpDBFilename))
	require.NoError(t, err)
	_, err = warpDB.ExecContext(t.Context(), `
		CREATE TABLE agent_conversations (
			id INTEGER PRIMARY KEY NOT NULL,
			conversation_id TEXT NOT NULL,
			conversation_data TEXT NOT NULL,
			last_modified_at TIMESTAMP NOT NULL
		);
		CREATE TABLE ai_queries (
			id INTEGER PRIMARY KEY NOT NULL,
			exchange_id TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			start_ts DATETIME NOT NULL,
			input TEXT NOT NULL,
			working_directory TEXT,
			output_status TEXT NOT NULL,
			model_id TEXT NOT NULL DEFAULT '',
			planning_model_id TEXT NOT NULL DEFAULT '',
			coding_model_id TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO agent_conversations
			(conversation_id, conversation_data, last_modified_at)
		VALUES ('conv-001', '{}', '2026-04-07 10:00:00');
		INSERT INTO ai_queries
			(exchange_id, conversation_id, start_ts, input, working_directory,
			 output_status, model_id)
		VALUES ('ex-001', 'conv-001', '2026-04-07 09:50:00.000000',
			'[{"Query":{"text":"Reparse this session.","context":[]}}]',
			'/repo/app', '"Completed"', 'auto-genius');
	`)
	require.NoError(t, err)
	require.NoError(t, warpDB.Close())
	remote.serveWarpFixture(t, warpDir)

	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	first, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, first.SessionsSynced)

	hs.Full = true
	full, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportExplicit, full.FullReason)
	assert.Equal(t, 1, full.SessionsSynced)
	assert.Zero(t, full.Failed)

	require.Equal(t, 1, cancelAfterMirrorWrites(t, hs).SessionsSynced)
	hs.Full = false
	replay, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, JournalRetired, replay.JournalOutcome)
	assert.Zero(t, replay.SessionsSynced, "the streaming provider already committed")
}

func TestHTTPPartialImportRecordsSuccess(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	remote.writeSession(t, "initial.jsonl", base, "initial")
	qwenDir := filepath.Join(filepath.Dir(remote.dir), "qwen")
	sessions := filepath.Join(qwenDir, "default", "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	remote.targets.Dirs[parser.AgentQwenPaw] = []string{qwenDir}
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	oldSync := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), hs.Host, oldSync, ""))
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), hs.Host, oldSync, "previous failure"))

	remote.writeSession(t, "new.jsonl", base.Add(time.Second), "new")
	broken := filepath.Join(sessions, "broken.json")
	require.NoError(t, os.WriteFile(broken, []byte("{not valid json"), 0o644))
	var details []string
	hs.Progress = func(p syncpkg.Progress) {
		if p.Detail != "" {
			details = append(details, p.Detail)
		}
	}
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(details, "\n"), "Synced 1 sessions from devbox (0 unchanged, 0 error-suppressed, 1 files skipped)")
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	lastSync, err := time.Parse(time.RFC3339, statuses[hs.Host].LastSync)
	require.NoError(t, err)
	assert.True(t, lastSync.After(oldSync))
	assert.Empty(t, statuses[hs.Host].LastError)
}

func TestHTTPPartialImportAppliesOriginMetadata(t *testing.T) {
	for _, mode := range []string{"mirror", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			base := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
			remote.writeSession(t, "initial.jsonl", base, "initial")
			qwenDir := filepath.Join(filepath.Dir(remote.dir), "qwen")
			sessions := filepath.Join(qwenDir, "default", "sessions")
			require.NoError(t, os.MkdirAll(sessions, 0o755))
			remote.targets.Dirs[parser.AgentQwenPaw] = []string{qwenDir}
			dataDir := t.TempDir()
			if mode == "legacy" {
				dataDir = ""
			}
			database, hs := newMirrorSync(t, remote, dataDir)
			_, err := hs.Run(t.Context())
			require.NoError(t, err)
			broken := filepath.Join(sessions, "broken.json")
			require.NoError(t, os.WriteFile(broken, []byte("{broken"), 0o644))
			metadata := &OriginMetadataResponse{
				Available: true, DatabaseID: "source", Revision: 42,
				Sessions: []db.RemoteOriginSessionIdentity{{SessionID: "initial", Project: "corrected", RepositoryPath: "/work/corrected"}},
			}
			for i := range 2 {
				remote.writeSession(t, fmt.Sprintf("new-%d.jsonl", i), base.Add(time.Duration(i+1)*time.Second), "new")
				prepared, err := hs.Prepare(t.Context())
				require.NoError(t, err)
				prepared.originMetadata = metadata
				stats, err := prepared.ImportActive(t.Context())
				require.NoError(t, err)
				assert.Positive(t, stats.Failed)
				require.NoError(t, prepared.Close())
				session, err := database.GetSession(t.Context(), "devbox~initial")
				require.NoError(t, err)
				assert.Equal(t, "corrected", session.Project)
				cursor, err := database.LoadRemoteOriginMetadataCursor(t.Context(), hs.Host)
				require.NoError(t, err)
				assert.Zero(t, cursor.Revision)
			}
			require.NoError(t, os.Remove(broken))
			prepared, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			prepared.originMetadata = metadata
			_, err = prepared.ImportActive(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			cursor, err := database.LoadRemoteOriginMetadataCursor(t.Context(), hs.Host)
			require.NoError(t, err)
			assert.EqualValues(t, 42, cursor.Revision)
		})
	}
}

func TestHTTPFullImportFailureReturnsErrorAndRetainsJournal(t *testing.T) {
	remote := newMirrorTestRemote(t)
	warpDir := filepath.Join(filepath.Dir(remote.dir), "warp")
	require.NoError(t, os.MkdirAll(warpDir, 0o755))
	brokenPath := filepath.Join(warpDir, warp.WarpDBFilename)
	require.NoError(t, os.WriteFile(brokenPath, []byte("not sqlite"), 0o644))
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(brokenPath, mtime, mtime))
	remote.serveWarpFixture(t, warpDir)

	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	hs.Full = true
	stats, err := hs.Run(t.Context())

	require.Error(t, err)
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	assert.Contains(t, statuses[hs.Host].LastError, "processing incomplete")
	assert.Positive(t, stats.Failed)
	assert.Equal(t, JournalProcessingFailures, stats.JournalOutcome)
	assert.FileExists(t, mirrorJournalPath(MirrorDir(dataDir, hs.Host)))
}

func TestHTTPDisarmedExplicitFullReplayUsesPersistedSkip(t *testing.T) {
	remote := newMirrorTestRemote(t)
	rowlessPath := filepath.Join(remote.dir, "cache-project", "rowless.jsonl")
	rowlessBody := testjsonl.ClaudeUserJSON(
		"<command-name>/usage</command-name>\n"+
			"<command-message>usage</command-message>\n"+
			"<command-args></command-args>",
		"2026-08-14T10:00:00Z",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(rowlessPath), 0o755))
	require.NoError(t, os.WriteFile(rowlessPath, []byte(rowlessBody), 0o644))
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(rowlessPath, mtime, mtime))

	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	require.NotEmpty(t, cache)

	journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
	require.NoError(t, replaceMirrorChangeJournal(journalPath, MirrorChangeJournal{
		Version:           mirrorJournalVersion,
		FullImport:        true,
		FullImportReason:  FullImportExplicit,
		InvalidateAll:     false,
		ForceFullParseAll: true,
	}))

	replayed, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportExplicit, replayed.FullReason)
	assert.Zero(t, replayed.Failed)
	assert.Positive(t, replayed.Skipped,
		"ordinary replay must use the skip persisted before the retained full scope")
	assert.NoFileExists(t, journalPath)
}

func TestHTTPExplicitFullRearmsRetainedFullJournalBeforeExecution(t *testing.T) {
	remote := newMirrorTestRemote(t)
	rowlessPath := filepath.Join(remote.dir, "cache-project", "rowless.jsonl")
	rowlessBody := testjsonl.ClaudeUserJSON(
		"<command-name>/usage</command-name>\n"+
			"<command-message>usage</command-message>\n"+
			"<command-args></command-args>",
		"2026-08-14T10:00:00Z",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(rowlessPath), 0o755))
	require.NoError(t, os.WriteFile(rowlessPath, []byte(rowlessBody), 0o644))
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(rowlessPath, mtime, mtime))

	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	require.NotEmpty(t, cache)

	journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
	require.NoError(t, replaceMirrorChangeJournal(journalPath, MirrorChangeJournal{
		Version:           mirrorJournalVersion,
		FullImport:        true,
		FullImportReason:  FullImportJournalRecovery,
		ForceFullParseAll: true,
	}))

	hs.Full = true
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close(),
		"simulate a rebuild that stops before the remote contributor runs")
	afterPrepare, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	assert.Empty(t, afterPrepare,
		"explicit full preparation must durably invalidate retained failure cache state")

	hs.Full = false
	replayed, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Zero(t, replayed.Skipped,
		"ordinary replay must parse sources not reached by the explicit full run")
	assert.NoFileExists(t, journalPath)
}

func TestHTTPSyncFailedRebuildDoesNotCacheDiscardedParserExclusion(t *testing.T) {
	remote := newMirrorTestRemote(t)
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	stalePath := remote.writeSession(
		t, "stale.jsonl", mtime, "session that must be retired",
	)
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	usageBody := testjsonl.ClaudeUserJSON(
		"<command-name>/usage</command-name>\n"+
			"<command-message>usage</command-message>\n"+
			"<command-args></command-args>",
		"2026-08-14T10:01:00Z",
	)
	require.NoError(t, os.WriteFile(stalePath, []byte(usageBody), 0o644))
	require.NoError(t, os.Chtimes(stalePath, mtime.Add(time.Second), mtime.Add(time.Second)))

	qwenPawRoot := filepath.Join(filepath.Dir(remote.dir), "qwenpaw")
	brokenDir := filepath.Join(qwenPawRoot, "default", "sessions")
	require.NoError(t, os.MkdirAll(brokenDir, 0o755))
	brokenPath := filepath.Join(brokenDir, "broken.json")
	require.NoError(t, os.WriteFile(brokenPath, []byte("{not valid json"), 0o644))
	require.NoError(t, os.Chtimes(brokenPath, mtime, mtime))
	remote.targets.Dirs[parser.AgentQwenPaw] = []string{qwenPawRoot}

	hs.Full = true
	hs.FullReason = FullImportDataRebuild
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
	t.Cleanup(engine.Close)
	first, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	firstContributor, err := first.RebuildContributor(t.Context())
	require.NoError(t, err)
	firstStats, err := engine.ResyncAllWithOptions(
		t.Context(), nil,
		syncpkg.RebuildOptions{Contributors: []syncpkg.RebuildContributor{
			firstContributor,
		}},
	)
	require.NoError(t, err)
	assert.True(t, firstStats.Aborted)
	assert.Positive(t, firstStats.Failed)
	require.NoError(t, first.Close())

	failedCache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	for key := range failedCache {
		path, _ := sourcefile.SplitProviderSkipCachePath(key)
		assert.NotEqual(t, stalePath, path,
			"a parser exclusion committed only to the discarded database is not retry-safe")
	}

	delete(remote.targets.Dirs, parser.AgentQwenPaw)
	require.NoError(t, os.RemoveAll(qwenPawRoot))
	second, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	secondContributor, err := second.RebuildContributor(t.Context())
	require.NoError(t, err)
	secondStats, err := engine.ResyncAllWithOptions(
		t.Context(), nil,
		syncpkg.RebuildOptions{Contributors: []syncpkg.RebuildContributor{
			secondContributor,
		}},
	)
	require.NoError(t, err)
	assert.False(t, secondStats.Aborted)
	assert.Zero(t, secondStats.Failed)
	require.NoError(t, second.Commit())
	require.NoError(t, second.Close())

	stored, err := database.GetSessionFull(t.Context(), "devbox~stale")
	require.NoError(t, err)
	assert.Nil(t, stored,
		"retry must apply the parser exclusion instead of orphan-copying the stale row")
}

func TestHTTPSyncAutomaticDataRebuildFullParsesAfterAttemptCache(t *testing.T) {
	remote := newMirrorTestRemote(t)
	rowlessPath := filepath.Join(remote.dir, "cache-project", "rowless.jsonl")
	rowlessBody := testjsonl.ClaudeUserJSON(
		"<command-name>/usage</command-name>\n"+
			"<command-message>usage</command-message>\n"+
			"<command-args></command-args>",
		"2026-08-14T10:00:00Z",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(rowlessPath), 0o755))
	require.NoError(t, os.WriteFile(rowlessPath, []byte(rowlessBody), 0o644))
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(rowlessPath, mtime, mtime))

	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	require.NotEmpty(t, cache)

	hs.Full = true
	hs.FullReason = FullImportDataRebuild
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	contributor, err := prepared.RebuildContributor(t.Context())
	require.NoError(t, err)
	assert.False(t, contributor.ForceParse)
	assert.True(t, contributor.ForceFullParseAfterCache)
	assert.Empty(t, contributor.Config.InitialSkipCache,
		"a new rebuild must not trust skip entries from routine imports")

	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
	t.Cleanup(engine.Close)
	stats, err := engine.ResyncAllWithOptions(
		t.Context(), nil, syncpkg.RebuildOptions{
			Contributors: []syncpkg.RebuildContributor{contributor},
		},
	)
	require.NoError(t, err)
	assert.False(t, stats.Aborted)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.Skipped)
}

func TestHTTPSyncAutomaticDataRebuildRejectsOlderAttemptCache(t *testing.T) {
	remote := newMirrorTestRemote(t)
	rowlessPath := filepath.Join(remote.dir, "cache-project", "rowless.jsonl")
	rowlessBody := testjsonl.ClaudeUserJSON(
		"<command-name>/usage</command-name>\n"+
			"<command-message>usage</command-message>\n"+
			"<command-args></command-args>",
		"2026-08-14T10:00:00Z",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(rowlessPath), 0o755))
	require.NoError(t, os.WriteFile(rowlessPath, []byte(rowlessBody), 0o644))
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(rowlessPath, mtime, mtime))

	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	require.NotEmpty(t, cache)

	journalPath := mirrorJournalPath(MirrorDir(hs.DataDir, hs.Host))
	require.NoError(t, replaceMirrorChangeJournal(
		journalPath, MirrorChangeJournal{
			Version:                 mirrorJournalVersion,
			FullImport:              true,
			FullImportReason:        FullImportJournalRecovery,
			ForceFullParseAll:       true,
			RequiredDataVersion:     db.CurrentDataVersion(),
			DataRebuildCacheVersion: db.CurrentDataVersion() - 1,
		},
	))
	seededJournal, err := loadMirrorChangeJournal(journalPath)
	require.NoError(t, err)
	require.False(t, seededJournal.InvalidateAll)
	hs.Full = true
	hs.FullReason = FullImportDataRebuild
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	contributor, err := prepared.RebuildContributor(t.Context())
	require.NoError(t, err)
	assert.Empty(t, contributor.Config.InitialSkipCache,
		"a parser upgrade must not trust an older rebuild attempt cache")

	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
	t.Cleanup(engine.Close)
	stats, err := engine.ResyncAllWithOptions(
		t.Context(), nil, syncpkg.RebuildOptions{
			Contributors: []syncpkg.RebuildContributor{contributor},
		},
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.Skipped)
}

func TestHTTPLegacyAutomaticDataRebuildFullParsesAfterAttemptCache(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusNotImplemented
	rowlessPath := filepath.Join(remote.dir, "cache-project", "rowless.jsonl")
	rowlessBody := testjsonl.ClaudeUserJSON(
		"<command-name>/usage</command-name>\n"+
			"<command-message>usage</command-message>\n"+
			"<command-args></command-args>",
		"2026-08-14T10:00:00Z",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(rowlessPath), 0o755))
	require.NoError(t, os.WriteFile(rowlessPath, []byte(rowlessBody), 0o644))
	mtime := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(rowlessPath, mtime, mtime))

	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	hs.Full = true
	hs.FullReason = FullImportDataRebuild
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	contributor, err := prepared.RebuildContributor(t.Context())
	require.NoError(t, err)
	assert.False(t, contributor.ForceParse)
	assert.True(t, contributor.ForceFullParseAfterCache)
	assert.Empty(t, contributor.Config.InitialSkipCache,
		"legacy rebuilds have no durable attempt generation")

	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
	t.Cleanup(engine.Close)
	stats, err := engine.ResyncAllWithOptions(
		t.Context(), nil, syncpkg.RebuildOptions{
			Contributors: []syncpkg.RebuildContributor{contributor},
		},
	)
	require.NoError(t, err)
	assert.False(t, stats.Aborted)
	assert.Zero(t, stats.Failed)
	assert.Zero(t, stats.Skipped)
}

func TestHTTPExplicitFullForceParsesRetainedJournalFullImport(t *testing.T) {
	for _, journalReason := range []FullImportReason{
		FullImportJournalOverflow,
		FullImportJournalRecovery,
	} {
		t.Run(string(journalReason), func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			remote.writeSession(
				t, "session.jsonl",
				time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC),
				"explicit full with retained journal",
			)
			dataDir := t.TempDir()
			_, hs := newMirrorSync(t, remote, dataDir)
			_, err := hs.Run(t.Context())
			require.NoError(t, err)

			journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
			require.NoError(t, replaceMirrorChangeJournal(
				journalPath,
				MirrorChangeJournal{
					Version:          mirrorJournalVersion,
					FullImport:       true,
					FullImportReason: journalReason,
				},
			))
			hs.Full = true
			stats, err := hs.Run(t.Context())
			require.NoError(t, err)
			assert.Equal(t, journalReason, stats.FullReason,
				"the retained journal reason remains observable")
			assert.Equal(t, 1, stats.SessionsSynced,
				"operator-requested full import must reparse an unchanged source")
			assert.Zero(t, stats.Skipped)
		})
	}
}

func TestHTTPDeltaProgressSeparatesTransferPendingAndImportScope(t *testing.T) {
	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	changed := remote.writeSession(t, "privacy-canary-session.jsonl", base, "before")
	deleted := remote.writeSession(t, "deleted.jsonl", base, "deleted")
	remote.writeSession(t, "unchanged.jsonl", base, "unchanged")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	remote.writeSession(t, filepath.Base(changed), base.Add(time.Second), "after")
	require.NoError(t, os.Remove(deleted))
	var details []string
	hs.Progress = func(progress syncpkg.Progress) {
		if progress.Detail != "" {
			details = append(details, progress.Detail)
		}
	}

	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	joined := strings.Join(details, "\n")
	assert.Contains(t, joined,
		"Compared session manifest from devbox: 2 total, 1 changed, 1 deleted")
	assert.Contains(t, joined, "Planning import from devbox: 2 pending paths")
	assert.Contains(t, joined, "Planned import from devbox:")
	assert.Contains(t, joined, "Synced 1 sessions from devbox")
	assert.NotContains(t, joined, changed)
	assert.NotContains(t, logs.String(), changed)
	assert.Contains(t, logs.String(), "full parse claude remote source: file truncated")
	for _, field := range []string{
		"phase=targets", "phase=manifest",
		"download_duration=", "extract_duration=", "wire_bytes=",
	} {
		assert.Contains(t, logs.String(), field)
	}
	assert.Equal(t, 2, stats.PendingPaths)
	assert.Equal(t, 1, stats.FilesProcessed,
		"a known deletion must leave the unchanged transcript alone")
	assert.Zero(t, stats.FallbackProviders)
	assert.Zero(t, stats.FallbackSources)
	assert.Empty(t, stats.FullReason)
	require.Len(t, remote.archiveRequests, 2)
	assert.Equal(t, []string{changed}, remote.archiveRequests[1].DeltaFiles,
		"an unchanged file must not be transferred when half the files changed")
}

func TestHTTPSyncMirrorMajorityChangesTransferOnlyDelta(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	remote.writeSession(t, "history.jsonl", base, strings.Repeat("unchanged history ", 4096))
	remote.writeSession(t, "a.jsonl", base, "first")
	remote.writeSession(t, "b.jsonl", base, "second")
	_, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)
	a := remote.writeSession(t, "a.jsonl", base.Add(time.Second), "first", "new")
	b := remote.writeSession(t, "b.jsonl", base.Add(time.Second), "second", "new")
	var transferred int64
	hs.Progress = func(p syncpkg.Progress) { transferred = max(transferred, p.BytesDone) }
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, stats.SessionsSynced)
	require.Len(t, remote.archiveRequests, 2)
	assert.ElementsMatch(t, []string{a, b}, remote.archiveRequests[1].DeltaFiles)
	assert.Less(t, transferred, int64(16<<10), "unchanged history must stay out of the archive")
}

func TestHTTPJournalRecoveryReplacesMalformedContentBeforeImport(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl", time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "recovery")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	first, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	_, err = first.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, first.Close())
	journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
	require.NoError(t, os.WriteFile(journalPath, []byte("{malformed"), 0o600))

	recovered, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, recovered.Close()) })
	journal, err := loadMirrorChangeJournal(journalPath)
	require.NoError(t, err)
	assert.True(t, journal.FullImport)
	assert.Equal(t, FullImportJournalRecovery, journal.FullImportReason)
	assert.False(t, journal.InvalidateAll)
	stats, err := recovered.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportJournalRecovery, stats.FullReason)
	assert.NoFileExists(t, journalPath)
}

func TestHTTPSyncMirrorSecondSyncTransfersOnlyDelta(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 123456789, time.UTC)
	remote.writeSession(t, "a.jsonl", base, "session a")
	staleRemote := remote.writeSession(t, "b.jsonl", base, "session b")
	remote.writeSession(t, "c.jsonl", base, "session c")
	remote.writeSession(t, "d.jsonl", base, "session d")
	remote.writeSession(t, "e.jsonl", base, "session e")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)

	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 5, stats.SessionsSynced)
	require.Len(t, remote.archiveRequests, 1)
	assert.Empty(t, remote.archiveRequests[0].DeltaFiles, "bootstrap uses the full archive")

	// Append to one, add one, delete one on the remote. The unchanged
	// files must stay out of this transfer.
	changed := remote.writeSession(t, "a.jsonl", base.Add(5*time.Second),
		"session a", "session a continued")
	added := remote.writeSession(t, "f.jsonl", base.Add(6*time.Second), "session f")
	require.NoError(t, os.Remove(staleRemote))

	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	require.Len(t, remote.archiveRequests, 2)
	assert.ElementsMatch(t, []string{changed, added}, remote.archiveRequests[1].DeltaFiles)
	assert.Equal(t, 2, stats.SessionsSynced)

	// The deleted remote file is gone from the mirror, but its
	// session survives in the DB (archive semantics).
	mirrorRoot := MirrorDir(dataDir, "devbox")
	staleLocal, err := safeRemappedRemotePath(mirrorRoot, staleRemote)
	require.NoError(t, err)
	assert.NoFileExists(t, staleLocal)
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 6)

	// Third sync with no remote changes: no archive request at all.
	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Len(t, remote.archiveRequests, 2)
	assert.Equal(t, 0, stats.SessionsSynced)
}

func TestHTTPSyncMirrorRemovesSidecarThatVanishesDuringDeltaArchive(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 123456789, time.UTC)
	remote.writeSession(t, "a.jsonl", base, "session a")
	remote.writeSession(t, "b.jsonl", base, "session b")
	remote.writeSession(t, "c.jsonl", base, "session c")
	index := filepath.Join(filepath.Dir(remote.dir), "session_index.jsonl")
	require.NoError(t, os.WriteFile(index, []byte("first index"), 0o644))
	require.NoError(t, os.Chtimes(index, base, base))
	remote.targets.ExtraFiles = []string{index}
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	localIndex, err := safeRemappedRemotePath(MirrorDir(dataDir, "devbox"), index)
	require.NoError(t, err)
	require.FileExists(t, localIndex)

	require.NoError(t, os.WriteFile(index, []byte("second index"), 0o644))
	require.NoError(t, os.Chtimes(index, base.Add(time.Second), base.Add(time.Second)))
	remote.onArchive = func(req ArchiveRequest) {
		if assert.Equal(t, []string{index}, req.DeltaFiles) {
			assert.NoError(t, os.Remove(index))
		}
	}

	prepared, err = hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	assert.NoFileExists(t, localIndex)
}

func TestHTTPSyncMirrorRefreshesStateDBWhenWALVanishesDuringDeltaArchive(t *testing.T) {
	remote := newMirrorTestRemote(t)
	profileRoot := filepath.Join(filepath.Dir(remote.dir), "hermes-profile")
	sessionsDir := filepath.Join(profileRoot, "sessions")
	stateDB := filepath.Join(profileRoot, "state.db")
	stateWAL := stateDB + "-wal"
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	writeHermesImportStateDB(t, stateDB)
	for i := range 3 {
		require.NoError(t, os.WriteFile(
			filepath.Join(sessionsDir, fmt.Sprintf("padding-%d.jsonl", i)),
			[]byte("{}\n"),
			0o644,
		))
	}
	remote.targets = TargetSet{
		Dirs: map[parser.AgentType][]string{
			parser.AgentHermes: {sessionsDir},
		},
		ExtraFiles: []string{stateDB},
	}

	writer, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	writer.SetMaxOpenConns(1)
	var writerCloseOnce stdsync.Once
	var writerCloseErr error
	closeWriter := func() error {
		writerCloseOnce.Do(func() { writerCloseErr = writer.Close() })
		return writerCloseErr
	}
	t.Cleanup(func() { require.NoError(t, closeWriter()) })
	var journalMode string
	require.NoError(t, writer.QueryRowContext(t.Context(), `PRAGMA journal_mode = WAL`).Scan(&journalMode))
	assert.Equal(t, "wal", journalMode)
	_, err = writer.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint = 0`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `PRAGMA user_version = 1`)
	require.NoError(t, err)
	require.FileExists(t, stateWAL)

	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	baseline, err := database.GetSession(
		t.Context(), "devbox~hermes:database-only",
	)
	require.NoError(t, err)
	require.NotNil(t, baseline)
	require.NotNil(t, baseline.DisplayName)
	assert.Equal(t, "Database-only profile", *baseline.DisplayName)

	stateBefore, err := os.Stat(stateDB)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `
		UPDATE sessions
		SET title = 'Checkpointed profile'
		WHERE id = 'database-only'
	`)
	require.NoError(t, err)
	require.FileExists(t, stateWAL)
	stateAfter, err := os.Stat(stateDB)
	require.NoError(t, err)
	assert.Equal(t, stateBefore.Size(), stateAfter.Size())
	assert.Equal(t, stateBefore.ModTime(), stateAfter.ModTime(),
		"the metadata update must remain WAL-only before the second manifest")

	checkpointResult := make(chan error, 1)
	remote.onArchive = func(ArchiveRequest) {
		_, checkpointErr := writer.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
		checkpointErr = errors.Join(checkpointErr, closeWriter())
		if removeErr := os.Remove(stateWAL); !os.IsNotExist(removeErr) {
			checkpointErr = errors.Join(checkpointErr, removeErr)
		}
		checkpointResult <- checkpointErr
	}

	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	select {
	case checkpointErr := <-checkpointResult:
		require.NoError(t, checkpointErr)
	case <-time.After(backgroundWaitTimeout):
		require.FailNow(t, "archive hook did not checkpoint the Hermes database")
	}
	require.Len(t, remote.archiveRequests, 2)
	assert.Equal(t, []string{stateDB}, remote.archiveRequests[1].DeltaFiles)
	localWAL, err := safeRemappedRemotePath(MirrorDir(dataDir, "devbox"), stateWAL)
	require.NoError(t, err)
	assert.NoFileExists(t, localWAL)

	refreshed, err := database.GetSession(
		t.Context(), "devbox~hermes:database-only",
	)
	require.NoError(t, err)
	require.NotNil(t, refreshed)
	require.NotNil(t, refreshed.DisplayName)
	assert.Equal(t, "Checkpointed profile", *refreshed.DisplayName)

	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Zero(t, stats.SessionsSynced)
	assert.Len(t, remote.archiveRequests, 2,
		"an unchanged standalone snapshot must match the consolidated manifest")
}

func TestHTTPSyncRejectsMissingManifestEndpoint(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusNotFound
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "legacy fallback")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	_, err := hs.Run(t.Context())
	require.Error(t, err)
	var statusErr *StatusError
	require.ErrorAs(t, err, &statusErr)
	assert.Equal(t, http.StatusNotFound, statusErr.Code)
	assert.Empty(t, remote.archiveRequests)
	assert.NoDirExists(t, MirrorDir(dataDir, "devbox"))
}

func TestHTTPLegacyExplicitFullReplacesAppendedSession(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusNotImplemented
	base := time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC)
	remote.writeSession(t, "session.jsonl", base, "original")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	raw, err := sql.Open("agentsview_archive_sqlite3", database.Path())
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `
		UPDATE messages
		SET content = 'corrupted', content_length = length('corrupted')
		WHERE session_id = 'devbox~session' AND ordinal = 0`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	remote.writeSession(
		t, "session.jsonl", base.Add(time.Minute), "original", "appended",
	)
	hs.Full = true
	hs.FullReason = FullImportExplicit
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportExplicit, stats.FullReason)

	var content string
	require.NoError(t, database.Reader().QueryRow(
		t.Context(), `
		SELECT content FROM messages
		WHERE session_id = 'devbox~session' AND ordinal = 0`,
	).Scan(&content))
	assert.Equal(t, "original", content,
		"legacy explicit full must replace earlier rows, not append to them")
}

func TestHTTPLegacyFullCancellationReturnsError(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusNotImplemented
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC), "cancel legacy full")
	_, hs := newMirrorSync(t, remote, t.TempDir())
	hs.Full = true
	hs.FullReason = FullImportExplicit
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = prepared.ImportActive(cancelled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestHTTPLegacyImportFailureReturnsError(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusNotImplemented
	qwenPawRoot := filepath.Join(filepath.Dir(remote.dir), "qwenpaw-legacy")
	sessionDir := filepath.Join(qwenPawRoot, "default", "sessions")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "broken.json"), []byte("{not valid json"), 0o644,
	))
	remote.targets = TargetSet{Dirs: map[parser.AgentType][]string{
		parser.AgentQwenPaw: {qwenPawRoot},
	}}
	_, hs := newMirrorSync(t, remote, t.TempDir())

	stats, err := hs.Run(t.Context())

	require.Error(t, err)
	assert.Positive(t, stats.Failed)
}

func TestHTTPSyncRejectsNonJSONManifest(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	remote.manifestHTML = true
	_, hs := newMirrorSync(t, remote, t.TempDir())

	_, err := hs.Run(t.Context())
	require.ErrorContains(t, err, "decode remote manifest")
	assert.Empty(t, remote.archiveRequests)
}

func TestHTTPSyncReportsAMirrorFailureAsLocal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports listing a file as a directory as not found, " +
			"so the mirror walk sees an empty mirror instead of failing")
	}
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	// A file where the mirror directory belongs makes the mirror walk fail.
	mirrorRoot := MirrorDir(dataDir, hs.Host)
	require.NoError(t, os.MkdirAll(filepath.Dir(mirrorRoot), 0o755))
	require.NoError(t, os.WriteFile(mirrorRoot, nil, 0o644))

	_, err := hs.Run(t.Context())

	require.ErrorContains(t, err, "compare with local mirror")
	assert.NotContains(t, err.Error(), "decode remote manifest")
	assert.Equal(t, "remote sync failed: could not read the local mirror "+
		"for this host; check the data directory permissions", FailureSummary(err))
}

func TestHTTPSyncDeltaFailure(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		wantFull bool
	}{
		{"refused", http.StatusForbidden, true},
		{"server error", http.StatusInternalServerError, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			base := time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC)
			changed := remote.writeSession(t, "a.jsonl", base, "session a")
			remote.writeSession(t, "b.jsonl", base, "session b")
			remote.writeSession(t, "c.jsonl", base, "session c")
			_, hs := newMirrorSync(t, remote, t.TempDir())
			_, err := hs.Run(t.Context())
			require.NoError(t, err)

			remote.deltaStatus = tt.status
			remote.writeSession(t, "a.jsonl", base.Add(5*time.Second), "session a", "session a continued")
			stats, err := hs.Run(t.Context())
			if tt.wantFull {
				require.NoError(t, err)
				assert.Equal(t, 1, stats.SessionsSynced)
				require.Len(t, remote.archiveRequests, 3)
				assert.NotEmpty(t, remote.archiveRequests[1].DeltaFiles)
				assert.Empty(t, remote.archiveRequests[2].DeltaFiles)
				return
			}
			require.Error(t, err)
			require.Len(t, remote.archiveRequests, 2)
			assert.Equal(t, []string{changed}, remote.archiveRequests[1].DeltaFiles)

			remote.deltaStatus = 0
			stats, err = hs.Run(t.Context())
			require.NoError(t, err)
			require.Len(t, remote.archiveRequests, 3)
			assert.Equal(t, []string{changed}, remote.archiveRequests[2].DeltaFiles)
			assert.Equal(t, 1, stats.SessionsSynced)
		})
	}
}

func TestHTTPSyncIncrementalMatchesFreshFullSync(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 555666777, time.UTC)
	// Keep unchanged files to exercise a delta transfer on the second sync.
	appended := remote.writeSession(t, "a.jsonl", base, "session a")
	remote.writeSession(t, "b.jsonl", base, "session b")
	remote.writeSession(t, "d.jsonl", base, "session d")
	remote.writeSession(t, "e.jsonl", base, "session e")

	incDB, incSync := newMirrorSync(t, remote, t.TempDir())
	_, err := incSync.Run(t.Context())
	require.NoError(t, err)

	remote.writeSession(t, "a.jsonl", base.Add(2*time.Second),
		"session a", "session a continued")
	added := remote.writeSession(t, "c.jsonl", base.Add(3*time.Second), "session c")
	_, err = incSync.Run(t.Context())
	require.NoError(t, err)

	// Requests: bootstrap full, then a delta for exactly the changes.
	require.Len(t, remote.archiveRequests, 2)
	assert.Empty(t, remote.archiveRequests[0].DeltaFiles)
	assert.ElementsMatch(t, []string{appended, added},
		remote.archiveRequests[1].DeltaFiles)

	freshDB, freshSync := newMirrorSync(t, remote, t.TempDir())
	_, err = freshSync.Run(t.Context())
	require.NoError(t, err)

	assert.Equal(t, sessionSummaries(t, freshDB), sessionSummaries(t, incDB))
}

func TestHTTPSyncMirrorRecoversFromDirAtFilePath(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 123456789, time.UTC)
	wedged := remote.writeSession(t, "a.jsonl", base, "session a")
	remote.writeSession(t, "b.jsonl", base, "session b")
	remote.writeSession(t, "c.jsonl", base, "session c")
	remote.writeSession(t, "d.jsonl", base, "session d")
	remote.writeSession(t, "e.jsonl", base, "session e")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	_, err := hs.Run(t.Context())
	require.NoError(t, err)

	// Simulate a crashed extraction: a directory occupies a.jsonl's
	// mirror path (MkdirAll ran, the file write never happened).
	local, err := safeRemappedRemotePath(MirrorDir(dataDir, "devbox"), wedged)
	require.NoError(t, err)
	require.NoError(t, os.Remove(local))
	require.NoError(t, os.Mkdir(local, 0o755))

	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	info, err := os.Stat(local)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	// Recovery re-fetched only the wedged file, via the delta path.
	require.Len(t, remote.archiveRequests, 2)
	assert.Equal(t, []string{wedged}, remote.archiveRequests[1].DeltaFiles)
}

// sessionSummaries returns a sorted, comparable projection of every
// session: identity plus message count, which changes when a session
// file's new content is parsed.
func sessionSummaries(t *testing.T, database *archivedb.DB) []string {
	t.Helper()

	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 100})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Sessions))
	for _, s := range page.Sessions {
		count, ok := database.GetSessionMessageCount(t.Context(), s.ID)
		require.True(t, ok, "message count for %s", s.ID)
		hash, ok := database.GetSessionFileHash(t.Context(), s.ID)
		require.True(t, ok, "file hash for %s", s.ID)
		out = append(out, fmt.Sprintf("%s|%s|%d|%s", s.ID, s.Machine, count, hash))
	}
	sort.Strings(out)
	return out
}

// A host with a file-scoped agent (Windsurf) must not lose incremental
// sync for its dir-scoped corpus: the manifest request carries only the
// dir-scoped targets, and the file-scoped exports arrive as a separate
// small full archive on every sync.
func TestHTTPSyncMirrorPartitionsFileScopedAgents(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 123456789, time.UTC)
	remote.writeSession(t, "a.jsonl", base, "session a")
	remote.writeSession(t, "b.jsonl", base, "session b")
	remote.writeSession(t, "c.jsonl", base, "session c")
	remote.writeSession(t, "d.jsonl", base, "session d")
	remote.writeSession(t, "e.jsonl", base, "session e")
	scoped := remote.addFileScopedAgent(t)
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 5, stats.SessionsSynced)
	// Bootstrap: one full archive for the dir-scoped corpus, one for
	// the file-scoped agent — never a combined whole-host archive.
	require.Len(t, remote.archiveRequests, 2)
	assert.Nil(t, remote.archiveRequests[0].DeltaFiles)
	assert.Contains(t, remote.archiveRequests[0].Dirs, parser.AgentClaude)
	assert.NotContains(t, remote.archiveRequests[0].Dirs, parser.AgentGemini)
	assert.Contains(t, remote.archiveRequests[1].Files, parser.AgentGemini)
	assert.NotContains(t, remote.archiveRequests[1].Dirs, parser.AgentClaude)

	mirrorRoot := MirrorDir(dataDir, "devbox")
	scopedLocal, err := safeRemappedRemotePath(mirrorRoot, scoped)
	require.NoError(t, err)
	assert.FileExists(t, scopedLocal)

	// Second sync: the changed session travels as a delta, and the
	// file-scoped export — cleared by the mirror deletion pass because
	// it is never in the manifest — is re-fetched in full and lands
	// back in the mirror.
	changed := remote.writeSession(t, "a.jsonl", base.Add(5*time.Second),
		"session a", "session a continued")
	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	require.Len(t, remote.archiveRequests, 4)
	assert.Equal(t, []string{changed}, remote.archiveRequests[2].DeltaFiles)
	assert.Contains(t, remote.archiveRequests[3].Files, parser.AgentGemini)
	assert.FileExists(t, scopedLocal)

	// The file-scoped export disappears from the remote: the deletion
	// pass clears its mirror copy and nothing re-populates it, matching
	// the legacy path where only the current export was ever extracted.
	require.NoError(t, os.Remove(scoped))
	delete(remote.targets.Dirs, parser.AgentGemini)
	remote.targets.Files = nil
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.NoFileExists(t, scopedLocal)
	assert.Len(t, remote.archiveRequests, 4,
		"no archive requests when nothing changed and no file-scoped targets remain")
}

func TestHTTPSyncDisarmedFileScopedReplayDoesNotRearmRefresh(t *testing.T) {
	remote := newMirrorTestRemote(t)
	stateDB := remote.addWindsurfFileScopedAgent(t)
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)

	first, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.Len(t, remote.archiveRequests, 1)
	require.NoError(t, first.Close())
	journal, err := loadMirrorChangeJournal(mirrorJournalPath(MirrorDir(dataDir, hs.Host)))
	require.NoError(t, err)
	require.NotEmpty(t, journal.Entries)
	for _, entry := range journal.Entries {
		assert.False(t, entry.InvalidateCache)
	}

	second, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	assert.Len(t, remote.archiveRequests, 1,
		"a disarmed pending file-scoped export must replay before another refresh")
	mirroredStateDB, err := safeRemappedRemotePath(
		MirrorDir(dataDir, hs.Host), stateDB,
	)
	require.NoError(t, err)
	require.FileExists(t, mirroredStateDB,
		"deferred refresh must retain the pending sanitized export")
	stats, err := second.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	session, err := database.GetSession(
		t.Context(), "devbox~windsurf:replay-session",
	)
	require.NoError(t, err)
	assert.NotNil(t, session,
		"replay must import the pending sanitized export before retirement")
}

func TestHTTPSyncDisarmedFullReplayDefersFileScopedRefresh(t *testing.T) {
	for _, reason := range []FullImportReason{
		FullImportJournalOverflow,
		FullImportJournalRecovery,
	} {
		t.Run(string(reason), func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			stateDB := remote.addWindsurfFileScopedAgent(t)
			dataDir := t.TempDir()
			database, hs := newMirrorSync(t, remote, dataDir)
			journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
			require.NoError(t, replaceMirrorChangeJournal(
				journalPath,
				MirrorChangeJournal{
					Version:          mirrorJournalVersion,
					FullImport:       true,
					FullImportReason: reason,
					InvalidateAll:    true,
				},
			))

			first, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			require.Len(t, remote.archiveRequests, 1)
			require.NoError(t, first.Close())
			disarmed, err := loadMirrorChangeJournal(journalPath)
			require.NoError(t, err)
			require.True(t, disarmed.FullImport)
			assert.False(t, disarmed.InvalidateAll)

			second, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, second.Close()) })
			assert.Len(t, remote.archiveRequests, 1,
				"a disarmed full replay must reuse its sanitized export snapshot")
			mirroredStateDB, err := safeRemappedRemotePath(
				MirrorDir(dataDir, hs.Host), stateDB,
			)
			require.NoError(t, err)
			require.FileExists(t, mirroredStateDB)
			replayed, err := loadMirrorChangeJournal(journalPath)
			require.NoError(t, err)
			assert.False(t, replayed.InvalidateAll,
				"file-scoped polling must not re-arm host-wide invalidation")

			stats, err := second.ImportActive(t.Context())
			require.NoError(t, err)
			assert.Equal(t, reason, stats.FullReason)
			assert.Equal(t, 1, stats.SessionsSynced)
			session, err := database.GetSession(
				t.Context(), "devbox~windsurf:replay-session",
			)
			require.NoError(t, err)
			assert.NotNil(t, session)
			assert.NoFileExists(t, journalPath)
		})
	}
}

func TestHTTPSyncDisarmedFullReplayKeepsALargeFileScopedSnapshot(t *testing.T) {
	remote := newMirrorTestRemote(t)
	stateDB := remote.addWindsurfFileScopedAgent(t)
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	mirrorRoot := MirrorDir(dataDir, hs.Host)
	journalPath := mirrorJournalPath(mirrorRoot)
	require.NoError(t, replaceMirrorChangeJournal(journalPath, MirrorChangeJournal{
		Version:          mirrorJournalVersion,
		FullImport:       true,
		FullImportReason: FullImportJournalRecovery,
		InvalidateAll:    true,
	}))
	first, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, first.Close())
	// A parser failure skipped on an earlier sync.
	skipped := map[string]int64{filepath.Join(remote.dir, "broken.jsonl"): 1}
	require.NoError(t, database.ReplaceRemoteSkippedFiles(t.Context(), hs.Host, skipped))
	// The manifest never lists file-scoped exports, so each of these looks
	// deleted. There are more than the journal holds as entries.
	previousMaxEntries := mirrorJournalMaxEntries
	mirrorJournalMaxEntries = 4
	t.Cleanup(func() { mirrorJournalMaxEntries = previousMaxEntries })
	mirroredStateDB, err := SafeRemappedRemotePath(mirrorRoot, stateDB)
	require.NoError(t, err)
	exports := filepath.Join(filepath.Dir(mirroredStateDB), "exports")
	require.NoError(t, os.MkdirAll(exports, 0o755))
	for i := range mirrorJournalMaxEntries + 1 {
		require.NoError(t, os.WriteFile(
			filepath.Join(exports, fmt.Sprintf("%05d", i)), nil, 0o644,
		))
	}

	second, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })

	cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	assert.Equal(t, skipped, cache,
		"protected exports must not clear saved parser-failure skips")
	assert.FileExists(t, filepath.Join(exports, "00000"))
	assert.FileExists(t, mirroredStateDB)
}

func TestHTTPSyncImportsDownloadedWindsurfBeforeRefresh(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"planning", "later Claude download", "full retry during Claude download", "corrupt export"} {
		t.Run(stop, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			remote := newMirrorTestRemote(t)
			stateDB := remote.addWindsurfWorkspace(t, "original")
			database, hs := newMirrorSync(t, remote, t.TempDir())
			switch stop {
			case "planning":
				stopCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				hs.Progress = func(p syncpkg.Progress) {
					if strings.HasPrefix(p.Detail, "Planning import from") {
						cancel()
					}
				}
				_, err := hs.Run(stopCtx)
				require.ErrorIs(t, err, context.Canceled)
				hs.Progress = nil
			case "later Claude download", "full retry during Claude download":
				hs.Full = stop == "later Claude download"
				prepared, err := hs.Prepare(ctx)
				require.NoError(t, err)
				require.NoError(t, prepared.Close())
				// A full retry replaces the pending path entries with a full journal.
				hs.Full = stop == "full retry during Claude download"
				remote.writeSession(t, "one.jsonl", time.Unix(1700000000, 0), "unrelated")
				fallthrough
			case "corrupt export":
				remote.archiveBody = []byte("invalid tar data")
				_, err := hs.Run(ctx)
				require.Error(t, err)
				remote.archiveBody = nil
				hs.Full = false
			}

			// Replace the conversation without removing its workspace.
			conn, err := sql.Open("sqlite3", stateDB)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, `UPDATE ItemTable SET value = replace(value, 'original-session', 'replacement-session')`)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			hasSession := func(name string) bool {
				t.Helper()
				session, err := database.GetSession(ctx, "devbox~windsurf:"+name+"-session")
				require.NoError(t, err)
				return session != nil
			}
			require.False(t, hasSession("original"))
			_, err = hs.Run(ctx)
			require.NoError(t, err)
			assert.Equal(t, stop != "corrupt export", hasSession("original"))
			assert.Equal(t, stop == "corrupt export", hasSession("replacement"))
			_, err = hs.Run(ctx)
			require.NoError(t, err)
			assert.True(t, hasSession("replacement"))
		})
	}
}

func TestHTTPSyncReplayAfterExportCleanupFailure(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"removed all", "removed one"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			remote := newMirrorTestRemote(t)
			if mode == "removed one" {
				remote.addWindsurfWorkspace(t, "remaining")
			}
			removed := remote.addWindsurfFileScopedAgent(t)
			database, hs := newMirrorSync(t, remote, t.TempDir())
			hs.Full = true
			removeErr := errors.New("spool removal failed")
			hs.removeArchiveSpool = func(string) error { return removeErr }
			_, err := hs.Run(t.Context())
			require.ErrorIs(t, err, removeErr)

			hs.Full = false
			hs.removeArchiveSpool = nil
			require.NoError(t, os.Remove(removed))
			remote.targets = resolveTargetsForTest(t, config.Config{AgentDirs: remote.targets.Dirs})
			stats, err := hs.Run(t.Context())
			require.NoError(t, err)
			if mode == "removed one" {
				assert.Equal(t, 2, stats.SessionsSynced)
			}
			session, err := database.GetSession(t.Context(), "devbox~windsurf:replay-session")
			require.NoError(t, err)
			require.NotNil(t, session)
		})
	}
}

func TestHTTPSyncReplayAfterCancelledPlanning(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"incremental", "full"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			remote := newMirrorTestRemote(t)
			remote.addWindsurfFileScopedAgent(t)
			database, hs := newMirrorSync(t, remote, t.TempDir())
			hs.Full = mode == "full"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			hs.Progress = func(p syncpkg.Progress) {
				if strings.HasPrefix(p.Detail, "Planning import from") {
					cancel()
				}
			}
			_, err := hs.Run(ctx)
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, remote.archiveRequests, 1)

			hs.Full = false
			hs.Progress = nil
			delete(remote.targets.Dirs, parser.AgentWindsurf)
			delete(remote.targets.Files, parser.AgentWindsurf)
			_, err = hs.Run(t.Context())
			require.NoError(t, err)
			session, err := database.GetSession(t.Context(), "devbox~windsurf:replay-session")
			require.NoError(t, err)
			require.NotNil(t, session)
		})
	}
}

func TestHTTPSyncDisarmedFullReplayKeepsRemovedFileScopedTarget(t *testing.T) {
	remote := newMirrorTestRemote(t)
	stateDB := remote.addWindsurfFileScopedAgent(t)
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	journalPath := mirrorJournalPath(MirrorDir(dataDir, hs.Host))
	require.NoError(t, replaceMirrorChangeJournal(
		journalPath,
		MirrorChangeJournal{
			Version:          mirrorJournalVersion,
			FullImport:       true,
			FullImportReason: FullImportJournalRecovery,
			InvalidateAll:    true,
		},
	))

	first, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.Len(t, remote.archiveRequests, 1)
	require.NoError(t, first.Close())
	remote.writeSession(t, "one.jsonl", time.Unix(1700000000, 0), "unrelated")
	remote.archiveBody = []byte("truncated archive")
	_, err = hs.Run(t.Context())
	require.Error(t, err)
	remote.archiveBody = nil
	delete(remote.targets.Dirs, parser.AgentWindsurf)
	delete(remote.targets.Files, parser.AgentWindsurf)

	second, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	assert.Len(t, remote.archiveRequests, 3,
		"replay must not request a sanitized target that is no longer advertised")
	mirroredStateDB, err := safeRemappedRemotePath(
		MirrorDir(dataDir, hs.Host), stateDB,
	)
	require.NoError(t, err)
	require.FileExists(t, mirroredStateDB,
		"the prepared snapshot must survive current-target deletion handling")

	stats, err := second.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportJournalRecovery, stats.FullReason)
	assert.Equal(t, 2, stats.SessionsSynced)
	session, err := database.GetSession(
		t.Context(), "devbox~windsurf:replay-session",
	)
	require.NoError(t, err)
	assert.NotNil(t, session,
		"replay must retain the removed target's provider ownership")
	assert.NoFileExists(t, journalPath)
}

func TestHTTPSyncFileScopedOwnershipOverflowFallsBackToFullImport(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.addWindsurfFileScopedAgent(t)
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	mirrorRoot := MirrorDir(dataDir, hs.Host)
	journalPath := mirrorJournalPath(mirrorRoot)

	_, fileScoped := remote.targets.SplitFileScoped()
	observed, err := mirrorFileScopedPaths(mirrorRoot, fileScoped)
	require.NoError(t, err)
	observedBytes := 0
	for path := range observed {
		observedBytes += len(path)
	}
	require.Less(t, observedBytes, mirrorJournalMaxPathBytes)
	nearLimitPath := strings.Repeat(
		"a", mirrorJournalMaxPathBytes-observedBytes,
	)
	require.NoError(t, replaceMirrorChangeJournal(journalPath, MirrorChangeJournal{
		Version: mirrorJournalVersion,
		Entries: []MirrorChangeEntry{{
			Path: nearLimitPath,
		}},
	}))

	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	journal, err := loadMirrorChangeJournal(journalPath)
	require.NoError(t, err)
	assert.True(t, journal.FullImport)
	assert.Equal(t, FullImportJournalOverflow, journal.FullImportReason)
	assert.False(t, journal.InvalidateAll,
		"preparation must durably disarm the overflow marker before processing")
	assert.Equal(t, fileScoped.Dirs, journal.FileScopedDirs,
		"the overflow marker must retain ownership of the sanitized snapshot")
}

// addRooCodeAgent writes a RooCode globalStorage tree with taskCount
// tasks plus an mcp_settings.json secret, registers the resolved
// verbatim file-scoped targets on the remote, and returns the settings
// path and the per-task ui_messages.json transcripts.
func (r *mirrorTestRemote) addRooCodeAgent(
	t *testing.T, taskCount int, mtime time.Time,
) (string, []string) {
	t.Helper()

	rooRoot := filepath.Join(filepath.Dir(r.dir), "roo-cline")
	transcripts := make([]string, 0, taskCount)
	for i := range taskCount {
		taskDir := filepath.Join(rooRoot, "tasks", fmt.Sprintf("task-%d", i))
		require.NoError(t, os.MkdirAll(taskDir, 0o755))
		history := filepath.Join(taskDir, "history_item.json")
		require.NoError(t, os.WriteFile(history, fmt.Appendf(nil,
			`{"id":"task-%d","ts":1720000000000,"task":"task %d"}`, i, i), 0o644))
		messages := filepath.Join(taskDir, "ui_messages.json")
		require.NoError(t, os.WriteFile(messages, fmt.Appendf(nil,
			`[{"ts":1720000000000,"type":"say","say":"text","text":"hello %d"}]`,
			i), 0o644))
		require.NoError(t, os.Chtimes(history, mtime, mtime))
		require.NoError(t, os.Chtimes(messages, mtime, mtime))
		transcripts = append(transcripts, messages)
	}
	settingsDir := filepath.Join(rooRoot, "settings")
	require.NoError(t, os.MkdirAll(settingsDir, 0o755))
	mcpSettings := filepath.Join(settingsDir, "mcp_settings.json")
	require.NoError(t, os.WriteFile(mcpSettings,
		[]byte(`{"mcpServers":{"s":{"env":{"API_KEY":"sk-secret"}}}}`), 0o644))
	resolved := resolveTargetsForTest(t, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentRooCode: {rooRoot},
		},
	})
	r.targets.Dirs[parser.AgentRooCode] = resolved.Dirs[parser.AgentRooCode]
	if r.targets.Files == nil {
		r.targets.Files = make(map[parser.AgentType][]string)
	}
	r.targets.Files[parser.AgentRooCode] = resolved.Files[parser.AgentRooCode]
	return mcpSettings, transcripts
}

// RooCode is verbatim file-scoped: its curated files ride the
// manifest/delta path, so an appended transcript transfers alone
// instead of re-downloading the whole RooCode archive every sync, and
// the raw tree (mcp_settings.json secrets) still never leaves the
// remote.
func TestHTTPSyncMirrorRooCodeDeltaTransfersOnlyChangedTranscript(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 123456789, time.UTC)
	mcpSettings, transcripts := remote.addRooCodeAgent(t, 4, base)
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 4, stats.SessionsSynced)
	// Bootstrap: one full archive, and no recurring file-scoped
	// side-channel archive for a verbatim agent.
	require.Len(t, remote.archiveRequests, 1)
	assert.Nil(t, remote.archiveRequests[0].DeltaFiles)

	mirrorRoot := MirrorDir(dataDir, "devbox")
	mirroredTranscript, err := safeRemappedRemotePath(mirrorRoot, transcripts[0])
	require.NoError(t, err)
	assert.FileExists(t, mirroredTranscript)
	mirroredSettings, err := safeRemappedRemotePath(mirrorRoot, mcpSettings)
	require.NoError(t, err)
	assert.NoFileExists(t, mirroredSettings,
		"mcp_settings.json must never reach the mirror")

	// Append to one transcript: the delta request names exactly that
	// file — not the other tasks, not a full RooCode archive.
	changed := transcripts[0]
	require.NoError(t, os.WriteFile(changed, []byte(
		`[{"ts":1720000000000,"type":"say","say":"text","text":"hello 0"},`+
			`{"ts":1720000005000,"type":"say","say":"text","text":"continued"}]`,
	), 0o644))
	require.NoError(t, os.Chtimes(changed,
		base.Add(5*time.Second), base.Add(5*time.Second)))

	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	require.Len(t, remote.archiveRequests, 2)
	assert.Equal(t, []string{changed}, remote.archiveRequests[1].DeltaFiles)

	// Nothing changed: no archive request at all, so per-poll transfer
	// work is bounded by the changed batch, not the archive size.
	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 0, stats.SessionsSynced)
	assert.Len(t, remote.archiveRequests, 2)
}

// The mirror lock must already be held when the manifest is fetched:
// otherwise two concurrent syncs can fetch manifests in one order and
// apply them in another, and the stale manifest's deletion pass
// removes files the newer sync just mirrored.
func TestHTTPSyncHoldsMirrorLockDuringManifestFetch(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	mirrorRoot := MirrorDir(dataDir, "devbox")
	remote.onManifest = func() {
		// assert, not require: this runs on the server goroutine, where
		// FailNow must not be called.
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the sync holds the mirror lock, so only the context ends the acquire
		defer cancel()
		lock, err := AcquireMirrorLock(ctx, mirrorRoot)
		if lock != nil {
			// On regression the acquire succeeds; release immediately so
			// the sync under test fails on the assertion instead of
			// deadlocking against a leaked lock.
			_ = lock.Close()
		}
		assert.Error(t, err, "mirror lock must be held during the manifest fetch")
	}

	_, err := hs.Run(t.Context())
	require.NoError(t, err)
}

func TestPrepareHTTPSyncContributorDeltaCardinality(t *testing.T) {
	for _, fileCount := range []int{5, 50} {
		t.Run(strconv.Itoa(fileCount), func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			base := time.Date(2026, 7, 8, 10, 0, 0, 123456789, time.UTC)
			var changed string
			for i := range fileCount {
				path := remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i),
					base, fmt.Sprintf("session %d", i))
				if i == 0 {
					changed = path
				}
			}
			dataDir := t.TempDir()
			database, hs := newMirrorSync(t, remote, dataDir)

			prepared, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			require.Len(t, remote.archiveRequests, 1)
			assert.Nil(t, remote.archiveRequests[0].DeltaFiles)

			remote.writeSession(t, "000.jsonl", base.Add(time.Second),
				"session 0", "session 0 continued")
			hs.Full = true
			prepared, err = hs.Prepare(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, prepared.Close()) })
			contributor, err := prepared.RebuildContributor(t.Context())
			require.NoError(t, err)
			assert.True(t, contributor.ForceParse,
				"explicit full-import intent must reach the rebuild contributor")
			engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
			stats, err := engine.ResyncAllWithOptions(
				t.Context(), nil,
				syncpkg.RebuildOptions{Contributors: []syncpkg.RebuildContributor{
					contributor,
				}},
			)
			engine.Close()
			require.NoError(t, err)
			assert.False(t, stats.Aborted)
			require.NoError(t, prepared.Close())

			require.Len(t, remote.archiveRequests, 2)
			assert.Equal(t, []string{changed}, remote.archiveRequests[1].DeltaFiles)
		})
	}
}

func TestPreparedHTTPSyncContributorKeepsLockUntilClose(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "session.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "locked contributor")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	contributor, err := prepared.RebuildContributor(t.Context())
	require.NoError(t, err)

	contributorStarted := make(chan struct{})
	continueContributor := make(chan struct{})
	originalProgress := contributor.Progress
	contributor.Progress = func(progress syncpkg.Progress) syncpkg.Progress {
		if progress.Phase == syncpkg.PhaseDiscovering {
			select {
			case <-contributorStarted:
			default:
				close(contributorStarted)
				<-continueContributor
			}
		}
		return originalProgress(progress)
	}
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
	t.Cleanup(engine.Close)
	type rebuildResult struct {
		stats syncpkg.SyncStats
		err   error
	}
	rebuilt := make(chan rebuildResult, 1)
	go func() {
		stats, runErr := engine.ResyncAllWithOptions(
			t.Context(), nil,
			syncpkg.RebuildOptions{Contributors: []syncpkg.RebuildContributor{
				contributor,
			}},
		)
		rebuilt <- rebuildResult{stats: stats, err: runErr}
	}()
	select {
	case <-contributorStarted:
	case <-time.After(backgroundWaitTimeout):
		require.FailNow(t, "timed out waiting for contributor")
	}
	// The prepared source must retain its lock during contribution.
	assertMirrorLocked(t, prepared.Root())
	close(continueContributor)
	select {
	case result := <-rebuilt:
		require.NoError(t, result.err)
		assert.False(t, result.stats.Aborted)
	case <-time.After(backgroundWaitTimeout):
		require.FailNow(t, "timed out waiting for rebuild")
	}

	require.NoError(t, prepared.Close())
	assertMirrorUnlocked(t, MirrorDir(hs.DataDir, hs.Host))
}

func TestPrepareHTTPSyncUnchangedFullMakesNoArchiveRequest(t *testing.T) {
	for _, fileCount := range []int{5, 500} {
		t.Run(strconv.Itoa(fileCount), func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			mtime := time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC)
			for i := range fileCount {
				remote.writeSession(t, fmt.Sprintf("%03d.jsonl", i), mtime,
					fmt.Sprintf("session %d", i))
			}
			_, hs := newMirrorSync(t, remote, t.TempDir())

			prepared, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			require.Len(t, remote.archiveRequests, 1)

			hs.Full = true
			prepared, err = hs.Prepare(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, prepared.Close()) })
			assert.Len(t, remote.archiveRequests, 1,
				"unchanged full preparation must not transfer the %d-file mirror",
				fileCount)
		})
	}
}

func TestPrepareHTTPSyncManualMirrorRemovalBootstrapsFull(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)

	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	require.Len(t, remote.archiveRequests, 1)

	require.NoError(t, os.RemoveAll(MirrorDir(dataDir, "devbox")))
	prepared, err = hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })

	require.Len(t, remote.archiveRequests, 2)
	assert.Nil(t, remote.archiveRequests[1].DeltaFiles)
}

func TestPreparedHTTPSyncCloseReleasesLockAndRemovesLegacyRoot(t *testing.T) {
	t.Run("manifest mirror persists", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.writeSession(t, "a.jsonl",
			time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
		dataDir := t.TempDir()
		_, hs := newMirrorSync(t, remote, dataDir)

		prepared, err := hs.Prepare(t.Context())
		require.NoError(t, err)
		root := prepared.Root()
		assert.Equal(t, MirrorDir(dataDir, "devbox"), root)
		assert.DirExists(t, root)
		assert.Equal(t, remote.targets, prepared.Targets())
		assertMirrorLocked(t, root)

		require.NoError(t, prepared.Close())
		require.NoError(t, prepared.Close(), "persistent Close must be idempotent")
		assert.DirExists(t, root, "persistent mirror must survive Close")
		assertMirrorUnlocked(t, root)
	})

	t.Run("legacy root is owned", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusNotImplemented
		remote.writeSession(t, "a.jsonl",
			time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
		dataDir := t.TempDir()
		_, hs := newMirrorSync(t, remote, dataDir)

		prepared, err := hs.Prepare(t.Context())
		require.NoError(t, err)
		root := prepared.Root()
		assert.DirExists(t, root)
		assert.NotEqual(t, MirrorDir(dataDir, "devbox"), root)
		assert.NoDirExists(t, MirrorDir(dataDir, "devbox"))
		assertMirrorLocked(t, MirrorDir(dataDir, "devbox"))

		require.NoError(t, prepared.Close())
		require.NoError(t, prepared.Close(), "legacy Close must be idempotent")
		assert.NoDirExists(t, root, "owned legacy root must be removed")
		assertMirrorUnlocked(t, MirrorDir(dataDir, "devbox"))
	})
}

func TestPreparedHTTPSyncCloseRetriesFailedCleanup(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusNotImplemented
	remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	dataDir := t.TempDir()
	_, hs := newMirrorSync(t, remote, dataDir)
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	root := prepared.Root()

	removeErr := errors.New("transient remove failure")
	unlockErr := errors.New("transient unlock failure")
	removeCalls := 0
	prepared.removeRoot = func(path string) error {
		removeCalls++
		if removeCalls == 1 {
			return removeErr
		}
		return os.RemoveAll(path)
	}
	unlockCalls := 0
	prepared.releaseLock = func(lock *MirrorLockHandle) error {
		unlockCalls++
		if unlockCalls == 1 {
			return unlockErr
		}
		return lock.Close()
	}

	err = prepared.Close()
	require.ErrorIs(t, err, removeErr)
	require.ErrorIs(t, err, unlockErr)
	assert.DirExists(t, root)
	assertMirrorLocked(t, MirrorDir(dataDir, "devbox"))

	require.NoError(t, prepared.Close())
	assert.NoDirExists(t, root)
	assertMirrorUnlocked(t, MirrorDir(dataDir, "devbox"))
	require.NoError(t, prepared.Close(), "fully cleaned Close must be idempotent")
}

func TestPreparedHTTPSyncCloseTracksCleanupIndependently(t *testing.T) {
	prepareLegacy := func(t *testing.T) (*PreparedRemote, string) {
		t.Helper()
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusNotImplemented
		remote.writeSession(t, "a.jsonl",
			time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
		dataDir := t.TempDir()
		_, hs := newMirrorSync(t, remote, dataDir)
		prepared, err := hs.Prepare(t.Context())
		require.NoError(t, err)
		return prepared, MirrorDir(dataDir, "devbox")
	}

	t.Run("successful unlock is not repeated", func(t *testing.T) {
		prepared, mirrorRoot := prepareLegacy(t)
		removeErr := errors.New("transient remove failure")
		removeCalls := 0
		prepared.removeRoot = func(path string) error {
			removeCalls++
			if removeCalls == 1 {
				return removeErr
			}
			return os.RemoveAll(path)
		}
		unlockCalls := 0
		prepared.releaseLock = func(lock *MirrorLockHandle) error {
			unlockCalls++
			return lock.Close()
		}

		require.ErrorIs(t, prepared.Close(), removeErr)
		assertMirrorUnlocked(t, mirrorRoot)
		require.NoError(t, prepared.Close())
		assert.Equal(t, 1, unlockCalls)
	})

	t.Run("successful removal is not repeated", func(t *testing.T) {
		prepared, mirrorRoot := prepareLegacy(t)
		unlockErr := errors.New("transient unlock failure")
		removeCalls := 0
		prepared.removeRoot = func(path string) error {
			removeCalls++
			return os.RemoveAll(path)
		}
		unlockCalls := 0
		prepared.releaseLock = func(lock *MirrorLockHandle) error {
			unlockCalls++
			if unlockCalls == 1 {
				return unlockErr
			}
			return lock.Close()
		}

		require.ErrorIs(t, prepared.Close(), unlockErr)
		assert.NoDirExists(t, prepared.Root())
		assertMirrorLocked(t, mirrorRoot)
		require.NoError(t, prepared.Close())
		assert.Equal(t, 1, removeCalls)
		assertMirrorUnlocked(t, mirrorRoot)
	})
}

func TestPrepareHTTPSyncClearsOnlySelectedHostCacheBeforeMirrorMutation(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC)
	changed := remote.writeSession(t, "a.jsonl", base, "session a")
	remote.writeSession(t, "b.jsonl", base, "session b")
	remote.writeSession(t, "c.jsonl", base, "session c")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())

	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		"devbox", map[string]int64{changed: 101},
	))
	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		"other-host", map[string]int64{"/remote/other.jsonl": 202},
	))
	remote.writeSession(t, "a.jsonl", base.Add(time.Second),
		"session a", "continued")
	type cacheSnapshot struct {
		selected map[string]int64
		other    map[string]int64
		err      error
	}
	atArchive := make(chan cacheSnapshot, 1)
	remote.onArchive = func(ArchiveRequest) {
		selected, err := database.LoadRemoteSkippedFiles(t.Context(), "devbox")
		if err != nil {
			atArchive <- cacheSnapshot{err: err}
			return
		}
		other, err := database.LoadRemoteSkippedFiles(t.Context(), "other-host")
		atArchive <- cacheSnapshot{selected: selected, other: other, err: err}
	}

	prepared, err = hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	var snapshot cacheSnapshot
	select {
	case snapshot = <-atArchive:
	case <-time.After(backgroundWaitTimeout):
		require.FailNow(t, "timed out waiting for archive cache snapshot")
	}
	require.NoError(t, snapshot.err)
	assert.Equal(t, map[string]int64{changed: 101}, snapshot.selected,
		"cache pruning follows durable mirror mutation")
	assert.Equal(t, map[string]int64{"/remote/other.jsonl": 202}, snapshot.other)
	selected, err := database.LoadRemoteSkippedFiles(t.Context(), "devbox")
	require.NoError(t, err)
	assert.Empty(t, selected)
}

func TestPrepareHTTPSyncUnchangedPreservesSelectedHostCache(t *testing.T) {
	remote := newMirrorTestRemote(t)
	path := remote.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
	database, hs := newMirrorSync(t, remote, t.TempDir())
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())

	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		"devbox", map[string]int64{path: 303},
	))
	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		"other-host", map[string]int64{"/remote/other.jsonl": 304},
	))
	requests := len(remote.archiveRequests)
	prepared, err = hs.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	assert.Len(t, remote.archiveRequests, requests)
	selected, err := database.LoadRemoteSkippedFiles(t.Context(), "devbox")
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{path: 303}, selected)
	other, err := database.LoadRemoteSkippedFiles(t.Context(), "other-host")
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"/remote/other.jsonl": 304}, other)
}

func TestPrepareHTTPSyncFailureCleansOwnedResources(t *testing.T) {
	t.Run("manifest failure releases lock", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusInternalServerError
		_, hs := newMirrorSync(t, remote, t.TempDir())

		prepared, err := hs.Prepare(t.Context())
		require.Error(t, err)
		assert.Nil(t, prepared)
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, "devbox"))
	})

	t.Run("legacy extraction failure removes temp root", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusNotImplemented
		path := remote.writeSession(t, "a.jsonl",
			time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
		name, err := safeRemotePathArchiveName(path)
		require.NoError(t, err)
		remote.archiveBody = tarWithoutEndMarker(t, name, "partial legacy")
		tempParent := t.TempDir()
		setPortableTempDir(t, tempParent)
		_, hs := newMirrorSync(t, remote, t.TempDir())

		prepared, err := hs.Prepare(t.Context())
		require.Error(t, err)
		assert.Nil(t, prepared)
		roots, globErr := filepath.Glob(filepath.Join(tempParent, "agentsview-http-*"))
		require.NoError(t, globErr)
		assert.Empty(t, roots)
		assert.NoDirExists(t, MirrorDir(hs.DataDir, "devbox"))
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, "devbox"))
	})

	t.Run("failed mirror extraction leaves bytes and armed cache", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		path := remote.writeSession(t, "a.jsonl",
			time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC), "session a")
		name, err := safeRemotePathArchiveName(path)
		require.NoError(t, err)
		remote.archiveBody = tarWithoutEndMarker(t, name, "partial mirror")
		database, hs := newMirrorSync(t, remote, t.TempDir())
		require.NoError(t, database.ReplaceRemoteSkippedFiles(
			t.Context(),
			"devbox", map[string]int64{path: 404},
		))
		require.NoError(t, database.ReplaceRemoteSkippedFiles(
			t.Context(),
			"other-host", map[string]int64{"/remote/other.jsonl": 505},
		))

		prepared, err := hs.Prepare(t.Context())
		require.Error(t, err)
		assert.Nil(t, prepared)
		local, mapErr := safeRemappedRemotePath(MirrorDir(hs.DataDir, "devbox"), path)
		require.NoError(t, mapErr)
		body, readErr := os.ReadFile(local)
		require.NoError(t, readErr)
		assert.Equal(t, "partial mirror", string(body))
		selected, loadErr := database.LoadRemoteSkippedFiles(t.Context(), "devbox")
		require.NoError(t, loadErr)
		assert.Equal(t, map[string]int64{path: 404}, selected,
			"processing never starts, so the armed journal owns retry invalidation")
		journal, journalErr := loadMirrorChangeJournal(
			mirrorJournalPath(MirrorDir(hs.DataDir, "devbox")),
		)
		require.NoError(t, journalErr)
		require.Len(t, journal.Entries, 1)
		assert.True(t, journal.Entries[0].InvalidateCache)
		other, loadErr := database.LoadRemoteSkippedFiles(t.Context(), "other-host")
		require.NoError(t, loadErr)
		assert.Equal(t, map[string]int64{"/remote/other.jsonl": 505}, other)
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, "devbox"))
	})
}

func TestPrepareHTTPSyncsUnwindsPreparedSources(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failCleanup bool
	}{
		{"clean unwind", false},
		{"failed cleanup retains ownership", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remoteA := newMirrorTestRemote(t)
			remoteA.manifestStatus = http.StatusNotImplemented
			remoteA.writeSession(t, "a.jsonl",
				time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC), "host a")
			remoteB := newMirrorTestRemote(t)
			remoteB.manifestStatus = http.StatusInternalServerError
			remoteB.writeSession(t, "b.jsonl",
				time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC), "host b")

			dataDir := t.TempDir()
			tempParent := t.TempDir()
			setPortableTempDir(t, tempParent)
			database, syncA := newMirrorSync(t, remoteA, dataDir)
			syncA.Host = "host-a"
			syncB := syncA
			syncB.Host = "host-b"
			setHTTPSourceURL(t, &syncB, remoteB.ts.URL)
			syncB.DB = database
			preparedA := make(chan struct{})
			prepareAErr := make(chan error, 1)
			syncA.Lifecycle = &RemoteSyncLifecycle{PrepareFinished: func(err error) {
				prepareAErr <- err
				close(preparedA)
			}}
			// Fail B after A succeeds, so this exercises unwind of a prepared source.
			remoteB.onManifestRequest = func(r *http.Request) {
				select {
				case <-preparedA:
				case <-r.Context().Done():
				}
			}
			removeErr := errors.New("transient aggregate remove failure")
			unlockErr := errors.New("transient aggregate unlock failure")
			removeCalls := 0
			unlockCalls := 0
			var ownedRoot string
			prepared, err := prepareRemoteSyncs(
				t.Context(), []RemoteSync{syncB, syncA},
				func(ctx context.Context, hs RemoteSync) (*PreparedRemote, error) {
					source, prepareErr := hs.Prepare(ctx)
					if prepareErr != nil || hs.Host != "host-a" || !tc.failCleanup {
						return source, prepareErr
					}
					ownedRoot = source.Root()
					source.removeRoot = func(path string) error {
						removeCalls++
						if removeCalls == 1 {
							return removeErr
						}
						return os.RemoveAll(path)
					}
					source.releaseLock = func(lock *MirrorLockHandle) error {
						unlockCalls++
						if unlockCalls == 1 {
							return unlockErr
						}
						return lock.Close()
					}
					return source, nil
				},
			)
			require.NoError(t, <-prepareAErr)
			require.Error(t, err)
			var primary *HostError
			require.ErrorAs(t, err, &primary)
			assert.Equal(t, "host-b", primary.Host)
			if !tc.failCleanup {
				assert.Nil(t, prepared)
				assertMirrorUnlocked(t, MirrorDir(dataDir, "host-a"))
				assertMirrorUnlocked(t, MirrorDir(dataDir, "host-b"))
				roots, globErr := filepath.Glob(filepath.Join(tempParent, "agentsview-http-*"))
				require.NoError(t, globErr)
				assert.Empty(t, roots, "unwind removes the successful legacy root and spools")
				return
			}
			require.NotNil(t, prepared,
				"failed cleanup ownership must be returned with the preparation error")
			require.ErrorIs(t, err, removeErr)
			require.ErrorIs(t, err, unlockErr)
			statuses, statusErr := database.RemoteSyncStatuses(t.Context())
			require.NoError(t, statusErr)
			assert.NotEmpty(t, statuses["host-a"].LastError)
			assert.Equal(t, "prepare", primary.Operation)
			assert.Contains(t, err.Error(), `remote host "host-a" cleanup prepared source`)
			assert.DirExists(t, ownedRoot)
			assertMirrorLocked(t, MirrorDir(dataDir, "host-a"))

			require.NoError(t, prepared.Close())
			assert.NoDirExists(t, ownedRoot)
			assertMirrorUnlocked(t, MirrorDir(dataDir, "host-a"))
			require.NoError(t, prepared.Close(), "cleanup retry must remain idempotent")
		})
	}
}

func TestPrepareHTTPSyncRecordsLockPathFailure(t *testing.T) {
	remote := newMirrorTestRemote(t)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	require.NoError(t, os.MkdirAll(MirrorDir(hs.DataDir, hs.Host)+".lock", 0o700))
	_, err := PrepareRemoteSyncs(t.Context(), []RemoteSync{hs})
	require.Error(t, err)
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, statuses[hs.Host].LastError)
}

func TestPrepareAvailableHTTPSyncsOmitsOfflineHost(t *testing.T) {
	var progress []string
	syncs := []RemoteSync{
		{Host: "reachable", DB: dbtest.OpenTestDB(t), Progress: func(p syncpkg.Progress) {
			progress = append(progress, p.Detail)
		}},
		{Host: "offline", DB: dbtest.OpenTestDB(t), Progress: func(p syncpkg.Progress) {
			progress = append(progress, p.Detail)
		}},
	}
	prepared, unavailable, err := prepareRemoteSyncsWithUnavailable(
		t.Context(), syncs, true,
		func(_ context.Context, hs RemoteSync) (*PreparedRemote, error) {
			if hs.Host == "offline" {
				return nil, fakeTimeoutError{}
			}
			return &PreparedRemote{sync: hs}, nil
		},
	)

	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.Len(t, unavailable, 1)
	assert.Equal(t, "offline", unavailable[0].Host)
	require.Len(t, prepared.sources, 1)
	assert.Equal(t, "reachable", prepared.sources[0].sync.Host)
	options, release, err := prepared.BorrowRebuildOptions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"offline~"},
		options.UnavailableContributorIDPrefixes)
	require.Len(t, options.Contributors, 1)
	release()
	assert.Contains(t, progress, "Skipped offline remote host offline")
	require.NoError(t, prepared.Close())
}

func TestPrepareHTTPSyncsLegacySourcesDoNotCreateWorkingDirectoryLocks(t *testing.T) {
	remoteA := newMirrorTestRemote(t)
	remoteA.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 11, 11, 0, 0, 0, time.UTC), "host a")
	remoteB := newMirrorTestRemote(t)
	remoteB.writeSession(t, "b.jsonl",
		time.Date(2026, 7, 11, 11, 0, 0, 0, time.UTC), "host b")

	workingDir := t.TempDir()
	t.Chdir(workingDir)
	setPortableTempDir(t, t.TempDir())

	syncA := RemoteSync{
		DB:   dbtest.OpenTestDB(t),
		Host: "host-a", Source: HTTPSource{URL: remoteA.ts.URL, Client: remoteA.ts.Client()},
	}
	syncB := RemoteSync{
		DB:   dbtest.OpenTestDB(t),
		Host: "host-b", Source: HTTPSource{URL: remoteB.ts.URL, Client: remoteB.ts.Client()},
	}
	syncs := []RemoteSync{syncB, syncA}

	prepared, err := PrepareRemoteSyncs(t.Context(), syncs)
	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.Len(t, prepared.sources, 2)
	assert.Equal(t, []string{"host-a", "host-b"}, []string{
		prepared.sources[0].sync.Host, prepared.sources[1].sync.Host,
	})
	require.NoError(t, prepared.Close())

	assert.Equal(t, []string{"host-b", "host-a"}, []string{
		syncs[0].Host, syncs[1].Host,
	}, "preparation must not mutate caller ordering")
	assert.NoDirExists(t, filepath.Join(workingDir, "remote-mirrors"),
		"legacy sources have no persistent mirror lock identity")
}

func TestPrepareHTTPSyncsOrdersConcurrentCallersByMirrorLockPath(t *testing.T) {
	remoteA := newMirrorTestRemote(t)
	remoteA.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 11, 14, 0, 0, 0, time.UTC), "mirror a")
	remoteB := newMirrorTestRemote(t)
	remoteB.writeSession(t, "b.jsonl",
		time.Date(2026, 7, 11, 14, 0, 0, 0, time.UTC), "mirror b")

	base := t.TempDir()
	dataDirA := base + string(filepath.Separator) + "z" +
		string(filepath.Separator) + ".." + string(filepath.Separator) + "a-data"
	dataDirB := filepath.Join(base, "b-data")
	database, syncA := newMirrorSync(t, remoteA, dataDirA)
	syncA.Host = "shared-host"
	syncB := syncA
	syncB.DataDir = dataDirB
	setHTTPSourceURL(t, &syncB, remoteB.ts.URL)
	syncB.DB = database
	assert.Less(t, MirrorDir(dataDirA, syncA.Host), MirrorDir(dataDirB, syncB.Host))

	callerOneAtA := make(chan struct{})
	releaseCallerOneA := make(chan struct{})
	var callerOneAtAOnce stdsync.Once
	var orderMu stdsync.Mutex
	orders := map[string][]string{}
	record := func(caller, mirror string) {
		orderMu.Lock()
		orders[caller] = append(orders[caller], mirror)
		orderMu.Unlock()
	}
	remoteA.onManifestRequest = func(r *http.Request) {
		caller := r.Header.Get("Authorization")
		if caller == "Bearer caller-one" {
			callerOneAtAOnce.Do(func() { close(callerOneAtA) })
			select {
			case <-releaseCallerOneA:
			case <-r.Context().Done():
			}
		}
	}

	callerOne := []RemoteSync{syncB, syncA}
	setHTTPSourceToken(t, &callerOne[0], "caller-one")
	setHTTPSourceToken(t, &callerOne[1], "caller-one")
	callerTwo := []RemoteSync{syncA, syncB}
	setHTTPSourceToken(t, &callerTwo[0], "caller-two")
	setHTTPSourceToken(t, &callerTwo[1], "caller-two")
	for _, syncs := range [][]RemoteSync{callerOne, callerTwo} {
		for i := range syncs {
			hs := syncs[i]
			token := hs.Source.(HTTPSource).Token
			syncs[i].acquireMirrorLock = func(ctx context.Context, root string) (*MirrorLockHandle, error) {
				lock, err := AcquireMirrorLock(ctx, root)
				if err == nil {
					mirror := "mirror-b"
					if hs.DataDir == dataDirA {
						mirror = "mirror-a"
					}
					record("Bearer "+token, mirror)
				}
				return lock, err
			}
		}
	}
	type result struct {
		caller   string
		prepared *PreparedRemoteSyncs
		err      error
	}
	ctx, cancel := context.WithTimeout(t.Context(), backgroundWaitTimeout)
	defer cancel()
	results := make(chan result, 2)
	prepare := func(caller string, syncs []RemoteSync) {
		prepared, err := PrepareRemoteSyncs(ctx, syncs)
		results <- result{caller: caller, prepared: prepared, err: err}
	}
	go prepare("caller-one", callerOne)
	select {
	case <-callerOneAtA:
	case <-ctx.Done():
		orderMu.Lock()
		observedOrders := fmt.Sprint(orders)
		orderMu.Unlock()
		require.FailNow(t, "caller one did not reach its first canonical mirror",
			"orders=%s", observedOrders)
	}
	go prepare("caller-two", callerTwo)
	close(releaseCallerOneA)

	got := make(map[string]error, 2)
	for range 2 {
		select {
		case result := <-results:
			got[result.caller] = result.err
			if result.prepared != nil {
				require.NoError(t, result.prepared.Close())
			}
		case <-ctx.Done():
			require.FailNow(t, "concurrent preparation deadlocked",
				"orders=%v", orders)
		}
	}
	require.NoError(t, got["caller-one"])
	require.NoError(t, got["caller-two"])
	orderMu.Lock()
	assert.Equal(t, []string{"mirror-a", "mirror-b"}, orders["Bearer caller-one"])
	assert.Equal(t, []string{"mirror-a", "mirror-b"}, orders["Bearer caller-two"])
	orderMu.Unlock()
	assert.Equal(t, []string{"shared-host", "shared-host"}, []string{
		callerOne[0].Host, callerOne[1].Host,
	})
	assert.Equal(t, []string{dataDirB, dataDirA}, []string{
		callerOne[0].DataDir, callerOne[1].DataDir,
	}, "preparation must preserve caller-one input order")
	assert.Equal(t, []string{dataDirA, dataDirB}, []string{
		callerTwo[0].DataDir, callerTwo[1].DataDir,
	}, "preparation must preserve caller-two input order")
}

func TestPrepareHTTPSyncsRejectsDuplicateCanonicalLockIdentity(t *testing.T) {
	t.Run("clean parent alias", func(t *testing.T) {
		base := t.TempDir()
		canonical := filepath.Join(base, "data")
		alias := base + string(filepath.Separator) + "z" +
			string(filepath.Separator) + ".." + string(filepath.Separator) + "data"
		assertDuplicateCanonicalLockIdentity(t, canonical, alias)
	})

	t.Run("symlink parent alias", func(t *testing.T) {
		base := t.TempDir()
		realParent := filepath.Join(base, "real")
		require.NoError(t, os.MkdirAll(realParent, 0o755))
		linkParent := filepath.Join(base, "link")
		if err := os.Symlink(realParent, linkParent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		assertDuplicateCanonicalLockIdentity(
			t, filepath.Join(realParent, "data"), filepath.Join(linkParent, "data"),
		)
	})

	t.Run("case alias on insensitive volume", func(t *testing.T) {
		base := t.TempDir()
		probe := filepath.Join(base, "CaseSensitiveProbe")
		require.NoError(t, os.Mkdir(probe, 0o755))
		probeAlias := filepath.Join(base, "cASEsENSITIVEpROBE")
		actualInfo, err := os.Stat(probe)
		require.NoError(t, err)
		aliasInfo, err := os.Stat(probeAlias)
		if os.IsNotExist(err) {
			t.Skip("test volume is case-sensitive")
		}
		require.NoError(t, err)
		if !os.SameFile(actualInfo, aliasInfo) {
			t.Skip("case aliases do not identify the same directory")
		}
		require.NoError(t, os.Remove(probe))
		actualParent := filepath.Join(base, "InitiallyMissingCaseParent")
		aliasParent := filepath.Join(base, "iNITIALLYmISSINGcASEpARENT")
		assert.NoDirExists(t, actualParent)
		assert.NoDirExists(t, aliasParent)
		assertDuplicateCanonicalLockIdentity(
			t, filepath.Join(actualParent, "data"), filepath.Join(aliasParent, "data"),
		)
	})

	t.Run("unicode normalization alias", func(t *testing.T) {
		base := t.TempDir()
		probe := filepath.Join(base, "Caf\u00e9Probe")
		probeAlias := filepath.Join(base, "Cafe\u0301Probe")
		require.NoError(t, os.Mkdir(probe, 0o755))
		actualInfo, err := os.Stat(probe)
		require.NoError(t, err)
		aliasInfo, err := os.Stat(probeAlias)
		if os.IsNotExist(err) {
			t.Skip("test volume does not alias Unicode normalization forms")
		}
		require.NoError(t, err)
		if !os.SameFile(actualInfo, aliasInfo) {
			t.Skip("Unicode normalization forms identify different directories")
		}
		require.NoError(t, os.Remove(probe))
		actualParent := filepath.Join(base, "Caf\u00e9Missing")
		aliasParent := filepath.Join(base, "Cafe\u0301Missing")
		assert.NoDirExists(t, actualParent)
		assert.NoDirExists(t, aliasParent)
		assertDuplicateCanonicalLockIdentity(
			t, filepath.Join(actualParent, "data"), filepath.Join(aliasParent, "data"),
		)
	})
}

func assertDuplicateCanonicalLockIdentity(t *testing.T, dataDirA, dataDirB string) {
	t.Helper()

	remote := newMirrorTestRemote(t)
	remote.writeSession(t, "duplicate.jsonl",
		time.Date(2026, 7, 11, 14, 30, 0, 0, time.UTC), "duplicate")
	database, syncA := newMirrorSync(t, remote, dataDirA)
	syncA.Host = "shared-host"
	syncB := syncA
	syncB.DataDir = dataDirB
	syncB.DB = database
	manifestRequests := 0
	remote.onManifest = func() { manifestRequests++ }
	syncs := []RemoteSync{syncB, syncA}

	ctx, cancel := context.WithTimeout(t.Context(), backgroundWaitTimeout)
	defer cancel()
	prepared, err := PrepareRemoteSyncs(ctx, syncs)
	require.Error(t, err)
	assert.Nil(t, prepared)
	require.ErrorIs(t, err, ErrDuplicateMirrorLock)
	var hostErr *HostError
	require.ErrorAs(t, err, &hostErr)
	assert.Equal(t, "shared-host", hostErr.Host)
	assert.Equal(t, "resolve mirror lock", hostErr.Operation)
	assert.Contains(t, hostErr.Error(), `"shared-host"`)
	assert.Zero(t, manifestRequests,
		"duplicates must fail before acquiring a lock or preparing a source")
	lockArtifact := MirrorDir(dataDirA, syncA.Host) + ".lock"
	lockInfo, statErr := os.Stat(lockArtifact)
	require.NoError(t, statErr)
	assert.False(t, lockInfo.IsDir())
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), lockInfo.Mode().Perm(),
			"preflight creates only the same private lock artifact acquisition needs")
	}
	assert.Equal(t, []string{dataDirB, dataDirA}, []string{
		syncs[0].DataDir, syncs[1].DataDir,
	}, "duplicate detection must preserve caller order")
	lockCtx, lockCancel := context.WithTimeout(t.Context(), time.Second)
	defer lockCancel()
	lock, lockErr := AcquireMirrorLock(lockCtx, MirrorDir(dataDirA, syncA.Host))
	require.NoError(t, lockErr)
	require.NoError(t, lock.Close())
}

func TestPreparedHTTPSyncsHoldAllLocksUntilClose(t *testing.T) {
	remoteA := newMirrorTestRemote(t)
	remoteA.writeSession(t, "a.jsonl",
		time.Date(2026, 7, 11, 11, 0, 0, 0, time.UTC), "host a")
	remoteB := newMirrorTestRemote(t)
	remoteB.writeSession(t, "b.jsonl",
		time.Date(2026, 7, 11, 11, 0, 0, 0, time.UTC), "host b")
	dataDir := t.TempDir()
	database, syncA := newMirrorSync(t, remoteA, dataDir)
	syncA.Host = "host-a"
	syncB := syncA
	syncB.Host = "host-b"
	setHTTPSourceURL(t, &syncB, remoteB.ts.URL)
	syncB.DB = database

	prepared, err := PrepareRemoteSyncs(
		t.Context(), []RemoteSync{syncB, syncA},
	)
	require.NoError(t, err)
	options, release, err := prepared.BorrowRebuildOptions(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		release()
		require.NoError(t, prepared.Close())
	})
	assert.Equal(t, []string{"host-a", "host-b"}, []string{
		options.Contributors[0].Name, options.Contributors[1].Name,
	})

	require.ErrorIs(t, prepared.Close(), ErrPreparedInUse)
	_, _, err = prepared.BorrowRebuildOptions(t.Context())
	require.ErrorIs(t, err, ErrPreparedClosed,
		"a Close attempt ends new borrowing while retained ownership remains retryable")
	// All mirror locks stay held while borrowed, even after a refused Close.
	for _, host := range []string{"host-a", "host-b"} {
		assertMirrorLocked(t, MirrorDir(dataDir, host))
	}

	release()
	release()
	require.NoError(t, prepared.Close())
	for _, host := range []string{"host-a", "host-b"} {
		lockCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		competing, lockErr := AcquireMirrorLock(
			lockCtx, MirrorDir(dataDir, host),
		)
		cancel()
		require.NoError(t, lockErr, host)
		require.NotNil(t, competing, host)
		require.NoError(t, competing.Close())
	}
	_, _, err = prepared.BorrowRebuildOptions(t.Context())
	require.ErrorIs(t, err, ErrPreparedClosed,
		"closed aggregate cannot expose contributors")
}

func TestPreparedHTTPSyncsBorrowAndCloseAreRaceSafe(t *testing.T) {
	prepared := &PreparedRemoteSyncs{sources: []*PreparedRemote{{
		sync:        RemoteSync{DB: dbtest.OpenTestDB(t), Host: "race-host"},
		lock:        &MirrorLockHandle{},
		releaseLock: func(*MirrorLockHandle) error { return nil },
	}}}
	_, initialRelease, err := prepared.BorrowRebuildOptions(t.Context())
	require.NoError(t, err)
	start := make(chan struct{})
	borrowResults := make(chan error, 8)
	closeResult := make(chan error, 1)
	for range 8 {
		go func() {
			<-start
			_, release, borrowErr := prepared.BorrowRebuildOptions(t.Context())
			if borrowErr == nil {
				release()
				release()
			}
			borrowResults <- borrowErr
		}()
	}
	go func() {
		<-start
		closeResult <- prepared.Close()
	}()
	close(start)
	for range 8 {
		borrowErr := <-borrowResults
		assert.True(t, borrowErr == nil || errors.Is(borrowErr, ErrPreparedClosed),
			"unexpected borrow result: %v", borrowErr)
	}
	require.ErrorIs(t, <-closeResult, ErrPreparedInUse)
	initialRelease()
	require.NoError(t, prepared.Close())
}

func TestPreparedHTTPSyncsCloseReversesJoinsAndRetries(t *testing.T) {
	transient := errors.New("transient release")
	var order []string
	bCalls := 0
	prepared := &PreparedRemoteSyncs{sources: []*PreparedRemote{
		{
			lock: &MirrorLockHandle{},
			releaseLock: func(*MirrorLockHandle) error {
				order = append(order, "host-a")
				return nil
			},
		},
		{
			lock: &MirrorLockHandle{},
			releaseLock: func(*MirrorLockHandle) error {
				order = append(order, "host-b")
				bCalls++
				if bCalls == 1 {
					return transient
				}
				return nil
			},
		},
	}}

	require.ErrorIs(t, prepared.Close(), transient)
	assert.Equal(t, []string{"host-b", "host-a"}, order)
	require.NoError(t, prepared.Close())
	assert.Equal(t, []string{"host-b", "host-a", "host-b"}, order,
		"only failed ownership is retained for retry")
	require.NoError(t, prepared.Close(), "fully closed aggregate is idempotent")
}

func TestPrepareHTTPSyncRetainsCurrentSourceWhenCleanupFails(t *testing.T) {
	t.Run("single source", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusInternalServerError
		_, hs := newMirrorSync(t, remote, t.TempDir())
		unlockErr := errors.New("transient current-source unlock failure")
		unlockCalls := 0

		source, err := hs.prepare(t.Context(), func(source *PreparedRemote) {
			source.releaseLock = func(lock *MirrorLockHandle) error {
				unlockCalls++
				if unlockCalls == 1 {
					return unlockErr
				}
				return lock.Close()
			}
		})
		require.Error(t, err)
		require.NotNil(t, source)
		require.ErrorIs(t, err, unlockErr)
		var statusErr *StatusError
		require.ErrorAs(t, err, &statusErr)
		assertMirrorLocked(t, MirrorDir(hs.DataDir, hs.Host))

		require.NoError(t, source.Close())
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, hs.Host))
	})

	t.Run("aggregate current source", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusInternalServerError
		_, hs := newMirrorSync(t, remote, t.TempDir())
		unlockErr := errors.New("transient aggregate current-source unlock failure")
		unlockCalls := 0

		prepared, err := prepareRemoteSyncs(
			t.Context(), []RemoteSync{hs},
			func(ctx context.Context, hs RemoteSync) (*PreparedRemote, error) {
				return hs.prepare(ctx, func(source *PreparedRemote) {
					source.releaseLock = func(lock *MirrorLockHandle) error {
						unlockCalls++
						if unlockCalls <= 2 {
							return unlockErr
						}
						return lock.Close()
					}
				})
			},
		)
		require.Error(t, err)
		require.NotNil(t, prepared)
		require.ErrorIs(t, err, unlockErr)
		var hostErr *HostError
		require.ErrorAs(t, err, &hostErr)
		assert.Equal(t, hs.Host, hostErr.Host)
		assert.Equal(t, "prepare", hostErr.Operation)
		assert.Contains(t, err.Error(), "cleanup prepared source")
		assertMirrorLocked(t, MirrorDir(hs.DataDir, hs.Host))

		require.NoError(t, prepared.Close())
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, hs.Host))
	})
}

func TestHTTPSyncRunHandlesPreparationCleanupOwnership(t *testing.T) {
	t.Run("transient cleanup is completed before return", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusInternalServerError
		_, hs := newMirrorSync(t, remote, t.TempDir())
		unlockErr := errors.New("transient Run unlock failure")
		unlockCalls := 0
		base := hs
		hs.runPrepare = func(ctx context.Context) (*PreparedRemote, error) {
			return base.prepare(ctx, func(source *PreparedRemote) {
				source.releaseLock = func(lock *MirrorLockHandle) error {
					unlockCalls++
					if unlockCalls == 1 {
						return unlockErr
					}
					return lock.Close()
				}
			})
		}

		_, err := hs.Run(t.Context())
		require.Error(t, err)
		require.ErrorIs(t, err, unlockErr)
		var owner *PreparedCleanupError
		assert.NotErrorAs(t, err, &owner,
			"successful Run retry must not return cleanup ownership")
		assert.Equal(t, 2, unlockCalls)
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, hs.Host))
	})

	t.Run("persistent cleanup ownership is retryable from error", func(t *testing.T) {
		remote := newMirrorTestRemote(t)
		remote.manifestStatus = http.StatusInternalServerError
		_, hs := newMirrorSync(t, remote, t.TempDir())
		unlockErr := errors.New("persistent Run unlock failure")
		unlockCalls := 0
		base := hs
		hs.runPrepare = func(ctx context.Context) (*PreparedRemote, error) {
			return base.prepare(ctx, func(source *PreparedRemote) {
				source.releaseLock = func(lock *MirrorLockHandle) error {
					unlockCalls++
					if unlockCalls <= 2 {
						return unlockErr
					}
					return lock.Close()
				}
			})
		}

		_, err := hs.Run(t.Context())
		require.Error(t, err)
		require.ErrorIs(t, err, unlockErr)
		var statusErr *StatusError
		require.ErrorAs(t, err, &statusErr)
		var owner *PreparedCleanupError
		require.ErrorAs(t, err, &owner)
		assert.Equal(t, 2, unlockCalls, "Run must not double-close before returning")
		assertMirrorLocked(t, MirrorDir(hs.DataDir, hs.Host))

		require.NoError(t, owner.RetryCleanup())
		assert.Equal(t, 3, unlockCalls)
		assertMirrorUnlocked(t, MirrorDir(hs.DataDir, hs.Host))
		require.NoError(t, owner.RetryCleanup(), "cleanup retry is idempotent")
		assert.Equal(t, 3, unlockCalls)
	})
}

func TestCleanupRegistryBlocksLaterRunWithPreparedCleanupError(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.manifestStatus = http.StatusInternalServerError
	_, hs := newMirrorSync(t, remote, t.TempDir())
	unlockErr := errors.New("persistent registry unlock failure")
	unlockCalls := 0
	base := hs
	hs.runPrepare = func(ctx context.Context) (*PreparedRemote, error) {
		return base.prepare(ctx, func(source *PreparedRemote) {
			source.releaseLock = func(lock *MirrorLockHandle) error {
				unlockCalls++
				if unlockCalls <= 4 {
					return unlockErr
				}
				return lock.Close()
			}
		})
	}
	var registry CleanupRegistry
	callbacks := 0

	_, err := registry.Run(func() (SyncStats, error) {
		callbacks++
		return hs.Run(t.Context())
	})
	require.Error(t, err)
	var owner *PreparedCleanupError
	require.ErrorAs(t, err, &owner)
	require.ErrorIs(t, err, unlockErr)
	assert.Equal(t, 3, unlockCalls)
	assertMirrorLocked(t, MirrorDir(hs.DataDir, hs.Host))

	_, err = registry.Run(func() (SyncStats, error) {
		callbacks++
		return SyncStats{}, nil
	})
	var pending *PendingCleanupError
	require.ErrorAs(t, err, &pending)
	var retained *PreparedCleanupError
	require.ErrorAs(t, err, &retained)
	assert.Same(t, owner, retained)
	require.ErrorIs(t, err, owner)
	require.ErrorIs(t, err, unlockErr)
	assert.Equal(t, 1, callbacks, "pending cleanup must block the later callback")
	assert.Equal(t, 4, unlockCalls)
	assertMirrorLocked(t, MirrorDir(hs.DataDir, hs.Host))

	_, err = registry.Run(func() (SyncStats, error) {
		callbacks++
		return SyncStats{SessionsSynced: 1}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, callbacks)
	assert.Equal(t, 5, unlockCalls)
	assertMirrorUnlocked(t, MirrorDir(hs.DataDir, hs.Host))
}

func TestPreparedHTTPCloseAttemptMakesSourceUnusableUntilCleanupCompletes(t *testing.T) {
	unlockErr := errors.New("unlock remains pending")
	unlockCalls := 0
	prepared := &PreparedRemote{
		root: t.TempDir(),
		lock: &MirrorLockHandle{},
		releaseLock: func(*MirrorLockHandle) error {
			unlockCalls++
			if unlockCalls == 1 {
				return unlockErr
			}
			return nil
		},
	}

	require.ErrorIs(t, prepared.Close(), unlockErr)
	_, importErr := prepared.ImportActive(t.Context())
	require.ErrorContains(t, importErr, "closed")
	_, contributorErr := prepared.RebuildContributor(t.Context())
	require.ErrorContains(t, contributorErr, "closed")
	require.NoError(t, prepared.Close())
	assert.Equal(t, 2, unlockCalls)
}

type failingArchiveBody struct{ err error }

func (r failingArchiveBody) Read([]byte) (int, error) { return 0, r.err }
func (failingArchiveBody) Close() error               { return nil }

func TestCleanupRegistryRetainsFailedArchiveSpoolCleanup(t *testing.T) {
	spoolRoot := t.TempDir()
	readErr := errors.New("archive transfer failed")
	removeErr := errors.New("spool removal failed")
	removeCalls := 0
	hs := RemoteSync{removeArchiveSpool: func(path string) error {
		removeCalls++
		if removeCalls <= 2 {
			return removeErr
		}
		return os.RemoveAll(path)
	}}
	registry := new(CleanupRegistry)
	callbacks := 0

	_, err := registry.Run(func() (SyncStats, error) {
		callbacks++
		archive, downloadErr := hs.downloadArchive(
			t.Context(),
			&ArchiveStream{Body: failingArchiveBody{err: readErr}},
			"Downloading archive", spoolRoot,
		)
		assert.Nil(t, archive)
		return SyncStats{}, downloadErr
	})
	require.Error(t, err)
	require.ErrorIs(t, err, readErr)
	require.ErrorIs(t, err, removeErr)
	var owner *downloadedArchiveCleanupError
	require.ErrorAs(t, err, &owner)
	assert.Equal(t, 2, removeCalls, "registry retries cleanup before retaining it")

	_, err = registry.Run(func() (SyncStats, error) {
		callbacks++
		return SyncStats{SessionsSynced: 1}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, callbacks)
	assert.Equal(t, 3, removeCalls)
	entries, readDirErr := os.ReadDir(spoolRoot)
	require.NoError(t, readDirErr)
	assert.Empty(t, entries)
}

func TestPrepareHTTPSyncsCacheInvalidationFailureRetainsArmedJournal(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)
	path := remote.writeSession(t, "a.jsonl", base, "original")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	hs.Host = "readonly-host"
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())

	local, err := safeRemappedRemotePath(MirrorDir(dataDir, hs.Host), path)
	require.NoError(t, err)
	beforeBytes, err := os.ReadFile(local)
	require.NoError(t, err)
	beforeInfo, err := os.Stat(local)
	require.NoError(t, err)
	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		hs.Host, map[string]int64{path: beforeInfo.ModTime().UnixNano()},
	))
	requestsBefore := len(remote.archiveRequests)
	remote.writeSession(t, "a.jsonl", base.Add(time.Second),
		"replacement with a different size")
	readonly, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), database.Path()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })
	hs.DB = readonly

	preparedSet, err := PrepareRemoteSyncs(t.Context(), []RemoteSync{hs})
	require.Error(t, err)
	assert.Nil(t, preparedSet)
	var hostErr *HostError
	require.ErrorAs(t, err, &hostErr)
	assert.Equal(t, "readonly-host", hostErr.Host)
	require.ErrorIs(t, err, db.ErrReadOnly)
	afterBytes, readErr := os.ReadFile(local)
	require.NoError(t, readErr)
	afterInfo, statErr := os.Stat(local)
	require.NoError(t, statErr)
	assert.NotEqual(t, beforeBytes, afterBytes)
	assert.NotEqual(t, beforeInfo.ModTime(), afterInfo.ModTime())
	assert.Len(t, remote.archiveRequests, requestsBefore+1,
		"mirror mutation precedes scoped cache-prune persistence")
	journal, journalErr := loadMirrorChangeJournal(
		mirrorJournalPath(MirrorDir(dataDir, hs.Host)),
	)
	require.NoError(t, journalErr)
	require.Len(t, journal.Entries, 1)
	assert.True(t, journal.Entries[0].InvalidateCache)
	assertMirrorUnlocked(t, MirrorDir(dataDir, hs.Host))
}

func TestPrepareHTTPSyncSameMtimeSizeChangeRecoversAfterAbortedRebuild(t *testing.T) {
	remote := newMirrorTestRemote(t)
	base := time.Date(2026, 7, 11, 13, 0, 0, 0, time.UTC)
	changed := remote.writeSession(t, "changed.jsonl", base,
		"the original message is intentionally much longer")
	deleted := remote.writeSession(t, "deleted.jsonl", base, "retained archive row")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, stats.SessionsSynced)
	initial, err := database.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err)
	var changedSessionID string
	for _, session := range initial.Sessions {
		messages, messageErr := database.GetMessages(
			t.Context(), session.ID, 0, 10, true,
		)
		require.NoError(t, messageErr)
		if len(messages) == 1 && strings.Contains(
			messages[0].Content, "intentionally much longer",
		) {
			changedSessionID = session.ID
		}
	}
	require.NotEmpty(t, changedSessionID)

	require.NoError(t, database.ReplaceRemoteSkippedFiles(
		t.Context(),
		hs.Host, map[string]int64{changed: base.UnixNano()},
	))
	remote.writeSession(t, "changed.jsonl", base, "new")
	require.NoError(t, os.Remove(deleted))
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	changedLocal, err := safeRemappedRemotePath(prepared.Root(), changed)
	require.NoError(t, err)
	changedBytes, err := os.ReadFile(changedLocal)
	require.NoError(t, err)
	assert.Contains(t, string(changedBytes), "new")
	deletedLocal, err := safeRemappedRemotePath(prepared.Root(), deleted)
	require.NoError(t, err)
	assert.NoFileExists(t, deletedLocal)
	cache, err := database.LoadRemoteSkippedFiles(t.Context(), hs.Host)
	require.NoError(t, err)
	assert.Empty(t, cache, "cache invalidation commits before mirror mutation")
	require.NoError(t, prepared.Close(), "simulate rebuild abort before import")

	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2,
		"remote deletion must not delete the persistent archive row")
	messages, err := database.GetMessages(
		t.Context(), changedSessionID, 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "new", messages[0].Content)
}

func TestHTTPMirrorAppendRequiresTheWholeStoredPrefix(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	const thread = "019f0000-0000-7000-8000-000000000003"
	root := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	remote.targets.Dirs[parser.AgentCodex] = []string{root}
	stamp := time.Unix(1700000000, 0)
	claude := remote.writeSession(t, "growing.jsonl", stamp, "original")
	codex := filepath.Join(root, "rollout-2026-09-03T10-00-00-"+thread+".jsonl")
	// The rewrite below leaves the entire checkpoint anchor untouched.
	padding := strings.Repeat("x", sourcefile.CodexCheckpointAnchorSize+1)
	sources := []struct {
		id, path, body string
		line           func(string) string
	}{
		{hs.Host + "~growing", claude, "", func(text string) string {
			return testjsonl.ClaudeUserJSON(text, "2026-09-03T10:01:00Z") + "\n"
		}},
		{hs.Host + "~codex:" + thread, codex, testjsonl.CodexSessionMetaJSON(thread, "/work", "", "2026-09-03T10:00:00Z") + "\n", func(text string) string {
			return testjsonl.CodexMsgJSON("user", text, "2026-09-03T10:01:00Z") + "\n"
		}},
	}
	write := func() {
		t.Helper()
		for _, source := range sources {
			require.NoError(t, os.WriteFile(source.path, []byte(source.body), 0o600))
			require.NoError(t, os.Chtimes(source.path, stamp, stamp))
		}
	}
	for i, source := range sources {
		sources[i].body += source.line("original") + source.line(padding)
	}
	write()
	stats, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, stats.SessionsSynced)
	// A later row stops SQLite from reusing deleted row IDs.
	remote.writeSession(t, "sentinel.jsonl", stamp, "unrelated")
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	original := make(map[string]int64)
	for i, source := range sources {
		messages, err := database.GetAllMessages(t.Context(), source.id)
		require.NoError(t, err)
		require.Len(t, messages, 2)
		original[source.id] = messages[0].ID
		sources[i].body += source.line("appended")
	}
	// A full write can keep unchanged message IDs by diffing every row.
	// Reject a session upsert as well: a real append updates it in place.
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER reject_full_write BEFORE INSERT ON sessions
		BEGIN SELECT RAISE(FAIL, 'unexpected session replacement'); END;`)
	require.NoError(t, err)
	write()
	require.Equal(t, 2, cancelAfterMirrorWrites(t, hs).SessionsSynced)
	replay, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, JournalRetired, replay.JournalOutcome)
	assert.Zero(t, replay.FilesProcessed, "both appends already committed")
	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER reject_full_write")
	require.NoError(t, err)
	for i, source := range sources {
		messages, err := database.GetAllMessages(t.Context(), source.id)
		require.NoError(t, err)
		require.Len(t, messages, 3)
		assert.Equal(t, original[source.id], messages[0].ID, source.id)
		assert.Equal(t, "appended", messages[2].Content)
		sources[i].body = strings.Replace(source.body, "original", "modified", 1) + source.line("more")
	}
	write()
	stats, err = hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, stats.SessionsSynced)
	for _, source := range sources {
		messages, err := database.GetAllMessages(t.Context(), source.id)
		require.NoError(t, err)
		require.Len(t, messages, 4)
		assert.NotEqual(t, original[source.id], messages[0].ID, source.id)
		assert.Equal(t, "modified", messages[0].Content)
		assert.Equal(t, "more", messages[3].Content)
	}
}

func TestHTTPMirrorGrowthWithLateClaudeToolResult(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	path := remote.writeSession(t, "owner.jsonl", time.Unix(1700000000, 0), "run it")
	output := filepath.Join(filepath.Dir(path), "owner", "tool-results", "result.txt")
	placeholder := "<persisted-output>\nOutput too large. Full output saved to: " + output + "\n</persisted-output>"
	body := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("run it", "2026-09-03T10:00:00Z"),
		`{"type":"assistant","timestamp":"2026-09-03T10:00:01Z","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		fmt.Sprintf(`{"type":"user","timestamp":"2026-09-03T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":%q}]},"toolUseResult":{"persistedOutputPath":%q}}`, placeholder, output))
	readOutput := func() string {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		_, err := hs.Run(t.Context())
		require.NoError(t, err)
		messages, err := database.GetMessages(t.Context(), hs.Host+"~owner", 0, 10, true)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(messages), 2)
		require.Len(t, messages[1].ToolCalls, 1)
		return messages[1].ToolCalls[0].ResultContent
	}
	assert.NotEqual(t, "full output", readOutput())
	require.NoError(t, os.MkdirAll(filepath.Dir(output), 0o755))
	require.NoError(t, os.WriteFile(output, []byte("full output"), 0o600))
	body += testjsonl.ClaudeUserJSON("next", "2026-09-03T10:00:03Z") + "\n"
	assert.Equal(t, "full output", readOutput())
}

func TestHTTPMirrorSameMtimeGrowingRewriteFullParses(t *testing.T) {
	remote := newMirrorTestRemote(t)
	mtime := time.Date(2026, 7, 11, 14, 0, 0, 0, time.UTC)
	path := remote.writeSession(t, "growing-rewrite.jsonl", mtime, "old")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)

	first, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, first.SessionsSynced)
	before, err := os.Stat(path)
	require.NoError(t, err)

	remote.writeSession(
		t, "growing-rewrite.jsonl", mtime,
		"replacement with a deliberately larger body",
	)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Greater(t, after.Size(), before.Size())
	require.Equal(t, before.ModTime(), after.ModTime())

	second, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.SessionsSynced)
	assert.Zero(t, second.Skipped)
	messages, err := database.GetMessages(
		t.Context(), "devbox~growing-rewrite", 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(
		t, "replacement with a deliberately larger body",
		messages[0].Content,
	)
}

func TestHTTPMirrorBootstrapSameMtimeGrowingRewriteFullParses(t *testing.T) {
	remote := newMirrorTestRemote(t)
	mtime := time.Date(2026, 7, 11, 14, 30, 0, 0, time.UTC)
	path := remote.writeSession(t, "bootstrap-rewrite.jsonl", mtime, "old")
	dataDir := t.TempDir()
	database, hs := newMirrorSync(t, remote, dataDir)

	first, err := hs.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, first.SessionsSynced)
	before, err := os.Stat(path)
	require.NoError(t, err)

	remote.writeSession(
		t, "bootstrap-rewrite.jsonl", mtime,
		"replacement with a deliberately larger body",
	)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Greater(t, after.Size(), before.Size())
	require.Equal(t, before.ModTime(), after.ModTime())
	require.NoError(t, os.RemoveAll(MirrorDir(dataDir, hs.Host)))

	second, err := hs.Run(t.Context())
	require.NoError(t, err)
	assert.Equal(t, FullImportBootstrap, second.FullReason)
	assert.Equal(t, 1, second.SessionsSynced)
	assert.Zero(t, second.Skipped)
	messages, err := database.GetMessages(
		t.Context(), "devbox~bootstrap-rewrite", 0, 10, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(
		t, "replacement with a deliberately larger body",
		messages[0].Content,
	)
}

func TestHTTPMirrorInterruptedGrowingRewriteRetainsFullParse(t *testing.T) {
	for _, mode := range []string{"active import", "rebuild before contributor"} {
		t.Run(mode, func(t *testing.T) {
			remote := newMirrorTestRemote(t)
			mtime := time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC)
			remote.writeSession(t, "interrupted-rewrite.jsonl", mtime, "old")
			dataDir := t.TempDir()
			database, hs := newMirrorSync(t, remote, dataDir)
			_, err := hs.Run(t.Context())
			require.NoError(t, err)

			remote.writeSession(
				t, "interrupted-rewrite.jsonl", mtime,
				"replacement with a deliberately larger body",
			)
			prepared, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			switch mode {
			case "active import":
				_, err = prepared.ImportActive(cancelled)
			case "rebuild before contributor":
				contributor, contributorErr := prepared.RebuildContributor(cancelled)
				require.NoError(t, contributorErr)
				local := syncpkg.NewEngine(cancelled, database, syncpkg.EngineConfig{})
				t.Cleanup(local.Close)
				_, err = local.ResyncAllWithOptions(
					cancelled, nil, syncpkg.RebuildOptions{
						Contributors: []syncpkg.RebuildContributor{contributor},
					},
				)
			default:
				require.FailNowf(t, "test failed", "unknown interruption mode %q", mode)
			}
			require.ErrorIs(t, err, context.Canceled)
			require.NoError(t, prepared.Close())

			retried, err := hs.Run(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, retried.SessionsSynced)
			assert.Zero(t, retried.Skipped)
			messages, err := database.GetMessages(
				t.Context(), "devbox~interrupted-rewrite", 0, 10, true,
			)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(
				t, "replacement with a deliberately larger body",
				messages[0].Content,
			)
		})
	}
}

func tarWithoutEndMarker(t *testing.T, name, body string) []byte {
	t.Helper()
	archive := buildHTTPTestTar(t, map[string]string{name: body})
	require.GreaterOrEqual(t, len(archive), tarEndMarkerSize)
	return archive[:len(archive)-tarEndMarkerSize]
}

func setPortableTempDir(t *testing.T, dir string) {
	t.Helper()
	// Windows GetTempPath2 uses SystemTemp for processes running as SYSTEM.
	for _, name := range []string{"TMPDIR", "TMP", "TEMP", "SystemTemp"} {
		t.Setenv(name, dir)
	}
}

func assertMirrorLocked(t *testing.T, mirrorRoot string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the caller holds the mirror lock, so only the context ends the acquire
	defer cancel()
	lock, err := AcquireMirrorLock(ctx, mirrorRoot)
	if lock != nil {
		require.NoError(t, lock.Close())
	}
	require.Error(t, err)
}

func assertMirrorUnlocked(t *testing.T, mirrorRoot string) {
	t.Helper()
	lock, err := AcquireMirrorLock(t.Context(), mirrorRoot)
	require.NoError(t, err)
	require.NoError(t, lock.Close())
}

func setHTTPSourceURL(t *testing.T, hs *RemoteSync, url string) {
	t.Helper()
	source, ok := hs.Source.(HTTPSource)
	require.True(t, ok, "expected an HTTP source")
	source.URL = url
	hs.Source = source
}

func setHTTPSourceToken(t *testing.T, hs *RemoteSync, token string) {
	t.Helper()
	source, ok := hs.Source.(HTTPSource)
	require.True(t, ok, "expected an HTTP source")
	source.Token = token
	hs.Source = source
}

func TestHTTPDeltaTitleUpdateAndCorruptFileReturnsError(t *testing.T) {
	remote := newMirrorTestRemote(t)
	cliRoot := filepath.Join(remote.dir, "instance-a", "antigravity-acp")
	conversations := filepath.Join(cliRoot, "conversations")
	require.NoError(t, os.MkdirAll(conversations, 0o700))
	conn, err := sql.Open("sqlite3", filepath.Join(conversations, dbtest.AntigravityTitleID+".db"))
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, step_payload BLOB)")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	dbtest.WriteAntigravityTitleTranscript(t, cliRoot, "hello")
	dbtest.SetAntigravityTitle(t, cliRoot, "Original title")
	qwenDir := filepath.Join(filepath.Dir(remote.dir), "qwen")
	sessions := filepath.Join(qwenDir, "default", "sessions")
	require.NoError(t, os.MkdirAll(sessions, 0o755))
	remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentAntigravityCLI: {cliRoot}, parser.AgentQwenPaw: {qwenDir}}
	database, hs := newMirrorSync(t, remote, t.TempDir())
	_, err = hs.Run(t.Context())
	require.NoError(t, err)
	oldSync := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), hs.Host, oldSync, ""))
	require.NoError(t, database.RecordRemoteSyncOutcome(t.Context(), hs.Host, oldSync, "previous failure"))

	dbtest.SetAntigravityTitle(t, cliRoot, "Renamed title")
	require.NoError(t, os.WriteFile(filepath.Join(sessions, "broken.json"), []byte("{broken"), 0o600))
	stats, err := hs.Run(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, stats.Failed)
	assert.Equal(t, JournalProcessingFailures, stats.JournalOutcome)
	session, err := database.GetSessionFull(t.Context(), "devbox~antigravity-cli:"+dbtest.AntigravityTitleID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new("Renamed title"), session.SessionName)
	statuses, err := database.RemoteSyncStatuses(t.Context())
	require.NoError(t, err)
	assert.Equal(t, oldSync.Format(time.RFC3339), statuses[hs.Host].LastSync)
	assert.NotEmpty(t, statuses[hs.Host].LastError)
}

func TestHTTPMirrorDefersPromptHistoryToArchiveOwner(t *testing.T) {
	t.Parallel()
	remote := newMirrorTestRemote(t)
	database, hs := newMirrorSync(t, remote, t.TempDir())
	owner := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{Machine: "local"})
	t.Cleanup(owner.Close)
	ctx := syncpkg.WithWriteTurn(owner.WithRemoteSignals(t.Context()), owner.HoldExclusiveCtx)
	const stamp = "2026-01-01T00:00:00Z"
	path := remote.writeSession(t, "live.jsonl", time.Unix(1700000000, 0), "hello")
	_, err := hs.Run(ctx)
	require.NoError(t, err)
	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = f.WriteString(line + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		stats, err := hs.Run(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, stats.SessionsSynced)
	}
	loads := database.MessagesLoads.Load()
	appendLine(testjsonl.ClaudeAssistantJSON("key AKIA7QHWN2DKR4FYPLJM leaked", stamp))
	owner.FlushSignals()
	require.Equal(t, loads, database.MessagesLoads.Load())
	id := hs.Host + "~live"
	sess, err := database.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Equal(t, 1, sess.SecretLeakCount)

	for range 2 {
		appendLine(testjsonl.ClaudeUserJSON("Please fix the failing test in example.go", stamp))
	}
	require.Equal(t, loads, database.MessagesLoads.Load(), "closing each importer must leave prompt history queued")
	owner.FlushSignals()
	require.Equal(t, loads+1, database.MessagesLoads.Load())
	sess, err = database.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Equal(t, 1, sess.DuplicatePromptCount)
}
