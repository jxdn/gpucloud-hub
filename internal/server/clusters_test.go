package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/install"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// fakeCAPEM is PEM armour around base64 of "fake-ca-for-tests": not a certificate.
const fakeCAPEM = "-----BEGIN CERTIFICATE-----\nZmFrZS1jYS1mb3ItdGVzdHM=\n-----END CERTIFICATE-----\n"

func withCA(cfg *config.Config) { cfg.AgentCAPEM = []byte(fakeCAPEM) }

func (h *testHub) do(t *testing.T, method, path, body string) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.http.URL+path, rd)
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decode[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	require.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))
	var v T
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&v))
	return v
}

func (h *testHub) createCluster(t *testing.T, name string) api.CreateClusterResponse {
	t.Helper()
	resp := h.do(t, http.MethodPost, "/api/v1/clusters", `{"name":"`+name+`"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	return decode[api.CreateClusterResponse](t, resp)
}

func TestCreateCluster(t *testing.T) {
	h := newTestHub(t)
	resp := h.do(t, http.MethodPost, "/api/v1/clusters", `{"name":"edge-1"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	got := decode[api.CreateClusterResponse](t, resp)

	require.True(t, ids.IsClusterID(got.Cluster.ID))
	require.Equal(t, "/api/v1/clusters/"+got.Cluster.ID, resp.Header.Get("Location"))
	require.Equal(t, "edge-1", got.Cluster.Name)
	require.Equal(t, api.ClusterPending, got.Cluster.Status)
	require.False(t, got.Cluster.CreatedAt.IsZero())
	require.True(t, ids.IsToken(got.Token))

	wantURL := "https://localhost:8443/api/v1/clusters/" + got.Cluster.ID + "/install.yaml?token=" + got.Token
	require.Equal(t, wantURL, got.InstallURL, "built from HUB_PUBLIC_URL")
	require.Equal(t, "curl -fsSL '"+wantURL+"' | kubectl apply -f -", got.InstallCommand)
	require.False(t, got.CARequired)

	// Only the hash is stored.
	c, err := h.st.GetCluster(context.Background(), got.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, ids.HashToken(got.Token), c.TokenHash)

	// The token is never returned again.
	for _, p := range []string{"/api/v1/clusters", "/api/v1/clusters/" + got.Cluster.ID, "/api/v1/events"} {
		body, err := io.ReadAll(h.get(t, p).Body)
		require.NoError(t, err)
		require.NotContains(t, string(body), got.Token, p)
		require.NotContains(t, string(body), c.TokenHash, p)
	}
	require.NotContains(t, h.logs.String(), got.Token)

	// One cluster.created event.
	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{ClusterID: got.Cluster.ID})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	require.Equal(t, store.EventClusterCreated, evs[0].Type)
	require.Equal(t, `cluster "edge-1" created`, evs[0].Message)
}

func TestCreateClusterWithCA(t *testing.T) {
	h := newTestHub(t, withCA)
	got := h.createCluster(t, "edge-1")
	require.True(t, got.CARequired)
	require.Equal(t, "curl -fsSL --cacert gpucloud-ca.pem '"+got.InstallURL+"' | kubectl apply -f -", got.InstallCommand)
}

func TestCreateClusterErrors(t *testing.T) {
	h := newTestHub(t)
	h.createCluster(t, "edge-1")

	resp := h.do(t, http.MethodPost, "/api/v1/clusters", `{"name":"edge-1"}`)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	require.Equal(t, api.CodeConflict, readAPIError(t, resp).Code)

	for _, body := range []string{`{"name":""}`, `{"name":"Edge_1"}`, `{"name":"` + strings.Repeat("a", 33) + `"}`, `{}`} {
		resp := h.do(t, http.MethodPost, "/api/v1/clusters", body)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeValidation, e.Code, body)
		require.True(t, strings.HasPrefix(e.Error, "name: "), e.Error)
	}

	resp = h.do(t, http.MethodPost, "/api/v1/clusters", `not json`)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Equal(t, codeBadRequest, readAPIError(t, resp).Code)

	// Failed creates leave no rows and no events behind.
	cs, err := h.st.ListClusters(context.Background())
	require.NoError(t, err)
	require.Len(t, cs, 1)
	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{})
	require.NoError(t, err)
	require.Len(t, evs, 1)
}

func TestGetAndListClusters(t *testing.T) {
	h := newTestHub(t)

	resp := h.get(t, "/api/v1/clusters")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, "[]\n", string(body), "an empty list is [], not null")

	b := h.createCluster(t, "beta")
	a := h.createCluster(t, "alpha")

	list := decode[[]api.Cluster](t, h.get(t, "/api/v1/clusters"))
	require.Len(t, list, 2)
	require.Equal(t, []string{"alpha", "beta"}, []string{list[0].Name, list[1].Name}, "sorted by name")
	require.Equal(t, a.Cluster.ID, list[0].ID)

	resp = h.get(t, "/api/v1/clusters/"+b.Cluster.ID)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := decode[api.Cluster](t, resp)
	require.Equal(t, b.Cluster, got)

	for _, id := range []string{"c-aaaaaaaaaa", "nope"} {
		resp = h.get(t, "/api/v1/clusters/"+id)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)
	}
}

func TestDeleteCluster(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	id := c.Cluster.ID

	resp := h.do(t, http.MethodDelete, "/api/v1/clusters/"+id, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	require.Empty(t, body)

	require.Equal(t, http.StatusNotFound, h.get(t, "/api/v1/clusters/"+id).StatusCode)

	resp = h.do(t, http.MethodDelete, "/api/v1/clusters/"+id, "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)

	// Events survive the cluster and keep its ID; the second delete added nothing.
	evs := decode[[]api.Event](t, h.get(t, "/api/v1/events?clusterId="+id))
	require.Len(t, evs, 2)
	require.Equal(t, store.EventClusterDeleted, evs[0].Type)
	require.Equal(t, `cluster "edge-1" deleted`, evs[0].Message)
	require.Equal(t, id, evs[0].ClusterID)
	require.Equal(t, store.EventClusterCreated, evs[1].Type)

	// The install manifest is gone with the cluster.
	require.Equal(t, http.StatusForbidden, h.get(t, "/api/v1/clusters/"+id+"/install.yaml?token="+c.Token).StatusCode)

	// The name is free again.
	h.createCluster(t, "edge-1")
}

func TestInstallManifest(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []func(*config.Config)
		ca   []byte
	}{
		{name: "public CA"},
		{name: "private CA", opts: []func(*config.Config){withCA}, ca: []byte(fakeCAPEM)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append([]func(*config.Config){func(cfg *config.Config) {
				cfg.AgentURL = "https://gateway:8443"
				cfg.AgentImage = "ghcr.io/example/hub-agent:v0.0.0-test"
			}}, tc.opts...)
			h := newTestHub(t, opts...)
			c := h.createCluster(t, "edge-1")

			resp := h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+url.QueryEscape(c.Token))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, "text/yaml; charset=utf-8", resp.Header.Get("Content-Type"))
			require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			want, err := install.Render(install.Params{
				HubURL: "https://gateway:8443", ClusterID: c.Cluster.ID, Token: c.Token,
				Image: "ghcr.io/example/hub-agent:v0.0.0-test", CAPEM: tc.ca,
			})
			require.NoError(t, err)
			require.Equal(t, string(want), string(body))
			require.Contains(t, string(body), `HUB_URL: "https://gateway:8443"`, "HUB_AGENT_URL, not the public URL")
			require.Contains(t, string(body), `image: "ghcr.io/example/hub-agent:v0.0.0-test"`)
			require.Equal(t, tc.ca != nil, strings.Contains(string(body), "HUB_CA_PEM"))
		})
	}
}

func TestInstallManifestRejectsBadTokens(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	other := h.createCluster(t, "edge-2")
	base := "/api/v1/clusters/" + c.Cluster.ID + "/install.yaml"

	for name, path := range map[string]string{
		"missing token":         base,
		"empty token":           base + "?token=",
		"wrong token":           base + "?token=" + ids.NewToken(),
		"another cluster token": base + "?token=" + other.Token,
		"token hash as token":   base + "?token=" + ids.HashToken(c.Token),
		"unknown cluster":       "/api/v1/clusters/c-aaaaaaaaaa/install.yaml?token=" + c.Token,
		"malformed cluster ID":  "/api/v1/clusters/edge-1/install.yaml?token=" + c.Token,
	} {
		resp := h.get(t, path)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, name)
		require.Equal(t, api.CodeForbidden, readAPIError(t, resp).Code, name)
	}
}

func TestInstallTokenNeverLogged(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	wrong := ids.NewToken()

	require.Equal(t, http.StatusOK, h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+c.Token).StatusCode)
	require.Equal(t, http.StatusForbidden, h.get(t, "/api/v1/clusters/"+c.Cluster.ID+"/install.yaml?token="+wrong).StatusCode)

	logs := h.logs.String()
	require.Contains(t, logs, `"path":"/api/v1/clusters/`+c.Cluster.ID+`/install.yaml"`)
	require.NotContains(t, logs, c.Token)
	require.NotContains(t, logs, ids.HashToken(c.Token))
	require.NotContains(t, logs, wrong)
	require.NotContains(t, logs, "token=")
}

func TestInstallCommand(t *testing.T) {
	u := "https://hub.example.test/api/v1/clusters/c-abcdefghij/install.yaml?token=abc"
	require.Equal(t, "curl -fsSL 'https://hub.example.test/api/v1/clusters/c-abcdefghij/install.yaml?token=abc' | kubectl apply -f -",
		installCommand(u, false))
	require.Equal(t, "curl -fsSL --cacert gpucloud-ca.pem 'https://hub.example.test/api/v1/clusters/c-abcdefghij/install.yaml?token=abc' | kubectl apply -f -",
		installCommand(u, true))
}

func TestClusterStoreErrorsAre500(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	require.NoError(t, h.st.Close())

	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/clusters", ""},
		{http.MethodPost, "/api/v1/clusters", `{"name":"edge-2"}`},
		{http.MethodGet, "/api/v1/clusters/" + c.Cluster.ID, ""},
		{http.MethodDelete, "/api/v1/clusters/" + c.Cluster.ID, ""},
		{http.MethodGet, "/api/v1/clusters/" + c.Cluster.ID + "/install.yaml?token=" + c.Token, ""},
		{http.MethodGet, "/api/v1/events", ""},
	} {
		resp := h.do(t, tc.method, tc.path, tc.body)
		require.Equal(t, http.StatusInternalServerError, resp.StatusCode, tc.method+" "+tc.path)
		e := readAPIError(t, resp)
		require.Equal(t, codeInternal, e.Code)
		require.Contains(t, e.Error, resp.Header.Get(RequestIDHeader))
	}
	require.NotContains(t, h.logs.String(), c.Token)
}
