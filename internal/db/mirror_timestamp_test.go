package db

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestParseSQLiteTimestamp(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantOK  bool
		wantUTC string
	}{
		{
			"RFC3339Nano",
			"2026-03-11T12:34:56.123456789Z",
			true,
			"2026-03-11T12:34:56.123456789Z",
		},
		{
			"millisecond",
			"2026-03-11T12:34:56.000Z",
			true,
			"2026-03-11T12:34:56Z",
		},
		{
			"second only",
			"2026-03-11T12:34:56Z",
			true,
			"2026-03-11T12:34:56Z",
		},
		{
			"space separated",
			"2026-03-11 12:34:56",
			true,
			"2026-03-11T12:34:56Z",
		},
		{
			"space separated fractional short offset",
			"2026-03-11 12:34:56.123+00",
			true,
			"2026-03-11T12:34:56.123Z",
		},
		{
			"space separated fractional colon offset",
			"2026-03-11 12:34:56.123456+00:00",
			true,
			"2026-03-11T12:34:56.123456Z",
		},
		{
			"space separated fractional non-UTC offset",
			"2026-03-11 12:34:56.123456789-07:00",
			true,
			"2026-03-11T19:34:56.123456789Z",
		},
		{
			"empty string",
			"",
			false,
			"",
		},
		{
			"garbage",
			"not-a-timestamp",
			false,
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseSQLiteTimestamp(tt.input)
			require.Equal(t, tt.wantOK, ok)
			if !ok {
				return
			}
			gotStr := got.UTC().Format(time.RFC3339Nano)
			assert.Equal(t, tt.wantUTC, gotStr)
		})
	}
}
