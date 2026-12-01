package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jxdn/gpucloud-api/api"
)

// Cluster is a cluster row: the API view plus fields the API never returns.
type Cluster struct {
	api.Cluster
	TokenHash       string // hex(sha256(agent token)); compare with subtle.ConstantTimeCompare
	DesiredRevision int64
	AppliedRevision int64
	ApplyError      string
}

// NewCluster is the input to CreateCluster. The caller generates the ID and
// token (package ids) and passes only the token's hash.
type NewCluster struct {
	ID        string
	Name      string
	TokenHash string
}

// ClusterFacts is what an agent status report says about its cluster (spec 09 §9.4 step 1).
type ClusterFacts struct {
	AgentVersion      string
	KubernetesVersion string
	NodeCount         int
	GPUAllocatable    int
	AppliedRevision   int64
	ApplyError        string
}

const clusterCols = `id, name, token_hash, status, kubernetes_version, node_count, gpu_allocatable,
	agent_version, desired_revision, applied_revision, apply_error, last_seen_at, created_at`

// CreateCluster inserts a cluster in status Pending. A duplicate name returns ErrConflict.
func (o ops) CreateCluster(ctx context.Context, c NewCluster) (Cluster, error) {
	_, err := o.db.ExecContext(ctx,
		`INSERT INTO clusters (id, name, token_hash, status, created_at) VALUES (?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.TokenHash, api.ClusterPending, formatTime(o.now()))
	if isUniqueViolation(err) {
		return Cluster{}, fmt.Errorf("store: cluster %q: %w", c.Name, ErrConflict)
	}
	if err != nil {
		return Cluster{}, fmt.Errorf("store: create cluster: %w", err)
	}
	return o.GetCluster(ctx, c.ID)
}

// GetCluster returns the cluster with this ID, or ErrNotFound.
func (o ops) GetCluster(ctx context.Context, id string) (Cluster, error) {
	row := o.db.QueryRowContext(ctx, `SELECT `+clusterCols+` FROM clusters WHERE id = ?`, id)
	return scanClusterRow(row, id)
}

// GetClusterByName returns the cluster with this name, or ErrNotFound.
func (o ops) GetClusterByName(ctx context.Context, name string) (Cluster, error) {
	row := o.db.QueryRowContext(ctx, `SELECT `+clusterCols+` FROM clusters WHERE name = ?`, name)
	return scanClusterRow(row, name)
}

// ListClusters returns every cluster, sorted by name.
func (o ops) ListClusters(ctx context.Context) ([]Cluster, error) {
	rows, err := o.db.QueryContext(ctx, `SELECT `+clusterCols+` FROM clusters ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: list clusters: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Cluster{}
	for rows.Next() {
		c, err := scanCluster(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCluster deletes the cluster; its endpoints, GPU pods, pod settings
// and pod ops go with it (ON DELETE CASCADE). Events and the GPU-hour
// ledger are kept; its open intervals are closed now first (spec 13 §5.6).
// Returns ErrNotFound if there is no such cluster.
func (o ops) DeleteCluster(ctx context.Context, id string) error {
	return o.atomic(ctx, func(tx *Tx) error {
		if _, err := tx.db.ExecContext(ctx, `UPDATE pod_gpu_intervals SET ended_at = max(?, scheduled_at)
			WHERE cluster_id = ? AND ended_at IS NULL`, formatTime(tx.now()), id); err != nil {
			return fmt.Errorf("store: close intervals of cluster %s: %w", id, err)
		}
		if _, err := tx.db.ExecContext(ctx, `UPDATE pod_disk_intervals SET ended_at = max(?, started_at)
			WHERE cluster_id = ? AND ended_at IS NULL`, formatTime(tx.now()), id); err != nil {
			return fmt.Errorf("store: close disk intervals of cluster %s: %w", id, err)
		}
		res, err := tx.db.ExecContext(ctx, `DELETE FROM clusters WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("store: delete cluster %s: %w", id, err)
		}
		return expectOne(res, "cluster", id)
	})
}

// SetClusterStatus records a tunnel connect or disconnect.
func (o ops) SetClusterStatus(ctx context.Context, id string, status api.ClusterStatus) error {
	res, err := o.db.ExecContext(ctx, `UPDATE clusters SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("store: set cluster %s status: %w", id, err)
	}
	return expectOne(res, "cluster", id)
}

// DisconnectAll marks every Connected cluster Disconnected and returns how
// many there were. The hub calls it at startup: tunnel sessions don't survive
// a restart, so a Connected status left by the previous process is stale.
func (o ops) DisconnectAll(ctx context.Context) (int64, error) {
	res, err := o.db.ExecContext(ctx, `UPDATE clusters SET status = ? WHERE status = ?`,
		api.ClusterDisconnected, api.ClusterConnected)
	if err != nil {
		return 0, fmt.Errorf("store: disconnect all clusters: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: disconnect all clusters: %w", err)
	}
	return n, nil
}

// UpdateClusterFacts stores an agent status report and sets last_seen_at to now.
func (o ops) UpdateClusterFacts(ctx context.Context, id string, f ClusterFacts) error {
	res, err := o.db.ExecContext(ctx, `UPDATE clusters SET
		agent_version = ?, kubernetes_version = ?, node_count = ?, gpu_allocatable = ?,
		applied_revision = ?, apply_error = ?, last_seen_at = ?
		WHERE id = ?`,
		f.AgentVersion, f.KubernetesVersion, f.NodeCount, f.GPUAllocatable,
		f.AppliedRevision, f.ApplyError, formatTime(o.now()), id)
	if err != nil {
		return fmt.Errorf("store: update cluster %s facts: %w", id, err)
	}
	return expectOne(res, "cluster", id)
}

// SetVersionSkew stores the cluster's gpucloud-api version skew (doc 11 §5;
// "" = none or unknown) and reports whether it differs from the stored one.
// A cluster that no longer exists reports no change.
func (o ops) SetVersionSkew(ctx context.Context, id, skew string) (changed bool, err error) {
	res, err := o.db.ExecContext(ctx,
		`UPDATE clusters SET version_skew = ? WHERE id = ? AND version_skew != ?`, skew, id, skew)
	if err != nil {
		return false, fmt.Errorf("store: set cluster %s version skew: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: set cluster %s version skew: %w", id, err)
	}
	return n > 0, nil
}

// DesiredRevision returns the cluster's current desired-state revision.
func (o ops) DesiredRevision(ctx context.Context, clusterID string) (int64, error) {
	var rev int64
	err := o.db.QueryRowContext(ctx, `SELECT desired_revision FROM clusters WHERE id = ?`, clusterID).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("store: cluster %s: %w", clusterID, ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("store: desired revision %s: %w", clusterID, err)
	}
	return rev, nil
}

// bumpRevision increments desired_revision and queues a change notification.
// Returns ErrNotFound if the cluster doesn't exist.
func (t *Tx) bumpRevision(ctx context.Context, clusterID string) error {
	res, err := t.db.ExecContext(ctx,
		`UPDATE clusters SET desired_revision = desired_revision + 1 WHERE id = ?`, clusterID)
	if err != nil {
		return fmt.Errorf("store: bump revision %s: %w", clusterID, err)
	}
	if err := expectOne(res, "cluster", clusterID); err != nil {
		return err
	}
	t.markChanged(clusterID)
	return nil
}

func scanClusterRow(row *sql.Row, key string) (Cluster, error) {
	c, err := scanCluster(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Cluster{}, fmt.Errorf("store: cluster %s: %w", key, ErrNotFound)
	}
	return c, err
}

func scanCluster(r rowScanner) (Cluster, error) {
	var (
		c         Cluster
		status    string
		lastSeen  sql.NullString
		createdAt string
	)
	err := r.Scan(&c.ID, &c.Name, &c.TokenHash, &status, &c.KubernetesVersion, &c.NodeCount, &c.GPUAllocatable,
		&c.AgentVersion, &c.DesiredRevision, &c.AppliedRevision, &c.ApplyError, &lastSeen, &createdAt)
	if err != nil {
		return Cluster{}, err
	}
	c.Status = api.ClusterStatus(status)
	if c.CreatedAt, err = parseTime(createdAt); err != nil {
		return Cluster{}, err
	}
	if lastSeen.Valid {
		t, err := parseTime(lastSeen.String)
		if err != nil {
			return Cluster{}, err
		}
		c.LastSeenAt = &t
	}
	return c, nil
}
