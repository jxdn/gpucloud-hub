package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/jxdn/gpucloud-api/api"
)

// Event types (spec 09 §6.4).
const (
	EventClusterCreated            = "cluster.created"
	EventClusterConnected          = "cluster.connected"
	EventClusterDisconnected       = "cluster.disconnected"
	EventClusterDeleted            = "cluster.deleted"
	EventClusterApplyError         = "cluster.apply_error"
	EventClusterPodSettingsUpdated = "cluster.pod_settings_updated" // spec 13 §5: the message lists the changed fields
	EventClusterVersionSkew        = "cluster.version_skew"         // doc 11 §5: hub and agent gpucloud-api minor versions differ
	EventEndpointCreated           = "endpoint.created"
	EventEndpointPhaseChanged      = "endpoint.phase_changed"
	EventEndpointDeleteRequested   = "endpoint.delete_requested"
	EventEndpointDeleted           = "endpoint.deleted"
	EventExternalCreated           = "external_endpoint.created" // spec 12 §8
	EventExternalDeleted           = "external_endpoint.deleted"
	EventShellOpened               = "shell.opened"
	EventShellClosed               = "shell.closed"
)

// GPU pod event types (spec 13 §5.5). They carry the pod ID (AddPodEvent).
const (
	EventPodCreated         = "pod.created"
	EventPodStarted         = "pod.started"
	EventPodStopped         = "pod.stopped"
	EventPodRestarted       = "pod.restarted"
	EventPodPhaseChanged    = "pod.phase_changed"
	EventPodFailed          = "pod.failed"
	EventPodDeleteRequested = "pod.delete_requested"
	EventPodDeleted         = "pod.deleted"
	EventPodExecOpened      = "pod.exec_opened"
	EventPodExecClosed      = "pod.exec_closed"
	EventPodAdminAccess     = "pod.admin_access" // an admin who isn't the owner used exec, logs or portforward (D7)
	EventPodOrphaned        = "pod.orphaned"
	EventPodLinkOpened      = "pod.link_opened" // the owner got a browser link ticket (spec 13 §10.2)
)

// Auth event types (doc 10 §14). auth.* events are admin-only in the API.
const (
	EventAuthLoginSucceeded      = "auth.login_succeeded"
	EventAuthLoginFailed         = "auth.login_failed" // message: attempted username + provider, never the password
	EventAuthLoginDenied         = "auth.login_denied" // no access or disabled
	EventAuthLogout              = "auth.logout"
	EventAuthPasswordChanged     = "auth.password_changed"
	EventAuthBootstrapAdmin      = "auth.bootstrap_admin_created"
	EventAuthUserCreated         = "auth.user_created"
	EventAuthUserUpdated         = "auth.user_updated"
	EventAuthUserDeleted         = "auth.user_deleted"
	EventAuthPasswordReset       = "auth.password_reset"
	EventAuthRoleChanged         = "auth.role_changed"
	EventAuthUserDeprovisioned   = "auth.user_deprovisioned"
	EventAuthTokenCreated        = "auth.token_created"
	EventAuthTokenRevoked        = "auth.token_revoked"
	EventAuthProviderUnavailable = "auth.provider_unavailable"
	EventK8sRequest              = "k8s.request"
)

// ActorSystem is the actor of events the hub causes itself (doc 10 §14).
const ActorSystem = "system"

// UserActor returns the actor string for a user: "<providerId>:<username>",
// e.g. "local:admin".
func UserActor(providerID, username string) string { return providerID + ":" + username }

// AgentActor returns the actor string for a cluster's agent: "agent:<clusterId>".
func AgentActor(clusterID string) string { return "agent:" + clusterID }

// Event list limits (GET /api/v1/events, spec 09 §7.1).
const (
	DefaultEventLimit = 100
	MaxEventLimit     = 500
)

// EventFilter selects events. Empty fields match everything.
type EventFilter struct {
	ClusterID    string
	EndpointID   string
	PodID        string
	Actor        string
	Type         string
	TypePrefixes []string // if set, only types starting with one of these (an allowlist)
	Limit        int      // 0 = DefaultEventLimit; capped at MaxEventLimit
}

// AddEvent appends an event and returns it with its ID and time set.
// Actor and IP are stored as given (empty when unknown).
func (o ops) AddEvent(ctx context.Context, e api.Event) (api.Event, error) {
	return o.addEvent(ctx, e, "")
}

// AddPodEvent is AddEvent for an event about a GPU pod: it records the pod
// ID, which EventFilter.PodID matches.
func (o ops) AddPodEvent(ctx context.Context, podID string, e api.Event) (api.Event, error) {
	return o.addEvent(ctx, e, podID)
}

func (o ops) addEvent(ctx context.Context, e api.Event, podID string) (api.Event, error) {
	if podID != "" {
		e.PodID = podID
	}
	e.CreatedAt = o.now().UTC().Truncate(timeResolution)
	res, err := o.db.ExecContext(ctx,
		`INSERT INTO events (cluster_id, endpoint_id, pod_id, type, message, actor, ip, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		nullable(e.ClusterID), nullable(e.EndpointID), e.PodID, e.Type, e.Message, e.Actor, e.IP, formatTime(e.CreatedAt))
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
	q := `SELECT id, cluster_id, endpoint_id, pod_id, type, message, actor, ip, created_at FROM events WHERE 1 = 1`
	var args []any
	if f.ClusterID != "" {
		q += ` AND cluster_id = ?`
		args = append(args, f.ClusterID)
	}
	if f.EndpointID != "" {
		q += ` AND endpoint_id = ?`
		args = append(args, f.EndpointID)
	}
	if f.PodID != "" {
		q += ` AND pod_id = ?`
		args = append(args, f.PodID)
	}
	if f.Actor != "" {
		q += ` AND actor = ?`
		args = append(args, f.Actor)
	}
	if f.Type != "" {
		q += ` AND type = ?`
		args = append(args, f.Type)
	}
	if len(f.TypePrefixes) > 0 {
		// In the query, so the limit counts only matching events. Not LIKE:
		// '_' and '%' would need escaping.
		conds := make([]string, len(f.TypePrefixes))
		for i, p := range f.TypePrefixes {
			conds[i] = `substr(type, 1, ?) = ?`
			args = append(args, len(p), p)
		}
		q += ` AND (` + strings.Join(conds, ` OR `) + `)`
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
			podID                 string
			createdAt             string
		)
		if err := rows.Scan(&e.ID, &clusterID, &endpointID, &podID, &e.Type, &e.Message, &e.Actor, &e.IP, &createdAt); err != nil {
			return nil, err
		}
		e.ClusterID, e.EndpointID, e.PodID = clusterID.String, endpointID.String, podID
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
