package status

import (
	"fmt"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// pods applies the GPU pod parts of a report whose agent supports pods
// (spec 13 §4.4, §5.6; brief §8). applied is whether the agent has applied
// the cluster's current desired revision.
//
//  1. Store the inventory: podsSupported, nodes and StorageClasses.
//  2. For each reported pod that is a live row of this cluster, store phase,
//     message, node, UID and times, and write pod.phase_changed on a phase
//     change (and pod.failed when it becomes Failed). A live Pending pod the
//     report doesn't mention gets "waiting for agent".
//  3. The GPU-hour ledger: open an interval per (pod, UID) once scheduled,
//     record when it ran, close it at the agent's endedAt; close open
//     intervals whose UID was replaced, whose pod is Stopped, or whose pod is
//     neither reported nor present, at the report time. All times are
//     clamped to [the pod's created_at, now].
//     The disk ledger (spec 13 §10.1) opens an interval for each present pod
//     without one and closes those of pods no longer present.
//  4. Once applied, drop the ops the report confirms: a PVC tombstone when
//     its pod ID is no longer present, a namespace tombstone when the
//     namespace is no longer present, a restart when the pod's reported UID
//     differs from the op's. Dropping any bumps the desired revision, so the
//     desired state stays in step.
//  5. Once applied, hard-delete each deleting pod whose ID is no longer
//     present (closing its open intervals) and write pod.deleted.
func (in ingest) pods(applied bool) error {
	st := in.r.Status
	if err := in.tx.SetPodInventory(in.ctx, in.r.ClusterID, store.PodInventory{
		PodsSupported: true, Nodes: st.Nodes, StorageClasses: st.StorageClasses,
	}); err != nil {
		return err
	}
	rows, err := in.tx.ListPods(in.ctx, store.PodFilter{ClusterID: in.r.ClusterID})
	if err != nil {
		return err
	}
	byID := make(map[string]store.Pod, len(rows))
	for _, p := range rows {
		byID[p.ID] = p
	}
	reported := make(map[string]api.PodStatus, len(st.Pods))
	for _, ps := range st.Pods {
		if _, ok := byID[ps.ID]; ok {
			reported[ps.ID] = ps
		}
	}
	present := setOf(st.PresentPodIDs)

	for _, p := range rows {
		if p.Deleting {
			continue
		}
		var err error
		switch ps, ok := reported[p.ID]; {
		case ok:
			err = in.updatePod(p, ps)
		case p.Phase == api.PodPending && p.Message != store.MsgPodWaitingForAgent:
			err = in.tx.UpdatePodStatus(in.ctx, p.ID, store.PodStatusUpdate{
				Phase: p.Phase, Message: store.MsgPodWaitingForAgent, Node: p.Node, UID: p.UID,
				ScheduledAt: p.ScheduledAt, RunningAt: p.RunningAt,
			})
		}
		if err != nil {
			return err
		}
	}

	if err := in.ledger(byID, reported, present); err != nil {
		return err
	}
	if err := in.diskLedger(rows, present); err != nil {
		return err
	}
	if !applied {
		return nil
	}
	if err := in.dropPodOps(reported, present, setOf(st.PresentNamespaces)); err != nil {
		return err
	}
	for _, p := range rows {
		if !p.Deleting || present[p.ID] {
			continue
		}
		if err := in.tx.HardDeletePod(in.ctx, p.ID); err != nil {
			return err
		}
		in.res.PodsDeleted = append(in.res.PodsDeleted, p.ID)
		if err := in.podEvent(p.ID, store.EventPodDeleted, fmt.Sprintf("pod %q deleted from the cluster", p.Name)); err != nil {
			return err
		}
	}
	return nil
}

// podsUnsupported handles a report without podsSupported (brief §8, the
// gate): the agent's RBAC self-check failed, perhaps only for a moment. Only
// the flag is stored, so offers can say the agent needs a re-install; the
// previous nodes and StorageClasses stay, and pod rows, ops and intervals
// are left alone.
func (in ingest) podsUnsupported() error {
	inv, err := in.tx.GetPodInventory(in.ctx, in.r.ClusterID)
	if err != nil || !inv.PodsSupported {
		return err
	}
	inv.PodsSupported = false
	return in.tx.SetPodInventory(in.ctx, in.r.ClusterID, inv)
}

// updatePod is step 2 for one live pod.
func (in ingest) updatePod(p store.Pod, ps api.PodStatus) error {
	if err := in.tx.UpdatePodStatus(in.ctx, p.ID, store.PodStatusUpdate{
		Phase: ps.Phase, Message: ps.Message, Node: ps.Node, UID: ps.UID,
		ScheduledAt: ps.ScheduledAt, RunningAt: ps.RunningAt,
	}); err != nil {
		return err
	}
	if ps.Phase == p.Phase {
		return nil
	}
	detail := ps.Message
	if ps.LastTermination != "" {
		detail = strings.TrimSpace(ps.LastTermination + "; " + detail)
		detail = strings.TrimSuffix(detail, ";")
	}
	msg := fmt.Sprintf("%s → %s", p.Phase, ps.Phase)
	if ps.Phase == api.PodFailed && detail != "" {
		msg += ": " + truncateUTF8(detail, MaxEventPodMsg)
	}
	in.res.PodPhaseChanges++
	if err := in.podEvent(p.ID, store.EventPodPhaseChanged, msg); err != nil {
		return err
	}
	if ps.Phase != api.PodFailed {
		return nil
	}
	failed := fmt.Sprintf("pod %q failed", p.Name)
	if detail != "" {
		failed += ": " + truncateUTF8(detail, MaxEventPodMsg)
	}
	return in.podEvent(p.ID, store.EventPodFailed, failed)
}

// ledger is step 3.
func (in ingest) ledger(byID map[string]store.Pod, reported map[string]api.PodStatus, present map[string]bool) error {
	now := in.tx.Now()
	for id, ps := range reported {
		if ps.ScheduledAt == nil || ps.UID == "" {
			continue
		}
		p := byID[id]
		clamp := func(t time.Time) time.Time { return clampTime(t, p.CreatedAt, now) }
		iv := store.PodInterval{
			PodID: id, PodUID: ps.UID, OwnerID: p.OwnerID, ClusterID: in.r.ClusterID, Node: ps.Node, GPUs: p.GPUs,
			ScheduledAt: clamp(*ps.ScheduledAt), Model: p.Model, PodName: p.Name,
		}
		if _, err := in.tx.OpenPodInterval(in.ctx, iv); err != nil {
			return err
		}
		if ps.RunningAt != nil {
			if err := in.tx.SetPodIntervalRunning(in.ctx, id, ps.UID, clamp(*ps.RunningAt)); err != nil {
				return err
			}
		}
		if ps.EndedAt != nil {
			if err := in.tx.ClosePodInterval(in.ctx, id, ps.UID, clamp(*ps.EndedAt)); err != nil {
				return err
			}
		}
	}

	open, err := in.tx.ListPodIntervals(in.ctx, in.r.ClusterID, "", true)
	if err != nil {
		return err
	}
	for _, iv := range open {
		_, known := byID[iv.PodID]
		ps, ok := reported[iv.PodID]
		switch {
		case !known, // the row is gone
			ok && ps.UID != iv.PodUID,        // replaced: restart, eviction, node failure
			ok && ps.Phase == api.PodStopped, // no Kubernetes pod any more
			!ok && !present[iv.PodID]:        // nothing of it left in the cluster
			if err := in.tx.ClosePodInterval(in.ctx, iv.PodID, iv.PodUID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// diskLedger keeps the disk ledger (spec 13 §10.1): a pod whose ID is
// present (its PVC exists, even with no StatefulSet) and has no open disk
// interval gets one, from now, at its requested size; an open interval of
// this cluster whose pod is no longer present closes now. Running or
// stopped makes no difference, and a disconnect changes nothing.
func (in ingest) diskLedger(rows []store.Pod, present map[string]bool) error {
	now := in.tx.Now()
	for _, p := range rows {
		if !present[p.ID] {
			continue
		}
		if _, err := in.tx.OpenPodDiskInterval(in.ctx, store.DiskInterval{
			PodID: p.ID, PodName: p.Name, OwnerID: p.OwnerID, ClusterID: in.r.ClusterID, SizeGiB: p.DiskGiB, StartedAt: now,
		}); err != nil {
			return err
		}
	}
	open, err := in.tx.ListDiskIntervals(in.ctx, store.LedgerFilter{ClusterID: in.r.ClusterID, OpenOnly: true})
	if err != nil {
		return err
	}
	for _, iv := range open {
		if !present[iv.PodID] {
			if err := in.tx.ClosePodDiskInterval(in.ctx, iv.PodID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropPodOps is step 4.
func (in ingest) dropPodOps(reported map[string]api.PodStatus, present, presentNS map[string]bool) error {
	ops, err := in.tx.ListPodOps(in.ctx, in.r.ClusterID)
	if err != nil {
		return err
	}
	dropped := 0
	for _, op := range ops {
		var done bool
		switch op.Kind {
		case store.PodOpPVC:
			done = !present[strings.TrimSuffix(op.Name, desired.PodPVCName(""))]
		case store.PodOpNamespace:
			done = !presentNS[op.Namespace]
		case store.PodOpRestart:
			done = reported[op.Name].UID != op.UID
		}
		if !done {
			continue
		}
		if err := in.tx.DeletePodOp(in.ctx, op); err != nil {
			return err
		}
		dropped++
	}
	in.res.PodOpsDropped = dropped
	if dropped == 0 {
		return nil
	}
	return in.tx.BumpDesiredRevision(in.ctx, in.r.ClusterID)
}

func (in ingest) podEvent(podID, typ, msg string) error {
	_, err := in.tx.AddPodEvent(in.ctx, podID, api.Event{
		ClusterID: in.r.ClusterID, Type: typ, Message: msg,
		Actor: store.AgentActor(in.r.ClusterID), IP: in.r.IP,
	})
	return err
}

func clampTime(t, lo, hi time.Time) time.Time {
	if t.Before(lo) {
		return lo
	}
	if t.After(hi) {
		return hi
	}
	return t
}

func setOf(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}
