package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Cluster view (CV-1): GET /clusters/{id}/resources and /workloads read the
// cluster's API through the tunnel as the caller, with the same identity as
// /k8s (kubeUser, the role's group), and summarise it. The cluster's RBAC
// decides what an operator may see.
const (
	clusterViewTimeout        = 10 * time.Second
	clusterViewMetricsTimeout = 5 * time.Second // within clusterViewTimeout: metrics are optional
	clusterViewPageSize       = 500
	clusterViewPageBytes      = 32 << 20 // one list page
	clusterViewMaxNodes       = 5000
	clusterViewMaxPods        = 50000 // pods summed by /resources
	clusterViewMaxNamespaces  = 5000

	labelGPUProduct = "nvidia.com/gpu.product"
)

// namespaceRe is an RFC 1123 label, what Kubernetes allows as a namespace.
var namespaceRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// kubeClient makes Kubernetes API calls through a cluster's tunnel as one
// identity.
type kubeClient struct {
	http        *http.Client
	user, group string
}

// get decodes the answer to GET path?q into v. A non-200 answer is a
// *podUpstreamError carrying the Kubernetes message.
func (c *kubeClient) get(ctx context.Context, path string, q url.Values, v any) error {
	u := url.URL{Scheme: "http", Host: "agent", Path: k8sPrefix + path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	setHubIdentity(req.Header, c.user, c.group)
	resp, err := c.http.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err // without the URL and its query
		}
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return readUpstreamError(resp)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, clusterViewPageBytes)).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return fmt.Errorf("the answer to %s is over %d MiB", path, clusterViewPageBytes>>20)
		}
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// kubeList is a Kubernetes list answer.
type kubeList[T any] struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []T `json:"items"`
}

// listAll reads a list in pages of clusterViewPageSize, at most max items;
// truncated reports that there were more.
func listAll[T any](ctx context.Context, c *kubeClient, path string, q url.Values, maxItems int) (items []T, truncated bool, err error) {
	q = maps.Clone(q)
	if q == nil {
		q = url.Values{}
	}
	q.Set("limit", strconv.Itoa(clusterViewPageSize))
	for {
		var page kubeList[T]
		if err := c.get(ctx, path, q, &page); err != nil {
			return nil, false, err
		}
		items = append(items, page.Items...)
		if len(items) > maxItems {
			return items[:maxItems], true, nil
		}
		if page.Metadata.Continue == "" {
			return items, false, nil
		}
		if len(items) == maxItems {
			return items, true, nil
		}
		q.Set("continue", page.Metadata.Continue)
	}
}

// The parts of core/v1 objects the cluster view reads. Env, annotations,
// volumes and the rest are never decoded, so they can't leak.
type (
	kubeResources map[string]string

	kubeNode struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			Unschedulable bool `json:"unschedulable"`
		} `json:"spec"`
		Status struct {
			Capacity    kubeResources `json:"capacity"`
			Allocatable kubeResources `json:"allocatable"`
			Conditions  []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	}

	kubeContainer struct {
		RestartPolicy string `json:"restartPolicy"`
		Resources     struct {
			Requests kubeResources `json:"requests"`
			Limits   kubeResources `json:"limits"`
		} `json:"resources"`
	}

	kubePod struct {
		Metadata struct {
			Namespace         string            `json:"namespace"`
			Name              string            `json:"name"`
			Labels            map[string]string `json:"labels"`
			CreationTimestamp time.Time         `json:"creationTimestamp"`
			DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
			OwnerReferences   []struct {
				Kind       string `json:"kind"`
				Controller bool   `json:"controller"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Spec struct {
			NodeName       string          `json:"nodeName"`
			InitContainers []kubeContainer `json:"initContainers"`
			Containers     []kubeContainer `json:"containers"`
			Overhead       kubeResources   `json:"overhead"`
		} `json:"spec"`
		Status struct {
			Phase             string `json:"phase"`
			Reason            string `json:"reason"`
			ContainerStatuses []struct {
				Ready        bool `json:"ready"`
				RestartCount int  `json:"restartCount"`
				State        struct {
					Waiting *struct {
						Reason string `json:"reason"`
					} `json:"waiting"`
					Terminated *struct {
						Reason string `json:"reason"`
					} `json:"terminated"`
				} `json:"state"`
			} `json:"containerStatuses"`
		} `json:"status"`
	}

	kubeNodeMetrics struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Usage kubeResources `json:"usage"`
	}
)

// quantity units.
func milli(q resource.Quantity) int64 { return q.MilliValue() }
func whole(q resource.Quantity) int64 { return q.Value() }

// amount is r[name] in unit; 0 when missing, malformed or negative.
func (r kubeResources) amount(name string, unit func(resource.Quantity) int64) int64 {
	v, ok := r[name]
	if !ok {
		return 0
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return 0
	}
	return max(unit(q), 0)
}

// request is a container's request for name, or its limit when no request
// is set (as Kubernetes defaults it).
func (c *kubeContainer) request(name string, unit func(resource.Quantity) int64) int64 {
	if _, ok := c.Resources.Requests[name]; ok {
		return c.Resources.Requests.amount(name, unit)
	}
	return c.Resources.Limits.amount(name, unit)
}

// request is the pod's effective request for name, as the scheduler counts
// it: the larger of the biggest init container (with the restartable init
// containers before it) and the app containers plus every restartable init
// container, plus the pod overhead.
func (p *kubePod) request(name string, unit func(resource.Quantity) int64) int64 {
	var initMax, sidecars int64
	for i := range p.Spec.InitContainers {
		c := &p.Spec.InitContainers[i]
		r := c.request(name, unit)
		if c.RestartPolicy == "Always" {
			sidecars += r
			initMax = max(initMax, sidecars)
			continue
		}
		initMax = max(initMax, r+sidecars)
	}
	app := sidecars
	for i := range p.Spec.Containers {
		app += p.Spec.Containers[i].request(name, unit)
	}
	return max(initMax, app) + p.Spec.Overhead.amount(name, unit)
}

func (p *kubePod) terminated() bool {
	return p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed"
}

// clusterKube resolves {id} to a kube client as the caller: 404 for an
// unknown cluster, 503 cluster_not_connected without a tunnel.
func (s *Server) clusterKube(w http.ResponseWriter, r *http.Request) (*kubeClient, string, bool) {
	id := chi.URLParam(r, "id")
	if _, err := s.store.GetCluster(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
		return nil, "", false
	} else if err != nil {
		s.internalError(w, r, err)
		return nil, "", false
	}
	tr, ok := s.tunnels.Transport(id)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, api.CodeClusterNotConnected,
			fmt.Sprintf("cluster %q is not connected: its agent has no tunnel to the hub", id))
		return nil, "", false
	}
	p := auth.PrincipalFrom(r.Context())
	return &kubeClient{http: &http.Client{Transport: tr}, user: kubeUser(p), group: api.KubeGroupForRole(p.Role)}, id, true
}

// clusterViewError answers a failed cluster read: the cluster's 403 as 403
// with its message, anything else as 502.
func (s *Server) clusterViewError(w http.ResponseWriter, r *http.Request, id string, err error) {
	var up *podUpstreamError
	if errors.As(err, &up) && up.status == http.StatusForbidden {
		writeError(w, http.StatusForbidden, api.CodeForbidden, fmt.Sprintf("cluster %q denied it: %s", id, up.message))
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("no answer within %s", clusterViewTimeout)
	}
	s.log.WarnContext(r.Context(), "cluster view: reading the cluster failed",
		slog.String("request_id", RequestID(r.Context())), slog.String("cluster_id", id), slog.Any("error", err))
	writeError(w, http.StatusBadGateway, codeBadGateway, fmt.Sprintf("cluster %q: %v", id, err))
}

// clusterResources is GET /clusters/{id}/resources.
func (s *Server) clusterResources(w http.ResponseWriter, r *http.Request) {
	kc, id, ok := s.clusterKube(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), clusterViewTimeout)
	defer cancel()

	nodes, more, err := listAll[kubeNode](ctx, kc, "/api/v1/nodes", nil, clusterViewMaxNodes)
	if err == nil && more {
		err = fmt.Errorf("more than %d nodes", clusterViewMaxNodes)
	}
	if err != nil {
		s.clusterViewError(w, r, id, err)
		return
	}
	pods, more, err := listAll[kubePod](ctx, kc, "/api/v1/pods",
		url.Values{"fieldSelector": {"status.phase!=Succeeded,status.phase!=Failed"}}, clusterViewMaxPods)
	if err == nil && more {
		err = fmt.Errorf("more than %d pods", clusterViewMaxPods)
	}
	if err != nil {
		s.clusterViewError(w, r, id, err)
		return
	}
	usage, metricsMsg := nodeMetrics(ctx, kc)
	writeJSON(w, http.StatusOK, summariseResources(nodes, pods, usage, metricsMsg))
}

// nodeMetrics reads metrics.k8s.io node usage by node name. Any failure
// returns nil and a short reason: metrics are optional.
func nodeMetrics(ctx context.Context, kc *kubeClient) (map[string]kubeResources, string) {
	ctx, cancel := context.WithTimeout(ctx, clusterViewMetricsTimeout)
	defer cancel()
	items, _, err := listAll[kubeNodeMetrics](ctx, kc, "/apis/metrics.k8s.io/v1beta1/nodes", nil, clusterViewMaxNodes)
	if err != nil {
		var up *podUpstreamError
		switch {
		case errors.As(err, &up) && up.status == http.StatusNotFound:
			return nil, "metrics.k8s.io is not served: install metrics-server for usage"
		case errors.As(err, &up) && up.status == http.StatusForbidden:
			return nil, "not allowed to read metrics.k8s.io: " + up.message
		case errors.As(err, &up):
			return nil, "metrics.k8s.io: " + up.message
		case errors.Is(err, context.DeadlineExceeded):
			return nil, fmt.Sprintf("metrics.k8s.io did not answer within %s", clusterViewMetricsTimeout)
		}
		return nil, "metrics.k8s.io: " + err.Error()
	}
	out := make(map[string]kubeResources, len(items))
	for _, m := range items {
		out[m.Metadata.Name] = m.Usage
	}
	return out, ""
}

// summariseResources builds ClusterResources. usage is nil when metrics are
// unavailable (metricsMsg says why).
func summariseResources(nodes []kubeNode, pods []kubePod, usage map[string]kubeResources, metricsMsg string) api.ClusterResources {
	out := api.ClusterResources{Nodes: make([]api.NodeResources, 0, len(nodes)), MetricsAvailable: usage != nil, MetricsMessage: metricsMsg}
	byName := make(map[string]*api.ResourceTotals, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		nr := api.NodeResources{
			Name:          n.Metadata.Name,
			Unschedulable: n.Spec.Unschedulable,
			ResourceTotals: api.ResourceTotals{
				CPUCapacityMilli:       n.Status.Capacity.amount("cpu", milli),
				CPUAllocatableMilli:    n.Status.Allocatable.amount("cpu", milli),
				MemoryCapacityBytes:    n.Status.Capacity.amount("memory", whole),
				MemoryAllocatableBytes: n.Status.Allocatable.amount("memory", whole),
				GPUCapacity:            int(n.Status.Capacity.amount(desired.GPUResource, whole)),
				GPUAllocatable:         int(n.Status.Allocatable.amount(desired.GPUResource, whole)),
			},
		}
		for _, c := range n.Status.Conditions {
			if c.Type == "Ready" {
				nr.Ready = c.Status == "True"
			}
		}
		if nr.GPUCapacity > 0 {
			nr.GPUProduct = n.Metadata.Labels[labelGPUProduct]
		}
		if u, ok := usage[nr.Name]; ok {
			cpu, mem := u.amount("cpu", milli), u.amount("memory", whole)
			nr.CPUUsageMilli, nr.MemoryUsageBytes = &cpu, &mem
		}
		out.Nodes = append(out.Nodes, nr)
	}
	slices.SortFunc(out.Nodes, func(a, b api.NodeResources) int { return cmp.Compare(a.Name, b.Name) })
	for i := range out.Nodes {
		byName[out.Nodes[i].Name] = &out.Nodes[i].ResourceTotals
	}
	for i := range pods {
		p := &pods[i]
		t := byName[p.Spec.NodeName]
		if t == nil || p.terminated() {
			continue // not scheduled, or on a node we don't know
		}
		t.PodCount++
		t.CPURequestedMilli += p.request("cpu", milli)
		t.MemoryRequestedBytes += p.request("memory", whole)
		t.GPURequested += int(p.request(desired.GPUResource, whole))
	}

	tot := &out.Totals
	var cpuUse, memUse int64
	allUsage := len(out.Nodes) > 0
	for i := range out.Nodes {
		n := &out.Nodes[i].ResourceTotals
		tot.CPUCapacityMilli += n.CPUCapacityMilli
		tot.CPUAllocatableMilli += n.CPUAllocatableMilli
		tot.CPURequestedMilli += n.CPURequestedMilli
		tot.MemoryCapacityBytes += n.MemoryCapacityBytes
		tot.MemoryAllocatableBytes += n.MemoryAllocatableBytes
		tot.MemoryRequestedBytes += n.MemoryRequestedBytes
		tot.GPUCapacity += n.GPUCapacity
		tot.GPUAllocatable += n.GPUAllocatable
		tot.GPURequested += n.GPURequested
		tot.PodCount += n.PodCount
		if n.CPUUsageMilli == nil || n.MemoryUsageBytes == nil {
			allUsage = false
			continue
		}
		cpuUse += *n.CPUUsageMilli
		memUse += *n.MemoryUsageBytes
	}
	if allUsage {
		tot.CPUUsageMilli, tot.MemoryUsageBytes = &cpuUse, &memUse
	}
	return out
}

// clusterWorkloads is GET /clusters/{id}/workloads[?namespace=].
func (s *Server) clusterWorkloads(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("namespace")
	if ns != "" && !namespaceRe.MatchString(ns) {
		writeError(w, http.StatusBadRequest, api.CodeValidation,
			"namespace must be a Kubernetes namespace name: 1-63 lowercase letters, digits or '-'")
		return
	}
	kc, id, ok := s.clusterKube(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), clusterViewTimeout)
	defer cancel()

	path := "/api/v1/pods"
	if ns != "" {
		path = "/api/v1/namespaces/" + ns + "/pods"
	}
	pods, truncated, err := listAll[kubePod](ctx, kc, path, nil, api.MaxClusterPods)
	if err != nil {
		s.clusterViewError(w, r, id, err)
		return
	}
	out := api.ClusterPodList{Pods: make([]api.ClusterPod, 0, len(pods)), Truncated: truncated}
	seen := map[string]bool{}
	if ns != "" {
		seen[ns] = true
	}
	for i := range pods {
		out.Pods = append(out.Pods, clusterPod(&pods[i]))
		seen[pods[i].Metadata.Namespace] = true
	}
	// Every namespace for the filter when the caller may list them;
	// otherwise those seen.
	if nss, _, err := listAll[struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}](ctx, kc, "/api/v1/namespaces", nil, clusterViewMaxNamespaces); err == nil {
		for _, n := range nss {
			seen[n.Metadata.Name] = true
		}
	}
	out.Namespaces = slices.Sorted(maps.Keys(seen))
	slices.SortFunc(out.Pods, func(a, b api.ClusterPod) int {
		if c := cmp.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	writeJSON(w, http.StatusOK, out)
}

// clusterPod is the list row of p.
func clusterPod(p *kubePod) api.ClusterPod {
	cp := api.ClusterPod{
		Namespace:          p.Metadata.Namespace,
		Name:               p.Metadata.Name,
		Phase:              p.Status.Phase,
		Node:               p.Spec.NodeName,
		CreatedAt:          p.Metadata.CreationTimestamp.UTC(),
		CPURequestMilli:    p.request("cpu", milli),
		MemoryRequestBytes: p.request("memory", whole),
		GPURequest:         int(p.request(desired.GPUResource, whole)),
		HubPodID:           p.Metadata.Labels[desired.LabelPodID],
		HubEndpointID:      p.Metadata.Labels[desired.LabelEndpointID],
	}
	for _, o := range p.Metadata.OwnerReferences {
		if o.Controller {
			cp.OwnerKind = o.Kind
		}
	}
	ready, waiting, terminated := 0, "", ""
	for _, c := range p.Status.ContainerStatuses {
		cp.Restarts += c.RestartCount
		if c.Ready {
			ready++
		}
		if c.State.Waiting != nil && waiting == "" {
			waiting = c.State.Waiting.Reason
		}
		if c.State.Terminated != nil && terminated == "" {
			terminated = c.State.Terminated.Reason
		}
	}
	cp.Ready = fmt.Sprintf("%d/%d", ready, len(p.Spec.Containers))
	switch {
	case p.Metadata.DeletionTimestamp != nil:
		cp.Reason = "Terminating"
	case p.Status.Reason != "":
		cp.Reason = p.Status.Reason
	case waiting != "":
		cp.Reason = waiting
	default:
		cp.Reason = terminated
	}
	return cp
}
