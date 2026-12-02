package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"
)

// fakeKubeAPI is a stub agent /k8s/ serving nodes, pods (paged by limit and
// continue), namespaces and node metrics. status maps a path to a failure
// answered as a Kubernetes Status.
type fakeKubeAPI struct {
	nodes, metrics, namespaces []string // raw JSON items
	pods                       []string
	status                     map[string]int

	mu   sync.Mutex
	reqs []recordedRequest
}

func (f *fakeKubeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, recordedRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone()})
	f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/k8s")
	if code := f.status[path]; code != 0 {
		writeK8sStatus(w, code, http.StatusText(code), fmt.Sprintf("%s is %d in the test", path, code))
		return
	}
	var items []string
	switch {
	case path == "/api/v1/nodes":
		items = f.nodes
	case path == "/apis/metrics.k8s.io/v1beta1/nodes":
		if f.metrics == nil {
			writeK8sStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
			return
		}
		items = f.metrics
	case path == "/api/v1/namespaces":
		items = f.namespaces
	case path == "/api/v1/pods":
		items = f.pods
	case strings.HasPrefix(path, "/api/v1/namespaces/") && strings.HasSuffix(path, "/pods"):
		ns := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/namespaces/"), "/pods")
		for _, p := range f.pods {
			if strings.Contains(p, `"namespace":"`+ns+`"`) {
				items = append(items, p)
			}
		}
	default:
		writeK8sStatus(w, http.StatusNotFound, "NotFound", "no "+path)
		return
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("continue"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	end, next := len(items), ""
	if limit > 0 && start+limit < len(items) {
		end, next = start+limit, strconv.Itoa(start+limit)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"kind":"List","metadata":{"continue":%q},"items":[%s]}`, next, strings.Join(items[start:end], ","))
}

func (f *fakeKubeAPI) requests() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.reqs...)
}

func kubeNodeJSON(name string, ready, unschedulable bool, capCPU, capMem, allocCPU, allocMem string, gpus int, product string) string {
	cap := fmt.Sprintf(`{"cpu":%q,"memory":%q`, capCPU, capMem)
	alloc := fmt.Sprintf(`{"cpu":%q,"memory":%q`, allocCPU, allocMem)
	if gpus > 0 {
		cap += fmt.Sprintf(`,"nvidia.com/gpu":"%d"`, gpus)
		alloc += fmt.Sprintf(`,"nvidia.com/gpu":"%d"`, gpus)
	}
	status := "False"
	if ready {
		status = "True"
	}
	labels := `{}`
	if product != "" {
		labels = fmt.Sprintf(`{"nvidia.com/gpu.product":%q}`, product)
	}
	return fmt.Sprintf(`{"metadata":{"name":%q,"labels":%s,"annotations":{"secret":"node-annotation"}},"spec":{"unschedulable":%t},`+
		`"status":{"capacity":%s},"allocatable":%s},"conditions":[{"type":"MemoryPressure","status":"False"},{"type":"Ready","status":%q}],`+
		`"images":[{"names":["x"]}]}}`, name, labels, unschedulable, cap, alloc, status)
}

func metricsJSON(name, cpu, mem string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q},"usage":{"cpu":%q,"memory":%q}}`, name, cpu, mem)
}

// The pods of the tests. Env and annotations hold "SECRET", which must never
// reach a response.
var (
	// gpu-1: an init container bigger than the app (cpu 2 > 500m).
	podTrain = `{"metadata":{"namespace":"team-a","name":"train-0","creationTimestamp":"2026-12-02T08:00:00Z",` +
		`"labels":{"hub.local/pod-id":"pod-abc"},"annotations":{"token":"SECRET"},` +
		`"ownerReferences":[{"kind":"Node","controller":false},{"kind":"StatefulSet","controller":true}]},` +
		`"spec":{"nodeName":"gpu-1","initContainers":[{"name":"init","resources":{"requests":{"cpu":"2"}}}],` +
		`"containers":[{"name":"main","env":[{"name":"KEY","value":"SECRET"}],"resources":{"requests":{"cpu":"500m","memory":"1Gi","nvidia.com/gpu":"2"},"limits":{"nvidia.com/gpu":"2"}}}]},` +
		`"status":{"phase":"Running","containerStatuses":[{"ready":true,"restartCount":3,"state":{"running":{}}}]}}`
	// gpu-1: limits only; a sidecar (restartable init) container and overhead.
	// cpu = 100m sidecar + 1 app + 50m overhead; memory = 256Mi + 512Mi.
	podServe = `{"metadata":{"namespace":"hub-workloads","name":"llm-7d9","creationTimestamp":"2026-12-02T09:00:00Z",` +
		`"labels":{"hub.local/endpoint-id":"ep-123"},"ownerReferences":[{"kind":"ReplicaSet","controller":true}]},` +
		`"spec":{"nodeName":"gpu-1","initContainers":[{"name":"proxy","restartPolicy":"Always","resources":{"requests":{"cpu":"100m","memory":"256Mi"}}}],` +
		`"containers":[{"name":"vllm","resources":{"limits":{"cpu":"1","memory":"512Mi","nvidia.com/gpu":"1"}}},{"name":"log"}],` +
		`"overhead":{"cpu":"50m"}},` +
		`"status":{"phase":"Running","containerStatuses":[{"ready":true,"restartCount":0,"state":{}},` +
		`{"ready":false,"restartCount":5,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}}`
	podSmall = `{"metadata":{"namespace":"default","name":"web","creationTimestamp":"2026-12-01T00:00:00Z","deletionTimestamp":"2026-12-02T10:00:00Z"},` +
		`"spec":{"nodeName":"cpu-1","containers":[{"name":"web","resources":{"requests":{"memory":"512Mi","cpu":"bad"}}}]},` +
		`"status":{"phase":"Running"}}`
	podPending = `{"metadata":{"namespace":"team-a","name":"waiting","creationTimestamp":"2026-12-02T10:00:00Z"},` +
		`"spec":{"containers":[{"name":"x","resources":{"requests":{"nvidia.com/gpu":"8"}}}]},"status":{"phase":"Pending"}}`
	podDone = `{"metadata":{"namespace":"team-a","name":"job-done","creationTimestamp":"2026-12-02T07:00:00Z"},` +
		`"spec":{"nodeName":"gpu-1","containers":[{"name":"x","resources":{"requests":{"cpu":"4","nvidia.com/gpu":"4"}}}]},` +
		`"status":{"phase":"Succeeded","containerStatuses":[{"ready":false,"state":{"terminated":{"reason":"Completed"}}}]}}`
)

func newFakeKubeAPI() *fakeKubeAPI {
	return &fakeKubeAPI{
		nodes: []string{
			kubeNodeJSON("gpu-1", true, false, "8", "32Gi", "7500m", "30Gi", 4, "NVIDIA-A100-SXM4-80GB"),
			kubeNodeJSON("cpu-1", false, true, "4", "16Gi", "4", "15Gi", 0, ""),
		},
		metrics:    []string{metricsJSON("gpu-1", "1500m", "8Gi"), metricsJSON("cpu-1", "250000000n", "1Gi")},
		namespaces: []string{`{"metadata":{"name":"default"}}`, `{"metadata":{"name":"empty"}}`, `{"metadata":{"name":"team-a"}}`},
		pods:       []string{podTrain, podServe, podSmall, podPending, podDone},
		status:     map[string]int{},
	}
}

func getClusterView(t *testing.T, h *testHub, path, token string, v any) *http.Response {
	t.Helper()
	resp := h.send(t, http.MethodGet, path, "", "Authorization", "Bearer "+token)
	if v != nil && resp.StatusCode == http.StatusOK {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(v))
	}
	return resp
}

const gib = int64(1) << 30
const mib = int64(1) << 20

func TestClusterResources(t *testing.T) {
	h := newTestHub(t)
	kube := newFakeKubeAPI()
	id := h.connectedCluster(t, "edge-1", kube)

	var got api.ClusterResources
	resp := getClusterView(t, h, "/api/v1/clusters/"+id+"/resources", h.adminToken, &got)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	gpu := api.NodeResources{
		Name: "gpu-1", Ready: true, GPUProduct: "NVIDIA-A100-SXM4-80GB",
		ResourceTotals: api.ResourceTotals{
			CPUCapacityMilli: 8000, CPUAllocatableMilli: 7500, CPURequestedMilli: 2000 + 1150, CPUUsageMilli: ptr(int64(1500)),
			MemoryCapacityBytes: 32 * gib, MemoryAllocatableBytes: 30 * gib, MemoryRequestedBytes: gib + 768*mib, MemoryUsageBytes: ptr(8 * gib),
			GPUCapacity: 4, GPUAllocatable: 4, GPURequested: 3, PodCount: 2,
		},
	}
	cpu := api.NodeResources{
		Name: "cpu-1", Ready: false, Unschedulable: true,
		ResourceTotals: api.ResourceTotals{
			CPUCapacityMilli: 4000, CPUAllocatableMilli: 4000, CPURequestedMilli: 0, CPUUsageMilli: ptr(int64(250)),
			MemoryCapacityBytes: 16 * gib, MemoryAllocatableBytes: 15 * gib, MemoryRequestedBytes: 512 * mib, MemoryUsageBytes: ptr(gib),
			PodCount: 1,
		},
	}
	require.Equal(t, []api.NodeResources{cpu, gpu}, got.Nodes, "sorted by name; pending and finished pods not counted")
	require.Equal(t, api.ResourceTotals{
		CPUCapacityMilli: 12000, CPUAllocatableMilli: 11500, CPURequestedMilli: 3150, CPUUsageMilli: ptr(int64(1750)),
		MemoryCapacityBytes: 48 * gib, MemoryAllocatableBytes: 45 * gib, MemoryRequestedBytes: gib + 1280*mib, MemoryUsageBytes: ptr(9 * gib),
		GPUCapacity: 4, GPUAllocatable: 4, GPURequested: 3, PodCount: 3,
	}, got.Totals)
	require.True(t, got.MetricsAvailable)
	require.Empty(t, got.MetricsMessage)

	// As the caller, like /k8s; finished pods filtered by the cluster too.
	for _, r := range kube.requests() {
		require.Equal(t, "hub:local:admin", r.Header.Get(api.HeaderIdentityUser), r.Path)
		require.Equal(t, "hub:admins", r.Header.Get(api.HeaderIdentityGroup), r.Path)
		require.Empty(t, r.Header.Get("Authorization"), r.Path)
		require.Contains(t, r.Query, "limit=500", r.Path)
		if r.Path == "/k8s/api/v1/pods" {
			require.Contains(t, r.Query, "fieldSelector=status.phase%21%3DSucceeded%2Cstatus.phase%21%3DFailed")
		}
	}
	require.NotContains(t, h.logs.String(), h.adminToken)
}

func TestClusterResourcesWithoutMetrics(t *testing.T) {
	for name, tt := range map[string]struct {
		metrics []string
		status  int
		msg     string
	}{
		"not installed": {msg: "install metrics-server"},
		"denied":        {metrics: []string{}, status: http.StatusForbidden, msg: "not allowed to read metrics.k8s.io"},
		"unavailable":   {metrics: []string{}, status: http.StatusServiceUnavailable, msg: "metrics.k8s.io: "},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHub(t)
			kube := newFakeKubeAPI()
			kube.metrics = tt.metrics
			if tt.status != 0 {
				kube.status["/apis/metrics.k8s.io/v1beta1/nodes"] = tt.status
			}
			id := h.connectedCluster(t, "edge-1", kube)
			var got api.ClusterResources
			resp := getClusterView(t, h, "/api/v1/clusters/"+id+"/resources", h.adminToken, &got)
			require.Equal(t, http.StatusOK, resp.StatusCode, "metrics are optional")
			require.False(t, got.MetricsAvailable)
			require.Contains(t, got.MetricsMessage, tt.msg)
			require.Nil(t, got.Totals.CPUUsageMilli)
			require.Nil(t, got.Totals.MemoryUsageBytes)
			for _, n := range got.Nodes {
				require.Nil(t, n.CPUUsageMilli, n.Name)
			}
			require.Equal(t, 3150, int(got.Totals.CPURequestedMilli))
		})
	}

	// One node without metrics: its usage and the totals' are nil.
	h := newTestHub(t)
	kube := newFakeKubeAPI()
	kube.metrics = kube.metrics[:1]
	id := h.connectedCluster(t, "edge-1", kube)
	var got api.ClusterResources
	require.Equal(t, http.StatusOK, getClusterView(t, h, "/api/v1/clusters/"+id+"/resources", h.adminToken, &got).StatusCode)
	require.True(t, got.MetricsAvailable)
	require.Nil(t, got.Nodes[0].CPUUsageMilli, "cpu-1 has no metrics")
	require.Equal(t, ptr(int64(1500)), got.Nodes[1].CPUUsageMilli)
	require.Nil(t, got.Totals.CPUUsageMilli)
}

func TestClusterWorkloads(t *testing.T) {
	h := newTestHub(t)
	kube := newFakeKubeAPI()
	id := h.connectedCluster(t, "edge-1", kube)

	resp := h.send(t, http.MethodGet, "/api/v1/clusters/"+id+"/workloads", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "SECRET", "no env or annotations")
	var got api.ClusterPodList
	require.NoError(t, json.Unmarshal(raw, &got))

	require.Equal(t, []string{"default", "empty", "hub-workloads", "team-a"}, got.Namespaces, "listed and seen")
	require.False(t, got.Truncated)
	var names []string
	for _, p := range got.Pods {
		names = append(names, p.Namespace+"/"+p.Name)
	}
	require.Equal(t, []string{"default/web", "hub-workloads/llm-7d9", "team-a/job-done", "team-a/train-0", "team-a/waiting"}, names)

	byName := map[string]api.ClusterPod{}
	for _, p := range got.Pods {
		byName[p.Name] = p
	}
	train := byName["train-0"]
	require.Equal(t, "Running", train.Phase)
	require.Equal(t, "1/1", train.Ready)
	require.Equal(t, 3, train.Restarts)
	require.Equal(t, "gpu-1", train.Node)
	require.Equal(t, "2026-12-02T08:00:00Z", train.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
	require.Equal(t, int64(2000), train.CPURequestMilli)
	require.Equal(t, gib, train.MemoryRequestBytes)
	require.Equal(t, 2, train.GPURequest)
	require.Equal(t, "StatefulSet", train.OwnerKind)
	require.Equal(t, "pod-abc", train.HubPodID)
	require.Empty(t, train.Reason)

	serve := byName["llm-7d9"]
	require.Equal(t, "1/2", serve.Ready)
	require.Equal(t, 5, serve.Restarts)
	require.Equal(t, "CrashLoopBackOff", serve.Reason)
	require.Equal(t, "ep-123", serve.HubEndpointID)
	require.Equal(t, "ReplicaSet", serve.OwnerKind)
	require.Equal(t, int64(1150), serve.CPURequestMilli)
	require.Equal(t, 1, serve.GPURequest)

	require.Equal(t, "Terminating", byName["web"].Reason)
	require.Equal(t, "0/1", byName["web"].Ready)
	require.Equal(t, "Completed", byName["job-done"].Reason)
	require.Empty(t, byName["waiting"].Node)
	require.Equal(t, 8, byName["waiting"].GPURequest)

	// The namespace filter reads only that namespace.
	got = api.ClusterPodList{}
	require.Equal(t, http.StatusOK, getClusterView(t, h, "/api/v1/clusters/"+id+"/workloads?namespace=team-a", h.adminToken, &got).StatusCode)
	require.Len(t, got.Pods, 3)
	for _, p := range got.Pods {
		require.Equal(t, "team-a", p.Namespace)
	}
	var paths []string
	for _, r := range kube.requests() {
		paths = append(paths, r.Path)
	}
	require.Contains(t, paths, "/k8s/api/v1/namespaces/team-a/pods")

	// Namespaces the caller may not list: those seen, plus the filter.
	kube.status["/api/v1/namespaces"] = http.StatusForbidden
	got = api.ClusterPodList{}
	require.Equal(t, http.StatusOK, getClusterView(t, h, "/api/v1/clusters/"+id+"/workloads?namespace=nothing-here", h.adminToken, &got).StatusCode)
	require.Equal(t, []string{"nothing-here"}, got.Namespaces)
	require.Empty(t, got.Pods)
	require.NotNil(t, got.Pods, "[] not null")

	// A namespace that is not a DNS label is refused before the cluster is asked.
	n := len(kube.requests())
	for _, bad := range []string{"Team-A", "a_b", "-a", "a/../b", strings.Repeat("a", 64), "a%2Fb"} {
		resp := h.send(t, http.MethodGet, "/api/v1/clusters/"+id+"/workloads?namespace="+bad, "", "Authorization", "Bearer "+h.adminToken)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, bad)
		require.Equal(t, api.CodeValidation, readAPIError(t, resp).Code, bad)
	}
	require.Len(t, kube.requests(), n)
}

func TestClusterWorkloadsTruncated(t *testing.T) {
	h := newTestHub(t)
	kube := newFakeKubeAPI()
	kube.pods = nil
	for i := range api.MaxClusterPods + 1 {
		kube.pods = append(kube.pods, fmt.Sprintf(`{"metadata":{"namespace":"ns","name":"p-%05d"},"spec":{},"status":{"phase":"Running"}}`, i))
	}
	id := h.connectedCluster(t, "edge-1", kube)
	var got api.ClusterPodList
	require.Equal(t, http.StatusOK, getClusterView(t, h, "/api/v1/clusters/"+id+"/workloads", h.adminToken, &got).StatusCode)
	require.True(t, got.Truncated)
	require.Len(t, got.Pods, api.MaxClusterPods)
	pages := 0
	for _, r := range kube.requests() {
		if r.Path == "/k8s/api/v1/pods" {
			pages++
		}
	}
	require.Equal(t, api.MaxClusterPods/clusterViewPageSize, pages, "stops paging at the cap")
}

func TestClusterViewAccess(t *testing.T) {
	h := newTestHub(t)
	kube := newFakeKubeAPI()
	id := h.connectedCluster(t, "edge-1", kube)

	// Viewers and users: 403 before the cluster is asked.
	for _, role := range []api.Role{api.RoleViewer, api.RoleUser} {
		u := h.addUser(t, "u-"+string(role), role)
		tok := h.newToken(t, u.ID, "t")
		for _, p := range []string{"/resources", "/workloads"} {
			resp := getClusterView(t, h, "/api/v1/clusters/"+id+p, tok, nil)
			require.Equal(t, http.StatusForbidden, resp.StatusCode, role)
		}
	}
	require.Empty(t, kube.requests())

	// An operator calls as hub:operators; the cluster's 403 comes back as 403
	// with its message.
	op := h.addUser(t, "op", api.RoleOperator)
	opTok := h.newToken(t, op.ID, "t")
	kube.status["/api/v1/nodes"] = http.StatusForbidden
	resp := getClusterView(t, h, "/api/v1/clusters/"+id+"/resources", opTok, nil)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodeForbidden, e.Code)
	require.Contains(t, e.Error, "/api/v1/nodes is 403 in the test")
	last := kube.requests()[len(kube.requests())-1]
	require.Equal(t, "hub:local:op", last.Header.Get(api.HeaderIdentityUser))
	require.Equal(t, "hub:operators", last.Header.Get(api.HeaderIdentityGroup))

	var got api.ClusterPodList
	require.Equal(t, http.StatusOK, getClusterView(t, h, "/api/v1/clusters/"+id+"/workloads?namespace=hub-workloads", opTok, &got).StatusCode)
	require.Len(t, got.Pods, 1)

	// Other cluster failures are 502.
	kube.status["/api/v1/pods"] = http.StatusInternalServerError
	resp = getClusterView(t, h, "/api/v1/clusters/"+id+"/workloads", h.adminToken, nil)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Contains(t, readAPIError(t, resp).Error, "is 500 in the test")
}

func TestClusterViewClusterStates(t *testing.T) {
	h := newTestHub(t)
	for _, p := range []string{"/resources", "/workloads"} {
		resp := getClusterView(t, h, "/api/v1/clusters/c-missing"+p, h.adminToken, nil)
		require.Equal(t, http.StatusNotFound, resp.StatusCode, p)
	}
	c := h.createCluster(t, "edge-1")
	for _, p := range []string{"/resources", "/workloads"} {
		resp := getClusterView(t, h, "/api/v1/clusters/"+c.Cluster.ID+p, h.adminToken, nil)
		require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, p)
		require.Equal(t, api.CodeClusterNotConnected, readAPIError(t, resp).Code, p)
	}
}
