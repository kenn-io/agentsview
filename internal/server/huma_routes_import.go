package server

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"go.kenn.io/agentsview/internal/chromehost"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func (s *Server) registerImportRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/import")
	configureRouteGroup(group, "Import")
	group.UseSimpleModifier(func(op *huma.Operation) {
		if op.Method == http.MethodPost && op.Path == "/api/v1/import/{platform}/sync" {
			if response := op.Responses["409"]; response != nil {
				response.Description = "Before streaming, code chrome_host_required reports a disconnected Chrome host; chrome_sync_running reports that a Chrome Sync is already running; claude_ai_config_invalid reports an invalid [agents.claude-ai] table in config.toml when syncing claude-ai."
			}
		}
	})
	s.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[importer.ImportStats](), true, "")
	var results sync.Map
	localChrome := func(ctx huma.Context, next func(huma.Context)) {
		r, _ := humago.Unwrap(ctx)
		if !isLocalhostRequest(r) {
			_ = huma.WriteErr(s.api, ctx, http.StatusForbidden, "Chrome Sync requires a local connection")
			return
		}
		next(ctx)
	}
	registerRoute(group, http.MethodGet, "/claude-ai/chrome", "Get Chrome Sync status", s.humaChromeStatus,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localChrome) })
	registerRoute(group, http.MethodPost, "/claude-ai/chrome", "Set up Chrome Sync", s.humaChromeSetup,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localChrome) })
	registerRoute(group, http.MethodGet, "/chatgpt/projects", "List saved ChatGPT Projects", s.humaListChatGPTProjects,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localChrome) })
	registerRoute(group, http.MethodPost, "/chatgpt/projects", "Save a ChatGPT Project", s.humaSaveChatGPTProject,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localChrome) })
	registerRoute(group, http.MethodPut, "/chatgpt/projects/selection", "Save the selected ChatGPT Projects", s.humaSaveChatGPTProjectSelection,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localChrome) })
	registerRoute(group, http.MethodDelete, "/chatgpt/projects/{id}", "Remove a saved ChatGPT Project", s.humaDeleteChatGPTProject,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localChrome) })
	s.stream(group, http.MethodPost, "/{platform}/sync", "Sync browser conversations",
		func(ctx context.Context, in *browserSyncInput) (*huma.StreamResponse, error) {
			return s.humaSyncBrowser(ctx, in, &results)
		}, func(op *huma.Operation) {
			op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
				// Huma binds the first value and treats a valueless key as
				// "true", so this matches the browser field the handler sees.
				if ctx.Query("browser") == "chrome" {
					localChrome(ctx, next)
					return
				}
				next(ctx)
			})
			op.Responses["200"].Content["text/event-stream"].Schema.Description = "Server-sent events: fetch asks a relay client (claude-ai without browser=chrome) for a browser response with id and path; progress reports import counts; done returns the final counts; error reports a failed sync with English error text and an optional code: browser_sync_auth_required, chrome_host_update_required."
		})
	registerRoute(group, http.MethodPost, "/claude-ai/sync/results/{id}", "Answer Claude.ai browser fetch",
		func(ctx context.Context, in *browserSyncResultInput) (*struct{}, error) {
			value, ok := results.LoadAndDelete(in.ID)
			if !ok {
				return nil, apiError(http.StatusNotFound, "fetch request expired or already answered")
			}
			var fetchErr error
			if in.Body.Error != "" {
				fetchErr = errors.New(in.Body.Error)
			}
			value.(chan browserSyncResult) <- browserSyncResult{status: in.Body.Status, body: []byte(in.Body.Body), retryAfter: in.Body.RetryAfter, err: fetchErr}
			return &struct{}{}, nil
		}, maxBodyBytes(2*importer.BrowserResponseLimit+64<<10))

	localPath := func(ctx huma.Context, next func(huma.Context)) {
		r, _ := humago.Unwrap(ctx)
		if !isLocalConnection(r, true) {
			_ = huma.WriteErr(s.api, ctx, http.StatusForbidden, "Importing by path only works from the computer running AgentsView")
			return
		}
		next(ctx)
	}
	s.stream(group, http.MethodPost, "/path", "Import a chat export from a local path", s.humaImportPath,
		func(op *huma.Operation) { op.Middlewares = append(op.Middlewares, localPath) })
	s.stream(group, http.MethodPost, "/claude-ai",
		"Import Claude.ai archive", closeArchiveUpload(s.humaImportClaudeAI),
		streamJSONResponseSchema("ImporterImportStats"), removeMultipartFiles,
	)
	s.stream(group, http.MethodPost, "/chatgpt",
		"Import ChatGPT archive", closeArchiveUpload(s.humaImportChatGPT),
		streamJSONResponseSchema("ImporterImportStats"), removeMultipartFiles,
	)
}

// closeArchiveUpload closes the upload Huma opened while decoding the form,
// once the handler and any streamed body it returned are done with it. Huma
// never closes it, and Windows cannot remove an open file, so
// removeMultipartFiles would leave the spooled upload behind.
func closeArchiveUpload(
	handler func(context.Context, *importArchiveInput) (*huma.StreamResponse, error),
) func(context.Context, *importArchiveInput) (*huma.StreamResponse, error) {
	return func(ctx context.Context, in *importArchiveInput) (*huma.StreamResponse, error) {
		resp, err := handler(ctx, in)
		file := in.RawBody.Data().File
		if file.File == nil {
			return resp, err
		}
		// Huma runs the body only for a response returned without an error.
		if err != nil || resp == nil {
			_ = file.Close()
			return resp, err
		}
		body := resp.Body
		resp.Body = func(hctx huma.Context) {
			defer file.Close()
			body(hctx)
		}
		return resp, nil
	}
}

type chromeStatusOutput struct {
	Body struct {
		Connected              bool `json:"connected"`
		LauncherProgramMissing bool `json:"launcher_program_missing,omitzero"`
	}
}

func (s *Server) humaChromeStatus(_ context.Context, _ *struct{}) (*chromeStatusOutput, error) {
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented, "import not available in read-only mode")
	}
	if _, ok := s.db.(*db.DB); !ok {
		return nil, apiError(http.StatusNotImplemented, "sync requires a local archive")
	}
	out := &chromeStatusOutput{}
	out.Body.Connected = s.chrome.Connected()
	if !out.Body.Connected {
		out.Body.LauncherProgramMissing = chromehost.MissingProgram(s.cfg.DataDir) != ""
	}
	return out, nil
}

type chromeSetupOutput struct {
	Body struct {
		Folder string `json:"folder" doc:"Extension folder to load unpacked in Chrome"`
	}
}

func (s *Server) humaChromeSetup(_ context.Context, _ *struct{}) (*chromeSetupOutput, error) {
	// Replica and read-only servers have no archive to set Chrome up for.
	if s.chrome.setup == nil || s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented, "Chrome setup is not available from this server")
	}
	folder, err := s.chrome.setup()
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, err.Error())
	}
	out := &chromeSetupOutput{}
	out.Body.Folder = folder
	return out, nil
}

type browserSyncInput struct {
	Platform string `path:"platform" doc:"Platform to sync, named by its agent type, such as claude-ai"`
	Browser  string `query:"browser" enum:"chrome" doc:"Fetch through the Chrome extension. Required except for claude-ai, which a client can relay"`
}

type browserSyncResultInput struct {
	ID   string `path:"id"`
	Body struct {
		Status     int    `json:"status" minimum:"0" maximum:"599"`
		Body       string `json:"body"`
		RetryAfter string `json:"retry_after,omitempty"`
		Error      string `json:"error,omitempty"`
	}
}

type browserSyncResult struct {
	err        error
	status     int
	body       []byte
	retryAfter string
}

func (s *Server) humaSyncBrowser(ctx context.Context, in *browserSyncInput, results *sync.Map) (*huma.StreamResponse, error) {
	platform, ok := importer.LookupBrowserPlatform(in.Platform)
	if !ok {
		return nil, apiError(http.StatusUnprocessableEntity, "unsupported sync platform: "+in.Platform)
	}
	chrome := in.Browser == "chrome"
	if !chrome && !platform.ClientRelay {
		return nil, apiError(http.StatusBadRequest, platform.Label+" Sync requires browser=chrome")
	}
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented, "import not available in read-only mode")
	}
	if err := s.rejectWriterClosedWrite(); err != nil {
		return nil, err
	}
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	store, ok := s.db.(*db.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "sync requires a local archive")
	}
	opts := importer.BrowserSyncOptions{Machine: s.cfg.InstallationID}
	if platform.Agent == parser.AgentChatGPT {
		s.mu.RLock()
		chatGPT := s.cfg.ChatGPT
		s.mu.RUnlock()
		if err := chatGPT.Err; err != nil {
			return nil, apiErrorWithCode(http.StatusConflict, "chatgpt_config_invalid", err.Error())
		}
		opts.ChatGPTProjects = chatGPT.SelectedProjects()
		opts.ChatGPTIncludeRegular = !chatGPT.SkipRegular
		if len(opts.ChatGPTProjects) == 0 && chatGPT.SkipRegular {
			return nil, apiErrorWithCode(http.StatusConflict, "chatgpt_scope_empty",
				"Select regular conversations or a saved ChatGPT Project, then Sync again")
		}
	}
	if platform.Agent == parser.AgentClaudeAI {
		if err := s.cfg.ClaudeAI.Err; err != nil {
			return nil, apiErrorWithCode(http.StatusConflict, "claude_ai_config_invalid", err.Error())
		}
		opts.ClaudeAIOrganizations = s.cfg.ClaudeAI.Organizations
	}
	if chrome && !s.chrome.Connected() {
		return nil, apiErrorWithCode(http.StatusConflict, "chrome_host_required", "Run agentsview source chrome setup, restart AgentsView, and keep Chrome open, then Sync again")
	}
	if chrome && !s.chrome.syncMu.TryLock() {
		return nil, apiErrorWithCode(http.StatusConflict, "chrome_sync_running", "Chrome Sync is already running")
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		if chrome {
			defer s.chrome.syncMu.Unlock()
		}
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			return
		}
		ctx, cancel := context.WithCancel(hctx.Context())
		defer cancel()
		fetch := func(ctx context.Context, path string) (importer.BrowserResponse, error) {
			id := rand.Text()
			answer := make(chan browserSyncResult, 1)
			results.Store(id, answer)
			defer results.Delete(id)
			if !stream.SendJSON("fetch", map[string]string{"id": id, "path": path}) {
				cancel()
				return importer.BrowserResponse{}, ctx.Err()
			}
			return awaitBrowserResponse(ctx, answer)
		}
		var compatibilityErr error
		if chrome {
			fetch = func(ctx context.Context, path string) (importer.BrowserResponse, error) {
				response, err := s.chrome.fetch(ctx, string(platform.Agent), path)
				if errors.Is(err, chromehost.ErrCompatibility) && compatibilityErr == nil {
					compatibilityErr = err
					cancel()
				}
				return response, err
			}
		}
		stats, err := platform.Sync(ctx, store, fetch, opts, &importer.ImportCallbacks{
			SerializeWrite: func(write func() error) error {
				return s.SerializeArchiveWrite(ctx, write)
			},
			OnProgress: func(stats importer.ImportStats) {
				if !stream.SendJSON("progress", stats) {
					cancel()
				}
			},
		})
		if compatibilityErr != nil {
			err = compatibilityErr
		}
		s.announceArchiveImport(stats, false)
		if err != nil {
			payload := map[string]string{"error": err.Error()}
			if errors.Is(err, importer.ErrBrowserAuthRequired) {
				payload["error"] = "Sign in to " + platform.Label + ", then Sync again"
				payload["code"] = "browser_sync_auth_required"
			}
			if errors.Is(err, chromehost.ErrCompatibility) {
				payload["code"] = "chrome_host_update_required"
			}
			stream.SendJSON("error", payload)
			return
		}
		stream.SendJSON("done", stats)
	}}, nil
}

type importArchiveInput struct {
	Accept  string   `header:"Accept" doc:"Use text/event-stream to stream progress"`
	Replace []string `query:"replace,explode" doc:"Session IDs whose archived messages this import may replace when the default import refuses the export; the previous version moves to the trash. Repeatable"`
	RawBody huma.MultipartFormFiles[importArchiveForm]
}

type importArchiveForm struct {
	File huma.FormFile `form:"file" contentType:"application/octet-stream" required:"true"`
}

func (s *Server) humaImportClaudeAI(
	ctx context.Context,
	in *importArchiveInput,
) (*huma.StreamResponse, error) {
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented,
			"import not available in read-only mode")
	}
	if err := s.rejectWriterClosedWrite(); err != nil {
		return nil, err
	}
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	file := in.RawBody.Data().File
	if !file.IsSet {
		return nil, apiError(http.StatusBadRequest,
			"missing 'file' field in form data")
	}
	opts := importer.ImportOptions{Replace: in.Replace}
	if !strings.Contains(in.Accept, "text/event-stream") {
		stats, err := s.importClaudeAIFromFile(ctx, file, opts)
		if err != nil {
			return nil, err
		}
		return jsonStreamResponse(stats), nil
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			writeHumaJSON(hctx, http.StatusInternalServerError,
				apiResponseError{Message: "streaming not supported"})
			return
		}
		stats, err := s.importClaudeAIFromFileWithCallbacks(hctx.Context(), file, &importer.ImportCallbacks{
			OnProgress: func(stats importer.ImportStats) {
				stream.SendJSON("progress", stats)
			},
			OnIndexing: func() {
				stream.SendJSON("indexing", struct{}{})
			},
		}, opts)
		if err != nil {
			stream.SendJSON("error", map[string]string{"error": err.Error()})
			return
		}
		stream.SendJSON("done", stats)
	}}, nil
}

func (s *Server) importClaudeAIFromFile(
	ctx context.Context,
	file huma.FormFile,
	opts importer.ImportOptions,
) (importer.ImportStats, error) {
	return s.importClaudeAIFromFileWithCallbacks(ctx, file, nil, opts)
}

func (s *Server) importClaudeAIFromFileWithCallbacks(
	ctx context.Context,
	file huma.FormFile,
	cb *importer.ImportCallbacks,
	opts importer.ImportOptions,
) (importer.ImportStats, error) {
	reader, cleanup, err := claudeImportReader(file)
	if err != nil {
		return importer.ImportStats{}, err
	}
	defer cleanup()
	var stats importer.ImportStats
	err = s.SerializeArchiveWrite(ctx, func() error {
		var importErr error
		stats, importErr = importer.ImportClaudeAIWithOptions(s.importContext(ctx), s.db, reader, cb, opts)
		return importErr
	})
	s.announceArchiveImport(stats, true)
	if err != nil {
		if errors.Is(err, db.ErrWriterClosed) {
			return importer.ImportStats{}, writerClosedError(s.archiveStale())
		}
		return importer.ImportStats{}, apiError(http.StatusInternalServerError,
			"import failed: "+err.Error())
	}
	return stats, nil
}

// Report committed changes even if a later conversation failed.
// Uploads always refresh open lists; browser sync refreshes only on changes.
func (s *Server) announceArchiveImport(stats importer.ImportStats, alwaysRefresh bool) {
	// Updated includes conversations whose only change was a rename.
	changed := stats.Imported+stats.Updated > 0
	if (alwaysRefresh || changed) && s.broadcaster != nil {
		s.broadcaster.Emit("sessions")
	}
	if changed {
		s.notifySessionMutation()
		s.notifyRecallCorpusMutation()
	}
}

// importContext makes a daemon shutdown, not a disconnected request, stop an import's index restoration.
func (s *Server) importContext(ctx context.Context) context.Context {
	if s.baseCtx == nil {
		return ctx
	}
	return importer.WithCleanupOwner(ctx, s.baseCtx)
}

func claudeImportReader(file huma.FormFile) (io.Reader, func(), error) {
	cleanup := func() {}
	reader := io.Reader(file)
	if strings.HasSuffix(strings.ToLower(file.Filename), ".zip") {
		tmpFile, tmpErr := os.CreateTemp("", "claude-import-*.zip")
		if tmpErr != nil {
			return nil, cleanup, apiError(http.StatusInternalServerError,
				"failed to create temp file")
		}
		tmpName := tmpFile.Name()
		cleanup = func() { _ = os.Remove(tmpName) }
		if _, tmpErr = io.Copy(tmpFile, file); tmpErr != nil {
			_ = tmpFile.Close()
			cleanup()
			return nil, func() {}, apiError(http.StatusInternalServerError,
				"failed to save upload")
		}
		_ = tmpFile.Close()
		dir, zipCleanup, extractErr := importer.ExtractZip(tmpName)
		if extractErr != nil {
			cleanup()
			return nil, func() {}, apiError(http.StatusBadRequest,
				"failed to extract zip: "+extractErr.Error())
		}
		cleanup = func() {
			zipCleanup()
			_ = os.Remove(tmpName)
		}
		jsonPath := filepath.Join(dir, "conversations.json")
		jsonFile, openErr := os.Open(jsonPath)
		if openErr != nil {
			cleanup()
			return nil, func() {}, apiError(http.StatusBadRequest,
				"no conversations.json found in zip")
		}
		oldCleanup := cleanup
		cleanup = func() {
			_ = jsonFile.Close()
			oldCleanup()
		}
		reader = jsonFile
	}
	return reader, cleanup, nil
}

func (s *Server) humaImportChatGPT(
	ctx context.Context,
	in *importArchiveInput,
) (*huma.StreamResponse, error) {
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented,
			"import not available in read-only mode")
	}
	if err := s.rejectWriterClosedWrite(); err != nil {
		return nil, err
	}
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	file := in.RawBody.Data().File
	if !file.IsSet {
		return nil, apiError(http.StatusBadRequest,
			"missing 'file' field in form data")
	}
	if !strings.HasSuffix(strings.ToLower(file.Filename), ".zip") {
		return nil, apiError(http.StatusBadRequest,
			"ChatGPT import requires a .zip file")
	}
	if !strings.Contains(in.Accept, "text/event-stream") {
		stats, err := s.importChatGPTFromFile(ctx, file, nil, importer.ImportOptions{Replace: in.Replace})
		if err != nil {
			return nil, err
		}
		return jsonStreamResponse(stats), nil
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			writeHumaJSON(hctx, http.StatusInternalServerError,
				apiResponseError{Message: "streaming not supported"})
			return
		}
		stats, err := s.importChatGPTFromFile(hctx.Context(), file, &importer.ImportCallbacks{
			OnProgress: func(stats importer.ImportStats) {
				stream.SendJSON("progress", stats)
			},
			OnIndexing: func() {
				stream.SendJSON("indexing", struct{}{})
			},
		}, importer.ImportOptions{Replace: in.Replace})
		if err != nil {
			stream.SendJSON("error", map[string]string{"error": err.Error()})
			return
		}
		stream.SendJSON("done", stats)
	}}, nil
}

func (s *Server) importChatGPTFromFile(
	ctx context.Context,
	file huma.FormFile,
	cb *importer.ImportCallbacks,
	opts importer.ImportOptions,
) (importer.ImportStats, error) {
	tmpFile, err := os.CreateTemp("", "chatgpt-import-*.zip")
	if err != nil {
		return importer.ImportStats{}, apiError(http.StatusInternalServerError,
			"failed to create temp file")
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName)
	if _, err = io.Copy(tmpFile, file); err != nil {
		_ = tmpFile.Close()
		return importer.ImportStats{}, apiError(http.StatusInternalServerError,
			"failed to save upload")
	}
	_ = tmpFile.Close()
	dir, cleanup, err := importer.ExtractZip(tmpName)
	if err != nil {
		return importer.ImportStats{}, apiError(http.StatusBadRequest,
			"failed to extract zip: "+err.Error())
	}
	defer cleanup()
	var stats importer.ImportStats
	err = s.SerializeArchiveWrite(ctx, func() error {
		var importErr error
		stats, importErr = importer.ImportChatGPTWithOptions(s.importContext(ctx), s.db, dir,
			filepath.Join(s.cfg.DataDir, "assets"), cb, opts)
		return importErr
	})
	s.announceArchiveImport(stats, true)
	if err != nil {
		if errors.Is(err, db.ErrWriterClosed) {
			return importer.ImportStats{}, writerClosedError(s.archiveStale())
		}
		return importer.ImportStats{}, apiError(http.StatusInternalServerError,
			"import failed: "+err.Error())
	}
	return stats, nil
}

func jsonStreamResponse(value any) *huma.StreamResponse {
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		hctx.SetHeader("Content-Type", "application/json")
		_ = json.MarshalEncode(jsontext.NewEncoder(hctx.BodyWriter()), value)
	}}
}

func (s *Server) notifyImport(stats importer.ImportStats) {
	// Even a failed import can commit title-only changes counted as skipped.
	if s.broadcaster != nil {
		s.broadcaster.Emit("sessions")
	}
	if stats.Imported+stats.Updated > 0 {
		s.notifySessionMutation()
		s.notifyRecallCorpusMutation()
	}
}

type importPathRequest struct {
	Type    string   `json:"type" enum:"claude-ai,chatgpt,gemini-apps"`
	Path    string   `json:"path" minLength:"1"`
	Replace []string `json:"replace,omitempty"`
	// TimeZone is the caller's IANA zone; empty means the server's own.
	TimeZone string `json:"time_zone,omitempty"`
}

// checkImportPathRequest validates a path import and returns the zone to read
// its timestamps in.
func checkImportPathRequest(body importPathRequest) (*time.Location, error) {
	if !filepath.IsAbs(body.Path) {
		return nil, apiError(http.StatusBadRequest, "Use an absolute path for the import")
	}
	if err := importer.ValidateImportType(body.Type, body.Replace); err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	if body.TimeZone == "" {
		return timeutil.LocalLocation(), nil
	}
	zone, err := time.LoadLocation(body.TimeZone)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, "Unknown time zone: "+body.TimeZone)
	}
	return zone, nil
}

func (s *Server) humaImportPath(ctx context.Context, in *struct{ Body importPathRequest }) (*huma.StreamResponse, error) {
	if s.db.ReadOnly() {
		return nil, apiError(http.StatusNotImplemented, "import not available in read-only mode")
	}
	if err := s.rejectWriterClosedWrite(); err != nil {
		return nil, err
	}
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	store, ok := s.db.(*db.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "import requires a local archive")
	}

	zone, err := checkImportPathRequest(in.Body)
	if err != nil {
		return nil, err
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			writeHumaJSON(hctx, http.StatusInternalServerError, apiResponseError{Message: "streaming not supported"})
			return
		}
		ctx := s.importContext(hctx.Context())
		var stats importer.ImportStats
		err := s.SerializeArchiveWrite(ctx, func() error {
			var err error
			stats, err = importer.ImportPath(ctx, store, in.Body.Type, in.Body.Path, filepath.Join(s.cfg.DataDir, "assets"), s.cfg.InstallationID, zone, &importer.ImportCallbacks{
				OnProgress: func(p importer.ImportStats) { stream.SendJSON("progress", p) },
				OnIndexing: func() { stream.SendJSON("indexing", struct{}{}) },
			}, in.Body.Replace...)
			return err
		})
		s.notifyImport(stats)
		if err != nil {
			stream.SendJSON("progress", stats)
			stream.SendJSON("error", map[string]string{"error": err.Error()})
			return
		}
		stream.SendJSON("done", stats)
	}}, nil
}
