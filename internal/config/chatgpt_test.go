package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatGPTTable(t *testing.T) {
	const first = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const second = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tt := range []struct {
		name    string
		toml    string
		want    ChatGPTConfig
		wantErr string
	}{
		{name: "absent table"},
		{
			name: "entries default to selected and get a name",
			toml: "[agents.chatgpt]\n[[agents.chatgpt.projects]]\nid = \" G-P-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA \"\n" +
				"[[agents.chatgpt.projects]]\nid = \"" + second + "\"\nname = \"Research\"\nselected = false\n",
			want: ChatGPTConfig{Projects: []ChatGPTProject{
				{ID: first, Name: "Project aaaaaaaa", Selected: true},
				{ID: second, Name: "Research"},
			}},
		},
		{name: "regular lists off", toml: "[agents.chatgpt]\ninclude_regular = false\n", want: ChatGPTConfig{SkipRegular: true}},
		{name: "empty projects list", toml: "[agents.chatgpt]\ninclude_regular = true\nprojects = []\n", want: ChatGPTConfig{}},
		{
			name: "inline project table",
			toml: "[agents.chatgpt]\nprojects = [{ id = \"" + first + "\", name = \"Inline\", selected = false }]\n",
			want: ChatGPTConfig{Projects: []ChatGPTProject{{ID: first, Name: "Inline", Selected: false}}},
		},
		{name: "misspelled key", toml: "[agents.chatgpt]\nproject = []\n", wantErr: `unknown setting "project"`},
		{name: "include_regular string", toml: "[agents.chatgpt]\ninclude_regular = \"no\"\n", wantErr: "expected true or false"},
		{name: "invalid id", toml: "[[agents.chatgpt.projects]]\nid = \"g-p-short\"\n", wantErr: "entry 1: expected an id"},
		{
			name:    "repeated id",
			toml:    "[[agents.chatgpt.projects]]\nid = \"" + first + "\"\n[[agents.chatgpt.projects]]\nid = \"" + first + "\"\n",
			wantErr: "entry 2: repeats Project " + first,
		},
		{name: "unknown entry key", toml: "[[agents.chatgpt.projects]]\nid = \"" + first + "\"\nurl = \"x\"\n", wantErr: `entry 1: unknown setting "url"`},
		{name: "projects not tables", toml: "[agents.chatgpt]\nprojects = [\"" + first + "\"]\n", wantErr: "expected [[agents.chatgpt.projects]] entries"},
		{name: "projects mixed with non-table", toml: "[agents.chatgpt]\nprojects = [{ id = \"" + first + "\" }, \"bad\"]\n", wantErr: "expected [[agents.chatgpt.projects]] entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupTestEnv(t)
			if tt.toml != "" {
				writeRawConfig(t, dir, tt.toml)
			}
			cfg, err := LoadMinimal()
			require.NoError(t, err)
			if tt.wantErr != "" {
				require.NotNil(t, cfg.ChatGPT.Err)
				assert.Contains(t, cfg.ChatGPT.Err.Error(), tt.wantErr)
				assert.Contains(t, cfg.ChatGPT.Err.Error(), "ChatGPT Sync stays off")
				return
			}
			assert.Equal(t, tt.want, cfg.ChatGPT)
		})
	}
}

func TestUpdateChatGPTKeepsOtherSettingsAndHandEdits(t *testing.T) {
	const first = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const second = "g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	dir := setupTestEnv(t)
	writeRawConfig(t, dir, "port = 9123\n[agents.claude-ai]\norganizations = [\"11111111-1111-4111-8111-111111111111\"]\n")
	cfg, err := LoadMinimal()
	require.NoError(t, err)
	// An edit made after the daemon loaded its config is kept.
	writeRawConfig(t, dir, "port = 9123\n[agents.claude-ai]\norganizations = [\"11111111-1111-4111-8111-111111111111\"]\n"+
		"[[agents.chatgpt.projects]]\nid = \""+first+"\"\nname = \"Hand edit\"\n")
	require.NoError(t, cfg.UpdateChatGPT(func(c *ChatGPTConfig) error {
		c.Projects = append(c.Projects, ChatGPTProject{ID: second, Name: "Added"})
		c.SkipRegular = true
		return nil
	}))
	want := ChatGPTConfig{
		Projects:    []ChatGPTProject{{ID: first, Name: "Hand edit", Selected: true}, {ID: second, Name: "Added"}},
		SkipRegular: true,
	}
	assert.Equal(t, want, cfg.ChatGPT)

	reloaded, err := LoadMinimal()
	require.NoError(t, err)
	assert.Equal(t, want, reloaded.ChatGPT)
	assert.Equal(t, 9123, reloaded.Port)
	assert.Equal(t, []string{"11111111-1111-4111-8111-111111111111"}, reloaded.ClaudeAI.Organizations)
}

func TestUpdateChatGPTRefusesInvalidTable(t *testing.T) {
	dir := setupTestEnv(t)
	writeRawConfig(t, dir, "[agents.chatgpt]\ninclude_regular = \"no\"\n")
	cfg, err := LoadMinimal()
	require.NoError(t, err)
	path := filepath.Join(dir, "config.toml")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	err = cfg.UpdateChatGPT(func(*ChatGPTConfig) error {
		require.Fail(t, "update ran on an invalid table")
		return nil
	})
	var configErr *ChatGPTConfigError
	require.ErrorAs(t, err, &configErr)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestUpdateChatGPTDeletingLastProjectStaysValid(t *testing.T) {
	const first = "g-p-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	setupTestEnv(t)
	cfg, err := LoadMinimal()
	require.NoError(t, err)

	require.NoError(t, cfg.UpdateChatGPT(func(c *ChatGPTConfig) error {
		c.Projects = []ChatGPTProject{{ID: first, Name: "Only", Selected: true}}
		return nil
	}))
	require.NoError(t, cfg.UpdateChatGPT(func(c *ChatGPTConfig) error {
		c.Projects = nil
		return nil
	}))
	assert.Equal(t, ChatGPTConfig{}, cfg.ChatGPT)

	reloaded, err := LoadMinimal()
	require.NoError(t, err)
	require.Nil(t, reloaded.ChatGPT.Err)
	assert.Equal(t, ChatGPTConfig{}, reloaded.ChatGPT)

	// Editing the scope again with no saved Projects must succeed.
	require.NoError(t, reloaded.UpdateChatGPT(func(c *ChatGPTConfig) error {
		c.SkipRegular = true
		return nil
	}))
	reloadedAgain, err := LoadMinimal()
	require.NoError(t, err)
	require.Nil(t, reloadedAgain.ChatGPT.Err)
	assert.Equal(t, ChatGPTConfig{SkipRegular: true}, reloadedAgain.ChatGPT)
}

func TestUpdateChatGPTKeepsHandwrittenRows(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	const kept = "[[agents.chatgpt.projects]]\nid = ' G-P-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ' # work\nname  = ' Work ' # label\n[[agents.chatgpt.projects]]\nid = 'g-p-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' # default name\n"
	const last = "[[agents.chatgpt.projects]]\nid = 'g-p-cccccccccccccccccccccccccccccccc'\n"
	writeRawConfig(t, cfg.DataDir, kept+last)
	for _, remove := range []bool{false, true} {
		require.NoError(t, cfg.UpdateChatGPT(func(c *ChatGPTConfig) error {
			if remove {
				c.Projects = c.Projects[:2]
			} else {
				c.Projects[2].Selected = false
			}
			return nil
		}))
		data, err := os.ReadFile(cfg.configPath())
		require.NoError(t, err)
		if remove {
			assert.Equal(t, kept, string(data))
		} else {
			assert.Contains(t, string(data), kept+last)
			assert.Contains(t, string(data), "selected = false")
		}
	}
}

func TestUpdateChatGPTInlineProjects(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	const projects = "projects  = [{ id = ' G-P-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ', name = ' Work ' }] # saved\n"
	writeRawConfig(t, cfg.DataDir, "[agents.chatgpt]\ninclude_regular = true\n"+projects)
	require.NoError(t, cfg.UpdateChatGPT(func(c *ChatGPTConfig) error {
		c.SkipRegular = true
		return nil
	}))
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Equal(t, "[agents.chatgpt]\ninclude_regular = false\n"+projects, string(data))

	require.NoError(t, cfg.UpdateChatGPT(func(c *ChatGPTConfig) error {
		c.Projects[0].Selected = false
		return nil
	}))
	raw, err := cfg.readConfigMap()
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"agents": map[string]any{"chatgpt": map[string]any{
		"include_regular": false,
		"projects":        []any{map[string]any{"id": " G-P-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA ", "name": " Work ", "selected": false}},
	}}}, raw)
}
