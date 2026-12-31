package response

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/observability"
)

// requestIDHeader names the header that carries the request correlation ID.
// It mirrors the body field `request_id` so callers get parity regardless of
// middleware ordering. Kept in sync with middleware/request_id.go.
const requestIDHeader = "X-Request-ID"

// RespondError maps err to an RFC 9457 problem response, logs it exactly once,
// and writes it. It is the single error exit point for handlers: domain and
// sentinel errors are translated to the right status, code, and invalid_params,
// and the underlying cause of server errors is logged but never sent to clients.
func RespondError(w http.ResponseWriter, r *http.Request, err error) {
	RespondErrorWithLogAttrs(w, r, err)
}

// RespondErrorWithLogAttrs maps err to a problem response and adds sanitized,
// caller-supplied context to the single centralized problem log entry. Use this
// for security-sensitive paths that need audit breadcrumbs without logging raw
// user input or emitting duplicate handler-level errors.
func RespondErrorWithLogAttrs(w http.ResponseWriter, r *http.Request, err error, attrs ...any) {
	writeProblem(w, r, problemFromError(err), err, attrs...)
}

// RespondProblem writes an explicit problem response when there is no error
// value to map, e.g. for request preconditions like a missing path parameter
// or an unsupported HTTP method.
func RespondProblem(w http.ResponseWriter, r *http.Request, status int, detail string) {
	writeProblem(w, r, newProblem(status, detail), nil)
}

// RespondUnauthorized writes a 401 Unauthorized problem. The writer adds the
// required WWW-Authenticate challenge for the 401 status (RFC 9110 §11.6.1).
func RespondUnauthorized(w http.ResponseWriter, r *http.Request, detail string) {
	RespondProblem(w, r, http.StatusUnauthorized, detail)
}

// RespondNotFound writes a 404 Not Found problem.
func RespondNotFound(w http.ResponseWriter, r *http.Request, detail string) {
	RespondProblem(w, r, http.StatusNotFound, detail)
}

// RespondServiceUnavailable writes a 503 Service Unavailable problem.
func RespondServiceUnavailable(w http.ResponseWriter, r *http.Request, detail string) {
	RespondProblem(w, r, http.StatusServiceUnavailable, detail)
}

// RespondInvalidParams writes a 400 validation problem describing one or more
// invalid request fields. Use it for request-level checks (path or query
// parameters) where there is no error value to map through RespondError, so
// field errors share one machine-readable shape across the API.
func RespondInvalidParams(w http.ResponseWriter, r *http.Request, params ...InvalidParam) {
	problem := newValidationProblem()
	problem.InvalidParams = params

	writeProblem(w, r, problem, nil)
}

// MaxInvalidParams is the most invalid_params entries a problem carries, as ErrorModel publishes
// (maxItems). A batch request can fail validation in more places than that; the first entries are
// enough for a client to fix and resend, and the response stays within its schema.
const MaxInvalidParams = 100

// writeProblem populates instance + request_id from the request, logs the
// problem exactly once, and encodes it as application/problem+json.
func writeProblem(w http.ResponseWriter, r *http.Request, problem ProblemDetails, cause error, extraLogAttrs ...any) {
	ctx := r.Context()

	if len(problem.InvalidParams) > MaxInvalidParams {
		problem.InvalidParams = problem.InvalidParams[:MaxInvalidParams]
	}

	if problem.Instance == "" {
		problem.Instance = r.URL.Path
	}

	problem.RequestID = observability.RequestIDFromContext(ctx)

	logProblem(ctx, r, problem, cause, extraLogAttrs...)

	w.Header().Set("Content-Type", problemContentType)
	w.Header().Set("Cache-Control", "no-store")

	// Mirror request_id into the response header so header/body stay consistent
	// even if upstream middleware ordering changes.
	if problem.RequestID != "" {
		w.Header().Set(requestIDHeader, problem.RequestID)
	}

	// RFC 9110 §11.6.1 requires a WWW-Authenticate challenge on 401 responses.
	if problem.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}

	w.WriteHeader(problem.Status)

	if err := json.NewEncoder(w).Encode(problem); err != nil {
		slog.ErrorContext(ctx, "Failed to encode problem response", "error", err)
	}
}

// tenantWriteConflictRetryAfterSeconds is the Retry-After sent with a tenant_write_conflict on the
// create endpoints. A purge deletes in short committed batches, so a few seconds is enough for a
// retry to find the lock free between batches or after the purge, without clients hammering a
// tenant being purged.
const tenantWriteConflictRetryAfterSeconds = 5

// SetTenantWriteConflictRetryAfter sets Retry-After (RFC 9110 §10.2.3) when err is a tenant write
// conflict, so ingestion clients know when to resend instead of guessing. Call it before writing
// the error response. Only the create endpoints send it: they are the ones automated ingestion
// retries, and their OpenAPI responses document the header.
func SetTenantWriteConflictRetryAfter(w http.ResponseWriter, err error) {
	if _, ok := errors.AsType[*huberrors.TenantWriteConflictError](err); ok {
		w.Header().Set("Retry-After", strconv.Itoa(tenantWriteConflictRetryAfterSeconds))
	}
}

// logProblem logs every error response exactly once. A response is logged at
// Error only when it is a server error (5xx) that carries an underlying cause —
// i.e. an unexpected failure worth alerting on. Everything else (client errors,
// and deliberate 5xx like a disabled feature returning 503 with no cause) is
// logged at Warn, so expected operational states do not trigger false alarms.
// trace_id and request_id are added automatically by the slog handler from ctx.
func logProblem(ctx context.Context, r *http.Request, problem ProblemDetails, cause error, extraAttrs ...any) {
	attrs := []any{"status", problem.Status, "code", problem.Code, "method", r.Method, "path", r.URL.Path}
	attrs = append(attrs, extraAttrs...)

	if problem.Status >= http.StatusInternalServerError && cause != nil {
		attrs = append(attrs, "error", cause)
		slog.ErrorContext(ctx, "Request failed", attrs...) // #nosec G706 -- structured slog key-values

		return
	}

	attrs = append(attrs, "detail", problem.Detail)
	slog.WarnContext(ctx, "Request rejected", attrs...) // #nosec G706 -- structured slog key-values
}

// RespondJSON writes a JSON response directly without wrapping.
func RespondJSON(w http.ResponseWriter, statusCode int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("Failed to encode JSON response", "error", err)
	}
}
