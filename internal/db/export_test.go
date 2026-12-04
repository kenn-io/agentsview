package db

import (
	"io"
	"os"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/parser"
)

var TranscriptContainsForTest = transcriptContains

type transcriptReadHook struct {
	io.ReadCloser
	afterRead func()
}

func (r transcriptReadHook) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.afterRead()
	return n, err
}

func InstallTranscriptReadHookForTest(path string, afterRead func()) func() {
	previous := archiveSQLiteDriver.ConnectHook
	archiveSQLiteDriver.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
		if err := previous(conn); err != nil {
			return err
		}
		return conn.RegisterFunc("agentsview_transcript_may_contain", func(agent, source, text string) bool {
			return transcriptMayContainOpen(parser.AgentType(agent), source, text, func(name string) (io.ReadCloser, error) {
				f, err := os.Open(name)
				if err != nil || name != path {
					return f, err
				}
				return transcriptReadHook{ReadCloser: f, afterRead: afterRead}, nil
			})
		}, false)
	}
	return func() { archiveSQLiteDriver.ConnectHook = previous }
}

func InstallDataVersionScopesForTest(scopes map[int][]parser.AgentType) func() {
	previous, previousUsageOnly := dataVersionScopes, dataVersionUsageOnlyScopes
	dataVersionScopes = scopes
	dataVersionUsageOnlyScopes = nil
	return func() {
		dataVersionScopes, dataVersionUsageOnlyScopes = previous, previousUsageOnly
	}
}

func InstallDataVersionSessionScopesForTest(scopes map[int]string) func() {
	previous := dataVersionSessionScopes
	dataVersionSessionScopes = scopes
	return func() { dataVersionSessionScopes = previous }
}
