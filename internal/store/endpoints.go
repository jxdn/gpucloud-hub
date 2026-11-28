package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jxdn/gpucloud-api/api"
)

// Messages on new endpoints (spec 09 §7.2, §9.4): MsgWaitingForAgent while the
// cluster's agent is connected, MsgClusterNotConnected otherwise.
const (
	MsgWaitingForAgent     = "waiting for agent"
	MsgClusterNotConnected = "cluster is not connected; will deploy when it reconnects"
)

// ErrStillDeleting is returned, together with ErrConflict, by CreateEndpoint
// when the name belongs to an endpoint of the cluster that is still being
// deleted. Both would render the same Deployment, whose selector (the
// endpoint ID) can't change, so the name stays taken until the agent has
// pruned the old objects and the row is gone.
var ErrStillDeleting = errors.New("still being deleted")

// Endpoint is an endpoint row: the API view plus the deleting flag.
// URL is left empty; the server fills it from HUB_PUBLIC_URL.
type Endpoint struct {
	api.InferenceEndpoint
	Deleting bool // excluded from desired state, waiting for the agent to prune it
}

// NewEndpoint is the input to CreateEndpoint, after validation and defaults
// (GPUs and Replicas are the effective values).
type NewEndpoint struct {
	ID        string
	ClusterID string
	Name      string
	Runtime   string
	Model     string
	GPUs      int
	Replicas  int
	CPU       string
	Memory    string
	ExtraArgs []string
	Env       map[string]string
}

// EndpointStatusUpdate is the agent's latest view of one endpoint.
type EndpointStatusUpdate struct {
	Phase         api.EndpointPhase
	ReadyReplicas int
	Message       string
}

const endpointSelect = `SELECT e.id, e.cluster_id, c.name, e.name, e.runtime, e.model, e.gpus, e.replicas,
	e.cpu, e.memory, e.extra_args_json, e.env_json, e.phase, e.message, e.ready_replicas, e.deleting,
	e.created_at, e.updated_at
	FROM endpoints e JOIN clusters c ON c.id = e.cluster_id`

// CreateEndpoint inserts an endpoint in phase Pending and bumps the cluster's
// desired revision in the same transaction (spec 09 §6.5). Returns ErrNotFound
// if the cluster doesn't exist and ErrConflict if an endpoint in the cluster
// already has the name, also while that one is being deleted (then the error
// also matches ErrStillDeleting).
func (o ops) CreateEndpoint(ctx context.Context, e NewEndpoint) (Endpoint, error) {
	extraArgs, err := marshalJSON(e.ExtraArgs, "[]")
	if err != nil {
		return Endpoint{}, err
	}
	env, err := marshalJSON(e.Env, "{}")
	if err != nil {
		return Endpoint{}, err
	}

	var out Endpoint
	err = o.atomic(ctx, func(tx *Tx) error {
		c, err := tx.GetCluster(ctx, e.ClusterID)
		if err != nil {
			return err
		}
		var deleting bool
		err = tx.db.QueryRowContext(ctx, `SELECT deleting FROM endpoints WHERE cluster_id = ? AND name = ? AND deleting = 1 LIMIT 1`,
			e.ClusterID, e.Name).Scan(&deleting)
		switch {
		case err == nil:
			return fmt.Errorf("store: endpoint %q in cluster %s: %w (%w)", e.Name, c.Name, ErrConflict, ErrStillDeleting)
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("store: check endpoint name: %w", err)
		}
		msg := MsgWaitingForAgent
		if c.Status != api.ClusterConnected {
			msg = MsgClusterNotConnected
		}
		now := formatTime(tx.now())
		_, err = tx.db.ExecContext(ctx, `INSERT INTO endpoints
			(id, cluster_id, name, runtime, model, gpus, replicas, cpu, memory, extra_args_json, env_json,
			 phase, message, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, e.ClusterID, e.Name, e.Runtime, e.Model, e.GPUs, e.Replicas, e.CPU, e.Memory, extraArgs, env,
			api.PhasePending, msg, now, now)
		if isUniqueViolation(err) {
			return fmt.Errorf("store: endpoint %q in cluster %s: %w", e.Name, c.Name, ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("store: create endpoint: %w", err)
		}
		if err := tx.bumpRevision(ctx, e.ClusterID); err != nil {
			return err
		}
		out, err = tx.GetEndpoint(ctx, e.ID)
		return err
	})
	return out, err
}

// GetEndpoint returns the endpoint with this ID (deleting or not), or ErrNotFound.
func (o ops) GetEndpoint(ctx context.Context, id string) (Endpoint, error) {
	e, err := scanEndpoint(o.db.QueryRowContext(ctx, endpointSelect+` WHERE e.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Endpoint{}, fmt.Errorf("store: endpoint %s: %w", id, ErrNotFound)
	}
	return e, err
}

// ListEndpoints returns the endpoints of one cluster, or of all clusters when
// clusterID is empty, including deleting ones. Sorted by cluster name, then
// endpoint name, then creation time.
func (o ops) ListEndpoints(ctx context.Context, clusterID string) ([]Endpoint, error) {
	q := endpointSelect
	var args []any
	if clusterID != "" {
		q += ` WHERE e.cluster_id = ?`
		args = append(args, clusterID)
	}
	q += ` ORDER BY c.name, e.name, e.created_at, e.id`
	rows, err := o.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list endpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Endpoint{}
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// MarkEndpointDeleting starts deleting an endpoint (spec 09 §6.5): it sets
// deleting=1 and phase Deleting and bumps the cluster's desired revision, so
// the agent prunes the objects. If the cluster has never connected (status
// Pending) nothing was ever deployed, so the row is hard-deleted at once and
// hardDeleted is true.
//
// Calling it again on an endpoint already being deleted changes nothing.
// The returned endpoint is in phase Deleting either way.
func (o ops) MarkEndpointDeleting(ctx context.Context, id string) (e Endpoint, hardDeleted bool, err error) {
	err = o.atomic(ctx, func(tx *Tx) error {
		e, err = tx.GetEndpoint(ctx, id)
		if err != nil {
			return err
		}
		if e.Deleting {
			return nil
		}
		c, err := tx.GetCluster(ctx, e.ClusterID)
		if err != nil {
			return err
		}
		now := tx.now()
		if c.Status == api.ClusterPending {
			if _, err := tx.db.ExecContext(ctx, `DELETE FROM endpoints WHERE id = ?`, id); err != nil {
				return fmt.Errorf("store: delete endpoint %s: %w", id, err)
			}
			hardDeleted = true
		} else {
			if _, err := tx.db.ExecContext(ctx,
				`UPDATE endpoints SET deleting = 1, phase = ?, updated_at = ? WHERE id = ?`,
				api.PhaseDeleting, formatTime(now), id); err != nil {
				return fmt.Errorf("store: mark endpoint %s deleting: %w", id, err)
			}
		}
		if err := tx.bumpRevision(ctx, e.ClusterID); err != nil {
			return err
		}
		e.Deleting = true
		e.Phase = api.PhaseDeleting
		e.UpdatedAt = now.UTC().Truncate(timeResolution)
		return nil
	})
	if err != nil {
		return Endpoint{}, false, err
	}
	return e, hardDeleted, nil
}

// HardDeleteEndpoint removes an endpoint row that is marked deleting, once the
// agent no longer reports its objects (spec 09 §9.4 step 3). Live endpoints
// are never removed: they return ErrNotFound.
func (o ops) HardDeleteEndpoint(ctx context.Context, id string) error {
	res, err := o.db.ExecContext(ctx, `DELETE FROM endpoints WHERE id = ? AND deleting = 1`, id)
	if err != nil {
		return fmt.Errorf("store: hard delete endpoint %s: %w", id, err)
	}
	return expectOne(res, "deleting endpoint", id)
}

// UpdateEndpointStatus stores the agent's view of a live endpoint (spec 09 §9.4
// step 2). updated_at only moves when phase, ready replicas or message change.
// Endpoints being deleted keep phase Deleting and are left alone. Returns
// ErrNotFound if no such endpoint exists.
func (o ops) UpdateEndpointStatus(ctx context.Context, id string, st EndpointStatusUpdate) error {
	res, err := o.db.ExecContext(ctx, `UPDATE endpoints SET
		updated_at = CASE WHEN phase <> ?1 OR ready_replicas <> ?2 OR message <> ?3 THEN ?4 ELSE updated_at END,
		phase = ?1, ready_replicas = ?2, message = ?3
		WHERE id = ?5 AND deleting = 0`,
		st.Phase, st.ReadyReplicas, st.Message, formatTime(o.now()), id)
	if err != nil {
		return fmt.Errorf("store: update endpoint %s status: %w", id, err)
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	// No live row matched: either it is being deleted (fine) or it doesn't exist.
	if _, err := o.GetEndpoint(ctx, id); err != nil {
		return err
	}
	return nil
}

func scanEndpoint(r rowScanner) (Endpoint, error) {
	var (
		e                    Endpoint
		phase                string
		extraArgs, env       string
		deleting             int
		createdAt, updatedAt string
	)
	err := r.Scan(&e.ID, &e.ClusterID, &e.ClusterName, &e.Name, &e.Runtime, &e.Model, &e.GPUs, &e.Replicas,
		&e.CPU, &e.Memory, &extraArgs, &env, &phase, &e.Message, &e.ReadyReplicas, &deleting,
		&createdAt, &updatedAt)
	if err != nil {
		return Endpoint{}, err
	}
	e.Phase = api.EndpointPhase(phase)
	e.Deleting = deleting != 0
	if err := json.Unmarshal([]byte(extraArgs), &e.ExtraArgs); err != nil {
		return Endpoint{}, fmt.Errorf("store: endpoint %s extra_args_json: %w", e.ID, err)
	}
	if err := json.Unmarshal([]byte(env), &e.Env); err != nil {
		return Endpoint{}, fmt.Errorf("store: endpoint %s env_json: %w", e.ID, err)
	}
	if len(e.ExtraArgs) == 0 {
		e.ExtraArgs = nil
	}
	if len(e.Env) == 0 {
		e.Env = nil
	}
	if e.CreatedAt, err = parseTime(createdAt); err != nil {
		return Endpoint{}, err
	}
	if e.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return Endpoint{}, err
	}
	return e, nil
}

// marshalJSON encodes v, using empty for nil or empty values so columns never hold "null".
func marshalJSON[T []string | map[string]string](v T, empty string) (string, error) {
	if len(v) == 0 {
		return empty, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("store: encode json: %w", err)
	}
	return string(b), nil
}
