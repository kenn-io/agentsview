package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/insight"
	"go.kenn.io/agentsview/internal/server"
)

const (
	frictionReviewDate     = "2025-01-15"
	frictionReviewEarlier  = "2025-01-10"
	frictionReviewTextMark = "RAW-TEXT-MARKER"
	frictionReviewEvidMark = "RAW-EVIDENCE-MARKER"
	frictionErrTitle       = "[friction/error] Bash: exit status 1"
	frictionWkTitle        = "[friction/workaround] for now: hardcode the port"
	frictionPatTitle       = "[friction/pattern] fr-2: retry loop: `Bash` called 4 times with identical arguments"
	frictionFrustMark      = "FRUSTRATION-RAW"
	frictionFrustTitle     = "[friction/frustration] fr-1: FRUSTRATION-RAW this is still broken"
	frictionIntTitle       = "[friction/interruption] fr-2"
	frictionReviewSummary  = `{
  "corrections": 0,
  "date": "2025-01-15",
  "deferrals": 0,
  "errors": 2,
  "frustrations": 1,
  "interruptions": 2,
  "p0_alerts": {
    "Bash": [
      "fr-1",
      "fr-2",
      "fr-3"
    ]
  },
  "patterns": 1,
  "schema_version": 1,
  "sessions_scanned": 2,
  "workarounds": 1
}
`
)

func replaceTestSessionFriction(ctx context.Context, d *archivedb.DB, id string, findings []db.FrictionFinding, hash string) error {
	return d.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		Findings: findings, RulesVersion: friction.RulesVersion, Hash: hash,
	}})
}

// frictionTestSignals are the 2025-01-15 digest's frozen findings. Each
// title matches its constant; the raw-text and evidence markers sit in fields
// that never reach a title, so the payload must not carry them.
func frictionTestSignals() []friction.Signal {
	sig := func(subject string, kind friction.Kind, tool, label, text string, seq int) friction.Signal {
		ordinal := seq + 1
		return friction.Signal{
			Kind: kind, SubjectID: subject, SubjectKind: friction.SubjectSession,
			Detector: string(kind), ToolName: tool, Label: label, Text: text,
			Evidence: frictionReviewEvidMark, Ordinal: &ordinal, Seq: seq,
		}
	}
	return []friction.Signal{
		sig("fr-1", friction.KindError, "Bash", frictionReviewTextMark, "exit status 1", 0),
		sig("fr-1", friction.KindWorkaround, "", "for now", "hardcode the port", 1),
		sig("fr-1", friction.KindFrustration, "", "", "FRUSTRATION-RAW this is still broken", 2),
		sig("fr-2", friction.KindError, "Bash", frictionReviewTextMark, "exit status 1", 0),
		sig("fr-2", friction.KindPattern, "", "", "retry loop: `Bash` called 4 times with identical arguments", 1),
		sig("fr-2", friction.KindInterruption, "", "", "", 2),
		sig("fr-2", friction.KindInterruption, "", "", "", 3),
	}
}

func frictionTestFindings(session string, sigs []friction.Signal) []db.FrictionFinding {
	var out []db.FrictionFinding
	for _, sig := range sigs {
		if sig.SubjectID != session {
			continue
		}
		out = append(out, db.FrictionFinding{
			SessionID: session, Kind: string(sig.Kind), Detector: sig.Detector,
			MessageOrdinal: sig.Ordinal, ToolName: sig.ToolName, Label: sig.Label,
			Text: sig.Text, Evidence: sig.Evidence, Title: sig.Title(),
			Fingerprint: sig.Fingerprint(), Seq: sig.Seq, RulesVersion: friction.RulesVersion,
		})
	}
	return out
}

func frictionTestDigest(t *testing.T, date, summary string, revision int, sigs []friction.Signal) frictiondb.FrictionDigest {
	t.Helper()
	snapshot, err := review.EncodeSnapshot(review.Snapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: date, Signals: sigs,
	})
	require.NoError(t, err)
	markdown := []byte("# Friction Log — " + date + "\n")
	sum := sha256.Sum256(markdown)
	return frictiondb.FrictionDigest{
		Date:            date,
		Timezone:        "UTC",
		RulesVersion:    friction.RulesVersion,
		BuiltAt:         time.Date(2025, 1, 16, 1, 0, 0, 0, time.UTC),
		Revision:        revision,
		SessionsScanned: 2,
		SnapshotJSON:    snapshot,
		SummaryJSON:     []byte(summary),
		Markdown:        markdown,
		MarkdownSHA256:  hex.EncodeToString(sum[:]),
		RunID:           "01943a6e-0000-7000-8000-000000000001",
	}
}

// seedFrictionReviewDigest writes an earlier digest (so the Bash error is
// recurring) and the 2025-01-15 digest with two sessions and five patterns,
// including one frustration and one interruption pattern.
func seedFrictionReviewDigest(t *testing.T, te *testEnv) {
	t.Helper()
	ctx := t.Context()
	te.seedSession(t, "fr-1", "my-app", 4)
	te.seedSession(t, "fr-2", "my-app", 4)
	sigs := frictionTestSignals()
	for _, id := range []string{"event-a", "event-b"} {
		sigs = append(sigs, friction.Signal{Kind: friction.KindDiagnostic, SubjectID: "diagnostic:" + id, SubjectKind: friction.SubjectDiagnostic, Label: "worker", Text: "launch failed"})
	}
	require.NoError(t, replaceTestSessionFriction(ctx, te.db, "fr-1", frictionTestFindings("fr-1", sigs), "hash-fr-1"))
	require.NoError(t, replaceTestSessionFriction(ctx, te.db, "fr-2", frictionTestFindings("fr-2", sigs), "hash-fr-2"))

	require.NoError(t, te.db.SaveFrictionDigest(ctx,
		frictionTestDigest(t, frictionReviewEarlier, frictionReviewSummary, 1, sigs[:1]),
		nil,
		[]frictiondb.FrictionPatternUpdate{{
			Fingerprint: friction.FingerprintTitle(frictionErrTitle), Kind: "error",
			Title: frictionErrTitle, Date: frictionReviewEarlier, SubjectID: "fr-old", Occurrences: 1,
		}},
	))
	updates := []frictiondb.FrictionPatternUpdate{
		{Fingerprint: friction.FingerprintTitle(frictionErrTitle), Kind: "error", Title: frictionErrTitle, Date: frictionReviewDate, SubjectID: "fr-2", Occurrences: 2},
		{Fingerprint: friction.FingerprintTitle(frictionWkTitle), Kind: "workaround", Title: frictionWkTitle, Date: frictionReviewDate, SubjectID: "fr-1", Occurrences: 1},
		{Fingerprint: friction.FingerprintTitle(frictionPatTitle), Kind: "pattern", Title: frictionPatTitle, Date: frictionReviewDate, SubjectID: "fr-2", Occurrences: 1},
		{Fingerprint: friction.FingerprintTitle(frictionFrustTitle), Kind: "frustration", Title: frictionFrustTitle, Date: frictionReviewDate, SubjectID: "fr-1", Occurrences: 1},
		{Fingerprint: friction.FingerprintTitle(frictionIntTitle), Kind: "interruption", Title: frictionIntTitle, Date: frictionReviewDate, SubjectID: "fr-2", Occurrences: 2},
	}
	require.NoError(t, te.db.SaveFrictionDigest(ctx,
		frictionTestDigest(t, frictionReviewDate, frictionReviewSummary, 1, sigs),
		[]frictiondb.FrictionDigestSubject{
			{SubjectID: "fr-1", Date: frictionReviewDate, SubjectKind: "session"},
			{SubjectID: "fr-2", Date: frictionReviewDate, SubjectKind: "session"},
		},
		updates,
	))
}

const frictionReviewEnvelope = `{
	"schema_version":"llm_insight.v1",
	"kind":"friction_review",
	"summary":"Bash failures dominate this digest and recur from earlier days.",
	"confidence":"medium",
	"recommendations":[{
		"title":"Stabilize the shell environment",
		"rationale":"The top pattern is a recurring Bash error in both sessions.",
		"actions":["Pin the toolchain the failing command uses"],
		"evidence_refs":["friction:pattern:01","friction:p0_alerts"],
		"impact":"medium",
		"effort":"low"
	}],
	"risks":[],
	"evidence_refs":["friction:summary"]
}`

const frictionReviewRequest = `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"agent":"claude","date_from":"2025-01-15","date_to":"2025-01-15"}`

func newFrictionReviewEnv(t *testing.T, calls *atomic.Int32, prompt *string) *testEnv {
	t.Helper()
	te := setupWithServerOpts(t, []server.Option{
		server.WithGenerateFunc(func(_ context.Context, _ string, p string) (insight.Result, error) {
			calls.Add(1)
			if prompt != nil {
				*prompt = p
			}
			return insight.Result{Agent: "claude", Model: "test-model", Content: frictionReviewEnvelope}, nil
		}),
	})
	seedFrictionReviewDigest(t, te)
	return te
}

func doneInsight(t *testing.T, body string) (annotationdb.Insight, []SSEEvent) {
	t.Helper()
	events := parseSSE(body)
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, "done", last.Event, body)
	var saved annotationdb.Insight
	require.NoError(t, json.Unmarshal([]byte(last.Data), &saved))
	return saved, events
}

func TestGenerateFrictionReviewInsight_SavesAndCaches(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var prompt string
	te := newFrictionReviewEnv(t, &calls, &prompt)

	w := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w, http.StatusOK)
	saved, _ := doneInsight(t, w.Body.String())

	assert.Equal(t, insight.CannedType, saved.Type)
	assert.Equal(t, "friction_review", saved.Kind)
	assert.Equal(t, frictionReviewDate, saved.DateFrom)
	assert.Equal(t, frictionReviewDate, saved.DateTo)
	assert.Equal(t, "fresh", saved.CacheStatus)
	assert.Contains(t, saved.Content,
		"Model-written summary of the Friction Log digest for 2025-01-15.")
	assert.Contains(t, saved.ProvenanceJSON, `"friction_digest_revision":"1"`)

	for _, want := range []string{
		"Template ID: friction_review",
		`"title":"[friction/error] Bash"`,
		`"recurring":true`,
		`"digest_occurrences":2`,
		`"frustrations":1`,
		`"interruptions":2`,
		`"kind":"frustration"`,
		`"kind":"interruption"`,
		frictionIntTitle,
		"- friction:pattern:01",
		"- friction:p0_alerts",
		`"diagnostics":[{"source":"worker","message":"launch failed","count":2}]`,
		"- friction:diagnostics",
	} {
		assert.Contains(t, prompt, want)
	}
	for _, notWant := range []string{"exit status 1", frictionReviewTextMark, frictionReviewEvidMark, frictionFrustMark, `"signals"`, `"fr-3"`, "diagnostic:event-a", `"kind":"diagnostic"`} {
		assert.NotContains(t, prompt, notWant)
	}

	// A finding stored after the digest was built is not part of that digest.
	late := frictionTestSignals()[:1]
	late[0].Text = "a later failure"
	require.NoError(t, replaceTestSessionFriction(t.Context(), te.db, "fr-1",
		frictionTestFindings("fr-1", late), "hash-fr-1-late"))

	// Backfilling an earlier day moves a pattern's first-seen date without
	// changing this digest's revision.
	require.NoError(t, te.db.SaveFrictionDigest(t.Context(),
		frictionTestDigest(t, "2025-01-05", frictionReviewSummary, 1, nil), nil,
		[]frictiondb.FrictionPatternUpdate{{
			Fingerprint: friction.FingerprintTitle(frictionWkTitle), Kind: "workaround",
			Title: frictionWkTitle, Date: "2025-01-05", SubjectID: "fr-older", Occurrences: 1,
		}},
	))

	w = te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w, http.StatusOK)
	cached, events := doneInsight(t, w.Body.String())
	assert.Equal(t, int32(1), calls.Load(), "same digest must be a cache hit")
	assert.Equal(t, "hit", cached.CacheStatus)
	assert.Equal(t, saved.ID, cached.ID)
	sawHit := false
	for _, ev := range events {
		if ev.Event == "status" && ev.Data == `{"phase":"cache_hit"}` {
			sawHit = true
		}
	}
	assert.True(t, sawHit, "expected cache_hit status event")
}

type frictionStateSnapshot struct {
	Digest   frictiondb.FrictionDigest
	Digests  []frictiondb.FrictionDigest
	Patterns []frictiondb.FrictionPattern
	Findings []db.FrictionFinding
}

func snapshotFrictionState(t *testing.T, te *testEnv) frictionStateSnapshot {
	t.Helper()
	ctx := t.Context()
	digest, err := te.db.GetFrictionDigest(ctx, frictionReviewDate)
	require.NoError(t, err)
	require.NotNil(t, digest)
	digests, err := te.db.ListFrictionDigests(ctx, "2025-01-01", "2025-12-31")
	require.NoError(t, err)
	patterns, _, err := te.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Limit: 1000})
	require.NoError(t, err)
	findings, _, err := te.db.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Limit: 1000})
	require.NoError(t, err)
	return frictionStateSnapshot{Digest: *digest, Digests: digests, Patterns: patterns, Findings: findings}
}

func TestGenerateFrictionReviewInsight_WritesNoFrictionState(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	te := newFrictionReviewEnv(t, &calls, nil)
	before := snapshotFrictionState(t, te)
	insightsBefore, err := te.db.ListInsights(t.Context(), annotationdb.InsightFilter{})
	require.NoError(t, err)

	w := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w, http.StatusOK)
	doneInsight(t, w.Body.String())

	assert.Equal(t, before, snapshotFrictionState(t, te),
		"generation must not write friction_findings, friction_digests or friction_patterns")
	insightsAfter, err := te.db.ListInsights(t.Context(), annotationdb.InsightFilter{})
	require.NoError(t, err)
	assert.Len(t, insightsAfter, len(insightsBefore)+1, "only the insights table gains a row")
}

func TestGenerateFrictionReviewInsight_RerenderedDigestMissesCache(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	te := newFrictionReviewEnv(t, &calls, nil)

	w := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w, http.StatusOK)
	doneInsight(t, w.Body.String())

	require.NoError(t, te.db.UpdateFrictionDigestRender(t.Context(), frictionReviewDate,
		[]byte("# Friction Log — 2025-01-15\n\nrerendered\n"), []byte(frictionReviewSummary), 2))

	w = te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w, http.StatusOK)
	fresh, _ := doneInsight(t, w.Body.String())
	assert.Equal(t, int32(2), calls.Load(), "a re-rendered digest must not reuse the old summary")
	assert.Equal(t, "fresh", fresh.CacheStatus)
	assert.Contains(t, fresh.ProvenanceJSON, `"friction_digest_revision":"2"`)
}

func TestGenerateFrictionReviewInsight_Validation(t *testing.T) {
	var calls atomic.Int32
	te := newFrictionReviewEnv(t, &calls, nil)
	tests := []struct {
		name       string
		payload    string
		wantStatus int
		wantBody   string
	}{
		{"RequiresOptIn", `{"type":"llm_canned","kind":"friction_review","date_from":"2025-01-15","date_to":"2025-01-15"}`, http.StatusBadRequest, "llm_opt_in"},
		{"RejectsRange", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"date_from":"2025-01-14","date_to":"2025-01-15"}`, http.StatusBadRequest, "date_from must equal date_to"},
		{"RejectsProject", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"project":"my-app","date_from":"2025-01-15","date_to":"2025-01-15"}`, http.StatusBadRequest, "does not accept project or session filters"},
		{"RejectsSessionID", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"session_id":"fr-1","date_from":"2025-01-15","date_to":"2025-01-15"}`, http.StatusBadRequest, "session_id is only supported for agent_analysis"},
		{"RejectsAutomatedScope", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"automated_scope":"human","date_from":"2025-01-15","date_to":"2025-01-15"}`, http.StatusBadRequest, "does not accept project or session filters"},
		{"RejectsTimezone", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"timezone":"America/New_York","date_from":"2025-01-15","date_to":"2025-01-15"}`, http.StatusBadRequest, "does not accept project or session filters"},
		{"RejectsFilters", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"filters":{"agent":"claude"},"date_from":"2025-01-15","date_to":"2025-01-15"}`, http.StatusBadRequest, "does not accept project or session filters"},
		{"MissingDigest", `{"type":"llm_canned","kind":"friction_review","llm_opt_in":true,"date_from":"2025-01-20","date_to":"2025-01-20"}`, http.StatusNotFound, "friction digest not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := te.post(t, "/api/v1/insights/generate", tt.payload)
			assertStatus(t, w, tt.wantStatus)
			assertBodyContains(t, w, tt.wantBody)
		})
	}
	assert.Equal(t, int32(0), calls.Load(), "rejected requests never reach the model")
}

func TestGenerateFrictionReviewInsight_ExcludesTrashedSessions(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	var prompt string
	const noP0Envelope = `{
		"schema_version":"llm_insight.v1",
		"kind":"friction_review",
		"summary":"Summary after filtering.",
		"confidence":"medium",
		"recommendations":[{
			"title":"Reduce shell retries",
			"rationale":"Surviving sessions still hit the recurring error.",
			"actions":["Pin the toolchain"],
			"evidence_refs":["friction:summary"],
			"impact":"medium",
			"effort":"low"
		}],
		"risks":[],
		"evidence_refs":["friction:summary"]
	}`
	te := setupWithServerOpts(t, []server.Option{
		server.WithGenerateFunc(func(_ context.Context, _ string, p string) (insight.Result, error) {
			calls.Add(1)
			prompt = p
			return insight.Result{Agent: "claude", Model: "test-model", Content: noP0Envelope}, nil
		}),
	})
	seedFrictionReviewDigest(t, te)

	// Generate before trashing to populate cache.
	w1 := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w1, http.StatusOK)
	savedAll, _ := doneInsight(t, w1.Body.String())
	assert.Contains(t, prompt, frictionWkTitle)
	assert.Contains(t, prompt, `"frustrations":1`)
	assert.Contains(t, prompt, `"kind":"frustration"`)
	assert.Equal(t, int32(1), calls.Load())

	// Saved summary is visible via list and direct read while all source sessions are live.
	wList := te.get(t, "/api/v1/insights?type=llm_canned&date_from="+frictionReviewDate+"&date_to="+frictionReviewDate)
	assertStatus(t, wList, http.StatusOK)
	var listResp struct {
		Insights []annotationdb.Insight `json:"insights"`
	}
	require.NoError(t, json.Unmarshal(wList.Body.Bytes(), &listResp))
	require.Len(t, listResp.Insights, 1)
	assert.Equal(t, savedAll.ID, listResp.Insights[0].ID)

	idPath := fmt.Sprintf("/api/v1/insights/%d", savedAll.ID)
	assertStatus(t, te.get(t, idPath), http.StatusOK)

	// Trash fr-1 (which owns the workaround and frustration signals).
	// The stale saved summary must immediately disappear from list, get, export, and markdown reads.
	require.NoError(t, te.db.SoftDeleteSession(t.Context(), "fr-1"))
	wList = te.get(t, "/api/v1/insights?type=llm_canned&date_from="+frictionReviewDate+"&date_to="+frictionReviewDate)
	assertStatus(t, wList, http.StatusOK)
	require.NoError(t, json.Unmarshal(wList.Body.Bytes(), &listResp))
	assert.Empty(t, listResp.Insights, "stale friction_review summary must be hidden while source session is trashed")
	assertStatus(t, te.get(t, idPath), http.StatusNotFound)
	assertStatus(t, te.get(t, idPath+"/export"), http.StatusNotFound)
	assertStatus(t, te.get(t, idPath+"/md"), http.StatusNotFound)

	// Generating again misses the cache and excludes trashed workaround/frustration counts and patterns.
	prompt = ""
	w2 := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w2, http.StatusOK)
	savedFiltered, _ := doneInsight(t, w2.Body.String())
	assert.Equal(t, int32(2), calls.Load(), "trashing a session must invalidate the prompt cache key")
	assert.NotContains(t, prompt, frictionWkTitle, "trashed workaround title must not reach the model")
	assert.Contains(t, prompt, `"frustrations":0`, "trashed frustration count must be zeroed")
	assert.NotContains(t, prompt, `"kind":"frustration"`, "trashed frustration pattern must not reach the model")
	assert.Contains(t, prompt, frictionPatTitle, "surviving session signals remain in the prompt")

	wList = te.get(t, "/api/v1/insights?type=llm_canned&date_from="+frictionReviewDate+"&date_to="+frictionReviewDate)
	assertStatus(t, wList, http.StatusOK)
	require.NoError(t, json.Unmarshal(wList.Body.Bytes(), &listResp))
	require.Len(t, listResp.Insights, 1)
	assert.Equal(t, savedFiltered.ID, listResp.Insights[0].ID)

	// Restoring fr-1 brings back the original summary and hides the trashed-era one.
	_, err := te.db.RestoreSession(t.Context(), "fr-1")
	require.NoError(t, err)
	wList = te.get(t, "/api/v1/insights?type=llm_canned&date_from="+frictionReviewDate+"&date_to="+frictionReviewDate)
	assertStatus(t, wList, http.StatusOK)
	require.NoError(t, json.Unmarshal(wList.Body.Bytes(), &listResp))
	require.Len(t, listResp.Insights, 1)
	assert.Equal(t, savedAll.ID, listResp.Insights[0].ID)

	// Permanently deleting fr-1 removes saved friction_review summaries for that digest date.
	require.NoError(t, te.db.DeleteSession(t.Context(), "fr-1"))
	remaining, err := te.db.ListInsights(t.Context(), annotationdb.InsightFilter{
		Type: insight.CannedType, DateFrom: frictionReviewDate, DateTo: frictionReviewDate,
	})
	require.NoError(t, err)
	assert.Empty(t, remaining, "permanent deletion must purge saved friction_review summaries for affected dates")
}

func TestDeleteHiddenFrictionReviewInsightPreventsResurrection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	te := newFrictionReviewEnv(t, &calls, nil)

	w := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
	assertStatus(t, w, http.StatusOK)
	saved, _ := doneInsight(t, w.Body.String())
	idPath := fmt.Sprintf("/api/v1/insights/%d", saved.ID)

	// Hide the saved summary by trashing one of its source sessions.
	require.NoError(t, te.db.SoftDeleteSession(t.Context(), "fr-1"))
	assertStatus(t, te.get(t, idPath), http.StatusNotFound)

	// Deleting the hidden summary removes the stored row rather than 404ing.
	assertStatus(t, te.del(t, idPath), http.StatusNoContent)

	// Restoring the source session must not resurrect the deleted summary.
	_, err := te.db.RestoreSession(t.Context(), "fr-1")
	require.NoError(t, err)
	assertStatus(t, te.get(t, idPath), http.StatusNotFound)
}

func TestGenerateFrictionReviewInsight_AbortsIfSessionRemovedDuringGeneration(t *testing.T) {
	t.Parallel()
	const envelope = `{
		"schema_version":"llm_insight.v1",
		"kind":"friction_review",
		"summary":"Summary quoting SECRET_REMOVED_TEXT.",
		"confidence":"medium",
		"recommendations":[{
			"title":"Reduce shell retries",
			"rationale":"Observed SECRET_REMOVED_TEXT.",
			"actions":["Pin the toolchain"],
			"evidence_refs":["friction:summary"],
			"impact":"medium",
			"effort":"low"
		}],
		"risks":[],
		"evidence_refs":["friction:summary"]
	}`
	for _, action := range []string{"trash", "delete"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			var te *testEnv
			te = setupWithServerOpts(t, []server.Option{
				server.WithGenerateFunc(func(ctx context.Context, _ string, _ string) (insight.Result, error) {
					if action == "trash" {
						require.NoError(t, te.db.SoftDeleteSession(ctx, "fr-1"))
					} else {
						require.NoError(t, te.db.DeleteSession(ctx, "fr-1"))
					}
					return insight.Result{Agent: "claude", Model: "test-model", Content: envelope}, nil
				}),
			})
			seedFrictionReviewDigest(t, te)

			w := te.post(t, "/api/v1/insights/generate", frictionReviewRequest)
			assertStatus(t, w, http.StatusOK)
			body := w.Body.String()
			assert.Contains(t, body, "event: error")
			assert.NotContains(t, body, "event: done")
			assert.NotContains(t, body, "SECRET_REMOVED_TEXT")

			saved, err := te.db.ListInsights(t.Context(), annotationdb.InsightFilter{
				Type: insight.CannedType, DateFrom: frictionReviewDate, DateTo: frictionReviewDate,
			})
			require.NoError(t, err)
			assert.Empty(t, saved, "stale summary must not be saved after concurrent session removal")
		})
	}
}
