package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"go.kenn.io/agentsview/internal/environ"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/kit/atomicfile"
)

// RecallConfig holds recall subsystem settings.
type RecallConfig struct {
	Extract RecallExtractConfig `toml:"extract" json:"extract"`
}

// RecallExtractConfig configures model-backed recall extraction: which
// model distills session transcripts into recall entries, where it is
// served, and how the daemon schedules extraction passes.
//
// Model and Deployment are identity: together with the segmenter, prompts,
// and request shape they fingerprint an extraction generation, so changing
// them builds a new corpus instead of mixing outputs. Servers are
// transport only and deliberately outside that identity — moving the same
// deployment to a new address must not orphan the corpus.
type RecallExtractConfig struct {
	env environ.Env // set by Config.shareEnv

	Enabled bool   `toml:"enabled" json:"enabled"`
	Model   string `toml:"model" json:"model"`
	// Deployment labels which serving instance of Model produced the
	// corpus, for setups where two deployments serve different weights
	// under one model name. Optional.
	Deployment string `toml:"deployment" json:"deployment,omitempty"`
	// Server names the entry in Servers used for extraction. Optional
	// when exactly one server is defined.
	Server  string                               `toml:"server" json:"server,omitempty"`
	Servers map[string]RecallExtractServerConfig `toml:"servers" json:"servers"`
	// MaxWindowChars caps each extraction unit's rune length. Part of the
	// generation fingerprint. Default 50000.
	MaxWindowChars int `toml:"max_window_chars" json:"max_window_chars"`
	// MaxTokens caps the model's response length per call. Part of the
	// generation fingerprint; 0 defers to the prompt profile's default.
	MaxTokens int `toml:"max_tokens" json:"max_tokens,omitempty"`
	// QuietPeriod is how long a session must have been ended before it is
	// extracted, so sessions that resume shortly after ending settle
	// first. Default "30m".
	QuietPeriod string `toml:"quiet_period" json:"quiet_period"`
	// BackstopInterval is how often the daemon's periodic full scan runs,
	// read via ParseBackstopInterval. Default "1h"; "off" disables it
	// (startup, sync-triggered, and periodic incremental passes still run).
	BackstopInterval string `toml:"backstop_interval" json:"backstop_interval"`
	// FailureBackoff is how long a failed session waits before being
	// retried. Default "1h".
	FailureBackoff string `toml:"failure_backoff" json:"failure_backoff"`
	// Projects and ExcludeProjects restrict extraction to or away from exact
	// project names. They are mutually exclusive and outside corpus identity.
	Projects        []string `toml:"projects" json:"projects,omitempty"`
	ExcludeProjects []string `toml:"exclude_projects" json:"exclude_projects,omitempty"`
	// CandidateFindings selects how candidate-confidence secret findings
	// (high-entropy assignments, JWT-shaped tokens, basic-auth URLs — the
	// heuristics `secrets list` hides by default) gate extraction: "block"
	// (default) excludes a session on any recorded finding; "allow" lets
	// definite findings alone decide, so candidate matches are recorded for
	// review without keeping the session out of the corpus.
	CandidateFindings string                     `toml:"candidate_findings" json:"candidate_findings,omitempty"`
	Prompts           RecallExtractPromptsConfig `toml:"prompts" json:"prompts"`
	Request           RecallExtractRequestConfig `toml:"request" json:"request"`
}

// RecallExtractServerConfig is one named extraction endpoint: transport
// settings only; model identity lives on RecallExtractConfig.
type RecallExtractServerConfig struct {
	env environ.Env // set by Config.shareEnv

	// Endpoint is the OpenAI-compatible base URL, e.g.
	// "http://127.0.0.1:30000/v1".
	Endpoint string `toml:"endpoint" json:"endpoint"`
	// APIKeyEnv names the environment variable holding the API key.
	// Empty means anonymous access.
	APIKeyEnv string `toml:"api_key_env" json:"api_key_env,omitempty"`
	// APIKeyFile names a private file holding the API key, read when the
	// [recall.extract] section loads. It is the alternative to APIKeyEnv.
	APIKeyFile string `toml:"api_key_file" json:"api_key_file,omitempty"`
	// Timeout is a parseable duration string applied to each model call.
	// Distillation calls on local models are slow; default "120s".
	Timeout string `toml:"timeout" json:"timeout"`
	// AllowHTTP opts into plaintext HTTP to a non-loopback host.
	// Extraction sends transcript content to the endpoint; without this
	// explicit opt-in, non-loopback endpoints must use HTTPS.
	AllowHTTP bool `toml:"allow_http" json:"allow_http,omitempty"`
	// Concurrency is the number of sessions an extraction pass distills in
	// parallel against this server. Units within one session stay
	// sequential. Default 1: a single local model divides the same compute
	// between parallel requests, while hosted endpoints and servers that
	// batch concurrent requests finish a backlog faster with more.
	Concurrency int `toml:"concurrency" json:"concurrency"`

	// apiKey holds the key read from APIKeyFile.
	apiKey string
}

// APIKey returns the key read when the config loaded. Otherwise it reads
// APIKeyFile, which a command that loaded the config without the
// [recall.extract] scope has not read yet, or the environment variable
// APIKeyEnv names. It returns "" when no key is set.
func (s RecallExtractServerConfig) APIKey() (string, error) {
	if s.apiKey != "" {
		return s.apiKey, nil
	}
	if strings.TrimSpace(s.APIKeyFile) != "" {
		return readSettingSecretFile(s.env, "api_key_file", s.APIKeyFile)
	}
	if s.APIKeyEnv == "" {
		return "", nil
	}
	return s.env.Get(s.APIKeyEnv), nil
}

// RecallExtractPromptsConfig selects the prompt profile and optional
// per-role override files.
type RecallExtractPromptsConfig struct {
	// Profile names a built-in prompt profile. Empty selects by model
	// name prefix, falling back to the base profile.
	Profile string `toml:"profile" json:"profile,omitempty"`
	// Dir holds optional per-role prompt override files (intent.txt,
	// action.txt, generic.txt). Overrides join the generation fingerprint.
	Dir string `toml:"dir" json:"dir,omitempty"`
}

// RecallExtractRequestConfig overrides request-shape fields the selected
// prompt profile would otherwise set. All fields join the generation
// fingerprint.
type RecallExtractRequestConfig struct {
	// Temperature, when set, overrides the profile's sampling temperature.
	Temperature *float64 `toml:"temperature" json:"temperature,omitempty"`
	// ExtraBody, when set, replaces the profile's extra request fields
	// (e.g. chat_template_kwargs).
	ExtraBody map[string]any `toml:"extra_body" json:"extra_body,omitempty"`
}

// ResolvedServer resolves the configured server selection: Server when
// set, otherwise the only defined server.
func (c RecallExtractConfig) ResolvedServer() (string, RecallExtractServerConfig, error) {
	name := c.Server
	if name == "" && len(c.Servers) == 1 {
		for only := range c.Servers {
			name = only
		}
	}
	s, ok := c.Servers[name]
	if !ok {
		return "", RecallExtractServerConfig{}, fmt.Errorf(
			"[recall.extract] server %q is not a defined server; define it "+
				"under [recall.extract.servers.%s] (have: %s)",
			name, name,
			strings.Join(sortedRecallServerNames(c.Servers), ", "))
	}
	return name, s, nil
}

// Values for RecallExtractConfig.CandidateFindings.
const (
	RecallCandidateFindingsBlock = "block"
	RecallCandidateFindingsAllow = "allow"
)

// AllowCandidateFindings reports whether candidate-confidence secret
// findings are excluded from the extraction gate (candidate_findings =
// "allow"). The default keeps every recorded finding blocking.
func (c RecallExtractConfig) AllowCandidateFindings() bool {
	return c.CandidateFindings == RecallCandidateFindingsAllow
}

// resolveRecallExtractSecrets validates the section and, when extraction is
// enabled, reads the selected server's api_key_file.
func resolveRecallExtractSecrets(c *RecallExtractConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if !c.Enabled {
		return nil
	}
	name, server, err := c.ResolvedServer()
	if err != nil {
		return err
	}
	if strings.TrimSpace(server.APIKeyFile) == "" {
		return nil
	}
	key, err := readSettingSecretFile(c.env,
		fmt.Sprintf("[recall.extract.servers.%s] api_key_file", name),
		server.APIKeyFile)
	if err != nil {
		return err
	}
	server.apiKey = key
	c.Servers[name] = server
	return nil
}

// Validate checks the extraction config for internal consistency. Even
// when disabled, the daemon applies the eligibility policy to its corpus.
func (c RecallExtractConfig) Validate() error {
	if err := ValidateProjectFilters(c.Projects, c.ExcludeProjects); err != nil {
		return fmt.Errorf("[recall.extract] %w", err)
	}
	switch c.CandidateFindings {
	case "", RecallCandidateFindingsBlock, RecallCandidateFindingsAllow:
	default:
		return fmt.Errorf(
			"[recall.extract] candidate_findings must be %q or %q, got %q",
			RecallCandidateFindingsBlock, RecallCandidateFindingsAllow,
			c.CandidateFindings)
	}
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(c.Model) == "" {
		return errors.New("[recall.extract] model is required when extraction is enabled")
	}
	if len(c.Servers) == 0 {
		return errors.New("[recall.extract] at least one server is required; define one " +
			"under [recall.extract.servers.<name>]")
	}
	if c.Server == "" && len(c.Servers) > 1 {
		return fmt.Errorf(
			"[recall.extract] server is required when multiple servers are "+
				"defined (have: %s)",
			strings.Join(sortedRecallServerNames(c.Servers), ", "))
	}
	if c.Server != "" {
		if _, ok := c.Servers[c.Server]; !ok {
			return fmt.Errorf(
				"[recall.extract] server %q is not a defined server (have: %s)",
				c.Server,
				strings.Join(sortedRecallServerNames(c.Servers), ", "))
		}
	}
	for _, name := range sortedRecallServerNames(c.Servers) {
		if err := c.Servers[name].validate(name); err != nil {
			return err
		}
	}
	if c.MaxWindowChars <= 0 {
		return fmt.Errorf(
			"[recall.extract] max_window_chars must be greater than 0, got %d",
			c.MaxWindowChars)
	}
	if c.MaxTokens < 0 {
		return fmt.Errorf(
			"[recall.extract] max_tokens must not be negative, got %d",
			c.MaxTokens)
	}
	quiet, err := time.ParseDuration(c.QuietPeriod)
	if err != nil {
		return fmt.Errorf(
			"[recall.extract] invalid quiet_period %q: %w", c.QuietPeriod, err)
	}
	if quiet < 0 {
		return fmt.Errorf(
			"[recall.extract] quiet_period must not be negative, got %q",
			c.QuietPeriod)
	}
	if _, err := ParseBackstopInterval(c.BackstopInterval); err != nil {
		return fmt.Errorf(
			"[recall.extract] invalid backstop_interval %q: %w",
			c.BackstopInterval, err)
	}
	backoff, err := time.ParseDuration(c.FailureBackoff)
	if err != nil {
		return fmt.Errorf(
			"[recall.extract] invalid failure_backoff %q: %w",
			c.FailureBackoff, err)
	}
	if backoff < 0 {
		return fmt.Errorf(
			"[recall.extract] failure_backoff must not be negative, got %q",
			c.FailureBackoff)
	}
	if backoff == 0 {
		return errors.New("[recall.extract] failure_backoff must not be zero; a failed " +
			"session would retry a model call on every pass — omit it " +
			"for the 1h default")
	}
	return nil
}

func (s RecallExtractServerConfig) validate(name string) error {
	if strings.TrimSpace(s.Endpoint) == "" {
		return fmt.Errorf(
			"[recall.extract.servers.%s] endpoint is required", name)
	}
	if err := ValidateExtractEndpoint(s.Endpoint, s.AllowHTTP); err != nil {
		return fmt.Errorf("[recall.extract.servers.%s] %w", name, err)
	}
	if err := oneSecretSource(fmt.Sprintf("[recall.extract.servers.%s]", name),
		"api_key_env", s.APIKeyEnv, "api_key_file", s.APIKeyFile); err != nil {
		return err
	}
	timeout, err := time.ParseDuration(s.Timeout)
	if err != nil {
		return fmt.Errorf(
			"[recall.extract.servers.%s] invalid timeout %q: %w",
			name, s.Timeout, err)
	}
	if timeout <= 0 {
		return fmt.Errorf(
			"[recall.extract.servers.%s] timeout must be positive, got %q: "+
				"without an HTTP deadline one hung request stalls "+
				"extraction indefinitely", name, s.Timeout)
	}
	if s.Concurrency <= 0 {
		return fmt.Errorf(
			"[recall.extract.servers.%s] concurrency must be greater than 0, "+
				"got %d", name, s.Concurrency)
	}
	return nil
}

// RedactedEndpoint returns an endpoint URL safe for errors, logs, and
// display: userinfo can carry Basic-auth credentials (the username alone
// can be an API key), query values and fragments can carry keys, and
// capability-style URLs carry bearer tokens in path segments — and these
// strings land on stderr, in CI logs, and in stored failure messages. The
// scheme, host, and allowlisted parameters stay visible: they identify
// which endpoint failed, which is the diagnostic value, while the path is
// masked whole. Anything that does not parse as an http(s) URL with a
// host fails closed to a constant: url.Parse accepts malformed absolute
// URLs as relative paths, which can carry the credentials in a component
// no field-level masking covers.
func RedactedEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<unparseable endpoint>"
	}
	return redactedEndpointURL(parsed)
}

func redactedEndpointURL(u *url.URL) string {
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "<invalid endpoint>"
	}
	redacted := *u
	redacted.User = nil
	if redacted.Path != "" && redacted.Path != "/" {
		redacted.Path = "/REDACTED"
		redacted.RawPath = ""
	}
	if redacted.RawQuery != "" {
		redacted.RawQuery = redactedEndpointQuery(redacted.RawQuery)
	}
	if redacted.Fragment != "" {
		redacted.Fragment = "REDACTED"
		redacted.RawFragment = ""
	}
	return redacted.String()
}

// DisplayEndpoint returns an endpoint for showing in Settings: its scheme
// and host, then "/…" when it has a path, query, or fragment, any of which
// can hold a credential. A saved http://127.0.0.1:11434/v1 shows as
// http://127.0.0.1:11434/…. Logs and errors use RedactedEndpoint instead.
func DisplayEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return RedactedEndpoint(raw)
	}
	shown := u.Scheme + "://" + u.Host
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" {
		shown += "/…"
	}
	return shown
}

// redactedEndpointQuery masks a raw query string, parsing it explicitly:
// URL.Query() drops the segments it cannot parse along with the error, so
// masking its output and keeping the original on "nothing masked" would
// pass a malformed query — credentials included — through verbatim. A query
// the parser cannot fully account for is masked whole, and a parsed one is
// always re-encoded so no raw byte survives untranslated.
func redactedEndpointQuery(rawQuery string) string {
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "REDACTED"
	}
	for key, values := range query {
		if safeEndpointParams[strings.ToLower(key)] {
			continue
		}
		// A bare token (?opaque-capability-token) parses as a key with an
		// empty value: the key itself is the credential, and masking
		// values cannot hide it. An explicit empty value (?api_key=) is
		// indistinguishable after parsing, so both mask the whole query.
		if slices.Contains(values, "") {
			return "REDACTED"
		}
		for i := range values {
			values[i] = "REDACTED"
		}
		query[key] = values
	}
	return query.Encode()
}

// safeEndpointParams are the only query parameters shown unredacted: values
// that select the API surface rather than authenticate the caller. Every
// other value is masked — credentials travel under too many vendor-specific
// names (api_key, sig, code, sas, ...) for a name pattern to stay ahead of,
// so the redactor fails closed.
var safeEndpointParams = map[string]bool{
	"api-version": true,
}

// ValidateExtractEndpoint requires an http(s) URL with a host that passes
// ValidateExtractTransport.
func ValidateExtractEndpoint(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("endpoint %q must be an http(s) URL", RedactedEndpoint(raw))
	}
	return ValidateExtractTransport(u, allowHTTP)
}

// ValidateExtractTransport enforces the extraction transport privacy rule
// shared by config validation and the model client's redirect policy:
// transcript content only travels in plaintext to loopback hosts, unless
// allow_http explicitly opts a server in. Applying the same rule to
// redirect targets means a compliant endpoint cannot be downgraded to a
// non-compliant one mid-request.
func ValidateExtractTransport(u *url.URL, allowHTTP bool) error {
	switch u.Scheme {
	case "https":
		return nil
	case "http":
	default:
		return fmt.Errorf(
			"endpoint %q must use http or https", redactedEndpointURL(u))
	}
	if allowHTTP {
		return nil
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf(
		"endpoint %q sends transcript content over plaintext http to a "+
			"non-loopback host; use https, or set allow_http = true to "+
			"accept that risk explicitly", redactedEndpointURL(u))
}

// normalizedRecallExtractServers fills each named server's unset transport
// fields with their defaults (timeout "120s", concurrency 1). meta.IsDefined
// distinguishes an unset concurrency from an explicit zero, which stays zero
// so validation rejects it instead of silently substituting the default.
func normalizedRecallExtractServers(
	servers map[string]RecallExtractServerConfig, meta toml.MetaData,
) map[string]RecallExtractServerConfig {
	out := make(map[string]RecallExtractServerConfig, len(servers))
	for name, s := range servers {
		if s.Timeout == "" {
			s.Timeout = "120s"
		}
		if !meta.IsDefined("recall", "extract", "servers", name, "concurrency") {
			s.Concurrency = 1
		}
		out[name] = s
	}
	return out
}

func sortedRecallServerNames(
	servers map[string]RecallExtractServerConfig,
) []string {
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ErrInvalidRecallSetup marks settings SaveRecallExtract rejects, as opposed
// to failures reading or writing files.
var ErrInvalidRecallSetup = errors.New("invalid recall setup")

type invalidRecallSetupError struct{ error }

func (e invalidRecallSetupError) Unwrap() error { return e.error }

func (invalidRecallSetupError) Is(target error) bool { return target == ErrInvalidRecallSetup }

// RecallExtractSetup is the part of [recall.extract] that Settings edits.
type RecallExtractSetup struct {
	Enabled bool
	// Endpoint is the model server's base URL. Empty keeps the saved one.
	Endpoint string
	Model    string
	// APIKey replaces the saved key; "" removes it. Nil keeps the saved key
	// unless the endpoint changes, so a key never follows to a new server.
	APIKey *string
	// Check runs the startup checks this package cannot, such as prompt
	// resolution, on the config a save would write. Optional.
	Check func(RecallExtractConfig) error
}

// recallSettingsServer names the server a save creates when none exists.
const recallSettingsServer = "settings"

// recallKeyFilePrefix starts the name of each API key file Settings writes
// in the data directory. Each save writes a new file, so a failed save never
// touches a key another server or the saved config still reads.
const recallKeyFilePrefix = "recall-api-key-"

// SaveRecallExtract validates and saves a Settings change to [recall.extract],
// leaving other servers and keys alone. It edits the selected server, else
// the only one, else one named "settings", and selects it. A new address
// drops that server's key sources and allow_http. A typed key goes to a new
// private file in the data directory that api_key_file names. Turning
// extraction off changes only enabled.
func (c *Config) SaveRecallExtract(in RecallExtractSetup) error {
	if err := c.migrateJSONToTOML(); err != nil {
		return err
	}
	return c.withConfigLock(func() error {
		existing, extract, servers, err := c.readRecallExtractTables(in.Enabled)
		if err != nil {
			return err
		}
		setConfigField(extract, "enabled", in.Enabled)
		var name, oldKeyFile string
		var server map[string]any
		if in.Enabled {
			setConfigField(extract, "model", strings.TrimSpace(in.Model))
			name, _ = configField(extract, "server").(string)
			if name == "" && len(servers) == 1 {
				for name = range servers {
				}
			}
			if name == "" {
				name = recallSettingsServer
			}
			setConfigField(extract, "server", name)
			server = childTable(servers, name)
			previous, _ := configField(server, "endpoint").(string)
			endpoint := strings.TrimSpace(in.Endpoint)
			if endpoint == "" {
				endpoint = previous
			}
			setConfigField(server, "endpoint", endpoint)
			moved := endpoint != previous
			if moved {
				setConfigField(server, "allow_http", nil)
			}
			if in.APIKey != nil || moved {
				oldKeyFile, _ = configField(server, "api_key_file").(string)
				setConfigField(server, "api_key_env", nil)
				setConfigField(server, "api_key_file", nil)
			}
		}
		candidate, err := c.recallExtractCandidate(existing)
		if err == nil && in.Enabled && in.Check != nil {
			err = in.Check(candidate)
		}
		if err != nil {
			return invalidRecallSetupError{err}
		}
		var keyFile string
		if in.Enabled && in.APIKey != nil && *in.APIKey != "" {
			keyFile = filepath.Join(c.DataDir, recallKeyFilePrefix+rand.Text())
			if err := atomicfile.WriteNew(keyFile, []byte(*in.APIKey), atomicfile.WithPrivate()); err != nil {
				return fmt.Errorf("writing recall API key: %w", err)
			}
			setConfigField(server, "api_key_file", keyFile)
			// Startup rejects a key file in an unsafe location, so read the
			// file back the way startup does before committing the config.
			if candidate, err = c.recallExtractCandidate(existing); err != nil {
				_ = os.Remove(keyFile)
				return invalidRecallSetupError{err}
			}
		}
		if err := c.writeConfigValue("recall", existing["recall"]); err != nil {
			if keyFile != "" {
				_ = os.Remove(keyFile)
			}
			return err
		}
		c.Recall.Extract = candidate
		if c.ownsRecallKeyFile(oldKeyFile) && !c.recallKeyFileInUse(existing, oldKeyFile) {
			// Best effort: a leftover file only holds a key no server reads.
			_ = os.Remove(oldKeyFile)
		}
		return nil
	})
}

// ownsRecallKeyFile reports whether path is a key file Settings wrote.
func (c *Config) ownsRecallKeyFile(path string) bool {
	return path != "" && filepath.Dir(path) == filepath.Clean(c.DataDir) &&
		strings.HasPrefix(filepath.Base(path), recallKeyFilePrefix)
}

// recallKeyFileInUse reports whether any setting still names path.
func (c *Config) recallKeyFileInUse(value any, path string) bool {
	switch v := value.(type) {
	case string:
		got, err := pathutil.ExpandHomeIn(c.env, strings.TrimSpace(v))
		if err != nil {
			return false
		}
		if !filepath.IsAbs(got) {
			got = filepath.Join(c.DataDir, got)
		}
		return got == path
	case map[string]any:
		for _, child := range v {
			if c.recallKeyFileInUse(child, path) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if c.recallKeyFileInUse(child, path) {
				return true
			}
		}
	}
	return false
}

// recallExtractCandidate decodes the [recall.extract] section that writing
// existing would produce and runs the checks loading it at startup runs.
func (c *Config) recallExtractCandidate(existing map[string]any) (RecallExtractConfig, error) {
	encoded, err := toml.Marshal(existing)
	if err != nil {
		return RecallExtractConfig{}, err
	}
	candidate, err := From(c.env).Default()
	if err != nil {
		return RecallExtractConfig{}, err
	}
	candidate.DataDir = c.DataDir
	if err := candidate.applyConfigTOML(string(encoded)); err != nil {
		return RecallExtractConfig{}, err
	}
	if err := expandLocalPaths(&candidate); err != nil {
		return RecallExtractConfig{}, err
	}
	candidate.shareEnv()
	extract := candidate.Recall.Extract
	return extract, resolveRecallExtractSecrets(&extract)
}

// readRecallExtractTables reads config.toml and returns the tables a Recall
// save edits, under the spelling the file already uses. The servers table is
// only looked up, and created when absent, if withServers is set.
func (c *Config) readRecallExtractTables(
	withServers bool,
) (existing, extract, servers map[string]any, err error) {
	if existing, err = c.readConfigMap(); err != nil {
		return nil, nil, nil, err
	}
	extract, err = configStructTable(childTable(existing, "recall"), "extract")
	if err == nil && withServers {
		servers, err = configStructTable(extract, "servers")
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrConfigEdit, err)
	}
	return existing, extract, servers, nil
}

// childTable returns the table at parent[key], creating it when absent.
func childTable(parent map[string]any, key string) map[string]any {
	table, ok := parent[key].(map[string]any)
	if !ok {
		table = make(map[string]any)
		parent[key] = table
	}
	return table
}

// mergeRecallExtractTOML layers the config file's [recall.extract] section
// over the defaults in c.
func (c *Config) mergeRecallExtractTOML(file RecallConfig, meta toml.MetaData) {
	extract := &c.Recall.Extract
	if file.Extract.Enabled {
		extract.Enabled = true
	}
	if file.Extract.Model != "" {
		extract.Model = file.Extract.Model
	}
	if file.Extract.Deployment != "" {
		extract.Deployment = file.Extract.Deployment
	}
	if file.Extract.Server != "" {
		extract.Server = file.Extract.Server
	}
	if len(file.Extract.Servers) > 0 {
		extract.Servers = normalizedRecallExtractServers(file.Extract.Servers, meta)
	}
	if meta.IsDefined("recall", "extract", "max_window_chars") {
		extract.MaxWindowChars = file.Extract.MaxWindowChars
	}
	if meta.IsDefined("recall", "extract", "max_tokens") {
		extract.MaxTokens = file.Extract.MaxTokens
	}
	if file.Extract.QuietPeriod != "" {
		extract.QuietPeriod = file.Extract.QuietPeriod
	}
	if file.Extract.BackstopInterval != "" {
		extract.BackstopInterval = file.Extract.BackstopInterval
	}
	if file.Extract.FailureBackoff != "" {
		extract.FailureBackoff = file.Extract.FailureBackoff
	}
	if file.Extract.Projects != nil {
		extract.Projects = file.Extract.Projects
	}
	if file.Extract.ExcludeProjects != nil {
		extract.ExcludeProjects = file.Extract.ExcludeProjects
	}
	if file.Extract.CandidateFindings != "" {
		extract.CandidateFindings = file.Extract.CandidateFindings
	}
	if file.Extract.Prompts.Profile != "" {
		extract.Prompts.Profile = file.Extract.Prompts.Profile
	}
	if file.Extract.Prompts.Dir != "" {
		extract.Prompts.Dir = file.Extract.Prompts.Dir
	}
	if file.Extract.Request.Temperature != nil {
		extract.Request.Temperature = file.Extract.Request.Temperature
	}
	if len(file.Extract.Request.ExtraBody) > 0 {
		extract.Request.ExtraBody = file.Extract.Request.ExtraBody
	}
}
