package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/pathutil"
)

// Container deployment modes selected by AGENTSVIEW_MODE.
const (
	DeploymentModeServe   = "serve"
	DeploymentModePGServe = "pg-serve"
)

// deploymentEmbeddingsServer names the embeddings server built from
// AGENTSVIEW_EMBEDDINGS_ENDPOINT.
const deploymentEmbeddingsServer = "deployment"

// DeploymentMode reports the container deployment mode. set is false when
// AGENTSVIEW_MODE is unset or blank; then no deployment variable applies.
// PG_SERVE (1/true/yes/on, any case) selects pg-serve only when set is true.
func (l Loader) DeploymentMode() (mode string, set bool, err error) {
	raw := strings.TrimSpace(l.env.Get("AGENTSVIEW_MODE"))
	if raw == "" {
		return "", false, nil
	}
	switch mode := strings.ToLower(raw); mode {
	case DeploymentModeServe:
		if pgServeSelected(l.env) {
			return DeploymentModePGServe, true, nil
		}
		return mode, true, nil
	case DeploymentModePGServe:
		return mode, true, nil
	default:
		return "", true, fmt.Errorf(
			"AGENTSVIEW_MODE must be %q or %q, got %q",
			DeploymentModeServe, DeploymentModePGServe, raw)
	}
}

// deploymentVarsActive reports whether the named deployment variables apply.
// Serving rejects an invalid AGENTSVIEW_MODE outright. Other commands report it
// only when they would read one of names, so a client that needs none of them
// keeps working, and none applies a deployment value under a mistyped mode.
func deploymentVarsActive(env environ.Env, names ...string) (bool, error) {
	_, set, err := From(env).DeploymentMode()
	if err == nil || !set {
		return set, nil
	}
	for _, name := range names {
		if _, ok := env.Lookup(name); ok {
			return false, err
		}
	}
	return false, nil
}

// pgServeSelected keeps the image's legacy PG_SERVE selector.
func pgServeSelected(env environ.Env) bool {
	switch strings.ToLower(strings.TrimSpace(env.Get("PG_SERVE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// applyDeploymentEnv runs after the file layer and before explicit flags.
// It applies nothing unless AGENTSVIEW_MODE is set. It never sets HostExplicit, so a
// persistent non-loopback host from the environment still needs auth.
func (c *Config) applyDeploymentEnv() error {
	if _, set, err := From(c.env).DeploymentMode(); err != nil || !set {
		return err
	}
	if v, ok := c.env.Lookup("AGENTSVIEW_HOST"); ok {
		host := strings.TrimSpace(v)
		if host == "" {
			return errors.New("AGENTSVIEW_HOST must not be blank")
		}
		c.Host = host
	}
	if err := c.ApplyDeploymentAuth(); err != nil {
		return err
	}
	if v, set, err := lookupEnvBool(c.env, "AGENTSVIEW_ACCEPT_SESSION_PUSH"); err != nil {
		return err
	} else if set {
		c.AcceptSessionPush = v
	}
	if v, set, err := lookupEnvBool(c.env, "AGENTSVIEW_NO_BROWSER"); err != nil {
		return err
	} else if set {
		c.NoBrowser = v
	}
	// PG target resolution applies this; serving rejects a bad value at startup.
	if _, _, err := lookupEnvBool(c.env, "AGENTSVIEW_PG_ALLOW_INSECURE"); err != nil {
		return err
	}
	return c.ApplyDeploymentEmbeddings()
}

// ApplyDeploymentAuth loads the deployment authentication used by listeners
// and daemon clients. It applies nothing unless AGENTSVIEW_MODE is valid.
func (c *Config) ApplyDeploymentAuth() error {
	if active, err := deploymentVarsActive(c.env,
		"AGENTSVIEW_REQUIRE_AUTH", "AGENTSVIEW_AUTH_TOKEN_FILE",
	); err != nil || !active {
		return err
	}
	if v, set, err := lookupEnvBool(c.env, "AGENTSVIEW_REQUIRE_AUTH"); err != nil {
		return err
	} else if set {
		c.RequireAuth = v
	}
	if path, set := c.env.Lookup("AGENTSVIEW_AUTH_TOKEN_FILE"); set {
		if c.env.Get("AGENTSVIEW_AUTH_TOKEN") != "" {
			return errors.New(
				"set only one of AGENTSVIEW_AUTH_TOKEN and AGENTSVIEW_AUTH_TOKEN_FILE")
		}
		token, err := readSecretFile(c.env, "AGENTSVIEW_AUTH_TOKEN_FILE", path)
		if err != nil {
			return err
		}
		c.AuthToken = token
	}
	return nil
}

// ApplyDeploymentEmbeddings loads only the transport needed by PostgreSQL
// recipe adoption, without loading listener authentication or network settings.
// It applies nothing unless AGENTSVIEW_MODE is valid.
// A [vector] section owns its recipe and servers, so the two never combine.
func (c *Config) ApplyDeploymentEmbeddings() error {
	if active, err := deploymentVarsActive(c.env,
		"AGENTSVIEW_EMBEDDINGS_ENDPOINT", "AGENTSVIEW_EMBEDDINGS_API_KEY",
		"AGENTSVIEW_EMBEDDINGS_API_KEY_FILE",
		"AGENTSVIEW_EMBEDDINGS_BATCH_SIZE",
	); err != nil || !active {
		return err
	}
	endpoint, endpointSet := c.env.Lookup("AGENTSVIEW_EMBEDDINGS_ENDPOINT")
	key, keySet := c.env.Lookup("AGENTSVIEW_EMBEDDINGS_API_KEY")
	keyPath, keyPathSet := c.env.Lookup("AGENTSVIEW_EMBEDDINGS_API_KEY_FILE")
	batchSize, batchSet := c.env.Lookup("AGENTSVIEW_EMBEDDINGS_BATCH_SIZE")
	if !endpointSet && !keySet && !keyPathSet && !batchSet {
		return nil
	}
	if keySet && keyPathSet {
		return errors.New(
			"set only one of AGENTSVIEW_EMBEDDINGS_API_KEY and " +
				"AGENTSVIEW_EMBEDDINGS_API_KEY_FILE")
	}
	if c.vectorSectionDefined {
		return errors.New(
			"AGENTSVIEW_EMBEDDINGS_* cannot be combined with a [vector] section " +
				"in config.toml; configure the embeddings server in one place")
	}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return errors.New("AGENTSVIEW_EMBEDDINGS_ENDPOINT is required " +
			"when an AGENTSVIEW_EMBEDDINGS_* variable is set")
	}
	servers := normalizedEmbeddingsServers(map[string]VectorEmbeddingsServerConfig{
		deploymentEmbeddingsServer: {Endpoint: endpoint},
	}, toml.MetaData{})
	server := servers[deploymentEmbeddingsServer]
	if batchSet {
		var err error
		server.BatchSize, err = strconv.Atoi(strings.TrimSpace(batchSize))
		if err != nil {
			return errors.New("AGENTSVIEW_EMBEDDINGS_BATCH_SIZE must be a positive integer")
		}
	}
	if keySet {
		key = strings.TrimSpace(key)
		if key == "" {
			return errors.New("AGENTSVIEW_EMBEDDINGS_API_KEY must not be blank")
		}
		server.apiKey = key
	}
	if keyPathSet {
		fileKey, err := readSecretFile(c.env, "AGENTSVIEW_EMBEDDINGS_API_KEY_FILE", keyPath)
		if err != nil {
			return err
		}
		server.apiKey = fileKey
	}
	if err := server.validate(deploymentEmbeddingsServer, 0); err != nil {
		if batchSet {
			return fmt.Errorf("AGENTSVIEW_EMBEDDINGS_BATCH_SIZE: %w", err)
		}
		return err
	}
	c.DeploymentEmbeddings = &server
	return nil
}

// readSecretFile reads a secret selected by variable. A missing,
// unreadable or blank file is an error; errors name the variable and path,
// never the value.
func readSecretFile(env environ.Env, variable, path string) (string, error) {
	expanded, err := pathutil.ExpandHomeIn(env, strings.TrimSpace(path))
	if err != nil {
		return "", fmt.Errorf("%s: expanding path: %w", variable, err)
	}
	if expanded == "" {
		return "", fmt.Errorf("%s must name a file", variable)
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return "", fmt.Errorf("%s: reading secret file: %w", variable, err)
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("%s: secret file %s is empty", variable, expanded)
	}
	return secret, nil
}

// lookupEnvBool parses a boolean deployment variable; unset leaves the
// lower layer in place.
func lookupEnvBool(env environ.Env, name string) (value, set bool, err error) {
	raw, ok := env.Lookup(name)
	if !ok {
		return false, false, nil
	}
	value, err = strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, true, fmt.Errorf("%s must be a boolean, got %q", name, raw)
	}
	return value, true, nil
}
