package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"

	"github.com/danielgtaylor/huma/v2"
)

func (s *Server) registerDataRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/data")
	configureRouteGroup(group, "Data")
	s.get(group, "/projects", "Get project inventory", s.humaDataProjects)
	s.get(group, "/projects/{project_key}/sessions",
		"List sessions for an opaque project identity", s.humaDataProjectSessions)
	s.get(group, "/project-rules", "List project rules", s.humaDataProjectRules)
	s.get(group, "/project-reclassification/candidates",
		"List archive-wide reclassification candidates",
		s.humaDataCandidates)
	s.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[db.CompactResult](), true, "")
	s.stream(group, http.MethodPost, "/compact", "Compact local archive", s.humaDataCompact, streamJSONResponseSchema("DbCompactResult"))
	s.postLong(group, "/migrate-images/preview",
		"Preview inline tool-result image migration", s.humaDataMigrateImagesPreview)
	s.postLong(group, "/migrate-images",
		"Move retained inline tool-result images to files", s.humaDataMigrateImages)
	s.postLong(group, "/strip-images/preview",
		"Preview inline tool-result image removal", s.humaDataStripImagesPreview)
	s.postLong(group, "/strip-images",
		"Remove retained inline tool-result images", s.humaDataStripImages)
}

type dataProjectRulesInput struct {
	Machine string `query:"machine" doc:"Machine to list rules for"`
}

type dataProjectRulesResponse struct {
	db.ProjectRules
	LocalMachine string `json:"local_machine"`
}

type dataCandidatesInput struct {
	DataProjectsInput
	ProjectLabel string `query:"project_label" doc:"Project display label"`
	ProjectKey   string `query:"project_key" required:"true" doc:"Opaque project identity key"`
}

type dataCandidatesResponse struct {
	Candidates []db.WorktreeReclassificationCandidate `json:"candidates"`
}

type dataCompactInput struct {
	Accept string `header:"Accept" doc:"Use text/event-stream to stream progress"`
	Body   dataCompactRequest
}

type dataCompactRequest struct {
	// The daemon chooses its own staging directory. Accepting a client path
	// here would let any authenticated remote caller make the daemon copy a
	// complete archive and backup into an arbitrary filesystem location.
	KeepBackup *bool `json:"keep_backup,omitempty" doc:"Keep the original archive backup"`
}

type dataStripImagesPreviewInput struct {
	Body dataStripImagesRequest
}

type dataStripImagesInput struct {
	Body dataStripImagesApplyRequest
}

// The request carries the whole selection. The server re-evaluates it under
// the archive write boundary instead of accepting a client-held preview,
// because ingestion between preview and apply can add matching rows and
// those rows are inside the selection the caller asked for. Values are used
// as sent: cmd/agentsview/db_strip.go builds the same filter from raw flag
// bytes, so trimming here would make the two surfaces select differently.
type dataStripImagesRequest struct {
	Project string `json:"project,omitempty" doc:"Sessions whose project contains this substring; empty matches all projects"`
	Before  string `json:"before,omitempty" doc:"Sessions that ended before this date (YYYY-MM-DD); empty applies no date bound"`
}

// Confirmed is required and must be true. An empty body would otherwise select
// every stored image in the archive, so acceptance of the submitted filter is
// explicit. It is not authentication and not evidence that a preview ran.
type dataStripImagesApplyRequest struct {
	Project   string `json:"project,omitempty" doc:"Sessions whose project contains this substring; empty matches all projects"`
	Before    string `json:"before,omitempty" doc:"Sessions that ended before this date (YYYY-MM-DD); empty applies no date bound"`
	Confirmed *bool  `json:"confirmed,omitempty" doc:"Must be true; confirms cleanup of every session matching the filter when the run starts"`
}

type dataProjectSessionsInput struct {
	DataProjectsInput
	ProjectKey       string `path:"project_key" required:"true" doc:"Opaque project identity key"`
	Cursor           string `query:"cursor" doc:"Opaque pagination cursor"`
	Limit            int    `query:"limit" minimum:"0" doc:"Maximum number of results per page"`
	IncludeAutomated bool   `query:"include_automated" doc:"Include automated sessions"`
}

type DataProjectsInput struct {
	DateFrom string `query:"date_from" format:"date" doc:"Session activity range start, inclusive"`
	DateTo   string `query:"date_to" format:"date" doc:"Session activity range end, inclusive"`
	Timezone string `query:"timezone" doc:"Timezone for date bounds"`
}

func (in DataProjectsInput) filter() db.ProjectDateFilter {
	return db.ProjectDateFilter{DateFrom: in.DateFrom, DateTo: in.DateTo, Timezone: in.Timezone}
}

func (s *Server) humaDataProjects(
	ctx context.Context, in *DataProjectsInput,
) (*jsonOutput[db.ProjectInventory], error) {
	inv, err := s.db.GetProjectInventory(ctx, in.filter())
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("get project inventory error", err)
	}
	return &jsonOutput[db.ProjectInventory]{Body: inv}, nil
}

func (s *Server) humaDataProjectSessions(
	ctx context.Context, in *dataProjectSessionsInput,
) (*jsonOutput[db.SessionPage], error) {
	projectKey := strings.TrimSpace(in.ProjectKey)
	if projectKey == "" {
		return nil, apiError(http.StatusBadRequest, "project_key is required")
	}
	labels, err := s.db.GetActiveProjectLabels(ctx)
	if err != nil {
		return nil, internalError("list project labels", err)
	}
	catalog, err := s.db.BuildProjectIdentityMap(ctx, labels)
	if err != nil {
		return nil, internalError("resolve project identities", err)
	}
	resolved := make([]string, 0, 1)
	for label, entry := range catalog {
		if entry.ProjectKey == projectKey {
			resolved = append(resolved, label)
		}
	}
	if len(resolved) == 0 {
		return nil, apiError(http.StatusNotFound, "project not found")
	}
	page, err := s.db.ListSessions(ctx, db.SessionFilter{
		DateFrom: in.DateFrom, DateTo: in.DateTo, Timezone: in.Timezone,
		ProjectLabels:    resolved,
		IncludeChildren:  true,
		IncludeEmpty:     true,
		Limit:            clampLimit(in.Limit, db.DefaultSessionLimit, db.MaxSessionLimit),
		Cursor:           in.Cursor,
		ExcludeAutomated: !in.IncludeAutomated,
		OrderBy:          "recent",
	})
	if err != nil {
		return nil, internalError("list project sessions", err)
	}
	return &jsonOutput[db.SessionPage]{Body: page}, nil
}

func (s *Server) localMachineName() string {
	if s.engine != nil {
		if machine := strings.TrimSpace(s.engine.Machine()); machine != "" {
			return machine
		}
	}
	return s.cfg.InstallationID
}

func (s *Server) humaDataProjectRules(
	ctx context.Context, in *dataProjectRulesInput,
) (*jsonOutput[dataProjectRulesResponse], error) {
	localMachine := s.localMachineName()
	machine := strings.TrimSpace(in.Machine)
	if machine == "" {
		machine = localMachine
	}
	machine, err := db.ResolveMachineAliases(ctx, s.db, machine)
	if err != nil {
		return nil, serverError(err)
	}
	rules, err := s.db.ListProjectRules(ctx, machine)
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("list project rules error", err)
	}
	return &jsonOutput[dataProjectRulesResponse]{
		Body: dataProjectRulesResponse{ProjectRules: rules, LocalMachine: localMachine},
	}, nil
}

func (s *Server) humaDataCandidates(
	ctx context.Context, in *dataCandidatesInput,
) (*jsonOutput[dataCandidatesResponse], error) {
	if strings.TrimSpace(in.ProjectKey) == "" {
		return nil, apiError(http.StatusBadRequest, "project_key is required")
	}
	candidates, err := s.db.ListArchiveWorktreeCandidates(ctx,
		db.ArchiveWorktreeCandidateRequest{
			ProjectDateFilter: in.filter(),
			ProjectLabel:      in.ProjectLabel,
			ProjectKey:        in.ProjectKey,
		})
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("list archive-wide reclassification candidates error", err)
	}
	return &jsonOutput[dataCandidatesResponse]{
		Body: dataCandidatesResponse{Candidates: candidates},
	}, nil
}

func (s *Server) humaDataCompact(
	ctx context.Context, in *dataCompactInput,
) (*huma.StreamResponse, error) {
	if !isLocalhostContext(ctx) {
		return nil, apiError(
			http.StatusForbidden,
			"archive compaction is only permitted from localhost",
		)
	}
	local, ok := s.db.(*db.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	options := db.CompactOptions{}
	if in.Body.KeepBackup != nil {
		options.KeepBackup = *in.Body.KeepBackup
	}
	run := func() (db.CompactResult, error) {
		var result db.CompactResult
		var err error
		if s.localCompactRunner != nil {
			result, err = s.localCompactRunner(ctx, options)
		} else {
			options.RunExclusive = func(work func() error) error { return s.tryArchiveWrite(ctx, work) }
			result, err = local.Compact(ctx, options)
		}
		if errors.Is(err, syncpkg.ErrSyncInProgress) || errors.Is(err, db.ErrCompactInProgress) {
			return result, apiError(http.StatusConflict, "another archive maintenance operation is already running")
		}
		if errors.Is(err, db.ErrCompactRecoveryRequired) {
			log.Printf("compact local archive error: %v", err)
			headers := http.Header{}
			response := writerClosedResponse(headers.Add, false)
			response.Message = "archive compaction did not finish and saving stays paused; restart agentsview to recover the archive, then retry"
			return result, huma.ErrorWithHeaders(response, headers)
		}
		if errors.Is(err, context.Canceled) {
			return result, err
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			if errors.Is(handled, db.ErrWriterClosed) {
				return result, writerClosedError(s.archiveStale())
			}
			return result, handled
		}
		if err != nil {
			return result, internalError("compact local archive error", err)
		}
		return result, nil
	}
	if !strings.Contains(in.Accept, "text/event-stream") {
		result, err := run()
		if err != nil {
			return nil, err
		}
		return jsonStreamResponse(result), nil
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		if _, ok := hctx.BodyWriter().(interface {
			http.ResponseWriter
			http.Flusher
		}); !ok {
			writeHumaJSON(hctx, http.StatusInternalServerError, apiResponseError{Message: "streaming not supported"})
			return
		}
		var stream *SSEStream
		options.Progress = func(progress db.CompactProgress) {
			if stream == nil {
				stream, _ = newHumaSSEStream(hctx)
			}
			if stream != nil {
				stream.SendJSON("progress", progress)
			}
		}
		result, err := run()
		if err != nil {
			status := http.StatusInternalServerError
			if statusErr, ok := errors.AsType[huma.StatusError](err); ok {
				status = statusErr.GetStatus()
			}
			var headers http.Header
			if headersErr, ok := errors.AsType[huma.HeadersError](err); ok {
				headers = headersErr.GetHeaders()
			}
			if stream != nil {
				stream.SendJSON("error", struct {
					Error   string      `json:"error"`
					Status  int         `json:"status"`
					Headers http.Header `json:"headers,omitempty"`
				}{err.Error(), status, headers})
				return
			}
			for name, values := range headers {
				for _, value := range values {
					hctx.AppendHeader(name, value)
				}
			}
			writeHumaJSON(hctx, status, apiResponseError{Status: status, Message: err.Error()})
			return
		}
		if stream == nil {
			stream, _ = newHumaSSEStream(hctx)
		}
		if stream != nil {
			stream.SendJSON("done", result)
		}
	}}, nil
}

// stripImagesTarget applies the same access gates as archive compaction and
// builds the selection. Localhost is checked before the backend type so a
// remote caller cannot probe which backend is serving.
func (s *Server) stripImagesTarget(
	ctx context.Context, project, before string,
) (*db.DB, db.StripImagesFilter, error) {
	if !isLocalhostContext(ctx) {
		return nil, db.StripImagesFilter{}, apiError(
			http.StatusForbidden,
			"tool-result image maintenance is only permitted from localhost",
		)
	}
	local, ok := s.db.(*db.DB)
	if !ok {
		return nil, db.StripImagesFilter{}, apiError(
			http.StatusNotImplemented, "not available in remote mode",
		)
	}
	if before != "" {
		if _, err := time.Parse("2006-01-02", before); err != nil {
			return nil, db.StripImagesFilter{}, apiError(
				http.StatusBadRequest, "before must be a YYYY-MM-DD date",
			)
		}
	}
	return local, db.StripImagesFilter{Project: project, Before: before}, nil
}

func (s *Server) humaDataStripImagesPreview(
	ctx context.Context, in *dataStripImagesPreviewInput,
) (*jsonOutput[db.StripImagesReport], error) {
	return s.previewImageMaintenance(ctx, in, "preview tool result image removal error", (*db.DB).PreviewStripToolImages)
}

func (s *Server) previewImageMaintenance(
	ctx context.Context, in *dataStripImagesPreviewInput, message string,
	preview func(*db.DB, context.Context, db.StripImagesFilter) (db.StripImagesReport, error),
) (*jsonOutput[db.StripImagesReport], error) {
	var project, before string
	if in != nil {
		project, before = in.Body.Project, in.Body.Before
	}
	local, filter, err := s.stripImagesTarget(ctx, project, before)
	if err != nil {
		return nil, err
	}
	report, err := preview(local, ctx, filter)
	if handled := handleHumaContextError(err); handled != nil {
		return nil, handled
	}
	if handled := handleHumaReadOnly(err); handled != nil {
		return nil, handled
	}
	if err != nil {
		return nil, internalError(message, err)
	}
	return &jsonOutput[db.StripImagesReport]{Body: report}, nil
}

func (s *Server) humaDataStripImages(
	ctx context.Context, in *dataStripImagesInput,
) (*jsonOutput[db.StripImagesReport], error) {
	if in == nil || in.Body.Confirmed == nil || !*in.Body.Confirmed {
		return nil, apiError(http.StatusBadRequest,
			"confirmed must be true to remove stored image payloads")
	}
	local, filter, err := s.stripImagesTarget(ctx, in.Body.Project, in.Body.Before)
	if err != nil {
		return nil, err
	}
	return s.applyImageMaintenance(ctx, "strip tool result images error", func() (db.StripImagesReport, error) {
		return local.StripToolImages(ctx, filter)
	})
}

func (s *Server) humaDataMigrateImagesPreview(
	ctx context.Context, in *dataStripImagesPreviewInput,
) (*jsonOutput[db.StripImagesReport], error) {
	return s.previewImageMaintenance(ctx, in, "preview tool result image migration error", (*db.DB).PreviewMigrateToolImages)
}

func (s *Server) humaDataMigrateImages(
	ctx context.Context, in *dataStripImagesInput,
) (*jsonOutput[db.StripImagesReport], error) {
	if in == nil || in.Body.Confirmed == nil || !*in.Body.Confirmed {
		return nil, apiError(http.StatusBadRequest, "confirmed must be true to move stored image payloads")
	}
	local, filter, err := s.stripImagesTarget(ctx, in.Body.Project, in.Body.Before)
	if err != nil {
		return nil, err
	}
	return s.applyImageMaintenance(ctx, "migrate tool result images error", func() (db.StripImagesReport, error) {
		return local.MigrateToolImages(ctx, filter, func(mediaType string, body []byte) (string, bool, error) {
			return assets.Put(filepath.Join(s.cfg.DataDir, "assets"), mediaType, body)
		})
	})
}

func (s *Server) applyImageMaintenance(
	ctx context.Context, message string, apply func() (db.StripImagesReport, error),
) (*jsonOutput[db.StripImagesReport], error) {
	var report db.StripImagesReport
	err := s.tryArchiveWrite(ctx, func() error {
		var applyErr error
		report, applyErr = apply()
		// An error can follow per-session commits, even with an empty report.
		if applyErr != nil || report.Changed > 0 {
			s.notifySessionMutation()
			if s.broadcaster != nil {
				s.broadcaster.Emit("sessions")
			}
		}
		return applyErr
	})
	if errors.Is(err, syncpkg.ErrSyncInProgress) || errors.Is(err, db.ErrCompactInProgress) {
		return nil, apiError(http.StatusConflict, "another archive maintenance operation is already running")
	}
	if err != nil && report.Changed > 0 && !errors.Is(err, context.Canceled) {
		if errors.Is(err, db.ErrReadOnly) {
			return nil, handleHumaReadOnly(err)
		}
		mapped := internalError(message, err)
		status := http.StatusServiceUnavailable
		if !errors.Is(err, db.ErrWriterClosed) {
			var statusError huma.StatusError
			if !errors.As(mapped, &statusError) || (statusError.GetStatus() != http.StatusGatewayTimeout && statusError.GetStatus() != http.StatusInternalServerError) {
				return nil, mapped
			}
			status = statusError.GetStatus()
		}
		session := "sessions"
		if report.Changed == 1 {
			session = "session"
		}
		response := &apiResponseError{
			Status:          status,
			Message:         fmt.Sprintf("operation failed after changing %d %s; retry to finish", report.Changed, session),
			ChangedPayloads: &report.Payloads,
		}
		if status == http.StatusServiceUnavailable {
			return nil, huma.ErrorWithHeaders(response, http.Header{"Retry-After": {writerClosedRetryAfterSeconds}})
		}
		return nil, response
	}
	if handled := handleHumaContextError(err); handled != nil {
		return nil, handled
	}
	if handled := handleHumaReadOnly(err); handled != nil {
		return nil, handled
	}
	if err != nil {
		return nil, internalError(message, err)
	}
	return &jsonOutput[db.StripImagesReport]{Body: report}, nil
}
