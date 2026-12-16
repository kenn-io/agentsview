package money_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

func TestParseScaledDecimal(t *testing.T) {
	for _, tt := range []struct {
		input string
		want  int64
	}{
		{"0", 0},
		{"42", 42_000_000},
		{"0.000001", 1},
		{"0.0000004", 0},
		{"0.0000005", 1},
		{"-0.0000005", -1},
		{"1.2345674", 1_234_567},
		{"1.2345675", 1_234_568},
		{"1.25e2", 125_000_000},
		{"1e-6", 1},
		{"5e-7", 1},
		{"9223372036854.775807", math.MaxInt64},
		{"-9223372036854.775808", math.MinInt64},
	} {
		t.Run(tt.input, func(t *testing.T) {
			got, err := money.ParseScaledDecimal(tt.input, 6)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseScaledDecimalRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		input string
		scale uint
		err   error
	}{
		{name: "empty", input: "", scale: 6, err: money.ErrInvalidDecimal},
		{name: "sign only", input: "-", scale: 6, err: money.ErrInvalidDecimal},
		{name: "decimal only", input: ".", scale: 6, err: money.ErrInvalidDecimal},
		{name: "two decimals", input: "1.2.3", scale: 6, err: money.ErrInvalidDecimal},
		{name: "NaN", input: "NaN", scale: 6, err: money.ErrInvalidDecimal},
		{name: "infinity", input: "Inf", scale: 6, err: money.ErrInvalidDecimal},
		{name: "bad exponent", input: "1e", scale: 6, err: money.ErrInvalidDecimal},
		{
			name:  "above maximum",
			input: "9223372036854.775808",
			scale: 6,
			err:   money.ErrOverflow,
		},
		{
			name:  "below minimum",
			input: "-9223372036854.775809",
			scale: 6,
			err:   money.ErrOverflow,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := money.ParseScaledDecimal(tt.input, tt.scale)
			assert.ErrorIs(t, err, tt.err)
		})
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
