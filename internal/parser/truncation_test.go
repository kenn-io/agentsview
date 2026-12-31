package parser

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTimestampDiagnosticUTF8(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	LogParseError(strings.Repeat("a", 99) + "\u65e5")
	assert.Contains(t, output.String(), `"`+strings.Repeat("a", 99)+`..."`)
}
