package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"

	"github.com/jxdn/gpucloud-api/api"
)

// systemCA is the body of GET /api/v1/system/ca (doc 11 §2.5).
//
// Hub-local until gpucloud-api has a shared type for it.
type systemCA struct {
	PEM    string `json:"pem"`
	SHA256 string `json:"sha256"` // lowercase hex SHA-256 of the exact bytes GET /ca.pem serves
}

const noCAMessage = "no CA configured: the gateway uses a publicly trusted certificate"

// caPEM handles GET /ca.pem (public): the CA bundle agents and clients need
// to trust the gateway, as a download named like the install command expects.
func (s *Server) caPEM(w http.ResponseWriter, _ *http.Request) {
	if !s.caRequired() {
		writeError(w, http.StatusNotFound, api.CodeNotFound, noCAMessage)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/x-pem-file")
	h.Set("Content-Disposition", `attachment; filename="`+caFileName+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.cfg.AgentCAPEM)
}

// systemCAInfo handles GET /api/v1/system/ca: the same bundle plus its
// fingerprint, which the portal shows so users can check the file they downloaded.
func (s *Server) systemCAInfo(w http.ResponseWriter, _ *http.Request) {
	if !s.caRequired() {
		writeError(w, http.StatusNotFound, api.CodeNotFound, noCAMessage)
		return
	}
	sum := sha256.Sum256(s.cfg.AgentCAPEM)
	writeJSON(w, http.StatusOK, systemCA{PEM: string(s.cfg.AgentCAPEM), SHA256: hex.EncodeToString(sum[:])})
}
