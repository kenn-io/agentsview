package server

import (
	"context"
	"errors"
	"log"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/recall/extract"
)

type recallKeySource string

const (
	recallKeyNone  recallKeySource = "none"
	recallKeySaved recallKeySource = "saved"
	recallKeyEnv   recallKeySource = "env"
)

// recallExtractResponse is Recall's saved model setup as Settings reads it.
// The key and the address's path and credentials never leave the server.
type recallExtractResponse struct {
	Enabled      bool            `json:"enabled"`
	Endpoint     string          `json:"endpoint" doc:"Saved model server as its scheme and host, with any path, query, or fragment shown as /…, for display only"`
	Model        string          `json:"model"`
	APIKeySource recallKeySource `json:"api_key_source" enum:"none,saved,env"`
	Available    bool            `json:"available" doc:"False when this server cannot change Recall settings"`
}

// recallExtractUpdate is a Recall change from Settings.
type recallExtractUpdate struct {
	Enabled  bool    `json:"enabled"`
	Endpoint string  `json:"endpoint,omitempty" doc:"Model server base URL; omit to keep the saved one"`
	Model    string  `json:"model,omitempty"`
	APIKey   *string `json:"api_key,omitempty" doc:"New API key, or empty to remove it; omit to keep it while the address is unchanged"`
}

type recallTestInput struct {
	Body struct {
		Endpoint string  `json:"endpoint,omitempty" doc:"Model server base URL; omit to use the saved one"`
		APIKey   *string `json:"api_key,omitempty" doc:"API key; omit to use the saved key with the saved address"`
		Model    string  `json:"model,omitempty" doc:"Model to check; omit to list the server's models"`
	}
}

type recallTestResponse struct {
	Models []string `json:"models,omitempty" doc:"The server's models, when no model was given"`
}

// cloneRecallExtract copies c so a later save cannot change the copy.
func cloneRecallExtract(c config.RecallExtractConfig) config.RecallExtractConfig {
	c.Servers = maps.Clone(c.Servers)
	return c
}

func (s *Server) recallWritable() bool {
	return !s.db.ReadOnly() && !s.cfg.HostedRawMode() && !s.cfg.ArchiveContent.UsageOnly()
}

// recallExtractSettings reads the saved setup. Callers hold s.mu.
func (s *Server) recallExtractSettings() recallExtractResponse {
	c := s.cfg.Recall.Extract
	resp := recallExtractResponse{
		Enabled:      c.Enabled,
		Model:        c.Model,
		APIKeySource: recallKeyNone,
		Available:    s.recallWritable(),
	}
	if _, server, err := c.ResolvedServer(); err == nil {
		if server.Endpoint != "" {
			resp.Endpoint = config.DisplayEndpoint(server.Endpoint)
		}
		switch {
		case server.APIKeyFile != "":
			resp.APIKeySource = recallKeySaved
		case server.APIKeyEnv != "":
			resp.APIKeySource = recallKeyEnv
		}
	}
	return resp
}

// recallRestartRequired reports whether the saved Recall setup differs from
// the one the daemon started with. Callers hold s.mu.
func (s *Server) recallRestartRequired() bool {
	return !reflect.DeepEqual(s.cfg.Recall.Extract, s.activeRecallExtract)
}

// saveRecallExtract applies a Recall change from Settings. Callers hold
// s.settingsApplyMu.
func (s *Server) saveRecallExtract(in recallExtractUpdate) error {
	if !s.recallWritable() {
		return apiError(http.StatusNotImplemented, "Recall can't be changed on this server.")
	}
	if in.Enabled {
		if _, _, err := s.recallEndpoint(in.Endpoint); err != nil {
			return err
		}
	}
	s.mu.Lock()
	err := s.cfg.SaveRecallExtract(config.RecallExtractSetup{
		Enabled:  in.Enabled,
		Endpoint: in.Endpoint,
		Model:    in.Model,
		APIKey:   in.APIKey,
		Check: func(c config.RecallExtractConfig) error {
			_, err := extract.ResolveRecipe(c)
			return err
		},
	})
	s.mu.Unlock()
	switch {
	case errors.Is(err, config.ErrInvalidRecallSetup):
		return apiError(http.StatusBadRequest, err.Error())
	case err != nil:
		return configSaveError("save recall settings", err)
	}
	return nil
}

func (s *Server) humaTestRecall(
	ctx context.Context,
	in *recallTestInput,
) (*jsonOutput[recallTestResponse], error) {
	if !s.recallWritable() {
		return nil, apiError(http.StatusNotImplemented, "Recall can't be changed on this server.")
	}
	endpoint, key, err := s.recallTarget(in.Body.Endpoint, in.Body.APIKey)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	_, saved, _ := s.cfg.Recall.Extract.ResolvedServer()
	s.mu.RUnlock()
	timeout, err := time.ParseDuration(saved.Timeout)
	if err != nil || timeout <= 0 {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	model := strings.TrimSpace(in.Body.Model)
	if model == "" {
		client := &extract.Client{BaseURL: endpoint, APIKey: key}
		models, err := client.ListModels(ctx)
		if err != nil {
			return nil, recallCallError(err, key,
				"This address doesn't list models. Check it; most end in /v1.")
		}
		return &jsonOutput[recallTestResponse]{Body: recallTestResponse{Models: models}}, nil
	}
	if err := s.probeRecallModel(ctx, endpoint, key, model); err != nil {
		return nil, err
	}
	return &jsonOutput[recallTestResponse]{}, nil
}

// recallEndpoint returns the typed address, else the saved one, and the
// saved server, once the address passes the check loading the config runs.
// Plain http to another computer passes only while the address is the saved
// one and that server sets allow_http.
func (s *Server) recallEndpoint(typed string) (string, config.RecallExtractServerConfig, error) {
	s.mu.RLock()
	// No saved server leaves saved empty.
	_, saved, _ := s.cfg.Recall.Extract.ResolvedServer()
	s.mu.RUnlock()
	endpoint := strings.TrimSpace(typed)
	if endpoint == "" {
		endpoint = saved.Endpoint
	}
	if err := config.ValidateExtractEndpoint(endpoint, endpoint == saved.Endpoint && saved.AllowHTTP); err != nil {
		return "", saved, apiError(http.StatusBadRequest,
			"Enter an https:// address, or an http:// address on this computer.")
	}
	return endpoint, saved, nil
}

// recallTarget returns the address and key a Test would use: the typed
// address, else the saved one, and the typed key, else the saved key only
// while the address is unchanged.
func (s *Server) recallTarget(endpoint string, apiKey *string) (string, string, error) {
	endpoint, saved, err := s.recallEndpoint(endpoint)
	if err != nil {
		return "", "", err
	}
	var key string
	switch {
	case apiKey != nil:
		key = *apiKey
	case endpoint == saved.Endpoint:
		if key, err = saved.APIKey(); err != nil {
			return "", "", apiError(http.StatusBadRequest, err.Error())
		}
	}
	return endpoint, key, nil
}

// probeRecallModel sends model one extraction request, in the saved prompt
// and request settings: a server can list a model that cannot extract, such
// as an embedding model.
func (s *Server) probeRecallModel(ctx context.Context, endpoint, key, model string) error {
	s.mu.RLock()
	cfg := cloneRecallExtract(s.cfg.Recall.Extract)
	s.mu.RUnlock()
	cfg.Model = model
	recipe, err := extract.ResolveRecipe(cfg)
	if err != nil {
		return apiError(http.StatusBadRequest, err.Error())
	}
	client := &extract.Client{
		BaseURL: endpoint, APIKey: key, Model: model, Request: recipe.Request,
	}
	_, _, err = client.DistillWithRecovery(ctx,
		recipe.Prompts[extract.RoleGeneric], "This is a connection check.", 1)
	switch {
	case errors.Is(err, extract.ErrPersistentTruncation):
		return apiError(http.StatusBadGateway, "The answer exceeded the output budget. Increase [recall.extract].max_tokens or choose another model.")
	case err != nil:
		return recallCallError(err, key,
			model+" can't write Recall entries. Pick another model.")
	}
	return nil
}

// recallCallError turns a failed model server call into one plain sentence;
// rejected is the sentence for a server that answered but can't do the job.
// The server's own reply stays in the log.
func recallCallError(err error, key, rejected string) error {
	log.Printf("recall test: %v", err)
	var message string
	switch extract.ClassifyCallFailure(err) {
	case extract.CallRejected:
		message = rejected
	case extract.CallUnreachable:
		message = "Can't reach the model server. Check the address and that the server is running."
	case extract.CallRefusedKey:
		message = recallRefusedKeyMessage(key)
	case extract.CallBusy:
		message = "The model server is busy or slow. Try Test again."
	case extract.CallRedirect:
		message = "The model server redirected the request. Enter its final base address."
	}
	return apiError(http.StatusBadGateway, message)
}

func recallRefusedKeyMessage(key string) string {
	if key == "" {
		return "The model server needs an API key. Enter it in the API key field."
	}
	return "The model server refused the API key. Check the API key field."
}
