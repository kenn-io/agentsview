package syncfixture

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

type SingleSourceFactory struct {
	Provider SingleSourceProvider
}

func (f SingleSourceFactory) Definition() parser.AgentDef {
	return parser.AgentDef{
		Type:        parser.AgentClaude,
		DisplayName: "Claude Code",
		FileBased:   true,
	}
}

func (f SingleSourceFactory) Capabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources: parser.CapabilitySupported,
			FindSource:      parser.CapabilitySupported,
		},
	}
}

func (f SingleSourceFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	p := f.Provider
	p.ProviderBase = parser.ProviderBase{
		Def:  f.Definition(),
		Caps: f.Capabilities(),
	}
	return p
}

type SingleSourceProvider struct {
	parser.ProviderBase
	SourcePath string
	Mtime      time.Time
	Size       int64
}

func (p SingleSourceProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	return []parser.SourceRef{p.source()}, nil
}

func (p SingleSourceProvider) FindSource(
	context.Context,
	parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return p.source(), true, nil
}

func (p SingleSourceProvider) Fingerprint(
	context.Context,
	parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{
		Key:     p.SourcePath,
		Size:    p.Size,
		MTimeNS: p.Mtime.UnixNano(),
		Hash:    "provider-hash",
	}, nil
}

func (p SingleSourceProvider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{
		Results: []parser.ParseResultOutcome{{
			Result: parser.ParseResult{
				Session: parser.ParsedSession{
					ID:           "provider-discovered",
					Agent:        parser.AgentClaude,
					Machine:      "devbox",
					Project:      "provider",
					StartedAt:    p.Mtime,
					EndedAt:      p.Mtime,
					MessageCount: 1,
					File: parser.FileInfo{
						Path:  p.SourcePath,
						Size:  p.Size,
						Mtime: p.Mtime.UnixNano(),
						Hash:  "provider-hash",
					},
				},
				Messages: []parser.ParsedMessage{{
					Role:      parser.RoleUser,
					Content:   "provider discovered",
					Timestamp: p.Mtime,
					Ordinal:   0,
				}},
			},
			DataVersion: parser.DataVersionCurrent,
		}},
		ResultSetComplete: true,
	}, nil
}

func (p SingleSourceProvider) source() parser.SourceRef {
	return parser.SourceRef{
		Provider:       parser.AgentClaude,
		Key:            p.SourcePath,
		DisplayPath:    p.SourcePath,
		FingerprintKey: p.SourcePath,
		ProjectHint:    "provider",
	}
}

type S3ProviderFactory struct {
	URI string
}

func (f S3ProviderFactory) Definition() parser.AgentDef {
	return parser.AgentDef{
		Type:        parser.AgentClaude,
		DisplayName: "Claude Code",
		FileBased:   true,
	}
}

func (f S3ProviderFactory) Capabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: parser.SourceCapabilities{
			DiscoverSources: parser.CapabilitySupported,
		},
	}
}

func (f S3ProviderFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	return S3Provider{
		Def:  f.Definition(),
		Caps: f.Capabilities(),
		uri:  f.URI,
	}
}

type S3Provider struct {
	parser.ProviderBase
	uri string
}

func (p S3Provider) Discover(
	context.Context,
) ([]parser.SourceRef, error) {
	return []parser.SourceRef{{
		Provider:    parser.AgentClaude,
		Key:         p.uri,
		DisplayPath: p.uri,
		Opaque: parser.S3DiscoveredSource{
			URI:               p.uri,
			Project:           "myproj",
			Machine:           "remote-box",
			Size:              4096,
			MtimeNS:           int64(1779012030000) * 1_000_000,
			Fingerprint:       "s3-fingerprint",
			TranscriptSize:    2048,
			TranscriptMtimeNS: int64(1779012020000) * 1_000_000,
		},
	}}, nil
}

func (p S3Provider) FindSource(
	context.Context,
	parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return parser.SourceRef{}, false, nil
}

func (p S3Provider) Fingerprint(
	context.Context,
	parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{}, nil
}

func (p S3Provider) Parse(
	context.Context,
	parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}
