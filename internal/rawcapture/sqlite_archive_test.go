package rawcapture

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func sqliteArchiveFixture(t *testing.T) (*captureTestProvider, parser.SourceRef, *sql.DB) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dbPath := filepath.Join(root, "state.db")
	writer, err := sql.Open(sqliteSnapshotDriverName, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; CREATE TABLE items(value TEXT); INSERT INTO items VALUES('from WAL');`)
	require.NoError(t, err)
	companion := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(companion, []byte("companion\n"), 0o600))
	provider := &captureTestProvider{Def: parser.AgentDef{Type: parser.AgentHermes}, Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLiteArchive, Snapshot: parser.RawCaptureSnapshotOnlineBackup}}, plan: parser.RawCapturePlan{ConfiguredRoot: root, CaptureRoot: root, SourceKey: dbPath, SnapshotPaths: []string{"state.db"}, Entries: []parser.RawCaptureEntry{{Path: "session.jsonl", LocalPath: companion}, {Path: "state.db", LocalPath: dbPath}}}}
	return provider, parser.SourceRef{Provider: parser.AgentHermes, Key: dbPath}, writer
}

func TestCapturerSQLiteArchiveBacksUpOnlyDatabase(t *testing.T) {
	provider, source, _ := sqliteArchiveFixture(t)
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, first.Status)
	base, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 2)
	companion, err := os.ReadFile(store.ObjectPath(base.Entries[0].Objects[0]))
	require.NoError(t, err)
	assert.Equal(t, "companion\n", string(companion))
	assert.NotContains(t, base.Entries[0].FileIdentity, "sqlite-online-backup:")
	assert.Equal(t, "sqlite-online-backup:state.db", base.Entries[1].FileIdentity)
	backup, err := sql.Open(sqliteSnapshotDriverName, sqliteSnapshotDSN(store.ObjectPath(base.Entries[1].Objects[0]), true))
	require.NoError(t, err)
	var value string
	require.NoError(t, backup.QueryRowContext(t.Context(), `SELECT value FROM items`).Scan(&value))
	assert.Equal(t, "from WAL", value)
	require.NoError(t, backup.Close())
	second, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, second.Status)
	require.NoError(t, os.WriteFile(provider.plan.Entries[0].LocalPath, []byte("replacement\n"), 0o600))
	third, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusCaptured, third.Status)
}

func TestCapturerAntigravityCLISkipsSharedBackupWhenUnchanged(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555551.pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0700))
	require.NoError(t, os.WriteFile(primary, []byte("synthetic"), 0600))
	db, err := sql.Open(sqliteSnapshotDriverName, filepath.Join(root, parser.AntigravitySummariesDBName))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TABLE summaries(value TEXT); INSERT INTO summaries VALUES('synthetic');`)
	require.NoError(t, err)
	provider, ok := parser.NewProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 1)
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	backup := capturer.sqliteBackup
	backups := 0
	capturer.sqliteBackup = func(ctx context.Context, conn *sql.Conn, destination string, maxBytes int64) error {
		backups++
		return backup(ctx, conn, destination, maxBytes)
	}
	first, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, first.Status)
	backups = 0
	second, err := capturer.Capture(t.Context(), provider, sources.Sources[0])
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, second.Status)
	assert.Zero(t, backups, "an unchanged database should not be copied again")
}

func TestCapturerSQLiteArchiveRejectsMembershipChange(t *testing.T) {
	for _, unchanged := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "unchanged"}[unchanged], func(t *testing.T) {
			provider, source, _ := sqliteArchiveFixture(t)
			store, _ := openCapturerTestStore(t, 1<<20)
			capturer := New(store)
			if unchanged {
				_, err := capturer.Capture(t.Context(), provider, source)
				require.NoError(t, err)
			}
			// The second plan call of the capture under test drops a member.
			initialPlanCalls := provider.planCalls.Load()
			provider.planHook = func(call int32) {
				if call == initialPlanCalls+2 {
					provider.plan.Entries = provider.plan.Entries[1:]
				}
			}
			_, err := capturer.Capture(t.Context(), provider, source)
			require.ErrorIs(t, err, ErrSourceChanged)
		})
	}
}

func TestCapturerSQLiteArchiveRejectsCompanionMutationDuringBackup(t *testing.T) {
	provider, source, _ := sqliteArchiveFixture(t)
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	backup := capturer.sqliteBackup
	capturer.sqliteBackup = func(ctx context.Context, conn *sql.Conn, destination string, maxBytes int64) error {
		require.NoError(t, os.WriteFile(provider.plan.Entries[0].LocalPath, []byte("changed during backup"), 0o600))
		return backup(ctx, conn, destination, maxBytes)
	}
	_, err := capturer.Capture(t.Context(), provider, source)
	require.ErrorIs(t, err, ErrSourceChanged)
}

func TestCapturerSQLiteArchiveReservesCompanionBeforeBackup(t *testing.T) {
	provider, source, _ := sqliteArchiveFixture(t)
	require.NoError(t, os.WriteFile(provider.plan.Entries[0].LocalPath, make([]byte, 1<<20), 0o600))
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	capturer.sqliteBackup = func(context.Context, *sql.Conn, string, int64) error {
		require.FailNow(t, "backup must not run without companion capacity")
		return nil
	}
	result, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusDegraded, result.Status)
}

func TestCapturerFileOnlyArchiveRechecksMembershipAfterUnchangedRead(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	file := filepath.Join(root, "first.jsonl")
	require.NoError(t, os.WriteFile(file, []byte("original\n"), 0o600))
	provider := &captureTestProvider{Def: parser.AgentDef{Type: parser.AgentHermes}, Caps: parser.Capabilities{RawCapture: parser.RawCaptureCapabilities{Support: parser.CapabilitySupported, Shape: parser.RawCaptureShapeSQLiteArchive, Snapshot: parser.RawCaptureSnapshotOnlineBackup}}, plan: parser.RawCapturePlan{ConfiguredRoot: root, CaptureRoot: root, SourceKey: filepath.Join(root, "state.db"), Entries: []parser.RawCaptureEntry{{Path: "first.jsonl", LocalPath: file}}}}
	source := parser.SourceRef{Provider: parser.AgentHermes, Key: provider.plan.SourceKey}
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	_, err = capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	mutated := false
	capturer.capturePhase = func(phase capturePhase, path string) {
		if phase != capturePhaseAfterRead || path != file || len(provider.plan.Entries) != 1 {
			return
		}
		added := filepath.Join(root, "second.jsonl")
		require.NoError(t, os.WriteFile(added, []byte("new member\n"), 0o600))
		provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{Path: "second.jsonl", LocalPath: added})
		mutated = true
	}
	_, err = capturer.Capture(t.Context(), provider, source)
	require.True(t, mutated)
	require.ErrorIs(t, err, ErrSourceChanged)
}

// Capture must release each observed file handle before moving to the next
// entry so large SQLite archives keep O(1) descriptors open rather than holding
// one descriptor per transcript.
func TestCapturerSQLiteArchiveReleasesObservedFileDescriptors(t *testing.T) {
	t.Parallel()
	provider, source, _ := sqliteArchiveFixture(t)
	root := provider.plan.CaptureRoot
	const transcriptCount = 32
	entries := []parser.RawCaptureEntry{{Path: "state.db", LocalPath: filepath.Join(root, "state.db")}}
	sessions := filepath.Join(root, "sessions")
	require.NoError(t, os.Mkdir(sessions, 0o700))
	for i := range transcriptCount {
		name := fmt.Sprintf("%04d.jsonl", i)
		local := filepath.Join(sessions, name)
		require.NoError(t, os.WriteFile(local, []byte("transcript\n"), 0o600))
		entries = append(entries, parser.RawCaptureEntry{Path: "sessions/" + name, LocalPath: local})
	}
	provider.plan.Entries = entries

	store, _ := openCapturerTestStore(t, 32<<20)
	capturer := New(store)
	defaultOpen := capturer.files.openRoot
	var opened []*os.File
	maxOpenBeforeNext := 0
	capturer.files.openRoot = func(dir *os.Root, rel string) (*os.File, error) {
		openNow := 0
		for _, handle := range opened {
			// Seek checks poll.FD closure on every platform, whereas Stat on
			// Windows returns ERROR_INVALID_HANDLE rather than os.ErrClosed.
			if _, err := handle.Seek(0, io.SeekCurrent); !errors.Is(err, os.ErrClosed) {
				openNow++
			}
		}
		if openNow > maxOpenBeforeNext {
			maxOpenBeforeNext = openNow
		}
		file, err := defaultOpen(dir, rel)
		if err == nil {
			opened = append(opened, file)
		}
		return file, err
	}

	result, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, result.Status)
	assert.GreaterOrEqual(t, len(opened), transcriptCount+1)
	assert.Zero(t, maxOpenBeforeNext, "each observed file handle must close before the next entry opens")
	for _, handle := range opened {
		_, seekErr := handle.Seek(0, io.SeekCurrent)
		require.ErrorIs(t, seekErr, os.ErrClosed)
	}

	base, found, err := store.CaptureBase(t.Context(), result.Source)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, base.Entries, transcriptCount+1)
}

func twoDatabaseArchiveFixture(t *testing.T) (*captureTestProvider, parser.SourceRef, string) {
	t.Helper()
	provider, source, _ := sqliteArchiveFixture(t)
	root := provider.plan.CaptureRoot
	second := filepath.Join(root, "summaries.db")
	writer, err := sql.Open(sqliteSnapshotDriverName, second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE summaries(value TEXT); INSERT INTO summaries VALUES('second WAL');`)
	require.NoError(t, err)
	provider.plan.SnapshotPaths = []string{"state.db", "summaries.db"}
	provider.plan.Entries = append(provider.plan.Entries, parser.RawCaptureEntry{Path: "summaries.db", LocalPath: second})
	return provider, source, second
}

func TestCapturerSQLiteArchiveBacksUpEverySnapshotPath(t *testing.T) {
	provider, source, _ := twoDatabaseArchiveFixture(t)
	store, _ := openCapturerTestStore(t, 1<<20)
	capturer := New(store)
	first, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	require.Equal(t, StatusCaptured, first.Status)
	base, ok, err := store.CaptureBase(t.Context(), first.Source)
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, base.Entries, 3)
	for i, want := range map[string]string{"state.db": "from WAL", "summaries.db": "second WAL"} {
		var entry int = -1
		for j, planned := range provider.plan.Entries {
			if planned.Path == i {
				entry = j
			}
		}
		require.GreaterOrEqual(t, entry, 0)
		assert.Equal(t, "sqlite-online-backup:"+i, base.Entries[entry].FileIdentity)
		backup, err := sql.Open(sqliteSnapshotDriverName, sqliteSnapshotDSN(store.ObjectPath(base.Entries[entry].Objects[0]), true))
		require.NoError(t, err)
		table := "items"
		if i == "summaries.db" {
			table = "summaries"
		}
		var value string
		require.NoError(t, backup.QueryRowContext(t.Context(), `SELECT value FROM `+table).Scan(&value))
		assert.Equal(t, want, value)
		require.NoError(t, backup.Close())
	}
	second, err := capturer.Capture(t.Context(), provider, source)
	require.NoError(t, err)
	assert.Equal(t, StatusUnchanged, second.Status)
}

func TestCapturerSQLiteArchiveRejectsSecondDatabaseReplacement(t *testing.T) {
	for _, rename := range []bool{false, true} {
		t.Run(map[bool]string{false: "replace", true: "rename"}[rename], func(t *testing.T) {
			provider, source, second := twoDatabaseArchiveFixture(t)
			store, _ := openCapturerTestStore(t, 1<<20)
			capturer := New(store)
			backup := capturer.sqliteBackup
			calls := 0
			capturer.sqliteBackup = func(ctx context.Context, conn *sql.Conn, destination string, maxBytes int64) error {
				calls++
				if calls == 1 {
					if rename {
						require.NoError(t, os.Rename(second, second+".moved"))
					} else {
						require.NoError(t, os.Remove(second))
						require.NoError(t, os.WriteFile(second, []byte("replacement"), 0o600))
					}
				}
				return backup(ctx, conn, destination, maxBytes)
			}
			_, err := capturer.Capture(t.Context(), provider, source)
			require.ErrorIs(t, err, ErrSourceChanged)
		})
	}
}
