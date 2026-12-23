package artifact

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Tests cross these batches with real sessions and objects, so keep them small.
	artifactExportBatchSize = 8
	folderExchangeMaxObjects = 8
	os.Exit(m.Run())
}
