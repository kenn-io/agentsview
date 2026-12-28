package db

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/friction"
)

// TestFrictionDayBounds builds each zone from one explicit transition, so the
// expectations do not change with the host's or Go's tzdata release. tzdata
// releases rewrite future rules: Cuba falls back on November 1, 2026 in
// tzdata 2026c but stays on daylight time through that winter in 2026f.
func TestFrictionDayBounds(t *testing.T) {
	// zone returns a location at offset from until the instant at, then at offset to.
	zone := func(t *testing.T, at string, from, to time.Duration) *time.Location {
		t.Helper()
		when, err := time.Parse(time.RFC3339, at)
		require.NoError(t, err)
		data := append([]byte("TZif"), make([]byte, 16)...) // version 1, reserved
		// Counts: UT indicators, standard/wall indicators, leap seconds,
		// transitions, local time types, abbreviation bytes.
		for _, n := range []uint32{0, 0, 0, 1, 2, 4} {
			data = binary.BigEndian.AppendUint32(data, n)
		}
		data = binary.BigEndian.AppendUint32(data, uint32(int32(when.Unix())))
		data = append(data, 1) // the transition switches to type 1
		for _, offset := range []time.Duration{from, to} {
			data = binary.BigEndian.AppendUint32(data, uint32(int32(offset/time.Second)))
			data = append(data, 0, 0) // not DST, abbreviation at index 0
		}
		data = append(data, "TST\x00"...)
		loc, err := time.LoadLocationFromTZData("Test", data)
		require.NoError(t, err)
		return loc
	}
	// Midnight on September 6 is skipped: 24:00 at -04 becomes 01:00 at -03.
	springForward := zone(t, "2026-09-06T04:00:00Z", -4*time.Hour, -3*time.Hour)
	// Midnight on November 1 repeats: 01:00 at -04 becomes 00:00 at -05.
	fallBack := zone(t, "2026-11-01T05:00:00Z", -4*time.Hour, -5*time.Hour)
	// December 30 never happens: 24:00 on December 29 at -10 becomes
	// 00:00 on December 31 at +14.
	dateLineJump := zone(t, "2011-12-30T10:00:00Z", -10*time.Hour, 14*time.Hour)
	for _, tt := range []struct {
		name, date, start, end string
		loc                    *time.Location
	}{
		{"next midnight skipped", "2026-09-05", "2026-09-05T04:00:00Z", "2026-09-06T04:00:00Z", springForward},
		{"own midnight skipped", "2026-09-06", "2026-09-06T04:00:00Z", "2026-09-07T03:00:00Z", springForward},
		{"own midnight repeated", "2026-11-01", "2026-11-01T04:00:00Z", "2026-11-02T05:00:00Z", fallBack},
		{"date skipped", "2011-12-30", "2011-12-30T10:00:00Z", "2011-12-30T10:00:00Z", dateLineJump},
	} {
		t.Run(tt.name, func(t *testing.T) {
			start, end, err := FrictionDayBounds(tt.date, tt.loc)
			require.NoError(t, err)
			assert.Equal(t, tt.start, start.UTC().Format(time.RFC3339))
			assert.Equal(t, tt.end, end.UTC().Format(time.RFC3339))
		})
	}
}

func replaceSessionFriction(
	ctx context.Context, d *DB, sessionID string,
	findings []FrictionFinding, rulesVersion, hash string,
) error {
	return d.UpdateSessionSignals(ctx, sessionID, SessionSignalUpdate{
		Friction: &SessionFrictionUpdate{
			Findings: findings, RulesVersion: rulesVersion, Hash: hash,
		},
	})
}

func assertFrictionRulesVersion(t *testing.T, d *DB, sessionID, want string) {
	t.Helper()
	session, err := d.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, want, session.FrictionRulesVersion)
}

func TestReplaceSessionMessagesRevokesFrictionVersion(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "s1", "proj")
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "first"},
	}))
	_, err := d.Writer().Exec(ctx,
		`UPDATE sessions SET friction_rules_version = 'friction-v1',
		 friction_hash = 'h' WHERE id = 's1'`)
	require.NoError(t, err)

	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "changed"},
	}))

	var version string
	require.NoError(t, d.Reader().QueryRow(ctx,
		"SELECT friction_rules_version FROM sessions WHERE id = 's1'",
	).Scan(&version))
	assert.Empty(t, version, "a transcript change must force a friction recompute")
}

func frictionFixture(sessionID string) []FrictionFinding {
	ord, call := 3, 0
	at := time.Date(2026, 9, 16, 1, 35, 0, 120000000, time.UTC)
	findings := []FrictionFinding{
		{
			SessionID: sessionID, Kind: "correction",
			Detector: "correction.coding", MessageOrdinal: &ord,
			Text: "no, use the other config file", OccurredAt: &at,
			Title:       "[friction/correction] " + sessionID + ": no, use the other config file",
			Fingerprint: "fl1:aa", Seq: 0,
		},
		{
			SessionID: sessionID, Kind: "error", Detector: "error",
			MessageOrdinal: &ord, CallIndex: &call, ToolName: "Bash",
			Text:  `{"error":"boom","success":false}`,
			Title: "[friction/error] Bash: boom", Fingerprint: "fl1:bb",
			Seq: 1,
		},
		{
			SessionID: sessionID, Kind: "pattern",
			Detector:    "pattern.iteration_runaway",
			Label:       "iteration_runaway",
			Text:        "iteration runaway: 150 tool calls with no intervening user message",
			Evidence:    "150 tool calls without a user message 09:00-09:40",
			Title:       "[friction/pattern] " + sessionID + ": iteration runaway",
			Fingerprint: "fl1:cc", Seq: 2,
		},
	}
	return findings
}

func TestFrictionHash(t *testing.T) {
	findings := frictionFixture("s1")
	base := FrictionHash(findings, friction.RulesVersion)
	require.Len(t, base, 64)
	tests := []struct {
		name   string
		mutate func(f []FrictionFinding) ([]FrictionFinding, string)
	}{
		{"text", func(f []FrictionFinding) ([]FrictionFinding, string) {
			f[0].Text += "!"
			return f, friction.RulesVersion
		}},
		{"ordinal nil vs zero", func(f []FrictionFinding) ([]FrictionFinding, string) {
			zero := 0
			f[2].MessageOrdinal = &zero
			return f, friction.RulesVersion
		}},
		{"order", func(f []FrictionFinding) ([]FrictionFinding, string) {
			f[0], f[1] = f[1], f[0]
			return f, friction.RulesVersion
		}},
		{"rules version", func(f []FrictionFinding) ([]FrictionFinding, string) {
			return f, friction.RulesVersion + "-next"
		}},
		{"field boundary", func(f []FrictionFinding) ([]FrictionFinding, string) {
			f[1].ToolName, f[1].Label = "Bas", "h"
			return f, friction.RulesVersion
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, rv := tt.mutate(frictionFixture("s1"))
			assert.NotEqual(t, base, FrictionHash(f, rv))
		})
	}
	t.Run("session id and row rules version ignored", func(t *testing.T) {
		f := frictionFixture("other")
		for i := range f {
			f[i].Title = findings[i].Title
			f[i].RulesVersion = "anything"
		}
		assert.Equal(t, base, FrictionHash(f, friction.RulesVersion))
	})
}

func TestFrictionHashEncoding(t *testing.T) {
	t.Parallel()
	findings := []FrictionFinding{{
		Kind: "error", Detector: "error", MessageOrdinal: new(0),
		ToolName: "Bash", Text: "é:bad", Title: "failure", Fingerprint: "fl1:x",
		OccurredAt: new(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)),
	}}
	// Fixed digests of the length-prefixed UTF-8 fields. Encoding changes would
	// otherwise make unchanged findings trigger another mirror push.
	assert.Equal(t, "ac8a122b3470eb85ca9ad372af8e804b76a25f2779b9ea9a8ea95d047e58604f",
		FrictionHash(findings, "rules-a"))
}

func TestUpsertSessionHierarchyChangeInvalidatesFriction(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	session := Session{
		ID: "child", Project: "proj", Machine: "local", Agent: "claude",
	}
	require.NoError(t, d.UpsertSession(ctx, session))
	require.NoError(t, replaceSessionFriction(ctx, d, session.ID, nil,
		friction.RulesVersion,
		FrictionHash(nil, friction.RulesVersion)))

	parent := "parent"
	session.ParentSessionID = &parent
	session.RelationshipType = "subagent"
	require.NoError(t, d.UpsertSession(ctx, session))
	stored, err := d.GetSessionFull(ctx, session.ID)
	require.NoError(t, err)
	assert.Equal(t, parent, *stored.ParentSessionID)
	assert.Equal(t, "subagent", stored.RelationshipType)
	assert.Empty(t, stored.FrictionRulesVersion,
		"a hierarchy change must queue friction recomputation")
}

func TestOrphanCopyFromArchiveWithoutFrictionTables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	srcPath := filepath.Join(dir, "old.db")
	src, err := Open(ctx, srcPath)
	require.NoError(t, err)
	insertSession(t, src, "s1", "proj")
	insertMessages(t, src, userMsg("s1", 0, "hello"))
	require.NoError(t, src.Close())
	execRawSQLite(t, srcPath, "DROP TABLE friction_findings")
	execRawSQLite(t, srcPath, "DROP INDEX idx_sessions_friction_rules_version")
	for _, c := range []string{"friction_count", "friction_rules_version", "friction_hash"} {
		execRawSQLite(t, srcPath, "ALTER TABLE sessions DROP COLUMN "+c)
	}

	dst, err := Open(ctx, filepath.Join(dir, "new.db"))
	require.NoError(t, err)
	defer dst.Close()
	count, err := dst.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	s, err := dst.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, s.FrictionRulesVersion, "an old source leaves the session stale for backfill")
}

// A background review can stamp a session current before a deferred signal
// recompute changes its context pressure, which friction review reads.
func TestSignalUpdateChangingPressureLeavesFrictionStale(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "s1", "proj")
	low, high := 0.4, 0.97
	require.NoError(t, d.UpdateSessionSignals(ctx, "s1", SessionSignalUpdate{
		ContextPressureMax: &low,
		Friction:           &SessionFrictionUpdate{RulesVersion: friction.RulesVersion, Hash: "reviewed"},
	}))
	assertFrictionRulesVersion(t, d, "s1", friction.RulesVersion)

	require.NoError(t, d.UpdateSessionSignals(ctx, "s1", SessionSignalUpdate{ContextPressureMax: &low}))
	assertFrictionRulesVersion(t, d, "s1", friction.RulesVersion)

	require.NoError(t, d.UpdateSessionSignals(ctx, "s1", SessionSignalUpdate{ContextPressureMax: &high}))
	assertFrictionRulesVersion(t, d, "s1", "")
}

// A launcher-supplied parent makes a session a subagent, which friction
// review reads, so setting or clearing it sends the session back for review.
func TestSessionExternalParentInvalidatesFriction(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "manager", "proj")
	insertSession(t, d, "worker", "proj")
	reviewed := func() {
		t.Helper()
		require.NoError(t, replaceSessionFriction(ctx, d, "worker", nil,
			friction.RulesVersion, FrictionHash(nil, friction.RulesVersion)))
		assertFrictionRulesVersion(t, d, "worker", friction.RulesVersion)
	}

	reviewed()
	link, err := d.SetSessionExternalParent(ctx, "worker", "manager")
	require.NoError(t, err)
	require.True(t, link.Changed)
	assertFrictionRulesVersion(t, d, "worker", "")

	reviewed()
	link, err = d.ClearSessionExternalParent(ctx, "worker")
	require.NoError(t, err)
	require.True(t, link.Changed)
	assertFrictionRulesVersion(t, d, "worker", "")
}
