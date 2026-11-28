//go:build !windows

package server

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

// TestWebShellKubeconfigOverHTTPS (doc 11 §2.5): kubectl refuses to send a
// bearer token to a plain http:// server, so the shell's kubeconfig points
// at the https HUB_INTERNAL_URL and trusts HUB_AGENT_CA_FILE. A client built
// from exactly that kubeconfig (server, CA, token) reaches the cluster
// through the kube proxy with certificate verification on.
func TestWebShellKubeconfigOverHTTPS(t *testing.T) {
	seen := make(chan string, 1)
	f := newShellFixture(t, shellOpts{agent: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.URL.Path + " as " + r.Header.Get(api.HeaderIdentityUser):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"gitVersion":"v1.37.2"}`)
	})})
	gateway := httptest.NewTLSServer(f.h.srv.Handler()) // stands in for the gateway terminating TLS
	t.Cleanup(gateway.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
	f.h.srv.cfg.InternalURL = gateway.URL // before any shell starts
	f.h.srv.cfg.AgentCAPEM = caPEM

	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	newTerm(conn).expect(t, 0, "edge-1 $ ")

	dirs := f.sessionDirs(t)
	require.Len(t, dirs, 1)
	data, err := os.ReadFile(filepath.Join(dirs[0], "kubeconfig"))
	require.NoError(t, err)
	var kc struct {
		Clusters []struct {
			Cluster struct {
				Server string `json:"server"`
				CAData []byte `json:"certificate-authority-data"`
			} `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			User struct {
				Token string `json:"token"`
			} `json:"user"`
		} `json:"users"`
	}
	require.NoError(t, json.Unmarshal(data, &kc))
	require.Len(t, kc.Clusters, 1)
	server := kc.Clusters[0].Cluster.Server
	require.Equal(t, gateway.URL+"/k8s/"+f.cluster.Cluster.ID, server)
	require.Equal(t, caPEM, kc.Clusters[0].Cluster.CAData, "HUB_AGENT_CA_FILE is written into the kubeconfig")

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(kc.Clusters[0].Cluster.CAData))
	kubectl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	req, err := http.NewRequest(http.MethodGet, server+"/version", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+kc.Users[0].User.Token)
	resp, err := kubectl.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.JSONEq(t, `{"gitVersion":"v1.37.2"}`, string(body))
	require.Equal(t, "/k8s/version as hub:local:admin", <-seen, "the agent impersonates the shell's admin")

	// Nothing skips verification: without the kubeconfig's CA the call fails.
	_, err = (&http.Client{Timeout: 5 * time.Second}).Do(req.Clone(req.Context()))
	var unknownCA x509.UnknownAuthorityError
	require.ErrorAs(t, err, &unknownCA)
}
