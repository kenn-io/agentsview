package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestLocalDate(t *testing.T) {
	utc := time.UTC

	tests := []struct {
		name string
		ts   string
		want string
	}{
		{"RFC3339", "2024-06-01T15:00:00Z", "2024-06-01"},
		{"RFC3339Nano", "2024-06-01T15:00:00.123Z", "2024-06-01"},
		{"NoFraction", "2024-06-01T15:00:00Z", "2024-06-01"},
		{"Fallback10Char", "2024-06-01", "2024-06-01"},
		{"Short", "2024", ""},
		{"Empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LocalDate(tt.ts, utc)
			assert.Equal(t, tt.want, got,
				"LocalDate(%q)", tt.ts)
		})
	}
}

func TestResolveSkillRowTime(t *testing.T) {
	hour := 10
	monday := 0 // ISO Mon=0
	base := func() AnalyticsFilter {
		return AnalyticsFilter{From: "2024-06-01", To: "2024-06-30", Timezone: "UTC"}
	}
	tests := []struct {
		name          string
		f             AnalyticsFilter
		msgTS, sessTS string
		wantUsed      string
		wantDate      string
		wantKeep      bool
	}{
		{
			"in range", base(), "2024-06-10T10:00:00Z", "2024-05-01T00:00:00Z",
			"2024-06-10T10:00:00Z", "2024-06-10", true,
		},
		{
			"before range", base(), "2024-05-31T10:00:00Z", "ignored",
			"2024-05-31T10:00:00Z", "2024-05-31", false,
		},
		{
			"after range", base(), "2024-07-01T10:00:00Z", "ignored",
			"2024-07-01T10:00:00Z", "2024-07-01", false,
		},
		{
			"fallback to session ts", base(), "", "2024-06-15T08:00:00Z",
			"2024-06-15T08:00:00Z", "2024-06-15", true,
		},
		{"hour excludes", func() AnalyticsFilter {
			f := base()
			f.Hour = &hour
			return f
		}(), "2024-06-10T09:00:00Z", "", "2024-06-10T09:00:00Z", "2024-06-10", false},
		{"hour includes", func() AnalyticsFilter {
			f := base()
			f.Hour = &hour
			return f
		}(), "2024-06-10T10:00:00Z", "", "2024-06-10T10:00:00Z", "2024-06-10", true},
		{"day-of-week excludes", func() AnalyticsFilter {
			f := base()
			f.DayOfWeek = &monday
			return f
		}(), "2024-06-11T10:00:00Z", "", "2024-06-11T10:00:00Z", "2024-06-11", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			used, date, keep := tc.f.ResolveSkillRowTime(tc.msgTS, tc.sessTS)
			assert.Equal(t, tc.wantUsed, used, "usedTS")
			assert.Equal(t, tc.wantDate, date, "date")
			assert.Equal(t, tc.wantKeep, keep, "keep")
		})
	}
}

func TestLocalTime(t *testing.T) {
	tests := []struct {
		name  string
		ts    string
		valid bool
	}{
		{"RFC3339", "2024-06-01T15:00:00Z", true},
		{"RFC3339Nano", "2024-06-01T15:00:00.123Z", true},
		{"NoFraction", "2024-06-01T15:00:00Z", true},
		{"BadFormat", "2024-06-01", false},
		{"Empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := LocalTime(tt.ts, time.UTC)
			assert.Equal(t, tt.valid, ok,
				"LocalTime(%q) ok", tt.ts)
		})
	}
}
