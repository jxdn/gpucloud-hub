package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/tunnel"

	"github.com/jxdn/gpucloud-hub/internal/status"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

const (
	tunnelStatusTimeout = 5 * time.Second // per status write on connect or disconnect
	maxReportedVersion  = api.MaxAgentVersionLen
)

// agentTunnel handles GET /agent/v1/tunnel (spec 09 §9.1, hub side): it
// upgrades the authenticated agent's request to the tunnel, registers the
// session (closing an older one), marks the cluster Connected, and blocks
// until the session ends, then marks it Disconnected unless a newer session
// has taken over. The handler must keep running for the whole session: the
// connection lives on the request's context (spec 09 §14).
func (s *Server) agentTunnel(w http.ResponseWriter, r *http.Request) {
	clusterID := agentCluster(r.Context())
	version := cleanVersion(r.Header.Get(tunnel.HeaderAgentVersion))
	apiVersion := cleanVersion(r.Header.Get(tunnel.HeaderAPIVersion))
	ip := s.clientIP(r)
	log := s.log.With(slog.String("cluster_id", clusterID), slog.String("request_id", RequestID(r.Context())))

	sess, err := tunnel.Serve(w, r, tunnel.ServeOptions{Logger: log})
	if err != nil {
		log.Warn("tunnel upgrade failed", slog.Any("error", err)) // Serve already answered
		return
	}
	s.tunnels.Put(clusterID, sess, func() {
		s.recordTunnel(r.Context(), log, clusterID, api.ClusterConnected, ip, version)
	})
	log.Info("agent tunnel open", slog.String("agent_version", version), slog.String("api_version", apiVersion),
		slog.String("remote", ip))
	s.checkVersionSkew(r.Context(), log, clusterID, ip, apiVersion)

	<-sess.Done()

	if s.tunnels.Remove(clusterID, sess, func() {
		s.recordTunnel(r.Context(), log, clusterID, api.ClusterDisconnected, ip, version)
	}) {
		log.Info("agent tunnel closed")
	} else {
		log.Info("agent tunnel replaced by a newer connection")
	}
}

// recordTunnel sets the cluster's status and, if it changed, records
// cluster.connected or cluster.disconnected with the agent as actor
// (doc 10 §14). A cluster deleted meanwhile is not an error.
func (s *Server) recordTunnel(ctx context.Context, log *slog.Logger, clusterID string, status api.ClusterStatus, ip, version string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tunnelStatusTimeout)
	defer cancel()
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		c, err := tx.GetCluster(ctx, clusterID)
		if err != nil {
			return err
		}
		if c.Status == status {
			return nil
		}
		if err := tx.SetClusterStatus(ctx, clusterID, status); err != nil {
			return err
		}
		ev := api.Event{ClusterID: clusterID, Actor: store.AgentActor(clusterID), IP: ip}
		if status == api.ClusterConnected {
			ev.Type, ev.Message = store.EventClusterConnected, "agent connected"
			if version != "" {
				ev.Message += " (version " + version + ")"
			}
		} else {
			ev.Type, ev.Message = store.EventClusterDisconnected, "agent disconnected"
		}
		_, err = tx.AddEvent(ctx, ev)
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		log.Debug("cluster deleted; status not recorded", slog.String("status", string(status)))
	case err != nil:
		log.Error("recording tunnel status failed", slog.String("status", string(status)), slog.Any("error", err))
	}
}

// checkVersionSkew compares the agent's gpucloud-api version with the hub's
// (doc 11 §5) and, when the skew changed, logs it; status.RecordVersionSkew
// writes the cluster.version_skew event. A skew never refuses the agent.
// Called on tunnel connect and on every status report.
func (s *Server) checkVersionSkew(ctx context.Context, log *slog.Logger, clusterID, ip, agentAPI string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tunnelStatusTimeout)
	defer cancel()
	sk, err := status.RecordVersionSkew(ctx, s.store, clusterID, ip, s.apiVersion, agentAPI)
	switch {
	case err != nil:
		log.Error("recording version skew failed", slog.Any("error", err))
	case !sk.Changed:
	case sk.Message != "":
		log.Warn("hub and agent gpucloud-api minor versions differ; the agent stays connected",
			slog.String("hub_api_version", s.apiVersion), slog.String("agent_api_version", agentAPI))
	default:
		log.Info("hub and agent gpucloud-api versions no longer skewed",
			slog.String("hub_api_version", s.apiVersion), slog.String("agent_api_version", agentAPI))
	}
}

// cleanVersion keeps a reported agent version safe to store and show.
func cleanVersion(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > maxReportedVersion || strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return ""
	}
	return v
}

// closeTunnels ends every tunnel session and waits, up to grace, until their
// handlers have removed them and recorded the disconnects (hub shutdown).
func (s *Server) closeTunnels(grace time.Duration) {
	s.tunnels.CloseAll()
	deadline := time.Now().Add(grace)
	for s.tunnels.Len() > 0 {
		if time.Now().After(deadline) {
			s.log.Warn("tunnel handlers still running after shutdown", slog.Int("sessions", s.tunnels.Len()))
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
