package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/parser"
)

// ChatGPTConfig is the [agents.chatgpt] table: the ChatGPT Projects that
// Sync reads besides the regular chat lists.
type ChatGPTConfig struct {
	// Projects lists saved Projects in sync order.
	Projects []ChatGPTProject
	// SkipRegular is set by include_regular = false, which leaves the
	// active and archived chat lists out of Sync.
	SkipRegular bool
	// Err holds a problem in the table. Sync and Project edits refuse to
	// run while it is set, so a typo never changes what Sync reads.
	Err *ChatGPTConfigError
}

// ChatGPTProject is one [[agents.chatgpt.projects]] entry.
type ChatGPTProject struct {
	ID   string
	Name string
	// Selected includes the Project in Sync. An entry without the key is
	// selected.
	Selected bool
}

// SelectedProjects returns the Projects Sync reads, in sync order.
func (c ChatGPTConfig) SelectedProjects() []ChatGPTProject {
	var selected []ChatGPTProject
	for _, project := range c.Projects {
		if project.Selected {
			selected = append(selected, project)
		}
	}
	return selected
}

// ChatGPTConfigError is a problem in [agents.chatgpt].
type ChatGPTConfigError struct {
	Path    string
	Key     string
	Reason  string
	Unknown bool
}

func (e *ChatGPTConfigError) Error() string {
	const off = " ChatGPT Sync stays off until this is fixed."
	if e.Unknown {
		return fmt.Sprintf("%s has an unknown setting %q under [agents.chatgpt]. "+
			"Remove it or correct its name."+off, e.Path, e.Key)
	}
	return fmt.Sprintf("%s has an invalid value for %q under [agents.chatgpt]: %s."+off,
		e.Path, e.Key, e.Reason)
}

var chatGPTProjectID = regexp.MustCompile(`^g-p-[0-9a-f]{32}$`)

// ValidChatGPTProjectID reports whether id has the form of a ChatGPT
// Project ID, such as the g-p-... segment of a Project page link.
func ValidChatGPTProjectID(id string) bool {
	return chatGPTProjectID.MatchString(id)
}

// ValidChatGPTProjectName reports whether name can label a saved Project:
// at most 80 characters of valid UTF-8 without control characters.
func ValidChatGPTProjectName(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsFunc(name, unicode.IsControl) &&
		utf8.RuneCountInString(name) <= 80
}

// DefaultChatGPTProjectName labels a Project saved without a name.
func DefaultChatGPTProjectName(id string) string {
	return "Project " + id[len(id)-8:]
}

// parseChatGPTTable reads [agents.chatgpt]. Unknown keys are errors because
// a misspelled key would otherwise change what Sync reads.
func parseChatGPTTable(cfgPath string, agents any) ChatGPTConfig {
	table, _ := agents.(map[string]any)
	raw, exists := table[string(parser.AgentChatGPT)]
	if !exists {
		return ChatGPTConfig{}
	}
	fail := func(key, reason string, unknown bool) ChatGPTConfig {
		return ChatGPTConfig{Err: &ChatGPTConfigError{Path: cfgPath, Key: key, Reason: reason, Unknown: unknown}}
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return fail("agents.chatgpt", "expected a table", false)
	}
	var cfg ChatGPTConfig
	for _, key := range slices.Sorted(maps.Keys(values)) {
		switch key {
		case "include_regular":
			include, ok := values[key].(bool)
			if !ok {
				return fail(key, "expected true or false", false)
			}
			cfg.SkipRegular = !include
		case "projects":
			projects, reason := parseChatGPTProjects(values[key])
			if reason != "" {
				return fail(key, reason, false)
			}
			cfg.Projects = projects
		default:
			return fail(key, "", true)
		}
	}
	return cfg
}

func chatGPTProjectRows(raw any) ([]map[string]any, string) {
	var entries []map[string]any
	switch typed := raw.(type) {
	case []map[string]any:
		entries = typed
	case []any:
		entries = make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			entry, ok := item.(map[string]any)
			if !ok {
				return nil, "expected [[agents.chatgpt.projects]] entries with an id"
			}
			entries = append(entries, entry)
		}
	default:
		return nil, "expected [[agents.chatgpt.projects]] entries with an id"
	}
	return entries, ""
}

func parseChatGPTProjects(raw any) ([]ChatGPTProject, string) {
	entries, reason := chatGPTProjectRows(raw)
	if len(entries) == 0 {
		return nil, reason
	}
	projects := make([]ChatGPTProject, 0, len(entries))
	for i, entry := range entries {
		at := fmt.Sprintf("entry %d", i+1)
		project := ChatGPTProject{Selected: true}
		for _, key := range slices.Sorted(maps.Keys(entry)) {
			switch key {
			case "id":
				id, _ := entry[key].(string)
				project.ID = strings.ToLower(strings.TrimSpace(id))
			case "name":
				name, ok := entry[key].(string)
				if !ok || !ValidChatGPTProjectName(strings.TrimSpace(name)) {
					return nil, at + ": expected a name of at most 80 characters"
				}
				project.Name = strings.TrimSpace(name)
			case "selected":
				selected, ok := entry[key].(bool)
				if !ok {
					return nil, at + ": expected selected = true or false"
				}
				project.Selected = selected
			default:
				return nil, fmt.Sprintf("%s: unknown setting %q", at, key)
			}
		}
		if !ValidChatGPTProjectID(project.ID) {
			return nil, at + ": expected an id such as g-p- followed by 32 hex digits"
		}
		if slices.ContainsFunc(projects, func(p ChatGPTProject) bool { return p.ID == project.ID }) {
			return nil, at + ": repeats Project " + project.ID
		}
		if project.Name == "" {
			project.Name = DefaultChatGPTProjectName(project.ID)
		}
		projects = append(projects, project)
	}
	return projects, ""
}

// UpdateChatGPT applies update to the [agents.chatgpt] table as the config
// file holds it now, writes the result, and stores it in c.ChatGPT. It
// refuses to edit a table with a problem, so a save never drops a hand edit.
func (c *Config) UpdateChatGPT(update func(*ChatGPTConfig) error) error {
	return c.withConfigLock(func() error {
		var current ChatGPTConfig
		if err := c.editConfig(func(existing map[string]any) error {
			agents, err := configTable(existing, "agents")
			if err != nil {
				return err
			}
			current = parseChatGPTTable(c.configPath(), agents)
			if current.Err != nil {
				c.ChatGPT = current
				return current.Err
			}
			before := slices.Clone(current.Projects)
			skipRegular := current.SkipRegular
			if err := update(&current); err != nil {
				return err
			}
			if len(current.Projects) == 0 {
				current.Projects = nil
			}
			table, err := configTable(agents, string(parser.AgentChatGPT))
			if err != nil {
				return err
			}
			if current.SkipRegular != skipRegular {
				table["include_regular"] = !current.SkipRegular
			}
			if slices.Equal(before, current.Projects) {
				return nil
			}
			// Keep the original ID for row matching, and leave implicit defaults
			// and hand-written whitespace alone unless the field changed.
			rows, _ := chatGPTProjectRows(table["projects"])
			projects := make([]map[string]any, len(current.Projects))
			for i, project := range current.Projects {
				index := slices.IndexFunc(before, func(p ChatGPTProject) bool { return p.ID == project.ID })
				if index < 0 {
					projects[i] = map[string]any{"id": project.ID, "name": project.Name, "selected": project.Selected}
					continue
				}
				row := rows[index]
				if project.Name != before[index].Name {
					row["name"] = project.Name
				}
				if project.Selected != before[index].Selected {
					row["selected"] = project.Selected
				}
				projects[i] = row
			}
			table["projects"] = projects
			return nil
		}); err != nil {
			return err
		}
		c.ChatGPT = current
		return nil
	})
}
