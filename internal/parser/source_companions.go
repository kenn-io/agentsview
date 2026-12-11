package parser

import (
	"context"
	"path/filepath"
	"strings"
)

// companionFileLister is a source set or provider that knows the sidecar
// files belonging to one transcript.
type companionFileLister interface {
	companionFiles(transcriptPath string) []string
}

func (s JSONLSourceSet) companionFiles(transcriptPath string) []string {
	if s.options.CompanionFiles == nil {
		return nil
	}
	return s.options.CompanionFiles(transcriptPath)
}

func (s singleFileSourceSet) companionFiles(sourcePath string) []string {
	if s.cfg.companions == nil {
		return nil
	}
	return s.cfg.companions(sourcePath)
}

func (p *SourceSetProvider) companionFiles(transcriptPath string) []string {
	if lister, ok := p.sources.(companionFileLister); ok {
		return lister.companionFiles(transcriptPath)
	}
	return nil
}

func (p *claudeProvider) companionFiles(transcriptPath string) []string {
	return claudeLayoutCompanionFiles(transcriptPath)
}

func (p *codebuddyProvider) companionFiles(transcriptPath string) []string {
	if strings.HasSuffix(transcriptPath, ".jsonl") {
		return claudeLayoutCompanionFiles(transcriptPath)
	}
	return p.legacy.companionFiles(transcriptPath)
}

func (p *icodemateProvider) companionFiles(transcriptPath string) []string {
	if strings.HasSuffix(transcriptPath, ".jsonl") {
		return claudeLayoutCompanionFiles(transcriptPath)
	}
	return p.opencode.companionFiles(transcriptPath)
}

// claudeLayoutCompanionFiles lists a Claude-layout transcript's saved tool
// results.
func claudeLayoutCompanionFiles(transcriptPath string) []string {
	files, err := claudeLayoutSidecarFiles(context.Background(), transcriptPath)
	if err != nil {
		return nil
	}
	return files
}

// SourceCompanionPaths lists the files beside a stored source path that the
// agent's parser also reads as part of that session's transcript, using each
// provider's own companion rules. Paths may not exist.
func SourceCompanionPaths(agent AgentType, path string) []string {
	if agent == AgentRooCode {
		return []string{filepath.Join(filepath.Dir(path), rooCodeMessagesFile)}
	}
	if agent == AgentAntigravityCLI {
		return antigravityCLICompanionPaths(path)
	}
	factory, ok := ProviderFactoryByType(agent)
	if !ok {
		return nil
	}
	if lister, ok := factory.NewProvider(ProviderConfig{}).(companionFileLister); ok {
		return lister.companionFiles(path)
	}
	return nil
}
