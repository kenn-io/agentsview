package cli

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestCLIRecoveryMetadataComposition(t *testing.T) {
	constructors := []struct {
		make func(error, string) error
		code int
		kind string
	}{
		{UsageError, 64, "usage"}, {ValidationError, 65, "validation"}, {UnavailableError, 69, "unavailable"},
	}
	hegel.Test(t, func(ht *hegel.T) {
		variant := constructors[hegel.Draw(ht, hegel.Integers(0, len(constructors)-1))]
		rawDepth := hegel.Draw(ht, hegel.Integers(0, math.MaxInt))
		depth := 1 + min(rawDepth, 32) // Bound materialization, not the drawn domain.
		hint := hegel.Draw(ht, hegel.Text())
		cause := errors.New("failure")
		err := variant.make(fmt.Errorf("operation: %w", cause), "initial advice")
		for range depth {
			err = WithHint(err, hint)
		}
		explicit := hegel.Draw(ht, hegel.Integers(0, 255))
		expected := variant.code
		if explicit != 0 {
			err = WithExitCode(err, explicit)
			expected = explicit
		}
		err = ContextualizeError(&cobra.Command{Use: "fixture"}, err, true)
		assert.Equal(ht, expected, ExitCode(err))
		assert.Equal(ht, "operation: failure", err.Error())
		require.ErrorIs(ht, err, cause)
		var stderr bytes.Buffer
		ReportError(err, &stderr)
		var got struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		}
		require.NoError(ht, json.Unmarshal(stderr.Bytes(), &got))
		assert.Equal(ht, variant.kind, got.Error)
		assert.Equal(ht, "operation: failure", got.Message)
		expectedHint := hint
		if expectedHint == "" {
			expectedHint = "run `fixture --help` for flags and examples"
		}
		assert.Equal(ht, expectedHint, got.Hint)
	}, hegel.WithTestCases(1000))
}

func TestCLIRecoveryHiddenLineagesKeepProtocol(t *testing.T) {
	t.Parallel()
	hegel.Test(t, func(ht *hegel.T) {
		message := hegel.Draw(ht, hegel.Text())
		root := &cobra.Command{Use: "agentsview"}
		current := root
		depth := 1 + min(hegel.Draw(ht, hegel.Integers(0, math.MaxInt)), 8)
		hiddenAt := hegel.Draw(ht, hegel.Integers(0, depth-1))
		for i := range depth {
			child := &cobra.Command{Use: fmt.Sprintf("child-%d", i), Hidden: i == hiddenAt}
			current.AddCommand(child)
			current = child
		}
		err := ContextualizeError(current, errors.New(message), true)
		var stderr bytes.Buffer
		assert.Equal(ht, 1, ReportError(err, &stderr))
		assert.Equal(ht, "fatal: "+message+"\n", stderr.String())
	}, hegel.WithTestCases(1000))
}
