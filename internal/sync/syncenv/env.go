// Package syncenv sets up an engine with a test archive and agent folders, and
// writes sessions in the formats of several agents. Tests outside internal/sync
// use it to run whole syncs. The internal tests of internal/sync cannot import
// it; fixtures that they share are in package syncfixture.
package syncenv

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

type Env struct {
	ClaudeDir         string
	CodexDir          string
	CursorDir         string
	GeminiDir         string
	OpencodeDir       string
	KiloDir           string
	MimocodeDir       string
	ForgeDir          string
	PiebaldDir        string
	WarpDir           string
	IflowDir          string
	AmpDir            string
	PiDir             string
	OmpDir            string
	KiroDir           string
	ShelleyDir        string
	TraeDir           string
	WindsurfDir       string
	AntigravityCLIDir string
	DB                *archivedb.DB
	Engine            *sync.Engine
}

type TestEnvOpts struct {
	ClaudeDirs   []string
	CodexDirs    []string
	CursorDirs   []string
	OpencodeDirs []string
	kiloDirs     []string
	kiroDirs     []string
	Emitter      sync.Emitter
}

type Option func(*TestEnvOpts)

func Setup(t *testing.T, opts ...Option) *Env {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	options := TestEnvOpts{}
	for _, opt := range opts {
		opt(&options)
	}

	env := &Env{
		GeminiDir:         t.TempDir(),
		MimocodeDir:       t.TempDir(),
		ForgeDir:          t.TempDir(),
		PiebaldDir:        t.TempDir(),
		WarpDir:           t.TempDir(),
		IflowDir:          t.TempDir(),
		AmpDir:            t.TempDir(),
		PiDir:             t.TempDir(),
		OmpDir:            t.TempDir(),
		ShelleyDir:        t.TempDir(),
		AntigravityCLIDir: t.TempDir(),
		DB:                dbtest.OpenTestDB(t),
	}

	claudeDirs := options.ClaudeDirs
	if len(claudeDirs) == 0 {
		env.ClaudeDir = t.TempDir()
		claudeDirs = []string{env.ClaudeDir}
	} else {
		env.ClaudeDir = claudeDirs[0]
	}

	codexDirs := options.CodexDirs
	if len(codexDirs) == 0 {
		env.CodexDir = t.TempDir()
		codexDirs = []string{env.CodexDir}
	} else {
		env.CodexDir = codexDirs[0]
	}

	cursorDirs := options.CursorDirs
	if len(cursorDirs) == 0 {
		env.CursorDir = t.TempDir()
		cursorDirs = []string{env.CursorDir}
	} else {
		env.CursorDir = cursorDirs[0]
	}

	opencodeDirs := options.OpencodeDirs
	if len(opencodeDirs) == 0 {
		env.OpencodeDir = t.TempDir()
		opencodeDirs = []string{env.OpencodeDir}
	} else {
		env.OpencodeDir = opencodeDirs[0]
	}

	kiloDirs := options.kiloDirs
	if len(kiloDirs) == 0 {
		env.KiloDir = t.TempDir()
		kiloDirs = []string{env.KiloDir}
	} else {
		env.KiloDir = kiloDirs[0]
	}

	kiroDirs := options.kiroDirs
	if len(kiroDirs) == 0 {
		env.KiroDir = t.TempDir()
		kiroDirs = []string{env.KiroDir}
	} else {
		env.KiroDir = kiroDirs[0]
	}

	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude:         claudeDirs,
			parser.AgentCodex:          codexDirs,
			parser.AgentCursor:         cursorDirs,
			parser.AgentGemini:         {env.GeminiDir},
			parser.AgentOpenCode:       opencodeDirs,
			parser.AgentKilo:           kiloDirs,
			parser.AgentMiMoCode:       {env.MimocodeDir},
			parser.AgentForge:          {env.ForgeDir},
			parser.AgentPiebald:        {env.PiebaldDir},
			parser.AgentWarp:           {env.WarpDir},
			parser.AgentIflow:          {env.IflowDir},
			parser.AgentAmp:            {env.AmpDir},
			parser.AgentPi:             {env.PiDir},
			parser.AgentOMP:            {env.OmpDir},
			parser.AgentKiro:           kiroDirs,
			parser.AgentShelley:        {env.ShelleyDir},
			parser.AgentAntigravityCLI: {env.AntigravityCLIDir},
		},
		Machine: "local",
		Emitter: options.Emitter,
	})
	return env
}

func SetupFocused(t *testing.T, agents ...parser.AgentType) *Env {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	env := &Env{DB: dbtest.OpenTestDB(t)}
	agentDirs := make(map[parser.AgentType][]string, len(agents))
	for _, agent := range agents {
		dir := t.TempDir()
		assignFocusedAgentDir(t, env, agent, dir)
		agentDirs[agent] = []string{dir}
	}

	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: agentDirs,
		Machine:   "local",
	})
	return env
}

func SetupAgent(t *testing.T, agent parser.AgentType) *Env {
	t.Helper()
	return SetupFocused(t, agent)
}

func SetupAgentDirs(
	t *testing.T, agent parser.AgentType, dirs []string,
) *Env {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	require.NotEmpty(t, dirs, "focused fixture dirs")

	env := &Env{DB: dbtest.OpenTestDB(t)}
	assignFocusedAgentDir(t, env, agent, dirs[0])
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			agent: dirs,
		},
		Machine: "local",
	})
	return env
}

func assignFocusedAgentDir(
	t *testing.T, env *Env, agent parser.AgentType, dir string,
) {
	t.Helper()
	switch agent {
	case parser.AgentClaude:
		env.ClaudeDir = dir
	case parser.AgentCodex:
		env.CodexDir = dir
	case parser.AgentOpenCode:
		env.OpencodeDir = dir
	case parser.AgentGemini:
		env.GeminiDir = dir
	case parser.AgentKilo:
		env.KiloDir = dir
	case parser.AgentMiMoCode:
		env.MimocodeDir = dir
	case parser.AgentPiebald:
		env.PiebaldDir = dir
	case parser.AgentForge:
		env.ForgeDir = dir
	case parser.AgentWarp:
		env.WarpDir = dir
	case parser.AgentPi:
		env.PiDir = dir
	case parser.AgentOMP:
		env.OmpDir = dir
	case parser.AgentKiro:
		env.KiroDir = dir
	case parser.AgentShelley:
		env.ShelleyDir = dir
	case parser.AgentTrae:
		env.TraeDir = dir
	case parser.AgentWindsurf:
		env.WindsurfDir = dir
	case parser.AgentAntigravityCLI:
		env.AntigravityCLIDir = dir
	default:
		require.FailNowf(t, "test failed", "unsupported focused test fixture for %s", agent)
	}
}

// WriteSession creates a JSONL session file under baseDir at
// the given relative path, creating parent directories as
// needed. Returns the full file path.
func (e *Env) WriteSession(
	t *testing.T, baseDir, relPath, content string,
) string {
	t.Helper()
	path := filepath.Join(baseDir, relPath)
	dbtest.WriteTestFile(t, path, []byte(content))
	return path
}

// WriteClaudeSession creates a JSONL session file under the
// Claude projects directory.
func (e *Env) WriteClaudeSession(
	t *testing.T, projName, filename, content string,
) string {
	t.Helper()
	return e.WriteSession(
		t, e.ClaudeDir,
		filepath.Join(projName, filename), content,
	)
}

// WriteClaudeSessionForProject creates a JSONL session file under the
// Claude projects directory using a standard un-sanitized directory path.
func (e *Env) WriteClaudeSessionForProject(
	t *testing.T, dirPath, filename, content string,
) string {
	t.Helper()
	projName := strings.NewReplacer("/", "-", "\\", "-", ":", "-").
		Replace(dirPath)
	return e.WriteClaudeSession(t, projName, filename, content)
}

// WriteCodexSession creates a JSONL session file under the
// Codex date-based directory.
func (e *Env) WriteCodexSession(
	t *testing.T, dayPath, filename, content string,
) string {
	t.Helper()
	return e.WriteSession(
		t, e.CodexDir,
		filepath.Join(dayPath, filename), content,
	)
}

// WriteGeminiSession creates a JSON session file under the
// Gemini directory at the given relative path.
func (e *Env) WriteGeminiSession(
	t *testing.T, relPath, content string,
) string {
	t.Helper()
	return e.WriteSession(t, e.GeminiDir, relPath, content)
}

// WriteAmpThread creates an Amp thread JSON file under the
// configured Amp threads directory.
func (e *Env) WriteAmpThread(
	t *testing.T, filename, content string,
) string {
	t.Helper()
	return e.WriteSession(t, e.AmpDir, filename, content)
}

// WriteCursorSession creates a Cursor transcript file under
// the given cursorDir at <project>/agent-transcripts/<file>.
func (e *Env) WriteCursorSession(
	t *testing.T, cursorDir, project, filename,
	content string,
) string {
	t.Helper()
	return e.WriteSession(
		t, cursorDir,
		filepath.Join(
			project, "agent-transcripts", filename,
		),
		content,
	)
}

// WriteNestedCursorSession creates a Cursor transcript file under
// the nested layout <project>/agent-transcripts/<session>/<session><ext>.
func (e *Env) WriteNestedCursorSession(
	t *testing.T, cursorDir, project, sessionID, ext,
	content string,
) string {
	t.Helper()
	return e.WriteSession(
		t, cursorDir,
		filepath.Join(
			project, "agent-transcripts", sessionID,
			sessionID+ext,
		),
		content,
	)
}

func PiLikeProviderFixture(sessionID, cwd string) string {
	return strings.Join([]string{
		`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2025-01-01T10:00:00Z","cwd":"` + cwd + `"}`,
		`{"type":"message","id":"msg-1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"user","content":"Inspect the source."}}`,
		`{"type":"message","id":"msg-2","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"Ready.","model":"claude-opus-4-5"}}`,
	}, "\n")
}

// AssertResyncRoundTrip clears file_mtime to force a resync,
// runs SyncSingleSession, and verifies the session is stored
// and a subsequent SyncAll skips.
func (e *Env) AssertResyncRoundTrip(
	t *testing.T, sessionID string,
) {
	t.Helper()

	// Clear mtime to force resync on next check.
	err := e.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET file_mtime = NULL"+
				" WHERE id = ?",
			sessionID,
		)
		return err
	})
	require.NoError(t, err, "clear mtime for %s", sessionID)

	require.NoError(t, e.Engine.SyncSingleSession(sessionID))

	_, mtime, ok := e.DB.GetSessionFileInfo(t.Context(), sessionID)
	require.True(t, ok, "session file info not found")
	assert.NotZero(t, mtime, "SyncSingleSession did not store mtime")

	RunSyncAndAssert(t, e.Engine, sync.SyncStats{TotalSessions: 0 + 1, Synced: 0, Skipped: 1})
}

// UpdateSessionProject fetches the session, updates its
// Project field, and upserts it back. Reduces boilerplate
// for tests that need to override a single field.
func (e *Env) UpdateSessionProject(
	t *testing.T, sessionID, project string,
) {
	t.Helper()

	sess, err := e.DB.GetSessionFull(
		t.Context(), sessionID,
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "session %q not found", sessionID)
	sess.Project = project
	require.NoError(t, e.DB.UpsertSession(t.Context(), *sess), "UpsertSession")
}
