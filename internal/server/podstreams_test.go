package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/podexec"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// fakeAPIServer is the agent's /k8s/ handler for pod stream tests: it
// speaks just enough of the Kubernetes API for logs, port-forward, exec
// (v5.channel.k8s.io) and events, and records what it saw.
type fakeAPIServer struct {
	mu      sync.Mutex
	reqs    []recordedRequest
	resizes []string
	closes  []string      // channel 255 frames
	release chan struct{} // logs?follow=true writes its second line after this closes
	refuse  atomic.Int32  // exec answers this status instead of upgrading, if set
}

func newFakeAPIServer() *fakeAPIServer { return &fakeAPIServer{release: make(chan struct{})} }

func (f *fakeAPIServer) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, recordedRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone()})
}

func (f *fakeAPIServer) last(t *testing.T, suffix string) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.reqs) - 1; i >= 0; i-- {
		if strings.HasSuffix(f.reqs[i].Path, suffix) {
			return f.reqs[i]
		}
	}
	t.Fatalf("no request for %s reached the agent", suffix)
	return recordedRequest{}
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	switch {
	case strings.HasSuffix(r.URL.Path, "/log"):
		f.logs(w, r)
	case strings.HasSuffix(r.URL.Path, "/portforward"):
		f.portForward(w, r)
	case strings.HasSuffix(r.URL.Path, "/exec"):
		f.exec(w, r)
	case strings.HasSuffix(r.URL.Path, "/events"):
		f.events(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAPIServer) logs(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("previous") == "true" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"kind":"Status","message":"previous terminated container \"main\" not found"}`)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, "line 1\n")
	if r.URL.Query().Get("follow") != "true" {
		return
	}
	_ = http.NewResponseController(w).Flush()
	select {
	case <-f.release:
	case <-r.Context().Done():
		return
	}
	_, _ = io.WriteString(w, "line 2\n")
}

// portForward upgrades like the apiserver and echoes one line.
func (f *fakeAPIServer) portForward(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "SPDY/3.1" {
		http.Error(w, "want an upgrade", http.StatusBadRequest)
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
	_, _ = io.WriteString(conn, "forwarded: "+line)
}

// exec echoes stdin on stdout, reports resizes on stdout, and on "exit N"
// ends with a NonZeroExitCode status on the error channel.
func (f *fakeAPIServer) exec(w http.ResponseWriter, r *http.Request) {
	if code := int(f.refuse.Load()); code != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"kind":"Status","message":"pods \"x\" is forbidden"}`)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{podexec.Subprotocol}})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx := r.Context()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil || len(data) == 0 {
			return
		}
		switch data[0] {
		case 0:
			if code, ok := strings.CutPrefix(strings.TrimSpace(string(data[1:])), "exit "); ok {
				st := fmt.Sprintf(`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":%q}]}}`, code)
				_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{3}, st...))
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
			_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{1}, data[1:]...))
		case 4:
			f.mu.Lock()
			f.resizes = append(f.resizes, string(data[1:]))
			f.mu.Unlock()
			_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{2}, "resized\n"...))
		case 255:
			// stdin closed: a piped exec's shell reads EOF, prints its last
			// output (on stderr too) and exits 0.
			f.mu.Lock()
			f.closes = append(f.closes, string(data))
			f.mu.Unlock()
			_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{2}, "on stderr\n"...))
			_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{1}, "ok\n"...))
			_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{3}, `{"status":"Success"}`...))
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return
		}
	}
}

func (f *fakeAPIServer) events(w http.ResponseWriter, r *http.Request) {
	sel := r.URL.Query().Get("fieldSelector")
	name := strings.TrimPrefix(sel, "involvedObject.name=")
	kind := "Pod"
	ts := "2020-11-30T10:00:05Z"
	if strings.HasSuffix(name, "-data") {
		kind, ts = "PersistentVolumeClaim", "2020-11-30T10:00:01Z"
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"kind":"EventList","items":[{"metadata":{"creationTimestamp":"2020-11-30T09:00:00Z"},
		"involvedObject":{"kind":%q,"name":%q},"type":"Normal","reason":"R-%s","message":"m","count":2,
		"lastTimestamp":%q,"eventTime":null}]}`, kind, name, kind, ts)
}

// streamHub is a hub with a connected cluster whose agent is a fakeAPIServer,
// and a running pod for alice (user), op (operator) and admin.
type streamHub struct {
	*testHub
	api     *fakeAPIServer
	cluster string
	tokens  map[string]string
	pods    map[string]store.Pod // by owner
	users   map[string]store.User
}

func newStreamHub(t *testing.T, opts ...func(*config.Config)) *streamHub {
	t.Helper()
	h := &streamHub{testHub: newTestHub(t, opts...), api: newFakeAPIServer(),
		tokens: map[string]string{}, pods: map[string]store.Pod{}, users: map[string]store.User{}}
	h.cluster = h.connectedCluster(t, "edge-1", h.api)
	h.users["admin"] = h.admin
	h.tokens["admin"] = h.adminToken
	for name, role := range map[string]api.Role{"alice": api.RoleUser, "bob": api.RoleUser, "op": api.RoleOperator} {
		h.users[name] = h.addUser(t, name, role)
		h.tokens[name] = h.newToken(t, h.users[name].ID, "t")
	}
	for _, owner := range []string{"alice", "op", "admin"} {
		h.pods[owner] = h.runningPod(t, owner, h.cluster, "nb-"+owner)
	}
	return h
}

// runningPod stores a Running pod of owner on cluster, with port 8888.
func (h *streamHub) runningPod(t *testing.T, owner, cluster, name string) store.Pod {
	t.Helper()
	ctx := context.Background()
	u := h.users[owner]
	p, err := h.st.CreatePod(ctx, store.NewPod{
		ID: ids.NewPodID(), OwnerID: u.ID, OwnerProvider: u.ProviderID, OwnerUsername: u.Username, ClusterID: cluster,
		Name: name, Template: "jupyter-pytorch", Image: "img", Model: api.GPUModelH100, GPUProduct: testH100,
		GPUs: 1, DiskGiB: 50, StorageClass: "local-path", CPU: "8", Memory: "64Gi",
		Ports: []api.PodPort{{Port: 8888, Name: "jupyter"}},
	})
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, h.st.UpdatePodStatus(ctx, p.ID, store.PodStatusUpdate{Phase: api.PodRunning, Node: "gpu-1", UID: "u1", ScheduledAt: &now, RunningAt: &now}))
	p, err = h.st.GetPod(ctx, p.ID)
	require.NoError(t, err)
	return p
}

func (h *streamHub) as(t *testing.T, who, method, path string, hdr ...string) *http.Response {
	t.Helper()
	return h.send(t, method, path, "", append([]string{"Authorization", "Bearer " + h.tokens[who]}, hdr...)...)
}

func (h *streamHub) podEventsOf(t *testing.T, podID, typ string) []api.Event {
	t.Helper()
	evs, err := h.st.ListEvents(context.Background(), store.EventFilter{PodID: podID, Type: typ})
	require.NoError(t, err)
	return evs
}

func TestPodLogs(t *testing.T) {
	h := newStreamHub(t)
	pod := h.pods["alice"]
	base := "/api/v1/pods/" + pod.ID + "/logs"

	resp := h.as(t, "alice", http.MethodGet, base+"?tailLines=5&follow=false&container=evil&command=x",
		"Impersonate-User", "system:admin", "X-Hub-Identity-Group", "hub:admins")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "text/plain; charset=utf-8", resp.Header.Get("Content-Type"))
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, "line 1\n", string(b))
	got := h.api.last(t, "/log")
	require.Equal(t, "/k8s/api/v1/namespaces/"+ids.PodNamespace(pod.OwnerID)+"/pods/"+pod.ID+"-0/log", got.Path)
	require.Equal(t, "container=main&follow=false&tailLines=5", got.Query, "only the allowed parameters pass")
	require.Equal(t, "hub:local:alice", got.Header.Get(api.HeaderIdentityUser))
	require.Equal(t, "hub:users", got.Header.Get(api.HeaderIdentityGroup))
	require.Empty(t, got.Header.Values("Impersonate-User"))
	require.Empty(t, got.Header.Get("Authorization"))
	require.Empty(t, h.podEventsOf(t, pod.ID, store.EventPodAdminAccess), "the owner leaves no admin trace")

	for _, q := range []string{"tailLines=0", "tailLines=10001", "tailLines=x", "follow=yes", "previous=1"} {
		resp := h.as(t, "alice", http.MethodGet, base+"?"+q)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
		require.Equal(t, api.CodeValidation, readAPIError(t, resp).Code, q)
	}

	// The cluster's 400 (no previous container) is a 409.
	resp = h.as(t, "alice", http.MethodGet, base+"?previous=true")
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	e := readAPIError(t, resp)
	require.Equal(t, api.CodePodNotRunning, e.Code)
	require.Contains(t, e.Error, "previous terminated container")

	// An admin who isn't the owner: hub:admins, and pod.admin_access.
	resp = h.as(t, "admin", http.MethodGet, base)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "hub:admins", h.api.last(t, "/log").Header.Get(api.HeaderIdentityGroup))
	evs := h.podEventsOf(t, pod.ID, store.EventPodAdminAccess)
	require.Len(t, evs, 1)
	require.Equal(t, "local:admin", evs[0].Actor)
	require.Contains(t, evs[0].Message, "the logs")
}

func TestPodLogsFollowStreams(t *testing.T) {
	h := newStreamHub(t)
	req, err := http.NewRequest(http.MethodGet, h.http.URL+"/api/v1/pods/"+h.pods["alice"].ID+"/logs?follow=true", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+h.tokens["alice"])
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "line 1\n", line, "the first line arrives before the stream ends")
	close(h.api.release)
	line, err = br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "line 2\n", line)
}

func TestPodStreamsNeedRunningPod(t *testing.T) {
	h := newStreamHub(t)
	ctx := context.Background()
	pod := h.pods["alice"]
	_, _, err := h.st.SetPodDesired(ctx, pod.ID, api.PodDesiredStopped)
	require.NoError(t, err)
	require.NoError(t, h.st.UpdatePodStatus(ctx, pod.ID, store.PodStatusUpdate{Phase: api.PodStopped}))
	for _, path := range []string{"/logs", "/portforward?ports=8888", "/exec"} {
		hdr := []string{}
		if path == "/exec" {
			hdr = []string{"Connection", "Upgrade", "Upgrade", "websocket", "Sec-WebSocket-Version", "13", "Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ=="}
		}
		resp := h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+pod.ID+path, hdr...)
		require.Equal(t, http.StatusConflict, resp.StatusCode, path)
		require.Equal(t, api.CodePodNotRunning, readAPIError(t, resp).Code, path)
	}

	// Failed pods still have logs.
	require.NoError(t, h.st.UpdatePodStatus(ctx, pod.ID, store.PodStatusUpdate{Phase: api.PodFailed}))
	require.Equal(t, http.StatusOK, h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+pod.ID+"/logs").StatusCode)

	// A cluster without a tunnel: 503.
	c, err := h.st.CreateCluster(ctx, store.NewCluster{ID: ids.NewClusterID(), Name: "edge-2", TokenHash: "h"})
	require.NoError(t, err)
	other := h.runningPod(t, "alice", c.ID, "far")
	resp := h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+other.ID+"/logs")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, api.CodeClusterNotConnected, readAPIError(t, resp).Code)
}

// Identity headers per role (P1-4 acceptance): user → hub:users, operator
// → hub:operators, admin → hub:admins, each on their own pod.
func TestPodStreamIdentityPerRole(t *testing.T) {
	h := newStreamHub(t)
	for owner, group := range map[string]string{"alice": "hub:users", "op": "hub:operators", "admin": "hub:admins"} {
		resp := h.as(t, owner, http.MethodGet, "/api/v1/pods/"+h.pods[owner].ID+"/logs")
		require.Equal(t, http.StatusOK, resp.StatusCode, owner)
		got := h.api.last(t, "/log")
		require.Equal(t, "hub:local:"+owner, got.Header.Get(api.HeaderIdentityUser), owner)
		require.Equal(t, group, got.Header.Get(api.HeaderIdentityGroup), owner)
	}
}

// Another user gets 404 on all four, and nothing reaches the cluster.
func TestPodStreamsOtherUser404(t *testing.T) {
	h := newStreamHub(t)
	id := h.pods["alice"].ID
	h.api.mu.Lock()
	before := len(h.api.reqs)
	h.api.mu.Unlock()
	for _, who := range []string{"bob", "op"} {
		for _, rt := range []struct{ method, path string }{
			{http.MethodGet, "/logs"}, {http.MethodGet, "/exec"}, {http.MethodGet, "/portforward?ports=8888"},
			{http.MethodPost, "/portforward?ports=8888"}, {http.MethodGet, "/events"},
		} {
			resp := h.as(t, who, rt.method, "/api/v1/pods/"+id+rt.path)
			require.Equal(t, http.StatusNotFound, resp.StatusCode, who+" "+rt.method+" "+rt.path)
		}
	}
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	require.Len(t, h.api.reqs, before)
}

func TestPodPortForward(t *testing.T) {
	h := newStreamHub(t)
	pod := h.pods["op"]
	for _, q := range []string{"", "ports=22", "ports=8888,22", "ports=x"} {
		resp := h.as(t, "op", http.MethodPost, "/api/v1/pods/"+pod.ID+"/portforward?"+q)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
		require.Contains(t, readAPIError(t, resp).Error, "8888", q)
	}

	u, err := url.Parse(h.http.URL)
	require.NoError(t, err)
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = fmt.Fprintf(conn, "POST /api/v1/pods/%s/portforward?ports=8888&ports=8888&evil=1 HTTP/1.1\r\n"+
		"Host: %s\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: SPDY/3.1\r\n"+
		"X-Stream-Protocol-Version: portforward.k8s.io\r\nImpersonate-Group: system:masters\r\nContent-Length: 0\r\n\r\n",
		pod.ID, u.Host, h.tokens["op"])
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	_, err = io.WriteString(conn, "hello\n")
	require.NoError(t, err)
	got, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "forwarded: hello\n", got)

	rec := h.api.last(t, "/portforward")
	require.Equal(t, http.MethodPost, rec.Method)
	require.Equal(t, "/k8s/api/v1/namespaces/"+ids.PodNamespace(pod.OwnerID)+"/pods/"+pod.ID+"-0/portforward", rec.Path)
	require.Equal(t, "ports=8888", rec.Query)
	require.Equal(t, "portforward.k8s.io", rec.Header.Get("X-Stream-Protocol-Version"))
	require.Equal(t, "hub:operators", rec.Header.Get(api.HeaderIdentityGroup))
	require.Empty(t, rec.Header.Values("Impersonate-Group"))
	require.NotContains(t, h.logs.String(), h.tokens["op"])
}

// execDial opens the terminal of pod as who.
func (h *streamHub) execDial(t *testing.T, who, podID string, query ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(h.http.URL, "http") + "/api/v1/pods/" + podID + "/exec" + strings.Join(query, "")
	conn, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + h.tokens[who]}},
	})
	if conn != nil {
		t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, resp, err
}

func readFrame(t *testing.T, conn *websocket.Conn) (websocket.MessageType, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, b, err := conn.Read(ctx)
	require.NoError(t, err)
	return typ, string(b)
}

func writeFrame(t *testing.T, conn *websocket.Conn, typ websocket.MessageType, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, conn.Write(ctx, typ, []byte(s)))
}

// closeStatus reads until the connection closes and returns the close frame.
func closeStatus(t *testing.T, conn *websocket.Conn) (websocket.StatusCode, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out strings.Builder
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			require.ErrorAs(t, err, &ce)
			return ce.Code, ce.Reason, out.String()
		}
		out.Write(b)
	}
}

func TestPodExec(t *testing.T) {
	h := newStreamHub(t)
	pod := h.pods["alice"]
	conn, _, err := h.execDial(t, "alice", pod.ID)
	require.NoError(t, err)

	typ, ready := readFrame(t, conn)
	require.Equal(t, websocket.MessageText, typ)
	require.JSONEq(t, `{"type":"ready","pod":"nb-alice"}`, ready)

	writeFrame(t, conn, websocket.MessageBinary, "echo hi\n")
	typ, out := readFrame(t, conn)
	require.Equal(t, websocket.MessageBinary, typ)
	require.Equal(t, "echo hi\n", out, "stdin → channel 0, channel 1 → the browser")

	writeFrame(t, conn, websocket.MessageText, `{"type":"resize","cols":120,"rows":40}`)
	_, out = readFrame(t, conn)
	require.Equal(t, "resized\n", out, "channel 2 → the browser too")
	writeFrame(t, conn, websocket.MessageText, `{"type":"resize","cols":0,"rows":40}`) // ignored
	writeFrame(t, conn, websocket.MessageText, `{"type":"other"}`)                     // ignored
	h.api.mu.Lock()
	require.Equal(t, []string{`{"Width":120,"Height":40}`}, h.api.resizes)
	h.api.mu.Unlock()

	rec := h.api.last(t, "/exec")
	require.Equal(t, "/k8s/api/v1/namespaces/"+ids.PodNamespace(pod.OwnerID)+"/pods/"+pod.ID+"-0/exec", rec.Path)
	q, err := url.ParseQuery(rec.Query)
	require.NoError(t, err)
	require.Equal(t, []string{"sh", "-c", podExecShell}, q["command"])
	require.Equal(t, "main", q.Get("container"))
	require.Equal(t, "true", q.Get("tty"))
	require.Empty(t, q.Get("stderr"), "Kubernetes refuses stderr with a TTY")
	require.Equal(t, "hub:users", rec.Header.Get(api.HeaderIdentityGroup))
	require.Equal(t, "hub:local:alice", rec.Header.Get(api.HeaderIdentityUser))

	// The error channel ends the session with the exit code.
	writeFrame(t, conn, websocket.MessageBinary, "exit 3\n")
	code, reason, tail := closeStatus(t, conn)
	require.Equal(t, websocket.StatusNormalClosure, code)
	require.Equal(t, "process exited with code 3", reason)
	require.Contains(t, tail, "[session closed: process exited with code 3]")

	require.Eventually(t, func() bool { return len(h.podEventsOf(t, pod.ID, store.EventPodExecClosed)) == 1 }, 5*time.Second, 10*time.Millisecond)
	opened := h.podEventsOf(t, pod.ID, store.EventPodExecOpened)
	require.Len(t, opened, 1)
	require.Equal(t, "local:alice", opened[0].Actor)
	require.Contains(t, h.podEventsOf(t, pod.ID, store.EventPodExecClosed)[0].Message, "process exited with code 3")
	require.Empty(t, h.podEventsOf(t, pod.ID, store.EventPodAdminAccess))
	require.Eventually(t, func() bool { return h.srv.podExecs.Active() == 0 }, 5*time.Second, 10*time.Millisecond)
}

// Piped exec (spec 13 §10): ?tty=false runs without a TTY, with stderr;
// stdin_eof closes stdin, and output is relayed until the process ends.
func TestPodExecPiped(t *testing.T) {
	h := newStreamHub(t)
	pod := h.pods["alice"]
	resp := h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+pod.ID+"/exec?tty=bogus")
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Equal(t, api.CodeValidation, readAPIError(t, resp).Code)

	conn, _, err := h.execDial(t, "alice", pod.ID, "?tty=false")
	require.NoError(t, err)
	readFrame(t, conn)                                                                   // ready
	writeFrame(t, conn, websocket.MessageText, `{"type":"resize","cols":120,"rows":40}`) // no TTY: not forwarded
	writeFrame(t, conn, websocket.MessageBinary, "echo ok\n")
	_, out := readFrame(t, conn)
	require.Equal(t, "echo ok\n", out)
	writeFrame(t, conn, websocket.MessageText, `{"type":"stdin_eof"}`)
	writeFrame(t, conn, websocket.MessageBinary, "after eof\n") // dropped: stdin is closed
	code, reason, tail := closeStatus(t, conn)
	require.Equal(t, websocket.StatusNormalClosure, code)
	require.Equal(t, string(podexec.ReasonExited), reason)
	require.Equal(t, "on stderr\nok\n", tail, "output after stdin_eof, stderr merged, no session banner")
	require.NotContains(t, tail, "after eof")

	q, err := url.ParseQuery(h.api.last(t, "/exec").Query)
	require.NoError(t, err)
	require.Equal(t, "false", q.Get("tty"))
	require.Equal(t, "true", q.Get("stderr"))
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	require.Empty(t, h.api.resizes)
	require.Equal(t, []string{"\xff\x00"}, h.api.closes, "stdin_eof is one [255,0]")
}

func TestPodExecAdminAccess(t *testing.T) {
	h := newStreamHub(t)
	pod := h.pods["alice"]
	conn, _, err := h.execDial(t, "admin", pod.ID)
	require.NoError(t, err)
	readFrame(t, conn)
	require.Equal(t, "hub:admins", h.api.last(t, "/exec").Header.Get(api.HeaderIdentityGroup))
	evs := h.podEventsOf(t, pod.ID, store.EventPodAdminAccess)
	require.Len(t, evs, 1)
	require.Contains(t, evs[0].Message, "the terminal")
	require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool { return len(h.podEventsOf(t, pod.ID, store.EventPodExecClosed)) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Contains(t, h.podEventsOf(t, pod.ID, store.EventPodExecClosed)[0].Message, string(podexec.ReasonClient))
}

func TestPodExecLimitsAndErrors(t *testing.T) {
	h := newStreamHub(t, func(c *config.Config) {
		c.PodExecMaxSessions = 1
		c.PodExecIdleTimeout = 300 * time.Millisecond
	})
	pod := h.pods["alice"]

	// A plain GET: 426.
	resp := h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+pod.ID+"/exec")
	require.Equal(t, http.StatusUpgradeRequired, resp.StatusCode)

	conn, _, err := h.execDial(t, "alice", pod.ID)
	require.NoError(t, err)
	readFrame(t, conn)

	// One session at most: 429.
	_, resp, err = h.execDial(t, "alice", pod.ID)
	require.Error(t, err)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, "30", resp.Header.Get("Retry-After"))
	require.Equal(t, api.CodeTooManySessions, readAPIError(t, resp).Code)

	// The idle timeout closes it with 1001.
	code, reason, _ := closeStatus(t, conn)
	require.Equal(t, websocket.StatusGoingAway, code)
	require.Equal(t, string(podexec.ReasonIdle), reason)
	require.Eventually(t, func() bool { return h.srv.podExecs.Active() == 0 }, 5*time.Second, 10*time.Millisecond)

	// The cluster refuses the upgrade: the socket closes with its reason,
	// and no exec_opened is recorded for it.
	h.api.refuse.Store(http.StatusForbidden)
	conn, _, err = h.execDial(t, "alice", pod.ID)
	require.NoError(t, err)
	code, reason, tail := closeStatus(t, conn)
	require.Equal(t, websocket.StatusInternalError, code)
	require.Contains(t, reason, "HTTP 403")
	require.Contains(t, tail, "forbidden")
	require.Len(t, h.podEventsOf(t, pod.ID, store.EventPodExecOpened), 1, "only the first session opened")
}

func TestPodEvents(t *testing.T) {
	h := newStreamHub(t)
	ctx := context.Background()
	pod := h.pods["alice"]
	_, err := h.st.AddPodEvent(ctx, pod.ID, api.Event{ClusterID: h.cluster, Type: store.EventPodCreated, Actor: "local:alice", IP: "10.0.0.1", Message: "created"})
	require.NoError(t, err)

	resp := h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+pod.ID+"/events")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	list := decode[api.PodEventList](t, resp)
	require.Equal(t, api.KubernetesEventsAvailable, list.KubernetesEvents)
	require.Len(t, list.Items, 3)
	require.Equal(t, "hub", list.Items[0].Source, "the hub event is the newest")
	require.Equal(t, store.EventPodCreated, list.Items[0].Type)
	require.Equal(t, "local:alice", list.Items[0].Actor)
	require.Equal(t, api.PodEvent{Source: "kubernetes", Time: time.Date(2020, 11, 30, 10, 0, 5, 0, time.UTC), Type: "Normal",
		Reason: "R-Pod", Message: "m", Object: "Pod/" + pod.ID + "-0", Count: 2}, list.Items[1])
	require.Equal(t, "PersistentVolumeClaim/"+pod.ID+"-data", list.Items[2].Object)
	raw, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "10.0.0.1", "no client IPs")
	require.Equal(t, "hub:users", h.api.last(t, "/events").Header.Get(api.HeaderIdentityGroup))
	require.Empty(t, h.podEventsOf(t, pod.ID, store.EventPodAdminAccess), "reading events is not D7 access")

	// A disconnected cluster: hub events only.
	c, err := h.st.CreateCluster(ctx, store.NewCluster{ID: ids.NewClusterID(), Name: "edge-2", TokenHash: "h"})
	require.NoError(t, err)
	other := h.runningPod(t, "alice", c.ID, "far")
	resp = h.as(t, "alice", http.MethodGet, "/api/v1/pods/"+other.ID+"/events")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	list = decode[api.PodEventList](t, resp)
	require.Equal(t, api.KubernetesEventsUnavailable, list.KubernetesEvents)
	require.Empty(t, list.Items)
}

// TestPodForwardSSHPort: port 2222 (api.SSHPort) is forwardable on any pod
// only while the hub runs SSH in pods (HUB_POD_TOOLS_IMAGE; spec 13 §10.4).
func TestPodForwardSSHPort(t *testing.T) {
	pod := store.Pod{Pod: api.Pod{Ports: []api.PodPort{{Port: 8888}}}}
	q := url.Values{"ports": {"2222,8888"}}
	_, verr := podForwardPorts(pod, q, false)
	require.NotNil(t, verr)
	require.Contains(t, verr.Error(), `"2222" is not a declared port; must be among the pod's ports: 8888`)
	got, verr := podForwardPorts(pod, q, true)
	require.Nil(t, verr)
	require.Equal(t, []string{"2222", "8888"}, got)
	_, verr = podForwardPorts(pod, url.Values{"ports": {"22"}}, true)
	require.Contains(t, verr.Error(), "8888, 2222")
	// A pod with no ports at all still gets SSH.
	got, verr = podForwardPorts(store.Pod{}, url.Values{"ports": {"2222"}}, true)
	require.Nil(t, verr)
	require.Equal(t, []string{"2222"}, got)

	h := newStreamHub(t, func(c *config.Config) { c.PodToolsImage = "gpucloud-podtools:dev" })
	resp := h.as(t, "op", http.MethodPost, "/api/v1/pods/"+h.pods["op"].ID+"/portforward?ports=2222")
	_ = resp.Body.Close()
	require.Equal(t, "ports=2222", h.api.last(t, "/portforward").Query)
}
