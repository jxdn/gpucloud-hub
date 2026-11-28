package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

func withMock(cfg *config.Config) { cfg.EnableMockRuntime = true }

// createInference posts body and expects 201.
func (h *testHub) createInference(t *testing.T, body string) api.InferenceEndpoint {
	t.Helper()
	resp := h.do(t, http.MethodPost, "/api/v1/inference", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create inference: %d %s", resp.StatusCode, readBody(t, resp))
	}
	return decode[api.InferenceEndpoint](t, resp)
}

// mockBody is a valid mock-runtime create request for clusterID.
func mockBody(clusterID, name string) string {
	return `{"clusterId":"` + clusterID + `","name":"` + name + `","runtime":"mock","model":"anything"}`
}

func TestListRuntimes(t *testing.T) {
	ids := func(rts []api.Runtime) []string {
		var out []string
		for _, rt := range rts {
			out = append(out, rt.ID)
		}
		return out
	}

	h := newTestHub(t)
	resp := h.do(t, http.MethodGet, "/api/v1/runtimes", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := decode[[]api.Runtime](t, resp)
	require.Equal(t, []string{api.RuntimeVLLM, api.RuntimeLlamaCPP}, ids(got), "mock hidden by default")
	require.Equal(t, desired.VLLMImage, got[0].Image)
	require.True(t, got[0].RequiresGPU)
	require.Equal(t, 1, got[0].DefaultGPUs)

	h = newTestHub(t, withMock, func(c *config.Config) { c.MockImage = "registry.test/mockllm:1" })
	resp = h.do(t, http.MethodGet, "/api/v1/runtimes", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got = decode[[]api.Runtime](t, resp)
	require.Equal(t, []string{api.RuntimeVLLM, api.RuntimeLlamaCPP, api.RuntimeMock}, ids(got))
	require.Equal(t, "registry.test/mockllm:1", got[2].Image, "HUB_MOCK_IMAGE")
}

func TestCreateInferenceDefaultsAndURL(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	resp := h.do(t, http.MethodPost, "/api/v1/inference", `{"clusterId":"`+c.Cluster.ID+`","name":"qwen-small","runtime":"llamacpp",
		"model":"Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf"}`)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	ep := decode[api.InferenceEndpoint](t, resp)

	require.True(t, ids.IsEndpointID(ep.ID))
	require.Equal(t, "/api/v1/inference/"+ep.ID, resp.Header.Get("Location"))
	require.Equal(t, "https://localhost:8443/ep/"+ep.ID+"/v1", ep.URL, "{HUB_PUBLIC_URL}/ep/{id}/v1")
	require.Equal(t, c.Cluster.ID, ep.ClusterID)
	require.Equal(t, "edge-1", ep.ClusterName)
	require.Equal(t, "qwen-small", ep.Name)
	require.Equal(t, api.RuntimeLlamaCPP, ep.Runtime)
	require.Equal(t, 0, ep.GPUs, "llamacpp default GPUs")
	require.Equal(t, 1, ep.Replicas, "default replicas")
	require.Empty(t, ep.CPU, "empty = runtime default at render time")
	require.Empty(t, ep.Memory)
	require.Equal(t, api.PhasePending, ep.Phase)
	require.Equal(t, store.MsgClusterNotConnected, ep.Message, "the agent never connected")
	require.False(t, ep.CreatedAt.IsZero())

	// vLLM defaults to one GPU; explicit values are kept.
	vllm := h.createInference(t, `{"clusterId":"`+c.Cluster.ID+`","name":"big","runtime":"vllm","model":"Qwen/Qwen2.5-1.5B-Instruct"}`)
	require.Equal(t, 1, vllm.GPUs)
	vllm2 := h.createInference(t, `{"clusterId":"`+c.Cluster.ID+`","name":"big2","runtime":"vllm","model":"Qwen/Qwen2.5-1.5B-Instruct",
		"gpus":2,"replicas":3,"cpu":"8","memory":"32Gi","extraArgs":["--max-model-len","8192"],"env":{"HF_HUB_OFFLINE":"1"}}`)
	require.Equal(t, 2, vllm2.GPUs)
	require.Equal(t, 3, vllm2.Replicas)
	require.Equal(t, "8", vllm2.CPU)
	require.Equal(t, "32Gi", vllm2.Memory)
	require.Equal(t, []string{"--max-model-len", "8192"}, vllm2.ExtraArgs)
	require.Equal(t, map[string]string{"HF_HUB_OFFLINE": "1"}, vllm2.Env)

	// Stored as returned, and the revision moved once per create.
	got, err := h.st.GetEndpoint(context.Background(), vllm2.ID)
	require.NoError(t, err)
	require.Equal(t, vllm2.Name, got.Name)
	rev, err := h.st.DesiredRevision(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.EqualValues(t, 4, rev, "1 + three creates")
}

func TestCreateInferenceOnConnectedClusterWaitsForAgent(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	require.NoError(t, h.st.SetClusterStatus(context.Background(), c.Cluster.ID, api.ClusterConnected))
	ep := h.createInference(t, mockBody(c.Cluster.ID, "echo"))
	require.Equal(t, store.MsgWaitingForAgent, ep.Message)
}

func TestCreateInferenceRecordsEvent(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	ep := h.createInference(t, mockBody(c.Cluster.ID, "echo"))

	evs := h.events(t, store.EventEndpointCreated)
	require.Len(t, evs, 1)
	require.Equal(t, c.Cluster.ID, evs[0].ClusterID)
	require.Equal(t, ep.ID, evs[0].EndpointID)
	require.Equal(t, store.UserActor(api.ProviderLocal, "admin"), evs[0].Actor)
	require.NotEmpty(t, evs[0].IP)
	require.Contains(t, evs[0].Message, `"echo"`)
}

func TestCreateInferenceValidationAggregated(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	resp := h.do(t, http.MethodPost, "/api/v1/inference", `{"clusterId":"`+c.Cluster.ID+`","name":"Bad_Name","runtime":"vllm",
		"model":"","gpus":0,"replicas":9,"cpu":"lots","env":{"1BAD":"x"}}`)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeValidation, e.Code)
	parts := strings.Split(e.Error, "; ")
	var fields []string
	for _, p := range parts {
		f, _, _ := strings.Cut(p, ": ")
		fields = append(fields, f)
	}
	require.Equal(t, []string{"name", "model", "gpus", "replicas", "cpu", "env"}, fields, e.Error)

	// Nothing stored, no event, no revision bump.
	list, err := h.st.ListEndpoints(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Empty(t, list)
	require.Empty(t, h.events(t, store.EventEndpointCreated))
}

func TestCreateInferenceValidationCases(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	for _, tt := range []struct{ name, body, field string }{
		{"mock hidden unless enabled", mockBody(c.Cluster.ID, "echo"), "runtime"},
		{"unknown runtime", `{"clusterId":"` + c.Cluster.ID + `","name":"a","runtime":"tgi","model":"m"}`, "runtime"},
		{"model starting with dash", `{"clusterId":"` + c.Cluster.ID + `","name":"a","runtime":"vllm","model":"--help"}`, "model"},
		{"llamacpp model format", `{"clusterId":"` + c.Cluster.ID + `","name":"a","runtime":"llamacpp","model":"Qwen/x"}`, "model"},
		{"missing cluster ID", `{"name":"a","runtime":"vllm","model":"m"}`, "clusterId"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := h.do(t, http.MethodPost, "/api/v1/inference", tt.body)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			e := readAPIError(t, resp)
			require.Equal(t, api.CodeValidation, e.Code)
			require.True(t, strings.HasPrefix(e.Error, tt.field+": "), e.Error)
		})
	}

	// Bodies that aren't a request object are 400 bad_request.
	resp := h.do(t, http.MethodPost, "/api/v1/inference", `[]`)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Equal(t, codeBadRequest, readAPIError(t, resp).Code)
}

func TestCreateInferenceUnknownCluster(t *testing.T) {
	h := newTestHub(t, withMock)
	missing := ids.NewClusterID()
	resp := h.do(t, http.MethodPost, "/api/v1/inference", mockBody(missing, "echo"))
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeNotFound, e.Code)
	require.Contains(t, e.Error, missing)
	require.Empty(t, h.events(t, store.EventEndpointCreated))
}

func TestCreateInferenceDuplicateName(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	other := h.createCluster(t, "edge-2")
	require.NoError(t, h.st.SetClusterStatus(context.Background(), c.Cluster.ID, api.ClusterConnected))
	first := h.createInference(t, mockBody(c.Cluster.ID, "echo"))

	resp := h.do(t, http.MethodPost, "/api/v1/inference", mockBody(c.Cluster.ID, "echo"))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeConflict, e.Code)
	require.Contains(t, e.Error, "already exists")

	// Same name in another cluster is fine.
	h.createInference(t, mockBody(other.Cluster.ID, "echo"))

	// Still 409 while the old one is being deleted.
	resp = h.do(t, http.MethodDelete, "/api/v1/inference/"+first.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	resp = h.do(t, http.MethodPost, "/api/v1/inference", mockBody(c.Cluster.ID, "echo"))
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	e = readAPIError(t, resp)
	require.Equal(t, api.CodeConflict, e.Code)
	require.Contains(t, e.Error, "still being deleted")

	// Free again once the agent has pruned it.
	require.NoError(t, h.st.HardDeleteEndpoint(context.Background(), first.ID))
	h.createInference(t, mockBody(c.Cluster.ID, "echo"))
	require.Len(t, h.events(t, store.EventEndpointCreated), 3)
}

func TestListAndGetInference(t *testing.T) {
	h := newTestHub(t, withMock)
	c1 := h.createCluster(t, "edge-1")
	c2 := h.createCluster(t, "edge-2")
	require.NoError(t, h.st.SetClusterStatus(context.Background(), c1.Cluster.ID, api.ClusterConnected))
	b := h.createInference(t, mockBody(c1.Cluster.ID, "b"))
	a := h.createInference(t, mockBody(c1.Cluster.ID, "a"))
	z := h.createInference(t, mockBody(c2.Cluster.ID, "z"))
	resp := h.do(t, http.MethodDelete, "/api/v1/inference/"+b.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	names := func(eps []api.InferenceEndpoint) []string {
		var out []string
		for _, e := range eps {
			require.Equal(t, "https://localhost:8443/ep/"+e.ID+"/v1", e.URL)
			out = append(out, e.Name)
		}
		return out
	}

	resp = h.do(t, http.MethodGet, "/api/v1/inference", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, []string{"a", "b", "z"}, names(decode[[]api.InferenceEndpoint](t, resp)), "by cluster name, then name")

	resp = h.do(t, http.MethodGet, "/api/v1/inference?clusterId="+c1.Cluster.ID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	list := decode[[]api.InferenceEndpoint](t, resp)
	require.Equal(t, []string{"a", "b"}, names(list), "deleting endpoints are listed")
	require.Equal(t, api.PhaseDeleting, list[1].Phase)

	resp = h.do(t, http.MethodGet, "/api/v1/inference?clusterId="+ids.NewClusterID(), "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "[]\n", readBody(t, resp), "unknown cluster: empty list, not null")

	resp = h.do(t, http.MethodGet, "/api/v1/inference/"+a.ID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got := decode[api.InferenceEndpoint](t, resp)
	require.Equal(t, a, got)

	resp = h.do(t, http.MethodGet, "/api/v1/inference/"+z.ID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp = h.do(t, http.MethodGet, "/api/v1/inference/ep-zzzzzzzzzz", "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)
}

func TestDeleteInference(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	require.NoError(t, h.st.SetClusterStatus(context.Background(), c.Cluster.ID, api.ClusterConnected))
	ep := h.createInference(t, mockBody(c.Cluster.ID, "echo"))
	revBefore, err := h.st.DesiredRevision(context.Background(), c.Cluster.ID)
	require.NoError(t, err)

	resp := h.do(t, http.MethodDelete, "/api/v1/inference/"+ep.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	got := decode[api.InferenceEndpoint](t, resp)
	require.Equal(t, ep.ID, got.ID)
	require.Equal(t, api.PhaseDeleting, got.Phase)
	require.Equal(t, ep.URL, got.URL)

	rev, err := h.st.DesiredRevision(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, revBefore+1, rev, "delete bumps the revision")

	// The row stays (phase Deleting) until the agent reports it pruned.
	resp = h.do(t, http.MethodGet, "/api/v1/inference/"+ep.ID, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, api.PhaseDeleting, decode[api.InferenceEndpoint](t, resp).Phase)

	evs := h.events(t, store.EventEndpointDeleteRequested)
	require.Len(t, evs, 1)
	require.Equal(t, ep.ID, evs[0].EndpointID)
	require.Equal(t, c.Cluster.ID, evs[0].ClusterID)
	require.Equal(t, store.UserActor(api.ProviderLocal, "admin"), evs[0].Actor)
	require.NotEmpty(t, evs[0].IP)
	require.Empty(t, h.events(t, store.EventEndpointDeleted), "deleted only once pruned")

	// Again: same answer, nothing new.
	resp = h.do(t, http.MethodDelete, "/api/v1/inference/"+ep.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Equal(t, api.PhaseDeleting, decode[api.InferenceEndpoint](t, resp).Phase)
	rev2, err := h.st.DesiredRevision(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, rev, rev2)
	require.Len(t, h.events(t, store.EventEndpointDeleteRequested), 1)

	resp = h.do(t, http.MethodDelete, "/api/v1/inference/ep-zzzzzzzzzz", "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)
}

// On a cluster that never connected nothing was deployed: the row goes at once.
func TestDeleteInferenceNeverConnectedCluster(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	ep := h.createInference(t, mockBody(c.Cluster.ID, "echo"))

	resp := h.do(t, http.MethodDelete, "/api/v1/inference/"+ep.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	require.Equal(t, api.PhaseDeleting, decode[api.InferenceEndpoint](t, resp).Phase)

	resp = h.do(t, http.MethodGet, "/api/v1/inference/"+ep.ID, "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Len(t, h.events(t, store.EventEndpointDeleteRequested), 1)
	evs := h.events(t, store.EventEndpointDeleted)
	require.Len(t, evs, 1)
	require.Equal(t, ep.ID, evs[0].EndpointID)
	require.Equal(t, store.UserActor(api.ProviderLocal, "admin"), evs[0].Actor)

	// The name is free right away.
	h.createInference(t, mockBody(c.Cluster.ID, "echo"))
}

// Operators deploy and delete; viewers only read (doc 10 §2). The matrix
// test covers every route; this checks a real create and delete as operator.
func TestInferenceRoles(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")
	op := h.newToken(t, h.addUser(t, "olive", api.RoleOperator).ID, "t")
	vw := h.newToken(t, h.addUser(t, "victor", api.RoleViewer).ID, "t")

	resp := h.send(t, http.MethodPost, "/api/v1/inference", mockBody(c.Cluster.ID, "echo"), "Authorization", "Bearer "+vw)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)

	resp = h.send(t, http.MethodPost, "/api/v1/inference", mockBody(c.Cluster.ID, "echo"), "Authorization", "Bearer "+op)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	ep := decode[api.InferenceEndpoint](t, resp)
	require.Equal(t, store.UserActor(api.ProviderLocal, "olive"), h.events(t, store.EventEndpointCreated)[0].Actor)

	resp = h.send(t, http.MethodGet, "/api/v1/inference/"+ep.ID, "", "Authorization", "Bearer "+vw)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp = h.send(t, http.MethodDelete, "/api/v1/inference/"+ep.ID, "", "Authorization", "Bearer "+vw)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp = h.send(t, http.MethodDelete, "/api/v1/inference/"+ep.ID, "", "Authorization", "Bearer "+op)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
}
