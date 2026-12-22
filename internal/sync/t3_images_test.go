package sync

import (
	"encoding/base64"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/t3code/t3test"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/timeutil"
)

func TestT3PromptImages(t *testing.T) {
	t.Parallel()
	const id = "c3fb39cf-e132-4de9-a89b-bf0401ca2da1"
	home := t.TempDir()
	state := t3test.Write(t, home,
		t3test.Row{ThreadID: "thread", Driver: "claudeAgent", NativeID: id, Attachments: []string{"good", "missing", "link", "large", "bad"}},
		t3test.Row{ThreadID: "opencode-thread", Driver: "opencode", NativeID: id, Attachments: []string{"good"}},
	)
	dir := filepath.Join(filepath.Dir(state), "attachments")
	require.NoError(t, os.Mkdir(dir, 0o700))
	png, err := base64.StdEncoding.DecodeString(testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255}))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "good.png"), png, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.png"), png, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.png"), []byte("not an image"), 0o600))
	large := make([]byte, assets.MaxImageBytes+1)
	copy(large, png)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "large.png"), large, 0o600))
	require.NoError(t, os.Symlink("good.png", filepath.Join(dir, "link.png")))
	line := func(path string) string { return `[Attached image "screenshot.png" is saved at: ` + path + `]` }
	e := &Engine{db: openTestDB(t), t3StatePath: state, machine: "local"}
	sess := parser.ParsedSession{ID: id, Agent: parser.AgentClaude, Machine: "local"}
	for _, tc := range []struct {
		name, path          string
		inline              int
		session             parser.ParsedSession
		wantImage, wantLine bool
	}{
		{"capture", filepath.Join(dir, "good.png"), 0, sess, true, false},
		{"missing", filepath.Join(dir, "missing.png"), 0, sess, false, true},
		{"inline missing", filepath.Join(dir, "missing.png"), 1, sess, true, false},
		{"inline outside", filepath.Join(home, "good.png"), 1, sess, true, true},
		{"other thread", filepath.Join(dir, "other.png"), 0, sess, false, true},
		{"traversal", dir + "/../attachments/good.png", 0, sess, false, true},
		{"symlink", filepath.Join(dir, "link.png"), 0, sess, false, true},
		{"oversized", filepath.Join(dir, "large.png"), 0, sess, false, true},
		{"non image", filepath.Join(dir, "bad.png"), 0, sess, false, true},
		{"remote", filepath.Join(dir, "good.png"), 0, parser.ParsedSession{ID: id, Agent: parser.AgentClaude, Machine: "remote"}, false, true},
		{"provider", filepath.Join(dir, "good.png"), 0, parser.ParsedSession{ID: "opencode:" + id, Agent: parser.AgentOpenCode}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := line(tc.path)
			msg := parser.ParsedMessage{Role: parser.RoleUser, Content: "Review\n" + text}
			if tc.inline > 0 {
				msg.Images = []parser.MessageImage{{Reference: "inline"}}
			}
			messages := []parser.ParsedMessage{msg}
			e.captureT3Images(t.Context(), tc.session, messages)
			assert.Equal(t, tc.wantImage, len(messages[0].Images) > 0)
			assert.Equal(t, tc.wantLine, strings.Contains(messages[0].Content, text))
		})
	}
	t.Run("quoted name and dialogue", func(t *testing.T) {
		pathLine := `[Attached image "diagram "draft".png" is saved at: ` + filepath.Join(dir, "good.png") + `]`
		dialogue := "Look\n\n" + pathLine
		messages := []parser.ParsedMessage{{Role: parser.RoleUser, Content: dialogue, DialogueText: &dialogue}}
		e.captureT3Images(t.Context(), sess, messages)
		assert.Equal(t, "Look", *messages[0].DialogueText)
		assert.True(t, strings.HasSuffix(messages[0].Content, "\n\nLook"))
	})
	t.Run("system message", func(t *testing.T) {
		content := line(filepath.Join(dir, "good.png"))
		messages := []parser.ParsedMessage{{Role: parser.RoleUser, IsSystem: true, Content: content}}
		e.captureT3Images(t.Context(), sess, messages)
		assert.Equal(t, content, messages[0].Content)
	})
	t.Run("inline copy suppresses path", func(t *testing.T) {
		content := line(filepath.Join(dir, "good.png"))
		messages := []parser.ParsedMessage{{Role: parser.RoleUser, Content: "![image](asset://existing.png)\n\n" + content, Images: []parser.MessageImage{{Reference: "asset://existing.png", Body: []byte("different")}}}}
		e.captureT3Images(t.Context(), sess, messages)
		assert.NotContains(t, messages[0].Content, content)
		assert.Len(t, messages[0].Images, 1)
	})
	t.Run("partial inline keeps paths", func(t *testing.T) {
		content := line(filepath.Join(dir, "good.png")) + "\n" + line(filepath.Join(dir, "missing.png"))
		messages := []parser.ParsedMessage{{Role: parser.RoleUser, Content: content, Images: []parser.MessageImage{{Reference: "inline"}}}}
		e.captureT3Images(t.Context(), sess, messages)
		assert.Equal(t, content, messages[0].Content)
	})
	t.Run("prefixed engine keeps paths", func(t *testing.T) {
		content := line(filepath.Join(dir, "good.png"))
		messages := []parser.ParsedMessage{{Role: parser.RoleUser, Content: content}}
		remote := &Engine{t3StatePath: state, idPrefix: "remote~"}
		remote.captureT3Images(t.Context(), sess, messages)
		assert.Equal(t, content, messages[0].Content)
	})
	t.Run("full and incremental sync", func(t *testing.T) {
		root := t.TempDir()
		project := filepath.Join(root, "project-a")
		require.NoError(t, os.Mkdir(project, 0o700))
		path := filepath.Join(project, id+".jsonl")
		makeLine := func(uuid, parent, image string) string {
			body, err := json.Marshal(map[string]any{"type": "user", "uuid": uuid, "parentUuid": parent, "timestamp": "2026-01-07T12:00:00Z", "message": map[string]any{"content": line(image)}})
			require.NoError(t, err)
			return string(body) + "\n"
		}
		require.NoError(t, os.WriteFile(path, []byte(makeLine("71c64df8-0076-4a64-baab-df009db08a11", "", filepath.Join(dir, "good.png"))), 0o600))
		d := openTestDB(t)
		d.SetAssetsDir(t.TempDir())
		engine := NewEngine(t.Context(), d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
		t.Cleanup(engine.Close)
		engine.t3StatePath = state
		result := engine.SyncAll(t.Context(), nil)
		require.Zero(t, result.Failed)
		msgs := messageContents(t, d, id)
		require.Len(t, msgs, 1)
		assert.Contains(t, msgs[0], "asset://")
		assert.NotContains(t, msgs[0], "is saved at")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		require.NoError(t, err)
		_, err = f.WriteString(makeLine("91c64df8-0076-4a64-baab-df009db08a11", "71c64df8-0076-4a64-baab-df009db08a11", filepath.Join(dir, "good.png")))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		result = engine.SyncAll(t.Context(), nil)
		require.Zero(t, result.Failed)
		msgs = messageContents(t, d, id)
		require.Len(t, msgs, 2)
		assert.Contains(t, msgs[1], "asset://")
		assert.NotContains(t, msgs[1], "is saved at")
	})
}

func TestT3PromptImagesResyncAmbiguousMatch(t *testing.T) {
	t.Parallel()
	msg := parser.ParsedMessage{Role: parser.RoleUser, SourceUUID: "same", Content: "Look\n[Attached image \"image.png\" is saved at: /attachments/image.png]"}
	saved := db.Message{Role: string(parser.RoleUser), SourceUUID: "same", Timestamp: timeutil.Format(msg.Timestamp), Content: "![image](data:image/png;base64,AAEC)\n\nLook"}
	match, _ := matchingT3Message([]db.Message{saved}, msg)
	require.NotNil(t, match)
	match, _ = matchingT3Message([]db.Message{saved, saved}, msg)
	assert.Nil(t, match)
}

func TestT3PromptImagesSurviveResync(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"attachment removed", "state removed", "folder moved"} {
		t.Run(scenario, func(t *testing.T) {
			const id = "c3fb39cf-e132-4de9-a89b-bf0401ca2da1"
			home := t.TempDir()
			state := t3test.Write(t, home, t3test.Row{ThreadID: "thread", Driver: "claudeAgent", NativeID: id, Attachments: []string{"good"}})
			dir := filepath.Join(filepath.Dir(state), "attachments")
			require.NoError(t, os.Mkdir(dir, 0o700))
			png, err := base64.StdEncoding.DecodeString(testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255}))
			require.NoError(t, err)
			image := filepath.Join(dir, "good.png")
			require.NoError(t, os.WriteFile(image, png, 0o600))
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.Mkdir(project, 0o700))
			body, err := json.Marshal(map[string]any{"type": "user", "uuid": "71c64df8-0076-4a64-baab-df009db08a11", "timestamp": "2026-01-07T12:00:00Z", "message": map[string]any{"content": "Look\n\n[Attached image \"screenshot.png\" is saved at: " + image + "]"}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(project, id+".jsonl"), append(body, '\n'), 0o600))
			d := openTestDB(t)
			d.SetAssetsDir(t.TempDir())
			engine := NewEngine(t.Context(), d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
			t.Cleanup(engine.Close)
			engine.t3StatePath = state
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			before := messageContents(t, d, id)
			require.Len(t, before, 1)
			require.Contains(t, before[0], "asset://")
			require.NoError(t, os.Remove(image))
			if scenario == "state removed" {
				require.NoError(t, os.Remove(state))
			}
			if scenario == "folder moved" {
				engine.t3StatePath = filepath.Join(t.TempDir(), "statev2.sqlite")
			}
			require.Zero(t, engine.ResyncAll(t.Context(), nil).Failed)
			after := messageContents(t, d, id)
			assert.Equal(t, before, after)
		})
	}
}

func TestT3PromptImagesResyncRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                  string
		inline, shift, failedPublish, control bool
	}{
		{name: "inline transcript and missing state", inline: true},
		{name: "shifted message", shift: true},
		{name: "failed asset publication", failedPublish: true},
		{name: "control character in prompt", control: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "c3fb39cf-e132-4de9-a89b-bf0401ca2da1"
			home := t.TempDir()
			state := t3test.Write(t, home, t3test.Row{ThreadID: "thread", Driver: "claudeAgent", NativeID: id, Attachments: []string{"good"}})
			dir := filepath.Join(filepath.Dir(state), "attachments")
			require.NoError(t, os.Mkdir(dir, 0o700))
			encoded := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
			png, err := base64.StdEncoding.DecodeString(encoded)
			require.NoError(t, err)
			image := filepath.Join(dir, "good.png")
			require.NoError(t, os.WriteFile(image, png, 0o600))
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.Mkdir(project, 0o700))
			path := filepath.Join(project, id+".jsonl")
			var content any = "Look\n\n[Attached image \"screenshot.png\" is saved at: " + image + "]"
			if tc.control {
				content = "Look\x00 here\n\n[Attached image \"screenshot.png\" is saved at: " + image + "]"
			}
			if tc.inline {
				content = []any{map[string]any{"type": "text", "text": content}, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": encoded}}}
			}
			body, err := json.Marshal(map[string]any{"type": "user", "uuid": "original", "timestamp": "2026-01-07T12:00:00Z", "message": map[string]any{"content": content}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, append(body, '\n'), 0o600))
			d := openTestDB(t)
			assets := t.TempDir()
			if tc.failedPublish {
				assets = filepath.Join(t.TempDir(), "blocked")
				require.NoError(t, os.WriteFile(assets, []byte("file"), 0o600))
			}
			d.SetAssetsDir(assets)
			engine := NewEngine(t.Context(), d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
			t.Cleanup(engine.Close)
			engine.t3StatePath = state
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			before := messageContents(t, d, id)
			require.Len(t, before, 1)
			if tc.failedPublish {
				require.Contains(t, before[0], "data:image/png;base64,")
			} else {
				require.Contains(t, before[0], "asset://")
			}
			require.NoError(t, os.Remove(image))
			if tc.inline {
				require.NoError(t, os.Remove(state))
			}
			if tc.shift {
				prefix := `{"type":"user","uuid":"earlier","timestamp":"2026-01-07T11:59:00Z","message":{"content":"Earlier"}}` + "\n"
				require.NoError(t, os.WriteFile(path, append([]byte(prefix), append(body, '\n')...), 0o600))
			}
			require.Zero(t, engine.ResyncAll(t.Context(), nil).Failed)
			after := messageContents(t, d, id)
			assert.Equal(t, before[0], after[len(after)-1])
		})
	}
}

func TestT3PromptImagesResyncPartialAndIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, uuid, timestamp string
		reuse                 bool
	}{
		{"partial", "original", "2026-01-07T12:00:00Z", true},
		{"different uuid", "replacement", "2026-01-07T12:00:00Z", false},
		{"different timestamp", "original", "2026-01-07T12:00:01Z", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "c3fb39cf-e132-4de9-a89b-bf0401ca2da1"
			home := t.TempDir()
			state := t3test.Write(t, home, t3test.Row{ThreadID: "thread", Driver: "claudeAgent", NativeID: id, Attachments: []string{"good", "missing"}})
			dir := filepath.Join(filepath.Dir(state), "attachments")
			require.NoError(t, os.Mkdir(dir, 0o700))
			png, err := base64.StdEncoding.DecodeString(testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255}))
			require.NoError(t, err)
			image := filepath.Join(dir, "good.png")
			require.NoError(t, os.WriteFile(image, png, 0o600))
			line := func(path string) string { return `[Attached image "screenshot.png" is saved at: ` + path + `]` }
			missing := line(filepath.Join(dir, "missing.png"))
			content := "Look\n\n" + line(image) + "\n" + missing
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.Mkdir(project, 0o700))
			path := filepath.Join(project, id+".jsonl")
			writeMessage := func(uuid, timestamp string) {
				body, err := json.Marshal(map[string]any{"type": "user", "uuid": uuid, "timestamp": timestamp, "message": map[string]any{"content": content}})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(body, '\n'), 0o600))
			}
			writeMessage("original", "2026-01-07T12:00:00Z")
			d := openTestDB(t)
			d.SetAssetsDir(t.TempDir())
			engine := NewEngine(t.Context(), d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
			t.Cleanup(engine.Close)
			engine.t3StatePath = state
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			before := messageContents(t, d, id)
			require.Len(t, before, 1)
			require.Contains(t, before[0], "asset://")
			require.Contains(t, before[0], missing)
			require.NoError(t, os.Remove(image))
			writeMessage(tc.uuid, tc.timestamp)
			require.Zero(t, engine.ResyncAll(t.Context(), nil).Failed)
			messages, err := d.GetMessages(t.Context(), id, 0, 1, true)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			if tc.reuse {
				assert.Equal(t, before[0], messages[0].Content)
				require.NotNil(t, messages[0].DialogueText)
				assert.Equal(t, "Look\n\n"+missing, *messages[0].DialogueText)
			} else {
				assert.NotContains(t, messages[0].Content, "asset://")
				assert.Contains(t, messages[0].Content, line(image))
			}
		})
	}
}

func TestT3PromptImagesResyncPreservesSavedImageWhenOthersAppear(t *testing.T) {
	t.Parallel()
	const id = "c3fb39cf-e132-4de9-a89b-bf0401ca2da1"
	home := t.TempDir()
	state := t3test.Write(t, home, t3test.Row{ThreadID: "thread", Driver: "claudeAgent", NativeID: id, Attachments: []string{"a", "b", "c"}})
	dir := filepath.Join(filepath.Dir(state), "attachments")
	require.NoError(t, os.Mkdir(dir, 0o700))
	png, err := base64.StdEncoding.DecodeString(testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255}))
	require.NoError(t, err)
	a := filepath.Join(dir, "a.png")
	b := filepath.Join(dir, "b.png")
	c := filepath.Join(dir, "c.png")
	require.NoError(t, os.WriteFile(a, png, 0o600))
	line := func(path string) string { return `[Attached image "screenshot.png" is saved at: ` + path + `]` }
	content := "Look\n\n" + line(a) + "\n" + line(b) + "\n" + line(c)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.Mkdir(project, 0o700))
	body, err := json.Marshal(map[string]any{"type": "user", "uuid": "original", "timestamp": "2026-01-07T12:00:00Z", "message": map[string]any{"content": content}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(project, id+".jsonl"), append(body, '\n'), 0o600))
	d := openTestDB(t)
	d.SetAssetsDir(t.TempDir())
	engine := NewEngine(t.Context(), d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(engine.Close)
	engine.t3StatePath = state
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	before := messageContents(t, d, id)
	require.Len(t, before, 1)
	require.Contains(t, before[0], "asset://")
	require.Contains(t, before[0], line(b))
	require.Contains(t, before[0], line(c))
	require.NoError(t, os.Remove(a))
	require.NoError(t, os.WriteFile(b, png, 0o600))
	require.NoError(t, os.WriteFile(c, png, 0o600))
	require.Zero(t, engine.ResyncAll(t.Context(), nil).Failed)
	assert.Equal(t, before, messageContents(t, d, id))
}
