package sessionmaterialize

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
)

func TestMaterializePiConfiguredSources(t *testing.T) {
	for _, mirror := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "mirror"}[mirror], func(t *testing.T) {
			root, dest := t.TempDir(), t.TempDir()
			cwd := filepath.Join(t.TempDir(), "o'neil checkout")
			require.NoError(t, os.Mkdir(cwd, 0o700))
			wantCwd, err := filepath.EvalSymlinks(cwd)
			require.NoError(t, err)
			t.Setenv("PI_CODING_AGENT_DIR", "")
			t.Setenv("PI_CODING_AGENT_SESSION_DIR", dest)
			cfg := config.Config{DataDir: root, InstallationID: "local", LocalMachineName: "local"}
			const native = "abc-session"
			const basename = "2026-01-01T00-00-00_abc-session.jsonl"
			name := filepath.Join(root, "original", "project", basename)
			stored := name
			s := &db.Session{ID: "pi:" + native, Agent: "pi", Machine: "local", FilePath: &stored}
			if mirror {
				cfg.RemoteHosts = []config.RemoteHost{{Host: "remote"}}
				s.ID, s.Machine = "remote~pi:"+native, "remote"
				remote := "/old/project/" + basename
				var err error
				name, err = remotesync.SafeRemappedRemotePath(remotesync.MirrorDir(root, "remote"), remote)
				require.NoError(t, err)
				stored = "remote:" + remote
			} else {
				cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentPi: {filepath.Join(root, "original")}}
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
			original := `{"type":"session", "id":"abc-session", "cwd" : "/old path", "parentSession":"/parent.jsonl"}` + "\n" + `{"type":"message","id":"branch","parentId":"first","message":{"role":"user","content":"hello"}}` + "\n"
			require.NoError(t, os.WriteFile(name, []byte(original), 0o600))
			result, err := Materialize(t.Context(), cfg, nil, s, cwd)
			require.NoError(t, err)
			require.Equal(t, "installed", result.Status)
			assert.Equal(t, wantCwd, result.Cwd)
			require.Equal(t, []string{filepath.Join(dest, basename)}, result.Paths)
			got, err := os.ReadFile(result.Paths[0])
			require.NoError(t, err)
			// All records and header fields except the cwd value must stay byte-identical.
			assert.Equal(t, `{"type":"session", "id":"abc-session", "cwd" : `+string(mustJSON(t, wantCwd))+`, "parentSession":"/parent.jsonl"}`+"\n"+`{"type":"message","id":"branch","parentId":"first","message":{"role":"user","content":"hello"}}`+"\n", string(got))
			result, err = Materialize(t.Context(), cfg, nil, s, cwd)
			require.NoError(t, err)
			assert.Equal(t, "unchanged", result.Status)
			// Temporary destination paths need no quoting; the checkout needs it.
			command := "cd '" + strings.ReplaceAll(wantCwd, "'", `'\''`) + "' && pi --session " + result.Paths[0]
			if runtime.GOOS == "windows" {
				command = "Set-Location -LiteralPath '" + strings.ReplaceAll(wantCwd, "'", "''") + "'; if ($?) { pi --session '" + result.Paths[0] + "' }"
			}
			assert.Equal(t, command, result.Command)
			// Resuming appends to the copy; a rerun keeps it and points back to it.
			require.NoError(t, os.WriteFile(result.Paths[0], append(got, `{"type":"message","id":"later"}`+"\n"...), 0o600))
			_, err = Materialize(t.Context(), cfg, nil, s, cwd)
			require.ErrorContains(t, err, "destination differs")
			require.ErrorContains(t, err, "resume it with: "+command)
			require.NoError(t, os.WriteFile(result.Paths[0], []byte(`{"type":"session","id":"other","cwd":"/x"}`+"\n"), 0o600))
			_, err = Materialize(t.Context(), cfg, nil, s, cwd)
			require.ErrorContains(t, err, "destination differs")
			assert.NotContains(t, err.Error(), "resume it with")
		})
	}
}

func TestPiSourceFallbackAndIdentity(t *testing.T) {
	root, dest := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", dest)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	cfg := config.Config{InstallationID: "local", LocalMachineName: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	stale := filepath.Join(root, "stale.jsonl")
	s := &db.Session{ID: "pi:target", Agent: "pi", Machine: "local", FilePath: &stale}
	data := []byte(`{"type":"session","id":"target","cwd":"/old"}` + "\n")
	// The search reads only headers, so an oversized other session is no obstacle.
	other := writePiSession(t, filepath.Join(root, "c", "timestamp_other.jsonl"), "other")
	require.NoError(t, os.Truncate(other, maxSourceBytes+1))
	a := filepath.Join(root, "a", "timestamp_target.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(a), 0o700))
	require.NoError(t, os.WriteFile(a, data, 0o600))
	result, err := Materialize(t.Context(), cfg, nil, s, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, a, result.Source)
	b := filepath.Join(root, "b", "timestamp_target.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(b), 0o700))
	require.NoError(t, os.WriteFile(b, data, 0o600))
	_, err = Materialize(t.Context(), cfg, nil, s, t.TempDir())
	require.ErrorContains(t, err, "ambiguous")
	// An oversized match is reported as too large, not as unavailable.
	require.NoError(t, os.Remove(b))
	require.NoError(t, os.Truncate(a, maxSourceBytes+1))
	_, err = Materialize(t.Context(), cfg, nil, s, t.TempDir())
	require.ErrorIs(t, err, errSourceSize)
	stored := "archive://root/source"
	s.FilePath = &stored
	_, err = Materialize(t.Context(), cfg, nil, s, t.TempDir())
	require.ErrorContains(t, err, "pi keeps no")
}

func TestPiHeaderIdentityAndDestination(t *testing.T) {
	for _, tc := range []struct{ header, id, basename, want string }{
		{`{"type":"session","id":"other","cwd":"/old"}`, "id", "id.jsonl", "identity"},
		{`{"type":"session","cwd":"/old"}`, "id", "time_id.jsonl", "identity"},
		{`{"type":"session","id":"id","cwd":"/a","cwd":"/b"}`, "id", "id.jsonl", "one cwd"},
		{`{"type":"session","id":"id","c\u0077d":"/a","cwd":"/b"}`, "id", "id.jsonl", "one cwd"},
		{`{"type":"session","id":"id"}`, "id", "id.jsonl", "one cwd"},
		{`{"type":"session","id":"id","id":"id","cwd":"/old"}`, "id", "id.jsonl", "more than one id"},
		{`{"type":"message","id":"id","cwd":"/old"}`, "id", "id.jsonl", "header"},
		{"\n \n", "id", "id.jsonl", "header"},
	} {
		t.Run(tc.want+tc.header, func(t *testing.T) {
			_, err := relocatePiHeader([]byte(tc.header), tc.id, tc.basename, "/new")
			require.ErrorContains(t, err, tc.want)
		})
	}
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	home := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", home)
	cwd := filepath.Join(string(filepath.Separator), "work", "project")
	dest, err := piDestination(t.Context(), cwd, "file.jsonl")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "sessions", "--work-project--", "file.jsonl"), dest)
}

func TestRelocatePiHeaderRewritesOnlyCwdAndID(t *testing.T) {
	const rest = "\n" + `{"type":"message","id":"m","cwd":"/old"}` + "\n"
	for _, tc := range []struct{ name, header, basename, want string }{
		{"leading blank lines", "\n \t\r\n" + `{"type":"session","id":"id","cwd":"/old"}`, "x.jsonl", "\n \t\r\n" + `{"type":"session","id":"id","cwd":"/new"}`},
		{"title named cwd", `{"type":"session","title":"cwd","id":"id","cwd" : "/old"}`, "x.jsonl", `{"type":"session","title":"cwd","id":"id","cwd" : "/new"}`},
		{"missing id", `{"type":"session", "cwd":"/old", "v":3}`, "id.jsonl", `{"type":"session", "cwd":"/new","id":"id", "v":3}`},
		{"null id before cwd", `{"id": null,"type":"session","cwd":"/old"}`, "id.jsonl", `{"id": "id","type":"session","cwd":"/new"}`},
		{"empty id", `{"type":"session","cwd":"/old","id":""}`, "id.jsonl", `{"type":"session","cwd":"/new","id":"id"}`},
		{"numeric id", `{"type":"session","cwd":"/old","id":7}`, "id.jsonl", `{"type":"session","cwd":"/new","id":"id"}`},
		{"boolean id", `{"type":"session","cwd":"/old","id":true}`, "id.jsonl", `{"type":"session","cwd":"/new","id":"id"}`},
		{"object id", `{"type":"session","cwd":"/old","id":{"a":[1]}}`, "id.jsonl", `{"type":"session","cwd":"/new","id":"id"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := relocatePiHeader([]byte(tc.header+rest), "id", tc.basename, "/new")
			require.NoError(t, err)
			assert.Equal(t, tc.want+rest, string(got))
		})
	}
}

func TestPiDestinationDirectories(t *testing.T) {
	cwd, agent, env := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agent)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	long := filepath.Join(string(filepath.Separator), strings.Repeat("d", 200), strings.Repeat("e", 100))
	dest, err := piDestination(t.Context(), long, "f.jsonl")
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(long))
	assert.Equal(t, filepath.Join(agent, "sessions", fmt.Sprintf("--%x--", sum[:16]), "f.jsonl"), dest)

	require.NoError(t, os.WriteFile(filepath.Join(agent, "settings.json"), []byte(`{"sessionDir":"global"}`), 0o600))
	dest, err = piDestination(t.Context(), cwd, "f.jsonl")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(cwd, "global", "f.jsonl"), dest, "global setting resolves from the checkout")
	project := filepath.Join(t.TempDir(), "project-sessions")
	require.NoError(t, os.MkdirAll(filepath.Join(cwd, ".pi"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cwd, ".pi", "settings.json"), []byte(`{"sessionDir":`+string(mustJSON(t, project))+`}`), 0o600))
	dest, err = piDestination(t.Context(), cwd, "f.jsonl")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(project, "f.jsonl"), dest, "project setting overrides global")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", env)
	dest, err = piDestination(t.Context(), cwd, "f.jsonl")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(env, "f.jsonl"), dest, "environment overrides settings")
}

func TestMaterializePiLocalOwnership(t *testing.T) {
	for _, tc := range []struct{ name, rootOwner, sessionMachine, wantErr string }{
		{name: "reporting machine owns unlabeled root", sessionMachine: "reported"},
		{name: "local alias", sessionMachine: "local"},
		{name: "machine name alias", sessionMachine: "laptop"},
		{name: "peer root needs exact owner", rootOwner: "peer", sessionMachine: "laptop", wantErr: "unavailable"},
		{name: "peer root exact owner", rootOwner: "peer", sessionMachine: "peer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PI_CODING_AGENT_SESSION_DIR", t.TempDir())
			cfg := config.Config{InstallationID: "install", ReportingMachineID: "reported", LocalMachineName: "laptop", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
			if tc.rootOwner != "" {
				cfg.SourceMachines = map[parser.AgentType]map[string]string{parser.AgentPi: {root: tc.rootOwner}}
			}
			name := writePiSession(t, filepath.Join(root, "--proj--", "time_own.jsonl"), "own")
			s := &db.Session{ID: "pi:own", Agent: "pi", Machine: tc.sessionMachine, FilePath: &name}
			_, err := Materialize(t.Context(), cfg, nil, s, t.TempDir())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestMaterializePiNestedRootOwnership(t *testing.T) {
	// A project folder configured as its own root for another machine stays
	// that machine's, even inside a root this machine owns, matching
	// ingestion; the parent's other files stay reachable.
	root := t.TempDir()
	nested := filepath.Join(root, "--foreign--")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	cfg := config.Config{
		InstallationID:   "install",
		LocalMachineName: "laptop",
		AgentDirs:        map[parser.AgentType][]string{parser.AgentPi: {root, nested}},
		SourceMachines:   map[parser.AgentType]map[string]string{parser.AgentPi: {root: "machine-a", nested: "machine-b"}},
	}
	foreign := writePiSession(t, filepath.Join(nested, "time_foreign.jsonl"), "foreign")
	own := writePiSession(t, filepath.Join(root, "--own--", "time_own.jsonl"), "own")
	stale := filepath.Join(root, "--own--", "time_gone.jsonl")
	for _, tc := range []struct{ name, machine, id, stored, want string }{
		{name: "stored path under foreign nested root", machine: "machine-a", id: "foreign", stored: foreign},
		{name: "discovered under foreign nested root", machine: "machine-a", id: "foreign", stored: stale},
		{name: "nested root owner", machine: "machine-b", id: "foreign", stored: foreign, want: foreign},
		{name: "stored path under parent", machine: "machine-a", id: "own", stored: own, want: own},
		{name: "discovered under parent", machine: "machine-a", id: "own", stored: stale, want: own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PI_CODING_AGENT_SESSION_DIR", t.TempDir())
			stored := tc.stored
			s := &db.Session{ID: "pi:" + tc.id, Agent: "pi", Machine: tc.machine, FilePath: &stored}
			result, err := Materialize(t.Context(), cfg, nil, s, t.TempDir())
			if tc.want == "" {
				require.ErrorContains(t, err, "unavailable")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Source)
		})
	}
}

func TestMaterializePiLinkedProjectAndSubagents(t *testing.T) {
	root, outside, dest, cwd := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", dest)
	cfg := config.Config{InstallationID: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	writePiSession(t, filepath.Join(outside, "time_linked.jsonl"), "linked")
	if err := os.Symlink(outside, filepath.Join(root, "--proj--")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	linked := filepath.Join(root, "--proj--", "time_linked.jsonl")
	stale := filepath.Join(root, "gone.jsonl")
	for _, stored := range []string{linked, stale} {
		s := &db.Session{ID: "pi:linked", Agent: "pi", Machine: "local", FilePath: &stored}
		result, err := Materialize(t.Context(), cfg, nil, s, cwd)
		require.NoError(t, err, stored)
		assert.Equal(t, linked, result.Source)
		assert.Equal(t, []string{filepath.Join(dest, "time_linked.jsonl")}, result.Paths)
	}

	for _, child := range []string{"child-a", "child-b"} {
		name := writePiSession(t, filepath.Join(root, "--proj--", "time_linked", child+"-run", "run-0", "session.jsonl"), child)
		s := &db.Session{ID: "pi:" + child, Agent: "pi", Machine: "local", FilePath: &name}
		result, err := Materialize(t.Context(), cfg, nil, s, cwd)
		require.NoError(t, err, child)
		assert.Equal(t, "installed", result.Status)
		assert.Equal(t, []string{filepath.Join(dest, child+".jsonl")}, result.Paths)
	}
}

func TestMaterializePiLinkedTranscript(t *testing.T) {
	// Pi discovery follows a transcript symlink wherever it points, so a
	// local transcript linked from outside its folder stays readable.
	root, outside, dest, cwd := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", dest)
	cfg := config.Config{InstallationID: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	target := writePiSession(t, filepath.Join(outside, "kept", "time_linked.jsonl"), "linked")
	linked := filepath.Join(root, "--proj--", "time_linked.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(linked), 0o700))
	if err := os.Symlink(target, linked); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, stored := range []string{linked, filepath.Join(root, "--proj--", "gone.jsonl")} {
		s := &db.Session{ID: "pi:linked", Agent: "pi", Machine: "local", FilePath: &stored}
		result, err := Materialize(t.Context(), cfg, nil, s, cwd)
		require.NoError(t, err, stored)
		assert.Equal(t, linked, result.Source)
		assert.Equal(t, []string{filepath.Join(dest, "time_linked.jsonl")}, result.Paths)
	}

	// A mirror holds copied files only, so a link out of it stays refused.
	data := t.TempDir()
	mirrorCfg := config.Config{DataDir: data, InstallationID: "local", RemoteHosts: []config.RemoteHost{{Host: "remote"}}}
	remote := "/old/project/time_linked.jsonl"
	mirrored, err := remotesync.SafeRemappedRemotePath(remotesync.MirrorDir(data, "remote"), remote)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(mirrored), 0o700))
	require.NoError(t, os.Symlink(target, mirrored))
	stored := "remote:" + remote
	s := &db.Session{ID: "remote~pi:linked", Agent: "pi", Machine: "remote", FilePath: &stored}
	_, err = Materialize(t.Context(), mirrorCfg, nil, s, cwd)
	require.ErrorContains(t, err, "outside configured root")
}

func TestMaterializePiStoredPathHoldsAnotherSession(t *testing.T) {
	// A session moved within its root, with another session now at its old
	// path, resolves to the moved transcript.
	root, dest := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", dest)
	cfg := config.Config{InstallationID: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}}
	stored := writePiSession(t, filepath.Join(root, "--old--", "time_other.jsonl"), "other")
	moved := writePiSession(t, filepath.Join(root, "--new--", "time_moved.jsonl"), "moved")
	s := &db.Session{ID: "pi:moved", Agent: "pi", Machine: "local", FilePath: &stored}
	result, err := Materialize(t.Context(), cfg, nil, s, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, moved, result.Source)
	assert.Equal(t, []string{filepath.Join(dest, "time_moved.jsonl")}, result.Paths)
}

func TestMaterializePiSymlinkedCheckout(t *testing.T) {
	const (
		native   = "sym-session"
		basename = "2026-01-01T00-00-00_sym-session.jsonl"
	)
	tests := []struct {
		name             string
		setup            func(t *testing.T) (linkedCwd, realCwd string)
		wantFolderSuffix string
		forbidFolderText string
	}{
		{
			name: "symlinked checkout",
			setup: func(t *testing.T) (string, string) {
				t.Helper()
				target := filepath.Join(t.TempDir(), "real-checkout")
				require.NoError(t, os.Mkdir(target, 0o700))
				link := filepath.Join(t.TempDir(), "linked-checkout")
				if err := os.Symlink(target, link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				realTarget, err := filepath.EvalSymlinks(target)
				require.NoError(t, err)
				return link, realTarget
			},
			wantFolderSuffix: "-real-checkout--",
			forbidFolderText: "linked-checkout",
		},
		{
			name: "symlinked parent",
			setup: func(t *testing.T) (string, string) {
				t.Helper()
				parentTarget := filepath.Join(t.TempDir(), "real-parent")
				checkout := filepath.Join(parentTarget, "checkout")
				require.NoError(t, os.MkdirAll(checkout, 0o700))
				parentLink := filepath.Join(t.TempDir(), "linked-parent")
				if err := os.Symlink(parentTarget, parentLink); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				realCheckout, err := filepath.EvalSymlinks(checkout)
				require.NoError(t, err)
				return filepath.Join(parentLink, "checkout"), realCheckout
			},
			wantFolderSuffix: "-real-parent-checkout--",
			forbidFolderText: "linked-parent",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			linkedCwd, realCwd := tc.setup(t)
			root, agentDir := t.TempDir(), t.TempDir()
			t.Setenv("PI_CODING_AGENT_DIR", agentDir)
			t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")

			src := writePiSession(t, filepath.Join(root, "--old--", basename), native)
			cfg := config.Config{
				InstallationID:   "local",
				LocalMachineName: "local",
				AgentDirs:        map[parser.AgentType][]string{parser.AgentPi: {root}},
			}
			s := &db.Session{ID: "pi:" + native, Agent: "pi", Machine: "local", FilePath: &src}

			result, err := Materialize(t.Context(), cfg, nil, s, linkedCwd)
			require.NoError(t, err)
			require.Equal(t, "installed", result.Status)
			assert.Equal(t, realCwd, result.Cwd)
			require.Len(t, result.Paths, 1)

			folder := filepath.Base(filepath.Dir(result.Paths[0]))
			assert.True(t, strings.HasPrefix(folder, "--") && strings.HasSuffix(folder, tc.wantFolderSuffix), "unexpected session folder %q", folder)
			assert.NotContains(t, folder, tc.forbidFolderText)
			assert.Equal(t, filepath.Join(agentDir, "sessions", folder, basename), result.Paths[0])

			got, err := os.ReadFile(result.Paths[0])
			require.NoError(t, err)
			assert.Equal(t, `{"type":"session","id":"`+native+`","cwd":`+string(mustJSON(t, realCwd))+`}`+"\n", string(got))

			wantCommand := "cd " + realCwd + " && pi --session " + result.Paths[0]
			if runtime.GOOS == "windows" {
				wantCommand = "Set-Location -LiteralPath '" + strings.ReplaceAll(realCwd, "'", "''") + "'; if ($?) { pi --session '" + strings.ReplaceAll(result.Paths[0], "'", "''") + "' }"
			}
			assert.Equal(t, wantCommand, result.Command)

			// Materializing via the resolved path targets the exact same destination.
			second, err := Materialize(t.Context(), cfg, nil, s, realCwd)
			require.NoError(t, err)
			assert.Equal(t, "unchanged", second.Status)
			assert.Equal(t, result.Paths, second.Paths)
			assert.Equal(t, realCwd, second.Cwd)
			assert.Equal(t, result.Command, second.Command)
		})
	}
}

func writePiSession(t *testing.T, name, id string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
	require.NoError(t, os.WriteFile(name, []byte(`{"type":"session","id":"`+id+`","cwd":"/old"}`+"\n"), 0o600))
	return name
}

func mustJSON(t *testing.T, value string) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}
