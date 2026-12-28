package providers

import (
	"os"
	"testing"

	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestMain(m *testing.M) {
	os.Exit(testkit.RunWithSharedDir(m))
}
