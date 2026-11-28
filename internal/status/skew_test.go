package status

import (
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

func TestSkewMessage(t *testing.T) {
	tests := []struct {
		hub, agent string
		skew       bool
	}{
		{"v0.6.0", "v0.6.0", false},
		{"v0.6.0", "v0.6.3", false},
		{"v0.6.2", "v0.6.3-0.20261129120000-abcdef123456", false},
		{"v0.6.0", "v0.5.0", true},
		{"v0.6.0", "v0.7.1", true},
		{"v0.6.0", "v1.6.0", true},
		{"v0.6.0", "v0.5.1-0.20261129120000-abcdef123456", true},
		{"v0.6.0", "", false},        // agent older than v0.6.0 or workspace build
		{"v0.6.0", "(devel)", false}, // a header copied from build info by hand
		{"v0.6.0", "garbage", false},
		{"", "v0.5.0", false}, // hub is a workspace build
		{"(devel)", "v0.5.0", false},
	}
	for _, tt := range tests {
		got := SkewMessage(tt.hub, tt.agent)
		if !tt.skew {
			require.Empty(t, got, "hub %q agent %q", tt.hub, tt.agent)
			continue
		}
		require.Equal(t, "agent built with gpucloud-api "+tt.agent+", hub with "+tt.hub+
			": the minor versions must match; re-install the agent from the portal", got)
	}
}

// TestRecordVersionSkew: one cluster.version_skew event per change of skew,
// none while it stays the same, none when it ends or is unknown (doc 11 §5).
func TestRecordVersionSkew(t *testing.T) {
	f := newFixture(t)
	c := f.cluster("edge-1", api.ClusterConnected)
	other := f.cluster("edge-2", api.ClusterConnected)
	record := func(agentAPI string) Skew {
		t.Helper()
		sk, err := RecordVersionSkew(f.ctx, f.st, c.ID, "192.0.2.7", "v0.6.0", agentAPI)
		require.NoError(t, err)
		return sk
	}
	events := func() []api.Event {
		t.Helper()
		evs, err := f.st.ListEvents(f.ctx, store.EventFilter{Type: store.EventClusterVersionSkew})
		require.NoError(t, err)
		return evs
	}

	require.Equal(t, Skew{}, record("v0.6.1"), "same minor: nothing stored, nothing changed")
	require.Equal(t, Skew{}, record(""), "unknown: nothing")
	require.Empty(t, events())

	sk := record("v0.5.0")
	require.True(t, sk.Changed)
	require.Contains(t, sk.Message, "gpucloud-api v0.5.0, hub with v0.6.0")
	evs := events()
	require.Len(t, evs, 1)
	require.Equal(t, c.ID, evs[0].ClusterID)
	require.Equal(t, store.AgentActor(c.ID), evs[0].Actor)
	require.Equal(t, "192.0.2.7", evs[0].IP)
	require.Equal(t, sk.Message, evs[0].Message)

	for range 3 { // the agent reports every 15 s; the hub restarts
		require.Equal(t, Skew{Message: sk.Message}, record("v0.5.0"))
	}
	require.Len(t, events(), 1, "an unchanged skew writes no event")

	require.True(t, record("v0.4.2").Changed)
	require.Len(t, events(), 2, "a different skewed version is a change")

	require.Equal(t, Skew{Changed: true}, record("v0.6.0"), "skew ended")
	require.Len(t, events(), 2, "the end of a skew is logged, not recorded")
	require.Equal(t, Skew{}, record("v0.6.0"))

	require.True(t, record("v0.4.2").Changed)
	require.Len(t, events(), 3, "skewed again after it ended")

	// Other clusters keep their own state.
	sk, err := RecordVersionSkew(f.ctx, f.st, other.ID, "", "v0.6.0", "v0.4.2")
	require.NoError(t, err)
	require.True(t, sk.Changed)
	require.Len(t, events(), 4)

	// A deleted cluster: no change, no event, no error.
	require.NoError(t, f.st.DeleteCluster(f.ctx, c.ID))
	sk, err = RecordVersionSkew(f.ctx, f.st, c.ID, "", "v0.6.0", "v0.3.0")
	require.NoError(t, err)
	require.False(t, sk.Changed)
}
