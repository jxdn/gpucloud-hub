package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	yaml "github.com/stretchr/testify/assert/yaml"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// hex64Re matches anything shaped like an agent token or its hash.
var hex64Re = regexp.MustCompile(`[0-9a-f]{64}`)

// newTestCA returns a freshly generated self-signed CA certificate as PEM.
func newTestCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "gpucloud test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// openRawDB opens a second connection to the hub's database, for fault injection.
func (h *testHub) openRawDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(h.srv.cfg.DataDir, store.FileName)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// failEventInserts makes every INSERT into events fail until the returned func is called.
func (h *testHub) failEventInserts(t *testing.T) func() {
	t.Helper()
	db := h.openRawDB(t)
	_, err := db.Exec(`CREATE TRIGGER t05_fail_events BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT, 'injected event failure'); END`)
	require.NoError(t, err)
	return func() {
		_, err := db.Exec(`DROP TRIGGER t05_fail_events`)
		require.NoError(t, err)
	}
}

func TestCreateClusterRollsBackWhenEventFails(t *testing.T) {
	h := newTestHub(t)
	restore := h.failEventInserts(t)

	resp := h.do(t, http.MethodPost, "/api/v1/clusters", `{"name":"edge-1"}`)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, codeInternal, readAPIError(t, resp).Code)

	cs, err := h.st.ListClusters(context.Background())
	require.NoError(t, err)
	require.Empty(t, cs, "the cluster insert is rolled back with the event")
	require.NotRegexp(t, hex64Re, h.logs.String(), "no token or token hash in the error log")

	// The name is still free once events work again.
	restore()
	h.createCluster(t, "edge-1")
}

func TestDeleteClusterRollsBackWhenEventFails(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	_, err := h.st.CreateEndpoint(context.Background(), store.NewEndpoint{
		ID: "ep-aaaaaaaaaa", ClusterID: c.Cluster.ID, Name: "qwen", Runtime: "mock", Model: "m", Replicas: 1,
	})
	require.NoError(t, err)
	h.failEventInserts(t)

	resp := h.do(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "")
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, codeInternal, readAPIError(t, resp).Code)

	_, err = h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err, "the cluster delete is rolled back with the event")
	_, err = h.st.GetEndpoint(context.Background(), "ep-aaaaaaaaaa")
	require.NoError(t, err, "the cascade is rolled back too")
	require.Equal(t, http.StatusOK,
		h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+c.Token).StatusCode,
		"the install URL keeps working")
	require.NotContains(t, h.logs.String(), c.Token)
}

func TestDeleteClusterCascadesEndpointsAndKeepsTheirEvents(t *testing.T) {
	h := newTestHub(t)
	ctx := context.Background()
	c := h.createCluster(t, "edge-1")
	keep := h.createCluster(t, "edge-2")
	for _, e := range []store.NewEndpoint{
		{ID: "ep-aaaaaaaaaa", ClusterID: c.Cluster.ID, Name: "a", Runtime: "mock", Model: "m", Replicas: 1},
		{ID: "ep-bbbbbbbbbb", ClusterID: keep.Cluster.ID, Name: "a", Runtime: "mock", Model: "m", Replicas: 1},
	} {
		_, err := h.st.CreateEndpoint(ctx, e)
		require.NoError(t, err)
	}
	_, err := h.st.AddEvent(ctx, api.Event{ClusterID: c.Cluster.ID, EndpointID: "ep-aaaaaaaaaa", Type: store.EventEndpointCreated, Message: "x"})
	require.NoError(t, err)

	require.Equal(t, http.StatusNoContent, h.do(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "").StatusCode)

	_, err = h.st.GetEndpoint(ctx, "ep-aaaaaaaaaa")
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = h.st.GetEndpoint(ctx, "ep-bbbbbbbbbb")
	require.NoError(t, err, "other clusters are untouched")

	evs := decode[[]api.Event](t, h.get(t, "/api/v1/events?endpointId=ep-aaaaaaaaaa"))
	require.Len(t, evs, 1, "endpoint events outlive the cascade")
	require.Equal(t, c.Cluster.ID, evs[0].ClusterID)

	list := decode[[]api.Cluster](t, h.get(t, "/api/v1/clusters"))
	require.Len(t, list, 1)
	require.Equal(t, keep.Cluster.ID, list[0].ID)
}

func TestCreateClusterBodyEdges(t *testing.T) {
	h := newTestHub(t)

	for _, tc := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"empty body", "", http.StatusBadRequest, codeBadRequest},
		{"truncated JSON", `{"name":"edge-1"`, http.StatusBadRequest, codeBadRequest},
		{"array", `[]`, http.StatusBadRequest, codeBadRequest},
		{"wrong type", `{"name":1}`, http.StatusBadRequest, codeBadRequest},
		{"trailing value", `{"name":"edge-1"}{"name":"edge-2"}`, http.StatusBadRequest, codeBadRequest},
		{"null", `null`, http.StatusBadRequest, api.CodeValidation},
		{"oversized", `{"name":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge, codeTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resp *http.Response
			if tc.body == "" {
				req, err := http.NewRequest(http.MethodPost, h.http.URL+"/api/v1/clusters", nil)
				require.NoError(t, err)
				resp, err = h.client.Do(req)
				require.NoError(t, err)
				t.Cleanup(func() { _ = resp.Body.Close() })
			} else {
				resp = h.do(t, http.MethodPost, "/api/v1/clusters", tc.body)
			}
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.code, readAPIError(t, resp).Code)
		})
	}

	cs, err := h.st.ListClusters(context.Background())
	require.NoError(t, err)
	require.Empty(t, cs, "no failed create leaves a row")
}

// Unknown fields are ignored (decodeJSON allows them), but a client must never
// be able to choose the ID, token or status.
func TestCreateClusterIgnoresClientChosenSecrets(t *testing.T) {
	h := newTestHub(t)
	chosen := strings.Repeat("ab", 32)
	resp := h.do(t, http.MethodPost, "/api/v1/clusters",
		`{"name":"edge-1","id":"c-zzzzzzzzzz","token":"`+chosen+`","tokenHash":"`+chosen+`","status":"Connected","extra":{"a":1}}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	got := decode[api.CreateClusterResponse](t, resp)

	require.NotEqual(t, "c-zzzzzzzzzz", got.Cluster.ID)
	require.NotEqual(t, chosen, got.Token)
	require.Equal(t, api.ClusterPending, got.Cluster.Status)
	c, err := h.st.GetCluster(context.Background(), got.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, ids.HashToken(got.Token), c.TokenHash)
	require.Equal(t, http.StatusForbidden,
		h.get(t, "/api/v1/clusters/"+got.Cluster.ID+"/install.yaml?token="+chosen).StatusCode)
}

func TestCreateClusterNameBoundaries(t *testing.T) {
	h := newTestHub(t)
	for _, name := range []string{"a", "0", strings.Repeat("a", 32), "a-b", "1-2-3"} {
		resp := h.do(t, http.MethodPost, "/api/v1/clusters", `{"name":"`+name+`"}`)
		require.Equal(t, http.StatusCreated, resp.StatusCode, name)
	}
	for _, name := range []string{
		strings.Repeat("a", 33), "-a", "a-", "-", "a b", " a", "a.b", "a_b", "Ab", "é", `a\u0000`, "a\\n",
	} {
		resp := h.do(t, http.MethodPost, "/api/v1/clusters", `{"name":"`+name+`"}`)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeValidation, e.Code, name)
		require.True(t, strings.HasPrefix(e.Error, "name: "), e.Error)
	}
}

func TestConcurrentCreateSameName(t *testing.T) {
	h := newTestHub(t)
	const n = 16
	statuses := make([]int, n)
	tokens := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := h.client.Post(h.http.URL+"/api/v1/clusters", "application/json", strings.NewReader(`{"name":"edge-1"}`))
			if err != nil {
				return
			}
			defer func() { _ = resp.Body.Close() }()
			statuses[i] = resp.StatusCode
			var out api.CreateClusterResponse
			_ = json.NewDecoder(resp.Body).Decode(&out)
			tokens[i] = out.Token
		}()
	}
	wg.Wait()

	created, conflicts := 0, 0
	for i, s := range statuses {
		switch s {
		case http.StatusCreated:
			created++
			require.True(t, ids.IsToken(tokens[i]))
		case http.StatusConflict:
			conflicts++
			require.Empty(t, tokens[i], "a 409 carries no token")
		default:
			t.Fatalf("unexpected status %d", s)
		}
	}
	require.Equal(t, 1, created)
	require.Equal(t, n-1, conflicts)

	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{})
	require.NoError(t, err)
	require.Len(t, evs, 1, "one cluster.created event, none for the conflicts")
}

func TestAPIRoutingErrorsAreJSON(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	id := c.Cluster.ID

	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodGet, "/api/v1/x", http.StatusNotFound, api.CodeNotFound},
		{http.MethodGet, "/api/v1", http.StatusNotFound, api.CodeNotFound},
		{http.MethodGet, "/api/v1/", http.StatusNotFound, api.CodeNotFound},
		{http.MethodGet, "/api/v1/clusters/" + id + "/install.yaml/x", http.StatusNotFound, api.CodeNotFound},
		{http.MethodGet, "/api/v1/clusters/" + id + "/nope", http.StatusNotFound, api.CodeNotFound},
		{http.MethodGet, "/api/v2/clusters", http.StatusNotFound, api.CodeNotFound},
		{http.MethodPut, "/api/v1/clusters", http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodDelete, "/api/v1/clusters", http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodPatch, "/api/v1/clusters/" + id, http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodPost, "/api/v1/clusters/" + id, http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodPost, "/api/v1/clusters/" + id + "/install.yaml?token=" + c.Token, http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodDelete, "/api/v1/clusters/" + id + "/install.yaml?token=" + c.Token, http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodPost, "/api/v1/events", http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodDelete, "/api/v1/system/ca", http.StatusMethodNotAllowed, codeMethodNotAllowed},
		{http.MethodPost, "/ca.pem", http.StatusMethodNotAllowed, codeMethodNotAllowed},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			resp := h.do(t, tc.method, tc.path, "")
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.code, readAPIError(t, resp).Code)
		})
	}

	// None of these touched the cluster.
	require.Equal(t, http.StatusOK, h.get(t, "/api/v1/clusters/"+id).StatusCode)
	require.NotContains(t, h.logs.String(), c.Token)
}

func TestInstallManifestHeadersAndErrorBody(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")

	resp := h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+c.Token)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
	require.Equal(t, "no-referrer", resp.Header.Get("Referrer-Policy"))

	wrong := ids.NewToken()
	resp = h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+wrong)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NotContains(t, string(body), wrong, "the 403 never echoes the token")
	require.NotContains(t, string(body), c.Token)

	// A token in another case is a different token.
	resp = h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+strings.ToUpper(c.Token))
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	// Fetching the manifest repeatedly works (the token is not single-use) and
	// still never puts the token in a JSON response.
	require.Equal(t, http.StatusOK, h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+c.Token).StatusCode)
	for _, p := range []string{"/api/v1/clusters", "/api/v1/clusters/" + c.Cluster.ID, "/api/v1/events"} {
		b, err := io.ReadAll(h.get(t, p).Body)
		require.NoError(t, err)
		require.NotRegexp(t, hex64Re, string(b), p)
	}
	require.NotRegexp(t, hex64Re, h.logs.String())
}

// secretDoc pulls the stringData of the Secret out of a multi-document install manifest.
func secretDoc(t *testing.T, manifest string) map[string]string {
	t.Helper()
	docs := strings.Split(manifest, "\n---\n")
	require.Len(t, docs, 13) // includes ClusterRole hub-pod-user (spec 13 §4.3)
	for _, d := range docs {
		var obj struct {
			Kind       string            `yaml:"kind"`
			StringData map[string]string `yaml:"stringData"`
		}
		// The separator consumed the line break that ends the document.
		require.NoError(t, yaml.Unmarshal([]byte(d+"\n"), &obj), d)
		if obj.Kind == "Secret" {
			return obj.StringData
		}
	}
	t.Fatal("no Secret in the install manifest")
	return nil
}

// A real CA, as config would load it (raw bytes, CRLF and text around the
// block), round-trips: /ca.pem serves the exact bytes, system/ca's sha256 is
// of those bytes, and the manifest's HUB_CA_PEM parses back to the same certificate.
func TestRealCARoundTrip(t *testing.T) {
	ca := newTestCA(t)
	raw := []byte("# exported by caddy\r\n" + strings.ReplaceAll(string(ca), "\n", "\r\n"))
	h := newTestHub(t, func(cfg *config.Config) {
		cfg.AgentCAPEM = raw
		cfg.AgentURL = "https://gateway:8443"
	})
	got := h.createCluster(t, "edge-1")
	require.True(t, got.CARequired)
	require.Contains(t, got.InstallCommand, "--cacert gpucloud-ca.pem")

	resp := h.get(t, "/ca.pem")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	served, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, raw, served)

	info := decode[map[string]string](t, h.get(t, "/api/v1/system/ca"))
	sum := sha256.Sum256(served)
	require.Equal(t, hex.EncodeToString(sum[:]), info["sha256"])
	require.Equal(t, string(served), info["pem"])

	resp = h.get(t, "/api/v1/clusters/"+got.Cluster.ID+"/install.yaml?token="+got.Token)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	sec := secretDoc(t, string(body))
	require.Equal(t, string(ca), sec["HUB_CA_PEM"], "canonical PEM: LF endings, no surrounding text")
	require.Equal(t, "https://gateway:8443", sec["HUB_URL"])
	require.NotEqual(t, h.srv.cfg.PublicURL, sec["HUB_URL"])
	require.Equal(t, got.Cluster.ID, sec["HUB_CLUSTER_ID"])
	require.Equal(t, got.Token, sec["HUB_TOKEN"])

	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM([]byte(sec["HUB_CA_PEM"])), "the agent can load HUB_CA_PEM")
}

// installCommand single-quotes the URL. HUB_PUBLIC_URL is the only part of it
// that isn't generated, so either config must refuse a quote in it or the
// command must still be one safe shell word.
func TestInstallCommandSurvivesQuoteInPublicURL(t *testing.T) {
	cfg, err := config.Load(func(k string) string {
		return map[string]string{
			"HUB_DATA_DIR":   t.TempDir(),
			"HUB_PUBLIC_URL": "https://hub'x.example.test",
		}[k]
	}, false)
	if err != nil {
		return // refused at startup: fine
	}
	h := newTestHub(t, func(c *config.Config) { *c = cfg; c.DataDir = t.TempDir() })
	got := h.createCluster(t, "edge-1")
	arg, ok := strings.CutPrefix(got.InstallCommand, "curl -fsSL ")
	require.True(t, ok)
	arg, ok = strings.CutSuffix(arg, " | kubectl apply -f -")
	require.True(t, ok)
	require.True(t, strings.HasPrefix(arg, "'") && strings.HasSuffix(arg, "'"))
	require.NotContains(t, arg[1:len(arg)-1], "'",
		"HUB_PUBLIC_URL %q was accepted and breaks the shell quoting of %q", cfg.PublicURL, got.InstallCommand)
}
