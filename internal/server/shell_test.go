//go:build !windows

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/shell"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// The web shell tests (spec 09 §12 T18) run real restricted bash under a PTY
// with a fake kubectl as the only command. They need a Unix host.

// fakeKubectl answers a few made-up subcommands. PIDFILE is replaced with an
// absolute path outside the session directory.
const fakeKubectl = `#!/bin/sh
case "$1" in
get) echo "NAME            STATUS"; echo "hub-workloads   Active" ;;
size) /bin/stty size ;;
env) /usr/bin/env; echo END-ENV ;;
sleep) echo "$$ $PPID" > 'PIDFILE.tmp' && /bin/mv 'PIDFILE.tmp' 'PIDFILE'; exec /bin/sleep 300 ;;
*) echo "fake kubectl: $*" ;;
esac
`

type shellFixture struct {
	h       *testHub
	cluster api.CreateClusterResponse
	bin     string // HUB_SHELL_BIN_DIR
	root    string // parent of the session directories
	pidFile string
}

type shellOpts struct {
	max   int
	idle  time.Duration
	agent http.Handler // what the fake agent serves besides /healthz; nil = nothing
}

func newShellFixture(t *testing.T, o shellOpts) *shellFixture {
	t.Helper()
	if o.max == 0 {
		o.max = 2
	}
	if o.idle == 0 {
		o.idle = time.Minute
	}
	f := &shellFixture{bin: t.TempDir(), root: t.TempDir()}
	f.pidFile = filepath.Join(t.TempDir(), "pids")
	script := strings.ReplaceAll(fakeKubectl, "PIDFILE", f.pidFile)
	require.NoError(t, os.WriteFile(filepath.Join(f.bin, "kubectl"), []byte(script), 0o755))

	f.h = newTestHub(t, func(c *config.Config) {
		c.ShellBinDir, c.ShellMaxSessions, c.ShellIdleTimeout = f.bin, o.max, o.idle
	})
	f.h.srv.shells = shell.NewManager(shell.Config{
		BinDir: f.bin, MaxSessions: o.max, IdleTimeout: o.idle, TempDir: f.root,
		KillGrace: 500 * time.Millisecond, Log: f.h.srv.log,
	})
	f.cluster = f.h.createCluster(t, "edge-1")
	startFakeAgentWith(t, f.h, f.cluster.Cluster.ID, f.cluster.Token, o.agent)
	f.h.waitStatus(t, f.cluster.Cluster.ID, api.ClusterConnected, 5*time.Second)
	return f
}

func (f *shellFixture) url(clusterID string) string {
	return "ws" + strings.TrimPrefix(f.h.http.URL, "http") + "/api/v1/clusters/" + clusterID + "/shell"
}

// dial opens the shell of f's cluster with exactly these headers.
func (f *shellFixture) dial(t *testing.T, hdr ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	return f.dialCluster(t, f.cluster.Cluster.ID, hdr...)
}

func (f *shellFixture) dialCluster(t *testing.T, clusterID string, hdr ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	h := http.Header{}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Add(hdr[i], hdr[i+1])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, f.url(clusterID), &websocket.DialOptions{HTTPHeader: h})
	if conn != nil {
		t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, resp, err
}

// adminSession returns headers for a browser admin: session cookie and our Origin.
func (f *shellFixture) adminSession(t *testing.T) []string {
	return []string{"Cookie", f.h.newSession(t, f.h.admin.ID), "Origin", publicOrigin}
}

// sessionDirs lists the session directories that exist now.
func (f *shellFixture) sessionDirs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.root)
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, filepath.Join(f.root, e.Name()))
	}
	return out
}

// term collects what the hub sends on a shell WebSocket.
type term struct {
	conn *websocket.Conn
	mu   sync.Mutex
	out  strings.Builder // binary frames
	text []string        // text frames
	err  error           // why reading stopped
	done chan struct{}
}

func newTerm(conn *websocket.Conn) *term {
	tm := &term{conn: conn, done: make(chan struct{})}
	go func() {
		defer close(tm.done)
		for {
			typ, data, err := conn.Read(context.Background())
			tm.mu.Lock()
			if err != nil {
				tm.err = err
				tm.mu.Unlock()
				return
			}
			if typ == websocket.MessageText {
				tm.text = append(tm.text, string(data))
			} else {
				tm.out.Write(data)
			}
			tm.mu.Unlock()
		}
	}()
	return tm
}

func (tm *term) output() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.out.String()
}

// expect waits until the output after offset from contains s and returns the
// offset just after it.
func (tm *term) expect(t *testing.T, from int, s string) int {
	t.Helper()
	var at int
	require.Eventually(t, func() bool {
		out := tm.output()
		i := strings.Index(out[from:], s)
		if i < 0 {
			return false
		}
		at = from + i + len(s)
		return true
	}, 10*time.Second, 10*time.Millisecond, "waiting for %q; got %q", s, tm.output())
	return at
}

func (tm *term) send(t *testing.T, s string) {
	t.Helper()
	require.NoError(t, tm.conn.Write(context.Background(), websocket.MessageBinary, []byte(s)))
}

func (tm *term) control(t *testing.T, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, tm.conn.Write(context.Background(), websocket.MessageText, data))
}

// closed waits for the hub to close the WebSocket and returns the close frame.
func (tm *term) closed(t *testing.T, within time.Duration) websocket.CloseError {
	t.Helper()
	select {
	case <-tm.done:
	case <-time.After(within):
		t.Fatalf("the hub did not close the shell; output %q", tm.output())
	}
	var ce websocket.CloseError
	require.ErrorAs(t, tm.err, &ce)
	return ce
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// T18 accept: connect, ready frame and banner, `kubectl get ns` prints
// hub-workloads, resize applies, the environment is minimal, the kubeconfig
// carries a working ephemeral token, and closing the WebSocket kills the
// process group, removes the temp dir and deletes the token.
func TestWebShell(t *testing.T) {
	t.Setenv("HUB_BOOTSTRAP_ADMIN_PASSWORD", "leak-check-Passw0rd") // must not reach the shell
	f := newShellFixture(t, shellOpts{})
	h := f.h

	conn, resp, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	tm := newTerm(conn)

	at := tm.expect(t, 0, fmt.Sprintf(shell.Banner, "edge-1"))
	tm.mu.Lock()
	require.Equal(t, []string{`{"type":"ready","cluster":"edge-1"}`}, tm.text, "one ready frame before the shell")
	tm.mu.Unlock()
	at = tm.expect(t, at, "edge-1 $ ")

	tm.send(t, "kubectl get ns\r")
	at = tm.expect(t, at, "hub-workloads")

	tm.control(t, map[string]any{"type": "resize", "cols": 123, "rows": 45})
	tm.control(t, map[string]any{"type": "bogus"})                            // ignored
	tm.control(t, map[string]any{"type": "resize", "cols": 0, "rows": 99999}) // out of range: ignored
	require.NoError(t, conn.Write(context.Background(), websocket.MessageText, []byte("not json")))
	tm.send(t, "kubectl size\r")
	at = tm.expect(t, at, "45 123")

	// Only the spec's variables, nothing from the hub's environment.
	tm.send(t, "kubectl env\r")
	envStart := tm.expect(t, at, "kubectl env")
	at = tm.expect(t, envStart, "END-ENV")
	envOut := tm.output()[envStart:at]
	require.Contains(t, envOut, "PATH="+f.bin+"\r\n")
	require.Contains(t, envOut, "TERM=xterm-256color")
	require.Contains(t, envOut, "LANG=C.UTF-8")
	require.Contains(t, envOut, "HOME="+f.root)
	require.NotContains(t, envOut, "HUB_")
	require.NotContains(t, envOut, "leak-check")

	// The session directory holds the kubeconfig (0600) with a token that
	// works as the admin, is hidden from token lists, and points at the kube
	// proxy on HUB_INTERNAL_URL.
	dirs := f.sessionDirs(t)
	require.Len(t, dirs, 1)
	require.Contains(t, envOut, "KUBECONFIG="+filepath.Join(dirs[0], "kubeconfig"))
	st, err := os.Stat(dirs[0])
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), st.Mode().Perm())
	kc := filepath.Join(dirs[0], "kubeconfig")
	st, err = os.Stat(kc)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	var cfg struct {
		Clusters []struct {
			Cluster map[string]any `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			User struct {
				Token string `json:"token"`
			} `json:"user"`
		} `json:"users"`
	}
	data, err := os.ReadFile(kc)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &cfg))
	require.Equal(t, map[string]any{"server": h.srv.cfg.InternalURL + "/k8s/" + f.cluster.Cluster.ID}, cfg.Clusters[0].Cluster)
	token := cfg.Users[0].User.Token
	resp = h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token)
	require.Equal(t, http.StatusOK, resp.StatusCode, "the shell token acts as the admin")
	toks, err := h.st.ListAPITokens(context.Background(), "")
	require.NoError(t, err)
	for _, tok := range toks {
		require.NotContains(t, tok.Name, "web-shell-", "ephemeral tokens are hidden")
	}
	require.NotContains(t, h.logs.String(), token, "the token is never logged")

	opened := h.events(t, store.EventShellOpened)
	require.Len(t, opened, 1)
	require.Equal(t, f.cluster.Cluster.ID, opened[0].ClusterID)
	require.Equal(t, "local:admin", opened[0].Actor)

	// A long-running command: the hub must kill it when the browser goes away.
	tm.send(t, "kubectl sleep\r")
	var pids []int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(f.pidFile)
		if err != nil {
			return false
		}
		pids = nil
		for _, s := range strings.Fields(string(data)) {
			n, err := strconv.Atoi(s)
			require.NoError(t, err)
			pids = append(pids, n)
		}
		return len(pids) == 2
	}, 10*time.Second, 10*time.Millisecond)
	for _, pid := range pids {
		require.False(t, processGone(pid), "pid %d runs", pid)
	}

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))

	require.Eventually(t, func() bool {
		return processGone(pids[0]) && processGone(pids[1])
	}, 10*time.Second, 20*time.Millisecond, "kubectl (%d) and bash (%d) are killed", pids[0], pids[1])
	require.Eventually(t, func() bool { return h.srv.shells.Active() == 0 }, 10*time.Second, 10*time.Millisecond)
	require.Empty(t, f.sessionDirs(t), "the session directory is removed")
	resp = h.send(t, http.MethodGet, "/api/v1/auth/me", "", "Authorization", "Bearer "+token)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the token is deleted")
	closed := h.events(t, store.EventShellClosed)
	require.Len(t, closed, 1)
	require.Contains(t, closed[0].Message, string(shell.ReasonClient))
	require.Equal(t, "local:admin", closed[0].Actor)
	require.NotContains(t, h.logs.String(), token, "the token is never logged")
}

// When the shell exits, the hub says so and closes normally.
func TestWebShellExit(t *testing.T) {
	f := newShellFixture(t, shellOpts{})
	conn, _, err := f.dial(t, "Authorization", "Bearer "+f.h.adminToken) // hubctl or websocat: no Origin
	require.NoError(t, err)
	tm := newTerm(conn)
	tm.expect(t, 0, "edge-1 $ ")
	tm.send(t, "exit\r")

	ce := tm.closed(t, 10*time.Second)
	require.Equal(t, websocket.StatusNormalClosure, ce.Code)
	require.Equal(t, string(shell.ReasonExited), ce.Reason)
	require.Contains(t, tm.output(), "[session closed: shell exited]")
	require.Eventually(t, func() bool { return f.h.srv.shells.Active() == 0 }, 5*time.Second, 10*time.Millisecond)
	require.Empty(t, f.sessionDirs(t))
	require.Contains(t, f.h.events(t, store.EventShellClosed)[0].Message, string(shell.ReasonExited))
	n, err := f.h.st.DeleteEphemeralAPITokens(context.Background())
	require.NoError(t, err)
	require.Zero(t, n, "the session token was deleted")
}

// T18 accept: the idle timeout (injectable) closes the session.
func TestWebShellIdleTimeout(t *testing.T) {
	f := newShellFixture(t, shellOpts{idle: 500 * time.Millisecond})
	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	tm := newTerm(conn)
	tm.expect(t, 0, "edge-1 $ ")

	ce := tm.closed(t, 10*time.Second)
	require.Equal(t, websocket.StatusGoingAway, ce.Code)
	require.Equal(t, string(shell.ReasonIdle), ce.Reason)
	require.Eventually(t, func() bool { return f.h.srv.shells.Active() == 0 }, 5*time.Second, 10*time.Millisecond)
	require.Empty(t, f.sessionDirs(t))
	require.Contains(t, f.h.events(t, store.EventShellClosed)[0].Message, string(shell.ReasonIdle))
}

// Input resets the idle timeout.
func TestWebShellInputResetsIdle(t *testing.T) {
	f := newShellFixture(t, shellOpts{idle: 700 * time.Millisecond})
	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	tm := newTerm(conn)
	tm.expect(t, 0, "edge-1 $ ")
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		tm.send(t, " ")
		time.Sleep(200 * time.Millisecond)
		select {
		case <-tm.done:
			t.Fatal("closed although the user was typing")
		default:
		}
	}
	ce := tm.closed(t, 10*time.Second)
	require.Equal(t, string(shell.ReasonIdle), ce.Reason)
}

// T18 accept: HUB_SHELL_MAX_SESSIONS → 429 before the upgrade.
func TestWebShellSessionLimit(t *testing.T) {
	f := newShellFixture(t, shellOpts{max: 1})
	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	tm := newTerm(conn)
	tm.expect(t, 0, "edge-1 $ ")

	_, resp, err := f.dial(t, f.adminSession(t)...)
	require.Error(t, err)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, "30", resp.Header.Get("Retry-After"))
	require.Equal(t, api.CodeRateLimited, readAPIError(t, resp).Code)

	require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool { return f.h.srv.shells.Active() == 0 }, 10*time.Second, 10*time.Millisecond)
	conn2, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err, "the slot is free again")
	newTerm(conn2).expect(t, 0, "edge-1 $ ")
}

// Admin only, the Origin check for cookie upgrades, the password change gate,
// and the pre-upgrade errors (doc 10 §6, §9.4; spec 09 §10 step 1).
func TestWebShellAccess(t *testing.T) {
	f := newShellFixture(t, shellOpts{})
	h := f.h
	viewer := h.addUser(t, "viewer1", api.RoleViewer)
	operator := h.addUser(t, "operator1", api.RoleOperator)
	mustChange := h.addLocalUser(t, "admin2", api.RoleAdmin, "Temp-Passw0rd-1", true)
	missing := "c-zzzzzzzzzz"
	pending := h.createCluster(t, "edge-2") // no agent

	for _, tt := range []struct {
		name    string
		cluster string
		hdr     []string
		status  int
		code    string
	}{
		{"anonymous", "", nil, 401, api.CodeUnauthenticated},
		{"viewer session", "", []string{"Cookie", h.newSession(t, viewer.ID), "Origin", publicOrigin}, 403, api.CodeForbidden},
		{"operator token", "", []string{"Authorization", "Bearer " + h.newToken(t, operator.ID, "op")}, 403, api.CodeForbidden},
		{"cross-site origin", "", []string{"Cookie", h.newSession(t, h.admin.ID), "Origin", "https://evil.example"}, 403, api.CodeCSRF},
		{"cookie without origin", "", []string{"Cookie", h.newSession(t, h.admin.ID)}, 403, api.CodeCSRF},
		{"cross-site fetch", "", []string{"Cookie", h.newSession(t, h.admin.ID), "Sec-Fetch-Site", "cross-site"}, 403, api.CodeCSRF},
		{"must change password", "", []string{"Cookie", h.newSession(t, mustChange.ID), "Origin", publicOrigin}, 403, api.CodePasswordChangeRequired},
		{"unknown cluster", missing, []string{"Authorization", "Bearer " + h.adminToken}, 404, api.CodeNotFound},
		{"not connected", pending.Cluster.ID, []string{"Authorization", "Bearer " + h.adminToken}, 503, api.CodeClusterNotConnected},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id := tt.cluster
			if id == "" {
				id = f.cluster.Cluster.ID
			}
			_, resp, err := f.dialCluster(t, id, tt.hdr...)
			require.Error(t, err)
			require.Equal(t, tt.status, resp.StatusCode)
			require.Equal(t, tt.code, readAPIError(t, resp).Code)
		})
	}

	t.Run("plain GET", func(t *testing.T) {
		resp := h.send(t, http.MethodGet, "/api/v1/clusters/"+f.cluster.Cluster.ID+"/shell", "", "Authorization", "Bearer "+h.adminToken)
		require.Equal(t, http.StatusUpgradeRequired, resp.StatusCode)
		require.Equal(t, codeUpgradeMissing, readAPIError(t, resp).Code)
	})
	t.Run("same-origin fetch without Origin", func(t *testing.T) {
		conn, _, err := f.dial(t, "Cookie", h.newSession(t, h.admin.ID), "Sec-Fetch-Site", "same-origin")
		require.NoError(t, err)
		newTerm(conn).expect(t, 0, "edge-1 $ ")
	})
	t.Run("token with a foreign Origin", func(t *testing.T) {
		// csrf exempts tokens, but the upgrade still checks the Origin.
		_, resp, err := f.dial(t, "Authorization", "Bearer "+h.adminToken, "Origin", "https://evil.example")
		require.Error(t, err)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	})
	require.Len(t, h.events(t, store.EventShellOpened), 1, "only the allowed shell was opened")
}

// Hub shutdown ends open shells, deletes their tokens and waits for them.
func TestWebShellShutdown(t *testing.T) {
	f := newShellFixture(t, shellOpts{})
	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	tm := newTerm(conn)
	tm.expect(t, 0, "edge-1 $ ")

	f.h.srv.shells.Shutdown(10 * time.Second)
	require.Zero(t, f.h.srv.shells.Active())
	ce := tm.closed(t, 5*time.Second)
	require.Equal(t, websocket.StatusGoingAway, ce.Code)
	require.Equal(t, string(shell.ReasonShutdown), ce.Reason)
	require.Empty(t, f.sessionDirs(t))
	n, err := f.h.st.DeleteEphemeralAPITokens(context.Background())
	require.NoError(t, err)
	require.Zero(t, n)
}
