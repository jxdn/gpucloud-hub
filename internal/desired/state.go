package desired

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/jxdn/gpucloud-api/api"
)

// Endpoint is an endpoint as the desired state needs it: the API view plus
// the deleting flag. It has the same underlying type as store.Endpoint, so the
// hub converts with desired.Endpoint(e) without importing the store here.
type Endpoint struct {
	api.InferenceEndpoint
	Deleting bool // excluded from the desired state so the agent prunes its objects
}

// State builds a cluster's desired state (spec 09 §8.3, §9.2; spec 13 §4.2):
// revision is the cluster's desired_revision; endpoints and pods are that
// cluster's, deleting ones included (they are skipped). Objects are sorted
// by (kind, namespace, name) and never nil, so an empty state encodes as
// "objects": []. Namespaces is always hub-workloads plus the namespace of
// every owner with a live pod, so the agent manages (and prunes) pod
// namespaces too; tombstones and restarts are passed through, sorted.
//
// Any endpoint or pod that fails to render fails the whole state rather
// than being left out, because a missing object would make the agent prune it.
func (c Catalog) State(revision int64, endpoints []Endpoint, pods Pods) (api.DesiredState, error) {
	var objs []keyedObject
	clusterID := ""
	seen := map[string]string{} // object name -> endpoint ID
	for _, ep := range endpoints {
		if clusterID == "" {
			clusterID = ep.ClusterID
		} else if ep.ClusterID != clusterID {
			return api.DesiredState{}, fmt.Errorf("desired: endpoints from clusters %s and %s in one state", clusterID, ep.ClusterID)
		}
		if ep.Deleting {
			continue
		}
		name := ObjectName(ep.Name)
		if other, dup := seen[name]; dup {
			return api.DesiredState{}, fmt.Errorf("desired: endpoints %s and %s both render %s", other, ep.ID, name)
		}
		seen[name] = ep.ID
		raws, err := c.Render(ep.InferenceEndpoint)
		if err != nil {
			return api.DesiredState{}, err
		}
		objs = append(objs,
			keyedObject{kind: "Deployment", namespace: Namespace, name: name, raw: raws[0]},
			keyedObject{kind: "Service", namespace: Namespace, name: name, raw: raws[1]})
	}
	for _, p := range pods.Pods {
		if clusterID == "" {
			clusterID = p.ClusterID
		} else if p.ClusterID != clusterID {
			return api.DesiredState{}, fmt.Errorf("desired: pods and endpoints from clusters %s and %s in one state", clusterID, p.ClusterID)
		}
	}
	podObjs, namespaces, err := c.renderPods(pods)
	if err != nil {
		return api.DesiredState{}, err
	}
	objs = append(objs, podObjs...)
	sort.Slice(objs, func(i, j int) bool {
		a, b := objs[i], objs[j]
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		if a.namespace != b.namespace {
			return a.namespace < b.namespace
		}
		return a.name < b.name
	})
	out := api.DesiredState{
		Revision: revision, Namespace: Namespace, Objects: make([]json.RawMessage, len(objs)),
		Namespaces: append([]string{Namespace}, namespaces...),
	}
	for i, o := range objs {
		out.Objects[i] = o.raw
	}
	if len(pods.DeletePVCs) > 0 {
		out.DeletePVCs = append([]api.ObjectRef(nil), pods.DeletePVCs...)
		sort.Slice(out.DeletePVCs, func(i, j int) bool {
			a, b := out.DeletePVCs[i], out.DeletePVCs[j]
			return a.Namespace < b.Namespace || (a.Namespace == b.Namespace && a.Name < b.Name)
		})
	}
	if len(pods.DeleteNamespaces) > 0 {
		out.DeleteNamespaces = append([]string(nil), pods.DeleteNamespaces...)
		sort.Strings(out.DeleteNamespaces)
	}
	if len(pods.RestartPods) > 0 {
		out.RestartPods = append([]api.RestartRef(nil), pods.RestartPods...)
		sort.Slice(out.RestartPods, func(i, j int) bool { return out.RestartPods[i].PodID < out.RestartPods[j].PodID })
	}
	return out, nil
}
