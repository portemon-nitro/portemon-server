package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

type contextKey string

const requestIDKey contextKey = "request_id"

// protocolVersion is the only numeric wire counter in the core envelope;
// growing counters elsewhere are decimal strings.
const protocolVersion = 1

type errorBody struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Retryable bool              `json:"retryable"`
	RequestID string            `json:"request_id"`
	Details   map[string]string `json:"details"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type statusResponse struct {
	Status string `json:"status"`
}

type buildBody struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	SourceURL string `json:"source_url"`
}

type infoResponse struct {
	ProtocolVersion int       `json:"protocol_version"`
	ServiceID       string    `json:"service_id"`
	RecoveryEpoch   string    `json:"recovery_epoch"`
	BootID          string    `json:"boot_id"`
	Build           buildBody `json:"build"`
}

// dispatch is the single request boundary: request ID, deadline,
// recovery-epoch header, structured logging, panic containment, and
// envelope-shaped method/route errors (never net/http defaults).
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	requestID := uuid.New().String()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	r = r.WithContext(context.WithValue(ctx, requestIDKey, requestID))

	rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
	rec.Header().Set("Cache-Control", "no-store")
	rec.Header().Set("X-Portemon-Recovery-Epoch", s.meta.RecoveryEpoch)
	rec.Header().Set("X-Request-Id", requestID)

	start := time.Now()
	defer func() {
		if recovered := recover(); recovered != nil {
			s.log.Error("http handler panic",
				slog.String("request_id", requestID),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Any("panic", recovered))
			if !rec.wroteHeader {
				s.writeError(rec, r, internalError())
			}
			return
		}
	}()
	defer func() {
		s.log.Info("http request",
			slog.String("request_id", requestID),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("duration", time.Since(start)))
	}()

	if handler, ok := s.extraRoutes[r.URL.Path]; ok {
		handler(rec, r)
		return
	}

	switch r.URL.Path {
	case "/healthz":
		if !s.requireGet(rec, r) {
			return
		}
		// Liveness deliberately does not touch storage.
		s.writeJSON(rec, r, http.StatusOK, statusResponse{Status: "ok"})
	case "/readyz":
		if !s.requireGet(rec, r) {
			return
		}
		s.handleReady(rec, r)
	case "/v1/info":
		if !s.requireGet(rec, r) {
			return
		}
		s.writeJSON(rec, r, http.StatusOK, infoResponse{
			ProtocolVersion: protocolVersion,
			ServiceID:       s.meta.ServiceID,
			RecoveryEpoch:   s.meta.RecoveryEpoch,
			BootID:          s.bootID,
			Build: buildBody{
				Version:   s.build.Version,
				Commit:    s.build.Commit,
				SourceURL: s.build.SourceURL,
			},
		})
	default:
		s.writeError(rec, r, notFoundError())
	}
}

func (s *Server) requireGet(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", http.MethodGet)
	s.writeError(w, r, methodNotAllowedError())
	return false
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.db.PingContext(ctx); err != nil {
		s.logReadinessFailure(r, err)
		s.writeError(w, r, unavailableError())
		return
	}
	if _, err := store.ReadMeta(ctx, s.db, true); err != nil {
		s.logReadinessFailure(r, err)
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, statusResponse{Status: "ok"})
}

func (s *Server) logReadinessFailure(r *http.Request, err error) {
	s.log.Warn("readiness check failed",
		slog.String("request_id", requestIDFrom(r)),
		slog.String("error", err.Error()))
}

func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	if err := encodeJSON(w, status, v); err != nil {
		s.log.Error("encode response failed",
			slog.String("request_id", requestIDFrom(r)),
			slog.String("error", err.Error()))
		if rec, ok := w.(*responseRecorder); ok && !rec.wroteHeader {
			s.writeError(w, r, internalError())
		}
	}
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	apiErr := asAPIError(err)
	body := errorEnvelope{Error: errorBody{
		Code:      apiErr.Code,
		Message:   apiErr.Message,
		Retryable: apiErr.Retryable,
		RequestID: requestIDFrom(r),
		Details:   apiErr.Details,
	}}
	if body.Error.Details == nil {
		body.Error.Details = map[string]string{}
	}
	if encErr := encodeJSON(w, apiErr.Status, body); encErr != nil {
		s.log.Error("encode error response failed",
			slog.String("request_id", requestIDFrom(r)),
			slog.String("error", encErr.Error()))
	}
}

func requestIDFrom(r *http.Request) string {
	if id, ok := r.Context().Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

// responseRecorder tracks whether headers were written so error handling
// never attempts a second response.
type responseRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *responseRecorder) WriteHeader(status int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(p)
}
