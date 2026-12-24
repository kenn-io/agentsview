package omnigent

import (
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func collectParseEach(
	t *testing.T, provider parser.Provider, req parser.ParseRequest,
) (parser.ParseOutcome, []parser.ParseResultOutcome, error) {
	t.Helper()
	var got []parser.ParseResultOutcome
	outcome, err := sourceset.ParseEach(t.Context(), provider, req, func(r parser.ParseResultOutcome) error {
		got = append(got, r)
		return nil
	})
	return outcome, got, err
}
