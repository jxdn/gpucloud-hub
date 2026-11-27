package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/jxdn/gpucloud-api/api"
)

// Error codes used by the hub's generic responses. The resource-level codes
// (validation, not_found, conflict, cluster_not_connected) come from package api.
const (
	codeBadRequest       = "bad_request"
	codeForbidden        = "forbidden" // install.yaml with a missing or wrong token
	codeMethodNotAllowed = "method_not_allowed"
	codeTooLarge         = "request_too_large"
	codeUnavailable      = "unavailable"
	codeInternal         = "internal"
)

// maxBodyBytes caps JSON request bodies. Real requests are a few KB.
const maxBodyBytes = 1 << 20

// writeJSON writes v as JSON with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes an api.APIError body.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, api.APIError{Error: msg, Code: code})
}

// decodeJSON reads one JSON value from the request body into dst. Unknown
// fields are allowed (newer clients may send more). It writes the error
// response itself and returns false when the body is not usable.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	err := dec.Decode(dst)
	if err == nil {
		if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
			err = errors.New("unexpected data after the JSON value")
		}
	}
	if err == nil {
		return true
	}

	var tooLarge *http.MaxBytesError
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, codeTooLarge,
			fmt.Sprintf("request body must be at most %d bytes", tooLarge.Limit))
	case errors.Is(err, io.EOF):
		writeError(w, http.StatusBadRequest, codeBadRequest, "request body is empty; send a JSON object")
	case errors.As(err, &syntax), errors.Is(err, io.ErrUnexpectedEOF):
		writeError(w, http.StatusBadRequest, codeBadRequest, "request body is not valid JSON")
	case errors.As(err, &typeErr):
		writeError(w, http.StatusBadRequest, codeBadRequest,
			fmt.Sprintf("field %q must be %s", typeErr.Field, typeErr.Type))
	default:
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
	}
	return false
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusNotFound, api.CodeNotFound, "not found")
}

func methodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "method not allowed")
}

// internalError logs err and writes a 500 that quotes the request ID. Callers
// must never put secrets (tokens, passwords) in err.
func (s *Server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	id := RequestID(r.Context())
	s.log.ErrorContext(r.Context(), "request failed",
		slog.String("request_id", id),
		slog.String("path", r.URL.Path),
		slog.Any("error", err),
	)
	writeError(w, http.StatusInternalServerError, codeInternal, "internal error (request "+id+")")
}
