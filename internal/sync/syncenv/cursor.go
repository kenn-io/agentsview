package syncenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

type UnavailableCursorFactory struct {
	Base       parser.ProviderFactory
	state      parser.SourceCwdState
	Resolution parser.SourceCwdResolution
}

func (f UnavailableCursorFactory) Definition() parser.AgentDef {
	return f.Base.Definition()
}

func (f UnavailableCursorFactory) Capabilities() parser.Capabilities {
	return f.Base.Capabilities()
}

func (f UnavailableCursorFactory) NewProvider(
	cfg parser.ProviderConfig,
) parser.Provider {
	return &unavailableCursorProvider{
		Provider:   f.Base.NewProvider(cfg),
		state:      f.state,
		resolution: f.Resolution,
	}
}

type unavailableCursorProvider struct {
	parser.Provider
	state      parser.SourceCwdState
	resolution parser.SourceCwdResolution
}

func cursorSourceWithState(
	source parser.SourceRef, state parser.SourceCwdState,
) parser.SourceRef {
	source.CwdResolution = parser.SourceCwdResolution{
		State: state,
	}
	return source
}

func (p *unavailableCursorProvider) sourceWithCwd(
	source parser.SourceRef,
) parser.SourceRef {
	if p.resolution.State != parser.SourceCwdUnspecified {
		source.CwdResolution = p.resolution
		return source
	}
	return cursorSourceWithState(source, p.state)
}

func (p *unavailableCursorProvider) Discover(
	ctx context.Context,
) ([]parser.SourceRef, error) {
	sources, err := p.Provider.Discover(ctx)
	for i := range sources {
		sources[i] = p.sourceWithCwd(sources[i])
	}
	return sources, err
}

func (p *unavailableCursorProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	discoverer, ok := p.Provider.(parser.StreamingDiscoverer)
	if !ok {
		return errors.New("cursor test provider lacks streaming discovery")
	}
	return discoverer.DiscoverEach(ctx, func(source parser.SourceRef) error {
		return yield(p.sourceWithCwd(source))
	})
}

func (p *unavailableCursorProvider) FindSource(
	ctx context.Context, req parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	source, found, err := p.Provider.FindSource(ctx, req)
	if found {
		source = p.sourceWithCwd(source)
	}
	return source, found, err
}

func CursorProviderFactoryForTest(
	t *testing.T, states ...parser.SourceCwdState,
) parser.ProviderFactory {
	t.Helper()
	state := parser.SourceCwdUnavailable
	if len(states) > 0 {
		state = states[0]
	}
	for _, factory := range providers.Factories() {
		if factory.Definition().Type == parser.AgentCursor {
			return UnavailableCursorFactory{Base: factory, state: state}
		}
	}
	require.FailNow(t, "Cursor provider factory is not registered")
	return nil
}

func EncodeCursorProjectDir(path string) string {
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	path = strings.TrimLeft(strings.TrimPrefix(path, volume), `/\`)
	parts := make([]string, 0)
	if volume != "" {
		parts = append(parts, strings.TrimSuffix(volume, ":"))
	}
	for _, component := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		parts = append(parts, strings.FieldsFunc(component, func(r rune) bool {
			return r == '-' || r == '.' || r == '_'
		})...)
	}
	return strings.Join(parts, "-")
}

// CursorWorkspaceTempDir returns the public spelling of a macOS temporary
// directory. Cursor workspace resolution normalizes /private/var to /var, so
// fixtures must use that same user-facing path for filters and assertions.
func CursorWorkspaceTempDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	if runtime.GOOS != "darwin" || !strings.HasPrefix(dir, "/private/") {
		return dir
	}
	publicDir := strings.TrimPrefix(dir, "/private")
	privateInfo, err := os.Stat(dir)
	require.NoError(t, err)
	publicInfo, err := os.Stat(publicDir)
	require.NoError(t, err)
	require.True(t, os.SameFile(privateInfo, publicInfo),
		"macOS temporary path spellings must identify the same directory")
	return publicDir
}
