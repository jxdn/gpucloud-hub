package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// T08 accept: /k8s/c-1/api/v1/pods?watch=1 reaches the agent as
// /k8s/api/v1/pods?watch=1, and the caller's credentials are replaced by
// the hub's identity headers.
func TestRewriteK8s(t *testing.T) {
	for _, tt := range []struct{ in, path, rawPath, query string }{
		{in: "/k8s/c-1/api/v1/pods?watch=1", path: "/k8s/api/v1/pods", query: "watch=1"},
		{in: "/k8s/c-1", path: "/k8s/"},
		{in: "/k8s/c-1/", path: "/k8s/"},
		{in: "/k8s/c-1/api/v1/namespaces/a%2Fb/pods", path: "/k8s/api/v1/namespaces/a/b/pods", rawPath: "/k8s/api/v1/namespaces/a%2Fb/pods"},
		{in: "/k8s/c-1/api/v1/namespaces/default/pods/p/exec?command=sh&stdin=true&tty=true", path: "/k8s/api/v1/namespaces/default/pods/p/exec", query: "command=sh&stdin=true&tty=true"},
	} {
		in := httptest.NewRequest(http.MethodGet, "https://hub.test"+tt.in, nil)
		in.Header.Set("Authorization", "Bearer secret")
		in.Header.Set("Cookie", "hub_session=secret")
		in.Header.Set("Impersonate-User", "system:admin")
		in.Header.Add("Impersonate-Group", "system:masters")
		in.Header.Set("Impersonate-Uid", "0")
		in.Header.Set("Impersonate-Extra-Scopes", "all")
		in.Header.Set("X-Hub-Identity-User", "hub:local:root")
		in.Header.Set("X-Hub-Identity-Group", "hub:admins")
		in.Header.Set("X-Hub-Identity-Other", "x")
		in.Header.Set("Accept", "application/json")
		pr := &httputil.ProxyRequest{In: in, Out: in.Clone(in.Context())}

		rewriteK8s(pr, "c-1", "hub:local:alice", "hub:viewers")

		out := pr.Out
		require.Equal(t, "http", out.URL.Scheme, tt.in)
		require.Equal(t, "agent", out.URL.Host, tt.in)
		require.Equal(t, tt.path, out.URL.Path, tt.in)
		require.Equal(t, tt.rawPath, out.URL.RawPath, tt.in)
		require.Equal(t, tt.query, out.URL.RawQuery, tt.in)
		require.Empty(t, out.Host, tt.in)
		require.Equal(t, http.Header{
			"Accept":               {"application/json"},
			"X-Hub-Identity-User":  {"hub:local:alice"},
			"X-Hub-Identity-Group": {"hub:viewers"},
		}, out.Header, tt.in)
	}
}

func TestKubeIdentity(t *testing.T) {
	require.Equal(t, "hub:admins", api.KubeGroupForRole(api.RoleAdmin))
	require.Equal(t, "hub:operators", api.KubeGroupForRole(api.RoleOperator))
	require.Equal(t, "hub:viewers", api.KubeGroupForRole(api.RoleViewer))
	require.Empty(t, api.KubeGroupForRole(api.RoleUser), "users have no kubectl")
	require.Empty(t, api.KubeGroupForRole("unknown"), "an unknown role gets no group")
	require.Equal(t, "hub:local:alice", kubeUser(&auth.Principal{ProviderID: "local", Username: "alice"}))
}

func TestAuditK8s(t *testing.T) {
	for m, want := range map[string]bool{
		http.MethodGet: false, http.MethodHead: false, http.MethodOptions: false,
		http.MethodPost: true, http.MethodPut: true, http.MethodPatch: true, http.MethodDelete: true,
	} {
		require.Equal(t, want, auditK8s(httptest.NewRequest(m, "/k8s/c/api", nil)), m)
	}
	up := httptest.NewRequest(http.MethodGet, "/k8s/c/api/v1/namespaces/d/pods/p/exec", nil)
	up.Header.Set("Upgrade", "websocket")
	require.True(t, auditK8s(up))
}

// recordedRequest is what the fake agent's /k8s/ handler saw.
type recordedRequest struct {
	Method, Path, RawPath, Query string
	Header                       http.Header
	Body                         string
}

// k8sRecorder is a stub agent /k8s/ handler that records requests and
// answers 200 with a JSON echo of the path.
type k8sRecorder struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

func (k *k8sRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	k.mu.Lock()
	k.reqs = append(k.reqs, recordedRequest{r.Method, r.URL.Path, r.URL.RawPath, r.URL.RawQuery, r.Header.Clone(), string(b)})
	k.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path})
}

func (k *k8sRecorder) last(t *testing.T) recordedRequest {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	require.NotEmpty(t, k.reqs, "nothing reached the agent")
	return k.reqs[len(k.reqs)-1]
}

func (k *k8sRecorder) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.reqs)
}

// connectedCluster creates a cluster with a fake agent serving agent and
// waits until its tunnel is up.
func (h *testHub) connectedCluster(t *testing.T, name string, agent http.Handler) string {
	t.Helper()
	c := h.createCluster(t, name)
	startFakeAgentWith(t, h, c.Cluster.ID, c.Token, agent)
	h.waitStatus(t, c.Cluster.ID, api.ClusterConnected, 5*time.Second)
	require.Eventually(t, func() bool { _, ok := h.srv.tunnels.Transport(c.Cluster.ID); return ok }, 5*time.Second, 5*time.Millisecond)
	return c.Cluster.ID
}

// AUTH-06: the agent receives the hub identity and nothing the client chose.
func TestK8sProxyForwardsIdentity(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)

	resp := h.send(t, http.MethodGet, "/k8s/"+id+"/api/v1/pods?watch=1&labelSelector=a%3Db", "",
		"Authorization", "Bearer "+h.adminToken,
		"Cookie", "hub_session=whatever",
		"Impersonate-User", "system:admin",
		"Impersonate-Group", "system:masters",
		"Impersonate-Uid", "0",
		"Impersonate-Extra-Scopes", "all",
		"X-Hub-Identity-User", "hub:local:mallory",
		"X-Hub-Identity-Group", "hub:admins",
		"Accept", "application/json;as=Table")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var body map[string]string
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Equal(t, "/k8s/api/v1/pods", body["path"])

	got := rec.last(t)
	require.Equal(t, http.MethodGet, got.Method)
	require.Equal(t, "/k8s/api/v1/pods", got.Path)
	require.Equal(t, "watch=1&labelSelector=a%3Db", got.Query)
	require.Equal(t, []string{"hub:local:admin"}, got.Header.Values("X-Hub-Identity-User"))
	require.Equal(t, []string{"hub:admins"}, got.Header.Values("X-Hub-Identity-Group"))
	require.Equal(t, "application/json;as=Table", got.Header.Get("Accept"))
	for k := range got.Header {
		require.NotEqual(t, "Authorization", k)
		require.NotEqual(t, "Cookie", k)
		require.False(t, strings.HasPrefix(k, "Impersonate-"), "client %s reached the agent", k)
	}
	require.NotContains(t, h.logs.String(), h.adminToken, "the token is never logged")
}

// AUTH-06: each role impersonates its own group.
func TestK8sProxyRoleGroups(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)

	for role, group := range map[api.Role]string{
		api.RoleAdmin: "hub:admins", api.RoleOperator: "hub:operators", api.RoleViewer: "hub:viewers",
	} {
		u := h.addUser(t, "user-"+string(role), role)
		tok := h.newToken(t, u.ID, "kubectl")
		resp := h.send(t, http.MethodGet, "/k8s/"+id+"/api/v1/namespaces", "", "Authorization", "Bearer "+tok)
		require.Equal(t, http.StatusOK, resp.StatusCode, role)
		got := rec.last(t)
		require.Equal(t, "hub:local:user-"+string(role), got.Header.Get("X-Hub-Identity-User"), role)
		require.Equal(t, group, got.Header.Get("X-Hub-Identity-Group"), role)
	}
}

// P1-0: a user has no kubectl. /k8s/* is 403 no_kube_access, for reads and
// writes, before the cluster is looked up: nothing reaches the agent and
// nothing is recorded.
func TestK8sProxyRefusesUsers(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)
	u := h.addUser(t, "end-user", api.RoleUser)
	tok := h.newToken(t, u.ID, "kubectl")
	before, err := h.st.ListEvents(context.Background(), store.EventFilter{Limit: store.MaxEventLimit})
	require.NoError(t, err)

	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/k8s/" + id + "/api/v1/namespaces"},
		{http.MethodPost, "/k8s/" + id + "/api/v1/namespaces/default/pods"},
		{http.MethodGet, "/k8s/c-zzzzzzzzzz/api/v1/namespaces"}, // no such cluster: still 403, so IDs can't be probed
	} {
		resp := h.send(t, c.method, c.path, `{}`, "Authorization", "Bearer "+tok)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, c.path)
		e := readAPIError(t, resp)
		require.Equal(t, api.CodeNoKubeAccess, e.Code)
		require.Equal(t, "your role has no kubectl access", e.Error)
	}
	require.Zero(t, rec.count(), "nothing reached the agent")
	after, err := h.st.ListEvents(context.Background(), store.EventFilter{Limit: store.MaxEventLimit})
	require.NoError(t, err)
	require.Len(t, after, len(before), "nothing was recorded")
}

// T08 accept: 404 for an unknown cluster, 503 cluster_not_connected for a
// known cluster without a tunnel.
func TestK8sProxyClusterStates(t *testing.T) {
	h := newTestHub(t)
	resp := h.send(t, http.MethodGet, "/k8s/c-missing/api/v1/pods", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	require.Equal(t, api.CodeNotFound, readAPIError(t, resp).Code)

	c := h.createCluster(t, "edge-1")
	resp = h.send(t, http.MethodGet, "/k8s/"+c.Cluster.ID+"/api/v1/pods?watch=1", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeClusterNotConnected, readAPIError(t, resp).Code)

	// Once the agent is gone again, back to 503.
	agent := startFakeAgent(t, h, c.Cluster.ID, c.Token)
	h.waitStatus(t, c.Cluster.ID, api.ClusterConnected, 5*time.Second)
	agent.stop()
	require.Eventually(t, func() bool { return h.srv.tunnels.Len() == 0 }, 2*time.Second, 5*time.Millisecond)
	resp = h.send(t, http.MethodGet, "/k8s/"+c.Cluster.ID+"/api/v1/pods", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// Doc 10 §8: only a bearer API token; anything else is a 401 Status that
// kubectl prints, and nothing reaches the agent.
func TestK8sProxyNeedsAPIToken(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)
	pw := testPassword()
	h.addLocalUser(t, "alice", api.RoleAdmin, pw, false)
	cookie := h.login(t, "alice", pw)
	path := "/k8s/" + id + "/api/v1/pods"

	for name, hdr := range map[string][]string{
		"no credentials":      nil,
		"session cookie":      {"Cookie", cookie},
		"cookie, Origin":      {"Cookie", cookie, "Origin", publicOrigin},
		"bad token":           {"Authorization", "Bearer junk"},
		"basic auth":          {"Authorization", "Basic YWRtaW46eA=="},
		"empty Authorization": {"Authorization", ""},
		"cluster token":       {"Authorization", "Bearer " + h.createCluster(t, "edge-2").Token},
	} {
		resp := h.send(t, http.MethodGet, path, "", hdr...)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, name)
		st := readK8sStatus(t, resp)
		require.Equal(t, k8sStatus{Kind: "Status", APIVersion: "v1", Status: "Failure", Reason: "Unauthorized", Code: 401, Message: st.Message}, st, name)
		require.Contains(t, st.Message, "API token", name)
	}
	require.Zero(t, rec.count())
}

// Doc 10 §6: a token whose user must change the password is refused before
// the proxy; a disabled user is unauthenticated.
func TestK8sProxyUserGates(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)

	u := h.addLocalUser(t, "bob", api.RoleOperator, testPassword(), true)
	tok := h.newToken(t, u.ID, "kubectl")
	resp := h.send(t, http.MethodGet, "/k8s/"+id+"/api/v1/pods", "", "Authorization", "Bearer "+tok)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Equal(t, api.CodePasswordChangeRequired, readAPIError(t, resp).Code)
	require.Zero(t, rec.count())
}

// Doc 10 §9.1: mutating calls and upgrades are recorded as k8s.request,
// reads are not; the token never lands in an event or the log.
func TestK8sProxyEvents(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)
	base := "/k8s/" + id

	resp := h.send(t, http.MethodGet, base+"/api/v1/pods", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Empty(t, h.events(t, store.EventK8sRequest), "reads are not recorded")

	resp = h.send(t, http.MethodPost, base+"/api/v1/namespaces/default/configmaps", `{"kind":"ConfigMap"}`,
		"Authorization", "Bearer "+h.adminToken, "Content-Type", "application/json")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, `{"kind":"ConfigMap"}`, rec.last(t).Body, "the body is forwarded")
	resp = h.send(t, http.MethodDelete, base+"/api/v1/namespaces/default/configmaps/x", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	evs := h.events(t, store.EventK8sRequest)
	require.Len(t, evs, 2)
	msgs := []string{evs[0].Message, evs[1].Message}
	require.ElementsMatch(t, []string{
		"POST /api/v1/namespaces/default/configmaps",
		"DELETE /api/v1/namespaces/default/configmaps/x",
	}, msgs)
	for _, e := range evs {
		require.Equal(t, id, e.ClusterID)
		require.Equal(t, store.UserActor(api.ProviderLocal, "admin"), e.Actor)
		require.NotEmpty(t, e.IP)
	}
	require.NotContains(t, h.logs.String(), h.adminToken)
}

// Fail closed: a mutating call whose event can't be written never runs.
func TestK8sProxyEventFailureBlocks(t *testing.T) {
	h := newTestHub(t)
	rec := &k8sRecorder{}
	id := h.connectedCluster(t, "edge-1", rec)
	restore := h.failEventInserts(t)
	defer restore()

	resp := h.send(t, http.MethodDelete, "/k8s/"+id+"/api/v1/namespaces/default/pods/p", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Zero(t, rec.count())
}

// An agent that drops the request is a 502 in the hub's error format.
func TestK8sProxyAgentError(t *testing.T) {
	h := newTestHub(t)
	id := h.connectedCluster(t, "edge-1", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	resp := h.send(t, http.MethodGet, "/k8s/"+id+"/api/v1/pods", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, codeBadGateway, e.Code)
	require.Contains(t, e.Error, id)
}

// Spec 09 §14: a watch streams through the hub instead of being buffered.
// The agent sends one event and waits until the client has read it.
func TestK8sProxyWatchStreams(t *testing.T) {
	h := newTestHub(t)
	release := make(chan struct{})
	id := h.connectedCluster(t, "edge-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "watch=1", r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"ADDED"}`+"\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{"type":"DELETED"}`+"\n")
	}))

	resp := h.send(t, http.MethodGet, "/k8s/"+id+"/api/v1/pods?watch=1", "", "Authorization", "Bearer "+h.adminToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	select {
	case l := <-lines:
		require.Equal(t, `{"type":"ADDED"}`, l)
	case <-time.After(3 * time.Second):
		t.Fatal("the first watch event was buffered")
	}
	close(release)
	require.Equal(t, `{"type":"DELETED"}`, <-lines)
}

// exec, attach and port-forward upgrade the connection: the hub passes the
// upgrade through the tunnel, records it, and bytes flow both ways.
func TestK8sProxyUpgrade(t *testing.T) {
	h := newTestHub(t)
	id := h.connectedCluster(t, "edge-1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "SPDY/3.1" || r.Header.Get("X-Hub-Identity-Group") != "hub:admins" {
			http.Error(w, "want an upgrade with identity", http.StatusBadRequest)
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\n\r\n")
		line, err := brw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "echo: "+line)
	}))

	u, err := url.Parse(h.http.URL)
	require.NoError(t, err)
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = fmt.Fprintf(conn, "POST /k8s/%s/api/v1/namespaces/default/pods/p/exec?command=sh&stdin=true HTTP/1.1\r\n"+
		"Host: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\n"+
		"Impersonate-Group: system:masters\r\nContent-Length: 0\r\n\r\n", id, u.Host, h.adminToken)
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	require.Equal(t, "SPDY/3.1", resp.Header.Get("Upgrade"))

	_, err = io.WriteString(conn, "hello\n")
	require.NoError(t, err)
	got, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "echo: hello\n", got)

	evs := h.events(t, store.EventK8sRequest)
	require.Len(t, evs, 1)
	require.Equal(t, "POST /api/v1/namespaces/default/pods/p/exec", evs[0].Message)
	require.NotContains(t, h.logs.String(), h.adminToken)
}
