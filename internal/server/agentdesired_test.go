package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/desired"
)

// pollResult is the outcome of one GET /agent/v1/desired.
type pollResult struct {
	status int
	state  api.DesiredState
	took   time.Duration
}

// poll sends one long-poll as the cluster's agent and waits for the answer.
func (h *testHub) poll(t *testing.T, c api.CreateClusterResponse, revision string) pollResult {
	t.Helper()
	start := time.Now()
	resp := h.send(t, http.MethodGet, "/agent/v1/desired?revision="+revision, "", agentHeaders(c.Cluster.ID, c.Token)...)
	res := pollResult{status: resp.StatusCode, took: time.Since(start)}
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&res.state))
	}
	return res
}

// pollAsync starts a long-poll and returns a channel with its result.
func (h *testHub) pollAsync(t *testing.T, c api.CreateClusterResponse, revision int64) <-chan pollResult {
	t.Helper()
	out := make(chan pollResult, 1)
	go func() { out <- h.poll(t, c, strconv.FormatInt(revision, 10)) }()
	h.waitForWaiter(t, c.Cluster.ID)
	return out
}

// waitForWaiter waits until a long-poll of the cluster holds a notifier channel.
func (h *testHub) waitForWaiter(t *testing.T, clusterID string) {
	t.Helper()
	require.Eventually(t, func() bool { return h.srv.notifier.Waiting(clusterID) }, 2*time.Second, time.Millisecond)
}

// objectNames returns "Kind/name" for each object in a desired state.
func objectNames(t *testing.T, st api.DesiredState) []string {
	t.Helper()
	var out []string
	for _, raw := range st.Objects {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		require.NoError(t, json.Unmarshal(raw, &o))
		require.Equal(t, desired.Namespace, o.Metadata.Namespace)
		out = append(out, o.Kind+"/"+o.Metadata.Name)
	}
	return out
}

func TestDesiredReturnsAtOnceWhenBehind(t *testing.T) {
	h := newTestHub(t, withMock)
	c := h.createCluster(t, "edge-1")

	// A new cluster is at revision 1; an agent that never applied sends 0 (or nothing).
	for _, rev := range []string{"0", ""} {
		res := h.poll(t, c, rev)
		require.Equal(t, http.StatusOK, res.status)
		require.EqualValues(t, 1, res.state.Revision)
		require.Equal(t, desired.Namespace, res.state.Namespace)
		require.NotNil(t, res.state.Objects)
		require.Empty(t, res.state.Objects)
	}

	h.createInference(t, mockBody(c.Cluster.ID, "echo"))
	res := h.poll(t, c, "1")
	require.Equal(t, http.StatusOK, res.status)
	require.EqualValues(t, 2, res.state.Revision)
	require.Equal(t, []string{"Deployment/inf-echo", "Service/inf-echo"}, objectNames(t, res.state))
	require.Less(t, res.took, time.Second, "no waiting when behind")

	// An agent ahead of the hub (database restored from an older copy) gets
	// the hub's state at once rather than waiting for the hub to catch up.
	res = h.poll(t, c, "99")
	require.Equal(t, http.StatusOK, res.status)
	require.EqualValues(t, 2, res.state.Revision)
}

func TestDesiredTimesOutWith204(t *testing.T) {
	h := newTestHub(t)
	h.srv.longPollTimeout = 50 * time.Millisecond
	c := h.createCluster(t, "edge-1")
	res := h.poll(t, c, "1")
	require.Equal(t, http.StatusNoContent, res.status)
	require.GreaterOrEqual(t, res.took, 50*time.Millisecond)
}

func TestDesiredBlocksThenReturnsOnCreate(t *testing.T) {
	h := newTestHub(t, withMock)
	h.srv.longPollTimeout = 10 * time.Second
	c := h.createCluster(t, "edge-1")
	done := h.pollAsync(t, c, 1)

	// The waiting poll holds no database connection: the API still works.
	resp := h.do(t, http.MethodGet, "/api/v1/inference", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	select {
	case res := <-done:
		t.Fatalf("poll returned before any change: %d", res.status)
	default:
	}

	h.createInference(t, mockBody(c.Cluster.ID, "echo"))
	select {
	case res := <-done:
		require.Equal(t, http.StatusOK, res.status)
		require.EqualValues(t, 2, res.state.Revision)
		require.Equal(t, []string{"Deployment/inf-echo", "Service/inf-echo"}, objectNames(t, res.state))
		require.Less(t, res.took, 5*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not return after the create")
	}
}

func TestDesiredReturnsOnDeleteAndExcludesDeleting(t *testing.T) {
	h := newTestHub(t, withMock)
	h.srv.longPollTimeout = 10 * time.Second
	c := h.createCluster(t, "edge-1")
	require.NoError(t, h.st.SetClusterStatus(context.Background(), c.Cluster.ID, api.ClusterConnected))
	h.createInference(t, mockBody(c.Cluster.ID, "keep"))
	gone := h.createInference(t, mockBody(c.Cluster.ID, "gone"))

	res := h.poll(t, c, "0")
	require.EqualValues(t, 3, res.state.Revision)
	require.Equal(t, []string{"Deployment/inf-gone", "Deployment/inf-keep", "Service/inf-gone", "Service/inf-keep"},
		objectNames(t, res.state), "sorted by kind, then name")

	done := h.pollAsync(t, c, 3)
	resp := h.do(t, http.MethodDelete, "/api/v1/inference/"+gone.ID, "")
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	select {
	case res := <-done:
		require.Equal(t, http.StatusOK, res.status)
		require.EqualValues(t, 4, res.state.Revision)
		require.Equal(t, []string{"Deployment/inf-keep", "Service/inf-keep"}, objectNames(t, res.state),
			"the deleting endpoint is left out so the agent prunes it")
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not return after the delete")
	}
}

// Changes to other clusters don't end the wait.
func TestDesiredIgnoresOtherClusters(t *testing.T) {
	h := newTestHub(t, withMock)
	h.srv.longPollTimeout = 300 * time.Millisecond
	c1 := h.createCluster(t, "edge-1")
	c2 := h.createCluster(t, "edge-2")
	done := h.pollAsync(t, c1, 1)
	h.createInference(t, mockBody(c2.Cluster.ID, "echo"))
	res := <-done
	require.Equal(t, http.StatusNoContent, res.status)
}

func TestDesiredClusterDeletedWhileWaiting(t *testing.T) {
	h := newTestHub(t)
	h.srv.longPollTimeout = 10 * time.Second
	c := h.createCluster(t, "edge-1")
	done := h.pollAsync(t, c, 1)
	resp := h.do(t, http.MethodDelete, "/api/v1/clusters/"+c.Cluster.ID, "")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	select {
	case res := <-done:
		require.Equal(t, http.StatusUnauthorized, res.status, "its token is gone with it")
	case <-time.After(5 * time.Second):
		t.Fatal("poll did not end after the cluster was deleted")
	}
}

// An agent that disconnects releases its waiter at once (the request
// context), not after the long-poll timeout.
func TestDesiredStopsWhenAgentDisconnects(t *testing.T) {
	h := newTestHub(t)
	h.srv.longPollTimeout = time.Minute
	c := h.createCluster(t, "edge-1")

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/agent/v1/desired?revision=1", nil)
	req = req.WithContext(context.WithValue(ctx, agentClusterKey, c.Cluster.ID))
	rec := httptest.NewRecorder()
	returned := make(chan struct{})
	go func() {
		h.srv.agentDesired(rec, req)
		close(returned)
	}()
	h.waitForWaiter(t, c.Cluster.ID)
	cancel()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("handler still waiting after the agent went away")
	}
	require.Empty(t, rec.Body.String(), "nothing is written to a gone agent")
}

// Shutdown doesn't wait for an open long-poll: the agent gets 204 at once
// (and polls the next hub), and Serve returns well within the grace period.
func TestDesiredEndsWith204OnShutdown(t *testing.T) {
	h := newTestHub(t)
	h.srv.longPollTimeout = time.Minute
	c := h.createCluster(t, "edge-1")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- h.srv.Serve(ctx, ln) }()

	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/agent/v1/desired?revision=1", nil)
	require.NoError(t, err)
	hdr := agentHeaders(c.Cluster.ID, c.Token)
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	polled := make(chan *http.Response, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("long-poll: %v", err)
			close(polled)
			return
		}
		_ = resp.Body.Close()
		polled <- resp
	}()
	h.waitForWaiter(t, c.Cluster.ID)

	start := time.Now()
	cancel()
	select {
	case resp, ok := <-polled:
		require.True(t, ok)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	case <-time.After(3 * time.Second):
		t.Fatal("the long-poll was not answered on shutdown")
	}
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Serve waited for the long-poll")
	}
	require.Less(t, time.Since(start), 3*time.Second)
}

// Once shutdown has started, a poll with nothing new is answered 204 at
// once; one that is behind still gets the state.
func TestDesiredAfterShutdownStarts(t *testing.T) {
	h := newTestHub(t)
	h.srv.longPollTimeout = time.Minute
	c := h.createCluster(t, "edge-1")
	h.srv.stopLongPolls()
	h.srv.stopLongPolls() // idempotent

	res := h.poll(t, c, "1")
	require.Equal(t, http.StatusNoContent, res.status)
	require.Less(t, res.took, 2*time.Second)
	require.Equal(t, http.StatusOK, h.poll(t, c, "0").status)
}

func TestDesiredRejectsBadRevision(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	for _, rev := range []string{"-1", "abc", "1.5", "99999999999999999999"} {
		resp := h.send(t, http.MethodGet, "/agent/v1/desired?revision="+rev, "", agentHeaders(c.Cluster.ID, c.Token)...)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, rev)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeValidation, e.Code)
		require.Contains(t, e.Error, "revision")
	}
}

func TestDesiredNeedsAgentAuth(t *testing.T) {
	h := newTestHub(t)
	c := h.createCluster(t, "edge-1")
	other := h.createCluster(t, "edge-2")

	resp := h.do(t, http.MethodGet, "/agent/v1/desired?revision=0", "") // admin user token
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp = h.send(t, http.MethodGet, "/agent/v1/desired?revision=0", "", agentHeaders(c.Cluster.ID, other.Token)...)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "another cluster's token")
}

func TestParseRevision(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "0": 0, "7": 7, "9223372036854775807": 1<<63 - 1} {
		got, ok := parseRevision(in)
		require.True(t, ok, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"-1", "+", "x", " 1", "1e3"} {
		_, ok := parseRevision(in)
		require.False(t, ok, in)
	}
}
