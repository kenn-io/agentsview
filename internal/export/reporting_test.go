package export

import (
	"encoding/json/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseReportingHourKeyAcceptsOnlyClosedCanonicalUTCHours(t *testing.T) {
	now := time.Date(2026, 7, 29, 14, 37, 0, 0, time.UTC)
	got, err := ParseReportingHourKey("2026-07-29-13", now)
	require.NoError(t, err)

	assert.Equal(t, time.Date(2026, 7, 29, 13, 0, 0, 0, time.UTC), got)

	invalid := []string{
		"",
		"2026-7-29-13",
		"2026-07-29-3",
		"2026-02-30-13",
		"2026-07-29T13",
		"2026-07-29-13Z",
		"2026-07-29-14",
		"2026-07-30-00",
	}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			_, parseErr := ParseReportingHourKey(value, now)
			assert.Error(t, parseErr)
		})
	}
}

func TestParseReportingDateAcceptsOnlyCanonicalUTCDates(t *testing.T) {
	got, err := ParseReportingDate("2026-07-29")
	require.NoError(t, err)

	assert.Equal(t, time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), got)

	invalid := []string{
		"",
		"2026-7-29",
		"2026-07-3",
		"2026-02-30",
		"2026-07-29Z",
		"2026-07-29T00:00:00Z",
	}
	for _, value := range invalid {
		t.Run(value, func(t *testing.T) {
			_, parseErr := ParseReportingDate(value)
			assert.Error(t, parseErr)
		})
	}
}

func TestFinalizeReportingHourCanonicalizesOrderingAndIgnoresInputDigest(t *testing.T) {
	hour := reportingHourFixture("2026-07-29-13")
	reversed := hour
	reversed.Digest = "sha256:stale-derived-field"
	slices.Reverse(reversed.Activity.Buckets)
	slices.Reverse(reversed.Activity.ByModel)
	slices.Reverse(reversed.Activity.ByAgent)
	slices.Reverse(reversed.Activity.ByProject)
	slices.Reverse(reversed.Usage.ByModel)
	slices.Reverse(reversed.Usage.ByAgent)
	slices.Reverse(reversed.Usage.ByProject)

	finalized, canonical, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	reversedFinalized, reversedCanonical, err := FinalizeReportingHour(reversed)
	require.NoError(t, err)

	assert.Equal(t, finalized, reversedFinalized)
	assert.Equal(t, canonical, reversedCanonical)
	assert.Regexp(t, `^sha256:[0-9a-f]{64}$`, finalized.Digest)
	assert.Equal(t, []string{"agent-a", "agent-z"}, []string{
		finalized.Activity.ByAgent[0].Key,
		finalized.Activity.ByAgent[1].Key,
	})
	assert.Equal(t, []string{"model-a", "model-z"}, []string{
		finalized.Usage.ByModel[0].Key,
		finalized.Usage.ByModel[1].Key,
	})

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(canonical, &decoded))
	assert.Equal(t, finalized.Digest, decoded["digest"])
}

func TestFinalizeReportingHourDigestIncludesPollTime(t *testing.T) {
	hour := quietReportingHourFixture("2026-07-28-00")
	hour.SchemaVersion = ReportingAccountSchemaVersion
	hour.BucketSeconds = 300
	hour.Joint = &ReportingJoint{}
	hour.PolledAt = "2026-07-29T01:00:00.000000Z"
	first, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	hour.PolledAt = "2026-07-29T02:00:00.000000Z"
	second, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.NotEqual(t, first.Digest, second.Digest)
}

func TestFinalizeReportingHourDigestVector(t *testing.T) {
	hour := quietReportingHourFixture("2026-07-28-00")
	hour.Digest = "sha256:stale-derived-field"

	finalized, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.Equal(t, "sha256:fc06eb3fbe7e2bab1434f2147891cf3b900d3d9da5ec0c9637822f5ae71bac73", finalized.Digest)

	hour.Digest = "sha256:different-stale-derived-field"
	repeated, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.Equal(t, finalized.Digest, repeated.Digest)
}

func TestFinalizeReportingDayGivesCompletedEmptyDateCanonicalDigest(t *testing.T) {
	hours := make([]ReportingHour, 24)
	for i := range hours {
		hours[i] = quietReportingHourFixture(
			"2026-07-28-" + time.Date(0, 1, 1, i, 0, 0, 0, time.UTC).Format("15"),
		)
	}
	finalized, canonical, err := FinalizeReportingDay(ReportingDay{
		SchemaVersion: ReportingSchemaVersion,
		Date:          "2026-07-28", Complete: true, HasData: true,
		Digest: "sha256:stale-derived-field", Hours: hours,
	})
	require.NoError(t, err)
	assert.False(t, finalized.HasData)
	assert.Equal(t, "sha256:308989b5c0df16c9d2d06fd050f3268632327d9faf9088f6dfb85ad9b221fc4c", finalized.Digest)
	require.Len(t, finalized.Hours, 24)
	assert.Equal(t, "sha256:fc06eb3fbe7e2bab1434f2147891cf3b900d3d9da5ec0c9637822f5ae71bac73", finalized.Hours[0].Digest)
	assert.Contains(t, string(canonical), `"has_data":false`)
}

func reportingHourFixture(period string) ReportingHour {
	hourStart, err := time.Parse("2006-01-02-15", period)
	if err != nil {
		panic(err)
	}
	buckets := make([]ReportingActivityBucket, 12)
	for i := range buckets {
		buckets[i].Start = hourStart.Add(time.Duration(i) * 5 * time.Minute).
			Format(time.RFC3339)
	}
	return ReportingHour{
		SchemaVersion: ReportingSchemaVersion,
		Period:        period,
		HasData:       true,
		Activity: ReportingActivity{
			Buckets: buckets,
			ByModel: []ReportingActivityBreakdown{
				{Key: "model-z"},
				{Key: "model-a"},
			},
			ByAgent: []ReportingActivityBreakdown{
				{Key: "agent-z"},
				{Key: "agent-a"},
			},
			ByProject: []ReportingActivityProjectBreakdown{
				{Project: "project-z", ProjectKey: "/project-z"},
				{Project: "project-a", ProjectKey: "/project-a"},
			},
		},
		Usage: ReportingUsage{
			ByModel: []ReportingUsageBreakdown{
				{Key: "model-z"},
				{Key: "model-a"},
			},
			ByAgent: []ReportingUsageBreakdown{
				{Key: "agent-z"},
				{Key: "agent-a"},
			},
			ByProject: []ReportingUsageProjectBreakdown{
				{Project: "project-z", ProjectKey: "/project-z"},
				{Project: "project-a", ProjectKey: "/project-a"},
			},
		},
	}
}

func quietReportingHourFixture(period string) ReportingHour {
	hourStart, err := time.Parse("2006-01-02-15", period)
	if err != nil {
		panic(err)
	}
	buckets := make([]ReportingActivityBucket, 12)
	for i := range buckets {
		buckets[i].Start = hourStart.Add(time.Duration(i) * 5 * time.Minute).
			Format(time.RFC3339)
	}
	return ReportingHour{
		SchemaVersion: ReportingSchemaVersion,
		Period:        period,
		Activity: ReportingActivity{
			Buckets: buckets,
		},
	}
}

func TestReportingCursorEventsSortByConversation(t *testing.T) {
	hour := quietReportingHourFixture("2026-07-29-13")
	hour.SchemaVersion = ReportingCursorSchemaVersion
	hour.BucketSeconds = 300
	hour.Joint = &ReportingJoint{}
	hour.CursorEvents = []ReportingCursorEvent{
		{Key: "z", ConversationID: "a"},
		{Key: "a", ConversationID: "b"},
		{Key: "a", ConversationID: "a"},
	}
	hour.CursorPolls = []ReportingCursorPoll{{Account: "12", PolledAt: "first"}}
	first, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.Equal(t, []ReportingCursorEvent{{Key: "a", ConversationID: "a"}, {Key: "a", ConversationID: "b"}, {Key: "z", ConversationID: "a"}}, first.CursorEvents)
	hour.CursorEvents = slices.Clone(hour.CursorEvents)
	slices.Reverse(hour.CursorEvents)
	reordered, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.Equal(t, first.Digest, reordered.Digest)
	hour.CursorEvents[0].OutputTokens++
	changed, _, err := FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.NotEqual(t, first.Digest, changed.Digest)
	hour.CursorEvents[0].OutputTokens--
	hour.CursorPolls = []ReportingCursorPoll{{Account: "12", PolledAt: "later"}}
	changed, _, err = FinalizeReportingHour(hour)
	require.NoError(t, err)
	assert.NotEqual(t, first.Digest, changed.Digest)
}

func TestReportingStartFolderCanonicalProject(t *testing.T) {
	entry := ProjectMapEntry{DisplayLabel: "example", Resolution: ProjectResolutionUnknown}
	got, err := MarshalCanonical(entry)
	require.NoError(t, err)
	assert.Equal(t, `{"display_label":"example","resolution":"unknown"}`, string(got))
	entry.StartFolderOnly = true
	got, err = MarshalCanonical(entry)
	require.NoError(t, err)
	assert.Equal(t, `{"display_label":"example","resolution":"unknown","start_folder_only":true}`, string(got))
}

func TestReportingStartFolderValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		schema  int
		machine bool
		folders []string
		message string
	}{
		{"schema", 8, true, []string{"/home/example"}, "requires --schema-version 9 or 10 and --by-machine"},
		{"machine", 9, false, []string{"/home/example"}, "requires --schema-version 9 or 10 and --by-machine"},
		{"empty", 9, true, []string{""}, "non-empty UTF-8 path"},
		{"invalid", 9, true, []string{string([]byte{0xff})}, "non-empty UTF-8 path"},
		{"valid", 9, true, []string{"/home/example"}, ""},
		{"session", 10, true, []string{"/home/example"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateReportingStartFolders(tc.schema, tc.machine, tc.folders)
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.message)
			}
		})
	}
}
