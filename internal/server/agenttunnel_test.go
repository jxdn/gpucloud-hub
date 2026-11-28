package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// fakeAgent is a real tunnel client (tunnel.Dial) serving a stub handler,
// standing in for gpucloud-agent (spec 11 §2.1).
type fakeAgent struct {
	connects atomic.Int32
	stop     func()
}

func startFakeAgent(t *testing.T, h *testHub, clusterID, token string) *fakeAgent {
	t.Helper()
	return startFakeAgentWith(t, h, clusterID, token, nil)
}

// startFakeAgentWith also serves extra (if not nil) for every path but /healthz.
func startFakeAgentWith(t *testing.T, h *testHub, clusterID, token string, extra http.Handler) *fakeAgent {
	t.Helper()
	return startFakeAgentFull(t, h, clusterID, token, extra, "")
}

// startFakeAgentAPI also sends apiVersion as the agent's gpucloud-api version.
func startFakeAgentAPI(t *testing.T, h *testHub, clusterID, token, apiVersion string) *fakeAgent {
	t.Helper()
	return startFakeAgentFull(t, h, clusterID, token, nil, apiVersion)
}

func startFakeAgentFull(t *testing.T, h *testHub, clusterID, token string, extra http.Handler, apiVersion string) *fakeAgent {
	t.Helper()
	a := &fakeAgent{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "agent ok") })
	if extra != nil {
		mux.Handle("/", extra)
	}
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+token)
	hdr.Set(tunnel.HeaderClusterID, clusterID)
	hdr.Set(tunnel.HeaderAgentVersion, "v0.3.0-test")
	if apiVersion != "" {
		hdr.Set(tunnel.HeaderAPIVersion, apiVersion)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tunnel.Dial(ctx, h.http.URL, hdr, mux, tunnel.DialOptions{
			AllowInsecure: true, // the test hub speaks plain http; TLS is tested in gpucloud-api
			OnConnect:     func() { a.connects.Add(1) },
			Logger:        slog.New(slog.DiscardHandler),
		})
	}()
	var once sync.Once
	a.stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Error("fake agent did not stop")
			}
		})
	}
	t.Cleanup(a.stop)
	return a
}

func (h *testHub) waitStatus(t *testing.T, clusterID string, want api.ClusterStatus, within time.Duration) {
	t.Helper()
	require.Eventually(t, func() bool {
		c, err := h.st.GetCluster(context.Background(), clusterID)
		return err == nil && c.Status == want
	}, within, 5*time.Millisecond, "cluster status never became %s", want)
}

func (h *testHub) agentGet(t *testing.T, clusterID, path string) (int, string) {
	t.Helper()
	tr, ok := h.srv.tunnels.Transport(clusterID)
	require.True(t, ok, "no tunnel for %s", clusterID)
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get("http://agent" + path)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

// T07 accept 1, 2 and 6: connect → Connected and cluster.connected; the hub
// reaches the agent's /healthz through the registry; closing the agent →
// Disconnected within 2 s; reconnecting → Connected again.
func TestTunnelConnectDisconnectReconnect(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	id := c.Cluster.ID

	agent := startFakeAgent(t, h, id, c.Token)
	h.waitStatus(t, id, api.ClusterConnected, 5*time.Second)
	evs := h.events(t, store.EventClusterConnected)
	require.Len(t, evs, 1)
	require.Equal(t, id, evs[0].ClusterID)
	require.Equal(t, store.AgentActor(id), evs[0].Actor)
	require.Equal(t, "agent connected (version v0.3.0-test)", evs[0].Message)
	require.NotEmpty(t, evs[0].IP)

	code, body := h.agentGet(t, id, "/healthz")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "agent ok", body)

	start := time.Now()
	agent.stop()
	h.waitStatus(t, id, api.ClusterDisconnected, 2*time.Second)
	t.Logf("Disconnected after %v", time.Since(start))
	evs = h.events(t, store.EventClusterDisconnected)
	require.Len(t, evs, 1)
	require.Equal(t, store.AgentActor(id), evs[0].Actor)
	require.Eventually(t, func() bool { return h.srv.tunnels.Len() == 0 }, 2*time.Second, 5*time.Millisecond)
	_, ok := h.srv.tunnels.Transport(id)
	require.False(t, ok)

	startFakeAgent(t, h, id, c.Token)
	h.waitStatus(t, id, api.ClusterConnected, 5*time.Second)
	require.Len(t, h.events(t, store.EventClusterConnected), 2)
	code, _ = h.agentGet(t, id, "/healthz")
	require.Equal(t, http.StatusOK, code)

	require.NotContains(t, h.logs.String(), c.Token, "the token is never logged")
}

// T07 accept 6: a duplicate connection closes the old session; the cluster
// stays Connected and no disconnect is recorded for the replaced session.
func TestTunnelDuplicateReplacesOld(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	id := c.Cluster.ID

	startFakeAgent(t, h, id, c.Token)
	h.waitStatus(t, id, api.ClusterConnected, 5*time.Second)
	first, ok := h.srv.tunnels.Get(id)
	require.True(t, ok)

	second := startFakeAgent(t, h, id, c.Token)
	require.Eventually(t, func() bool { return second.connects.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	select {
	case <-first.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the old session was not closed")
	}
	cur, ok := h.srv.tunnels.Get(id)
	require.True(t, ok)
	require.NotSame(t, first, cur)
	require.Equal(t, 1, h.srv.tunnels.Len())

	got, err := h.st.GetCluster(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, api.ClusterConnected, got.Status)
	require.Empty(t, h.events(t, store.EventClusterDisconnected))
	require.Len(t, h.events(t, store.EventClusterConnected), 1, "still connected: no second event")
}

// T07 accept 7: a wrong token is 401 and registers no session.
func TestTunnelWrongToken(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	other := h.createCluster(t, "edge-2")
	upgrade := []string{"Connection", "Upgrade", "Upgrade", "websocket", "Sec-WebSocket-Version", "13", "Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ=="}

	for name, hdr := range map[string][]string{
		"wrong token":     {"Authorization", "Bearer " + ids.NewToken(), tunnel.HeaderClusterID, c.Cluster.ID},
		"other's token":   {"Authorization", "Bearer " + other.Token, tunnel.HeaderClusterID, c.Cluster.ID},
		"no cluster ID":   {"Authorization", "Bearer " + c.Token},
		"user API token":  {"Authorization", "Bearer " + h.adminToken, tunnel.HeaderClusterID, c.Cluster.ID},
		"no credentials":  nil,
		"unknown cluster": {"Authorization", "Bearer " + c.Token, tunnel.HeaderClusterID, ids.NewClusterID()},
	} {
		resp := h.send(t, http.MethodGet, "/agent/v1/tunnel", "", append(hdr, upgrade...)...)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
	}

	// A real agent with a wrong token keeps being refused and never registers.
	agent := startFakeAgent(t, h, c.Cluster.ID, ids.NewToken())
	time.Sleep(200 * time.Millisecond)
	require.Zero(t, agent.connects.Load())
	require.Zero(t, h.srv.tunnels.Len())
	got, err := h.st.GetCluster(context.Background(), c.Cluster.ID)
	require.NoError(t, err)
	require.Equal(t, api.ClusterPending, got.Status)
	require.Empty(t, h.events(t, store.EventClusterConnected))
}

// The tunnel route only upgrades: a plain GET with good credentials fails
// without registering anything.
func TestTunnelNeedsUpgrade(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	resp := h.send(t, http.MethodGet, "/agent/v1/tunnel", "", "Authorization", "Bearer "+c.Token, tunnel.HeaderClusterID, c.Cluster.ID)
	require.Equal(t, http.StatusUpgradeRequired, resp.StatusCode)
	require.Zero(t, h.srv.tunnels.Len())
	require.Contains(t, h.logs.String(), "tunnel upgrade failed")
}

// Deleting a cluster closes its session; the deleted cluster records no
// disconnect and its agent can't come back.
func TestDeleteClusterClosesTunnel(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	agent := startFakeAgent(t, h, c.Cluster.ID, c.Token)
	h.waitStatus(t, c.Cluster.ID, api.ClusterConnected, 5*time.Second)
	sess, ok := h.srv.tunnels.Get(c.Cluster.ID)
	require.True(t, ok)

	resp := h.do(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	select {
	case <-sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel not closed on delete")
	}
	require.Eventually(t, func() bool { return h.srv.tunnels.Len() == 0 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, int32(1), agent.connects.Load(), "the agent can't reconnect")
	require.Empty(t, h.events(t, store.EventClusterDisconnected))
	require.NotContains(t, h.logs.String(), "recording tunnel status failed")
}

// On shutdown the hub closes every tunnel and records the disconnects.
func TestCloseTunnelsOnShutdown(t *testing.T) {
	h := newTestHub(t)
	c1, c2 := h.createCluster(t, "edge-1"), h.createCluster(t, "edge-2")
	startFakeAgent(t, h, c1.Cluster.ID, c1.Token)
	startFakeAgent(t, h, c2.Cluster.ID, c2.Token)
	h.waitStatus(t, c1.Cluster.ID, api.ClusterConnected, 5*time.Second)
	h.waitStatus(t, c2.Cluster.ID, api.ClusterConnected, 5*time.Second)

	h.srv.closeTunnels(5 * time.Second)
	for _, id := range []string{c1.Cluster.ID, c2.Cluster.ID} {
		got, err := h.st.GetCluster(context.Background(), id)
		require.NoError(t, err)
		// The agents may already be back (they reconnect after ~1 s); what
		// matters is that the close was recorded.
		require.Contains(t, []api.ClusterStatus{api.ClusterDisconnected, api.ClusterConnected}, got.Status)
	}
	require.Len(t, h.events(t, store.EventClusterDisconnected), 2)
}

func TestCleanVersion(t *testing.T) {
	require.Equal(t, "v0.3.0", cleanVersion(" v0.3.0 "))
	require.Equal(t, "", cleanVersion("v0.3.0\x1b[31m"))
	require.Equal(t, "", cleanVersion(strings.Repeat("v", api.MaxAgentVersionLen+1)))
	require.Equal(t, "", cleanVersion(""))
}
