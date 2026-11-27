package server

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

func TestCAWhenConfigured(t *testing.T) {
	h := newTestHub(t, withCA)

	resp := h.get(t, "/ca.pem")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/x-pem-file", resp.Header.Get("Content-Type"))
	require.Equal(t, `attachment; filename="gpucloud-ca.pem"`, resp.Header.Get("Content-Disposition"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, fakeCAPEM, string(body))

	resp = h.get(t, "/api/v1/system/ca")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := decode[map[string]string](t, resp)
	sum := sha256.Sum256([]byte(fakeCAPEM))
	require.Equal(t, map[string]string{"pem": fakeCAPEM, "sha256": hex.EncodeToString(sum[:])}, got,
		"sha256 matches `shasum -a 256 gpucloud-ca.pem` on the downloaded file")
}

func TestCAWhenNotConfigured(t *testing.T) {
	h := newTestHub(t)
	for _, p := range []string{"/ca.pem", "/api/v1/system/ca"} {
		resp := h.get(t, p)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, p)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeNotFound, e.Code, p)
		require.Contains(t, e.Error, "no CA configured", p)
	}
}
