//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package money_test

import (
	"fmt"
	"math/big"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/agentsview/internal/money"
)

func TestParseScaledDecimalExactRounding(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		// Nine digits plus at most eight places of scaling fit in int64.
		scale := hegel.Draw(ht, hegel.Integers[uint](0, 6))
		sign := hegel.Draw(ht, hegel.SampledFrom([]string{"", "-", "+"}))
		digits := strconv.Itoa(hegel.Draw(ht, hegel.Integers(0, 999_999_999)))
		point := hegel.Draw(ht, hegel.Integers(0, len(digits)))
		input := sign + digits[:point] + "." + digits[point:]
		if hegel.Draw(ht, hegel.Booleans()) {
			// Put the 5 exactly one place beyond the requested scale.
			input += fmt.Sprintf("5e%d", len(digits)-point-int(scale))
		} else {
			if point == len(digits) {
				input = sign + digits
			}
			if hegel.Draw(ht, hegel.Booleans()) {
				input += fmt.Sprintf("E%+d", hegel.Draw(ht, hegel.Integers(-12, 2)))
			}
		}

		exact, ok := new(big.Rat).SetString(input)
		require.True(ht, ok, "invalid generated decimal %q", input)
		factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
		numerator := new(big.Int).Mul(exact.Num(), factor)
		q, r := new(big.Int).QuoRem(numerator, exact.Denom(), new(big.Int))
		twiceRemainder := new(big.Int).Mul(r.Abs(r), big.NewInt(2))
		if twiceRemainder.Cmp(exact.Denom()) >= 0 {
			q.Add(q, big.NewInt(int64(exact.Sign())))
		}
		require.True(ht, q.IsInt64())
		got, err := money.ParseScaledDecimal(input, scale)
		require.NoError(ht, err, "input %q, scale %d", input, scale)
		assert.Equal(ht, q.Int64(), got, "input %q, scale %d", input, scale)
	}, hegel.WithTestCases(500), hegel.WithDatabase(""))
}
