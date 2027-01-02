package filing_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kata/katatest"
)

const digestDate = "2026-09-14"

var (
	correction = friction.Signal{
		Kind: friction.KindCorrection, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "correction.coding", Ordinal: new(4),
		Text: "no, read the key from /home/alice/.config/app: AKIA7QHWN2DKR4FYPLJM",
	}
	diagnostic = friction.Signal{
		Kind: friction.KindError, SubjectID: "run-7:ci_check", SubjectKind: friction.SubjectDiagnostic,
		Detector: "error", ToolName: "ci_check", Text: "run-7:ci_check: nightly check failed",
	}
	frustration = friction.Signal{
		Kind: friction.KindFrustration, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "frustration", Text: "this is still broken", Ordinal: new(6),
	}
)

// seedDigest stores one digest holding sigs, with a recurrence row for each.
func seedDigest(t *testing.T, d *archivedb.DB, sigs ...friction.Signal) {
	t.Helper()
	seedDigestRevision(t, d, digestDate, 1, sigs...)
}

func seedDigestRevision(t *testing.T, d *archivedb.DB, date string, revision int, sigs ...friction.Signal) {
	t.Helper()
	snap := review.Snapshot{
		Date: date, Signals: sigs, SessionsScanned: 1,
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
	}
	snapJSON, err := review.EncodeSnapshot(snap)
	require.NoError(t, err)
	var patterns []frictiondb.FrictionPatternUpdate
	for _, sig := range sigs {
		patterns = append(patterns, frictiondb.FrictionPatternUpdate{
			Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
			Date: date, SubjectID: sig.SubjectID, Ordinal: sig.Ordinal, Occurrences: 1,
		})
	}
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: revision, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha", RunID: fmt.Sprintf("%s-%d", date, revision),
	}, nil, patterns))
}

func newFiler(t *testing.T, s *katatest.Server, project string, sigs ...friction.Signal) (*filing.Filer, *archivedb.DB) {
	t.Helper()
	d := dbtest.OpenTestDB(t)
	seedDigest(t, d, sigs...)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: project})
	return &filing.Filer{
		Kata: conn, Store: d, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}, d
}

func patternRow(t *testing.T, d *archivedb.DB, fingerprint string) frictiondb.FrictionPattern {
	t.Helper()
	rows, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{Fingerprints: []string{fingerprint}, Limit: 1})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}

func patternIssue(t *testing.T, d *archivedb.DB, fingerprint string) *frictiondb.FrictionIssueLink {
	t.Helper()
	return patternRow(t, d, fingerprint).Issue
}

func TestFileCreatesTheIssueOnceAndLinksIt(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()

	res, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, frictiondb.FrictionIssueSourceCreated, res.Link.Source)
	assert.Equal(t, "agentsview#"+mustIssue(t, s, res.Link.IssueUID).ShortID, res.Link.QualifiedID)
	assert.Equal(t, res.Link, *patternIssue(t, d, fp), "pattern reads return the link")

	is := mustIssue(t, s, res.Link.IssueUID)
	assert.Equal(t, fp, is.Metadata[filing.MetadataFingerprint])
	assert.Equal(t, []string{"friction", "friction:correction"}, is.Labels)
	assert.Contains(t, is.Body, "https://av.example.test/base/sessions/claude/s1?msg=4")
	assert.Contains(t, is.Body, "https://av.example.test/base/friction?date=2026-09-14")
	assert.NotContains(t, is.Body, "/home/alice", "home directories are shortened")
	assert.NotContains(t, is.Body, "AKIA7QHWN2DKR4FYPLJM", "secrets are masked")
	assert.NotContains(t, is.Title, "AKIA7QHWN2DKR4FYPLJM")

	again, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	assert.False(t, again.Created)
	assert.Equal(t, res.Link, again.Link)
	assert.Len(t, s.RequestsMatching(http.MethodPost, "/issues"), 1, "a linked pattern is never filed twice")
}

func TestFileShortensWindowsHomeDirectories(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, text, want string }{
		{"one word", `no, open C:\Users\Quinta\app\cfg.yml`, `no, open ~\app\cfg.yml`},
		{"space", `no, open C:\Users\Quinta Vexford\app\cfg.yml`, `no, open ~\app\cfg.yml`},
		{"apostrophe", `no, open C:\Users\Quinta O'Vex\app\cfg.yml`, `no, open ~\app\cfg.yml`},
		{"JSON string", `no, open "C:\\Users\\Quinta Vexford\\app"`, `no, open "~\\app"`},
		{"forward slashes", `no, open C:/Users/Quinta Vexford/app`, `no, open ~/app`},
		{"no separator after the name", `no, use C:\Users\Quinta and /srv/app`, `no, use ~ and /srv/app`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := katatest.New(t)
			sig := correction
			sig.Text = tt.text
			f, _ := newFiler(t, s, katatest.DefaultProjectName, sig)
			res, err := f.File(t.Context(), sig.Fingerprint())
			require.NoError(t, err)
			is := mustIssue(t, s, res.Link.IssueUID)
			assert.Contains(t, is.Body, tt.want)
			assert.NotContains(t, is.Title+is.Body, "Quinta")
			assert.NotContains(t, is.Title+is.Body, "Vex")
		})
	}
}

func TestFileLinksTheIssueKataAlreadyHolds(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	existing := s.AddIssue(katatest.Issue{Title: "filed elsewhere", Status: "open", Metadata: map[string]any{filing.MetadataFingerprint: fp}})

	res, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	assert.False(t, res.Created)
	assert.Equal(t, frictiondb.FrictionIssueSourceFound, res.Link.Source)
	assert.Equal(t, existing.UID, patternIssue(t, d, fp).IssueUID)
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
}

func TestFileStopsWhenSeveralIssuesMayTrackThePattern(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	for range 2 {
		s.AddIssue(katatest.Issue{Title: "dup", Status: "open", Metadata: map[string]any{filing.MetadataFingerprint: fp}})
	}

	_, err := f.File(t.Context(), fp)
	amb, ok := errors.AsType[*filing.AmbiguousError](err)
	require.True(t, ok, "got %v", err)
	assert.Len(t, amb.Candidates, 2)
	assert.Nil(t, patternIssue(t, d, fp))
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
}

func TestFileLinksTheIssueAnEarlierCreateMade(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	earlier := s.AddIssue(katatest.Issue{Title: "first attempt", Status: "open"})
	s.Fail(http.MethodPost, "/issues", katatest.Fault{
		Status: 409, Code: "idempotency_mismatch",
		Data: map[string]any{"uid": earlier.UID},
	})

	res, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	assert.Equal(t, earlier.UID, res.Link.IssueUID)
	assert.Equal(t, frictiondb.FrictionIssueSourceFound, res.Link.Source)
	assert.Equal(t, earlier.UID, patternIssue(t, d, fp).IssueUID)
}

func TestFileRefusals(t *testing.T) {
	assert.False(t, friction.Fileable(friction.KindDiagnostic))
	tests := []struct {
		name        string
		project     string
		fingerprint string
		want        error
	}{
		{name: "unknown_pattern", project: katatest.DefaultProjectName, fingerprint: "fl1:missing", want: filing.ErrPatternNotFound},
		{name: "frustration_is_never_filed", project: katatest.DefaultProjectName, fingerprint: frustration.Fingerprint(), want: filing.ErrNotFileable},
		{name: "kata_not_ready", project: "no-such-project", fingerprint: correction.Fingerprint(), want: filing.ErrKataNotReady},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := katatest.New(t)
			f, d := newFiler(t, s, tt.project, correction, frustration)
			_, err := f.File(t.Context(), tt.fingerprint)
			require.ErrorIs(t, err, tt.want)
			assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
			if tt.fingerprint != "fl1:missing" {
				assert.Nil(t, patternIssue(t, d, tt.fingerprint))
			}
		})
	}
}

func TestPreviewMasksSecretsThatTruncationOrQuotingWouldHide(t *testing.T) {
	const pemBody = "MC4CAQAwBQYDK2VwBCIEIHNhJUCu8VvJCV4O++0jHhjsfn4SwMjf3+3zctpGdZMe"
	tests := []struct {
		name, text, secret string
	}{
		{
			// The title keeps 80 runes of text: the password fits, the host
			// that marks it as a credential does not.
			name:   "credential_crossing_the_title_cutoff",
			text:   strings.Repeat("x", 54) + "postgres://user:s3cretP4ss@db.example.test:5432/app",
			secret: "s3cretP4ss",
		},
		{
			// The body quotes text line by line, which breaks the PEM block.
			name:   "multiline_private_key",
			text:   "use this key:\n-----BEGIN PRIVATE KEY-----\n" + pemBody + "\n-----END PRIVATE KEY-----",
			secret: pemBody,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sig := correction
			sig.Text = tt.text
			s := katatest.New(t)
			f, _ := newFiler(t, s, katatest.DefaultProjectName, sig)

			req, err := f.Preview(t.Context(), sig.Fingerprint())
			require.NoError(t, err)
			assert.NotContains(t, req.Title, tt.secret)
			assert.NotContains(t, req.Body, tt.secret)
			assert.Equal(t, sig.Fingerprint(), req.Metadata[filing.MetadataFingerprint], "the fingerprint is the unredacted pattern's")
		})
	}
}

func TestPreviewWithholdsWhatADetectorCutMayHaveSplit(t *testing.T) {
	const (
		pemBody = "MC4CAQAwBQYDK2VwBCIEIHNhJUCu8VvJCV4O++0jHhjsfn4SwMjf3+3zctpGdZMe"
		block   = "-----BEGIN PRIVATE KEY-----\n" + pemBody + "\n-----END PRIVATE KEY-----"
		intro   = "loading the deploy key failed:\n"
	)
	url := "postgres://user:s3cretP4ss@db.example.test:5432/app"
	// keyErrorCutAfter is a tool error the error detector cut right after
	// kept, a prefix of the key block.
	keyErrorCutAfter := func(t *testing.T, kept string) friction.Signal {
		t.Helper()
		filler := strings.Repeat("y", friction.MaxErrorMessageLength-len(intro)-1-len(kept))
		text := friction.TruncateWithMarker(intro+filler+"\n"+block+"\nretrying with the backup key", friction.MaxErrorMessageLength)
		require.Equal(t, intro+filler+"\n"+kept+friction.TruncatedMarker, text)
		return friction.Signal{Kind: friction.KindError, Detector: "error", ToolName: "Bash", Text: text}
	}
	tests := []struct {
		name, secret, kept string
		sig                friction.Signal
		// keyCut, when set, is the prefix of the key block a tool error
		// was cut after.
		keyCut string
	}{
		{
			name: "short_workaround_evidence", kept: "Workaround:切换打印机。",
			sig: friction.Signal{
				Kind: friction.KindWorkaround, Detector: "workaround", Label: "workaround",
				Text: strings.Repeat("a", 200), Evidence: "Workaround:切换打印机。",
			},
		},
		{
			// Saved before friction-v9, which cut at 200 runes with no marker.
			name: "unmarked_workaround_credential", secret: "s3cretP4ss", kept: "I'll use the admin login for now",
			sig: friction.Signal{
				Kind: friction.KindWorkaround, Detector: "workaround", Label: "for now",
				Text: friction.TruncateRunes("I'll use the admin login for now "+strings.Repeat("x", 140)+" "+url, 200),
			},
		},
		{
			name: "uncut_long_workaround", kept: "for now, keep the last word",
			sig: friction.Signal{
				Kind: friction.KindWorkaround, Detector: "workaround", Label: "for now",
				Text: strings.Repeat("a", 167) + " for now, keep the last word",
			},
		},
		{
			name: "workaround_evidence_escaped_key", secret: pemBody[:20], kept: "Use CSV for now",
			sig: friction.Signal{
				Kind: friction.KindWorkaround, Detector: "workaround", Label: "for now", Text: strings.Repeat("a", 200),
				Evidence: friction.TruncateWithMarker("Use CSV for now "+strings.Repeat("x", 120)+" "+strings.ReplaceAll(block, "\n", `\n`), 200),
			},
		},
		{
			// The workaround detector keeps 200 runes: the password, not
			// the host that marks it as a credential.
			name: "workaround_credential", secret: "s3cretP4ss", kept: "I'll use the admin login for now",
			sig: friction.Signal{
				Kind: friction.KindWorkaround, Detector: "workaround", Label: "for now",
				Text: friction.TruncateWithMarker("I'll use the admin login for now "+strings.Repeat("x", 140)+" "+url, 200),
			},
		},
		{
			name: "cut_inside_the_key", secret: pemBody[:20], kept: "loading the deploy key failed",
			keyCut: block[:60],
		},
		{
			name: "cut_inside_the_footer", secret: pemBody[:20], kept: "loading the deploy key failed",
			keyCut: block[:len(block)-8],
		},
		{
			name: "cut_right_after_the_footer", secret: pemBody[:20], kept: "loading the deploy key failed",
			keyCut: block,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sig := tt.sig
			if tt.keyCut != "" {
				sig = keyErrorCutAfter(t, tt.keyCut)
			}
			sig.SubjectID, sig.SubjectKind, sig.Ordinal = "claude:s1", friction.SubjectSession, new(4)

			s := katatest.New(t)
			f, _ := newFiler(t, s, katatest.DefaultProjectName, sig)

			req, err := f.Preview(t.Context(), sig.Fingerprint())
			require.NoError(t, err)
			assert.Contains(t, req.Body, tt.kept)
			if tt.secret == "" {
				assert.NotContains(t, req.Body, "[truncated]")
				return
			}
			require.Contains(t, sig.Text+sig.Evidence, tt.secret, "the stored text holds the secret")
			assert.NotContains(t, req.Title, tt.secret)
			assert.NotContains(t, req.Body, tt.secret)
			assert.Contains(t, req.Body, "[truncated]")
		})
	}
}

func TestPreviewMasksAKeyInsideAJSONString(t *testing.T) {
	const pemBody = "MC4CAQAwBQYDK2VwBCIEIHNhJUCu8VvJCV4O++0jHhjsfn4SwMjf3+3zctpGdZMe"
	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Ordinal: new(4),
		Text: `config rejected: {"key":"-----BEGIN PRIVATE KEY-----\n` + pemBody + `\n-----END PRIVATE KEY-----\n"}`,
	}
	s := katatest.New(t)
	f, _ := newFiler(t, s, katatest.DefaultProjectName, sig)

	req, err := f.Preview(t.Context(), sig.Fingerprint())
	require.NoError(t, err)
	assert.NotContains(t, req.Body, pemBody[:20])
	assert.NotContains(t, req.Title, pemBody[:20])
	assert.Contains(t, req.Body, "config rejected")
}

// linkDuringCreate is Kata that, while the create request is in flight,
// lets a person link the pattern to another issue.
type linkDuringCreate struct {
	filing.Kata
	store  *archivedb.DB
	manual frictiondb.FrictionIssueLink
}

func (k linkDuringCreate) CreateIssue(ctx context.Context, key string, req kata.CreateIssue) (kata.CreateResult, error) {
	if err := k.store.SaveFrictionIssueLink(ctx, k.manual); err != nil {
		return kata.CreateResult{}, err
	}
	return k.Kata.CreateIssue(ctx, key, req)
}

func TestFileKeepsALinkAPersonMadeMeanwhile(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	chosen := s.AddIssue(katatest.Issue{Title: "tracked by hand", Status: "open"})
	manual := frictiondb.FrictionIssueLink{
		Fingerprint: fp, KataInstanceUID: "i", KataProjectUID: "p", IssueUID: chosen.UID,
		QualifiedID: "agentsview#" + chosen.ShortID, Source: frictiondb.FrictionIssueSourceManual,
		LinkedAt: time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC),
	}
	f.Kata = linkDuringCreate{Kata: f.Kata, store: d, manual: manual}

	res, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	assert.False(t, res.Created, "the person's link won")
	assert.Equal(t, manual, res.Link)
	assert.Equal(t, &manual, patternIssue(t, d, fp))
}

func TestFileReturnsTheLinkWhenTheDigestNoLongerHoldsTheSignal(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	res, err := f.File(t.Context(), fp)
	require.NoError(t, err)

	// A rebuild of the date drops the signal; recurrence keeps the pattern.
	snapJSON, err := review.EncodeSnapshot(review.Snapshot{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 1, 0, 0, 0, time.UTC), Revision: 2,
		SnapshotJSON: snapJSON, SummaryJSON: []byte("{}"), Markdown: []byte("rebuilt"), MarkdownSHA256: "sha", RunID: "run2",
	}, nil, nil))
	_, err = f.Preview(t.Context(), fp)
	require.ErrorIs(t, err, filing.ErrPatternNotFound, "precondition: the signal is gone")

	again, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	assert.Equal(t, res.Link, again.Link)
}

func TestPreviewDescribesThePatternsLastOccurrence(t *testing.T) {
	first := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "go: cannot find main module", Ordinal: new(4),
	}
	last := first
	last.SubjectID, last.Ordinal = "claude:s2", new(9)
	require.Equal(t, first.Fingerprint(), last.Fingerprint(), "error fingerprints span sessions")
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, first, last)
	require.Equal(t, "claude:s2", patternRow(t, d, first.Fingerprint()).LastSubjectID)

	req, err := f.Preview(t.Context(), first.Fingerprint())
	require.NoError(t, err)
	assert.Contains(t, req.Body, "Session: claude:s2")
	assert.Contains(t, req.Body, "/sessions/claude/s2?msg=9")
	assert.NotContains(t, req.Body, "claude:s1")
}

func TestPreviewDiagnosticSkipsLookAlikeCheckAndSessionLink(t *testing.T) {
	s := katatest.New(t)
	f, _ := newFiler(t, s, katatest.DefaultProjectName, diagnostic)

	req, err := f.Preview(t.Context(), diagnostic.Fingerprint())
	require.NoError(t, err)
	assert.True(t, req.ForceNew, "diagnostic identities are distinct by construction")
	assert.Contains(t, req.Body, "Source: run-7:ci_check")
	assert.NotContains(t, req.Body, "/sessions/")
	assert.NotContains(t, req.Metadata, "agentsview.session_url")
	assert.Empty(t, s.Requests(), "a preview never contacts Kata")
}

func TestLinkAndUnlink(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	is := s.AddIssue(katatest.Issue{Title: "tracked by hand", Status: "open"})

	_, err := f.Link(t.Context(), fp, "agentsview#nope")
	require.Error(t, err)
	assert.Nil(t, patternIssue(t, d, fp), "a failed lookup links nothing")

	link, err := f.Link(t.Context(), fp, "agentsview#"+is.ShortID)
	require.NoError(t, err)
	assert.Equal(t, frictiondb.FrictionIssueSourceManual, link.Source)
	assert.Equal(t, is.UID, patternIssue(t, d, fp).IssueUID)

	elsewhere := s.AddIssue(katatest.Issue{Title: "another project's", Status: "open", ProjectID: 99})
	_, err = f.Link(t.Context(), fp, elsewhere.UID)
	require.ErrorIs(t, err, kata.ErrIssueInOtherProject)
	assert.Equal(t, is.UID, patternIssue(t, d, fp).IssueUID, "a refused link keeps the current one")

	require.NoError(t, f.Unlink(t.Context(), fp))
	assert.Nil(t, patternIssue(t, d, fp))
	require.ErrorIs(t, f.Unlink(t.Context(), fp), filing.ErrNotLinked)
	_, stillThere := s.Issue(is.UID)
	assert.True(t, stillThere, "unlinking leaves the Kata issue alone")
}

func mustIssue(t *testing.T, s *katatest.Server, uid string) katatest.Issue {
	t.Helper()
	is, ok := s.Issue(uid)
	require.True(t, ok, "issue %s", uid)
	return is
}

// barrierStore fails link writes made outside the filer's exclusive
// section, as SQLite does while archive maintenance holds the writer.
type barrierStore struct {
	*archivedb.DB
	inside *bool
}

var errOutsideBarrier = errors.New("link written outside the archive write barrier")

func (b barrierStore) SaveFrictionIssueLink(ctx context.Context, l frictiondb.FrictionIssueLink) error {
	if !*b.inside {
		return errOutsideBarrier
	}
	return b.DB.SaveFrictionIssueLink(ctx, l)
}

func (b barrierStore) AddFrictionIssueLink(ctx context.Context, l frictiondb.FrictionIssueLink) (frictiondb.FrictionIssueLink, error) {
	if !*b.inside {
		return frictiondb.FrictionIssueLink{}, errOutsideBarrier
	}
	return b.DB.AddFrictionIssueLink(ctx, l)
}

func (b barrierStore) DeleteFrictionIssueLink(ctx context.Context, fingerprint string) (bool, error) {
	if !*b.inside {
		return false, errOutsideBarrier
	}
	return b.DB.DeleteFrictionIssueLink(ctx, fingerprint)
}

func (b barrierStore) SaveFrictionFilingState(ctx context.Context, st frictiondb.FrictionFilingState) error {
	if !*b.inside {
		return errOutsideBarrier
	}
	return b.DB.SaveFrictionFilingState(ctx, st)
}

func TestLinkWritesRunInsideTheExclusiveSection(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction, diagnostic)
	fp := correction.Fingerprint()
	inside := false
	f.Store = barrierStore{DB: d, inside: &inside}
	f.Exclusive = func(work func() error) error {
		inside = true
		defer func() { inside = false }()
		return work()
	}

	_, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	is := s.AddIssue(katatest.Issue{Title: "tracked by hand", Status: "open"})
	_, err = f.Link(t.Context(), fp, is.UID)
	require.NoError(t, err)
	require.NoError(t, f.Unlink(t.Context(), fp))

	// A failed automatic filing records its retry state the same way.
	s.Fail(http.MethodPost, "/issues", katatest.Fault{Status: 503, Code: "unavailable"})
	rep, err := f.Reconcile(t.Context(), filing.Policy{Kinds: []friction.Kind{friction.KindError}, Since: digestDate})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Retry: 1}, rep)
}

func TestWorkaroundSentenceBoundary(t *testing.T) {
	const sentence = "Workaround:切换打印机。"
	sig := friction.Signal{
		Kind: friction.KindWorkaround, Detector: "workaround", Label: "workaround",
		SubjectID: "claude:s1", SubjectKind: friction.SubjectSession, Ordinal: new(4),
		Text: friction.TruncateWithMarker(sentence+strings.Repeat("字", 200), 200),
	}
	f, _ := newFiler(t, katatest.New(t), katatest.DefaultProjectName, sig)
	req, err := f.Preview(t.Context(), sig.Fingerprint())
	require.NoError(t, err)
	assert.Contains(t, req.Body, sentence+friction.TruncatedMarker)
}

type hookFindKata struct {
	filing.Kata
	onFind func(fp string)
}

func (k *hookFindKata) FindByMetadata(ctx context.Context, key, value string) ([]kata.Issue, error) {
	if k.onFind != nil {
		k.onFind(value)
	}
	return k.Kata.FindByMetadata(ctx, key, value)
}

func TestReconcileSkipsPatternDeletedDuringFindWithoutBurningQuotaOrState(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "claude:s1", "proj")
	dbtest.SeedSession(t, d, "claude:s2", "proj")
	sig1 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "alpha failure", Ordinal: new(1),
	}
	sig2 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s2", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "beta failure", Ordinal: new(1),
	}
	snap, err := review.EncodeSnapshot(review.Snapshot{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: []friction.Signal{sig1, sig2}, SessionsScanned: 2,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-same",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "claude:s1", Date: digestDate, SubjectKind: friction.SubjectSession},
		{SubjectID: "claude:s2", Date: digestDate, SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: sig2.Fingerprint(), Kind: "error", Title: sig2.Title(), Date: digestDate, SubjectID: "claude:s2", Ordinal: sig2.Ordinal, Occurrences: 1},
		{Fingerprint: sig1.Fingerprint(), Kind: "error", Title: sig1.Title(), Date: digestDate, SubjectID: "claude:s1", Ordinal: sig1.Ordinal, Occurrences: 1},
	}))

	// Trash the first candidate during its FindByMetadata call.
	var firstFP string
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{
		Kata: &hookFindKata{
			Kata: conn,
			onFind: func(fp string) {
				if firstFP != "" {
					return
				}
				firstFP = fp
				if fp == sig1.Fingerprint() {
					_, err := d.SoftDeleteSessions(t.Context(), []string{"claude:s1"})
					require.NoError(t, err)
				} else {
					_, err := d.SoftDeleteSessions(t.Context(), []string{"claude:s2"})
					require.NoError(t, err)
				}
			},
		},
		Store: d,
		Now:   func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}

	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 1, MaxNew: 1, Since: digestDate,
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep,
		"concurrently trashed pattern must be skipped cleanly without failing or burning MaxNew")

	var orphanState int
	require.NoError(t, d.Reader().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM friction_filing_state WHERE fingerprint = ?`, firstFP,
	).Scan(&orphanState))
	assert.Zero(t, orphanState)
}

func TestReconcileReloadsSnapshotWhenRevisionBumpsWithSameRunID(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "claude:s1", "proj")
	dbtest.SeedSession(t, d, "claude:s2", "proj")
	sig1 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(1),
		Evidence: "SECRET-S1-EVIDENCE",
	}
	sig2 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s2", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(2),
		Evidence: "KEEP-S2-EVIDENCE",
	}
	snap, err := review.EncodeSnapshot(review.Snapshot{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: []friction.Signal{sig1, sig2}, SessionsScanned: 2,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "same-run-id",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "claude:s1", Date: digestDate, SubjectKind: friction.SubjectSession},
		{SubjectID: "claude:s2", Date: digestDate, SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: sig2.Fingerprint(), Kind: "error", Title: sig2.Title(), Date: digestDate, SubjectID: "claude:s2", Ordinal: sig2.Ordinal, Occurrences: 1},
		{Fingerprint: sig1.Fingerprint(), Kind: "error", Title: sig1.Title(), Date: digestDate, SubjectID: "claude:s1", Ordinal: sig1.Ordinal, Occurrences: 1},
	}))

	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{
		Kata:  conn,
		Store: d,
		Now:   func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	// Prime the digest cache at revision 1.
	reqBefore, err := f.Preview(t.Context(), sig1.Fingerprint())
	require.NoError(t, err)
	assert.Contains(t, reqBefore.Body, "claude:s1")

	// Trash s1: revision bumps to 2 while RunID stays "same-run-id".
	_, err = d.SoftDeleteSessions(t.Context(), []string{"claude:s1"})
	require.NoError(t, err)
	reqAfter, err := f.Preview(t.Context(), sig1.Fingerprint())
	require.NoError(t, err)
	assert.NotContains(t, reqAfter.Body, "claude:s1")
	assert.NotContains(t, reqAfter.Body, "SECRET-S1-EVIDENCE")
	assert.Contains(t, reqAfter.Body, "claude:s2")
}

type hookGetDigestStore struct {
	*archivedb.DB
	onGet func(date string)
}

func (s *hookGetDigestStore) GetFrictionDigest(ctx context.Context, date string) (*frictiondb.FrictionDigest, error) {
	if s.onGet != nil {
		s.onGet(date)
	}
	return s.DB.GetFrictionDigest(ctx, date)
}

func TestReconcileReloadsOlderOccurrenceWhenNewestTrashedBeforeLastSignal(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "claude:s-old", "proj")
	dbtest.SeedSession(t, d, "claude:s-new", "proj")

	sigOld := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s-old", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(1),
		Evidence: "OLD-LIVE-EVIDENCE",
	}
	sigNew := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s-new", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(2),
		Evidence: "NEW-TRASHED-EVIDENCE",
	}
	saveOne := func(date string, sig friction.Signal) {
		snap, err := review.EncodeSnapshot(review.Snapshot{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			Signals: []friction.Signal{sig}, SessionsScanned: 1,
		})
		require.NoError(t, err)
		require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
			MarkdownSHA256: "sha", RunID: "run-" + date,
		}, []frictiondb.FrictionDigestSubject{
			{SubjectID: sig.SubjectID, Date: date, SubjectKind: friction.SubjectSession},
		}, []frictiondb.FrictionPatternUpdate{{
			Fingerprint: sig.Fingerprint(), Kind: "error", Title: sig.Title(),
			Date: date, SubjectID: sig.SubjectID, Ordinal: sig.Ordinal, Occurrences: 1,
		}}))
	}
	saveOne("2026-09-14", sigOld)
	saveOne("2026-09-15", sigNew)

	// Trash s-new right as Reconcile loads the 2026-09-15 digest: pattern shifts
	// back to 2026-09-14 (still eligible under MinSessions=1) and must file using
	// s-old rather than marking needs_person.
	trashed := false
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{
		Kata: conn,
		Store: &hookGetDigestStore{
			DB: d,
			onGet: func(date string) {
				if date == "2026-09-15" && !trashed {
					trashed = true
					_, err := d.SoftDeleteSessions(t.Context(), []string{"claude:s-new"})
					require.NoError(t, err)
				}
			},
		},
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}

	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 1, MaxNew: 1, Since: "2026-09-14",
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep)
	row := patternRow(t, d, sigOld.Fingerprint())
	require.NotNil(t, row.Issue, "still-eligible pattern must be filed using the remaining live occurrence")
	assert.Nil(t, row.Filing, "pattern must not be marked needs_person")
	got := mustIssue(t, s, row.Issue.IssueUID)
	assert.Contains(t, got.Body, "claude:s-old")
	assert.NotContains(t, got.Body, "claude:s-new")
	assert.NotContains(t, got.Body, "NEW-TRASHED-EVIDENCE")
}

func TestReconcileSkipsWhenConcurrentTrashDropsBelowMinSessions(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "claude:s1", "proj")
	dbtest.SeedSession(t, d, "claude:s2", "proj")

	sig1 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(1),
		Evidence: "LIVE-S1",
	}
	sig2 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s2", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "shared failure", Ordinal: new(2),
		Evidence: "TRASHED-S2",
	}
	snap, err := review.EncodeSnapshot(review.Snapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: []friction.Signal{sig1, sig2}, SessionsScanned: 2,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "claude:s1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "claude:s2", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: sig1.Fingerprint(), Kind: "error", Title: sig1.Title(), Date: "2026-09-15", SubjectID: "claude:s1", Ordinal: sig1.Ordinal, Occurrences: 1},
		{Fingerprint: sig2.Fingerprint(), Kind: "error", Title: sig2.Title(), Date: "2026-09-15", SubjectID: "claude:s2", Ordinal: sig2.Ordinal, Occurrences: 1},
	}))

	// Trash s2 while Reconcile reads the 2026-09-15 digest: live sessions drop
	// from 2 to 1 (below MinSessions=2), so Reconcile must not file or mark
	// needs_person.
	trashed := false
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{
		Kata: conn,
		Store: &hookGetDigestStore{
			DB: d,
			onGet: func(date string) {
				if date == "2026-09-15" && !trashed {
					trashed = true
					_, err := d.SoftDeleteSessions(t.Context(), []string{"claude:s2"})
					require.NoError(t, err)
				}
			},
		},
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}

	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 1, Since: "2026-09-15",
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{}, rep)
	row := patternRow(t, d, sig1.Fingerprint())
	assert.Nil(t, row.Issue, "pattern dropped below MinSessions must not be filed to Kata")
	assert.Nil(t, row.Filing, "pattern dropped below MinSessions must not be marked needs_person")
	assert.Equal(t, 1, row.SessionCount)
}

type hookLookupKata struct {
	*kata.Conn
	onFind func()
}

func (k *hookLookupKata) FindByMetadata(ctx context.Context, key, value string) ([]kata.Issue, error) {
	matches, err := k.Conn.FindByMetadata(ctx, key, value)
	if k.onFind != nil {
		k.onFind()
	}
	return matches, err
}

func TestReconcileAmbiguousLookupAfterConcurrentTrashDoesNotMarkNeedsPerson(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "claude:s1", "proj")
	dbtest.SeedSession(t, d, "claude:s2", "proj")

	sig1 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "ambiguous failure", Ordinal: new(1),
		Evidence: "LIVE-S1",
	}
	sig2 := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s2", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "ambiguous failure", Ordinal: new(2),
		Evidence: "TRASHED-S2",
	}
	fp := sig1.Fingerprint()
	snap, err := review.EncodeSnapshot(review.Snapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: []friction.Signal{sig1, sig2}, SessionsScanned: 2,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "claude:s1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "claude:s2", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: fp, Kind: "error", Title: sig1.Title(), Date: "2026-09-15", SubjectID: "claude:s1", Ordinal: sig1.Ordinal, Occurrences: 1},
		{Fingerprint: fp, Kind: "error", Title: sig2.Title(), Date: "2026-09-15", SubjectID: "claude:s2", Ordinal: sig2.Ordinal, Occurrences: 1},
	}))

	// Seed two Kata issues with the same fingerprint so FindByMetadata returns
	// two matches (ambiguous).
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	for i := 1; i <= 2; i++ {
		_, err := conn.CreateIssue(t.Context(), fmt.Sprintf("pre-ambig-%d", i), kata.CreateIssue{
			Title:    fmt.Sprintf("duplicate %d", i),
			Body:     "body",
			Metadata: map[string]any{filing.MetadataFingerprint: fp},
		})
		require.NoError(t, err)
	}

	// Trash s2 while FindByMetadata is in flight: live sessions drop from 2 to
	// 1 (below MinSessions=2), so Reconcile must skip without writing
	// needs_person even though FindByMetadata returned 2 candidates.
	trashed := false
	f := &filing.Filer{
		Kata: &hookLookupKata{
			Conn: conn,
			onFind: func() {
				if !trashed {
					trashed = true
					_, err := d.SoftDeleteSessions(t.Context(), []string{"claude:s2"})
					require.NoError(t, err)
				}
			},
		},
		Store: d,
		Now:   func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}

	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 1, Since: "2026-09-15",
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{}, rep)
	row := patternRow(t, d, fp)
	assert.Nil(t, row.Issue, "ineligible pattern must not be linked")
	assert.Nil(t, row.Filing, "ineligible pattern must not be marked needs_person on ambiguous lookup")
	assert.Equal(t, 1, row.SessionCount)
}

func TestReconcileRetryRespectsMinSessionsOnConcurrentTrash(t *testing.T) {
	for _, tc := range []struct {
		name         string
		existingKata int
	}{
		{"single_match", 1},
		{"ambiguous_matches", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := katatest.New(t)
			d := dbtest.OpenTestDB(t)
			dbtest.SeedSession(t, d, "claude:s1", "proj")
			dbtest.SeedSession(t, d, "claude:s2", "proj")

			sig1 := friction.Signal{
				Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
				Detector: "error", ToolName: "Bash", Text: "retry failure", Ordinal: new(1),
				Evidence: "LIVE-S1",
			}
			sig2 := friction.Signal{
				Kind: friction.KindError, SubjectID: "claude:s2", SubjectKind: friction.SubjectSession,
				Detector: "error", ToolName: "Bash", Text: "retry failure", Ordinal: new(2),
				Evidence: "TRASHED-S2",
			}
			fp := sig1.Fingerprint()
			snap, err := review.EncodeSnapshot(review.Snapshot{
				Date: "2026-09-01", Timezone: "UTC", RulesVersion: friction.RulesVersion,
				Signals: []friction.Signal{sig1, sig2}, SessionsScanned: 2,
			})
			require.NoError(t, err)
			require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
				Date: "2026-09-01", Timezone: "UTC", RulesVersion: friction.RulesVersion,
				BuiltAt: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
				SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
				MarkdownSHA256: "sha", RunID: "run-1",
			}, []frictiondb.FrictionDigestSubject{
				{SubjectID: "claude:s1", Date: "2026-09-01", SubjectKind: friction.SubjectSession},
				{SubjectID: "claude:s2", Date: "2026-09-01", SubjectKind: friction.SubjectSession},
			}, []frictiondb.FrictionPatternUpdate{
				{Fingerprint: fp, Kind: "error", Title: sig1.Title(), Date: "2026-09-01", SubjectID: "claude:s1", Ordinal: sig1.Ordinal, Occurrences: 1},
				{Fingerprint: fp, Kind: "error", Title: sig2.Title(), Date: "2026-09-01", SubjectID: "claude:s2", Ordinal: sig2.Ordinal, Occurrences: 1},
			}))

			now := time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC)
			firstFailed := now.Add(-2 * time.Hour)
			nextRetry := now.Add(-time.Minute)
			require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
				Fingerprint:   fp,
				State:         frictiondb.FrictionFilingRetry,
				Attempts:      1,
				FirstFailedAt: &firstFailed,
				NextAttemptAt: &nextRetry,
				LastError:     "transient kata error",
				UpdatedAt:     firstFailed,
			}))

			conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
			for i := 1; i <= tc.existingKata; i++ {
				_, err := conn.CreateIssue(t.Context(), fmt.Sprintf("pre-retry-%d", i), kata.CreateIssue{
					Title:    fmt.Sprintf("existing %d", i),
					Body:     "body",
					Metadata: map[string]any{filing.MetadataFingerprint: fp},
				})
				require.NoError(t, err)
			}

			// Trash s2 while FindByMetadata runs on the retry candidate: live
			// sessions drop from 2 to 1 (below MinSessions=2), so Reconcile
			// must neither link a single match nor mark ambiguous matches
			// needs_person.
			trashed := false
			f := &filing.Filer{
				Kata: &hookLookupKata{
					Conn: conn,
					onFind: func() {
						if !trashed {
							trashed = true
							_, err := d.SoftDeleteSessions(t.Context(), []string{"claude:s2"})
							require.NoError(t, err)
						}
					},
				},
				Store: d,
				Now:   func() time.Time { return now },
			}

			rep, err := f.Reconcile(t.Context(), filing.Policy{
				Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 1, Since: "2026-09-15",
			})
			require.NoError(t, err)
			assert.Equal(t, filing.ReconcileReport{}, rep)
			row := patternRow(t, d, fp)
			assert.Nil(t, row.Issue, "retry dropped below MinSessions must not link a Kata issue")
			require.NotNil(t, row.Filing)
			assert.Equal(t, frictiondb.FrictionFilingRetry, row.Filing.State, "retry dropped below MinSessions must not transition to needs_person")
			assert.Equal(t, 1, row.SessionCount)
		})
	}
}

func TestReconcileRetryTransitionsToNeedsPersonWhenDigestRebuiltWithoutSignal(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "claude:s1", "proj")
	dbtest.SeedSession(t, d, "claude:s2", "proj")

	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "missing signal error", Ordinal: new(1),
	}
	fp := sig.Fingerprint()
	// Save a digest whose snapshot was rebuilt without the matching signal,
	// while the pattern row itself remains live and eligible.
	snap, err := review.EncodeSnapshot(review.Snapshot{
		Date: "2026-09-01", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: []friction.Signal{}, SessionsScanned: 2,
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2026-09-01", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "claude:s1", Date: "2026-09-01", SubjectKind: friction.SubjectSession},
		{SubjectID: "claude:s2", Date: "2026-09-01", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: fp, Kind: "error", Title: sig.Title(), Date: "2026-09-01", SubjectID: "claude:s1", Ordinal: sig.Ordinal, Occurrences: 1},
		{Fingerprint: fp, Kind: "error", Title: sig.Title(), Date: "2026-09-01", SubjectID: "claude:s2", Ordinal: sig.Ordinal, Occurrences: 1},
	}))

	now := time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC)
	firstFailed := now.Add(-15 * 24 * time.Hour)
	nextRetry := now.Add(-time.Minute)
	require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
		Fingerprint:   fp,
		State:         frictiondb.FrictionFilingRetry,
		Attempts:      5,
		FirstFailedAt: &firstFailed,
		NextAttemptAt: &nextRetry,
		LastError:     "previous failure",
		UpdatedAt:     firstFailed,
	}))

	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{
		Kata:  conn,
		Store: d,
		Now:   func() time.Time { return now },
	}
	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 1, Since: "2026-09-15",
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{NeedsPerson: 1}, rep)
	row := patternRow(t, d, fp)
	require.NotNil(t, row.Filing)
	assert.Equal(t, frictiondb.FrictionFilingNeedsPerson, row.Filing.State, "aged retry whose pattern still exists without a matching digest signal must escalate to needs_person")
}

func TestReconcileDefersWhenPatternChangesAcrossAllReloadAttempts(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	var (
		sigs     []friction.Signal
		subjects []frictiondb.FrictionDigestSubject
		updates  []frictiondb.FrictionPatternUpdate
	)
	for i := 1; i <= 5; i++ {
		sid := fmt.Sprintf("claude:s%d", i)
		dbtest.SeedSession(t, d, sid, "proj")
		sig := friction.Signal{
			Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
			Detector: "error", ToolName: "Bash", Text: "repeated churn failure",
			Ordinal: new(i), Evidence: fmt.Sprintf("EVIDENCE-%d", i),
			OccurredAt: time.Date(2026, 9, 15, 10, i, 0, 0, time.UTC),
		}
		sigs = append(sigs, sig)
		subjects = append(subjects, frictiondb.FrictionDigestSubject{
			SubjectID: sid, Date: "2026-09-15", SubjectKind: friction.SubjectSession,
		})
		updates = append(updates, frictiondb.FrictionPatternUpdate{
			Fingerprint: sig.Fingerprint(), Kind: "error", Title: sig.Title(),
			Date: "2026-09-15", SubjectID: sid, Ordinal: sig.Ordinal, Occurrences: 1,
		})
	}
	fp := sigs[0].Fingerprint()
	snap, err := review.EncodeSnapshot(review.Snapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: sigs, SessionsScanned: len(sigs),
	})
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: len(sigs),
		SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
		MarkdownSHA256: "sha", RunID: "run-1",
	}, subjects, updates))

	// Trash the current last_subject_id on each GetFrictionDigest call so all
	// 3 reload attempts see a concurrent change. Reconcile must defer instead
	// of filing an issue quoting an already-trashed session.
	trashOrder := []string{"claude:s5", "claude:s4", "claude:s3"}
	trashIdx := 0
	hookStore := &hookDigestStore{
		Store: d,
		afterGetDigest: func() {
			if trashIdx < len(trashOrder) {
				id := trashOrder[trashIdx]
				trashIdx++
				_, err := d.SoftDeleteSessions(t.Context(), []string{id})
				require.NoError(t, err)
			}
		},
	}

	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{Kata: conn, Store: hookStore}
	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 1, Since: "2026-09-15",
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{}, rep, "exhausted concurrent reload retries must defer rather than filing a trashed session")
	row := patternRow(t, d, fp)
	assert.Nil(t, row.Issue, "no Kata issue may be created quoting a trashed session")
	assert.Nil(t, row.Filing, "deferring on concurrent churn must not mark needs_person")
}

func TestReconcileDefersWithoutConsumingMaxNewWhenTrashesPrecedeDigestReads(t *testing.T) {
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)

	// Pattern A spans 5 dates (09-11..09-15); 3 Trashes right before each
	// digest read move last_seen_date backward on every retry attempt.
	dates := []string{"2026-09-11", "2026-09-12", "2026-09-13", "2026-09-14", "2026-09-15"}
	var fpA string
	for i, date := range dates {
		sid := fmt.Sprintf("claude:a%d", i+1)
		dbtest.SeedSession(t, d, sid, "proj")
		sig := friction.Signal{
			Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
			Detector: "error", ToolName: "Bash", Text: "multi-day churn failure",
			Ordinal: new(1), Evidence: fmt.Sprintf("EVIDENCE-A-%d", i+1),
			OccurredAt: time.Date(2026, 9, 11+i, 10, 0, 0, 0, time.UTC),
		}
		fpA = sig.Fingerprint()
		sigs := []friction.Signal{sig}
		subjects := []frictiondb.FrictionDigestSubject{
			{SubjectID: sid, Date: date, SubjectKind: friction.SubjectSession},
		}
		updates := []frictiondb.FrictionPatternUpdate{{
			Fingerprint: fpA, Kind: "error", Title: sig.Title(),
			Date: date, SubjectID: sid, Ordinal: sig.Ordinal, Occurrences: 1,
		}}

		// Pattern B is a second eligible pattern on the latest date with fewer
		// sessions (2 < 5), so Reconcile attempts Pattern A first.
		if date == "2026-09-15" {
			for j := 1; j <= 2; j++ {
				bsid := fmt.Sprintf("claude:b%d", j)
				dbtest.SeedSession(t, d, bsid, "proj")
				bsig := friction.Signal{
					Kind: friction.KindError, SubjectID: bsid, SubjectKind: friction.SubjectSession,
					Detector: "error", ToolName: "Read", Text: "stable eligible failure",
					Ordinal: new(j), Evidence: fmt.Sprintf("EVIDENCE-B-%d", j),
					OccurredAt: time.Date(2026, 9, 15, 11, j, 0, 0, time.UTC),
				}
				sigs = append(sigs, bsig)
				subjects = append(subjects, frictiondb.FrictionDigestSubject{
					SubjectID: bsid, Date: date, SubjectKind: friction.SubjectSession,
				})
				updates = append(updates, frictiondb.FrictionPatternUpdate{
					Fingerprint: bsig.Fingerprint(), Kind: "error", Title: bsig.Title(),
					Date: date, SubjectID: bsid, Ordinal: bsig.Ordinal, Occurrences: 1,
				})
			}
		}
		snap, err := review.EncodeSnapshot(review.Snapshot{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			Signals: sigs, SessionsScanned: len(subjects),
		})
		require.NoError(t, err)
		require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, i, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: len(subjects),
			SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
			MarkdownSHA256: "sha", RunID: "run-" + date,
		}, subjects, updates))
	}
	fpB := (friction.Signal{
		Kind: friction.KindError, Detector: "error", ToolName: "Read", Text: "stable eligible failure",
	}).Fingerprint()

	// Trash Pattern A's newest session immediately BEFORE each digest read so
	// lastSignal returns ErrPatternNotFound on all 3 attempts while Pattern A's
	// last_seen_date and last_subject_id move backward.
	trashByDate := map[string]string{
		"2026-09-15": "claude:a5",
		"2026-09-14": "claude:a4",
		"2026-09-13": "claude:a3",
	}
	hookStore := &hookDigestStore{
		Store: d,
		beforeGetDigest: func(date string) {
			if id, ok := trashByDate[date]; ok {
				delete(trashByDate, date)
				_, err := d.SoftDeleteSessions(t.Context(), []string{id})
				require.NoError(t, err)
			}
		},
	}

	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{Kata: conn, Store: hookStore}
	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 1, Since: "2026-09-11",
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep, "deferring Pattern A must not consume MaxNew or block Pattern B")
	rowA := patternRow(t, d, fpA)
	assert.Nil(t, rowA.Issue, "Pattern A must not be filed during concurrent churn")
	assert.Nil(t, rowA.Filing, "Pattern A must defer without marking needs_person")
	rowB := patternRow(t, d, fpB)
	require.NotNil(t, rowB.Issue, "Pattern B must be filed within MaxNew=1")
}

type hookDigestStore struct {
	filing.Store
	beforeGetDigest func(date string)
	afterGetDigest  func()
}

func (h *hookDigestStore) GetFrictionDigest(ctx context.Context, date string) (*frictiondb.FrictionDigest, error) {
	if h.beforeGetDigest != nil {
		h.beforeGetDigest(date)
	}
	got, err := h.Store.GetFrictionDigest(ctx, date)
	if err == nil && h.afterGetDigest != nil {
		h.afterGetDigest()
	}
	return got, err
}

func TestFileReloadsWhenOccurrenceOrOrdinalShrinksDuringDigestRead(t *testing.T) {
	t.Parallel()
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)
	const date = "2026-09-15"
	const sid = "claude:same-sess-occ"
	dbtest.SeedSession(t, d, sid, "proj")

	sharedPrefix := "shared failure: " + strings.Repeat("x", 70) + " "
	keepSig := friction.Signal{
		Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: sharedPrefix + "KEEP-EVIDENCE",
		Ordinal: new(1), Seq: 0,
	}
	dropSig := friction.Signal{
		Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: sharedPrefix + "REMOVED-EVIDENCE",
		Ordinal: new(3), Seq: 1,
	}
	fp := keepSig.Fingerprint()
	require.Equal(t, fp, dropSig.Fingerprint())

	save := func(sigs []friction.Signal, lastOrd *int, occ int, rev int) {
		t.Helper()
		snap, err := review.EncodeSnapshot(review.Snapshot{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			Signals: sigs, SessionsScanned: 1,
		})
		require.NoError(t, err)
		require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, rev, 0, 0, 0, time.UTC), Revision: rev, SessionsScanned: 1,
			SnapshotJSON: snap, SummaryJSON: []byte("{}"), Markdown: []byte("# d"),
			MarkdownSHA256: "sha", RunID: "run",
		}, []frictiondb.FrictionDigestSubject{{SubjectID: sid, Date: date, SubjectKind: friction.SubjectSession}},
			[]frictiondb.FrictionPatternUpdate{{
				Fingerprint: fp, Kind: "error", Title: keepSig.Title(),
				Date: date, SubjectID: sid, Ordinal: lastOrd, Occurrences: occ,
			}}))
	}
	save([]friction.Signal{keepSig, dropSig}, new(3), 2, 1)

	calls := 0
	hookStore := &hookDigestStore{
		Store: d,
		afterGetDigest: func() {
			calls++
			// On the second GetFrictionDigest (the final pre-create read),
			// remove ordinal 3 so OccurrenceCount drops 2->1 and LastOrdinal
			// moves 3->1 while SessionCount/LastSeenDate/LastSubjectID stay unchanged.
			if calls == 2 {
				_, err := d.Writer().ExecContext(t.Context(), `
					UPDATE friction_patterns
					SET occurrence_count = 1, last_ordinal = 1
					WHERE fingerprint = ?`, fp)
				require.NoError(t, err)
				snap, err := review.EncodeSnapshot(review.Snapshot{
					Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					Signals: []friction.Signal{keepSig}, SessionsScanned: 1,
				})
				require.NoError(t, err)
				_, err = d.Writer().ExecContext(t.Context(), `
					UPDATE friction_digests
					SET snapshot_json = ?, revision = 2
					WHERE date = ?`, string(snap), date)
				require.NoError(t, err)
			}
		},
	}

	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{Kata: conn, Store: hookStore, PublicURL: "https://av.example.test"}
	_, err := f.File(t.Context(), fp)
	require.NoError(t, err)

	reqs := s.RequestsMatching(http.MethodPost, "/issues")
	require.Len(t, reqs, 1)
	assert.NotContains(t, string(reqs[0].Body), "REMOVED-EVIDENCE")
	assert.NotContains(t, string(reqs[0].Body), "msg=3")
	assert.Contains(t, string(reqs[0].Body), "KEEP-EVIDENCE")
	assert.Contains(t, string(reqs[0].Body), "msg=1")
}
