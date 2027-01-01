package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// ValidationScope selects the sections consumed by a command. Zero validates
// everything, including deployment environment, for server startup and reloads.
// Parsing and unknown-key handling are independent of this scope.
type ValidationScope uint16

const (
	ScopeLocal ValidationScope = 1 << iota
	ScopeServer
	ScopeVector
	ScopeRecall
	ScopeInsights
	ScopePG
	ScopeClickHouse
	ScopeDeployment
	ScopeDocbank
)

func (s ValidationScope) uses(section ValidationScope) bool {
	return s == 0 || s&section != 0
}

func (c *Config) validateSection(scope ValidationScope, section string, validate func() error) error {
	if err := validate(); err != nil {
		if c.validationScope.uses(scope) {
			return err
		}
		fmt.Fprintf(os.Stderr, "warning: invalid %s configuration: %v\n", section, err)
	}
	return nil
}

func (c *Config) validateSections() error {
	for _, section := range []struct {
		scope    ValidationScope
		name     string
		validate func() error
	}{
		{ScopeLocal, "cursor_max_transcript_mb", c.applyCursorMaxTranscriptMB},
		{ScopeLocal, "tool_payload_retention_days", func() error {
			if c.ToolPayloadRetentionDays < 0 || c.ToolPayloadRetentionDays > int((1<<63-1)/(24*time.Hour)) {
				return fmt.Errorf("invalid tool_payload_retention_days: %d", c.ToolPayloadRetentionDays)
			}
			return nil
		}},
		{ScopeLocal, "assets_max_mb", func() error {
			if c.AssetsMaxMB < 0 || int64(c.AssetsMaxMB) > (1<<63-1)/(1<<20) {
				return fmt.Errorf("invalid assets_max_mb: %d", c.AssetsMaxMB)
			}
			return nil
		}},
		{ScopeServer, "proxy", func() error { return normalizeProxyConfig(&c.Proxy) }},
		// The public URL joins the allowed origins, so one bad value is one warning.
		{ScopeServer, "public_url/public_origins", c.resolvePublicConfig},
		{ScopeServer, "daemon_idle_timeout", c.validateDaemonIdleTimeout},
		{ScopeServer, "sync_idle_after", c.validateSyncIdleAfter},
		{ScopeServer, "accept_session_push", c.validateSessionPush},
		// Sections with *_file secrets read them once they validate.
		{ScopeVector, "[vector]", func() error { return resolveVectorSecrets(&c.Vector) }},
		{ScopeRecall, "[recall.extract]", func() error { return resolveRecallExtractSecrets(&c.Recall.Extract) }},
		{ScopeInsights, "[insights]", func() error { return resolveInsightsSecrets(&c.Insights) }},
		{ScopeServer, "[image_text]", c.ImageText.Validate},
		{ScopeServer, "[friction]", c.Friction.Validate},
		{ScopeServer, "[kata]", func() error { return resolveKataSecrets(&c.Kata) }},
		{ScopePG, "[pg]", func() error { return c.pgConfigErr }},
		{ScopeClickHouse, "[clickhouse]", func() error { return c.clickHouseConfigErr }},
		{ScopeDocbank, "[integrations.docbank]", func() error { return resolveDocbankSecrets(&c.Integrations.Docbank) }},
	} {
		if err := c.validateSection(section.scope, section.name, section.validate); err != nil {
			return err
		}
	}
	return nil
}

// maxCursorTranscriptMB bounds cursor_max_transcript_mb. Sync reads a whole
// transcript into memory, so the cap is also a memory limit per parse.
const maxCursorTranscriptMB = 4096

// applyCursorMaxTranscriptMB validates cursor_max_transcript_mb and applies it
// process-wide, so every sync engine, worker, and S3 pass uses the same cap.
func (c *Config) applyCursorMaxTranscriptMB() error {
	mb := c.CursorMaxTranscriptMB
	if mb < 0 || mb > maxCursorTranscriptMB {
		return fmt.Errorf(
			"cursor_max_transcript_mb must be between 1 and %d, got %d",
			maxCursorTranscriptMB, mb,
		)
	}
	parser.SetCursorMaxTranscriptMB(mb)
	return nil
}

func (c *Config) validateSessionPush() error {
	if c.AcceptSessionPush && !c.RequireAuth {
		return errors.New("accept_session_push requires require_auth = true")
	}
	return nil
}

func (c *Config) validateDaemonIdleTimeout() error {
	if c.DaemonIdleTimeout < 0 {
		return fmt.Errorf("invalid daemon_idle_timeout: %s", c.DaemonIdleTimeout)
	}
	return nil
}

func (c *Config) validateSyncIdleAfter() error {
	if c.SyncIdleAfter < 0 {
		return fmt.Errorf("invalid sync_idle_after: %s", c.SyncIdleAfter)
	}
	return nil
}

// ResolvedPublicURL validates public_url as the server does and returns it
// normalized. A command that loads only local settings, where an invalid
// value is just a warning, calls it before putting the URL into content
// that leaves the machine.
func (c Config) ResolvedPublicURL() (string, error) {
	value, err := resolvePublicURL(c.PublicURL, c.Proxy)
	if err != nil {
		return "", fmt.Errorf("invalid public url: %w", err)
	}
	return value, nil
}

func (c *Config) resolvePublicConfig() error {
	value, err := resolvePublicURL(c.PublicURL, c.Proxy)
	if err != nil {
		return fmt.Errorf("invalid public url: %w", err)
	}
	c.PublicURL = value
	origins, err := normalizePublicOrigins(c.PublicOrigins)
	if err != nil {
		return fmt.Errorf("invalid public origins: %w", err)
	}
	if c.PublicURL != "" {
		origins, err = normalizePublicOrigins(append(origins, c.PublicURL))
		if err != nil {
			return fmt.Errorf("invalid public url: %w", err)
		}
	}
	c.PublicOrigins = origins
	return nil
}

// targetValidationError distinguishes invalid target layouts from TOML syntax,
// unknown fields and type errors, which remain fatal for every command.
type targetValidationError struct{ error }

func invalidTargetLayout(format string, args ...any) error {
	return &targetValidationError{fmt.Errorf(format, args...)}
}
