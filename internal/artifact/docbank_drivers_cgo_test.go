//go:build cgo && !windows

package artifact

import (
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/mattn"
	"go.kenn.io/docbank/sqlite/modernc"
)

// testDocbankDrivers covers every adapter Docbank supports on this build.
func testDocbankDrivers() []docsqlite.Driver {
	return []docsqlite.Driver{mattn.Driver{}, modernc.Driver{}}
}
