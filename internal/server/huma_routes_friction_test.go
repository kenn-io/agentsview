package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/server"
)

// Wire mirrors used only to decode responses in tests.
type testFrictionSignal struct {
	Kind           string `json:"kind"`
	SubjectID      string `json:"subject_id"`
	SubjectKind    string `json:"subject_kind"`
	Fingerprint    string `json:"fingerprint"`
	Title          string `json:"title"`
	MessageOrdinal *int   `json:"message_ordinal"`
	SessionURL     string `json:"session_url"`
}

type testFrictionDigest struct {
	Date            string   `json:"date"`
	Revision        int      `json:"revision"`
	WebURL          string   `json:"web_url"`
	SessionsSkipped []string `json:"sessions_skipped"`
	Summary         struct {
		SessionsSkipped int                 `json:"sessions_skipped"`
		SchemaVersion   int                 `json:"schema_version"`
		Corrections     int                 `json:"corrections"`
		P0Alerts        map[string][]string `json:"p0_alerts"`
	} `json:"summary"`
	Signals     []testFrictionSignal       `json:"signals"`
	Diagnostics []friction.DiagnosticGroup `json:"diagnostics"`
	P0Alerts    []struct {
		Tool       string   `json:"tool"`
		SubjectIDs []string `json:"subject_ids"`
	} `json:"p0_alerts"`
	Patterns []struct {
		Fingerprint string `json:"fingerprint"`
	} `json:"patterns"`
	Sessions map[string]struct {
		Agent        string `json:"agent"`
		Project      string `json:"project"`
		DisplayName  string `json:"display_name"`
		FirstMessage string `json:"first_message"`
	} `json:"sessions"`
}

func frictionTestSnapshot(date string) review.Snapshot {
	return review.Snapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: date,
		Signals: []friction.Signal{{
			Kind: friction.KindCorrection, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
			Detector: "correction.coding", Text: "no, use the other flag", Ordinal: new(4),
		}, {
			Kind: friction.KindError, SubjectID: "run-7:ci_check", SubjectKind: friction.SubjectDiagnostic,
			Detector: "error", ToolName: "ci_check", Text: "run-7:ci_check: nightly check failed",
		}},
		P0Alerts:        map[string][]string{"bash": {"claude:s3", "claude:s1", "claude:s2"}},
		SessionsScanned: 1,
		SessionsSkipped: []string{"claude:long"},
	}
}

func seedFrictionDigest(t *testing.T, d *archivedb.DB, date string) {
	t.Helper()
	snap := frictionTestSnapshot(date)
	for _, skippedID := range snap.SessionsSkipped {
		if existing, err := d.GetSessionFull(t.Context(), skippedID); err == nil && existing == nil {
			dbtest.SeedSession(t, d, skippedID, "proj")
		}
	}
	snapJSON, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	summary := friction.RenderSummaryJSON(snap.DigestSnapshot)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1,
		SessionsScanned: 1, SnapshotJSON: snapJSON, SummaryJSON: summary,
		Markdown: md, MarkdownSHA256: "sha", RunID: "run",
	}, []frictiondb.FrictionDigestSubject{{SubjectID: "claude:s1", Date: date, SubjectKind: "session"}},
		frictionTestPatterns(snap.Signals, date)))
}

// frictionTestPatterns records each digest signal's pattern plus one pattern
// from another digest, so reads can tell the two apart.
func frictionTestPatterns(sigs []friction.Signal, date string) []frictiondb.FrictionPatternUpdate {
	out := []frictiondb.FrictionPatternUpdate{{
		Fingerprint: "fl1:" + strings.Repeat("0", 64), Kind: "error", Title: "elsewhere",
		Date: date, SubjectID: "claude:other", Occurrences: 9,
	}}
	for _, sig := range sigs {
		out = append(out, frictiondb.FrictionPatternUpdate{
			Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
			Date: date, SubjectID: sig.SubjectID, Ordinal: sig.Ordinal, Occurrences: 1,
		})
	}
	return out
}

func TestFrictionDigestRoutes(t *testing.T) {
	// public_url is an origin; links add the --base-path prefix.
	te := setupWithServerOpts(t, []server.Option{server.WithBasePath("/base")},
		withPublicURL("https://av.example.test"))
	seedFrictionDigest(t, te.db, "2026-09-14")

	t.Run("list", func(t *testing.T) {
		w := te.get(t, "/base/api/v1/friction/digests?from=2026-09-01&to=2026-09-30")
		assertStatus(t, w, http.StatusOK)
		got := decode[struct {
			Digests []struct {
				Date     string `json:"date"`
				Revision int    `json:"revision"`
			} `json:"digests"`
		}](t, w)
		require.Len(t, got.Digests, 1)
		assert.Equal(t, "2026-09-14", got.Digests[0].Date)
	})
	t.Run("detail", func(t *testing.T) {
		w := te.get(t, "/base/api/v1/friction/digests/2026-09-14")
		assertStatus(t, w, http.StatusOK)
		got := decode[testFrictionDigest](t, w)
		assert.NotNil(t, got.Diagnostics)
		assert.Empty(t, got.Diagnostics)
		assert.Equal(t, "https://av.example.test/base/friction?date=2026-09-14", got.WebURL)
		assert.Equal(t, friction.SummarySchemaVersion, got.Summary.SchemaVersion)
		assert.Equal(t, 1, got.Summary.Corrections)
		require.Len(t, got.Signals, 2)
		assert.Equal(t, "claude:s1", got.Signals[0].SubjectID)
		assert.Equal(t, "session", got.Signals[0].SubjectKind)
		assert.True(t, strings.HasPrefix(got.Signals[0].Fingerprint, "fl1:"))
		assert.Equal(t, "https://av.example.test/base/sessions/claude/s1?msg=4", got.Signals[0].SessionURL)
		assert.Equal(t, "diagnostic", got.Signals[1].SubjectKind)
		assert.Empty(t, got.Signals[1].SessionURL, "diagnostic identities are not sessions")
		require.Len(t, got.P0Alerts, 1)
		assert.Equal(t, "bash", got.P0Alerts[0].Tool)
		assert.Equal(t, []string{"claude:s1", "claude:s2", "claude:s3"}, got.P0Alerts[0].SubjectIDs)
		fingerprints := []string{}
		for _, p := range got.Patterns {
			fingerprints = append(fingerprints, p.Fingerprint)
		}
		assert.ElementsMatch(t, []string{got.Signals[0].Fingerprint, got.Signals[1].Fingerprint}, fingerprints,
			"only this digest's patterns")
	})
	t.Run("grouped_diagnostics", func(t *testing.T) {
		date := "2026-09-13"
		snap := review.Snapshot{Date: date, Signals: []friction.Signal{
			{Kind: friction.KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: friction.SubjectDiagnostic, Label: "worker", Text: "launch failed"},
			{Kind: friction.KindDiagnostic, SubjectID: "diagnostic:2", SubjectKind: friction.SubjectDiagnostic, Label: "worker", Text: "launch failed"},
		}}
		raw, err := review.EncodeSnapshot(snap)
		require.NoError(t, err)
		require.NoError(t, te.db.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Now().UTC(), Revision: 1, SnapshotJSON: raw,
			SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot), Markdown: friction.RenderMarkdown(snap.DigestSnapshot),
			MarkdownSHA256: "sha", RunID: "run",
		}, nil, nil))
		w := te.get(t, "/base/api/v1/friction/digests/2026-09-13")
		assertStatus(t, w, http.StatusOK)
		got := decode[testFrictionDigest](t, w)
		assert.Equal(t, []friction.DiagnosticGroup{{Source: "worker", Message: "launch failed", Count: 2}}, got.Diagnostics)
	})
	t.Run("names_archived_sessions", func(t *testing.T) {
		dbtest.SeedSession(t, te.db, "claude:s1", "project-a", func(s *db.Session) {
			s.Agent = "claude"
			s.FirstMessage = dbtest.Ptr("Fix the flaky login test " + strings.Repeat("x", 400))
		})
		dbtest.SeedSession(t, te.db, "claude:long", "project-c", func(s *db.Session) { s.Agent = "claude" })
		dbtest.SeedSession(t, te.db, "claude:s2", "project-b", func(s *db.Session) { s.Agent = "claude" })
		require.NoError(t, te.db.RenameSession(t.Context(), "claude:s2", dbtest.Ptr("Renamed session")))
		got := decode[testFrictionDigest](t, te.get(t, "/base/api/v1/friction/digests/2026-09-14"))
		assert.Equal(t, []string{"claude:long"}, got.SessionsSkipped)
		assert.Equal(t, 1, got.Summary.SessionsSkipped)
		assert.Equal(t, "project-c", got.Sessions["claude:long"].Project)
		require.Contains(t, got.Sessions, "claude:s1")
		assert.Equal(t, "project-a", got.Sessions["claude:s1"].Project)
		assert.True(t, strings.HasPrefix(got.Sessions["claude:s1"].FirstMessage, "Fix the flaky login test"))
		assert.LessOrEqual(t, len(got.Sessions["claude:s1"].FirstMessage), 300)
		assert.Equal(t, "Renamed session", got.Sessions["claude:s2"].DisplayName, "P0 alert subjects are named too")
		assert.NotContains(t, got.Sessions, "claude:s3", "a session missing from the archive is left out")
		assert.NotContains(t, got.Sessions, "run-7:ci_check", "diagnostic identities are not sessions")
	})
	t.Run("markdown", func(t *testing.T) {
		w := te.get(t, "/base/api/v1/friction/digests/2026-09-14/md")
		assertStatus(t, w, http.StatusOK)
		assert.Contains(t, w.Header().Get("Content-Type"), "text/markdown")
		assert.True(t, strings.HasPrefix(w.Body.String(), "---\n"))
		assert.Contains(t, w.Body.String(), "# Friction Log — 2026-09-14")
	})
	t.Run("missing_is_404", func(t *testing.T) {
		assertStatus(t, te.get(t, "/base/api/v1/friction/digests/2026-01-01"), http.StatusNotFound)
		assertStatus(t, te.get(t, "/base/api/v1/friction/digests/2026-01-01/md"), http.StatusNotFound)
	})
	t.Run("bad_date_is_400", func(t *testing.T) {
		assertStatus(t, te.get(t, "/base/api/v1/friction/digests/yesterday"), http.StatusBadRequest)
		assertStatus(t, te.get(t, "/base/api/v1/friction/digests?from=2026-09-30&to=2026-09-01"), http.StatusBadRequest)
	})
	t.Run("corrupt_summary_is_500", func(t *testing.T) {
		require.NoError(t, te.db.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
			Date: "2026-09-10", Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Now().UTC(), Revision: 1, SnapshotJSON: []byte("{}"),
			SummaryJSON: []byte("not json"), Markdown: []byte("x"), MarkdownSHA256: "x", RunID: "r",
		}, nil, nil))
		w := te.get(t, "/base/api/v1/friction/digests/2026-09-10")
		assertStatus(t, w, http.StatusInternalServerError)
		assertBodyContains(t, w, "internal error")
	})
}

func TestFrictionListRoutes(t *testing.T) {
	te := setup(t)
	require.NoError(t, te.db.UpsertSession(t.Context(), db.Session{ID: "claude:s1", Project: "p", Machine: "m", Agent: "claude", MessageCount: 1}))
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "claude:s1", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: friction.RulesVersion, Hash: "h", Findings: []db.FrictionFinding{
		{SessionID: "claude:s1", Kind: "error", Detector: "error", ToolName: "Bash", Title: "t1", Fingerprint: "fl1:x", Seq: 0, RulesVersion: friction.RulesVersion},
		{SessionID: "claude:s1", Kind: "workaround", Detector: "workaround", Label: "for now", Title: "t2", Fingerprint: "fl1:y", Seq: 1, RulesVersion: friction.RulesVersion},
		{SessionID: "claude:s1", Kind: "frustration", Detector: "frustration", Text: "why is this still broken", Title: "t3", Fingerprint: "fl1:z", Seq: 2, RulesVersion: friction.RulesVersion},
	}}}))
	seedFrictionDigest(t, te.db, "2026-09-14")

	tests := []struct {
		name   string
		path   string
		status int
		count  int
		next   string
	}{
		{"findings_all", "/api/v1/friction/findings", http.StatusOK, 3, ""},
		{"findings_kind", "/api/v1/friction/findings?kind=error", http.StatusOK, 1, ""},
		{"findings_kind_frustration", "/api/v1/friction/findings?kind=frustration", http.StatusOK, 1, ""},
		{"findings_kind_interruption", "/api/v1/friction/findings?kind=interruption", http.StatusOK, 0, ""},
		{"findings_session_and_date", "/api/v1/friction/findings?session_id=claude:s1&date=2026-09-14", http.StatusOK, 3, ""},
		{"findings_page", "/api/v1/friction/findings?limit=1", http.StatusOK, 1, "1"},
		{"findings_bad_kind", "/api/v1/friction/findings?kind=nope", http.StatusBadRequest, 0, ""},
		{"bad_cursor_is_400", "/api/v1/friction/findings?cursor=abc", http.StatusBadRequest, 0, ""},
		{"limit_over_max_is_400", "/api/v1/friction/findings?limit=5000", http.StatusBadRequest, 0, ""},
		{"patterns_all", "/api/v1/friction/patterns", http.StatusOK, 3, ""},
		{"patterns_bad_since", "/api/v1/friction/patterns?since=last-week", http.StatusBadRequest, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.get(t, tt.path)
			assertStatus(t, w, tt.status)
			if tt.status != http.StatusOK {
				return
			}
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			key := "findings"
			if strings.Contains(tt.path, "patterns") {
				key = "patterns"
			}
			items, ok := body[key].([]any)
			require.True(t, ok, "%s must be a non-null array", key)
			assert.Len(t, items, tt.count)
			assert.Equal(t, tt.next, body["next_cursor"])
		})
	}
}

func TestFrictionRoutesMaskSecrets(t *testing.T) {
	te := setup(t)
	const date = "2026-09-14"
	text := "denied for " + exportFakeAWSKey
	snap := review.Snapshot{Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: date, Signals: []friction.Signal{{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: text, Evidence: text, Ordinal: new(0),
	}, {
		Kind: friction.KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: friction.SubjectDiagnostic,
		Label: "worker", Text: text,
	}}}
	raw, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, te.db.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion, Revision: 1, SnapshotJSON: raw,
		// Saved before rendering masked secrets.
		SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot), Markdown: []byte("- " + text + "\n- " + text + "\n"),
		MarkdownSHA256: "stored", RunID: "run",
	}, nil, frictionTestPatterns(snap.Signals, date)))
	dbtest.SeedSession(t, te.db, "claude:s1", "project-a", func(s *db.Session) { s.FirstMessage = &text })
	require.NoError(t, te.db.RenameSession(t.Context(), "claude:s1", &text))
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "claude:s1", Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{{SessionID: "claude:s1", ToolName: "Bash", Category: "Bash"}},
	}}))
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "claude:s1", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion, Hash: "h", Findings: []db.FrictionFinding{{
			SessionID: "claude:s1", Kind: "error", Detector: "error", ToolName: "Bash", Fingerprint: "fl1:x",
			MessageOrdinal: new(0), CallIndex: new(0),
			Text: text, Evidence: text, Title: text, RulesVersion: friction.RulesVersion,
		}},
	}}))

	for path, places := range map[string]int{
		"digests/" + date:         8, // error text, evidence, title, and pattern; session name and preview; diagnostic, twice
		"digests/" + date + "/md": 2, "findings": 3, "groups": 1, "patterns": 1,
	} {
		w := te.get(t, "/api/v1/friction/"+path)
		assertStatus(t, w, http.StatusOK)
		assert.NotContains(t, w.Body.String(), exportFakeAWSKey, path)
		assert.Equal(t, places, strings.Count(w.Body.String(), "AKIA…PLJM"), path)
	}
	digest := decode[struct {
		MarkdownSHA256 string `json:"markdown_sha256"`
	}](t, te.get(t, "/api/v1/friction/digests/"+date))
	md := te.get(t, "/api/v1/friction/digests/"+date+"/md").Body.Bytes()
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(md)), digest.MarkdownSHA256)
}

func TestFrictionRoutesMaskSecretStraddlingTitleCut(t *testing.T) {
	t.Parallel()
	te := setup(t)
	const date = "2026-09-15"
	// Place the secret right across the 80-rune title cut so redacting after
	// Signal.Title() would leave the truncated prefix unmasked.
	longText := strings.Repeat("x", 70) + " " + exportFakeAWSKey + " failed"
	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s-cut", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: longText, Label: "lbl " + exportFakeAWSKey, Ordinal: new(0),
	}
	snap := review.Snapshot{
		Date: date, SessionsScanned: 1, Signals: []friction.Signal{sig},
	}
	raw, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, te.db.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion, Revision: 1, SnapshotJSON: raw,
		SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot), Markdown: friction.RenderMarkdown(snap.DigestSnapshot),
		MarkdownSHA256: "stored", RunID: "run",
	}, nil, frictionTestPatterns(snap.Signals, date)))
	dbtest.SeedSession(t, te.db, "claude:s-cut", "project-a")
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "claude:s-cut", Ordinal: 0, Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{{SessionID: "claude:s-cut", ToolName: "Bash", Category: "Bash", CallIndex: 0}},
	}}))
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "claude:s-cut", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion, Hash: "h-cut", Findings: []db.FrictionFinding{{
			SessionID: "claude:s-cut", Kind: "error", Detector: "error", ToolName: "Bash",
			Fingerprint: sig.Fingerprint(), MessageOrdinal: new(0), CallIndex: new(0),
			Text: longText, Label: sig.Label, Title: sig.Title(), RulesVersion: friction.RulesVersion,
		}},
	}}))

	// Only 9 runes of the key fit before the 80-rune title cut (70 x's + 1 space + 9),
	// so assert against the 8-rune prefix that actually fits before truncation.
	for _, path := range []string{"digests/" + date, "findings", "patterns", "groups"} {
		w := te.get(t, "/api/v1/friction/"+path)
		assertStatus(t, w, http.StatusOK)
		assert.NotContains(t, w.Body.String(), exportFakeAWSKey, path)
		assert.NotContains(t, w.Body.String(), exportFakeAWSKey[:8], path+" leaked truncated key prefix")
		assert.Contains(t, w.Body.String(), "AKIA…PLJM", path)
	}

	// Build a fresh digest via review.Runner for a second session with distinct
	// error text (so it gets its own pattern row and does not overwrite
	// claude:s-cut's pre-v12 pattern) and then replace its source findings:
	// the stored pattern title must remain masked with no raw secret prefix.
	const date2 = "2026-09-16"
	longText2 := strings.Repeat("z", 70) + " " + exportFakeAWSKey + " timeout"
	sig2 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s-cut-2", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: longText2, Label: "lbl " + exportFakeAWSKey, Ordinal: new(0),
	}
	dbtest.SeedSession(t, te.db, "claude:s-cut-2", "project-a")
	_, err = te.db.Writer().ExecContext(t.Context(), `UPDATE sessions SET started_at = ?, ended_at = ? WHERE id = ?`,
		"2026-09-16T10:00:00Z", "2026-09-16T10:05:00Z", "claude:s-cut-2")
	require.NoError(t, err)
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "claude:s-cut-2", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion, Hash: "h-cut-2", Findings: []db.FrictionFinding{{
			SessionID: "claude:s-cut-2", Kind: "error", Detector: "error", ToolName: "Bash",
			Fingerprint: sig2.Fingerprint(), MessageOrdinal: new(0), CallIndex: new(0),
			Text: longText2, Label: sig2.Label, Title: sig2.Title(), RulesVersion: friction.RulesVersion,
		}},
	}}))
	runner := &review.Runner{Store: te.db, Loc: time.UTC, Now: func() time.Time { return time.Date(2026, 9, 17, 1, 0, 0, 0, time.UTC) }}
	_, err = runner.BuildDate(t.Context(), date2, review.BuildOptions{})
	require.NoError(t, err)
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "claude:s-cut-2", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion, Hash: "h-cut-2-replaced",
	}}))
	w := te.get(t, "/api/v1/friction/patterns")
	assertStatus(t, w, http.StatusOK)
	assert.NotContains(t, w.Body.String(), exportFakeAWSKey[:8], "pattern leaked truncated prefix after source finding replacement")

	// Confirm claude:s-cut's pre-v12 friction_patterns row still holds its raw
	// truncated title in storage before simulating backfill recomputing its
	// finding under friction-v12 (preserving the unmasked v11 fingerprint).
	var storedPreV12Title string
	require.NoError(t, te.db.Reader().QueryRowContext(t.Context(),
		`SELECT title FROM friction_patterns WHERE fingerprint = ?`, sig.Fingerprint()).Scan(&storedPreV12Title))
	require.Contains(t, storedPreV12Title, exportFakeAWSKey[:8], "precondition: pre-v12 pattern must still store raw truncated title")

	maskedSig := sig
	maskedSig.Text = strings.ReplaceAll(sig.Text, exportFakeAWSKey, "AKIA…PLJM")
	maskedSig.Label = strings.ReplaceAll(sig.Label, exportFakeAWSKey, "AKIA…PLJM")
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "claude:s-cut", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion, Hash: "h-cut-backfilled", Findings: []db.FrictionFinding{{
			SessionID: "claude:s-cut", Kind: "error", Detector: "error", ToolName: "Bash",
			Fingerprint: sig.Fingerprint(), MessageOrdinal: new(0), CallIndex: new(0),
			Text: maskedSig.Text, Label: maskedSig.Label, Title: maskedSig.Title(), RulesVersion: friction.RulesVersion,
		}},
	}}))
	w = te.get(t, "/api/v1/friction/patterns")
	assertStatus(t, w, http.StatusOK)
	var patResp struct {
		Patterns []frictiondb.FrictionPattern `json:"patterns"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &patResp))
	var foundPreV12 *frictiondb.FrictionPattern
	for i := range patResp.Patterns {
		if patResp.Patterns[i].Fingerprint == sig.Fingerprint() {
			foundPreV12 = &patResp.Patterns[i]
			break
		}
	}
	require.NotNil(t, foundPreV12, "pre-v12 pattern must be returned")
	assert.Contains(t, foundPreV12.Title, "AKIA…PLJM", "pre-v12 pattern must use masked canonical title after v12 backfill")
	assert.NotContains(t, foundPreV12.Title, exportFakeAWSKey[:8], "pre-v12 pattern leaked truncated prefix after v12 backfill")
}

func TestFrictionRunRoute(t *testing.T) {
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
	te := setupWithServerOpts(t, []server.Option{server.WithFriction(runner, nil)})
	runner.Store = te.db

	post := func(t *testing.T, body, remote string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			"/api/v1/friction/run", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if remote != "" {
			req.RemoteAddr = remote
		}
		w := httptest.NewRecorder()
		te.handler.ServeHTTP(w, req)
		return w
	}
	type runResp struct {
		Reports []struct {
			Date            string `json:"date"`
			Written         bool   `json:"written"`
			SessionsPending int    `json:"sessions_pending"`
			Summary         struct {
				Date          string `json:"date"`
				SchemaVersion int    `json:"schema_version"`
			} `json:"summary"`
		} `json:"reports"`
	}
	t.Run("remote_without_auth_is_403", func(t *testing.T) {
		assertStatus(t, post(t, `{}`, "203.0.113.9:4000"), http.StatusForbidden)
	})
	t.Run("today_is_400", func(t *testing.T) {
		assertStatus(t, post(t, `{"date":"2026-09-16"}`, ""), http.StatusBadRequest)
	})
	t.Run("malformed_date_is_400", func(t *testing.T) {
		assertStatus(t, post(t, `{"date":"9/14"}`, ""), http.StatusBadRequest)
	})
	t.Run("dry_run_writes_nothing", func(t *testing.T) {
		w := post(t, `{"date":"2026-09-14","dry_run":true}`, "")
		assertStatus(t, w, http.StatusOK)
		got := decode[runResp](t, w)
		require.Len(t, got.Reports, 1)
		assert.False(t, got.Reports[0].Written)
		assert.Equal(t, "2026-09-14", got.Reports[0].Summary.Date)
		assert.Contains(t, w.Body.String(), `"sessions_pending":0`)
		assertStatus(t, te.get(t, "/api/v1/friction/digests/2026-09-14"), http.StatusNotFound)
	})
	t.Run("dry_run_reports_pending_sessions", func(t *testing.T) {
		// A different date from the other subtests: a stale session would
		// make their real build fail with ErrStaleSubjects.
		ended := "2026-09-13T10:00:00Z"
		dbtest.SeedSession(t, te.db, "pending-s", "proj", func(s *db.Session) { s.EndedAt = &ended })
		require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "pending-s", db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v0", Hash: "h"},
		}))
		w := post(t, `{"date":"2026-09-13","dry_run":true}`, "")
		assertStatus(t, w, http.StatusOK)
		got := decode[runResp](t, w)
		require.Len(t, got.Reports, 1)
		assert.Equal(t, 1, got.Reports[0].SessionsPending)
	})
	t.Run("build_then_read", func(t *testing.T) {
		ended := "2026-09-14T12:00:00Z"
		dbtest.SeedSessionWithMessages(t, te.db, "s1", "proj",
			[]db.Message{
				dbtest.UserMsg("s1", 0, "run the tests"),
				dbtest.AsstMsg("s1", 1, "done"),
			},
			func(s *db.Session) { s.EndedAt = &ended })
		w := post(t, `{"date":"2026-09-14"}`, "")
		assertStatus(t, w, http.StatusOK)
		got := decode[runResp](t, w)
		require.Len(t, got.Reports, 1)
		assert.True(t, got.Reports[0].Written)
		assert.Equal(t, friction.SummarySchemaVersion, got.Reports[0].Summary.SchemaVersion)
		assertStatus(t, te.get(t, "/api/v1/friction/digests/2026-09-14"), http.StatusOK)
	})
}

// The page offers Build now from friction_build_allowed, so the flag must
// match what the run route does with the same caller.
func TestVersionFrictionBuildAllowedMatchesRunRoute(t *testing.T) {
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
	te := setupWithServerOpts(t, []server.Option{server.WithFriction(runner, nil)})
	runner.Store = te.db

	tests := []struct {
		name      string
		remote    string
		forwarded bool
		want      bool
	}{
		{name: "direct_localhost", remote: "127.0.0.1:5000", want: true},
		{name: "proxied_through_localhost", remote: "127.0.0.1:5000", forwarded: true, want: false},
		{name: "remote_without_auth", remote: "203.0.113.9:4000", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			send := func(method, path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.RemoteAddr = tt.remote
				if tt.forwarded {
					req.Header.Set("X-Forwarded-For", "198.51.100.7")
				}
				w := httptest.NewRecorder()
				te.handler.ServeHTTP(w, req)
				return w
			}
			w := send(http.MethodGet, "/api/v1/version", "")
			assertStatus(t, w, http.StatusOK)
			assert.Equal(t, tt.want, decode[map[string]any](t, w)["friction_build_allowed"])

			run := send(http.MethodPost, "/api/v1/friction/run", `{"date":"2026-09-14","dry_run":true}`)
			assert.Equal(t, tt.want, run.Code != http.StatusForbidden, "run status %d: %s", run.Code, run.Body.String())
		})
	}
}

func TestFrictionRunRouteReportsBuiltDaysWithStaleDay(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
	te := setupWithServerOpts(t, []server.Option{server.WithFriction(runner, nil)})
	runner.Store = te.db
	for id, ended := range map[string]string{"newer": "2026-09-14T12:00:00Z", "b": "2026-09-15T12:00:00Z"} {
		dbtest.SeedSession(t, te.db, id, "proj", func(s *db.Session) { s.EndedAt = &ended })
	}
	require.NoError(t, te.db.UpdateSessionSignals(t.Context(), "newer", db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v99", Hash: "h"},
	}))

	w := te.post(t, "/api/v1/friction/run", `{}`)

	assertStatus(t, w, http.StatusConflict)
	got := decode[struct {
		Error   string `json:"error"`
		Reports []struct {
			Date string `json:"date"`
		} `json:"reports"`
	}](t, w)
	assert.Contains(t, got.Error, "2026-09-14")
	var dates []string
	for _, r := range got.Reports {
		dates = append(dates, r.Date)
	}
	assert.Contains(t, dates, "2026-09-15")
	assert.NotContains(t, dates, "2026-09-14")
}

// failingDiagnostics fails building one date.
type failingDiagnostics struct{ failDate string }

func (d failingDiagnostics) DiagnosticSignalsForDate(
	_ context.Context, date string, _ *time.Location,
) ([]friction.Signal, error) {
	if date == d.failDate {
		return nil, errors.New("secret diagnostic detail")
	}
	return nil, nil
}

func TestFrictionRunRouteReportsSavedDaysOnLaterFailure(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 2}
	te := setupWithServerOpts(t, []server.Option{server.WithFriction(runner, nil)})
	runner.Store = te.db
	runner.Diagnostics = failingDiagnostics{failDate: "2026-09-15"}
	ended := "2026-09-14T12:00:00Z"
	dbtest.SeedSession(t, te.db, "s1", "proj", func(s *db.Session) { s.EndedAt = &ended })

	w := te.post(t, "/api/v1/friction/run", `{}`)

	assertStatus(t, w, http.StatusInternalServerError)
	got := decode[struct {
		Error   string `json:"error"`
		Reports []struct {
			Date string `json:"date"`
		} `json:"reports"`
	}](t, w)
	assert.Equal(t, "internal error", got.Error)
	require.Len(t, got.Reports, 1)
	assert.Equal(t, "2026-09-14", got.Reports[0].Date)
}

func TestFrictionRunRouteDisabled(t *testing.T) {
	restart := server.WithDaemonRestart(func(context.Context, config.Config) error { return nil })
	for _, tc := range []struct {
		name    string
		content config.ArchiveContent
		opts    []server.Option
		want    string
	}{
		{"page switch", config.ArchiveContentFull, []server.Option{restart}, "turn it on from the Friction Log page"},
		{"no restart", config.ArchiveContentFull, nil, "set [friction] enabled = true in config.toml and restart AgentsView"},
		{"unsupported archive", config.ArchiveContentUsage, []server.Option{restart}, "this archive doesn't support it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := setupWithServerOpts(t, tc.opts, func(cfg *config.Config) { cfg.ArchiveContent = tc.content })
			te.db.SetArchiveContent(tc.content)
			w := te.post(t, "/api/v1/friction/run", `{}`)
			assertStatus(t, w, http.StatusServiceUnavailable)
			assertBodyContains(t, w, "Friction Log is off; "+tc.want)
		})
	}
}

type oldFrictionStore struct{ archivedb.Store }

func (oldFrictionStore) FrictionErrorGroups(context.Context, string, int) ([]frictiondb.FrictionErrorGroup, error) {
	return nil, frictiondb.ErrFrictionGroupsUnavailable
}

func TestFrictionErrorGroupsRoute(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	for _, tt := range []struct {
		name, query string
		store       archivedb.Store
		wantStatus  int
		wantBody    string
	}{
		{"empty", "", d, http.StatusOK, `"groups":[]`},
		{"max_limit", "?limit=1000", d, http.StatusOK, `"groups":[]`},
		{"invalid_limit", "?limit=1001", d, http.StatusBadRequest, "limit must be between 1 and 1000"},
		{"unsupported_backend", "", readOnlyTestStore{d}, http.StatusNotImplemented, "friction error groups are not available from this backend"},
		{"old_schema", "", oldFrictionStore{d}, http.StatusNotImplemented, frictiondb.ErrFrictionGroupsUnavailable.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Config{Host: "127.0.0.1", DataDir: t.TempDir()}
			app := server.New(cfg, tt.store, nil)
			te := testEnv{handler: wrapTestHandler(cfg, app.Handler())}
			w := te.get(t, "/api/v1/friction/groups"+tt.query)
			assertStatus(t, w, tt.wantStatus)
			assertBodyContains(t, w, tt.wantBody)
		})
	}
}

func TestVersionReportsFrictionReadsOnArchive(t *testing.T) {
	t.Parallel()
	te := setup(t)
	w := te.get(t, "/api/v1/version")
	assertStatus(t, w, http.StatusOK)
	assert.True(t, decode[server.VersionInfo](t, w).FrictionReadable)
}

func TestFrictionRoutesV11DigestMarkdownMatchesSnapshotTruncation(t *testing.T) {
	t.Parallel()
	te := setup(t)
	const date = "2026-09-18"
	earlierKey := exportFakeAWSKey
	// Simulate a genuine v11 frustration signal cut at 200 runes where an
	// earlier AWS key was masked by v11 Markdown rendering (shortening the
	// rendered span below 200 runes) while a --password passphrase was cut off,
	// plus an escaped-quote --password and a log-prefixed multiline private key
	// whose line breaks were flattened in the stored v11 Markdown.
	truncatedText := earlierKey + " " + strings.Repeat("w", 154) + " --password harbor-orchid"
	require.Len(t, []rune(truncatedText), 200)
	escapedPassText := strings.Repeat("w", 173) + ` --password \"harbor-orchid`
	require.Len(t, []rune(escapedPassText), 200)
	pemBody := strings.Repeat("QUJDREVGR0hJSktM", 4)
	prefixedPEM := "web-1  | -----BEGIN " + "PRIVATE KEY-----\nweb-1  | " + pemBody + "\nweb-1  | -----END " + "PRIVATE KEY-----"
	proseEllipsis := "wtf…parser reported unexpected token: EOF"
	proseWithKey := "wtf " + earlierKey + " parser reported unexpected token: EOF"
	proseBullet := "wtf • missing key: project"

	snap := review.Snapshot{
		Date: date, SessionsScanned: 6,
		Signals: []friction.Signal{
			{Kind: friction.KindFrustration, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession, Detector: "frustration", Text: truncatedText, Ordinal: new(0)},
			{Kind: friction.KindFrustration, SubjectID: "claude:s2", SubjectKind: friction.SubjectSession, Detector: "frustration", Text: proseEllipsis, Ordinal: new(0)},
			{Kind: friction.KindFrustration, SubjectID: "claude:s3", SubjectKind: friction.SubjectSession, Detector: "frustration", Text: proseWithKey, Ordinal: new(0)},
			{Kind: friction.KindFrustration, SubjectID: "claude:s4", SubjectKind: friction.SubjectSession, Detector: "frustration", Text: proseBullet, Ordinal: new(0)},
			{Kind: friction.KindFrustration, SubjectID: "claude:s5", SubjectKind: friction.SubjectSession, Detector: "frustration", Text: escapedPassText, Ordinal: new(0)},
			{Kind: friction.KindError, SubjectID: "claude:s6", SubjectKind: friction.SubjectSession, Detector: "error", ToolName: "Bash", Text: prefixedPEM, Ordinal: new(0)},
			{Kind: friction.KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: friction.SubjectDiagnostic, Detector: "diagnostic", Label: "worker", Text: prefixedPEM},
		},
	}
	rawSnap, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	// Legacy v11 Markdown with YAML frontmatter: flattened multiline PEM body
	// and unmasked truncated tails.
	v11MD := "---\ndate: " + date + "\n---\n\n# Friction Log — " + date + "\n\n## Errors\n\n" +
		"- `claude:s6` / `Bash`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----`\n\n" +
		"## Frustration\n\n" +
		"- `claude:s1` — `AKIA…PLJM " + strings.Repeat("w", 154) + " --password harbor-orchid`\n" +
		"- `claude:s2` — `" + proseEllipsis + "`\n" +
		"- `claude:s3` — `wtf AKIA…PLJM parser reported unexpected token: EOF`\n" +
		"- `claude:s4` — `" + proseBullet + "`\n" +
		"- `claude:s5` — `" + escapedPassText + "`\n\n" +
		"## Diagnostics\n\n" +
		"- `worker`: `web-1  | -----BEGIN PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END PRIVATE KEY-----` x1\n"
	require.NoError(t, te.db.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: "friction-v11", Revision: 1,
		SnapshotJSON: rawSnap, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: []byte(v11MD), MarkdownSHA256: "stored", RunID: "run-v11",
	}, nil, nil))

	for _, path := range []string{"digests/" + date, "digests/" + date + "/md"} {
		w := te.get(t, "/api/v1/friction/"+path)
		assertStatus(t, w, http.StatusOK)
		body := w.Body.String()
		assert.NotContains(t, body, "harbor-orchid", path+" must mask truncated --password passphrase")
		assert.NotContains(t, body, pemBody, path+" must mask log-prefixed multiline private key")
		assert.Contains(t, body, "--password …", path)
		assert.Contains(t, body, "[redacted private key block]", path)
		assert.Contains(t, body, "wtf…parser reported unexpected token: EOF", path)
		assert.Contains(t, body, "wtf AKIA…PLJM parser reported unexpected token: EOF", path)
		assert.Contains(t, body, "wtf • missing key: project", path)
	}
}
