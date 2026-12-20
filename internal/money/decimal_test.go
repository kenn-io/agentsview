package money_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

func TestParseScaledDecimalInt64Limits(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  int64
	}{
		{"9223372036854.775807", math.MaxInt64},
		{"-9223372036854.775808", math.MinInt64},
	} {
		got, err := money.ParseScaledDecimal(tt.input, 6)
		require.NoError(t, err, "input %q", tt.input)
		assert.Equal(t, tt.want, got, "input %q", tt.input)
	}
	for _, input := range []string{
		"9223372036854.775808", "-9223372036854.775809",
		"9223372036854.7758075", "-9223372036854.7758085",
	} {
		_, err := money.ParseScaledDecimal(input, 6)
		assert.ErrorIs(t, err, money.ErrOverflow, "input %q", input)
	}
}

func TestParseScaledDecimalRejectsInvalidInput(t *testing.T) {
	for _, input := range []string{"", "-", ".", "1.2.3", "NaN", "Inf", "1e"} {
		_, err := money.ParseScaledDecimal(input, 6)
		assert.ErrorIs(t, err, money.ErrInvalidDecimal, "input %q", input)
	}
}

func TestParseDollarsAndCents(t *testing.T) {
	dollars, err := money.ParseDollars("0.0424128")
	require.NoError(t, err)
	assert.Equal(t, money.Money{Microdollars: 42_413}, dollars)

	cents, err := money.ParseCents("15.66")
	require.NoError(t, err)
	assert.Equal(t, money.Money{Microdollars: 156_600}, cents)
}

func TestFromFloatDollarsConvertsUnavoidableUpstreamBoundary(t *testing.T) {
	got, err := money.FromFloatDollars(0.0424128)
	require.NoError(t, err)
	assert.Equal(t, money.Money{Microdollars: 42_413}, got)

	_, err = money.FromFloatDollars(math.NaN())
	assert.ErrorIs(t, err, money.ErrInvalidDecimal)
}

func TestFromFloatDollarsRejectsNegativeSourceCharge(t *testing.T) {
	_, err := money.FromFloatDollars(-0.01)
	assert.ErrorIs(t, err, money.ErrNegative)
}
