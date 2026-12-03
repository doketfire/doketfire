package api

import (
	"errors"
	"net/http"

	"github.com/doketfire/doketfire/internal/apperr"
)

type errorPayload struct {
	Code      apperr.Code    `json:"code"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details,omitempty"`
	RequestID string         `json:"request_id"`
}

type errorResponse struct {
	Error errorPayload `json:"error"`
}

func apperrInternal(op, message string, err error) error {
	return apperr.E(op, apperr.CodeInternal, message, err)
}

func apperrUnauthorized(message string, err error) error {
	return apperr.E("api.auth", apperr.CodeUnauthorized, message, err)
}

// statusFor is the single mapping from stable error codes to HTTP status codes.
func statusFor(code apperr.Code) int {
	switch code {
	case apperr.CodeValidation:
		return http.StatusBadRequest
	case apperr.CodeUnauthorized:
		return http.StatusUnauthorized
	case apperr.CodeForbidden:
		return http.StatusForbidden
	case apperr.CodeNotFound:
		return http.StatusNotFound
	case apperr.CodeConflict:
		return http.StatusConflict
	case apperr.CodeRateLimited:
		return http.StatusTooManyRequests
	case apperr.CodePayloadLarge:
		return http.StatusRequestEntityTooLarge
	case apperr.CodeQueryTimeout:
		return http.StatusGatewayTimeout
	case apperr.CodeUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// writeError emits the documented error envelope. Internal details (SQL,
// stacks, causes) are logged but never serialized.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	code := apperr.CodeOf(err)
	status := statusFor(code)

	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		appErr = apperr.E("api", code, "internal server error", err)
	}

	message := appErr.Message
	if status >= http.StatusInternalServerError && status != http.StatusServiceUnavailable {
		message = "internal server error"
	}

	writeJSON(w, status, errorResponse{Error: errorPayload{
		Code:      code,
		Message:   message,
		Details:   appErr.Details,
		RequestID: RequestID(r.Context()),
	}})

	if status >= http.StatusInternalServerError {
		s.logger.Error("request failed",
			"code", string(code),
			"method", r.Method,
			"path", r.URL.Path,
			"request_id", RequestID(r.Context()),
			"err", err,
		)
	}
}
