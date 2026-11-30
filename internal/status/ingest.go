// Package status applies agent status reports to the store (spec 09 §9.4):
// cluster facts, endpoint phases, the events they cause, the end of
// endpoint deletions, and the GPU pod parts (spec 13 §4.4, §5.6).
package status

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Limits on what a report may make the hub store, beyond
// api.AgentStatus.Validate.
const (
	MaxApplyErrorBytes  = 4096 // longer apply errors are cut, not refused: the facts still count
	MaxEventApplyError  = 1024 // the part of an apply error quoted in a cluster.apply_error event
	MaxEventEndpointMsg = 300  // the part of an endpoint message quoted in an endpoint.phase_changed event
	MaxEventPodMsg      = 300  // the part of a pod message quoted in pod.phase_changed and pod.failed events
)

// Report is one validated agent status report and where it came from.
type Report struct {
	ClusterID string // authenticated by the agent token
	IP        string // client IP of the POST, for the events
	Status    api.AgentStatus
}

// Result says what an Ingest changed, for logs and tests.
type Result struct {
	PhaseChanges    int      // endpoint.phase_changed events written
	Deleted         []string // endpoint IDs whose deletion completed
	ApplyError      bool     // a cluster.apply_error event was written
	PodPhaseChanges int      // pod.phase_changed events written
	PodsDeleted     []string // pod IDs whose deletion completed
	PodOpsDropped   int      // tombstones and restarts the agent confirmed
}

// Ingest applies a report in one transaction (spec 09 §9.4):
//
//  1. Store the cluster facts, applied revision, apply error (cut to
//     MaxApplyErrorBytes) and last_seen_at. Write cluster.apply_error only
//     when the error changed to a new non-empty value, so an agent repeating
//     the same failure every 15 s writes one event, not one per report.
//  2. For each reported endpoint that is a live row of this cluster, store
//     phase, message and ready replicas, and write endpoint.phase_changed
//     when the phase changed. Statuses for unknown endpoints, endpoints of
//     other clusters and endpoints being deleted are ignored.
//  3. Hard-delete each deleting endpoint of the cluster that is absent from
//     presentEndpointIds once the applied revision has reached the desired
//     revision (which is at least the revision that removed it), and write
//     endpoint.deleted.
//  4. A live endpoint still Pending that the report doesn't mention gets the
//     message "waiting for agent": the agent is reporting, so the cluster is
//     reachable, but it hasn't applied the endpoint yet.
//
// Then, only when the report says podsSupported (spec 13 §8 "Gate"; an
// agent whose RBAC self-check failed omits every pod field, and treating
// that as "all pods gone" would delete rows whose disks still exist), the
// GPU pod parts (pods.go): inventory, pod phases, the GPU-hour ledger,
// confirmed ops and finished pod deletions. Without podsSupported the
// previous inventory, pod rows, ops and intervals stay as they are.
//
// The cluster's status (Connected, Disconnected) is not touched: it follows
// the tunnel. Returns store.ErrNotFound if the cluster no longer exists.
func Ingest(ctx context.Context, s *store.Store, r Report) (Result, error) {
	var res Result
	err := s.InTx(ctx, func(tx *store.Tx) error {
		res = Result{}
		c, err := tx.GetCluster(ctx, r.ClusterID)
		if err != nil {
			return err
		}
		in := ingest{ctx: ctx, tx: tx, r: r, res: &res}
		if err := in.cluster(c); err != nil {
			return err
		}
		eps, err := tx.ListEndpoints(ctx, r.ClusterID)
		if err != nil {
			return err
		}
		applied := r.Status.AppliedRevision >= c.DesiredRevision
		if err := in.endpoints(eps, applied); err != nil {
			return err
		}
		if !r.Status.PodsSupported {
			return in.podsUnsupported()
		}
		return in.pods(applied)
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

// ingest holds one Ingest's transaction and report.
type ingest struct {
	ctx context.Context
	tx  *store.Tx
	r   Report
	res *Result
}

// cluster is step 1.
func (in ingest) cluster(prev store.Cluster) error {
	st := in.r.Status
	applyError := truncateUTF8(st.ApplyError, MaxApplyErrorBytes)
	if err := in.tx.UpdateClusterFacts(in.ctx, in.r.ClusterID, store.ClusterFacts{
		AgentVersion:      st.AgentVersion,
		KubernetesVersion: st.KubernetesVersion,
		NodeCount:         st.NodeCount,
		GPUAllocatable:    st.GPUAllocatable,
		AppliedRevision:   st.AppliedRevision,
		ApplyError:        applyError,
	}); err != nil {
		return err
	}
	if applyError == "" || applyError == prev.ApplyError {
		return nil
	}
	in.res.ApplyError = true
	return in.event("", store.EventClusterApplyError, "apply failed: "+truncateUTF8(applyError, MaxEventApplyError))
}

// endpoints is steps 2 to 4. applied is whether the agent has applied the
// cluster's current desired revision.
func (in ingest) endpoints(rows []store.Endpoint, applied bool) error {
	reported := make(map[string]api.EndpointStatus, len(in.r.Status.Endpoints))
	for _, e := range in.r.Status.Endpoints {
		reported[e.ID] = e
	}
	present := make(map[string]bool, len(in.r.Status.PresentEndpointIDs))
	for _, id := range in.r.Status.PresentEndpointIDs {
		present[id] = true
	}

	for _, row := range rows {
		var err error
		switch e, ok := reported[row.ID]; {
		case row.Deleting:
			if applied && !present[row.ID] {
				err = in.finishDeletion(row)
			}
		case ok:
			err = in.update(row, e)
		case row.Phase == api.PhasePending && row.Message != store.MsgWaitingForAgent:
			err = in.tx.UpdateEndpointStatus(in.ctx, row.ID, store.EndpointStatusUpdate{
				Phase: api.PhasePending, ReadyReplicas: row.ReadyReplicas, Message: store.MsgWaitingForAgent,
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// update is step 2 for one live endpoint.
func (in ingest) update(row store.Endpoint, e api.EndpointStatus) error {
	if err := in.tx.UpdateEndpointStatus(in.ctx, row.ID, store.EndpointStatusUpdate{
		Phase: e.Phase, ReadyReplicas: e.ReadyReplicas, Message: e.Message,
	}); err != nil {
		return err
	}
	if e.Phase == row.Phase {
		return nil
	}
	msg := fmt.Sprintf("%s → %s", row.Phase, e.Phase)
	if e.Phase == api.PhaseFailed && e.Message != "" {
		msg += ": " + truncateUTF8(e.Message, MaxEventEndpointMsg)
	}
	in.res.PhaseChanges++
	return in.event(row.ID, store.EventEndpointPhaseChanged, msg)
}

// finishDeletion is step 3 for one deleting endpoint.
func (in ingest) finishDeletion(row store.Endpoint) error {
	if err := in.tx.HardDeleteEndpoint(in.ctx, row.ID); err != nil {
		return err
	}
	in.res.Deleted = append(in.res.Deleted, row.ID)
	return in.event(row.ID, store.EventEndpointDeleted, fmt.Sprintf("endpoint %q deleted from the cluster", row.Name))
}

func (in ingest) event(endpointID, typ, msg string) error {
	_, err := in.tx.AddEvent(in.ctx, api.Event{
		ClusterID: in.r.ClusterID, EndpointID: endpointID, Type: typ, Message: msg,
		Actor: store.AgentActor(in.r.ClusterID), IP: in.r.IP,
	})
	return err
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // s[n] is the first byte cut off
		n--
	}
	return s[:n]
}
