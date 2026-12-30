package providers

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

// providerFuzzExempt lists registered agents that have no session
// provider to fuzz, with the reason.
var providerFuzzExempt = map[parser.AgentType]string{
	parser.AgentClaudeAI:   "import-only: archives are parsed by internal/importer",
	parser.AgentChatGPT:    "import-only: archives are parsed by internal/importer",
	parser.AgentGeminiApps: "import-only: archives are parsed by internal/importer",
	parser.AgentGrokWeb:    "import-only: only Chrome Sync reads it, through internal/importer",
}

// TestProviderFuzzTargetsCoverRegistry fails when a provider has no
// FuzzProvider function. The targets live with the agent parsers, and the fuzz
// workflow finds them in the source, so this test reads the source too.
func TestProviderFuzzTargetsCoverRegistry(t *testing.T) {
	t.Parallel()
	agents := agentConstants(t)
	targets := map[parser.AgentType][]string{}
	files, err := filepath.Glob(filepath.Join("..", "*", "*_test.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		parsed, err := goparser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		variables := map[string]parser.AgentType{}
		ast.Inspect(parsed, func(n ast.Node) bool {
			if spec, ok := n.(*ast.ValueSpec); ok && len(spec.Values) == 1 {
				if agent := targetAgent(spec.Values[0], agents); agent != "" {
					variables[spec.Names[0].Name] = agent
				}
			}
			return true
		})
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !strings.HasPrefix(fn.Name.Name, "FuzzProvider") {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && variables[id.Name] != "" {
					agent := variables[id.Name]
					targets[agent] = append(targets[agent], fn.Name.Name)
				}
				return true
			})
		}
	}

	var missing []string
	for _, def := range parser.Registry {
		if _, exempt := providerFuzzExempt[def.Type]; exempt {
			continue
		}
		names := targets[def.Type]
		if len(names) == 0 {
			missing = append(missing, string(def.Type))
			continue
		}
		assert.Len(t, names, 1, "%s has more than one fuzz target", def.Type)
	}
	slices.Sort(missing)
	assert.Empty(t, missing, "providers without a FuzzProvider target")
}

// targetAgent returns the agent of a fuzztest.Target literal.
func targetAgent(expr ast.Expr, agents map[string]parser.AgentType) parser.AgentType {
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return ""
	}
	if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Target" {
		return ""
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok && kv.Key.(*ast.Ident).Name == "Agent" {
			if sel, ok := kv.Value.(*ast.SelectorExpr); ok {
				return agents[sel.Sel.Name]
			}
		}
	}
	return ""
}

// agentConstants maps the name of each agent constant to its value.
func agentConstants(t *testing.T) map[string]parser.AgentType {
	t.Helper()
	agents := map[string]parser.AgentType{}
	files, err := filepath.Glob(filepath.Join("..", "*.go"))
	require.NoError(t, err)
	for _, file := range files {
		parsed, err := goparser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Values) != 1 {
				return true
			}
			if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "AgentType" {
				return true
			}
			if lit, ok := spec.Values[0].(*ast.BasicLit); ok {
				value, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				agents[spec.Names[0].Name] = parser.AgentType(value)
			}
			return true
		})
	}
	return agents
}
