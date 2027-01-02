package server

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"net/http"
	"reflect"
	"strings"
	stdsync "sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/timeutil"
)

type emptyInput struct{}

type jsonOutput[T any] struct {
	Body T
}

type createdOutput[T any] struct {
	Status int `status:"201"`
	Body   T
}

type noContentOutput struct {
	Status int `status:"204"`
}

type bytesOutput struct {
	ContentType        string `header:"Content-Type"`
	ContentDisposition string `header:"Content-Disposition"`
	NoSniff            string `header:"X-Content-Type-Options"`
	CacheControl       string `header:"Cache-Control"`
	Body               []byte
}

type apiResponseError struct {
	Variants            []string `json:"variants,omitempty"`
	IdentityState       string   `json:"state,omitempty"`
	Status              int      `json:"-"`
	Code                string   `json:"code,omitempty"`
	Message             string   `json:"error"`
	CurrentManifestID   string   `json:"current_manifest_id,omitempty"`
	CurrentReceipt      string   `json:"current_receipt,omitempty"`
	CurrentGeneration   int64    `json:"current_generation,omitzero"`
	CurrentUploadOffset *int64   `json:"upload_offset,omitempty"`
}

func (e *apiResponseError) Error() string {
	return e.Message
}

func (e *apiResponseError) GetStatus() int {
	return e.Status
}

func apiError(status int, message string) error {
	return &apiResponseError{Status: status, Message: message}
}

func apiErrorWithCode(status int, code, message string) error {
	return &apiResponseError{Status: status, Code: code, Message: message}
}

var configureHumaOnce stdsync.Once

func configureHuma() {
	configureHumaOnce.Do(func() {
		// AgentsView uses encoding/json/v2, which encodes nil slices as empty
		// arrays. Keep Huma's schemas aligned with that wire contract.
		huma.DefaultArrayNullable = false
		huma.NewError = func(status int, message string, errs ...error) huma.StatusError {
			if status == http.StatusUnprocessableEntity {
				status = http.StatusBadRequest
			}
			if len(errs) > 0 {
				var details []string
				for _, err := range errs {
					if err == nil {
						continue
					}
					details = append(details, err.Error())
				}
				if len(details) > 0 {
					message = strings.Join(details, "; ")
				}
			}
			if strings.Contains(message, "(query.type:") {
				message = "invalid type: " + message
			}
			return &apiResponseError{
				Status:  status,
				Message: message,
			}
		}
		huma.NewErrorWithContext = func(
			ctx huma.Context,
			status int,
			message string,
			errs ...error,
		) huma.StatusError {
			for _, err := range errs {
				if errors.Is(err, db.ErrWriterClosed) {
					server, ok := ctx.Context().Value(ctxKeyHumaServer).(*Server)
					return writerClosedResponse(ctx.AppendHeader, ok && server.archiveStale())
				}
			}
			return huma.NewError(status, message, errs...)
		}
	})
}

//nolint:recvcheck // Huma discovers Schema on values and mutates parameters through pointers.
type optionalIntParam struct {
	Value int
	IsSet bool
}

func (p optionalIntParam) Schema(r huma.Registry) *huma.Schema {
	return huma.SchemaFromType(r, reflect.TypeFor[int]())
}

func (p *optionalIntParam) Receiver() reflect.Value {
	return reflect.ValueOf(p).Elem().FieldByName("Value")
}

func (p *optionalIntParam) OnParamSet(isSet bool, _ any) {
	p.IsSet = isSet
}

func optionalIntValue(p optionalIntParam) *int {
	if !p.IsSet {
		return nil
	}
	return &p.Value
}

// optionalBoolParam distinguishes an omitted query param from an explicit
// false, so a sort key's canonical direction is used unless ?descending is set.
//
//nolint:recvcheck // Huma discovers Schema on values and mutates parameters through pointers.
type optionalBoolParam struct {
	Value bool
	IsSet bool
}

func (p optionalBoolParam) Schema(r huma.Registry) *huma.Schema {
	return huma.SchemaFromType(r, reflect.TypeFor[bool]())
}

func (p *optionalBoolParam) Receiver() reflect.Value {
	return reflect.ValueOf(p).Elem().FieldByName("Value")
}

func (p *optionalBoolParam) OnParamSet(isSet bool, _ any) {
	p.IsSet = isSet
}

func optionalBoolValue(p optionalBoolParam) *bool {
	if !p.IsSet {
		return nil
	}
	return &p.Value
}

const (
	ctxKeyHumaLocalhost contextKey = 100
	ctxKeyHumaServer    contextKey = 101
)

func (s *Server) humaRequestInfoMiddleware(ctx huma.Context, next func(huma.Context)) {
	r, _ := humago.Unwrap(ctx)
	ctx = huma.WithValue(ctx, ctxKeyHumaServer, s)
	next(huma.WithValue(ctx, ctxKeyHumaLocalhost, isLocalhostRequest(r)))
}

func isLocalhostContext(ctx context.Context) bool {
	local, _ := ctx.Value(ctxKeyHumaLocalhost).(bool)
	return local
}

// onlySameComputer also admits a client that reached the server through one of
// this computer's own addresses, as the CLI does when the server binds one.
func (s *Server) onlySameComputer(refusal string) func(*huma.Operation) {
	return func(op *huma.Operation) {
		op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
			r, _ := humago.Unwrap(ctx)
			if !isLocalConnection(r, true) {
				_ = huma.WriteErr(s.api, ctx, http.StatusForbidden, refusal)
				return
			}
			next(ctx)
		})
	}
}

// schemaPrefixes keeps the published schema names of types that moved out of
// another package. Clients depend on the names, so they do not follow the Go
// package.
var schemaPrefixes = map[string]string{
	"db/sourcedb":       "Db",
	"db/listingdb":      "Db",
	"db/projectdb":      "Db",
	"db/usagedb":        "Db",
	"db/conversationdb": "Db",
	"db/searchdb":       "Db",
	"db/artifactdb":     "Db",
	"db/annotationdb":   "Db",
	"db/recalldb":       "Db",
	"db/rebuilddb":      "Db",
	"db/analyticsdb":    "Db",
	"db/exportdb":       "Db",
	"launch":            "",
	"filewatch":         "Sync",
	"sync/sessionwrite": "Sync",
	"publish":           "",
	"db/frictiondb":     "Db",
}

func agentsViewSchemaNamer(t reflect.Type, hint string) string {
	if schemaNamedType(t) == reflect.TypeFor[apiResponseError]() {
		// Keep the published schema name independent of the Go error type name.
		return "ApiErrorResponse"
	}
	name := huma.DefaultSchemaNamer(t, hint)
	base := schemaNamedType(t)
	pkgPath := base.PkgPath()
	const internalPrefix = "go.kenn.io/agentsview/internal/"
	if pkgPath == "" ||
		!strings.HasPrefix(pkgPath, internalPrefix) ||
		strings.HasSuffix(pkgPath, "/server") {
		return name
	}
	pkg := strings.TrimPrefix(pkgPath, internalPrefix)
	if prefix, ok := schemaPrefixes[pkg]; ok {
		return prefix + name
	}
	pkg = strings.NewReplacer("/", "", "-", "", "_", "").Replace(pkg)
	if pkg == "" {
		return name
	}
	return pascalASCII(pkg) + name
}

func schemaNamedType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer ||
		t.Kind() == reflect.Slice ||
		t.Kind() == reflect.Array {
		t = t.Elem()
	}
	return t
}

func pascalASCII(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-('a'-'A')) + s[1:]
}

func (s *Server) get[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodGet, path, summary, handler, s.humaTimeout())
}

func (*Server) getLong[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodGet, path, summary, handler)
}

func (s *Server) post[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodPost, path, summary, handler, s.humaTimeout())
}

func (*Server) postLong[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodPost, path, summary, handler)
}

func (s *Server) put[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodPut, path, summary, handler, s.humaTimeout())
}

func (s *Server) patch[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodPatch, path, summary, handler, s.humaTimeout())
}

func (s *Server) deleteRoute[I, O any](
	group *huma.Group, path, summary string,
	handler func(context.Context, *I) (*O, error),
) {
	registerRoute(group, http.MethodDelete, path, summary, handler, s.humaTimeout())
}

func (*Server) stream[I any](
	group *huma.Group, method, path, summary string,
	handler func(context.Context, *I) (*huma.StreamResponse, error),
	options ...func(*huma.Operation),
) {
	routeOptions := append([]func(*huma.Operation){streamResponse()}, options...)
	registerRoute(group, method, path, summary, handler, routeOptions...)
}

func (*Server) raw[I any](
	group *huma.Group, method, path, summary, contentType string,
	handler func(context.Context, *I) (*bytesOutput, error),
) {
	registerRoute(group, method, path, summary, handler, func(op *huma.Operation) {
		op.Responses = map[string]*huma.Response{
			"200": {Description: "OK", Content: map[string]*huma.MediaType{
				contentType: {Schema: &huma.Schema{Type: "string", Format: "binary"}},
			}},
		}
	})
}

func operationID(method, path string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	lastDash := false
	for _, r := range path {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
			lastDash = false
		default:
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func registerRoute[I, O any](group *huma.Group,
	method, path, summary string,
	handler func(context.Context, *I) (*O, error),
	options ...func(*huma.Operation),
) {
	op := huma.Operation{
		OperationID: operationID(method, path),
		Method:      method,
		Path:        path,
		Summary:     summary,
		Errors: []int{
			http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusInternalServerError,
			http.StatusNotImplemented,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout,
		},
	}
	for _, option := range options {
		option(&op)
	}
	huma.Register(group, op, handler)
}

func maxBodyBytes(limit int64) func(*huma.Operation) {
	return func(op *huma.Operation) {
		op.MaxBodyBytes = limit
	}
}

// removeMultipartFiles deletes the files Huma's ParseMultipartForm spools to
// disk for large file parts. net/http removes them only for the request it
// created, but the auth and timeout middleware hand Huma copies, so nothing
// else does. Register it last so it wraps the request Huma parses, and so it
// runs after a streamed response body has finished reading the upload.
func removeMultipartFiles(op *huma.Operation) {
	op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
		defer func() {
			r, _ := humago.Unwrap(ctx)
			if r.MultipartForm != nil {
				if err := r.MultipartForm.RemoveAll(); err != nil {
					log.Printf("removing multipart upload files: %v", err)
				}
			}
		}()
		next(ctx)
	})
}

func streamResponse() func(*huma.Operation) {
	return func(op *huma.Operation) {
		op.Responses = map[string]*huma.Response{
			"200": {
				Description: "OK",
				Content: map[string]*huma.MediaType{
					"text/event-stream": {Schema: &huma.Schema{Type: huma.TypeString}},
				},
			},
		}
	}
}

func streamJSONResponse() func(*huma.Operation) {
	return func(op *huma.Operation) {
		if op.Responses == nil {
			op.Responses = map[string]*huma.Response{}
		}
		resp := op.Responses["200"]
		if resp == nil {
			resp = &huma.Response{Description: "OK"}
			op.Responses["200"] = resp
		}
		if resp.Content == nil {
			resp.Content = map[string]*huma.MediaType{}
		}
		resp.Content["application/json"] = &huma.MediaType{
			Schema: &huma.Schema{Type: huma.TypeObject},
		}
	}
}

func streamJSONResponseSchema(schemaRef string) func(*huma.Operation) {
	return func(op *huma.Operation) {
		streamJSONResponse()(op)
		op.Responses["200"].Content["application/json"].Schema = &huma.Schema{
			Ref: "#/components/schemas/" + schemaRef,
		}
	}
}

func (s *Server) humaTimeout() func(*huma.Operation) {
	return func(op *huma.Operation) {
		op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
			if errors.Is(ctx.Context().Err(), context.Canceled) {
				return
			}
			if errors.Is(ctx.Context().Err(), context.DeadlineExceeded) {
				next(ctx)
				return
			}
			if s.cfg.WriteTimeout <= 0 {
				if s.handlerDelay > 0 {
					time.Sleep(s.handlerDelay)
				}
				next(ctx)
				return
			}

			req, writer := humago.Unwrap(ctx)
			timeoutHandler := http.TimeoutHandler(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if s.handlerDelay > 0 {
						time.Sleep(s.handlerDelay)
					}
					next(huma.WithContext(humago.NewContext(ctx.Operation(), r, w), r.Context()))
				}),
				s.cfg.WriteTimeout,
				timeoutErrorBody(
					req.Method+" "+req.URL.Path,
					s.cfg.WriteTimeout,
				),
			)
			tw := &contentTypeWrapper{
				ResponseWriter: writer,
				contentType:    "application/json",
				triggerStatus:  http.StatusServiceUnavailable,
			}
			timeoutHandler.ServeHTTP(tw, req.WithContext(ctx.Context()))
		})
	}
}

func (s *Server) humaReadDeadline(timeout time.Duration) func(*huma.Operation) {
	return func(op *huma.Operation) {
		op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
			_, writer := humago.Unwrap(ctx)
			err := extendRequestReadDeadline(writer, timeout)
			if err != nil && !errors.Is(err, http.ErrNotSupported) {
				log.Printf("extending request read deadline: %v", err)
				_ = huma.WriteErr(
					s.api, ctx, http.StatusInternalServerError,
					"Unable to prepare request upload",
				)
				return
			}
			next(ctx)
		})
	}
}

func extendRequestReadDeadline(writer http.ResponseWriter, timeout time.Duration) error {
	return http.NewResponseController(writer).SetReadDeadline(time.Now().Add(timeout))
}

func handleHumaContextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apiError(http.StatusGatewayTimeout, "gateway timeout")
	}
	return nil
}

// writerClosedRetryAfterSeconds is the Retry-After hint returned when a write is
// rejected because the archive writer is closed for a maintenance pass. The
// barrier window ranges from seconds (sync/audit) to minutes (resync build), so
// this is a modest floor: a well-behaved client backs off at least this long.
const writerClosedRetryAfterSeconds = "5"

// handleHumaReadOnly maps a non-writable-archive error to the right HTTP status:
// a remote-mode read-only store is a permanent 501, while a writer closed for a
// maintenance pass is a transient 503 with Retry-After so clients retry once the
// barrier lifts. It returns nil for any other error. Read endpoints never
// produce ErrWriterClosed, so folding it in here is safe for every call site.
func dataPreparingError() error {
	headers := http.Header{}
	headers.Add("Retry-After", writerClosedRetryAfterSeconds)
	return huma.ErrorWithHeaders(&apiResponseError{
		Status:  http.StatusServiceUnavailable,
		Message: "Data is still being prepared. Retry shortly.",
	}, headers)
}

func handleHumaReadOnly(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, db.ErrReadOnly) {
		return apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	if errors.Is(err, db.ErrWriterClosed) {
		return err
	}
	if errors.Is(err, db.ErrDataPreparing) {
		return dataPreparingError()
	}
	return nil
}

// writerClosedError is the 503 + Retry-After response for a write rejected while
// the archive writer is closed for a maintenance pass.
func writerClosedError(stale bool) error {
	headers := http.Header{}
	response := writerClosedResponse(headers.Add, stale)
	return huma.ErrorWithHeaders(response, headers)
}

func writerClosedResponse(appendHeader func(string, string), stale bool) *apiResponseError {
	appendHeader("Retry-After", writerClosedRetryAfterSeconds)
	message := "archive is read-only for a maintenance pass; retry after it finishes"
	if stale {
		message = "archive is read-only while it rebuilds; retry after it finishes"
	}
	return &apiResponseError{
		Status:  http.StatusServiceUnavailable,
		Message: message,
	}
}

// rejectWriterClosedWrite fails a write endpoint before its stream body opens
// while the archive writer is closed for a maintenance pass, so clients see
// the 503 + Retry-After instead of an HTTP-200 SSE error event or a generic
// 500 (mirrors the push handlers' pre-stream gate).
func (s *Server) rejectWriterClosedWrite() error {
	if local, ok := s.db.(*archivedb.DB); ok && local.WriterClosed() {
		return writerClosedError(s.archiveStale())
	}
	return nil
}

// SerializeArchiveWrite runs work under the daemon engine's exclusive lock —
// the same mutex a worker pass holds while the writer is closed — so a write
// that passed the pre-stream writer gate cannot race a maintenance pass
// closing the writer mid-operation. Local servers without a daemon engine
// share the on-demand sync engine's lock.
func (s *Server) SerializeArchiveWrite(ctx context.Context, work func() error) error {
	if s.engine != nil {
		return s.engine.RunExclusive(work)
	}
	if local, ok := s.db.(*archivedb.DB); ok {
		if s.cfg.HostedRawMode() || local.ReadOnly() {
			return db.ErrReadOnly
		}
		return s.syncEngineForLocal(ctx, local).RunExclusive(work)
	}
	return work()
}

// tryArchiveWrite runs user-triggered archive maintenance under the daemon
// engine's exclusive lock without waiting for it, which is the barrier
// newForegroundCompactRunner puts compaction behind. Background work keeps
// SerializeArchiveWrite so scheduled obligations are not lost. Local servers
// without a daemon engine share the on-demand sync engine's lock.
func (s *Server) tryArchiveWrite(ctx context.Context, work func() error) error {
	if s.engine != nil {
		return s.engine.TryRunExclusive(work)
	}
	if local, ok := s.db.(*archivedb.DB); ok {
		if s.cfg.HostedRawMode() || local.ReadOnly() {
			return db.ErrReadOnly
		}
		return s.syncEngineForLocal(ctx, local).TryRunExclusive(work)
	}
	return work()
}

func machineFilterHTTPError(err error) error {
	if _, ok := errors.AsType[*db.MachineFilterError](err); ok {
		return apiErrorWithCode(http.StatusBadRequest, "invalid_machine_filter", err.Error())
	}
	return nil
}

func serverError(err error) error {
	if handled := machineFilterHTTPError(err); handled != nil {
		return handled
	}
	if handled := hostedIdentityHTTPError(err); handled != nil {
		return handled
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if handled := handleHumaContextError(err); handled != nil {
		return handled
	}
	if errors.Is(err, db.ErrDataPreparing) {
		return dataPreparingError()
	}
	if errors.Is(err, db.ErrWriterClosed) {
		return err
	}
	return apiError(http.StatusInternalServerError, err.Error())
}

func internalError(logPrefix string, err error) error {
	if handled := machineFilterHTTPError(err); handled != nil {
		return handled
	}
	if handled := hostedIdentityHTTPError(err); handled != nil {
		return handled
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	if handled := handleHumaContextError(err); handled != nil {
		return handled
	}
	if errors.Is(err, db.ErrDataPreparing) {
		return dataPreparingError()
	}
	if err != nil {
		log.Printf("%s: %v", logPrefix, err)
	}
	if errors.Is(err, db.ErrWriterClosed) {
		return err
	}
	return apiError(http.StatusInternalServerError, "internal error")
}

type idPathInput struct {
	ID string `path:"id" required:"true" doc:"Session ID"`
}

type intIDPathInput struct {
	ID int64 `path:"id" required:"true" doc:"Numeric ID"`
}

type messagePathInput struct {
	ID        string `path:"id" required:"true" doc:"Session ID"`
	MessageID int64  `path:"messageId" required:"true" doc:"Message ID, from the message's id field"`
}

type BoolIncludeInput struct {
	IncludeOneShot   bool `query:"include_one_shot" doc:"Include one-shot sessions"`
	IncludeAutomated bool `query:"include_automated" doc:"Include automated sessions"`
}

func validateDateFilterValues(date, dateFrom, dateTo, activeSince string) error {
	for _, d := range []string{date, dateFrom, dateTo} {
		if d != "" && !timeutil.IsValidDate(d) {
			return apiError(http.StatusBadRequest, "invalid date format: use YYYY-MM-DD")
		}
	}
	if dateFrom != "" && dateTo != "" && dateFrom > dateTo {
		return apiError(http.StatusBadRequest, "date_from must not be after date_to")
	}
	if activeSince != "" && !timeutil.IsValidTimestamp(activeSince) {
		return apiError(http.StatusBadRequest, "invalid active_since: use RFC3339 timestamp")
	}
	return nil
}

func newHumaSSEStream(ctx huma.Context) (*SSEStream, bool) {
	w, ok := ctx.BodyWriter().(http.ResponseWriter)
	if !ok {
		return nil, false
	}
	f, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	ctx.SetHeader("Content-Type", "text/event-stream")
	ctx.SetHeader("Cache-Control", "no-cache")
	ctx.SetHeader("Connection", "keep-alive")
	f.Flush()
	return &SSEStream{w: w, f: f}, true
}

func writeHumaJSON(ctx huma.Context, status int, value any) {
	ctx.SetHeader("Content-Type", "application/json")
	ctx.SetStatus(status)
	_ = sjson(ctx.BodyWriter(), value)
}

func sjson(w io.Writer, value any) error {
	return json.MarshalEncode(jsontext.NewEncoder(w), value)
}

// handleHTTP registers handlers that own streaming and response serialization
// through the same Huma adapter as the typed API operations.
func (s *Server) handleHTTP(op *huma.Operation, handler http.HandlerFunc) {
	s.api.Adapter().Handle(op, func(ctx huma.Context) {
		r, w := humago.Unwrap(ctx)
		handler(w, r)
	})
}

func hostedIdentityHTTPError(err error) error {
	if identity, ok := errors.AsType[*db.SessionIdentityError](err); ok {
		status := http.StatusNotFound
		if identity.State == "ambiguous" {
			status = http.StatusConflict
		}
		return &apiResponseError{Status: status, Message: identity.Error(), IdentityState: identity.State, Variants: identity.Variants}
	}
	return nil
}
