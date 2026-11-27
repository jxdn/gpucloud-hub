package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jxdn/gpucloud-api/api"
)

// Event types (spec 09 §6.4).
const (
	EventClusterCreated          = "cluster.created"
	EventClusterConnected        = "cluster.connected"
	EventClusterDisconnected     = "cluster.disconnected"
	EventClusterDeleted          = "cluster.deleted"
	EventClusterApplyError       = "cluster.apply_error"
	EventEndpointCreated         = "endpoint.created"
	EventEndpointPhaseChanged    = "endpoint.phase_changed"
	EventEndpointDeleteRequested = "endpoint.delete_requested"
	EventEndpointDeleted         = "endpoint.deleted"
	EventShellOpened             = "shell.opened"
	EventShellClosed             = "shell.closed"
)

// Event list limits (GET /api/v1/events, spec 09 §7.1).
const (
	DefaultEventLimit = 100
	MaxEventLimit     = 500
)

// EventFilter selects events. Empty fields match everything.
type EventFilter struct {
	ClusterID  string
	EndpointID string
	Limit      int // 0 = DefaultEventLimit; capped at MaxEventLimit
}

// AddEvent appends an event and returns it with its ID and time set.
func (o ops) AddEvent(ctx context.Context, e api.Event) (api.Event, error) {
	e.CreatedAt = o.now().UTC().Truncate(timeResolution)
	res, err := o.db.ExecContext(ctx,
		`INSERT INTO events (cluster_id, endpoint_id, type, message, created_at) VALUES (?, ?, ?, ?, ?)`,
		nullable(e.ClusterID), nullable(e.EndpointID), e.Type, e.Message, formatTime(e.CreatedAt))
	if err != nil {
		return api.Event{}, fmt.Errorf("store: add event: %w", err)
	}
	if e.ID, err = res.LastInsertId(); err != nil {
		return api.Event{}, err
	}
	return e, nil
}

// ListEvents returns matching events, newest first.
func (o ops) ListEvents(ctx context.Context, f EventFilter) ([]api.Event, error) {
	limit := f.Limit
	switch {
	case limit <= 0:
		limit = DefaultEventLimit
	case limit > MaxEventLimit:
		limit = MaxEventLimit
	}
	q := `SELECT id, cluster_id, endpoint_id, type, message, created_at FROM events WHERE 1 = 1`
	var args []any
	if f.ClusterID != "" {
		q += ` AND cluster_id = ?`
		args = append(args, f.ClusterID)
	}
	if f.EndpointID != "" {
		q += ` AND endpoint_id = ?`
		args = append(args, f.EndpointID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := o.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []api.Event{}
	for rows.Next() {
		var (
			e                     api.Event
			clusterID, endpointID sql.NullString
			createdAt             string
		)
		if err := rows.Scan(&e.ID, &clusterID, &endpointID, &e.Type, &e.Message, &createdAt); err != nil {
			return nil, err
		}
		e.ClusterID, e.EndpointID = clusterID.String, endpointID.String
		if e.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
