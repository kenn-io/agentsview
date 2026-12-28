package service_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/integrations/docbank"
	"go.kenn.io/agentsview/internal/service"
)

func TestFileReferencesDisabled(t *testing.T) {
	svc, _ := newDirectTestSvc(t)
	out, err := service.FileReferences(t.Context(), svc, "missing")
	require.NoError(t, err)
	assert.Equal(t, "disabled", out.Integration)
	assert.Empty(t, out.Occurrences)
}

func TestFileReferencesEmptyAndParameterizedFiles(t *testing.T) {
	for _, tc := range []struct {
		name, uri, digest string
		size              int64
	}{
		{"empty", "data:text/plain;base64,", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", 0},
		{"parameters", "data:text/plain;charset=utf-8;base64,YWJj", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, env := newDirectTestSvc(t)
			id := env.InsertSession(t)
			require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: `[{"type":"file","uri":"` + tc.uri + `"}]`}}}}))
			t.Setenv("DOCBANK_TEST_KEY", "test-key")
			var requests atomic.Int32
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, tc.digest, r.URL.Query().Get("sha256"))
				_, _ = w.Write([]byte(`{"items":[],"total":0}`))
			}))
			defer stub.Close()
			svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
			out, err := service.FileReferences(t.Context(), svc, id)
			require.NoError(t, err)
			assert.Equal(t, int32(1), requests.Load())
			require.Len(t, out.Occurrences, 1)
			assert.Equal(t, tc.digest, out.Occurrences[0].SHA256)
			assert.Equal(t, new(tc.size), out.Occurrences[0].Size)
			assert.Equal(t, "text/plain", out.Occurrences[0].MediaType)
			assert.Equal(t, "not_found", out.Occurrences[0].State)
		})
	}
}

func TestFileReferencesRetainedImages(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	const digest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	const inline = `[{"type":"input_image","image_url":"data:image/png;base64,YWJj"}]`
	const offloaded = `[{"type":"agentsview_image","image_ref":"asset://` + digest + `.png","media_type":"image/png","byte_size":3}]`
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 4, Role: "assistant", Content: "image", HasToolUse: true, ToolCalls: []db.ToolCall{
		{ToolUseID: "read-1", ToolName: "Read", ResultContent: inline, ResultEvents: []db.ToolResultEvent{{EventIndex: 0, Source: "tool_result", Status: "completed", Content: offloaded}}},
		{ToolUseID: "read-2", ToolName: "Read", ResultContent: inline},
	}}}))
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "tools", ToolCalls: []db.ToolCall{
		{ToolName: "Read", ResultContent: inline},
		{ToolName: "Read", ResultContent: inline},
	}}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	var requests atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, digest, r.URL.Query().Get("sha256"))
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	assert.Equal(t, int32(1), requests.Load())
	require.Len(t, out.Occurrences, 5)
	assert.Equal(t, new(0), out.Occurrences[0].CallIndex)
	assert.Equal(t, new(1), out.Occurrences[1].CallIndex)
	for _, occurrence := range out.Occurrences[:2] {
		assert.Equal(t, new(""), occurrence.ToolUseID)
	}
	for _, occurrence := range out.Occurrences[2:] {
		assert.Equal(t, 4, occurrence.MessageOrdinal)
		assert.Equal(t, "not_found", occurrence.State)
		assert.Equal(t, digest, occurrence.SHA256)
	}
	require.NotNil(t, out.Occurrences[3].EventIndex)
	assert.Equal(t, 0, *out.Occurrences[3].EventIndex)
	assert.Equal(t, "read-2", *out.Occurrences[4].ToolUseID)
	_, err = service.FileReferences(t.Context(), svc, "missing")
	assert.ErrorIs(t, err, service.ErrSessionNotFound)
}

func TestFileReferencesInlineMarkdownImage(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Role: "assistant", Content: "![chart](data:image/png;base64,YWJj)"}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	const digest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, digest, r.URL.Query().Get("sha256"))
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	require.Len(t, out.Occurrences, 1)
	assert.Equal(t, digest, out.Occurrences[0].SHA256)
	assert.Equal(t, "not_found", out.Occurrences[0].State)
}

func TestFileReferencesDigestCapAndBudget(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	var blocks []map[string]any
	for i := range 52 {
		blocks = append(blocks, map[string]any{"type": "agentsview_image", "image_ref": fmt.Sprintf("asset://%064x.png", i), "media_type": "image/png", "byte_size": 3})
	}
	content, err := json.Marshal(blocks)
	require.NoError(t, err)
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "images", ToolCalls: []db.ToolCall{{ToolUseID: "read", ToolName: "Read", ResultContent: string(content)}}}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	var requests, active, peak atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old; old = peak.Load() {
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	assert.Equal(t, int32(50), requests.Load())
	assert.LessOrEqual(t, peak.Load(), int32(4))
	require.Len(t, out.Occurrences, 52)
	assert.False(t, out.LookupFailed)
	assert.Equal(t, "limit_exceeded", out.Occurrences[50].State)
	assert.Equal(t, "limit_exceeded", out.Occurrences[51].State)
}

func TestFileReferencesLookupFailure(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	const digest = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "![a](asset://" + digest + ".png) ![b](asset://" + fmt.Sprintf("%064x", 1) + ".png)"}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	// Lookups stop starting once one fails, so the failure waits until the
	// other lookup has reached Docbank. Otherwise a fast 503 can stop the
	// worker for the first digest before it sends its request.
	answered := make(chan struct{})
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sha256") == digest {
			_, _ = w.Write([]byte(`{"items":[],"total":0}`))
			close(answered)
			return
		}
		select {
		case <-answered:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	assert.True(t, out.LookupFailed)
	require.Len(t, out.Occurrences, 2)
	assert.Equal(t, "not_found", out.Occurrences[0].State)
	assert.Equal(t, "unavailable", out.Occurrences[1].State)
}

func TestFileReferencesStopsAfterLookupFailure(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	var calls []db.ToolCall
	for i := range 20 {
		calls = append(calls, db.ToolCall{ToolUseID: strconv.Itoa(i), ToolName: "Read", ResultContent: fmt.Sprintf(`[{"type":"agentsview_image","image_ref":"asset://%064x.png","media_type":"image/png","byte_size":3}]`, i)})
	}
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "images", ToolCalls: calls}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	var requests atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	// Each of the four workers sees its own failure before starting another.
	assert.LessOrEqual(t, requests.Load(), int32(4))
	assert.True(t, out.LookupFailed)
	require.Len(t, out.Occurrences, 20)
	for _, occurrence := range out.Occurrences {
		assert.Equal(t, "unavailable", occurrence.State)
	}
}

func TestFileReferencesRequestBudget(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	var calls []db.ToolCall
	for i := range 16 {
		calls = append(calls, db.ToolCall{ToolUseID: strconv.Itoa(i), ToolName: "Read", ResultContent: fmt.Sprintf(`[{"type":"agentsview_image","image_ref":"asset://%064x.png","media_type":"image/png","byte_size":3}]`, i)})
	}
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "images", ToolCalls: calls}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	// Every answer arrives inside the per-request timeout, but four waves of
	// four lookups take longer than the whole request may spend on Docbank.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(600 * time.Millisecond): //nolint:kennlint // deadlinetest: four waves of this delay must outlast the lookup budget
			_, _ = w.Write([]byte(`{"items":[],"total":0}`))
		case <-r.Context().Done():
		}
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})), service.WithFileLookupBudgetForTest(2*time.Second))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	assert.True(t, out.LookupFailed)
	answered := 0
	for _, occurrence := range out.Occurrences {
		if occurrence.State == "not_found" {
			answered++
		}
	}
	assert.Positive(t, answered)
	assert.Less(t, answered, len(calls))
}

type replacingFileReferenceStore struct {
	archivedb.Store
	replace func()
}

func (s *replacingFileReferenceStore) GetSession(ctx context.Context, id string) (*db.Session, error) {
	session, err := s.Store.GetSession(ctx, id)
	if s.replace != nil {
		s.replace()
	}
	return session, err
}

func TestFileReferencesRejectsRepeatedReplacementBetweenReads(t *testing.T) {
	t.Setenv("DOCBANK_ABSENT_KEY", "")
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	require.NoError(t, env.db.ReplaceSessionMessages(t.Context(), id, []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "original"}}))
	replacements := 0
	store := &replacingFileReferenceStore{Store: env.db, replace: func() {
		replacements++
		require.NoError(t, env.db.ReplaceSessionMessages(t.Context(), id, []db.Message{{SessionID: id, Ordinal: 0, Role: "user", Content: fmt.Sprintf("replacement %d", replacements)}}))
	}}
	svc := service.NewReadOnlyBackend(store, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: "https://example.com", APIKeyEnv: "DOCBANK_ABSENT_KEY"})))
	_, err := service.FileReferences(t.Context(), svc, id)
	assert.ErrorIs(t, err, service.ErrSourceChanged)
}

type hydratingFileReferenceStore struct {
	archivedb.Store
	replace func()
}

func (s *hydratingFileReferenceStore) GetAllMessages(ctx context.Context, id string) ([]db.Message, error) {
	messages, err := s.Store.GetAllMessages(ctx, id)
	if err != nil || s.replace == nil {
		return messages, err
	}
	replace := s.replace
	s.replace = nil
	replace()
	// Hydration can see new tool results after the message query captured its revision.
	current, err := s.Store.GetAllMessages(ctx, id)
	if err != nil {
		return nil, err
	}
	for i := range messages {
		messages[i].ToolCalls = current[i].ToolCalls
	}
	return messages, nil
}

func TestFileReferencesDroppedImageBytesNotKept(t *testing.T) {
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	require.NoError(t, env.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: `[{"type":"agentsview_image","version":1,"media_type":"image/png","byte_size":3}]`}}}}))
	t.Setenv("DOCBANK_TEST_KEY", "test-key")
	var requests atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	}))
	defer stub.Close()
	svc := service.NewDirectBackend(env.db, nil, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	assert.Zero(t, requests.Load())
	require.Len(t, out.Occurrences, 1)
	assert.Empty(t, out.Occurrences[0].SHA256)
	assert.Equal(t, "bytes_not_kept", out.Occurrences[0].State)
}

func TestFileReferencesChecksRevisionAfterToolHydration(t *testing.T) {
	t.Setenv("DOCBANK_ABSENT_KEY", "")
	_, env := newDirectTestSvc(t)
	id := env.InsertSession(t)
	image := func(digest string) []db.Message {
		return []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "image", ToolCalls: []db.ToolCall{{ToolUseID: "read", ToolName: "Read", ResultEvents: []db.ToolResultEvent{{EventIndex: 0, Source: "tool_result", Status: "completed", Content: `[{"type":"agentsview_image","image_ref":"asset://` + digest + `.png","media_type":"image/png"}]`}}}}}}
	}
	require.NoError(t, env.db.ReplaceSessionMessages(t.Context(), id, image(strings.Repeat("a", 64))))
	store := &hydratingFileReferenceStore{Store: env.db, replace: func() {
		require.NoError(t, env.db.ReplaceSessionMessages(t.Context(), id, image(strings.Repeat("b", 64))))
	}}
	svc := service.NewReadOnlyBackend(store, service.WithDocbank(docbank.New(config.DocbankIntegration{URL: "https://example.com", APIKeyEnv: "DOCBANK_ABSENT_KEY"})))
	out, err := service.FileReferences(t.Context(), svc, id)
	require.NoError(t, err)
	current, err := env.db.GetSession(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, *current.TranscriptRevision, out.TranscriptRevision)
	require.Len(t, out.Occurrences, 1)
	assert.Equal(t, strings.Repeat("b", 64), out.Occurrences[0].SHA256)
}
