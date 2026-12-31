package syncenv

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// NewDiffEngine builds a report-only diff engine over the same
// database and agent directories the Setup harness used for
// the initial SyncAll.
func NewDiffEngine(ctx context.Context, env *Env) *sync.Engine {
	return sync.NewDiffEngine(ctx, env.DB, sync.EngineConfig{
		AgentDirs: DiffAgentDirs(env),
		Machine:   "local",
	})
}

func DiffAgentDirs(env *Env) map[parser.AgentType][]string {
	dirs := map[parser.AgentType][]string{}
	add := func(agent parser.AgentType, dir string) {
		if dir != "" {
			dirs[agent] = []string{dir}
		}
	}
	add(parser.AgentClaude, env.ClaudeDir)
	add(parser.AgentCodex, env.CodexDir)
	add(parser.AgentCursor, env.CursorDir)
	add(parser.AgentGemini, env.GeminiDir)
	add(parser.AgentOpenCode, env.OpencodeDir)
	add(parser.AgentForge, env.ForgeDir)
	add(parser.AgentPiebald, env.PiebaldDir)
	add(parser.AgentWarp, env.WarpDir)
	add(parser.AgentIflow, env.IflowDir)
	add(parser.AgentAmp, env.AmpDir)
	add(parser.AgentPi, env.PiDir)
	add(parser.AgentOMP, env.OmpDir)
	add(parser.AgentKiro, env.KiroDir)
	add(parser.AgentKilo, env.KiloDir)
	add(parser.AgentShelley, env.ShelleyDir)
	add(parser.AgentTrae, env.TraeDir)
	add(parser.AgentWindsurf, env.WindsurfDir)
	add(parser.AgentAntigravityCLI, env.AntigravityCLIDir)
	return dirs
}

// ClaudeContent builds a minimal two-message Claude session.
func ClaudeContent(prompt, reply string) string {
	return testjsonl.NewSessionBuilder().
		AddClaudeUser(TsEarly, prompt).
		AddClaudeAssistant(TsEarlyS5, reply).
		String()
}
