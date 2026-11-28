package status

import (
	"context"
	"fmt"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/version"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Skew is the outcome of RecordVersionSkew.
type Skew struct {
	Message string // "" when the minor versions match or either version is unknown
	Changed bool   // Message differs from the one stored before; an event was written if Message != ""
}

// SkewMessage compares the gpucloud-api versions of the hub and an agent
// (doc 11 §5: they must have the same minor version). It returns "" when they
// match or when either is unknown (empty, "(devel)" or malformed), so
// workspace builds and agents older than gpucloud-api v0.6.0 never warn.
// agentAPI must already be safe to store (printable, bounded).
func SkewMessage(hubAPI, agentAPI string) string {
	hub, agent := version.APIMinor(hubAPI), version.APIMinor(agentAPI)
	if hub == "" || agent == "" || hub == agent {
		return ""
	}
	return fmt.Sprintf("agent built with gpucloud-api %s, hub with %s: the minor versions must match; re-install the agent from the portal",
		agentAPI, hubAPI)
}

// RecordVersionSkew stores the skew between hubAPI and agentAPI for the
// cluster and, when it changed to a new non-empty value, writes a
// cluster.version_skew event with the agent as actor, in one transaction.
// The hub calls it on every tunnel connect and status report; because only a
// change writes an event, an agent reporting every 15 s, a reconnect or a hub
// restart adds no duplicates. A deleted cluster is no change and no error.
func RecordVersionSkew(ctx context.Context, s *store.Store, clusterID, ip, hubAPI, agentAPI string) (Skew, error) {
	sk := Skew{Message: SkewMessage(hubAPI, agentAPI)}
	err := s.InTx(ctx, func(tx *store.Tx) error {
		changed, err := tx.SetVersionSkew(ctx, clusterID, sk.Message)
		if err != nil {
			return err
		}
		sk.Changed = changed
		if !changed || sk.Message == "" {
			return nil
		}
		_, err = tx.AddEvent(ctx, api.Event{
			ClusterID: clusterID, Type: store.EventClusterVersionSkew, Message: sk.Message,
			Actor: store.AgentActor(clusterID), IP: ip,
		})
		return err
	})
	if err != nil {
		return Skew{}, err
	}
	return sk, nil
}
