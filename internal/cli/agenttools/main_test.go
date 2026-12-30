package agenttools

import (
	"os"
	"testing"

	"go.kenn.io/agentsview/internal/cli/clitest"
)

func TestMain(m *testing.M) { os.Exit(clitest.RunTests(m)) }
