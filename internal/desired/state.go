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

// State builds a cluster's desired state (spec 09 §8.3, §9.2): revision is the
// cluster's desired_revision; endpoints are that cluster's endpoints, deleting
// ones included (they are skipped). Objects are sorted by (kind, name) and
// never nil, so an empty state encodes as "objects": [].
//
// Any endpoint that fails to render fails the whole state rather than being
// left out, because a missing object would make the agent prune it.
func (c Catalog) State(revision int64, endpoints []Endpoint) (api.DesiredState, error) {
	type keyed struct {
		kind, name string
		raw        json.RawMessage
	}
	var objs []keyed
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
			keyed{kind: "Deployment", name: name, raw: raws[0]},
			keyed{kind: "Service", name: name, raw: raws[1]})
	}
	sort.Slice(objs, func(i, j int) bool {
		if objs[i].kind != objs[j].kind {
			return objs[i].kind < objs[j].kind
		}
		return objs[i].name < objs[j].name
	})
	out := api.DesiredState{Revision: revision, Namespace: Namespace, Objects: make([]json.RawMessage, len(objs))}
	for i, o := range objs {
		out.Objects[i] = o.raw
	}
	return out, nil
}
