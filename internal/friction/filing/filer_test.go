package filing_test

import (
	"cmp"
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
	"go.kenn.io/agentsview/internal/db"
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
	var (
		patterns []frictiondb.FrictionPatternUpdate
		subjects []frictiondb.FrictionDigestSubject
		seenSub  = map[string]bool{}
	)
	for _, sig := range sigs {
		kind := cmp.Or(sig.SubjectKind, friction.SubjectSession)
		if !seenSub[sig.SubjectID] {
			seenSub[sig.SubjectID] = true
			if kind == friction.SubjectSession {
				existing, err := d.GetSession(t.Context(), sig.SubjectID)
				require.NoError(t, err)
				if existing == nil {
					dbtest.SeedSession(t, d, sig.SubjectID, "proj")
				}
			} else {
				subjects = append(subjects, frictiondb.FrictionDigestSubject{
					SubjectID: sig.SubjectID, Date: date, SubjectKind: kind,
				})
			}
		}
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
	}, subjects, patterns))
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

func TestFileAndReconcileSkipDeletedAndTrashedSessions(t *testing.T) {
	errA := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: friction.DetectorError, ToolName: "Bash", Ordinal: new(2),
		Text: "fatal: private token leak in command output",
	}
	errB := errA
	errB.SubjectID = "claude:s2"
	errB.Ordinal = new(5)
	fp := errA.Fingerprint()

	t.Run("permanent_delete_removes_digest_text_and_blocks_filing", func(t *testing.T) {
		s := katatest.New(t)
		f, d := newFiler(t, s, katatest.DefaultProjectName, errA, errB)
		for _, id := range []string{"claude:s1", "claude:s2"} {
			_, err := d.Writer().Exec(t.Context(),
				`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
				id, digestDate)
			require.NoError(t, err)
		}
		require.NoError(t, d.DeleteSession(t.Context(), "claude:s1"))
		require.NoError(t, d.DeleteSession(t.Context(), "claude:s2"))

		digest, err := d.GetFrictionDigest(t.Context(), digestDate)
		require.NoError(t, err)
		require.NotNil(t, digest)
		assert.NotContains(t, string(digest.SnapshotJSON), "private token leak")
		assert.NotContains(t, string(digest.Markdown), "private token leak")

		patterns, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
		require.NoError(t, err)
		assert.Empty(t, patterns)

		_, err = f.Preview(t.Context(), fp)
		require.ErrorIs(t, err, filing.ErrPatternNotFound)
		_, err = f.File(t.Context(), fp)
		require.ErrorIs(t, err, filing.ErrPatternNotFound)
		rep, err := f.Reconcile(t.Context(), filing.Policy{Kinds: friction.FileableKinds, Since: digestDate, MinSessions: 2})
		require.NoError(t, err)
		assert.Zero(t, rep)
		assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
	})

	t.Run("trashed_sessions_are_hidden_and_not_filed_until_restored", func(t *testing.T) {
		s := katatest.New(t)
		f, d := newFiler(t, s, katatest.DefaultProjectName, errA, errB)
		for _, id := range []string{"claude:s1", "claude:s2"} {
			_, err := d.Writer().Exec(t.Context(),
				`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
				id, digestDate)
			require.NoError(t, err)
		}
		require.NoError(t, d.UpdateSessionSignals(t.Context(), "claude:s1", db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{
				RulesVersion: friction.RulesVersion,
				Hash:         "s1",
				Findings: []db.FrictionFinding{{
					SessionID: "claude:s1", Kind: string(errA.Kind), Detector: errA.Detector,
					MessageOrdinal: errA.Ordinal, ToolName: errA.ToolName, Text: errA.Text,
					Title: errA.Title(), Fingerprint: errA.Fingerprint(), Seq: 0, RulesVersion: friction.RulesVersion,
				}},
			},
		}))
		require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:s1"))
		require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:s2"))

		patterns, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
		require.NoError(t, err)
		assert.Empty(t, patterns)

		_, err = f.Preview(t.Context(), fp)
		require.ErrorIs(t, err, filing.ErrPatternNotFound)
		_, err = f.File(t.Context(), fp)
		require.ErrorIs(t, err, filing.ErrPatternNotFound)
		rep, err := f.Reconcile(t.Context(), filing.Policy{Kinds: friction.FileableKinds, Since: digestDate, MinSessions: 1})
		require.NoError(t, err)
		assert.Zero(t, rep)
		assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))

		// Restoring one session makes the pattern visible and fileable again,
		// quoting only the restored session.
		_, err = d.RestoreSession(t.Context(), "claude:s1")
		require.NoError(t, err)
		req, err := f.Preview(t.Context(), fp)
		require.NoError(t, err)
		assert.Contains(t, req.Body, "Session: claude:s1")
		assert.NotContains(t, req.Body, "claude:s2")
	})

	t.Run("partial_trash_quotes_only_surviving_live_session", func(t *testing.T) {
		prefix := strings.Repeat("a", 80)
		liveSig := friction.Signal{
			Kind: friction.KindError, SubjectID: "claude:live", SubjectKind: friction.SubjectSession,
			Detector: friction.DetectorError, ToolName: "Bash", Ordinal: new(3),
			Text: prefix + " SAFE_TEXT",
		}
		deletedSig := liveSig
		deletedSig.SubjectID = "claude:gone"
		deletedSig.Ordinal = new(7)
		deletedSig.Text = prefix + " PRIVATE_TEXT"
		require.Equal(t, liveSig.Fingerprint(), deletedSig.Fingerprint())

		s := katatest.New(t)
		f, d := newFiler(t, s, katatest.DefaultProjectName, liveSig, deletedSig)
		for _, id := range []string{"claude:live", "claude:gone"} {
			_, err := d.Writer().Exec(t.Context(),
				`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
				id, digestDate)
			require.NoError(t, err)
		}
		require.NoError(t, d.UpdateSessionSignals(t.Context(), "claude:live", db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{
				RulesVersion: friction.RulesVersion,
				Hash:         "live",
				Findings: []db.FrictionFinding{{
					SessionID: "claude:live", Kind: string(liveSig.Kind), Detector: liveSig.Detector,
					MessageOrdinal: liveSig.Ordinal, ToolName: liveSig.ToolName, Text: liveSig.Text,
					Title: liveSig.Title(), Fingerprint: liveSig.Fingerprint(), Seq: 0, RulesVersion: friction.RulesVersion,
				}},
			},
		}))
		require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:gone"))
		res, err := f.File(t.Context(), liveSig.Fingerprint())
		require.NoError(t, err)
		assert.True(t, res.Created)
		is := mustIssue(t, s, res.Link.IssueUID)
		assert.Contains(t, is.Body, "Session: claude:live")
		assert.Contains(t, is.Body, "SAFE_TEXT")
		assert.NotContains(t, is.Body, "PRIVATE_TEXT")
		assert.NotContains(t, is.Body, "claude:gone")
	})

	t.Run("partial_trash_falls_back_to_earlier_digest_with_live_session", func(t *testing.T) {
		const earlierDate = "2026-09-13"
		prefix := strings.Repeat("b", 80)
		earlierLive := friction.Signal{
			Kind: friction.KindError, SubjectID: "claude:day1", SubjectKind: friction.SubjectSession,
			Detector: friction.DetectorError, ToolName: "Bash", Ordinal: new(2),
			Text: prefix + " DAY1_SAFE",
		}
		laterTrashed := earlierLive
		laterTrashed.SubjectID = "claude:day2"
		laterTrashed.Ordinal = new(6)
		laterTrashed.Text = prefix + " DAY2_PRIVATE"
		require.Equal(t, earlierLive.Fingerprint(), laterTrashed.Fingerprint())

		s := katatest.New(t)
		d := dbtest.OpenTestDB(t)
		conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
		f := &filing.Filer{
			Kata: conn, Store: d, PublicURL: "https://av.example.test/base",
			Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
		}
		seedDigestRevision(t, d, earlierDate, 1, earlierLive)
		_, err := d.Writer().Exec(t.Context(),
			`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
			"claude:day1", earlierDate)
		require.NoError(t, err)
		seedDigestRevision(t, d, digestDate, 1, laterTrashed)
		_, err = d.Writer().Exec(t.Context(),
			`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
			"claude:day2", digestDate)
		require.NoError(t, err)
		require.NoError(t, d.UpdateSessionSignals(t.Context(), "claude:day1", db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{
				RulesVersion: friction.RulesVersion,
				Hash:         "day1",
				Findings: []db.FrictionFinding{{
					SessionID: "claude:day1", Kind: string(earlierLive.Kind), Detector: earlierLive.Detector,
					MessageOrdinal: earlierLive.Ordinal, ToolName: earlierLive.ToolName, Text: earlierLive.Text,
					Title: earlierLive.Title(), Fingerprint: earlierLive.Fingerprint(), Seq: 0, RulesVersion: friction.RulesVersion,
				}},
			},
		}))
		require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:day2"))

		req, err := f.Preview(t.Context(), earlierLive.Fingerprint())
		require.NoError(t, err)
		assert.Contains(t, req.Body, "on "+earlierDate)
		assert.Contains(t, req.Body, "Session: claude:day1")
		assert.Contains(t, req.Body, "DAY1_SAFE")
		assert.NotContains(t, req.Body, "DAY2_PRIVATE")
		assert.NotContains(t, req.Body, "claude:day2")
	})

	t.Run("pre_upgrade_orphan_digest_without_session_row_is_not_filed", func(t *testing.T) {
		s := katatest.New(t)
		f, d := newFiler(t, s, katatest.DefaultProjectName, errA)
		_, err := d.Writer().Exec(t.Context(), `DELETE FROM sessions WHERE id = ?`, "claude:s1")
		require.NoError(t, err)

		patterns, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
		require.NoError(t, err)
		assert.Empty(t, patterns)
		_, err = f.File(t.Context(), fp)
		require.ErrorIs(t, err, filing.ErrPatternNotFound)
		assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
	})

	t.Run("trashed_recent_session_cannot_qualify_old_pattern_for_since_or_min_sessions", func(t *testing.T) {
		const (
			oldDate    = "2026-09-01"
			cutoffDate = "2026-09-09"
			recentDate = "2026-09-14"
		)
		oldSig := friction.Signal{
			Kind: friction.KindError, SubjectID: "claude:old", SubjectKind: friction.SubjectSession,
			Detector: friction.DetectorError, ToolName: "Bash", Ordinal: new(2),
			Text: "fatal: flaky build step",
		}
		recentSig := oldSig
		recentSig.SubjectID = "claude:recent"
		recentSig.Ordinal = new(5)

		s := katatest.New(t)
		d := dbtest.OpenTestDB(t)
		conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
		f := &filing.Filer{
			Kata: conn, Store: d, PublicURL: "https://av.example.test/base",
			Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
		}
		seedDigestRevision(t, d, oldDate, 1, oldSig)
		seedDigestRevision(t, d, recentDate, 1, recentSig)
		for _, item := range []struct {
			sig  friction.Signal
			date string
		}{{oldSig, oldDate}, {recentSig, recentDate}} {
			_, err := d.Writer().Exec(t.Context(),
				`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
				item.sig.SubjectID, item.date)
			require.NoError(t, err)
			require.NoError(t, d.UpdateSessionSignals(t.Context(), item.sig.SubjectID, db.SessionSignalUpdate{
				Friction: &db.SessionFrictionUpdate{
					RulesVersion: friction.RulesVersion,
					Hash:         item.sig.SubjectID,
					Findings: []db.FrictionFinding{{
						SessionID: item.sig.SubjectID, Kind: string(item.sig.Kind), Detector: item.sig.Detector,
						MessageOrdinal: item.sig.Ordinal, ToolName: item.sig.ToolName, Text: item.sig.Text,
						Title: item.sig.Title(), Fingerprint: item.sig.Fingerprint(), Seq: 0, RulesVersion: friction.RulesVersion,
					}},
				},
			}))
		}
		require.NoError(t, d.SoftDeleteSession(t.Context(), "claude:recent"))

		// Since=2026-09-09 and MinSessions=2 must both exclude the pattern now
		// that only the 2026-09-01 session is live.
		rows, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{Since: cutoffDate})
		require.NoError(t, err)
		assert.Empty(t, rows)
		rows, _, err = d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{MinSessions: 2})
		require.NoError(t, err)
		assert.Empty(t, rows)

		// Unfiltered listing reflects only the surviving live session.
		rows, _, err = d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, 1, rows[0].SessionCount)
		assert.Equal(t, 1, rows[0].OccurrenceCount)
		assert.Equal(t, oldDate, rows[0].LastSeenDate)
		assert.Equal(t, "claude:old", rows[0].LastSubjectID)

		rep, err := f.Reconcile(t.Context(), filing.Policy{Kinds: friction.FileableKinds, Since: cutoffDate, MinSessions: 2})
		require.NoError(t, err)
		assert.Zero(t, rep)
		assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
	})

	t.Run("permanent_delete_preserves_explicit_filing_pause", func(t *testing.T) {
		s := katatest.New(t)
		_, d := newFiler(t, s, katatest.DefaultProjectName, errA)
		_, err := d.Writer().Exec(t.Context(),
			`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
			"claude:s1", digestDate)
		require.NoError(t, err)
		require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
			Fingerprint: fp, State: frictiondb.FrictionFilingPaused, UpdatedAt: time.Now().UTC(),
		}))
		require.NoError(t, d.DeleteSession(t.Context(), "claude:s1"))

		var state string
		require.NoError(t, d.Reader().QueryRowContext(t.Context(),
			`SELECT state FROM friction_filing_state WHERE fingerprint = ?`, fp,
		).Scan(&state))
		assert.Equal(t, frictiondb.FrictionFilingPaused, state)
	})
}

type trashDuringLookup struct {
	filing.Kata
	trash func()
}

func (k *trashDuringLookup) FindByMetadata(ctx context.Context, key, value string) ([]kata.Issue, error) {
	out, err := k.Kata.FindByMetadata(ctx, key, value)
	if k.trash != nil {
		k.trash()
		k.trash = nil
	}
	return out, err
}

func TestFileAbortsWhenSessionIsTrashedDuringKataLookup(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	f.Kata = &trashDuringLookup{
		Kata: f.Kata,
		trash: func() {
			require.NoError(t, d.SoftDeleteSession(t.Context(), correction.SubjectID))
		},
	}

	_, err := f.File(t.Context(), correction.Fingerprint())
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"),
		"issue creation must be aborted when the quoted session is trashed mid-flight")
}

func TestReconcileAbortsWhenConcurrentTrashDropsBelowMinSessions(t *testing.T) {
	s := katatest.New(t)
	sig1 := toolError("go: cannot find main module", "claude:s1")
	sig1.OccurredAt = time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	sig2 := toolError("go: cannot find main module", "claude:s2")
	sig2.OccurredAt = time.Date(2026, 9, 14, 11, 0, 0, 0, time.UTC)
	f, d := newFiler(t, s, katatest.DefaultProjectName, sig1, sig2)
	for _, id := range []string{sig1.SubjectID, sig2.SubjectID} {
		_, err := d.Writer().Exec(t.Context(),
			`INSERT INTO friction_digest_sessions (subject_id, date, subject_kind) VALUES (?, ?, 'session')`,
			id, digestDate)
		require.NoError(t, err)
	}

	// Trash the OTHER session (s1) during FindByMetadata while the quoted
	// session (s2) stays live, dropping effective session_count from 2 to 1.
	f.Kata = &trashDuringLookup{
		Kata: f.Kata,
		trash: func() {
			require.NoError(t, d.SoftDeleteSession(t.Context(), sig1.SubjectID))
		},
	}

	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds:       []friction.Kind{friction.KindError},
		Since:       digestDate,
		MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep.Created)
	assert.Zero(t, rep.NeedsPerson)
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"),
		"auto-filing must abort when concurrent trash drops session count below min_sessions")
}
