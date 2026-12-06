package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/kit/atomicfile"
)

type chatGPTProjectConfig struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name"`
}

type chatGPTProjectList struct {
	Body chatGPTProjectState
}

type chatGPTProjectSaveInput struct {
	Body struct {
		URL  string `json:"url" maxLength:"2048"`
		Name string `json:"name,omitempty" maxLength:"80"`
	}
}

type chatGPTProjectSaveOutput struct {
	Body chatGPTProjectConfig
}

type chatGPTProjectSelectionInput struct {
	Body struct {
		ProjectIDs     []string `json:"project_ids"`
		IncludeRegular bool     `json:"include_regular"`
	}
}

type chatGPTProjectState struct {
	Projects           []chatGPTProjectConfig `json:"projects"`
	SelectedProjectIDs []string               `json:"selected_project_ids"`
	IncludeRegular     bool                   `json:"include_regular"`
}

var errUnknownChatGPTProject = errors.New("select IDs from the saved ChatGPT Projects")

// Only writes need serialization; each atomic write publishes a complete file.
var chatGPTProjectsWriteMu sync.Mutex

func parseChatGPTProjectLink(link, name string) (chatGPTProjectConfig, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "chatgpt.com") || u.User != nil {
		return chatGPTProjectConfig{}, errors.New("use an HTTPS ChatGPT Project page link")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "g" || parts[2] != "project" {
		return chatGPTProjectConfig{}, errors.New("use the Project page link, ending in /project")
	}
	const idLength = len("g-p-") + 32
	if len(parts[1]) < idLength || (len(parts[1]) > idLength && parts[1][idLength] != '-') {
		return chatGPTProjectConfig{}, errors.New("invalid ChatGPT Project URL")
	}
	id := strings.ToLower(parts[1][:idLength])
	if !importer.ValidChatGPTProjectID(id) {
		return chatGPTProjectConfig{}, errors.New("invalid ChatGPT Project ID")
	}
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return chatGPTProjectConfig{}, errors.New("invalid project name")
	}
	if utf8.RuneCountInString(name) > 80 {
		return chatGPTProjectConfig{}, errors.New("project name is too long")
	}
	slug := strings.TrimPrefix(parts[1][idLength:], "-")
	if name == "" && slug != "" && utf8.ValidString(slug) && !strings.ContainsFunc(slug, unicode.IsControl) && utf8.RuneCountInString(slug) <= 80 {
		name = strings.TrimSpace(strings.ReplaceAll(slug, "-", " "))
	}
	if name == "" {
		name = "Project " + id[len(id)-8:]
	}
	return chatGPTProjectConfig{ID: id, Name: name, URL: "https://chatgpt.com/g/" + id + "/project"}, nil
}

func readChatGPTProjects(path string) (chatGPTProjectState, error) {
	state := chatGPTProjectState{
		Projects:           []chatGPTProjectConfig{},
		SelectedProjectIDs: []string{},
		IncludeRegular:     true,
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(data, &state)
	if state.Projects == nil {
		state.Projects = []chatGPTProjectConfig{}
	}
	if state.SelectedProjectIDs == nil {
		state.SelectedProjectIDs = []string{}
	}
	return state, err
}

func updateChatGPTProjects(path string, update func(*chatGPTProjectState) error) error {
	chatGPTProjectsWriteMu.Lock()
	defer chatGPTProjectsWriteMu.Unlock()
	state, err := readChatGPTProjects(path)
	if err != nil {
		return err
	}
	if err := update(&state); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, atomicfile.WithPrivate())
}

func saveChatGPTProject(path string, project chatGPTProjectConfig) error {
	return updateChatGPTProjects(path, func(state *chatGPTProjectState) error {
		index := slices.IndexFunc(state.Projects, func(p chatGPTProjectConfig) bool { return p.ID == project.ID })
		if index >= 0 {
			state.Projects[index] = project
		} else {
			state.Projects = append(state.Projects, project)
		}
		return nil
	})
}

func saveChatGPTProjectSelection(path string, ids []string, includeRegular bool) error {
	return updateChatGPTProjects(path, func(state *chatGPTProjectState) error {
		known := make(map[string]bool, len(state.Projects))
		for _, project := range state.Projects {
			known[project.ID] = true
		}
		selection := make([]string, 0, len(ids))
		for _, id := range ids {
			if !known[id] {
				return errUnknownChatGPTProject
			}
			if !slices.Contains(selection, id) {
				selection = append(selection, id)
			}
		}
		state.SelectedProjectIDs = selection
		state.IncludeRegular = includeRegular
		return nil
	})
}

func (s *Server) chatGPTProjectsFile() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return filepath.Join(s.cfg.DataDir, "chatgpt-browser-sync.json")
}

func (s *Server) requireLocalWritableImport() error {
	if s.db.ReadOnly() {
		return apiError(http.StatusNotImplemented, "import not available in read-only mode")
	}
	if _, ok := s.db.(*db.DB); !ok {
		return apiError(http.StatusNotImplemented, "sync requires a local archive")
	}
	return nil
}

func (s *Server) humaListChatGPTProjects(_ context.Context, _ *struct{}) (*chatGPTProjectList, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	state, err := readChatGPTProjects(s.chatGPTProjectsFile())
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "Could not read saved ChatGPT Projects")
	}
	return &chatGPTProjectList{Body: state}, nil
}

func (s *Server) humaSaveChatGPTProject(_ context.Context, in *chatGPTProjectSaveInput) (*chatGPTProjectSaveOutput, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	project, err := parseChatGPTProjectLink(in.Body.URL, in.Body.Name)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	if err := saveChatGPTProject(s.chatGPTProjectsFile(), project); err != nil {
		return nil, apiError(http.StatusInternalServerError, "Could not save ChatGPT Project")
	}
	return &chatGPTProjectSaveOutput{Body: project}, nil
}

func (s *Server) humaSaveChatGPTProjectSelection(_ context.Context, in *chatGPTProjectSelectionInput) (*struct{}, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	err := saveChatGPTProjectSelection(s.chatGPTProjectsFile(), in.Body.ProjectIDs, in.Body.IncludeRegular)
	if errors.Is(err, errUnknownChatGPTProject) {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "Could not save the ChatGPT Project selection")
	}
	return nil, nil
}
