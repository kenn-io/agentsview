package extract

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
)

func newTestArchive(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	return d
}

// seedSession stores an ended, extractable session with the given messages.
func seedSession(t *testing.T, d *db.DB, id string, msgs []db.Message, mutate func(*db.Session)) {
	t.Helper()
	ended := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	s := db.Session{
		ID:           id,
		Project:      "proj",
		Machine:      "local",
		Agent:        "claude",
		Cwd:          "/work/proj",
		GitBranch:    "main",
		EndedAt:      &ended,
		MessageCount: len(msgs),
	}
	if mutate != nil {
		mutate(&s)
	}
	for i := range msgs {
		msgs[i].Ordinal = i
	}
	seedSessionRows(t, d, s, msgs)
}

// endedAgo backdates a fixture session's end time. The backlog is walked
// newest ended first, so a test that inspects whichever session a pass
// reaches first states which one that is by ending it most recently, instead
// of resting on the session-id tiebreak between equal end times.
func endedAgo(ago time.Duration) func(*db.Session) {
	return func(s *db.Session) {
		ended := time.Now().Add(-ago).UTC().
			Format("2006-01-02T15:04:05.000Z")
		s.EndedAt = &ended
	}
}

// seedSessionRows stores the session and its message rows keeping the
// ordinals the caller assigned, so tests can model transcripts whose ingest
// filtering left ordinal gaps.
func seedSessionRows(t *testing.T, d *db.DB, s db.Session, msgs []db.Message) {
	t.Helper()

	id := s.ID
	if err := d.UpsertSession(t.Context(), s); err != nil {
		require.FailNowf(t, "test failed", "seeding session %s: %v", id, err)
	}
	for i := range msgs {
		msgs[i].SessionID = id
	}
	if len(msgs) > 0 {
		if err := d.InsertMessages(t.Context(), msgs); err != nil {
			require.FailNowf(t, "test failed", "seeding messages for %s: %v", id, err)
		}
	}
	// Extraction requires a current clean secret scan, not just a zero
	// leak count.
	if err := d.ReplaceSessionSecretFindings(t.Context(),
		id, nil, 0, secrets.RulesVersion(),
	); err != nil {
		require.FailNowf(t, "test failed", "stamping secret scan for %s: %v", id, err)
	}
	backdateSessionWrite(t, d)
}

func updateSessionWrite(t *testing.T, d *db.DB, offset string) {
	t.Helper()
	err := d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', ?)", offset)
		return err
	})
	require.NoError(t, err, "updating session fixture timestamp")
}

func backdateSessionWrite(t *testing.T, d *db.DB) {
	t.Helper()
	updateSessionWrite(t, d, "-1 second")
}

func settleSessionWrite(t *testing.T, d *db.DB) {
	t.Helper()
	updateSessionWrite(t, d, "+1 second")
}

func markSessionWrite(t *testing.T, d *db.DB) {
	t.Helper()
	updateSessionWrite(t, d, "0 seconds")
}

// growSession appends messages and settles the session the way a sync pass
// followed by a full secret rescan would: the row's message count matches
// the transcript again and the full-scan stamp is restored (the append
// itself revokes it), which also bumps local_modified_at.
func growSession(t *testing.T, d *db.DB, id string, msgs []db.Message, startOrdinal int) {
	t.Helper()

	for i := range msgs {
		msgs[i].SessionID = id
		msgs[i].Ordinal = startOrdinal + i
	}
	if err := d.InsertMessages(t.Context(), msgs); err != nil {
		require.FailNowf(t, "test failed", "growing session %s: %v", id, err)
	}
	session, err := d.GetSessionFull(t.Context(), id)
	if err != nil || session == nil {
		require.FailNowf(t, "test failed", "loading grown session %s: %v", id, err)
	}
	session.MessageCount = startOrdinal + len(msgs)
	if err := d.UpsertSession(t.Context(), *session); err != nil {
		require.FailNowf(t, "test failed", "updating grown session %s: %v", id, err)
	}
	if err := d.ReplaceSessionSecretFindings(t.Context(),
		id, nil, 0, secrets.RulesVersion(),
	); err != nil {
		require.FailNowf(t, "test failed", "re-stamping secret scan for %s: %v", id, err)
	}
	markSessionWrite(t, d)
}

// eligibleExtractableSession returns a *db.Session that passes every
// extractableSession predicate on its own, so each subtest below need only
// break the one predicate it is proving.
func eligibleExtractableSession() *db.Session {
	ended := "2026-09-08T17:00:00Z"
	return &db.Session{
		MessageCount:        1,
		SecretsRulesVersion: secrets.RulesVersion(),
		EndedAt:             &ended,
	}
}

// TestExtractableSession_BackfilledEndedAtNoLongerRejectsLiveHermesSession
// is proof row 10, a named intended consequence of the hermes state.db
// EndedAt back-fill (internal/parser/hermes.go): explicit Recall extraction
// no longer rejects a live hermes session with "has not ended" once its
// EndedAt is back-filled from the newest message, matching what every other
// provider's live sessions already pass. Every other predicate in the
// switch must keep firing on its own terms.
func TestExtractableSession_BackfilledEndedAtNoLongerRejectsLiveHermesSession(t *testing.T) {
	t.Run("set EndedAt is eligible", func(t *testing.T) {
		assert.NoError(t, extractableSession("hermes:open1", eligibleExtractableSession()))
	})

	t.Run("nil EndedAt is still rejected as not ended", func(t *testing.T) {
		s := eligibleExtractableSession()
		s.EndedAt = nil
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has not ended")
	})

	t.Run("empty-string EndedAt is still rejected as not ended", func(t *testing.T) {
		s := eligibleExtractableSession()
		empty := ""
		s.EndedAt = &empty
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has not ended")
	})

	t.Run("trashed still fires ahead of EndedAt", func(t *testing.T) {
		s := eligibleExtractableSession()
		deleted := "2026-09-08T18:00:00Z"
		s.DeletedAt = &deleted
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is trashed")
	})

	t.Run("automated still fires", func(t *testing.T) {
		s := eligibleExtractableSession()
		s.IsAutomated = true
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "automated")
	})

	t.Run("secret findings still fire", func(t *testing.T) {
		s := eligibleExtractableSession()
		s.SecretLeakCount = 1
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "secret findings")
	})

	t.Run("stale scan version still fires", func(t *testing.T) {
		s := eligibleExtractableSession()
		s.SecretsRulesVersion = "stale-version"
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "secret scan")
	})

	t.Run("zero messages still fires", func(t *testing.T) {
		s := eligibleExtractableSession()
		s.MessageCount = 0
		err := extractableSession("hermes:open1", s)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no messages")
	})
}

func turnMessages(pairs ...string) []db.Message {
	msgs := make([]db.Message, 0, len(pairs))
	for i, content := range pairs {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, db.Message{Role: role, Content: content})
	}
	return msgs
}

// callLog records each distillation call's unit text, decoded request, and
// raw request body.
type callLog struct {
	mu       sync.Mutex
	texts    []string
	requests []map[string]any
	bodies   [][]byte
}

func (c *callLog) add(text string, request map[string]any, body []byte) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.texts = append(c.texts, text)
	c.requests = append(c.requests, request)
	c.bodies = append(c.bodies, body)
	return len(c.texts)
}

func (c *callLog) all() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

// byUserText returns the one recorded request whose unit text contains
// marker, with its raw body.
func (c *callLog) byUserText(t *testing.T, marker string) (map[string]any, []byte) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var found map[string]any
	var body []byte
	for i, text := range c.texts {
		if strings.Contains(text, marker) {
			require.Nil(t, found, "more than one request carries %q", marker)
			found, body = c.requests[i], c.bodies[i]
		}
	}
	require.NotNil(t, found, "no request carries %q", marker)
	return found, body
}

func (c *callLog) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.texts)
}

func completionBody(t *testing.T, content string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"choices": []map[string]any{{
			"finish_reason": "stop",
			"message":       map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 3},
	})
	if err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	return string(raw)
}

// modelServer answers each distillation call through respond, which receives
// the unit text and returns a status plus raw response body.
func modelServer(
	t *testing.T, respond func(text string, call int) (int, string),
) (*httptest.Server, *callLog) {
	t.Helper()
	log := &callLog{}
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				assert.Failf(t, "test failed", "reading request: %v", err)
			}
			var payload struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &payload); err != nil {
				assert.Failf(t, "test failed", "decoding request: %v", err)
			}
			var request map[string]any
			if err := json.Unmarshal(body, &request); err != nil {
				assert.Failf(t, "test failed", "decoding request: %v", err)
			}
			text := payload.Messages[len(payload.Messages)-1].Content
			call := log.add(text, request, body)
			status, reply := respond(text, call)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		}))
	t.Cleanup(server.Close)
	return server, log
}

func alwaysEntries(t *testing.T, titles ...string) func(string, int) (int, string) {
	t.Helper()

	return func(string, int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, titles...))
	}
}

func newManager(
	t *testing.T, d *db.DB, serverURL string, mutate func(*ManagerConfig),
) *Manager {
	t.Helper()
	cfg := ManagerConfig{
		DB: d,
		Client: &Client{
			BaseURL:      serverURL,
			Model:        "test-model",
			RetryBackoff: time.Millisecond,
			Request:      RequestShape{MaxTokens: 100},
		},
		Segmenter: TurnsV1{MaxWindowChars: 50000},
		Prompts: map[PromptRole]string{
			RoleIntent: "intent prompt",
			RoleAction: "action prompt",
		},
		Identity:    ModelIdentity{Model: "test-model"},
		QuietPeriod: 10 * time.Minute,
		MaxAttempts: 2,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	m, err := NewManager(cfg)
	if err != nil {
		require.FailNowf(t, "test failed", "NewManager: %v", err)
	}
	return m
}

func TestManagerRunPassExtractsMapsAndActivates(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(text string, _ int) (int, string) {
		content := `{"entries":[{"type":"decision","title":"t",` +
			`"body":"chose sqlite","entities":["sqlite","storage"]}]}`
		return http.StatusOK, completionBody(t, content)
	})
	seedSession(t, d, "sess-1", turnMessages("fix the bug", "done, patched"), nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 1 || result.Failed != 0 {
		require.FailNowf(t, "test failed", "result = %+v, want 1 session, 0 failed", result)
	}
	if result.Units != 2 || result.Entries != 2 {
		require.FailNowf(t, "test failed", "result = %+v, want 2 units, 2 entries", result)
	}
	if log.count() != 2 {
		require.FailNowf(t, "test failed", "model calls = %d, want 2 (intent + action)", log.count())
	}

	entry, err := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-1", 0, 0))
	if err != nil {
		require.FailNowf(t, "test failed", "GetRecallEntry: %v", err)
	}
	if entry == nil {
		require.FailNow(t, "expected entry at deterministic id for unit 0")
	}
	if entry.Type != "decision" || entry.Title != "t" {
		require.FailNowf(t, "test failed", "entry type/title = %s/%s", entry.Type, entry.Title)
	}
	if entry.Body != "chose sqlite\nEntities: sqlite; storage" {
		require.FailNowf(t, "test failed", "entry body = %q, entities must be folded into the body",
			entry.Body)
	}
	if entry.Trigger != "" {
		require.FailNowf(t, "test failed", "trigger = %q, want empty", entry.Trigger)
	}
	if entry.ReviewState != "unreviewed_auto" || entry.Status != "accepted" {
		require.FailNowf(t, "test failed", "review/status = %s/%s", entry.ReviewState, entry.Status)
	}
	if entry.SourceSessionID != "sess-1" ||
		entry.SourceRunID != m.Fingerprint() {
		require.FailNowf(t, "test failed", "provenance = %+v", entry)
	}
	if entry.ExtractorMethod != "turns-v1" || entry.Model != "test-model" {
		require.FailNowf(t, "test failed", "method/model = %s/%s", entry.ExtractorMethod, entry.Model)
	}
	if entry.Project != "proj" || entry.CWD != "/work/proj" ||
		entry.GitBranch != "main" || entry.Agent != "claude" {
		require.FailNowf(t, "test failed", "session context = %+v", entry)
	}
	if len(entry.Evidence) != 1 {
		require.FailNowf(t, "test failed", "evidence rows = %d, want 1", len(entry.Evidence))
	}
	ev := entry.Evidence[0]
	if ev.SessionID != "sess-1" ||
		ev.MessageStartOrdinal != 0 || ev.MessageEndOrdinal != 0 {
		require.FailNowf(t, "test failed", "evidence = %+v, want ordinal range 0-0", ev)
	}

	generations, err := d.ExtractGenerations(ctx)
	if err != nil {
		require.FailNowf(t, "test failed", "ExtractGenerations: %v", err)
	}
	if len(generations) != 1 ||
		generations[0].State != db.ExtractGenerationActive {
		require.FailNowf(t, "test failed", "generations = %+v, want one active", generations)
	}
	if !result.Activated {
		require.FailNow(t, "result must report activation")
	}
}

// TestManagerActivatesOverTransientlyIneligibleUnfinishedSession pins the
// pass-level half of the transient-flux activation contract: a pending row
// whose session reopened is skipped by candidate selection and left alone
// by reconciliation (hard-ineligible only), so no pass can ever finish it.
// maybeActivate must look through it — the eligibility-aware backlog probe
// and the activation transaction's own gates decide — instead of refusing
// on raw pending counts until a session that may never settle does.
func TestManagerActivatesOverTransientlyIneligibleUnfinishedSession(
	t *testing.T,
) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	server, _ := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"), nil)
	seedSession(t, d, "sess-b", turnMessages("second ask", "answer"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := d.EnsureExtractGeneration(ctx, db.ExtractGeneration{
		Fingerprint: m.Fingerprint(), Model: "test-model",
		Segmenter: "turns-v1",
	}); err != nil {
		require.FailNowf(t, "test failed", "ensuring generation: %v", err)
	}
	if _, err := d.UpsertExtractProgress(ctx, db.ExtractProgressUpsert{
		SessionID: "sess-b", Fingerprint: m.Fingerprint(),
		ContentDigest: "dg", UnitsTotal: 2, StampedAt: time.Now(),
	}); err != nil {
		require.FailNowf(t, "test failed", "seeding pending row: %v", err)
	}
	if _, err := side.ExecContext(ctx,
		"UPDATE sessions SET ended_at = NULL WHERE id = 'sess-b'",
	); err != nil {
		require.FailNowf(t, "test failed", "reopening sess-b: %v", err)
	}

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if !result.Activated {
		require.FailNow(t, "activation must look through a transiently ineligible "+
			"pending row instead of waiting for extraction that cannot run")
	}
	if _, found, err := d.ExtractProgress(
		ctx, "sess-b", m.Fingerprint(),
	); err != nil {
		require.FailNowf(t, "test failed", "ExtractProgress: %v", err)
	} else if found {
		require.FailNow(t, "the unfinishable pending row must be cleared so the "+
			"session is rediscovered once it settles")
	}
}

// TestManagerRefusesUnitStraddlingSecret pins the outbound boundary at
// unit granularity: adjacent assistant messages join into one unit text,
// so a PEM block whose BEGIN and END land in different rows matches no
// per-message scan — stored findings and the extraction-time rescan alike
// — while the joined text the model would receive contains the whole key.
// The BEGIN/END literals are assembled at runtime so this file never
// carries a pattern resembling a real key block.
func TestManagerRefusesUnitStraddlingSecret(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	pemBegin := "-----BEGIN RSA " + "PRIVATE KEY-----"
	pemEnd := "-----END RSA " + "PRIVATE KEY-----"
	keyLine := "MIIBSECRETKEYMATERIAL0123456789ABCDEF\n"
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "rotate the deploy key"},
		{Role: "assistant", Content: "current key:\n" + pemBegin + "\n" +
			strings.Repeat(keyLine, 3)},
		{Role: "assistant", Content: strings.Repeat(keyLine, 2) + pemEnd},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 0 {
		require.FailNowf(t, "test failed", "model calls = %d, want 0: a transcript with a secret "+
			"straddling a unit's message boundary must never reach the "+
			"model", log.count())
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "failed = %d, want 1", result.Failed)
	}
	entry, err := d.GetRecallEntry(
		t.Context(), EntryID(m.Fingerprint(), "sess-1", 1, 0))
	if err != nil {
		require.FailNowf(t, "test failed", "GetRecallEntry: %v", err)
	}
	if entry != nil {
		require.FailNowf(t, "test failed", "entry staged from a secret-bearing unit: %+v", entry)
	}
}

// TestManagerRefusesSecretSplitAcrossUnits pins the outbound gate against
// a secret split across separate units, not just across messages inside one
// unit: two user messages become two intent units, so a PEM block whose
// BEGIN and END land in different messages matches neither the per-message
// scan nor the per-unit scan, while the model endpoint — receiving both
// units — can correlate them and reconstruct the key. The aggregate scan
// over all outbound unit texts in transcript order is what catches it. The
// BEGIN/END literals are assembled at runtime so this file carries no
// key-shaped pattern.
func TestManagerRefusesSecretSplitAcrossUnits(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	pemBegin := "-----BEGIN RSA " + "PRIVATE KEY-----"
	pemEnd := "-----END RSA " + "PRIVATE KEY-----"
	keyLine := "MIIBSECRETKEYMATERIAL0123456789ABCDEF\n"
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "store this:\n" + pemBegin + "\n" +
			strings.Repeat(keyLine, 3)},
		{Role: "user", Content: strings.Repeat(keyLine, 2) + pemEnd},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 0 {
		require.FailNowf(t, "test failed", "model calls = %d, want 0: a key split across units must "+
			"never reach the model", log.count())
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "failed = %d, want 1", result.Failed)
	}
}

// TestManagerRefusesSecretSplitMidTokenAcrossMessages pins that the
// aggregate scan catches a single-token credential split mid-token across
// adjacent messages: a newline-joined aggregate breaks the token (a regex
// needing contiguous characters cannot match), so the gate must also scan a
// separator-free aggregate. The AWS key halves are separate literals so this
// file never carries a contiguous key.
func TestManagerRefusesSecretSplitMidTokenAcrossMessages(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	keyHi := "AKIA7QHWN2"
	keyLo := "DKR4FYPLJM"
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "the deploy key is " + keyHi},
		{Role: "user", Content: keyLo + " keep it safe"},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 0 {
		require.FailNowf(t, "test failed", "model calls = %d, want 0: a key split mid-token across "+
			"messages must never reach the model", log.count())
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "failed = %d, want 1", result.Failed)
	}
}

// TestManagerRefusesSecretSplitAcrossSystemMessage pins that the aggregate
// scan mirrors the model-visible sequence: a system message between the two
// halves is dropped from the units the endpoint receives, so scanning the
// raw rows (system content interposed) would miss a key the model can
// reconstruct from the two adjacent user units.
func TestManagerRefusesSecretSplitAcrossSystemMessage(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	keyHi := "AKIA7QHWN2"
	keyLo := "DKR4FYPLJM"
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "deploy key " + keyHi},
		{Role: "system", Content: "context window compacted", IsSystem: true},
		{Role: "user", Content: keyLo + " done"},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 0 {
		require.FailNowf(t, "test failed", "model calls = %d, want 0: a system message between the "+
			"halves must not hide a key the model reconstructs", log.count())
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "failed = %d, want 1", result.Failed)
	}
}

// TestManagerRefusesSecretSplitAcrossBoundaryWhitespace pins that the
// aggregate trims each message as the segmenter does: boundary whitespace
// that separates the halves in the raw rows is stripped before the model
// sees them, so the scan must strip it too.
func TestManagerRefusesSecretSplitAcrossBoundaryWhitespace(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	keyHi := "AKIA7QHWN2"
	keyLo := "DKR4FYPLJM"
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "key " + keyHi + "   \n\t "},
		{Role: "user", Content: "  \n" + keyLo},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 0 {
		require.FailNowf(t, "test failed", "model calls = %d, want 0: boundary whitespace must not "+
			"hide a key the model receives contiguously", log.count())
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "failed = %d, want 1", result.Failed)
	}
}

// TestManagerExtractsBenignHighEntropyAssistantToken guards the decision not
// to scan the formatted unit text: TurnsV1 prepends "ASSISTANT:\n", which the
// high-entropy-assignment rule reads as an assignment key, so scanning the
// formatted payload would flag any assistant message starting with a bare
// 20+ char high-entropy token — a git SHA, a hash, a base64 blob — as a
// secret and fail the session. Those are not secrets (the scanner
// deliberately does not flag bare tokens without a real assignment), and
// they are ubiquitous in coding transcripts. The gate scans the raw
// model-visible content, consistent with sync-time scanning, so a benign
// high-entropy token extracts normally.
func TestManagerExtractsBenignHighEntropyAssistantToken(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	// A bare 40-hex commit SHA as the first line of an assistant message:
	// high entropy, no assignment structure, not a secret.
	sha := "5f3a9b2c8d1e4f6a7b0c1d2e3f4a5b6c7d8e9f0a"
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "what changed?"},
		{Role: "assistant", Content: sha + " reworked the parser"},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Failed != 0 {
		require.FailNowf(t, "test failed", "failed = %d, want 0: a bare high-entropy token is not a "+
			"secret and must not fail the session", result.Failed)
	}
	if log.count() == 0 {
		require.FailNow(t, "model was never called: a benign high-entropy token must "+
			"not block extraction")
	}
}

// TestManagerBoundsOversizedUnitSplitWork pins the split budget: a single
// oversized message becomes one unit (user messages are never packed), and
// overflow recovery would otherwise fan out one model call per split leaf
// and accumulate every leaf's entries in memory — unbounded work driven by
// one transcript message. The budget caps the recovery and fails the
// session closed instead.
func TestManagerBoundsOversizedUnitSplitWork(t *testing.T) {
	// The assistant row is a zero-tool action unit, so its leaves go out
	// restricted through the same shared call budget.
	for _, role := range []string{"user", "assistant"} {
		t.Run(role, func(t *testing.T) {
			testManagerBoundsOversizedUnitSplitWork(t, role)
		})
	}
}

func testManagerBoundsOversizedUnitSplitWork(t *testing.T, role string) {
	t.Helper()
	d := newTestArchive(t)
	server, log := modelServer(t, func(text string, _ int) (int, string) {
		if utf8.RuneCountInString(text) > 120 {
			return http.StatusBadRequest,
				`{"error":{"code":"context_length_exceeded"}}`
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	big := strings.Repeat("word ", 6000)
	seedSession(t, d, "sess-1",
		[]db.Message{{Role: role, Content: big}}, nil)
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.Segmenter = TurnsV1{MaxWindowChars: 400}
	})

	result, err := m.RunPass(t.Context(), PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "failed = %d, want 1: an oversized unit that blows the "+
			"split budget must fail the session", result.Failed)
	}
	if log.count() > maxUnitDistillCalls {
		require.FailNowf(t, "test failed", "model calls = %d, want <= %d: the split budget must bound "+
			"overflow recovery", log.count(), maxUnitDistillCalls)
	}
	entry, err := d.GetRecallEntry(
		t.Context(), EntryID(m.Fingerprint(), "sess-1", 0, 0))
	if err != nil {
		require.FailNowf(t, "test failed", "GetRecallEntry: %v", err)
	}
	if entry != nil {
		require.FailNowf(t, "test failed", "entry persisted despite a budget failure: %+v", entry)
	}
}

func TestManagerRunPassRetriesFailedSessionFromCursor(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	// Units: intent(u0), action(a1), intent(u2), action(a3). Call 3 (unit 2)
	// fails until the server heals, exhausting the client's attempts.
	server, log := modelServer(t, func(text string, call int) (int, string) {
		if call == 3 || call == 4 {
			return http.StatusInternalServerError, `{"error":"down"}`
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-1",
		turnMessages("first ask", "first work", "second ask", "second work"),
		nil)
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.FailureBackoff = 5 * time.Millisecond
	})

	// Exhausted transient retries abort the pass (the outage would doom
	// every queued session), returning the error with the session marked
	// failed behind its backoff.
	result, err := m.RunPass(ctx, PassOptions{})
	if err == nil {
		require.FailNow(t, "exhausted transient retries must abort the pass")
	}
	if result.Failed != 1 || result.Sessions != 0 {
		require.FailNowf(t, "test failed", "result = %+v, want the session marked failed", result)
	}
	if result.Units != 2 || result.Entries != 2 {
		require.FailNowf(t, "test failed", "result = %+v, want 2 units done before the failure", result)
	}
	if result.Activated {
		require.FailNow(t, "an aborted pass must not activate")
	}

	// The failure row is immediately retryable for this second pass.
	m.cfg.FailureBackoff = 0
	result, err = m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass retry: %v", err)
	}
	if result.Sessions != 1 || result.Failed != 0 {
		require.FailNowf(t, "test failed", "retry result = %+v, want session completed", result)
	}
	if result.Units != 2 || result.Entries != 2 {
		require.FailNowf(t, "test failed", "retry result = %+v, want only units 2-3 redone", result)
	}
	// Calls: 2 ok + 2 failing attempts, then 2 for the remaining units.
	if log.count() != 6 {
		require.FailNowf(t, "test failed", "model calls = %d, want 6 (resume must skip done units)",
			log.count())
	}
	if !result.Activated {
		require.FailNow(t, "completing pass must activate the generation")
	}
}

func TestManagerSplitsOversizedUnits(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, func(text string, _ int) (int, string) {
		if utf8.RuneCountInString(text) > 80 {
			return http.StatusBadRequest,
				`{"error":{"code":"context_length_exceeded",` +
					`"message":"too long"}}`
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "leaf"))
	})
	var long strings.Builder
	for range 30 {
		long.WriteString("abcde ")
	}
	seedSession(t, d, "sess-1", turnMessages("short ask", long.String()), nil)
	// A small window keeps the split floor (window/8) below the leaf size
	// so recursion is allowed.
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.Segmenter = TurnsV1{MaxWindowChars: 400}
	})

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Failed != 0 || result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v, want clean completion via splitting", result)
	}
	if result.Entries < 3 {
		require.FailNowf(t, "test failed", "entries = %d, want one per split leaf plus the intent",
			result.Entries)
	}
	// Split leaves stay inside one unit: both leaf entries carry unit index 1.
	first, err := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-1", 1, 0))
	if err != nil || first == nil {
		require.FailNowf(t, "test failed", "leaf entry 0 missing: %v", err)
	}
	second, err := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-1", 1, 1))
	if err != nil || second == nil {
		require.FailNowf(t, "test failed", "leaf entry 1 missing: %v", err)
	}
}

func TestManagerRunPassSkipsIneligibleSessions(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-automated", turnMessages("a", "b"),
		func(s *db.Session) { s.IsAutomated = true })
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "result = %+v with %d calls; automated sessions must never "+
			"reach the model", result, log.count())
	}
	if result.Activated {
		require.FailNow(t, "nothing extracted, nothing to activate")
	}

	_, err = m.RunPass(ctx, PassOptions{SessionID: "sess-automated"})
	if err == nil {
		require.FailNow(t, "explicit run on an automated session must be refused")
	}
	if log.count() != 0 {
		require.FailNow(t, "refusal must happen before any model call")
	}
}

func TestManagerExplicitSessionBypassesQuietPeriod(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-fresh", turnMessages("a", "b"),
		func(s *db.Session) {
			ended := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			s.EndedAt = &ended
		})
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 {
		require.FailNowf(t, "test failed", "scan must respect the quiet period, got %+v", result)
	}

	result, err = m.RunPass(ctx, PassOptions{SessionID: "sess-fresh"})
	if err != nil {
		require.FailNowf(t, "test failed", "explicit RunPass: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "explicit run must bypass the quiet period, got %+v", result)
	}
}

func TestManagerFullPassTopsUpGrownSession(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("ask", "answer"), nil)
	m := newManager(t, d, server.URL, nil)

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	firstCalls := log.count()

	// A plain rescan leaves done sessions alone.
	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass rescan: %v", err)
	}
	if result.Sessions != 0 || log.count() != firstCalls {
		require.FailNowf(t, "test failed", "rescan must skip done sessions, got %+v", result)
	}

	// The session grows; a full pass re-derives units, replaces the
	// session's generated entries, and extracts the new units.
	growSession(t, d, "sess-1",
		turnMessages("ask", "answer", "follow-up", "more work")[2:], 2)
	result, err = m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "full pass must revisit the grown session, got %+v", result)
	}
	if result.Entries != 4 {
		require.FailNowf(t, "test failed", "entries = %d, want 4 (digest change rebuilds the "+
			"session's corpus)", result.Entries)
	}
	var count int
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	count = len(entries)
	if count != 4 {
		require.FailNowf(t, "test failed", "stored entries = %d, want exactly 4 (no stale leftovers)",
			count)
	}
}

func TestManagerFullPassReplacesEntriesOfChangedUnits(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	// Titles encode the unit text length so re-extraction of changed
	// content is observable.
	server, _ := modelServer(t, func(text string, _ int) (int, string) {
		content := fmt.Sprintf(
			`{"entries":[{"type":"fact","title":"len-%d",`+
				`"body":"b","entities":[]}]}`,
			utf8.RuneCountInString(text))
		return http.StatusOK, completionBody(t, content)
	})
	seedSession(t, d, "sess-1", turnMessages("ask", "first answer"), nil)
	m := newManager(t, d, server.URL, nil)

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	before, err := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-1", 1, 0))
	if err != nil || before == nil {
		require.FailNowf(t, "test failed", "unit-1 entry missing after first pass: %v", err)
	}

	// The assistant run grows: unit 1 now packs both messages, so its
	// content — and the entry extracted from it — changes.
	growSession(t, d, "sess-1",
		[]db.Message{{Role: "assistant", Content: "second answer"}}, 2)
	result, err := m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "full pass must revisit the changed session, got %+v", result)
	}
	after, err := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-1", 1, 0))
	if err != nil || after == nil {
		require.FailNowf(t, "test failed", "unit-1 entry missing after re-extraction: %v", err)
	}
	if after.Title == before.Title {
		require.FailNowf(t, "test failed", "unit-1 entry still says %q; a changed unit must not "+
			"keep its stale entry", after.Title)
	}
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(entries) != 2 {
		require.FailNowf(t, "test failed", "stored entries = %d, want 2 (stale entries removed)",
			len(entries))
	}
}

func TestManagerSkipsSessionsWithoutCurrentSecretScan(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// Seed without the scan stamp: leak count 0 but never scanned.
	ended := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	if err := d.UpsertSession(ctx, db.Session{
		ID: "sess-unscanned", Project: "proj", Machine: "local",
		Agent: "claude", EndedAt: &ended, MessageCount: 2,
	}); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	msgs := turnMessages("a", "b")
	for i := range msgs {
		msgs[i].SessionID = "sess-unscanned"
		msgs[i].Ordinal = i
	}
	if err := d.InsertMessages(ctx, msgs); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "unscanned session reached the model: %+v, %d calls",
			result, log.count())
	}

	_, err = m.RunPass(ctx, PassOptions{SessionID: "sess-unscanned"})
	if err == nil {
		require.FailNow(t, "explicit run on an unscanned session must be refused")
	}
	if log.count() != 0 {
		require.FailNow(t, "refusal must happen before any model call")
	}
}

func TestManagerZeroEntryGenerationNeverActivates(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, func(string, int) (int, string) {
		return http.StatusOK, completionBody(t, `{"entries":[]}`)
	})
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v, want the session completed", result)
	}
	if result.Activated {
		require.FailNow(t, "a generation with no entries must not auto-activate: "+
			"it would replace the active corpus with nothing")
	}
	if err := m.Activate(ctx); err == nil {
		require.FailNow(t, "explicit activation of an entryless generation must be refused")
	}
}

func TestManagerTryPassDropsWhenBusy(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	release := make(chan struct{})
	inFlight := make(chan struct{}, 1)
	server, _ := modelServer(t, func(text string, _ int) (int, string) {
		inFlight <- struct{}{}
		<-release
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)

	done := make(chan error, 1)
	go func() {
		_, err := m.RunPass(ctx, PassOptions{})
		done <- err
	}()
	// The first model call proves the background pass holds the pass lock.
	<-inFlight
	require.ErrorIs(t, m.Activate(ctx), ErrPassRunning)
	started, _, err := m.TryPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "TryPass: %v", err)
	}
	if started {
		require.FailNow(t, "TryPass must drop while a pass is running")
	}
	close(release)
	if err := <-done; err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	<-inFlight // drain the second unit's signal
}

func TestManagerActivateRefusesEmptyGeneration(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	m := newManager(t, d, server.URL, nil)

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if err := m.Activate(ctx); err == nil {
		require.FailNow(t, "activating a generation with no completed sessions "+
			"must be refused")
	}
}

func TestManagerStatusReportsCoverage(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("ask", "answer"), nil)
	seedSession(t, d, "sess-fresh", turnMessages("a", "b"),
		func(s *db.Session) {
			ended := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			s.EndedAt = &ended
		})
	m := newManager(t, d, server.URL, nil)

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	status, err := m.Status(ctx)
	if err != nil {
		require.FailNowf(t, "test failed", "Status: %v", err)
	}
	if status.Fingerprint != m.Fingerprint() {
		require.FailNowf(t, "test failed", "fingerprint = %s", status.Fingerprint)
	}
	if status.Stats.Done != 1 || status.Stats.Entries != 2 {
		require.FailNowf(t, "test failed", "stats = %+v, want 1 done session with 2 entries",
			status.Stats)
	}
	if len(status.Generations) != 1 {
		require.FailNowf(t, "test failed", "generations = %+v", status.Generations)
	}
	if status.EligibleBacklog != 0 {
		require.FailNowf(t, "test failed", "backlog = %d; the quiet-period session is not yet eligible",
			status.EligibleBacklog)
	}
}

func TestNewManagerValidatesConfig(t *testing.T) {
	d := newTestArchive(t)
	base := func() ManagerConfig {
		return ManagerConfig{
			DB:        d,
			Client:    &Client{BaseURL: "http://x", Model: "m", Request: RequestShape{MaxTokens: 10}},
			Segmenter: TurnsV1{MaxWindowChars: 100},
			Prompts: map[PromptRole]string{
				RoleIntent: "i", RoleAction: "a",
			},
			Identity: ModelIdentity{Model: "m"},
		}
	}
	cases := []struct {
		name   string
		mutate func(*ManagerConfig)
	}{
		{"missing db", func(c *ManagerConfig) { c.DB = nil }},
		{"missing client", func(c *ManagerConfig) { c.Client = nil }},
		{"zero window", func(c *ManagerConfig) { c.Segmenter.MaxWindowChars = 0 }},
		{"missing prompt role", func(c *ManagerConfig) {
			delete(c.Prompts, RoleAction)
		}},
		{"missing model identity", func(c *ManagerConfig) {
			c.Identity = ModelIdentity{}
		}},
		// Request-shape faults must fail construction, not the first
		// model call: a manager that constructs cleanly and then fails
		// every distill would mark the whole candidate backlog failed.
		{"non-positive max tokens", func(c *ManagerConfig) {
			c.Client.Request.MaxTokens = 0
		}},
		{"reserved extra body key", func(c *ManagerConfig) {
			c.Client.Request.ExtraBody = map[string]any{"model": "other"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(&cfg)
			if _, err := NewManager(cfg); err == nil {
				require.FailNow(t, "expected config validation error")
			}
		})
	}
	if _, err := NewManager(base()); err != nil {
		require.FailNowf(t, "test failed", "valid config rejected: %v", err)
	}
}

func TestManagerRefusesDefiniteOnlyScan(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// Only the fast inline sync scan ran: definite rules, no candidate
	// detection. Candidate-confidence secrets could be present undetected.
	seedSession(t, d, "sess-inline", turnMessages("a", "b"), nil)
	if err := d.ReplaceSessionSecretFindings(ctx,
		"sess-inline", nil, 0, secrets.DefiniteRulesVersion(),
	); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "definite-only scanned session reached the model: %+v, "+
			"%d calls", result, log.count())
	}

	_, err = m.RunPass(ctx, PassOptions{SessionID: "sess-inline"})
	if err == nil {
		require.FailNow(t, "explicit run on a definite-only scanned session must be refused")
	}
	if !strings.Contains(err.Error(), "--backfill") {
		require.FailNowf(t, "test failed", "refusal must point at the full scan: %v", err)
	}
	if log.count() != 0 {
		require.FailNow(t, "refusal must happen before any model call")
	}
}

func TestManagerRefusesSessionsWithCandidateFindings(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// A full scan found a candidate-confidence secret: the leak count stays
	// zero, but the finding is recorded.
	seedSession(t, d, "sess-candidate", turnMessages("a", "b"), nil)
	if err := d.ReplaceSessionSecretFindings(ctx,
		"sess-candidate",
		[]db.SecretFinding{{
			SessionID:     "sess-candidate",
			RuleName:      "jwt",
			Confidence:    "candidate",
			LocationKind:  "message",
			RedactedMatch: "eyJh…",
		}},
		0, secrets.RulesVersion(),
	); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "session with a candidate finding reached the model: %+v, "+
			"%d calls", result, log.count())
	}

	_, err = m.RunPass(ctx, PassOptions{SessionID: "sess-candidate"})
	if err == nil {
		require.FailNow(t, "explicit run on a session with candidate findings must be refused")
	}
	if log.count() != 0 {
		require.FailNow(t, "refusal must happen before any model call")
	}
}

func TestSessionSnapshotChanged(t *testing.T) {
	ended := "2026-01-01T00:00:00.000Z"
	revision := "rev-1"
	base := func() *db.Session {
		return &db.Session{
			ID:                  "s",
			MessageCount:        4,
			EndedAt:             &ended,
			TranscriptRevision:  &revision,
			SecretsRulesVersion: secrets.RulesVersion(),
			SecretLeakCount:     0,
		}
	}
	if sessionSnapshotChanged(base(), base()) {
		require.FailNow(t, "identical snapshots must compare equal")
	}
	cases := []struct {
		name   string
		mutate func(*db.Session)
	}{
		{"message count", func(s *db.Session) { s.MessageCount = 5 }},
		{"transcript revision", func(s *db.Session) {
			other := "rev-2"
			s.TranscriptRevision = &other
		}},
		{"revision cleared", func(s *db.Session) { s.TranscriptRevision = nil }},
		{"scan version", func(s *db.Session) {
			s.SecretsRulesVersion = secrets.DefiniteRulesVersion()
		}},
		{"leak count", func(s *db.Session) { s.SecretLeakCount = 1 }},
		{"ended at", func(s *db.Session) {
			other := "2026-01-01T00:00:01.000Z"
			s.EndedAt = &other
		}},
		{"ended cleared", func(s *db.Session) { s.EndedAt = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after := base()
			tc.mutate(after)
			if !sessionSnapshotChanged(base(), after) {
				require.FailNow(t, "changed snapshot must be detected")
			}
		})
	}
}

func TestExtractionBracketStable(t *testing.T) {
	ended := "2026-01-01T00:00:00.000Z"
	revision := "rev-1"
	modified := "2026-01-01T00:00:00.000Z"
	base := func() *db.Session {
		return &db.Session{
			ID:                  "s",
			MessageCount:        4,
			EndedAt:             &ended,
			TranscriptRevision:  &revision,
			SecretsRulesVersion: secrets.RulesVersion(),
			LocalModifiedAt:     &modified,
		}
	}
	if !extractionBracketStable("s", base(), base()) {
		require.FailNow(t, "identical eligible snapshots must read as stable")
	}
	if extractionBracketStable("s", base(), nil) {
		require.FailNow(t, "a vanished session row must read as unstable")
	}
	moved := base()
	other := "2026-01-01T00:00:01.000Z"
	moved.LocalModifiedAt = &other
	if extractionBracketStable("s", base(), moved) {
		require.FailNow(t, "a moved local_modified_at must read as unstable")
	}
	// Trash and automation flags can flip without touching any field the
	// snapshot comparison watches; the bracket must recheck eligibility.
	trashed := base()
	deleted := "2026-01-01T00:00:02.000Z"
	trashed.DeletedAt = &deleted
	if extractionBracketStable("s", base(), trashed) {
		require.FailNow(t, "a concurrently trashed session must read as unstable")
	}
	automated := base()
	automated.IsAutomated = true
	if extractionBracketStable("s", base(), automated) {
		require.FailNow(t, "a concurrently automation-flagged session must read as "+
			"unstable")
	}
}

func TestManagerStagesEntriesUntilActivation(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	seedSession(t, d, "sess-2", turnMessages("c", "d"), nil)
	m := newManager(t, d, server.URL, nil)

	// One session done, one still in the backlog: the generation keeps
	// building, so its entries must not serve yet.
	result, err := m.RunPass(ctx, PassOptions{Limit: 1})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 1 || result.Activated {
		require.FailNowf(t, "test failed", "result = %+v, want 1 session and no activation", result)
	}
	served, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(served) != 0 {
		require.FailNowf(t, "test failed", "%d entries served while the generation is still building; "+
			"want 0 (staged as archived)", len(served))
	}
	staged, err := d.ListRecallEntries(ctx,
		db.RecallQuery{Status: "archived", Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries staged: %v", err)
	}
	if len(staged) != 2 {
		require.FailNowf(t, "test failed", "staged entries = %d, want 2", len(staged))
	}

	// The backlog drains; activation promotes the staged corpus atomically.
	result, err = m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if !result.Activated {
		require.FailNowf(t, "test failed", "result = %+v, want activation once the backlog drained", result)
	}
	served, err = d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(served) != 4 {
		require.FailNowf(t, "test failed", "served entries = %d, want all 4 after activation", len(served))
	}
	staged, err = d.ListRecallEntries(ctx,
		db.RecallQuery{Status: "archived", Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries staged: %v", err)
	}
	if len(staged) != 0 {
		require.FailNowf(t, "test failed", "staged entries = %d after activation, want 0", len(staged))
	}
}

func TestManagerSnapshotReadSeesMetadataOnlyWrites(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, "http://unused", nil)

	before, err := m.sessionSnapshot(ctx, "sess-1")
	if err != nil || before == nil {
		require.FailNowf(t, "test failed", "sessionSnapshot before: %v", err)
	}
	// A rescan that finds only candidate findings replaces the findings
	// under the same rules version and leak count: the only session-row
	// signal is local_modified_at, so the snapshot read must load it.
	if err := d.ReplaceSessionSecretFindings(ctx,
		"sess-1", nil, 0, secrets.RulesVersion(),
	); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	after, err := m.sessionSnapshot(ctx, "sess-1")
	if err != nil || after == nil {
		require.FailNowf(t, "test failed", "sessionSnapshot after: %v", err)
	}
	if !sessionSnapshotChanged(before, after) {
		require.FailNow(t, "a metadata-only write between snapshot reads must be "+
			"detected; the snapshot read is blind to local_modified_at")
	}
}

func TestManagerWatermarkLimitsScanDiscovery(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)

	// A watermark ahead of the session's last write must hide it from
	// scheduled passes — incremental and full alike: steady-state scans
	// only look at recent writes, and the hourly backstop must not walk
	// the whole archive.
	m.watermark = time.Now().Add(time.Hour)
	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "result = %+v with %d calls; incremental discovery must "+
			"respect the watermark", result, log.count())
	}
	result, err = m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "result = %+v with %d calls; full-pass discovery must "+
			"respect the watermark too", result, log.count())
	}

	// Recovery is a fresh manager — daemon restart or a manual CLI run —
	// whose zero watermark scans unbounded.
	fresh := newManager(t, d, server.URL, nil)
	result, err = fresh.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "fresh RunPass full: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v; a fresh manager must discover unbounded", result)
	}
}

func TestManagerWatermarkAdvancesOnlyOnCompleteScanPasses(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)

	start := time.Now()
	if _, err := m.RunPass(ctx, PassOptions{SessionID: "sess-1"}); err != nil {
		require.FailNowf(t, "test failed", "explicit RunPass: %v", err)
	}
	if !m.watermark.IsZero() {
		require.FailNow(t, "an explicit single-session pass must not advance the watermark")
	}
	if _, err := m.RunPass(ctx, PassOptions{Limit: 1}); err != nil {
		require.FailNowf(t, "test failed", "limited RunPass: %v", err)
	}
	if !m.watermark.IsZero() {
		require.FailNow(t, "a limited pass leaves sessions behind and must not "+
			"advance the watermark")
	}
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if m.watermark.IsZero() {
		require.FailNow(t, "a completed scan pass must advance the watermark")
	}
	lag := start.Add(-m.cfg.QuietPeriod)
	if m.watermark.After(start) || m.watermark.Before(lag.Add(-time.Minute)) {
		require.FailNowf(t, "test failed", "watermark = %v, want roughly pass start minus the quiet "+
			"period (start %v)", m.watermark, start)
	}
}

func TestManagerFullWatermarkBoundsDoneRevisits(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("ask", "answer"), nil)
	m := newManager(t, d, server.URL, nil)

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if !m.fullWatermark.IsZero() {
		require.FailNow(t, "an incremental pass must not advance the full watermark")
	}
	if _, err := m.RunPass(ctx, PassOptions{Full: true}); err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if m.fullWatermark.IsZero() {
		require.FailNow(t, "a completed unlimited full pass must advance the full "+
			"watermark")
	}
	// A limited full pass may leave revisits behind and must not advance
	// the full watermark.
	bounded := newManager(t, d, server.URL, nil)
	if _, err := bounded.RunPass(ctx, PassOptions{Full: true, Limit: 1}); err != nil {
		require.FailNowf(t, "test failed", "limited RunPass full: %v", err)
	}
	if !bounded.fullWatermark.IsZero() {
		require.FailNow(t, "a limited full pass must not advance the full watermark")
	}
	firstCalls := log.count()

	// The session grows, but a full watermark ahead of the write hides the
	// done revisit from scheduled full passes: the steady-state backstop
	// walks recent writes, not every completed session in the archive.
	growSession(t, d, "sess-1",
		turnMessages("ask", "answer", "follow-up", "more work")[2:], 2)
	m.fullWatermark = time.Now().Add(time.Hour)
	result, err := m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if result.Sessions != 0 || log.count() != firstCalls {
		require.FailNowf(t, "test failed", "result = %+v with %d calls; done revisits must respect "+
			"the full watermark", result, log.count()-firstCalls)
	}

	// Recovery is a fresh manager — daemon restart or a manual CLI run —
	// whose zero full watermark revisits unbounded.
	fresh := newManager(t, d, server.URL, nil)
	result, err = fresh.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "fresh RunPass full: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v; a fresh manager must revisit the grown "+
			"session", result)
	}
}

func TestManagerMarksTranscriptOutOfStepRetryable(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)

	// The sync loop writes the session row before the transcript: mid-write
	// the row can claim more (or fewer) messages than are stored. A loaded
	// transcript that does not match the approved row state must not reach
	// the model.
	session, err := d.GetSessionFull(ctx, "sess-1")
	if err != nil || session == nil {
		require.FailNowf(t, "test failed", "GetSessionFull: %v", err)
	}
	session.MessageCount = 4
	if err := d.UpsertSession(ctx, *session); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.FailureBackoff = 5 * time.Millisecond
	})

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "result = %+v with %d calls; a transcript out of step with "+
			"the session row must not reach the model", result, log.count())
	}
	// The snapshot bracket was stable, so this was not a caught-mid-write
	// race: a silent skip would let the watermarks advance past the
	// session's writes and exclude it forever. The mismatch must be
	// recorded as a retryable failure instead.
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "result = %+v; a stable out-of-step transcript must be "+
			"recorded as a retryable failure, not silently skipped", result)
	}
	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	if err != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, err)
	}
	if progress.State != db.ExtractProgressFailed {
		require.FailNowf(t, "test failed", "state = %s, want failed", progress.State)
	}
	if progress.LastError == "" {
		require.FailNow(t, "the failure must record why the session was refused")
	}

	// The row heals. Watermarks far ahead of every write prove the retry
	// flows through the queue arm, which discovery bounds never gate.
	session.MessageCount = 2
	if err := d.UpsertSession(ctx, *session); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	m.watermark = time.Now().Add(time.Hour)
	m.fullWatermark = time.Now().Add(time.Hour)
	m.cfg.FailureBackoff = 0
	result, err = m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass retry: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v; the healed session must extract on retry",
			result)
	}
}

func TestManagerReopensDoneSessionOnCountMismatch(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.FailureBackoff = 5 * time.Millisecond
	})

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	doneCalls := log.count()

	// The transcript is untouched (same digest), but the session row's
	// count drifts out of step. The completed row must not stay done with a
	// freshly settled stamp — that would claim the inconsistent state as
	// covered forever — and the transcript must not reach the model.
	session, err := d.GetSessionFull(ctx, "sess-1")
	if err != nil || session == nil {
		require.FailNowf(t, "test failed", "GetSessionFull: %v", err)
	}
	session.MessageCount = 4
	if err := d.UpsertSession(ctx, *session); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	// The sync batch path stamps local_modified_at on every session write;
	// the bare test upsert does not, so stamp it explicitly or the
	// done-revisit gate never re-opens the session.
	if err := d.BumpLocalModifiedAt(ctx, "sess-1"); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	result, err := m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if result.Failed != 1 || log.count() != doneCalls {
		require.FailNowf(t, "test failed", "result = %+v with %d new calls; a same-digest count "+
			"mismatch must reopen the done row as a retryable failure",
			result, log.count()-doneCalls)
	}
	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	if err != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, err)
	}
	if progress.State != db.ExtractProgressFailed {
		require.FailNowf(t, "test failed", "state = %s, want failed", progress.State)
	}

	// The row heals; the retry converges back to done.
	session.MessageCount = 2
	if err := d.UpsertSession(ctx, *session); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	m.cfg.FailureBackoff = 0
	result, err = m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass retry: %v", err)
	}
	if result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v; the healed session must extract on retry",
			result)
	}
	progress, found, err = d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	if err != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress after retry: found=%v err=%v", found, err)
	}
	if progress.State != db.ExtractProgressDone {
		require.FailNowf(t, "test failed", "state = %s, want done after the retry", progress.State)
	}
}

func TestManagerRevisitSyncsEntryContext(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)

	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	doneCalls := log.count()

	// A metadata-only session update keeps the unit digest unchanged, so
	// the revisit settles without model calls — but the entries copied the
	// old project and branch, and leaving them would keep the corpus
	// matching Recall filters for the old context.
	session, err := d.GetSessionFull(ctx, "sess-1")
	if err != nil || session == nil {
		require.FailNowf(t, "test failed", "GetSessionFull: %v", err)
	}
	session.Project = "proj-2"
	session.GitBranch = "feature"
	if err := d.UpsertSession(ctx, *session); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	// The sync batch path stamps local_modified_at on every session write;
	// the bare test upsert does not, so stamp it explicitly or the
	// done-revisit gate never re-opens the session.
	if err := d.BumpLocalModifiedAt(ctx, "sess-1"); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	result, err := m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if log.count() != doneCalls {
		require.FailNowf(t, "test failed", "%d new model calls; a same-digest revisit must not "+
			"re-extract", log.count()-doneCalls)
	}
	if result.Sessions != 0 || result.Failed != 0 {
		require.FailNowf(t, "test failed", "result = %+v, want a settled revisit", result)
	}
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(entries) == 0 {
		require.FailNow(t, "expected extracted entries")
	}
	for _, entry := range entries {
		if entry.Project != "proj-2" || entry.GitBranch != "feature" {
			require.FailNowf(t, "test failed", "entry %s context = %s/%s, want proj-2/feature",
				entry.ID, entry.Project, entry.GitBranch)
		}
	}
}

func TestManagerRechecksProjectDuringModelRecovery(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int // response to the original action request
		moveAt      int // move to the excluded project before answering this request
		explicit    bool
		oneAttempt  bool
		wantCalls   int
		wantEntries int
	}{
		{name: "successful response after move", status: http.StatusOK, moveAt: 2, wantCalls: 2},
		{name: "overflow after move", status: http.StatusBadRequest, moveAt: 2, wantCalls: 2},
		{name: "move during first split half", status: http.StatusBadRequest, moveAt: 3, wantCalls: 3},
		{name: "backoff after move on explicit run", status: http.StatusServiceUnavailable, moveAt: 2, explicit: true, wantCalls: 2},
		{name: "terminal transient error after move", status: http.StatusServiceUnavailable, moveAt: 2, oneAttempt: true, wantCalls: 2},
		{name: "eligible split", status: http.StatusBadRequest, wantCalls: 4, wantEntries: 3},
		{name: "eligible retry", status: http.StatusServiceUnavailable, wantCalls: 3, wantEntries: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const sessionID = "session-1"
			ctx := t.Context()
			d := newTestArchive(t)
			d.SetExtractProjectFilter(nil, []string{"scratch"})
			seedSession(t, d, sessionID, turnMessages(
				"short request", strings.Repeat("synthetic action ", 16),
			), nil)
			respond := alwaysEntries(t, "synthetic fact")
			var move db.SessionProjectAssignment
			var moveErr error
			server, calls := modelServer(t, func(text string, call int) (int, string) {
				if call == tc.moveAt {
					// Commit the reassignment before the original request or
					// first split half completes, without changing the filter.
					move, moveErr = d.AssignSessionProject(ctx, sessionID, "scratch")
				}
				if call == 2 {
					switch tc.status {
					case http.StatusBadRequest:
						return tc.status, `{"error":{"code":"context_length_exceeded"}}`
					case http.StatusServiceUnavailable:
						return tc.status, `{"error":"temporarily unavailable"}`
					}
				}
				return respond(text, call)
			})
			m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
				cfg.Segmenter = TurnsV1{MaxWindowChars: 400}
				if tc.oneAttempt {
					cfg.MaxAttempts = 1
				}
			})
			var opts PassOptions
			if tc.explicit {
				opts.SessionID = sessionID
			}
			result, err := m.RunPass(ctx, opts)
			server.Close() // Join the handler before asserting the reassignment result.
			if tc.moveAt != 0 {
				require.NoError(t, moveErr)
				assert.Equal(t, "scratch", move.Project)
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantCalls, calls.count(), "model requests")
			assert.Zero(t, result.Failed, "reclassification is not a retryable failure")
			status, err := m.Status(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.wantEntries, status.Stats.Entries)
			_, found, err := d.ExtractProgress(ctx, sessionID, m.Fingerprint())
			require.NoError(t, err)
			if tc.moveAt != 0 {
				assert.Equal(t, 1, status.ProjectExcludedSessions)
				assert.Zero(t, result.Sessions)
				assert.False(t, found, "an excluded session has no resumable progress")
			} else {
				assert.Zero(t, status.ProjectExcludedSessions)
				assert.Equal(t, 1, result.Sessions)
				assert.True(t, found)
			}
		})
	}
}

func TestManagerDiscardsSessionTrashedMidExtraction(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(_ string, call int) (int, string) {
		if call == 2 {
			// The session is trashed while its second unit is at the
			// model: units after this must never be sent.
			if err := d.SoftDeleteSession(ctx, "sess-1"); err != nil {
				assert.Failf(t, "test failed", "trashing mid-extraction: %v", err)
			}
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-1", turnMessages("a", "b", "c", "d"), nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 2 {
		require.FailNowf(t, "test failed", "model calls = %d, want 2: units after the trash must not "+
			"reach the model", log.count())
	}
	if result.Failed != 1 || result.Sessions != 0 {
		require.FailNowf(t, "test failed", "result = %+v, want the trashed session recorded as a "+
			"failure with discarded output", result)
	}
	for _, status := range []string{"", "archived"} {
		entries, err := d.ListRecallEntries(ctx,
			db.RecallQuery{Status: status, Limit: 50})
		if err != nil {
			require.FailNowf(t, "test failed", "ListRecallEntries(%q): %v", status, err)
		}
		if len(entries) != 0 {
			require.FailNowf(t, "test failed", "%d %q entries persisted from a session trashed "+
				"mid-extraction; want none", len(entries), status)
		}
	}
	// The mid-pass discard reopened the row; the end-of-pass retraction
	// then removed it entirely, so a restored session rediscovers through
	// the no-progress discovery arm and re-extracts from scratch.
	if _, found, err := d.ExtractProgress(
		ctx, "sess-1", m.Fingerprint(),
	); err != nil || found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v; a trashed session "+
			"must not keep a progress row past the pass", found, err)
	}
}

func TestManagerStopsWhenSecretFindingAppearsMidExtraction(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(_ string, call int) (int, string) {
		if call == 2 {
			// A candidate-confidence finding lands mid-extraction under
			// the same rules version: no snapshot field changes except
			// the local write stamp, but the material must not reach the
			// model and already-extracted output must not persist.
			finding := db.SecretFinding{
				SessionID: "sess-1", RuleName: "jwt",
				Confidence: "candidate", LocationKind: "message",
				RedactedMatch: "eyJ…", RulesVersion: secrets.RulesVersion(),
			}
			if err := d.ReplaceSessionSecretFindings(ctx,
				"sess-1", []db.SecretFinding{finding}, 0,
				secrets.RulesVersion(),
			); err != nil {
				assert.Failf(t, "test failed", "recording finding mid-extraction: %v", err)
			}
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-1", turnMessages("a", "b", "c", "d"), nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if log.count() != 2 {
		require.FailNowf(t, "test failed", "model calls = %d, want 2: units after the finding must "+
			"not reach the model", log.count())
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "result = %+v, want the session recorded as a failure "+
			"with discarded output", result)
	}
	for _, status := range []string{"", "archived"} {
		entries, err := d.ListRecallEntries(ctx,
			db.RecallQuery{Status: status, Limit: 50})
		if err != nil {
			require.FailNowf(t, "test failed", "ListRecallEntries(%q): %v", status, err)
		}
		if len(entries) != 0 {
			require.FailNowf(t, "test failed", "%d %q entries persisted after a secret finding "+
				"appeared mid-extraction; want none", len(entries), status)
		}
	}
}

func TestManagerProvenanceSurvivesTranscriptGrowth(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}

	// A transcript append triggers evidence reconciliation for the
	// session. The evidenced range is untouched, so provenance must
	// survive — which requires the evidence to carry the host content
	// digest; an empty digest is revoked on the spot.
	growSession(t, d, "sess-1",
		turnMessages("a", "b", "later", "more")[2:], 2)
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(entries) == 0 {
		require.FailNow(t, "expected extracted entries")
	}
	for _, entry := range entries {
		if !entry.ProvenanceOK {
			require.FailNowf(t, "test failed", "entry %s lost provenance on an append that never "+
				"touched its evidenced range", entry.ID)
		}
		if len(entry.Evidence) != 1 || entry.Evidence[0].ContentDigest == "" {
			require.FailNowf(t, "test failed", "entry %s evidence carries no content digest; the "+
				"reconciler revokes it on the next relevant write",
				entry.ID)
		}
	}
}

func TestManagerFullPassReconcilesIneligibleSessions(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	seedSession(t, d, "sess-2", turnMessages("c", "d"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}

	// The session is trashed after extraction completed: its corpus must
	// not keep serving, and its progress row must not linger.
	if err := d.SoftDeleteSession(ctx, "sess-1"); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	if _, err := m.RunPass(ctx, PassOptions{Full: true}); err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	for _, entry := range entries {
		if entry.SourceSessionID == "sess-1" {
			require.FailNowf(t, "test failed", "entry %s still serves from a trashed session",
				entry.ID)
		}
	}
	if len(entries) == 0 {
		require.FailNow(t, "the eligible session's entries must survive reconciliation")
	}
	if _, found, err := d.ExtractProgress(
		ctx, "sess-1", m.Fingerprint(),
	); err != nil || found {
		require.FailNowf(t, "test failed", "progress for the trashed session: found=%v err=%v; a "+
			"lingering row would block activation and hide re-extraction "+
			"after restore", found, err)
	}
}

func TestManagerIncrementalPassReconcilesIneligibleSessions(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}

	// With the backstop disabled, only incremental passes are ever
	// scheduled — retraction must not depend on full passes running.
	if err := d.SoftDeleteSession(ctx, "sess-1"); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	for _, status := range []string{"", "archived"} {
		entries, err := d.ListRecallEntries(ctx,
			db.RecallQuery{Status: status, Limit: 50})
		if err != nil {
			require.FailNowf(t, "test failed", "ListRecallEntries(%q): %v", status, err)
		}
		if len(entries) != 0 {
			require.FailNowf(t, "test failed", "%d %q entries survive from a trashed session after "+
				"an incremental pass", len(entries), status)
		}
	}
}

func TestManagerRetriesContextSyncWhenItFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}

	session, err := d.GetSessionFull(ctx, "sess-1")
	if err != nil || session == nil {
		require.FailNowf(t, "test failed", "GetSessionFull: %v", err)
	}
	session.Project = "proj-2"
	if err := d.UpsertSession(ctx, *session); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	if err := d.BumpLocalModifiedAt(ctx, "sess-1"); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)

	// A raw side connection installs a trigger that makes the context sync
	// fail, standing in for any transient write failure at that point.
	raw, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening raw connection: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER block_context_sync
		BEFORE UPDATE OF project ON recall_entries
		BEGIN SELECT RAISE(ABORT, 'sync blocked'); END`); err != nil {
		require.FailNowf(t, "test failed", "installing trigger: %v", err)
	}
	if _, err := m.RunPass(ctx, PassOptions{Full: true}); err == nil {
		require.FailNow(t, "the pass must surface the failed context sync")
	}
	if _, err := raw.ExecContext(ctx,
		"DROP TRIGGER block_context_sync"); err != nil {
		require.FailNowf(t, "test failed", "dropping trigger: %v", err)
	}

	// The failed sync must not have settled the coverage stamp: the next
	// full pass has to revisit and repair the entries' context.
	if _, err := m.RunPass(ctx, PassOptions{Full: true}); err != nil {
		require.FailNowf(t, "test failed", "RunPass after repair: %v", err)
	}
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(entries) == 0 {
		require.FailNow(t, "expected extracted entries")
	}
	for _, entry := range entries {
		if entry.Project != "proj-2" {
			require.FailNowf(t, "test failed", "entry %s project = %s, want proj-2: a failed sync "+
				"settled the stamp and was never retried", entry.ID,
				entry.Project)
		}
	}
}

func TestManagerChangedDoneSessionBlocksActivation(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), endedAgo(time.Hour))
	seedSession(t, d, "sess-2", turnMessages("c", "d"), endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{Limit: 1})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 1 || result.Activated {
		require.FailNowf(t, "test failed", "result = %+v, want 1 session and no activation", result)
	}
	progress, ok, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	require.NoError(t, err)
	require.True(t, ok, "sess-1 must be extracted before its transcript changes")
	require.Equal(t, db.ExtractProgressDone, progress.State)

	// The completed session's transcript changes: its extracted corpus is
	// stale, so the generation is not actually covered.
	growSession(t, d, "sess-1",
		turnMessages("a", "b", "later", "more")[2:], 2)

	status, err := m.Status(ctx)
	if err != nil {
		require.FailNowf(t, "test failed", "Status: %v", err)
	}
	if status.EligibleBacklog != 2 {
		require.FailNowf(t, "test failed", "backlog = %d, want 2: the un-extracted session and the "+
			"changed done session both need work", status.EligibleBacklog)
	}

	result, err = m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Activated {
		require.FailNow(t, "a generation with a stale completed session must not "+
			"activate; its corpus does not cover the changed transcript")
	}

	// Coverage uses millisecond timestamps and treats equal stamps as stale.
	// Wait for the read clock to pass the persisted write before re-extraction.
	session, err := d.GetSessionFull(ctx, "sess-1")
	require.NoError(t, err)
	require.NotNil(t, session.LocalModifiedAt)
	modifiedAt, err := time.Parse(time.RFC3339Nano, *session.LocalModifiedAt)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return time.Now().Truncate(time.Millisecond).After(modifiedAt)
	}, time.Second, time.Millisecond)

	result, err = m.RunPass(ctx, PassOptions{Full: true})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	if !result.Activated {
		require.FailNowf(t, "test failed", "result = %+v; once the changed session is re-extracted "+
			"the generation must activate", result)
	}
}

// gappedSessionRows models a transcript whose ingest filtering dropped the
// row at ordinal 2 after ordinals were assigned: the stored message rows
// skip an ordinal without any content mismatch (the row count still matches
// the session's message count).
func gappedSessionRows(t *testing.T, d *db.DB, id string) {
	t.Helper()
	ended := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")
	seedSessionRows(t, d, db.Session{
		ID:           id,
		Project:      "proj",
		Machine:      "local",
		Agent:        "claude",
		Cwd:          "/work/proj",
		GitBranch:    "main",
		EndedAt:      &ended,
		MessageCount: 3,
	}, []db.Message{
		{Ordinal: 0, Role: "user", Content: "fix the bug"},
		{Ordinal: 1, Role: "assistant", Content: "first step"},
		{Ordinal: 3, Role: "assistant", Content: "second step"},
	})
}

// TestManagerExtractsAcrossTranscriptOrdinalGap pins that a transcript with
// a filtered-out row still extracts to completion: units split at the gap,
// every evidence range verifies, and the session reaches done instead of
// failing the same commit on every pass.
func TestManagerExtractsAcrossTranscriptOrdinalGap(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	gappedSessionRows(t, d, "sess-1")
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 1 || result.Failed != 0 {
		require.FailNowf(t, "test failed", "result = %+v, want one completed session", result)
	}
	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	if err != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, err)
	}
	if progress.State != db.ExtractProgressDone {
		require.FailNowf(t, "test failed", "progress state = %s (%s), want done: a unit spanning the "+
			"gap can never commit", progress.State, progress.LastError)
	}
	if log.count() != 3 {
		require.FailNowf(t, "test failed", "model calls = %d, want 3 (intent + one action unit per "+
			"side of the gap)", log.count())
	}
}

// TestManagerBacksOffStableEvidenceFailures pins the drift classification:
// a commit refusal against a session that re-reads as unchanged is a
// deterministic failure, not a concurrent write, so it must take the failure
// backoff instead of silently retrying — and paying for another model call —
// on every subsequent pass.
func TestManagerBacksOffStableEvidenceFailures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	server, log := modelServer(t, func(_ string, call int) (int, string) {
		if call == 1 {
			// While the manager waits on the first model call, the last
			// row of the action unit's evidence range vanishes from the
			// transcript without any session-row write: the commit's
			// evidence window then fails deterministically while the
			// session re-reads as unchanged.
			if _, err := side.ExecContext(ctx, "DELETE FROM messages "+
				"WHERE session_id = 'sess-1' AND ordinal = 2"); err != nil {
				assert.Failf(t, "test failed", "deleting message row: %v", err)
			}
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "fix the bug"},
		{Role: "assistant", Content: "first step"},
		{Role: "assistant", Content: "second step"},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Failed != 1 {
		require.FailNowf(t, "test failed", "result = %+v; a stable commit refusal must be recorded "+
			"as a failure, not left pending", result)
	}
	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	if err != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, err)
	}
	if progress.State != db.ExtractProgressFailed || progress.LastError == "" {
		require.FailNowf(t, "test failed", "progress = %s (%q), want a recorded failure",
			progress.State, progress.LastError)
	}
	calls := log.count()

	// The failed row is inside its backoff window: an immediate pass must
	// not spend another model call on it.
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "second RunPass: %v", err)
	}
	if log.count() != calls {
		require.FailNowf(t, "test failed", "model calls grew from %d to %d; a stable failure must "+
			"back off instead of retrying every pass", calls, log.count())
	}
}

// TestManagerAbortsPassOnEndpointScopedRejection pins that a rejection
// indicting the endpoint rather than the unit — bad credentials, wrong
// route or model — stops the pass: every remaining session would burn one
// doomed model call and a failure backoff apiece, and the pass would still
// report success while marking the whole backlog failed.
func TestManagerAbortsPassOnEndpointScopedRejection(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusUnauthorized, `{"error":"bad api key"}`
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"),
		endedAgo(time.Hour))
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"),
		endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	_, err := m.RunPass(ctx, PassOptions{})
	if err == nil {
		require.FailNow(t, "an endpoint-scoped rejection must abort the pass")
	}
	if calls := log.count(); calls != 1 {
		require.FailNowf(t, "test failed", "model calls = %d, want 1: every further request against "+
			"a rejecting endpoint is doomed", calls)
	}
	// The visited session keeps its resumable row without burning the
	// failure backoff: the endpoint, not the transcript, refused.
	progress, found, perr := d.ExtractProgress(ctx, "sess-a", m.Fingerprint())
	if perr != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, perr)
	}
	if progress.State != db.ExtractProgressPending {
		require.FailNowf(t, "test failed", "state = %s (%q), want pending: an endpoint failure must "+
			"not consume the session's backoff",
			progress.State, progress.LastError)
	}
}

// TestManagerAbortsPassOnSchemaViolation pins that a schema-violating 200
// aborts the pass like an endpoint rejection: the server was asked for
// constrained decoding, so a violation means it does not enforce
// json_schema — an endpoint property that dooms every unit, not a fact
// about this transcript.
func TestManagerAbortsPassOnSchemaViolation(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, `{"wrong":"shape"}`)
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"),
		endedAgo(time.Hour))
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"),
		endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	_, err := m.RunPass(ctx, PassOptions{})
	if err == nil {
		require.FailNow(t, "a schema violation must abort the pass")
	}
	if calls := log.count(); calls != 1 {
		require.FailNowf(t, "test failed", "model calls = %d, want 1: a non-enforcing server dooms "+
			"every unit", calls)
	}
	progress, found, perr := d.ExtractProgress(ctx, "sess-a", m.Fingerprint())
	if perr != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, perr)
	}
	if progress.State != db.ExtractProgressPending {
		require.FailNowf(t, "test failed", "state = %s (%q), want pending: an endpoint failure must "+
			"not consume the session's backoff",
			progress.State, progress.LastError)
	}
}

// TestManagerContinuesAfterClientOnlyResponseLimit pins that a response
// exceeding the transport cap or a bound omitted from the request schema
// poisons only that session. Treating either as a transport or schema failure
// would abort before the later candidate is visited.
func TestManagerContinuesAfterClientOnlyResponseLimit(t *testing.T) {
	cases := map[string]struct {
		oversized string
		wantError string
	}{
		"entry body": {
			oversized: `{"entries":[{"type":"fact","title":"too long",` +
				`"body":"` + strings.Repeat("x", maxEntryBodyChars+1) +
				`","entities":[]}]}`,
			wantError: "body is 5001 characters",
		},
		"transport body": {
			oversized: strings.Repeat("x", maxResponseBodyBytes+1),
			wantError: "response body exceeds the 16777216-byte transport cap",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newTestArchive(t)
			ctx := t.Context()
			server, log := modelServer(t, func(text string, _ int) (int, string) {
				if strings.Contains(text, "oversize") {
					return http.StatusOK, completionBody(t, tc.oversized)
				}
				return http.StatusOK, completionBody(t, entriesJSON(t, "later"))
			})
			seedSession(t, d, "sess-a", turnMessages("oversize this", "done"), nil)
			seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"), nil)
			m := newManager(t, d, server.URL, nil)

			result, err := m.RunPass(ctx, PassOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, result.Sessions)
			assert.Equal(t, 1, result.Failed)
			assert.Equal(t, 2, result.Units)
			assert.Equal(t, 2, result.Entries)
			assert.Equal(t, 3, log.count(),
				"one rejected call must not prevent both units of the later session")

			failed, found, err := d.ExtractProgress(
				ctx, "sess-a", m.Fingerprint(),
			)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, db.ExtractProgressFailed, failed.State)
			assert.Contains(t, failed.LastError, tc.wantError)

			done, found, err := d.ExtractProgress(
				ctx, "sess-b", m.Fingerprint(),
			)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, db.ExtractProgressDone, done.State)
			entry, err := d.GetRecallEntry(
				ctx, EntryID(m.Fingerprint(), "sess-b", 0, 0),
			)
			require.NoError(t, err)
			require.NotNil(t, entry)
			assert.Equal(t, "later", entry.Title)
		})
	}
}

// TestBoundedLastErrorCapsStoredText pins the persistence-side bound on
// externally derived error text: whatever the client lets through, a
// failure row must not store megabytes per session.
func TestBoundedLastErrorCapsStoredText(t *testing.T) {
	long := boundedLastError(errors.New(strings.Repeat("y", 100_000)))
	if len(long) > maxStoredErrorBytes {
		require.FailNowf(t, "test failed", "stored error is %d bytes, cap is %d",
			len(long), maxStoredErrorBytes)
	}
	if !strings.Contains(long, "truncated") {
		require.FailNowf(t, "test failed", "capped error must say it was truncated: %.80q", long)
	}
	if short := boundedLastError(errors.New("plain cause")); short != "plain cause" {
		require.FailNowf(t, "test failed", "short error must pass through, got %q", short)
	}
}

// TestManagerReconcilesBeforeAbortingOnEndpointRejection pins that
// privacy retraction is not schedulable away by a broken endpoint: an
// endpoint-scoped abort must not return before reconciliation has deleted
// the corpus and progress of sessions that lost eligibility, or a
// persistently rejecting endpoint defers retraction indefinitely.
func TestManagerReconcilesBeforeAbortingOnEndpointRejection(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	var broken atomic.Bool
	server, _ := modelServer(t, func(_ string, _ int) (int, string) {
		if broken.Load() {
			return http.StatusUnauthorized, `{"error":"bad api key"}`
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "first RunPass: %v", err)
	}
	if err := d.SoftDeleteSession(ctx, "sess-a"); err != nil {
		require.FailNowf(t, "test failed", "trashing sess-a: %v", err)
	}
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"), nil)
	settleSessionWrite(t, d)
	broken.Store(true)

	if _, err := m.RunPass(ctx, PassOptions{}); err == nil {
		require.FailNow(t, "an endpoint-scoped rejection must abort the pass")
	}
	_, found, err := d.ExtractProgress(ctx, "sess-a", m.Fingerprint())
	if err != nil {
		require.FailNowf(t, "test failed", "ExtractProgress: %v", err)
	}
	if found {
		require.FailNow(t, "the trashed session's progress row must be reconciled "+
			"away even when the pass aborts on an endpoint failure")
	}
}

// TestManagerCountMismatchDoesNotAdvanceCoverageStamp pins the atomicity
// of the failure transition: the mismatch path must not first commit an
// upsert that advances a same-digest done row's coverage stamp and only
// then reopen it — a crash between those transactions would leave invalid
// coverage stamped current, permanently unselectable by the done-revisit
// predicate and eligible for activation.
func TestManagerCountMismatchDoesNotAdvanceCoverageStamp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	server, _ := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-1", turnMessages("fix the bug", "done"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "first RunPass: %v", err)
	}
	readStamp := func() string {
		t.Helper()
		var stamp string
		if err := side.QueryRowContext(ctx,
			"SELECT content_stamped_at FROM recall_extract_progress "+
				"WHERE session_id = 'sess-1'").Scan(&stamp); err != nil {
			require.FailNowf(t, "test failed", "reading coverage stamp: %v", err)
		}
		return stamp
	}
	stamped := readStamp()

	// The session row claims more messages than the transcript holds; the
	// digest is unchanged, so the revisit takes the same-digest arm.
	if _, err := side.ExecContext(ctx,
		"UPDATE sessions SET message_count = 5 WHERE id = 'sess-1'",
	); err != nil {
		require.FailNowf(t, "test failed", "forging count mismatch: %v", err)
	}
	if err := d.BumpLocalModifiedAt(ctx, "sess-1"); err != nil {
		require.FailNowf(t, "test failed", "bumping local write clock: %v", err)
	}
	if _, err := m.RunPass(ctx, PassOptions{Full: true}); err != nil {
		require.FailNowf(t, "test failed", "revisit RunPass: %v", err)
	}
	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	if err != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, err)
	}
	if progress.State != db.ExtractProgressFailed {
		require.FailNowf(t, "test failed", "state = %s, want failed: the mismatch must reopen the "+
			"row", progress.State)
	}
	if got := readStamp(); got != stamped {
		require.FailNowf(t, "test failed", "coverage stamp advanced from %s to %s outside the "+
			"failure transition; a crash between the two transactions "+
			"leaves invalid coverage claimed as current", stamped, got)
	}
}

// TestManagerAbortsPassOnExhaustedTransientFailures pins outage handling:
// when the retry ladder for one unit exhausts against network errors,
// timeouts, 429s, or 5xxs, every remaining session faces the same outage —
// continuing would burn the full ladder per queued session and stall the
// pass for hours on a large backlog. The visited session keeps its failure
// backoff (a single pathological unit must not re-abort every pass), and
// the rest of the backlog stays untouched and resumable.
func TestManagerAbortsPassOnExhaustedTransientFailures(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(_ string, _ int) (int, string) {
		return http.StatusInternalServerError, `{"error":"upstream down"}`
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"),
		endedAgo(time.Hour))
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"),
		endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	_, err := m.RunPass(ctx, PassOptions{})
	if err == nil {
		require.FailNow(t, "an exhausted retry ladder against a down endpoint must "+
			"abort the pass")
	}
	if calls := log.count(); calls != 2 {
		require.FailNowf(t, "test failed", "model calls = %d, want 2 (one session's ladder): the "+
			"outage must not burn retries for every queued session", calls)
	}
	progress, found, perr := d.ExtractProgress(ctx, "sess-a", m.Fingerprint())
	if perr != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress(sess-a): found=%v err=%v", found, perr)
	}
	if progress.State != db.ExtractProgressFailed {
		require.FailNowf(t, "test failed", "sess-a state = %s, want failed with backoff so a "+
			"pathological unit cannot re-abort every pass", progress.State)
	}
	if _, found, perr = d.ExtractProgress(
		ctx, "sess-b", m.Fingerprint(),
	); perr != nil || found {
		require.FailNowf(t, "test failed", "ExtractProgress(sess-b): found=%v err=%v, want no row: "+
			"the rest of the backlog stays untouched", found, perr)
	}
}

// TestManagerScheduledPassSkipsSessionReendedWithinQuietPeriod pins that
// quiet-period eligibility is rechecked at extraction time, not only at
// selection: the backlog is materialized at pass start, so a session that
// ends again while queued would otherwise be extracted mid-settling.
func TestManagerScheduledPassSkipsSessionReendedWithinQuietPeriod(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	server, log := modelServer(t, func(_ string, call int) (int, string) {
		if call == 1 {
			// While sess-a's unit is at the model, sess-b — already
			// selected — ends again just now: fresh activity inside the
			// quiet period.
			reended := time.Now().UTC().Format(time.RFC3339Nano)
			if _, err := side.ExecContext(ctx,
				"UPDATE sessions SET ended_at = ? WHERE id = 'sess-b'",
				reended,
			); err != nil {
				assert.Failf(t, "test failed", "re-ending sess-b: %v", err)
			}
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"),
		endedAgo(time.Hour))
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"),
		endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if calls := log.count(); calls != 2 {
		require.FailNowf(t, "test failed", "model calls = %d, want 2 (sess-a's units only): a "+
			"session re-ended within the quiet period must not reach "+
			"the model", calls)
	}
	if result.Sessions != 1 || result.Failed != 0 {
		require.FailNowf(t, "test failed", "result = %+v, want one completed session and no "+
			"failures: the re-ended session is drift, not an error", result)
	}
	if _, found, perr := d.ExtractProgress(
		ctx, "sess-b", m.Fingerprint(),
	); perr != nil || found {
		require.FailNowf(t, "test failed", "ExtractProgress(sess-b): found=%v err=%v, want no row: "+
			"the session is rediscovered once its quiet period elapses",
			found, perr)
	}
}

// TestManagerBadRequestStaysSessionScoped pins the other half of the
// endpoint-scoped contract: a 400 indicts this request's content, not the
// endpoint — the same server answers other units fine — so the pass must
// mark the row failed for per-session backoff and keep going instead of
// aborting.
func TestManagerBadRequestStaysSessionScoped(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(_ string, call int) (int, string) {
		if call == 1 {
			return http.StatusBadRequest, `{"error":"content refused"}`
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"),
		endedAgo(time.Hour))
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"),
		endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Failed != 1 || result.Sessions != 1 {
		require.FailNowf(t, "test failed", "result = %+v, want the refused session failed and the "+
			"other completed", result)
	}
	if calls := log.count(); calls < 2 {
		require.FailNowf(t, "test failed", "model calls = %d, want the pass to continue past the "+
			"refused session", calls)
	}
	progress, found, perr := d.ExtractProgress(ctx, "sess-a", m.Fingerprint())
	if perr != nil || !found {
		require.FailNowf(t, "test failed", "ExtractProgress: found=%v err=%v", found, perr)
	}
	if progress.State != db.ExtractProgressFailed {
		require.FailNowf(t, "test failed", "state = %s (%q), want failed with backoff",
			progress.State, progress.LastError)
	}
}

// TestManagerRepairsFailedZeroUnitSession pins that a zero-unit session
// reopened as failed converges back to done once the failure cause is gone:
// with zero units the extraction loop never commits a cursor advance, so
// nothing downstream repairs the row — the revisit itself must land it
// done, or the session retries after every backoff forever.
func TestManagerRepairsFailedZeroUnitSession(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// A single system message yields zero units: TurnsV1 skips system
	// rows, so the session is done by construction with nothing to
	// extract or ever advance a cursor over.
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "user", Content: "boot", IsSystem: true},
	}, nil)

	// A nanosecond backoff makes the repair pass immediately retryable.
	shortBackoff := func(c *ManagerConfig) { c.FailureBackoff = time.Nanosecond }
	fingerprint := newManager(t, d, server.URL, shortBackoff).Fingerprint()
	runPass := func(label string, opts PassOptions) db.ExtractProgress {
		t.Helper()
		if _, err := newManager(t, d, server.URL, shortBackoff).RunPass(
			ctx, opts,
		); err != nil {
			require.FailNowf(t, "test failed", "%s RunPass: %v", label, err)
		}
		progress, found, err := d.ExtractProgress(ctx, "sess-1", fingerprint)
		if err != nil || !found {
			require.FailNowf(t, "test failed", "%s ExtractProgress: found=%v err=%v", label, found, err)
		}
		return progress
	}
	setMessageCount := func(count int) {
		t.Helper()
		if _, err := side.ExecContext(ctx,
			"UPDATE sessions SET message_count = ? WHERE id = 'sess-1'",
			count,
		); err != nil {
			require.FailNowf(t, "test failed", "setting message_count: %v", err)
		}
		if err := d.BumpLocalModifiedAt(ctx, "sess-1"); err != nil {
			require.FailNowf(t, "test failed", "BumpLocalModifiedAt: %v", err)
		}
	}

	if progress := runPass("initial", PassOptions{}); progress.State != db.ExtractProgressDone {
		require.FailNowf(t, "test failed", "state = %s, want done for a zero-unit session",
			progress.State)
	}
	// The session row drifts to claim more messages than are stored (a
	// sync writing the row before the transcript), which fails the row.
	setMessageCount(2)
	if progress := runPass("mismatch", PassOptions{Full: true}); progress.State != db.ExtractProgressFailed {
		require.FailNowf(t, "test failed", "state = %s, want failed after the count mismatch",
			progress.State)
	}
	// The mismatch is corrected without changing the unit digest; the
	// revisit must repair the row instead of preserving the failure.
	setMessageCount(1)
	backdateSessionWrite(t, d)
	progress := runPass("repair", PassOptions{})
	if progress.State != db.ExtractProgressDone || progress.LastError != "" {
		require.FailNowf(t, "test failed", "progress = %s (%q), want done with a cleared error; a "+
			"zero-unit session must not stay failed forever",
			progress.State, progress.LastError)
	}
	if calls := log.count(); calls != 0 {
		require.FailNowf(t, "test failed", "model calls = %d, want 0 for a zero-unit session", calls)
	}
}

// TestManagerScheduledPassSkipsSessionsIneligibleAfterSelection pins that
// eligibility lost between candidate selection and the session's first
// snapshot is drift, not a pass failure: selection only returns eligible
// sessions, so one refused at the first snapshot was excluded concurrently.
// Aborting would throw away the pass's remaining candidates; the session
// must be skipped the way every later drift check skips.
func TestManagerScheduledPassSkipsSessionsIneligibleAfterSelection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	var moveErr error
	server, _ := modelServer(t, func(_ string, call int) (int, string) {
		if call == 1 {
			// While the manager waits on sess-a's model call, the other
			// candidates lose eligibility after selection.
			if _, err := side.ExecContext(ctx, "UPDATE sessions SET deleted_at = "+
				"'2026-01-01T00:00:00.000Z' WHERE id = 'sess-b'"); err != nil {
				assert.Failf(t, "test failed", "trashing session: %v", err)
			}
			if _, err := side.ExecContext(ctx,
				"DELETE FROM sessions WHERE id = 'sess-c'"); err != nil {
				assert.Failf(t, "test failed", "deleting session: %v", err)
			}
			_, moveErr = side.ExecContext(ctx,
				"UPDATE sessions SET project = 'scratch' WHERE id = 'sess-d'")
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "x"))
	})
	seedSession(t, d, "sess-a", turnMessages("fix the bug", "done"),
		endedAgo(time.Hour))
	seedSession(t, d, "sess-b", turnMessages("ship it", "shipped"),
		endedAgo(2*time.Hour))
	seedSession(t, d, "sess-c", turnMessages("try this", "tried"),
		endedAgo(3*time.Hour))
	seedSession(t, d, "sess-d", turnMessages("check this", "checked"),
		endedAgo(4*time.Hour))
	d.SetExtractProjectFilter(nil, []string{"scratch"})
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	server.Close() // Join the handler before asserting the reassignment result.
	require.NoError(t, moveErr, "reclassifying session")
	require.NoError(t, err, "ineligibility after selection is drift, not a pass failure")
	assert.Equal(t, 1, result.Sessions)
	assert.Zero(t, result.Failed)
	for _, id := range []string{"sess-b", "sess-c", "sess-d"} {
		if _, found, err := d.ExtractProgress(
			ctx, id, m.Fingerprint(),
		); err != nil || found {
			require.FailNowf(t, "test failed", "ExtractProgress(%s) = found=%v err=%v; a session "+
				"skipped before its snapshot must leave no progress row",
				id, found, err)
		}
	}
}

// TestManagerExplicitActivateServesFirstPartialCorpus pins the operator
// scenario the first corpus exists for: on a large archive the whole backlog
// takes a long time to distill, and while no generation is active nothing is
// being served, so an explicit activation may start serving what has been
// extracted so far instead of waiting for complete coverage. Extraction is
// unaffected — the rest of the backlog is still distilled, and once the
// generation is active those entries are written straight to served, which is
// why one early activation is the whole mechanism.
func TestManagerExplicitActivateServesFirstPartialCorpus(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	seedSession(t, d, "sess-2", turnMessages("c", "d"), nil)
	m := newManager(t, d, server.URL, nil)

	_, err := m.RunPass(ctx, PassOptions{SessionID: "sess-1"})
	require.NoError(t, err, "single-session RunPass")
	served, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	require.NoError(t, err)
	require.Empty(t, served, "a building generation stages its entries")

	require.NoError(t, m.Activate(ctx),
		"with nothing serving, the first corpus may activate on partial "+
			"coverage: sess-2 is still eligible and not yet extracted")
	served, err = d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	require.NoError(t, err)
	assert.Len(t, served, 2,
		"both entries of the one extracted session must start serving")

	// The backlog is not abandoned by activating early, and a later pass's
	// output needs no second activation to appear.
	status, err := m.Status(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, status.EligibleBacklog,
		"sess-2 must still be waiting to be extracted")
	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err, "pass after activation")
	assert.Equal(t, 1, result.Sessions)
	served, err = d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	require.NoError(t, err)
	assert.Len(t, served, 4,
		"an active generation's later entries serve as they are produced")
	staged, err := d.ListRecallEntries(ctx,
		db.RecallQuery{Status: "archived", Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, staged)
}

// TestManagerExplicitActivateRefusesUncoveredReplacement pins the other half:
// once a corpus is serving, an explicit activation of a replacement
// generation must not retire it while eligible sessions were never extracted
// under the replacement.
func TestManagerExplicitActivateRefusesUncoveredReplacement(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)

	// A complete, serving first corpus.
	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	require.True(t, result.Activated, "full coverage must activate")

	// A second generation, differing only in a fingerprint input, covers one
	// of the two eligible sessions.
	seedSession(t, d, "sess-2", turnMessages("c", "d"), nil)
	replacement := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.Identity = ModelIdentity{Model: "test-model", Deployment: "next"}
		cfg.Client.Model = "test-model"
	})
	require.NotEqual(t, m.Fingerprint(), replacement.Fingerprint())
	_, err = replacement.RunPass(ctx, PassOptions{SessionID: "sess-2"})
	require.NoError(t, err, "single-session RunPass")

	err = replacement.Activate(ctx)
	require.ErrorIs(t, err, db.ErrExtractActivationBlocked,
		"sess-1 is eligible and was never extracted under the replacement")
	served, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	require.NoError(t, err)
	require.NotEmpty(t, served,
		"a refused activation must leave the served corpus in place")
	for _, entry := range served {
		assert.Equal(t, m.Fingerprint(), entry.SourceRunID,
			"only the complete generation may serve")
	}
	staged, err := d.ListRecallEntries(ctx,
		db.RecallQuery{Status: "archived", Limit: 50})
	require.NoError(t, err)
	require.NotEmpty(t, staged)
	for _, entry := range staged {
		assert.Equal(t, replacement.Fingerprint(), entry.SourceRunID,
			"the refused generation's entries stay staged")
	}
}

// TestManagerRevisitRestoresRevokedProvenance pins the same-digest repair:
// evidence digests cover ignored rows the units digest does not, so the
// reconciler can revoke provenance while the extraction output is
// unchanged. A revisit must rebind the evidence against the current
// transcript and restore the entry instead of settling the stamp over a
// permanently dark corpus.
func TestManagerRevisitRestoresRevokedProvenance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")
	d, err := db.Open(t.Context(), path)
	if err != nil {
		require.FailNowf(t, "test failed", "opening archive: %v", err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			assert.Failf(t, "test failed", "closing archive: %v", err)
		}
	})
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("a", "b"), nil)
	m := newManager(t, d, server.URL, nil)
	if _, err := m.RunPass(ctx, PassOptions{}); err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}

	side, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		require.FailNowf(t, "test failed", "opening side connection: %v", err)
	}
	t.Cleanup(func() { _ = side.Close() })
	if _, err := side.ExecContext(ctx,
		"UPDATE recall_entries SET provenance_ok = 0"); err != nil {
		require.FailNowf(t, "test failed", "revoking provenance: %v", err)
	}
	if _, err := side.ExecContext(ctx,
		"UPDATE recall_evidence SET content_digest = 'stale'"); err != nil {
		require.FailNowf(t, "test failed", "staling evidence: %v", err)
	}
	if err := d.BumpLocalModifiedAt(ctx, "sess-1"); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	settleSessionWrite(t, d)

	if _, err := m.RunPass(ctx, PassOptions{Full: true}); err != nil {
		require.FailNowf(t, "test failed", "RunPass full: %v", err)
	}
	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	if err != nil {
		require.FailNowf(t, "test failed", "ListRecallEntries: %v", err)
	}
	if len(entries) == 0 {
		require.FailNow(t, "expected extracted entries")
	}
	for _, entry := range entries {
		if !entry.ProvenanceOK {
			require.FailNowf(t, "test failed", "entry %s provenance not restored by the revisit",
				entry.ID)
		}
		if len(entry.Evidence) != 1 || entry.Evidence[0].ContentDigest == "" ||
			entry.Evidence[0].ContentDigest == "stale" {
			require.FailNowf(t, "test failed", "entry %s evidence was not rebound", entry.ID)
		}
	}
}

// TestManagerRunPassRefusesTranscriptMatchingSecretRules covers the stale
// scan stamp: archives written by older binaries can carry a current-looking
// clean stamp over content the scan never saw (an incremental append whose
// deferred rescan crashed before it landed). The stamp is only a claim; the
// boundary must re-check the content it actually sends.
func TestManagerRunPassRefusesTranscriptMatchingSecretRules(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	secret := "ghp_" + "9KxT2mQ7Rw4ZpL8sVn3JdY6bF1cH5gAe0UqM"
	// seedSession stamps a clean current full scan regardless of content —
	// exactly the stale-stamp shape.
	seedSession(t, d, "sess-1",
		turnMessages("here is my token "+secret, "acknowledged"), nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	assert.Equal(t, 0, log.count(),
		"secret-bearing transcript must never reach the model")
	assert.Equal(t, 1, result.Failed)
	assert.Zero(t, result.Sessions)
	assert.Zero(t, result.Entries)

	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, db.ExtractProgressFailed, progress.State)
	assert.Contains(t, progress.LastError, "secrets scan --backfill")
}

// TestManagerRunPassDiscardsEntriesWhenRevisitFindsSecrets grows an already
// extracted session with secret-bearing content under a restored clean stamp
// (growSession re-stamps, modeling the interrupted-rescan archive). The full
// pass revisit must drop the session's generated entries and fail it closed
// instead of topping it up.
func TestManagerRunPassDiscardsEntriesWhenRevisitFindsSecrets(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-1", turnMessages("fix the bug", "done"), nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, result.Sessions)
	cleanCalls := log.count()
	require.Positive(t, cleanCalls)

	secret := "ghp_" + "Vn3JdY6bF1cH5gAe0UqM9KxT2mQ7Rw4ZpL8s"
	growSession(t, d, "sess-1",
		turnMessages("new token is "+secret, "noted"), 2)

	result, err = m.RunPass(ctx, PassOptions{Full: true})
	require.NoError(t, err)
	assert.Equal(t, cleanCalls, log.count(),
		"the grown secret-bearing transcript must not reach the model")
	assert.Equal(t, 1, result.Failed)
	assert.Zero(t, result.Entries)

	entries, err := d.ListRecallEntries(ctx, db.RecallQuery{Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, entries,
		"entries extracted before the secret appeared must be discarded")

	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, db.ExtractProgressFailed, progress.State)
	assert.Contains(t, progress.LastError, "secrets scan --backfill")
}

func TestManagerAllowCandidateFindingsExtractsCandidateOnlySessions(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// A full scan recorded only a candidate-confidence match (a high-entropy
	// path, a JWT-shaped identifier): leak count zero. With
	// candidate_findings = "allow" that must not keep the session out.
	seedSession(t, d, "sess-candidate", turnMessages("a", "b"), nil)
	if err := d.ReplaceSessionSecretFindings(ctx,
		"sess-candidate",
		[]db.SecretFinding{{
			SessionID:     "sess-candidate",
			RuleName:      "high-entropy-assignment",
			Confidence:    "candidate",
			LocationKind:  "message",
			RedactedMatch: "…AHm",
		}},
		0, secrets.RulesVersion(),
	); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	m := newManager(t, d, server.URL, func(c *ManagerConfig) {
		c.AllowCandidateFindings = true
	})

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 1 || result.Failed != 0 || log.count() == 0 {
		require.FailNowf(t, "test failed", "candidate-only session must be extracted when candidate "+
			"findings are allowed: %+v, %d calls", result, log.count())
	}
	if _, err := m.RunPass(ctx, PassOptions{SessionID: "sess-candidate"}); err != nil {
		require.FailNowf(t, "test failed", "explicit run on a candidate-only session must be accepted: %v", err)
	}
}

func TestManagerAllowCandidateFindingsStillRefusesDefinite(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// The relaxed policy narrows the gate to definite findings; it must not
	// open it. A definite finding (leak count 1) keeps the session out.
	seedSession(t, d, "sess-definite", turnMessages("a", "b"), nil)
	if err := d.ReplaceSessionSecretFindings(ctx,
		"sess-definite",
		[]db.SecretFinding{{
			SessionID:     "sess-definite",
			RuleName:      "aws-access-key-id",
			Confidence:    "definite",
			LocationKind:  "message",
			RedactedMatch: "AKIA…",
		}},
		1, secrets.RulesVersion(),
	); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	m := newManager(t, d, server.URL, func(c *ManagerConfig) {
		c.AllowCandidateFindings = true
	})

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Sessions != 0 || log.count() != 0 {
		require.FailNowf(t, "test failed", "definite finding must still exclude the session: %+v, "+
			"%d calls", result, log.count())
	}
	if _, err := m.RunPass(ctx, PassOptions{SessionID: "sess-definite"}); err == nil {
		require.FailNow(t, "explicit run on a session with a definite finding must be refused")
	}
	if log.count() != 0 {
		require.FailNow(t, "refusal must happen before any model call")
	}
}

func TestManagerAllowCandidateFindingsPreSendScanIgnoresCandidateText(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, alwaysEntries(t, "x"))
	// The transcript itself contains candidate-tier material (a high-entropy
	// assignment) that the pre-send re-scan would normally reject "despite a
	// current scan stamp". Under the relaxed policy the re-scan applies
	// definite rules only, so the unit reaches the model.
	seedSession(t, d, "sess-entropy", turnMessages(
		"set GDRIVE_FOLDER=1a4UzQ9x7LmP3nR8vT2wY5bC6dE0fG1hJ4kL7mNAHm and sync",
		"done",
	), nil)
	if err := d.ReplaceSessionSecretFindings(ctx,
		"sess-entropy", nil, 0, secrets.RulesVersion(),
	); err != nil {
		require.FailNow(t, fmt.Sprint(err))
	}
	m := newManager(t, d, server.URL, func(c *ManagerConfig) {
		c.AllowCandidateFindings = true
	})

	result, err := m.RunPass(ctx, PassOptions{})
	if err != nil {
		require.FailNowf(t, "test failed", "RunPass: %v", err)
	}
	if result.Failed != 0 || result.Sessions != 1 || log.count() == 0 {
		require.FailNowf(t, "test failed", "candidate-tier text must not fail the pre-send scan when "+
			"candidate findings are allowed: %+v, %d calls", result, log.count())
	}
}

func TestManagerArchiveContentBeforeModelCall(t *testing.T) {
	for _, scheduled := range []bool{false, true} {
		for _, policy := range []config.ArchiveContent{
			config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage,
		} {
			t.Run(fmt.Sprintf("scheduled=%t/%s", scheduled, policy), func(t *testing.T) {
				d := newTestArchive(t)
				seedSession(t, d, "stored-session", turnMessages("fix the test", "pinned the clock"), nil)
				server, calls := modelServer(t, alwaysEntries(t, "clock decision"))
				manager := newManager(t, d, server.URL, nil)
				// Changing policy leaves old transcript rows until the archive rebuild.
				d.SetArchiveContent(policy)
				var result PassResult
				var err error
				if scheduled {
					var started bool
					started, result, err = manager.TryPass(t.Context(), PassOptions{})
					assert.True(t, started)
				} else {
					result, err = manager.RunPass(t.Context(), PassOptions{SessionID: "stored-session"})
				}
				if policy.UsageOnly() {
					assert.ErrorIs(t, err, db.ErrArchiveContentExcluded)
					assert.Zero(t, calls.count(), "no stored transcript may reach the model")
					assert.Zero(t, result.Units)
				} else {
					require.NoError(t, err)
					assert.Equal(t, 2, calls.count())
					assert.Equal(t, 2, result.Entries)
				}
			})
		}
	}
}

// coveredSessions reports which of ids have a progress row under the
// manager's generation, in the order given, so a pass's reach can be read
// without depending on how far each session got.
func coveredSessions(
	t *testing.T, d *db.DB, fingerprint string, ids ...string,
) []string {
	t.Helper()
	var covered []string
	for _, id := range ids {
		_, ok, err := d.ExtractProgress(t.Context(), id, fingerprint)
		require.NoError(t, err)
		if ok {
			covered = append(covered, id)
		}
	}
	return covered
}

// TestManagerNewestFirstPassesLeaveNoOlderSessionBehind pins newest-first
// ordering against the discovery watermark, which is the one interaction
// that could strand work: the watermark bounds discovery to sessions written
// at or after it, and if it advanced from the rows a pass happened to
// process, walking the archive newest-first would move it past the older
// sessions the pass had not reached and they would never be extracted. It
// advances from the pass start instead, and only on a pass that took
// everything it found, so bounded passes eat the backlog from the recent end
// while the oldest session still gets extracted. A session that arrives
// afterwards with an old ended_at is discovered on its write time, not its
// end time, so it is not stranded either.
func TestManagerNewestFirstPassesLeaveNoOlderSessionBehind(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, _ := modelServer(t, alwaysEntries(t, "x"))
	seedSession(t, d, "sess-newest", turnMessages("a", "b"), endedAgo(time.Hour))
	seedSession(t, d, "sess-middle", turnMessages("c", "d"), endedAgo(2*time.Hour))
	seedSession(t, d, "sess-oldest", turnMessages("e", "f"), endedAgo(3*time.Hour))
	// A zero quiet period puts the watermark at each completed pass's start,
	// so it actually bounds the next pass's discovery against these fixtures.
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.QuietPeriod = 0
	})
	all := []string{"sess-newest", "sess-middle", "sess-oldest"}

	result, err := m.RunPass(ctx, PassOptions{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Sessions)
	assert.Equal(t, []string{"sess-newest"},
		coveredSessions(t, d, m.Fingerprint(), all...),
		"a bounded pass takes the newest end of the backlog first")

	result, err = m.RunPass(ctx, PassOptions{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Sessions)
	assert.Equal(t, []string{"sess-newest", "sess-middle"},
		coveredSessions(t, d, m.Fingerprint(), all...),
		"a bounded pass must not advance the watermark past what it skipped")

	result, err = m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Sessions)
	assert.Equal(t, all, coveredSessions(t, d, m.Fingerprint(), all...),
		"the oldest session is reached even though it is ordered last")
	assert.True(t, result.Activated,
		"full coverage activates the generation as it always did")
	status, err := m.Status(ctx)
	require.NoError(t, err)
	assert.Zero(t, status.EligibleBacklog)

	// The unlimited pass advanced the watermark. A session written now but
	// ended before every session already extracted is still discovered:
	// discovery is bounded by write time, which the newest-first ordering
	// does not touch.
	seedSession(t, d, "sess-late-arrival",
		turnMessages("g", "h"), endedAgo(10*time.Hour))
	settleSessionWrite(t, d)

	result, err = m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Sessions)
	assert.Equal(t, []string{"sess-late-arrival"},
		coveredSessions(t, d, m.Fingerprint(), "sess-late-arrival"),
		"a late-arriving old session must not be stranded by the watermark")
}

// requestText returns the content of the request message with role.
func requestText(t *testing.T, request map[string]any, role string) string {
	t.Helper()
	messages, ok := request["messages"].([]any)
	require.True(t, ok, "request has no messages array")
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		require.True(t, ok, "request message is not an object")
		if message["role"] == role {
			content, ok := message["content"].(string)
			require.True(t, ok, "request message content is not a string")
			return content
		}
	}
	require.FailNowf(t, "test failed", "request has no %s message", role)
	return ""
}

// requestEntryTypes returns the entry type enum the request schema offers.
func requestEntryTypes(t *testing.T, request map[string]any) []string {
	t.Helper()
	node := any(request)
	for _, key := range []string{
		"response_format", "json_schema", "schema", "properties", "entries",
		"items", "properties", "type",
	} {
		object, ok := node.(map[string]any)
		require.True(t, ok, "request schema has no object at %q", key)
		node = object[key]
	}
	object, ok := node.(map[string]any)
	require.True(t, ok, "request schema has no type property")
	raw, ok := object["enum"].([]any)
	require.True(t, ok, "type property has no enum")
	types := make([]string, 0, len(raw))
	for _, value := range raw {
		name, ok := value.(string)
		require.True(t, ok, "enum value %v is not a string", value)
		types = append(types, name)
	}
	return types
}

var (
	allEntryTypesLiteral = []string{
		"fact", "decision", "procedure", "warning", "preference", "open_question",
	}
	unexecutedEntryTypesLiteral = []string{
		"fact", "decision", "warning", "preference", "open_question",
	}
)

func toolUnitSession() []db.Message {
	return []db.Message{
		{Role: "user", Content: "tool-unit marker: set up CI for this repo"},
		{Role: "assistant", Content: "I'll look at the existing workflows first."},
		{
			Role:    "assistant",
			Content: "Listing the workflow directory.\n[Bash: ls .github/workflows]",
			ToolCalls: []db.ToolCall{{
				ToolName:  "Bash",
				Category:  "Bash",
				ToolUseID: "call-1",
				InputJSON: `{"command":"ls .github/workflows"}`,
			}},
		},
		{Role: "assistant", Content: "There is no deploy workflow yet. I suggest adding " +
			".github/workflows/deploy.yml with staging and production jobs."},
	}
}

// TestManagerUnexecutedActionUnitRequest reproduces the issue: a proposal-only
// assistant turn with no stored tool call must not be offered 'procedure',
// while a tool-using unit and the intent unit keep today's request.
func TestManagerUnexecutedActionUnitRequest(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "proposal_only.txt"))
	require.NoError(t, err)
	d := newTestArchive(t)
	server, log := modelServer(t, func(string, int) (int, string) {
		return http.StatusOK, completionBody(t, `{"entries":[]}`)
	})
	seedSession(t, d, "sess-proposal", []db.Message{
		{Role: "user", Content: "proposal marker: how should CI deploy?"},
		{Role: "assistant", Content: string(fixture)},
	}, nil)
	seedSession(t, d, "sess-tool", toolUnitSession(), nil)
	m := newManager(t, d, server.URL, nil)

	_, err = m.RunPass(t.Context(), PassOptions{})
	require.NoError(t, err)

	action, _ := log.byUserText(t, "Here's what I'd suggest for CI.")
	assert.Equal(t, unexecutedEntryTypesLiteral, requestEntryTypes(t, action))
	system := requestText(t, action, "system")
	assert.True(t, strings.HasPrefix(system, "No tool ran in this segment"),
		"system prompt = %q", system)
	assert.True(t, strings.HasSuffix(system, "\n\naction prompt"), "system prompt = %q", system)

	intent, _ := log.byUserText(t, "proposal marker")
	assert.Equal(t, "intent prompt", requestText(t, intent, "system"))
	assert.Equal(t, allEntryTypesLiteral, requestEntryTypes(t, intent))

	_, body := log.byUserText(t, "Listing the workflow directory.")
	golden, err := os.ReadFile(filepath.Join("testdata", "tool_unit_request.golden.json"))
	require.NoError(t, err)
	var want, got map[string]any
	require.NoError(t, json.Unmarshal(golden, &want))
	require.NoError(t, json.Unmarshal(body, &got))
	assert.Equal(t, want["messages"], got["messages"])
	assert.Equal(t, want["response_format"], got["response_format"])
	assert.ElementsMatch(t, slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(got)))
}

func TestManagerToolEvidenceIsWindowLocal(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "proposal_only.txt"))
	require.NoError(t, err)
	cases := []struct {
		name      string
		toolText  string
		proposals []db.Message
		marker    string
	}{
		{
			name: "oversized proposal", toolText: "tool marker: listed workflows",
			proposals: []db.Message{{Role: "assistant", Content: string(fixture)}},
			marker:    "Here's what I'd suggest for CI.",
		},
		{
			name: "ordinary packed proposal", toolText: "tool marker: " + strings.Repeat("x", 65),
			proposals: []db.Message{
				{Role: "assistant", Content: "proposal marker: add CI"},
				{Role: "assistant", Content: "Use a deploy job."},
			},
			marker: "proposal marker",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestArchive(t)
			server, log := modelServer(t, func(string, int) (int, string) {
				return http.StatusOK, completionBody(t, `{"entries":[]}`)
			})
			messages := []db.Message{{
				Role: "assistant", Content: tc.toolText,
				ToolCalls: []db.ToolCall{{ToolName: "Bash", Category: "Bash"}},
			}}
			messages = append(messages, tc.proposals...)
			seedSession(t, d, "sess-1", messages, nil)
			m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
				cfg.Segmenter = TurnsV1{MaxWindowChars: 100}
			})

			_, err := m.RunPass(t.Context(), PassOptions{})
			require.NoError(t, err)
			require.Len(t, log.all(), 2)
			tool, _ := log.byUserText(t, "tool marker")
			assert.Equal(t, allEntryTypesLiteral, requestEntryTypes(t, tool))
			assert.Equal(t, "action prompt", requestText(t, tool, "system"))
			proposal, _ := log.byUserText(t, tc.marker)
			assert.Equal(t, unexecutedEntryTypesLiteral, requestEntryTypes(t, proposal))
			assert.Equal(t, unexecutedActionPreamble+"\n\naction prompt", requestText(t, proposal, "system"))
		})
	}
}

// TestManagerToolResultRowsKeepRequest pins that tool output stored without
// a call, inside the run or as a visible user row just before it, keeps the
// action unit on today's request.
func TestManagerToolResultRowsKeepRequest(t *testing.T) {
	cases := []struct {
		name       string
		messages   []db.Message
		marker     string
		restricted bool
	}{
		{
			name: "assistant tool-result row in the run",
			messages: []db.Message{
				{Role: "user", Content: "add retries"},
				{Role: "assistant", Content: "I will add retries to the client."},
				{
					Role: "assistant", Content: "ran tests\nok",
					SourceSubtype: parser.SourceSubtypeToolResult,
				},
			},
			marker: "I will add retries",
		},
		{
			name: "assistant row with only the tool-use flag",
			messages: []db.Message{
				{Role: "user", Content: "check the build"},
				{Role: "assistant", Content: "I suggest running the build.", HasToolUse: true},
			},
			marker: "I suggest running the build.",
		},
		{
			name: "empty tool-role row after a proposal block",
			messages: []db.Message{
				{Role: "user", Content: "check the build"},
				{Role: "assistant", Content: "I suggest running the build."},
				{Role: string(parser.RoleTool), Content: ""},
			},
			marker: "I suggest running the build.",
		},
		{
			name: "system tool-result row between proposal and narration",
			messages: []db.Message{
				{Role: "user", Content: "run the tests"},
				{Role: "assistant", Content: "I will run the tests."},
				{
					Role: "user", Content: "ok", IsSystem: true,
					SourceSubtype: parser.SourceSubtypeToolResult,
				},
				{Role: "assistant", Content: "Tests pass."},
			},
			marker: "Tests pass.",
		},
		{
			name: "user tool-result row before the narration",
			messages: []db.Message{
				{Role: "user", Content: "add the config"},
				{
					Role: "assistant", Content: "Writing the config.",
					ToolCalls: []db.ToolCall{{ToolName: "Write", Category: "Write"}},
				},
				{
					Role: "user", Content: "[1 tool result(s)]",
					SourceSubtype: parser.SourceSubtypeToolResult,
				},
				{Role: "assistant", Content: "Done, I added the config."},
			},
			marker: "Done, I added the config.",
		},
		{
			name: "ordinary user message before the narration",
			messages: []db.Message{
				{Role: "user", Content: "add the config"},
				{
					Role: "assistant", Content: "Writing the config.",
					ToolCalls: []db.ToolCall{{ToolName: "Write", Category: "Write"}},
				},
				{Role: "user", Content: "thanks"},
				{Role: "assistant", Content: "Done, I added the config."},
			},
			marker:     "Done, I added the config.",
			restricted: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestArchive(t)
			server, log := modelServer(t, func(string, int) (int, string) {
				return http.StatusOK, completionBody(t, `{"entries":[]}`)
			})
			seedSession(t, d, "sess-1", tc.messages, nil)
			m := newManager(t, d, server.URL, nil)

			_, err := m.RunPass(t.Context(), PassOptions{})
			require.NoError(t, err)

			request, _ := log.byUserText(t, tc.marker)
			system := requestText(t, request, "system")
			if tc.restricted {
				assert.Equal(t, unexecutedEntryTypesLiteral, requestEntryTypes(t, request))
				assert.Equal(t, unexecutedActionPreamble+"\n\naction prompt", system)
				return
			}
			assert.Equal(t, allEntryTypesLiteral, requestEntryTypes(t, request))
			assert.Equal(t, "action prompt", system)
		})
	}
}

// TestManagerUnexecutedPreambleWrapsOverride pins that the preamble prepends
// to whatever action prompt resolution produced, including an override.
func TestManagerUnexecutedPreambleWrapsOverride(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(string, int) (int, string) {
		return http.StatusOK, completionBody(t, `{"entries":[]}`)
	})
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "assistant", Content: "I suggest adding a cache."},
	}, nil)
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.Prompts[RoleAction] = "custom override"
	})

	_, err := m.RunPass(t.Context(), PassOptions{})
	require.NoError(t, err)

	requests := log.all()
	require.Len(t, requests, 1)
	assert.Equal(t, unexecutedActionPreamble+"\n\ncustom override",
		requestText(t, requests[0], "system"))
}

// TestManagerRestrictedProcedureFailsOnlyItsSession pins that a server which
// ignores the narrowed enum fails the offending session behind its backoff
// while the pass continues through the rest of the backlog.
func TestManagerRestrictedProcedureFailsOnlyItsSession(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(text string, _ int) (int, string) {
		if strings.Contains(text, "deploy.yml") {
			return http.StatusOK, completionBody(t, `{"entries":[{"type":"procedure",`+
				`"title":"Added deploy.yml","body":"Added the workflow.","entities":[]}]}`)
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "cache idea"))
	})
	seedSession(t, d, "sess-a", []db.Message{
		{Role: "assistant", Content: "I suggest adding .github/workflows/deploy.yml."},
	}, endedAgo(time.Hour))
	seedSession(t, d, "sess-b", []db.Message{
		{Role: "assistant", Content: "I suggest adding a cache."},
	}, endedAgo(2*time.Hour))
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Failed)
	assert.Len(t, log.all(), 2, "the pass must continue past the rejected unit")
	entry, readErr := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-a", 0, 0))
	require.NoError(t, readErr)
	assert.Nil(t, entry)

	progress, found, err := d.ExtractProgress(ctx, "sess-a", m.Fingerprint())
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, db.ExtractProgressFailed, progress.State)
	assert.Equal(t, 0, progress.UnitCursor)
	assert.Contains(t, progress.LastError, "does not allow")
	progress, found, err = d.ExtractProgress(ctx, "sess-b", m.Fingerprint())
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, db.ExtractProgressDone, progress.State)
}

// TestManagerUnexecutedActionUnitAcceptsEmpty pins that an empty response
// still completes a restricted unit.
func TestManagerUnexecutedActionUnitAcceptsEmpty(t *testing.T) {
	d := newTestArchive(t)
	ctx := t.Context()
	server, log := modelServer(t, func(string, int) (int, string) {
		return http.StatusOK, completionBody(t, `{"entries":[]}`)
	})
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "assistant", Content: "I suggest adding a cache."},
	}, nil)
	m := newManager(t, d, server.URL, nil)

	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Sessions)
	assert.Equal(t, 0, result.Failed)
	assert.Equal(t, 0, result.Entries)
	require.Len(t, log.all(), 1)
	progress, found, err := d.ExtractProgress(ctx, "sess-1", m.Fingerprint())
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, db.ExtractProgressDone, progress.State)
}

// TestManagerSplitCarriesToolUse pins that every leaf of a split restricted
// unit is sent restricted.
func TestManagerSplitCarriesToolUse(t *testing.T) {
	d := newTestArchive(t)
	server, log := modelServer(t, func(text string, _ int) (int, string) {
		if utf8.RuneCountInString(text) > 80 {
			return http.StatusBadRequest,
				`{"error":{"code":"context_length_exceeded","message":"too long"}}`
		}
		return http.StatusOK, completionBody(t, entriesJSON(t, "leaf"))
	})
	seedSession(t, d, "sess-1", []db.Message{
		{Role: "assistant", Content: strings.Repeat("abcde ", 30)},
	}, nil)
	m := newManager(t, d, server.URL, func(cfg *ManagerConfig) {
		cfg.Segmenter = TurnsV1{MaxWindowChars: 400}
	})

	result, err := m.RunPass(t.Context(), PassOptions{})
	require.NoError(t, err)
	require.Equal(t, 0, result.Failed)
	requests := log.all()
	require.Greater(t, len(requests), 2, "the unit must split into several leaves")
	for i, request := range requests {
		assert.Equal(t, unexecutedEntryTypesLiteral, requestEntryTypes(t, request), "request %d", i)
		assert.Equal(t, unexecutedActionPreamble+"\n\naction prompt",
			requestText(t, request, "system"), "request %d", i)
	}
}

func TestUnitsDigestCoversToolUse(t *testing.T) {
	units := func(toolUse bool) []Unit {
		return []Unit{
			{Role: RoleIntent, Text: "ask", OrdinalStart: 0, OrdinalEnd: 0},
			{Role: RoleAction, Text: "did it", OrdinalStart: 1, OrdinalEnd: 1, ToolUse: toolUse},
		}
	}
	without, with := unitsDigest(units(false)), unitsDigest(units(true))
	assert.Equal(t, without, unitsDigest(units(false)))
	assert.Equal(t, with, unitsDigest(units(true)))
	assert.NotEqual(t, without, with)
}

// TestUnexecutedActionUnitsLive runs the issue's proposal-only fixture through
// a real manager pass against a configured model, so the extractSession gate
// decides the request. It asserts only the schema guarantee; wording is left
// to review of the logged entries. Opt in with AGENTSVIEW_RECALL_TEST_ENDPOINT
// and AGENTSVIEW_RECALL_TEST_MODEL (optional AGENTSVIEW_RECALL_TEST_API_KEY).
func TestUnexecutedActionUnitsLive(t *testing.T) {
	endpoint := strings.TrimSpace(os.Getenv("AGENTSVIEW_RECALL_TEST_ENDPOINT"))
	model := strings.TrimSpace(os.Getenv("AGENTSVIEW_RECALL_TEST_MODEL"))
	if endpoint == "" || model == "" {
		t.Skip("set AGENTSVIEW_RECALL_TEST_ENDPOINT and AGENTSVIEW_RECALL_TEST_MODEL")
	}
	profile, err := ResolveProfile("", model)
	require.NoError(t, err)
	fixture, err := os.ReadFile(filepath.Join("testdata", "proposal_only.txt"))
	require.NoError(t, err)

	d := newTestArchive(t)
	ctx := t.Context()
	seedSession(t, d, "sess-live", []db.Message{
		{Role: "assistant", Content: string(fixture)},
	}, nil)
	m := newManager(t, d, endpoint, func(cfg *ManagerConfig) {
		cfg.Client.APIKey = os.Getenv("AGENTSVIEW_RECALL_TEST_API_KEY")
		cfg.Client.Model = model
		cfg.Client.Request = profile.Request
		cfg.Prompts = PromptsFor(profile, nil)
		cfg.Identity = ModelIdentity{Model: model}
		cfg.MaxAttempts = 1
	})

	result, err := m.RunPass(ctx, PassOptions{})
	require.NoError(t, err)
	require.Equal(t, 0, result.Failed, "the model returned an entry type the request did not allow")
	for i := range maxResponseEntries {
		entry, err := d.GetRecallEntry(ctx, EntryID(m.Fingerprint(), "sess-live", 0, i))
		require.NoError(t, err)
		if entry == nil {
			break
		}
		t.Logf("model=%s entry=%d type=%s title=%q body=%q", model, i, entry.Type, entry.Title, entry.Body)
		assert.NotEqual(t, "procedure", entry.Type)
	}
}
