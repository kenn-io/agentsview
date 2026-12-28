// Package syncfixture has the fake providers and session files that the tests
// of the sync engine and its parts share. It must not import internal/sync or
// sourcefile, so that their internal tests can use it.
package syncfixture

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func WriteProviderSource(
	t *testing.T,
	root string,
	name string,
) (string, parser.SourceFingerprint) {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.WriteFile(path, []byte(`{"session":"fixture"}`+"\n"), 0o644))
	info, err := os.Stat(path)
	require.NoError(t, err)
	return path, parser.SourceFingerprint{
		Key:     path,
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}
}

func FixtureSource(path string) parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentCowork,
		Key:            path,
		DisplayPath:    path,
		FingerprintKey: path,
		ProjectHint:    "fixture-project",
	}
}

func FixtureResult(
	id string,
	agent parser.AgentType,
	project string,
	path string,
	fingerprint parser.SourceFingerprint,
) parser.ParseResult {
	started := time.Unix(1_800_000_000, 0).UTC()
	ended := started.Add(time.Second)
	return parser.ParseResult{
		Session: parser.ParsedSession{
			ID:               id,
			Project:          project,
			Machine:          "devbox",
			Agent:            agent,
			StartedAt:        started,
			EndedAt:          ended,
			FirstMessage:     "fixture prompt",
			MessageCount:     1,
			UserMessageCount: 1,
			File: parser.FileInfo{
				Path:  path,
				Size:  fingerprint.Size,
				Mtime: fingerprint.MTimeNS,
			},
		},
		Messages: []parser.ParsedMessage{{
			Ordinal:   0,
			Role:      parser.RoleUser,
			Content:   "fixture prompt",
			Timestamp: started,
		}},
	}
}

func NewFixtureProvider(
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	outcome parser.ParseOutcome,
) *FixtureProvider {
	return &FixtureProvider{
		Def: parser.AgentDef{
			Type:        parser.AgentCowork,
			DisplayName: "Cowork",
			IDPrefix:    "cowork:",
			FileBased:   true,
		},
		Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{
				FindSource:           parser.CapabilitySupported,
				CompositeFingerprint: parser.CapabilitySupported,
			},
		},
		source:            source,
		FindFound:         true,
		SourceFingerprint: fingerprint,
		Outcome:           outcome,
	}
}

type FixtureFactory struct {
	Provider *FixtureProvider
}

func (f FixtureFactory) Definition() parser.AgentDef {
	return f.Provider.Definition()
}

func (f FixtureFactory) Capabilities() parser.Capabilities {
	return f.Provider.Capabilities()
}

func (f FixtureFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	return f.Provider
}

type FixtureProvider struct {
	parser.ProviderBase

	source            parser.SourceRef
	Discovered        []parser.SourceRef
	FindFound         bool
	SourceFingerprint parser.SourceFingerprint
	FingerprintErr    error
	Outcome           parser.ParseOutcome
	ParseErr          error
	Calls             []string
	FindRequests      []parser.FindSourceRequest
	ParseRequests     []parser.ParseRequest
}

func (p *FixtureProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	return append([]parser.SourceRef(nil), p.Discovered...), nil
}

func (p *FixtureProvider) FindSource(
	_ context.Context,
	req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	p.Calls = append(p.Calls, "find-source")
	p.FindRequests = append(p.FindRequests, req)
	if !p.FindFound {
		return parser.SourceRef{}, false, nil
	}
	return p.source, true, nil
}

func (p *FixtureProvider) Fingerprint(
	context.Context,
	parser.SourceRef,
) (parser.SourceFingerprint, error) {
	p.Calls = append(p.Calls, "fingerprint")
	if p.FingerprintErr != nil {
		return parser.SourceFingerprint{}, p.FingerprintErr
	}
	return p.SourceFingerprint, nil
}

func (p *FixtureProvider) Parse(
	_ context.Context,
	req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	p.Calls = append(p.Calls, "parse")
	p.ParseRequests = append(p.ParseRequests, req)
	return p.Outcome, p.ParseErr
}
