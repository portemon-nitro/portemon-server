package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
)

// apiError is a stable, client-visible error. Messages are generic and
// never contain SQL text, paths, credentials, or request bodies.
type apiError struct {
	Status    int
	Code      string
	Message   string
	Retryable bool
	Details   map[string]string
}

func (e *apiError) Error() string {
	return e.Code + ": " + e.Message
}

func newAPIError(status int, code, message string, retryable bool) *apiError {
	return &apiError{
		Status:    status,
		Code:      code,
		Message:   message,
		Retryable: retryable,
		Details:   map[string]string{},
	}
}

func invalidRequest(message string) *apiError {
	return newAPIError(http.StatusBadRequest, "invalid_request", message, false)
}

func notFoundError() *apiError {
	return newAPIError(http.StatusNotFound, "not_found", "resource not found", false)
}

func methodNotAllowedError() *apiError {
	return newAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
}

func payloadTooLargeError() *apiError {
	return newAPIError(http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large", false)
}

func unsupportedMediaError() *apiError {
	return newAPIError(http.StatusUnsupportedMediaType, "unsupported_media_type", "unsupported content type or encoding", false)
}

func unavailableError() *apiError {
	return newAPIError(http.StatusServiceUnavailable, "unavailable", "service temporarily unavailable", true)
}

func internalError() *apiError {
	return newAPIError(http.StatusInternalServerError, "internal_error", "internal error", false)
}

// asAPIError maps an error to a safe client response. Unclassified
// failures become a sanitized internal error; the caller logs the cause.
func asAPIError(err error) *apiError {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return payloadTooLargeError()
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return unavailableError()
	}
	return internalError()
}

// writeTxError writes a typed apiError as-is; a raw store.Write
// failure is logged and mapped to the sanitized unavailable error.
func (s *Server) writeTxError(w http.ResponseWriter, r *http.Request, op string, err error) {
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		s.writeError(w, r, err)
		return
	}
	s.log.Error(op+" failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
	s.writeError(w, r, unavailableError())
}
