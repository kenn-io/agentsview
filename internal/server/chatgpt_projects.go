package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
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

type chatGPTProjectDeleteInput struct {
	ID string `path:"id" doc:"Saved ChatGPT Project ID"`
}

type chatGPTProjectState struct {
	Projects           []chatGPTProjectConfig `json:"projects"`
	SelectedProjectIDs []string               `json:"selected_project_ids"`
	IncludeRegular     bool                   `json:"include_regular"`
}

var (
	errUnknownChatGPTProject = errors.New("select IDs from the saved ChatGPT Projects")
	errMissingChatGPTProject = errors.New("ChatGPT Project is not saved")
)

func chatGPTProjectURL(id string) string {
	return "https://chatgpt.com/g/" + id + "/project"
}

func parseChatGPTProjectLink(link, name string) (config.ChatGPTProject, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "chatgpt.com") || u.User != nil {
		return config.ChatGPTProject{}, errors.New("use an HTTPS ChatGPT Project page link")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "g" || parts[2] != "project" {
		return config.ChatGPTProject{}, errors.New("use the Project page link, ending in /project")
	}
	const idLength = len("g-p-") + 32
	if len(parts[1]) < idLength || (len(parts[1]) > idLength && parts[1][idLength] != '-') {
		return config.ChatGPTProject{}, errors.New("invalid ChatGPT Project URL")
	}
	id := strings.ToLower(parts[1][:idLength])
	if !config.ValidChatGPTProjectID(id) {
		return config.ChatGPTProject{}, errors.New("invalid ChatGPT Project ID")
	}
	name = strings.TrimSpace(name)
	if !config.ValidChatGPTProjectName(name) {
		return config.ChatGPTProject{}, errors.New("use a project name of at most 80 characters without control characters")
	}
	slug := strings.TrimPrefix(parts[1][idLength:], "-")
	if name == "" && config.ValidChatGPTProjectName(slug) {
		name = strings.TrimSpace(strings.ReplaceAll(slug, "-", " "))
	}
	if name == "" {
		name = config.DefaultChatGPTProjectName(id)
	}
	return config.ChatGPTProject{ID: id, Name: name, Selected: true}, nil
}

func chatGPTProjectStateFrom(cfg config.ChatGPTConfig) chatGPTProjectState {
	state := chatGPTProjectState{
		Projects:           make([]chatGPTProjectConfig, 0, len(cfg.Projects)),
		SelectedProjectIDs: []string{},
		IncludeRegular:     !cfg.SkipRegular,
	}
	for _, project := range cfg.Projects {
		state.Projects = append(state.Projects, chatGPTProjectConfig{ID: project.ID, URL: chatGPTProjectURL(project.ID), Name: project.Name})
		if project.Selected {
			state.SelectedProjectIDs = append(state.SelectedProjectIDs, project.ID)
		}
	}
	return state
}

// updateChatGPTProjects edits the [agents.chatgpt] table and maps its
// errors to API responses.
func (s *Server) updateChatGPTProjects(update func(*config.ChatGPTConfig) error) error {
	s.mu.Lock()
	err := s.cfg.UpdateChatGPT(update)
	s.mu.Unlock()
	if configErr, ok := errors.AsType[*config.ChatGPTConfigError](err); ok {
		return apiErrorWithCode(http.StatusConflict, "chatgpt_config_invalid", configErr.Error())
	}
	if errors.Is(err, errUnknownChatGPTProject) {
		return apiError(http.StatusBadRequest, err.Error())
	}
	if errors.Is(err, errMissingChatGPTProject) {
		return apiError(http.StatusNotFound, err.Error())
	}
	if err != nil {
		return configSaveError("save ChatGPT Projects", err)
	}
	return nil
}

func (s *Server) requireLocalWritableImport() error {
	if s.db.ReadOnly() {
		return apiError(http.StatusNotImplemented, "import not available in read-only mode")
	}
	if _, ok := s.db.(*archivedb.DB); !ok {
		return apiError(http.StatusNotImplemented, "sync requires a local archive")
	}
	return nil
}

func (s *Server) humaListChatGPTProjects(_ context.Context, _ *struct{}) (*chatGPTProjectList, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	cfg := s.cfg.ChatGPT
	s.mu.RUnlock()
	if cfg.Err != nil {
		return nil, apiErrorWithCode(http.StatusConflict, "chatgpt_config_invalid", cfg.Err.Error())
	}
	return &chatGPTProjectList{Body: chatGPTProjectStateFrom(cfg)}, nil
}

// humaSaveChatGPTProject adds a Project, selected, or renames a saved one.
func (s *Server) humaSaveChatGPTProject(_ context.Context, in *chatGPTProjectSaveInput) (*chatGPTProjectSaveOutput, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	project, err := parseChatGPTProjectLink(in.Body.URL, in.Body.Name)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	err = s.updateChatGPTProjects(func(cfg *config.ChatGPTConfig) error {
		index := slices.IndexFunc(cfg.Projects, func(p config.ChatGPTProject) bool { return p.ID == project.ID })
		if index >= 0 {
			cfg.Projects[index].Name = project.Name
		} else {
			cfg.Projects = append(cfg.Projects, project)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &chatGPTProjectSaveOutput{Body: chatGPTProjectConfig{ID: project.ID, URL: chatGPTProjectURL(project.ID), Name: project.Name}}, nil
}

func (s *Server) humaSaveChatGPTProjectSelection(_ context.Context, in *chatGPTProjectSelectionInput) (*struct{}, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	return nil, s.updateChatGPTProjects(func(cfg *config.ChatGPTConfig) error {
		for _, id := range in.Body.ProjectIDs {
			if !slices.ContainsFunc(cfg.Projects, func(p config.ChatGPTProject) bool { return p.ID == id }) {
				return errUnknownChatGPTProject
			}
		}
		for i := range cfg.Projects {
			cfg.Projects[i].Selected = slices.Contains(in.Body.ProjectIDs, cfg.Projects[i].ID)
		}
		cfg.SkipRegular = !in.Body.IncludeRegular
		return nil
	})
}

func (s *Server) humaDeleteChatGPTProject(_ context.Context, in *chatGPTProjectDeleteInput) (*struct{}, error) {
	if err := s.requireLocalWritableImport(); err != nil {
		return nil, err
	}
	return nil, s.updateChatGPTProjects(func(cfg *config.ChatGPTConfig) error {
		index := slices.IndexFunc(cfg.Projects, func(p config.ChatGPTProject) bool { return p.ID == in.ID })
		if index < 0 {
			return errMissingChatGPTProject
		}
		cfg.Projects = slices.Delete(cfg.Projects, index, index+1)
		return nil
	})
}
