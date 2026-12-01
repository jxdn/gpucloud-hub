package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
)

// GPU pods (spec 13 §5.2): rows, the desired-state changes they cause, the
// tombstones and restarts the agent must still carry out, the GPU-hour
// ledger, per-cluster settings and each cluster's latest pod inventory.

// Messages on new pods (spec 13 §5.5), as for endpoints.
const (
	MsgPodWaitingForAgent     = "waiting for agent"
	MsgPodClusterNotConnected = "cluster is not connected; will start when it reconnects"
)

// Errors of pod lifecycle calls. Check them with errors.Is.
var (
	ErrPodDeleting   = errors.New("pod is being deleted")
	ErrPodOrphaned   = errors.New("pod is orphaned: its owner is disabled, deleted or may no longer own pods")
	ErrPodNotRunning = errors.New("pod is not running")
)

// Pod is a pod row: the API view plus fields the API never returns.
type Pod struct {
	api.Pod
	OwnerProvider string // with OwnerName, the RoleBinding subject hub:<provider>:<username>
	UID           string // the Kubernetes pod UID last reported
	StorageClass  string // of its PVC, fixed at create
	Deleting      bool   // excluded from desired state, waiting for the agent to clean up
}

// KubeUser is the Kubernetes user of the pod's owner, as the hub sends it
// for them: hub:<provider>:<username> (spec 13 §3.1).
func (p Pod) KubeUser() string { return "hub:" + p.OwnerProvider + ":" + p.OwnerName }

// Namespace is the pod's namespace, hub-<ownerId> (spec 13 D1).
func (p Pod) Namespace() string { return ids.PodNamespace(p.OwnerID) }

// NewPod is the input to CreatePod, after validation and the cluster checks.
type NewPod struct {
	ID            string
	OwnerID       string
	OwnerProvider string
	OwnerUsername string
	ClusterID     string
	Name          string
	Template      string
	Image         string
	Model         api.GPUModel
	GPUProduct    string
	GPUs          int
	DiskGiB       int
	StorageClass  string // the cluster's setting or default class at create
	CPU           string // quantities: per-GPU share x GPUs
	Memory        string
	Env           map[string]string
	Ports         []api.PodPort
	Command       []string
	Args          []string
	JupyterToken  string
}

// PodFilter selects pods for ListPods. Empty fields match everything.
type PodFilter struct {
	OwnerID   string
	ClusterID string
}

// PodStatusUpdate is the agent's latest view of one live pod.
type PodStatusUpdate struct {
	Phase       api.PodPhase
	Message     string
	Node        string
	UID         string
	ScheduledAt *time.Time
	RunningAt   *time.Time
}

// PodOpKind is the kind of a pod_cluster_ops row.
type PodOpKind string

// Kinds of pod cluster operations (spec 13 §4.2).
const (
	PodOpPVC       PodOpKind = "pvc"       // delete PVC Name in Namespace
	PodOpNamespace PodOpKind = "namespace" // delete Namespace with everything in it
	PodOpRestart   PodOpKind = "restart"   // delete pod <Name>-0 if its UID is still UID
)

// PodOp is a tombstone or restart the agent must carry out, kept until its
// status report confirms it.
type PodOp struct {
	ClusterID string
	Kind      PodOpKind
	Namespace string
	Name      string // PVC name, namespace, or pod ID
	UID       string // restart only
	CreatedAt time.Time
}

// PodInterval is one row of the GPU-hour ledger (spec 13 §5.6): the time a
// Kubernetes pod (UID) of a GPU pod held its GPUs.
type PodInterval struct {
	PodID       string
	PodUID      string
	OwnerID     string
	ClusterID   string
	Node        string
	GPUs        int
	ScheduledAt time.Time
	RunningAt   *time.Time
	EndedAt     *time.Time   // nil = open
	Model       api.GPUModel // for the GPU price (spec 13 §10.1)
	PodName     string       // the pod's name when the interval opened
}

// PodInventory is a cluster's latest pod inventory (spec 13 §4.1).
type PodInventory struct {
	PodsSupported  bool                   `json:"podsSupported"`
	Nodes          []api.NodeInventory    `json:"nodes,omitempty"`
	StorageClasses []api.StorageClassInfo `json:"storageClasses,omitempty"`
}

// Now is the store's clock, at the precision timestamps are stored with.
func (o ops) Now() time.Time { return o.now().UTC().Truncate(timeResolution) }

const podSelect = `SELECT p.id, p.owner_id, p.owner_provider, p.owner_username, p.cluster_id, c.name, p.name,
	p.template, p.image, p.model, p.gpu_product, p.gpus, p.disk_gib, p.storage_class, p.cpu, p.memory,
	p.env_json, p.ports_json, p.command_json, p.args_json, p.desired, p.phase, p.message, p.node, p.uid,
	p.scheduled_at, p.running_at, p.jupyter_token, p.orphaned, p.deleting, p.created_at, p.updated_at
	FROM pods p JOIN clusters c ON c.id = p.cluster_id`

// CreatePod inserts a pod, desired running, in phase Pending, and bumps the
// cluster's desired revision in the same transaction. A namespace tombstone
// for the owner's namespace on that cluster is withdrawn: the namespace is
// needed again. Returns ErrNotFound if the cluster doesn't exist and
// ErrConflict if the owner already has a live pod with the name.
func (o ops) CreatePod(ctx context.Context, p NewPod) (Pod, error) {
	env, err := marshalJSON(p.Env, "{}")
	if err != nil {
		return Pod{}, err
	}
	command, err := marshalJSON(p.Command, "[]")
	if err != nil {
		return Pod{}, err
	}
	args, err := marshalJSON(p.Args, "[]")
	if err != nil {
		return Pod{}, err
	}
	ports := "[]"
	if len(p.Ports) > 0 {
		b, err := json.Marshal(p.Ports)
		if err != nil {
			return Pod{}, fmt.Errorf("store: encode ports: %w", err)
		}
		ports = string(b)
	}

	var out Pod
	err = o.atomic(ctx, func(tx *Tx) error {
		c, err := tx.GetCluster(ctx, p.ClusterID)
		if err != nil {
			return err
		}
		msg := MsgPodWaitingForAgent
		if c.Status != api.ClusterConnected {
			msg = MsgPodClusterNotConnected
		}
		now := formatTime(tx.now())
		_, err = tx.db.ExecContext(ctx, `INSERT INTO pods
			(id, owner_id, owner_provider, owner_username, cluster_id, name, template, image, model, gpu_product,
			 gpus, disk_gib, storage_class, cpu, memory, env_json, ports_json, command_json, args_json, desired, phase, message,
			 jupyter_token, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.OwnerID, p.OwnerProvider, p.OwnerUsername, p.ClusterID, p.Name, p.Template, p.Image, p.Model,
			p.GPUProduct, p.GPUs, p.DiskGiB, p.StorageClass, p.CPU, p.Memory, env, ports, command, args,
			api.PodDesiredRunning, api.PodPending, msg, p.JupyterToken, now, now)
		if isUniqueViolation(err) {
			return fmt.Errorf("store: pod %q of user %s: %w", p.Name, p.OwnerID, ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("store: create pod: %w", err)
		}
		if _, err := tx.db.ExecContext(ctx, `DELETE FROM pod_cluster_ops WHERE cluster_id = ? AND kind = ? AND namespace = ?`,
			p.ClusterID, PodOpNamespace, ids.PodNamespace(p.OwnerID)); err != nil {
			return fmt.Errorf("store: withdraw namespace tombstone: %w", err)
		}
		if err := tx.bumpRevision(ctx, p.ClusterID); err != nil {
			return err
		}
		out, err = tx.GetPod(ctx, p.ID)
		return err
	})
	return out, err
}

// GetPod returns the pod with this ID (deleting or not), or ErrNotFound.
func (o ops) GetPod(ctx context.Context, id string) (Pod, error) {
	pods, err := o.queryPods(ctx, podSelect+` WHERE p.id = ?`, id)
	if err != nil {
		return Pod{}, err
	}
	if len(pods) == 0 {
		return Pod{}, fmt.Errorf("store: pod %s: %w", id, ErrNotFound)
	}
	return pods[0], nil
}

// ListPods returns the matching pods, deleting ones included, sorted by
// cluster name, owner, pod name and creation time.
func (o ops) ListPods(ctx context.Context, f PodFilter) ([]Pod, error) {
	q := podSelect + ` WHERE 1 = 1`
	var args []any
	if f.OwnerID != "" {
		q += ` AND p.owner_id = ?`
		args = append(args, f.OwnerID)
	}
	if f.ClusterID != "" {
		q += ` AND p.cluster_id = ?`
		args = append(args, f.ClusterID)
	}
	q += ` ORDER BY c.name, p.owner_username, p.name, p.created_at, p.id`
	return o.queryPods(ctx, q, args...)
}

// queryPods runs a podSelect query and fills in each pod's GPU seconds.
func (o ops) queryPods(ctx context.Context, q string, args ...any) ([]Pod, error) {
	rows, err := o.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list pods: %w", err)
	}
	out := []Pod{}
	for rows.Next() {
		p, err := scanPod(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	podIDs := make([]string, len(out))
	for i, p := range out {
		podIDs[i] = p.ID
	}
	secs, err := o.gpuSeconds(ctx, podIDs)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].GPUSeconds = secs[out[i].ID]
	}
	return out, nil
}

// gpuSeconds sums, per pod, gpus × (ended_at or now − scheduled_at) over the
// ledger (spec 13 §5.6), in whole seconds.
func (o ops) gpuSeconds(ctx context.Context, podIDs []string) (map[string]int64, error) {
	now := o.now().UTC()
	out := make(map[string]int64, len(podIDs))
	const batch = 500
	for start := 0; start < len(podIDs); start += batch {
		part := podIDs[start:min(start+batch, len(podIDs))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := o.db.QueryContext(ctx, `SELECT pod_id, gpus, scheduled_at, ended_at FROM pod_gpu_intervals
			WHERE pod_id IN (?`+strings.Repeat(", ?", len(part)-1)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("store: read gpu ledger: %w", err)
		}
		for rows.Next() {
			var (
				podID, scheduled string
				gpus             int64
				ended            sql.NullString
			)
			if err := rows.Scan(&podID, &gpus, &scheduled, &ended); err != nil {
				_ = rows.Close()
				return nil, err
			}
			from, err := parseTime(scheduled)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			to := now
			if ended.Valid {
				if to, err = parseTime(ended.String); err != nil {
					_ = rows.Close()
					return nil, err
				}
			}
			if d := to.Sub(from); d > 0 {
				out[podID] += gpus * int64(d/time.Second)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SetPodDesired sets a live pod's desired state and bumps the cluster's
// desired revision. Setting the state it already has changes nothing
// (changed is false). Starting clears the scheduled and running times, so
// the pod counts as waiting for a GPU until the agent reports otherwise.
// Errors: ErrNotFound, ErrPodDeleting, and ErrPodOrphaned when starting an
// orphaned pod (spec 13 D8: admins destroy them).
func (o ops) SetPodDesired(ctx context.Context, id string, desired api.PodDesired) (p Pod, changed bool, err error) {
	err = o.atomic(ctx, func(tx *Tx) error {
		p, err = tx.GetPod(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case p.Deleting:
			return fmt.Errorf("store: pod %s: %w", id, ErrPodDeleting)
		case p.Desired == desired:
			return nil
		case desired == api.PodDesiredRunning && p.Orphaned:
			return fmt.Errorf("store: pod %s: %w", id, ErrPodOrphaned)
		}
		set := `desired = ?, updated_at = ?`
		if desired == api.PodDesiredRunning {
			set += `, scheduled_at = NULL, running_at = NULL`
		}
		if _, err := tx.db.ExecContext(ctx, `UPDATE pods SET `+set+` WHERE id = ?`,
			desired, formatTime(tx.now()), id); err != nil {
			return fmt.Errorf("store: set pod %s desired: %w", id, err)
		}
		if err := tx.bumpRevision(ctx, p.ClusterID); err != nil {
			return err
		}
		changed = true
		p, err = tx.GetPod(ctx, id)
		return err
	})
	return p, changed, err
}

// RestartPod asks the agent to delete the pod's Kubernetes pod once, so its
// StatefulSet recreates it (spec 13 §3.2): a restart op for the last
// reported UID, and a desired revision bump. Only a live pod that is desired
// running and Running with a known UID can restart (else ErrPodNotRunning).
func (o ops) RestartPod(ctx context.Context, id string) (Pod, error) {
	var p Pod
	err := o.atomic(ctx, func(tx *Tx) error {
		var err error
		if p, err = tx.GetPod(ctx, id); err != nil {
			return err
		}
		if p.Deleting {
			return fmt.Errorf("store: pod %s: %w", id, ErrPodDeleting)
		}
		if p.Desired != api.PodDesiredRunning || p.Phase != api.PodRunning || p.UID == "" {
			return fmt.Errorf("store: pod %s: %w", id, ErrPodNotRunning)
		}
		if _, err := tx.db.ExecContext(ctx, `INSERT INTO pod_cluster_ops (cluster_id, kind, namespace, name, uid, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (cluster_id, kind, namespace, name) DO UPDATE SET uid = excluded.uid, created_at = excluded.created_at`,
			p.ClusterID, PodOpRestart, p.Namespace(), p.ID, p.UID, formatTime(tx.now())); err != nil {
			return fmt.Errorf("store: restart pod %s: %w", id, err)
		}
		return tx.bumpRevision(ctx, p.ClusterID)
	})
	return p, err
}

// DestroyPod starts destroying a pod (spec 13 §3.2, D4): deleting=1, phase
// Deleting, a tombstone for its PVC, and one for the owner's namespace if
// this was their last live pod on the cluster, then a desired revision bump.
// If the cluster never connected (status Pending) nothing was deployed, so
// the row is hard-deleted at once and hardDeleted is true. Destroying a pod
// already being destroyed changes nothing (already is true).
func (o ops) DestroyPod(ctx context.Context, id string) (p Pod, already, hardDeleted bool, err error) {
	err = o.atomic(ctx, func(tx *Tx) error {
		if p, err = tx.GetPod(ctx, id); err != nil {
			return err
		}
		if p.Deleting {
			already = true
			return nil
		}
		c, err := tx.GetCluster(ctx, p.ClusterID)
		if err != nil {
			return err
		}
		now := tx.now()
		if c.Status == api.ClusterPending {
			if _, err := tx.db.ExecContext(ctx, `DELETE FROM pods WHERE id = ?`, id); err != nil {
				return fmt.Errorf("store: delete pod %s: %w", id, err)
			}
			hardDeleted = true
		} else {
			if _, err := tx.db.ExecContext(ctx, `UPDATE pods SET deleting = 1, phase = ?, updated_at = ? WHERE id = ?`,
				api.PodDeleting, formatTime(now), id); err != nil {
				return fmt.Errorf("store: mark pod %s deleting: %w", id, err)
			}
			ns := p.Namespace()
			if err := tx.addPodOp(ctx, PodOp{ClusterID: p.ClusterID, Kind: PodOpPVC, Namespace: ns, Name: p.ID + "-data"}); err != nil {
				return err
			}
			if _, err := tx.db.ExecContext(ctx, `DELETE FROM pod_cluster_ops WHERE cluster_id = ? AND kind = ? AND name = ?`,
				p.ClusterID, PodOpRestart, p.ID); err != nil {
				return fmt.Errorf("store: drop restart of pod %s: %w", id, err)
			}
			var others int
			if err := tx.db.QueryRowContext(ctx,
				`SELECT count(*) FROM pods WHERE cluster_id = ? AND owner_id = ? AND deleting = 0`,
				p.ClusterID, p.OwnerID).Scan(&others); err != nil {
				return fmt.Errorf("store: count pods: %w", err)
			}
			if others == 0 {
				if err := tx.addPodOp(ctx, PodOp{ClusterID: p.ClusterID, Kind: PodOpNamespace, Namespace: ns, Name: ns}); err != nil {
					return err
				}
			}
		}
		if err := tx.bumpRevision(ctx, p.ClusterID); err != nil {
			return err
		}
		p.Deleting = true
		p.Phase = api.PodDeleting
		p.UpdatedAt = now.UTC().Truncate(timeResolution)
		return nil
	})
	if err != nil {
		return Pod{}, false, false, err
	}
	return p, already, hardDeleted, nil
}

// HardDeletePod removes a pod row marked deleting, once the agent no longer
// reports its objects, and closes its open ledger intervals now. Live pods
// are never removed: they return ErrNotFound.
func (o ops) HardDeletePod(ctx context.Context, id string) error {
	return o.atomic(ctx, func(tx *Tx) error {
		res, err := tx.db.ExecContext(ctx, `DELETE FROM pods WHERE id = ? AND deleting = 1`, id)
		if err != nil {
			return fmt.Errorf("store: hard delete pod %s: %w", id, err)
		}
		if err := expectOne(res, "deleting pod", id); err != nil {
			return err
		}
		if _, err := tx.db.ExecContext(ctx, `UPDATE pod_gpu_intervals SET ended_at = ? WHERE pod_id = ? AND ended_at IS NULL`,
			formatTime(tx.now()), id); err != nil {
			return fmt.Errorf("store: close intervals of pod %s: %w", id, err)
		}
		return tx.ClosePodDiskInterval(ctx, id, tx.now())
	})
}

// UpdatePodStatus stores the agent's view of a live pod. updated_at only
// moves when something changed. Pods being deleted are left alone. Returns
// ErrNotFound if no such pod exists.
func (o ops) UpdatePodStatus(ctx context.Context, id string, st PodStatusUpdate) error {
	sched, run := optionalTime(st.ScheduledAt), optionalTime(st.RunningAt)
	res, err := o.db.ExecContext(ctx, `UPDATE pods SET
		updated_at = CASE WHEN phase <> ?1 OR message <> ?2 OR node <> ?3 OR uid <> ?4
			OR scheduled_at IS NOT ?5 OR running_at IS NOT ?6 THEN ?7 ELSE updated_at END,
		phase = ?1, message = ?2, node = ?3, uid = ?4, scheduled_at = ?5, running_at = ?6
		WHERE id = ?8 AND deleting = 0`,
		st.Phase, st.Message, st.Node, st.UID, sched, run, formatTime(o.now()), id)
	if err != nil {
		return fmt.Errorf("store: update pod %s status: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	_, err = o.GetPod(ctx, id)
	return err
}

// ---------- tombstones and restarts ----------

func (t *Tx) addPodOp(ctx context.Context, op PodOp) error {
	_, err := t.db.ExecContext(ctx, `INSERT OR IGNORE INTO pod_cluster_ops (cluster_id, kind, namespace, name, uid, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, op.ClusterID, op.Kind, op.Namespace, op.Name, op.UID, formatTime(t.now()))
	if err != nil {
		return fmt.Errorf("store: add %s op: %w", op.Kind, err)
	}
	return nil
}

// ListPodOps returns a cluster's pending tombstones and restarts, sorted by
// kind, namespace and name.
func (o ops) ListPodOps(ctx context.Context, clusterID string) ([]PodOp, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT cluster_id, kind, namespace, name, uid, created_at
		FROM pod_cluster_ops WHERE cluster_id = ? ORDER BY kind, namespace, name`, clusterID)
	if err != nil {
		return nil, fmt.Errorf("store: list pod ops: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []PodOp{}
	for rows.Next() {
		var (
			op        PodOp
			kind, at  string
			createdAt time.Time
		)
		if err := rows.Scan(&op.ClusterID, &kind, &op.Namespace, &op.Name, &op.UID, &at); err != nil {
			return nil, err
		}
		if createdAt, err = parseTime(at); err != nil {
			return nil, err
		}
		op.Kind, op.CreatedAt = PodOpKind(kind), createdAt
		out = append(out, op)
	}
	return out, rows.Err()
}

// DeletePodOp removes one confirmed op. A missing op is not an error.
func (o ops) DeletePodOp(ctx context.Context, op PodOp) error {
	_, err := o.db.ExecContext(ctx, `DELETE FROM pod_cluster_ops WHERE cluster_id = ? AND kind = ? AND namespace = ? AND name = ?`,
		op.ClusterID, op.Kind, op.Namespace, op.Name)
	if err != nil {
		return fmt.Errorf("store: delete %s op: %w", op.Kind, err)
	}
	return nil
}

// BumpDesiredRevision increments the cluster's desired revision and notifies
// after commit, for changes outside the store's own methods (status ingest
// dropping confirmed ops).
func (t *Tx) BumpDesiredRevision(ctx context.Context, clusterID string) error {
	return t.bumpRevision(ctx, clusterID)
}

// ---------- the GPU-hour ledger (spec 13 §5.6) ----------

// OpenPodInterval inserts an open interval for (PodID, PodUID) unless one
// exists, and reports whether it inserted.
func (o ops) OpenPodInterval(ctx context.Context, iv PodInterval) (bool, error) {
	res, err := o.db.ExecContext(ctx, `INSERT OR IGNORE INTO pod_gpu_intervals
		(pod_id, pod_uid, owner_id, cluster_id, node, gpus, scheduled_at, running_at, ended_at, model, pod_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		iv.PodID, iv.PodUID, iv.OwnerID, iv.ClusterID, iv.Node, iv.GPUs, formatTime(iv.ScheduledAt),
		optionalTime(iv.RunningAt), optionalTime(iv.EndedAt), iv.Model, iv.PodName)
	if err != nil {
		return false, fmt.Errorf("store: open interval %s/%s: %w", iv.PodID, iv.PodUID, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetPodIntervalRunning records when an interval's container first ran, if
// not yet known.
func (o ops) SetPodIntervalRunning(ctx context.Context, podID, uid string, at time.Time) error {
	_, err := o.db.ExecContext(ctx, `UPDATE pod_gpu_intervals SET running_at = ?
		WHERE pod_id = ? AND pod_uid = ? AND running_at IS NULL`, formatTime(at), podID, uid)
	if err != nil {
		return fmt.Errorf("store: interval %s/%s running: %w", podID, uid, err)
	}
	return nil
}

// ClosePodInterval ends an open interval at at, but never before it was
// scheduled. A closed or missing interval is left alone.
func (o ops) ClosePodInterval(ctx context.Context, podID, uid string, at time.Time) error {
	_, err := o.db.ExecContext(ctx, `UPDATE pod_gpu_intervals SET ended_at = max(?, scheduled_at)
		WHERE pod_id = ? AND pod_uid = ? AND ended_at IS NULL`, formatTime(at), podID, uid)
	if err != nil {
		return fmt.Errorf("store: close interval %s/%s: %w", podID, uid, err)
	}
	return nil
}

// ListPodIntervals returns the intervals of one cluster (clusterID set, and
// then only open ones if openOnly) or of one pod (podID set), sorted by pod
// and scheduled time.
func (o ops) ListPodIntervals(ctx context.Context, clusterID, podID string, openOnly bool) ([]PodInterval, error) {
	q := `SELECT pod_id, pod_uid, owner_id, cluster_id, node, gpus, scheduled_at, running_at, ended_at, model, pod_name
		FROM pod_gpu_intervals WHERE 1 = 1`
	var args []any
	if clusterID != "" {
		q += ` AND cluster_id = ?`
		args = append(args, clusterID)
	}
	if podID != "" {
		q += ` AND pod_id = ?`
		args = append(args, podID)
	}
	if openOnly {
		q += ` AND ended_at IS NULL`
	}
	q += ` ORDER BY pod_id, scheduled_at, pod_uid`
	rows, err := o.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list intervals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []PodInterval{}
	for rows.Next() {
		var (
			iv           PodInterval
			sched        string
			running, end sql.NullString
		)
		if err := rows.Scan(&iv.PodID, &iv.PodUID, &iv.OwnerID, &iv.ClusterID, &iv.Node, &iv.GPUs,
			&sched, &running, &end, &iv.Model, &iv.PodName); err != nil {
			return nil, err
		}
		if iv.ScheduledAt, err = parseTime(sched); err != nil {
			return nil, err
		}
		if iv.RunningAt, err = parseOptionalTime(running); err != nil {
			return nil, err
		}
		if iv.EndedAt, err = parseOptionalTime(end); err != nil {
			return nil, err
		}
		out = append(out, iv)
	}
	return out, rows.Err()
}

// ---------- settings and inventory ----------

// GetPodSettings returns a cluster's pod settings: the stored ones, or the
// defaults (MaxDiskGiB = api.DefaultPodMaxDiskGiB). ErrNotFound if the
// cluster doesn't exist.
func (o ops) GetPodSettings(ctx context.Context, clusterID string) (api.ClusterPodSettings, error) {
	if _, err := o.GetCluster(ctx, clusterID); err != nil {
		return api.ClusterPodSettings{}, err
	}
	var raw string
	err := o.db.QueryRowContext(ctx, `SELECT settings_json FROM cluster_pod_settings WHERE cluster_id = ?`, clusterID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return api.ClusterPodSettings{MaxDiskGiB: api.DefaultPodMaxDiskGiB}, nil
	}
	if err != nil {
		return api.ClusterPodSettings{}, fmt.Errorf("store: pod settings %s: %w", clusterID, err)
	}
	var s api.ClusterPodSettings
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return api.ClusterPodSettings{}, fmt.Errorf("store: pod settings %s: %w", clusterID, err)
	}
	if s.MaxDiskGiB == 0 {
		s.MaxDiskGiB = api.DefaultPodMaxDiskGiB
	}
	return s, nil
}

// SetPodSettings stores a cluster's pod settings (validated by the caller).
// When a field changes it bumps the cluster's desired revision (the settings
// change rendered objects) and, in the same transaction, records
// cluster.pod_settings_updated with by's actor and IP and the changed fields'
// JSON names (spec 13 §5). It returns the stored settings and those names.
func (o ops) SetPodSettings(ctx context.Context, clusterID string, s api.ClusterPodSettings, by api.Event) (api.ClusterPodSettings, []string, error) {
	if s.MaxDiskGiB == 0 {
		s.MaxDiskGiB = api.DefaultPodMaxDiskGiB
	}
	b, err := json.Marshal(s)
	if err != nil {
		return api.ClusterPodSettings{}, nil, fmt.Errorf("store: encode pod settings: %w", err)
	}
	var changed []string
	err = o.atomic(ctx, func(tx *Tx) error {
		old, err := tx.GetPodSettings(ctx, clusterID)
		if err != nil {
			return err
		}
		if changed = podSettingsChanges(old, s); len(changed) == 0 {
			return nil
		}
		if _, err := tx.db.ExecContext(ctx, `INSERT INTO cluster_pod_settings (cluster_id, settings_json) VALUES (?, ?)
			ON CONFLICT (cluster_id) DO UPDATE SET settings_json = excluded.settings_json`, clusterID, string(b)); err != nil {
			return fmt.Errorf("store: set pod settings %s: %w", clusterID, err)
		}
		by.ClusterID, by.EndpointID, by.PodID = clusterID, "", ""
		by.Type = EventClusterPodSettingsUpdated
		by.Message = "pod settings changed: " + strings.Join(changed, ", ")
		if _, err := tx.AddEvent(ctx, by); err != nil {
			return err
		}
		return tx.bumpRevision(ctx, clusterID)
	})
	if err != nil {
		return api.ClusterPodSettings{}, nil, err
	}
	return s, changed, nil
}

// podSettingsChanges lists the JSON names of the fields that differ.
func podSettingsChanges(old, cur api.ClusterPodSettings) []string {
	var out []string
	add := func(name string, differ bool) {
		if differ {
			out = append(out, name)
		}
	}
	add("storageClass", old.StorageClass != cur.StorageClass)
	add("maxDiskGiB", old.MaxDiskGiB != cur.MaxDiskGiB)
	add("runtimeClassName", old.RuntimeClassName != cur.RuntimeClassName)
	add("podEgressAllowCidrs", !slices.Equal(old.PodEgressAllowCIDRs, cur.PodEgressAllowCIDRs))
	add("httpProxy", old.HTTPProxy != cur.HTTPProxy)
	add("httpsProxy", old.HTTPSProxy != cur.HTTPSProxy)
	add("noProxy", old.NoProxy != cur.NoProxy)
	return out
}

// GetPodInventory returns a cluster's latest pod inventory (empty before the
// first report with one). ErrNotFound if the cluster doesn't exist.
func (o ops) GetPodInventory(ctx context.Context, clusterID string) (PodInventory, error) {
	var raw string
	err := o.db.QueryRowContext(ctx, `SELECT pod_inventory_json FROM clusters WHERE id = ?`, clusterID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return PodInventory{}, fmt.Errorf("store: cluster %s: %w", clusterID, ErrNotFound)
	}
	if err != nil {
		return PodInventory{}, fmt.Errorf("store: pod inventory %s: %w", clusterID, err)
	}
	var inv PodInventory
	if err := json.Unmarshal([]byte(raw), &inv); err != nil {
		return PodInventory{}, fmt.Errorf("store: pod inventory %s: %w", clusterID, err)
	}
	return inv, nil
}

// SetPodInventory stores a cluster's latest pod inventory.
func (o ops) SetPodInventory(ctx context.Context, clusterID string, inv PodInventory) error {
	b, err := json.Marshal(inv)
	if err != nil {
		return fmt.Errorf("store: encode pod inventory: %w", err)
	}
	res, err := o.db.ExecContext(ctx, `UPDATE clusters SET pod_inventory_json = ? WHERE id = ?`, string(b), clusterID)
	if err != nil {
		return fmt.Errorf("store: set pod inventory %s: %w", clusterID, err)
	}
	return expectOne(res, "cluster", clusterID)
}

// ---------- D8: orphaned pods ----------

// OrphansPods reports whether a user with role r has their GPU pods stopped
// and orphaned (spec 13 D8): every role that can't own pods (viewer, and any
// unknown role). It must match !auth.OwnsPods, which auth's tests check; the
// store can't import auth. Changing the role-change rule is this one line.
func OrphansPods(r api.Role) bool {
	return r != api.RoleAdmin && r != api.RoleOperator && r != api.RoleUser
}

// orphanUserPods stops and orphans every live pod of a user (spec 13 D8):
// desired stopped, orphaned=1, a revision bump for each cluster (the
// RoleBinding goes too) and a pod.orphaned event per pod. why ends the
// event message, e.g. "its owner was disabled".
func (t *Tx) orphanUserPods(ctx context.Context, userID, why string) error {
	pods, err := t.ListPods(ctx, PodFilter{OwnerID: userID})
	if err != nil {
		return err
	}
	clusters := map[string]bool{}
	for _, p := range pods {
		if p.Deleting || p.Orphaned {
			continue
		}
		if _, err := t.db.ExecContext(ctx, `UPDATE pods SET desired = ?, orphaned = 1, updated_at = ? WHERE id = ?`,
			api.PodDesiredStopped, formatTime(t.now()), p.ID); err != nil {
			return fmt.Errorf("store: orphan pod %s: %w", p.ID, err)
		}
		clusters[p.ClusterID] = true
		if _, err := t.AddPodEvent(ctx, p.ID, api.Event{
			ClusterID: p.ClusterID, Type: EventPodOrphaned, Actor: ActorSystem,
			Message: fmt.Sprintf("pod %q of %s stopped and orphaned: %s", p.Name, p.OwnerName, why),
		}); err != nil {
			return err
		}
	}
	return t.bumpAll(ctx, clusters)
}

// unorphanUserPods clears orphaned on a user's live pods, which stay
// stopped, and bumps their clusters (the RoleBinding comes back).
func (t *Tx) unorphanUserPods(ctx context.Context, userID string) error {
	pods, err := t.ListPods(ctx, PodFilter{OwnerID: userID})
	if err != nil {
		return err
	}
	clusters := map[string]bool{}
	for _, p := range pods {
		if p.Deleting || !p.Orphaned {
			continue
		}
		if _, err := t.db.ExecContext(ctx, `UPDATE pods SET orphaned = 0, updated_at = ? WHERE id = ?`,
			formatTime(t.now()), p.ID); err != nil {
			return fmt.Errorf("store: unorphan pod %s: %w", p.ID, err)
		}
		clusters[p.ClusterID] = true
	}
	return t.bumpAll(ctx, clusters)
}

func (t *Tx) bumpAll(ctx context.Context, clusters map[string]bool) error {
	ids := make([]string, 0, len(clusters))
	for id := range clusters {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := t.bumpRevision(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// ---------- scanning ----------

func scanPod(r rowScanner) (Pod, error) {
	var (
		p                         Pod
		model, desired, phase     string
		env, ports, command, args string
		sched, running            sql.NullString
		orphaned, deleting        int
		createdAt, updatedAt      string
	)
	err := r.Scan(&p.ID, &p.OwnerID, &p.OwnerProvider, &p.OwnerName, &p.ClusterID, &p.ClusterName, &p.Name,
		&p.Template, &p.Image, &model, &p.GPUProduct, &p.GPUs, &p.DiskGiB, &p.StorageClass, &p.CPU, &p.Memory,
		&env, &ports, &command, &args, &desired, &phase, &p.Message, &p.Node, &p.UID,
		&sched, &running, &p.JupyterToken, &orphaned, &deleting, &createdAt, &updatedAt)
	if err != nil {
		return Pod{}, err
	}
	p.Model, p.Desired, p.Phase = api.GPUModel(model), api.PodDesired(desired), api.PodPhase(phase)
	p.Orphaned, p.Deleting = orphaned != 0, deleting != 0
	for _, f := range []struct {
		name string
		raw  string
		dst  any
	}{{"env_json", env, &p.Env}, {"ports_json", ports, &p.Ports}, {"command_json", command, &p.Command}, {"args_json", args, &p.Args}} {
		if err := json.Unmarshal([]byte(f.raw), f.dst); err != nil {
			return Pod{}, fmt.Errorf("store: pod %s %s: %w", p.ID, f.name, err)
		}
	}
	if len(p.Env) == 0 {
		p.Env = nil
	}
	if len(p.Ports) == 0 {
		p.Ports = nil
	}
	if len(p.Command) == 0 {
		p.Command = nil
	}
	if len(p.Args) == 0 {
		p.Args = nil
	}
	if p.ScheduledAt, err = parseOptionalTime(sched); err != nil {
		return Pod{}, err
	}
	if p.RunningAt, err = parseOptionalTime(running); err != nil {
		return Pod{}, err
	}
	if p.CreatedAt, err = parseTime(createdAt); err != nil {
		return Pod{}, err
	}
	if p.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return Pod{}, err
	}
	return p, nil
}

// optionalTime is a nullable timestamp column value.
func optionalTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}
