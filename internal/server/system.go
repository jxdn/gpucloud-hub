package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"

	"github.com/jxdn/gpucloud-api/api"
)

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
	writeJSON(w, http.StatusOK, api.SystemCA{PEM: string(s.cfg.AgentCAPEM), SHA256: hex.EncodeToString(sum[:])})
}
