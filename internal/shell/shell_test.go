package shell

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWriteKubeconfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, kubeconfig)
	p := Params{
		ClusterID: "c-abcdefghij", ClusterName: "edge-1",
		ServerURL: "http://127.0.0.1:8080/k8s/c-abcdefghij", Token: "hub_pat_test",
	}
	require.NoError(t, writeKubeconfig(path, p))

	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": "edge-1",
		"clusters": []any{map[string]any{"name": "edge-1", "cluster": map[string]any{
			"server": "http://127.0.0.1:8080/k8s/c-abcdefghij",
		}}},
		"contexts": []any{map[string]any{"name": "edge-1", "context": map[string]any{
			"cluster": "edge-1", "user": "hub", "namespace": "default",
		}}},
		"users": []any{map[string]any{"name": "hub", "user": map[string]any{"token": "hub_pat_test"}}},
	}, got)
	require.NotContains(t, string(data), "insecure-skip-tls-verify")

	require.Error(t, writeKubeconfig(path, p), "never overwrites an existing file")
	require.Error(t, writeKubeconfig(filepath.Join(dir, "x"), Params{ServerURL: "http://x"}), "needs a token")
}

func TestWriteKubeconfigCA(t *testing.T) {
	path := filepath.Join(t.TempDir(), kubeconfig)
	pem := []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	require.NoError(t, writeKubeconfig(path, Params{
		ClusterID: "c-abcdefghij", ServerURL: "https://hub.internal/k8s/c-abcdefghij", Token: "t", CAData: pem,
	}))
	var got kubeConfig
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, pem, got.Clusters[0].Cluster.CAData, "base64 in the file, as kubeconfig expects")
	require.Equal(t, "c-abcdefghij", got.CurrentContext, "falls back to the cluster ID without a name")
}

func TestShellEnv(t *testing.T) {
	env := shellEnv("/opt/hub-shell/bin", "/tmp/hub-shell-1", Params{ClusterName: "edge-1"})
	require.Equal(t, []string{
		"PATH=/opt/hub-shell/bin",
		"HOME=/tmp/hub-shell-1",
		"KUBECONFIG=" + filepath.Join("/tmp/hub-shell-1", "kubeconfig"),
		"TERM=xterm-256color",
		"PS1=edge-1 $ ",
		"LANG=C.UTF-8",
	}, env)

	// bash expands PS1: nothing but a validated name gets into it.
	require.Equal(t, "cluster", promptName(Params{ClusterName: "$(id)"}))
	require.Equal(t, "cluster", promptName(Params{ClusterName: ""}))
}

func TestControlMessageSize(t *testing.T) {
	for _, tt := range []struct {
		cols, rows int
		ok         bool
	}{
		{120, 40, true}, {1, 1, true}, {1000, 1000, true},
		{0, 40, false}, {120, 0, false}, {1001, 40, false}, {120, 1001, false}, {-1, -1, false},
	} {
		c, r, ok := controlMessage{Type: "resize", Cols: tt.cols, Rows: tt.rows}.size()
		require.Equal(t, tt.ok, ok, "%dx%d", tt.cols, tt.rows)
		if ok {
			require.Equal(t, uint16(tt.cols), c)
			require.Equal(t, uint16(tt.rows), r)
		}
	}
}

func TestStatSession(t *testing.T) {
	sid, ok := statSession([]byte("4242 (kube ctl) S 1 4242 4200 34816 4242 4194560 ..."))
	require.True(t, ok)
	require.Equal(t, 4200, sid)
	sid, ok = statSession([]byte("7 (a) b) (c) R 1 7 99 0"))
	require.True(t, ok, "comm with parentheses")
	require.Equal(t, 99, sid)
	for _, bad := range []string{"", "1 (x", "1 (x) S 1 2", "1 (x) S 1 2 nope"} {
		_, ok := statSession([]byte(bad))
		require.False(t, ok, bad)
	}
}

func TestManagerLimitAndShutdown(t *testing.T) {
	m := NewManager(Config{BinDir: "rel/bin", MaxSessions: 2, IdleTimeout: time.Minute})
	require.True(t, filepath.IsAbs(m.cfg.BinDir), "relative bin dir made absolute")
	require.Equal(t, DefaultKillGrace, m.cfg.KillGrace)

	ctx1, rel1, ok := m.Acquire(context.Background())
	require.True(t, ok)
	_, rel2, ok := m.Acquire(context.Background())
	require.True(t, ok)
	_, _, ok = m.Acquire(context.Background())
	require.False(t, ok, "limit reached")
	require.Equal(t, 2, m.Active())

	rel2()
	rel2() // idempotent
	require.Equal(t, 1, m.Active())
	ctx3, rel3, ok := m.Acquire(context.Background())
	require.True(t, ok, "a released slot is free again")

	// Shutdown cancels the running sessions and waits for their release.
	go func() {
		<-ctx1.Done()
		rel1()
	}()
	go func() {
		<-ctx3.Done()
		rel3()
	}()
	m.Shutdown(5 * time.Second)
	require.Zero(t, m.Active())
	_, _, ok = m.Acquire(context.Background())
	require.False(t, ok, "no new sessions after Shutdown")
}

func TestManagerParentContext(t *testing.T) {
	m := NewManager(Config{MaxSessions: 1, IdleTimeout: time.Minute})
	parent, cancel := context.WithCancel(context.Background())
	ctx, release, ok := m.Acquire(parent)
	require.True(t, ok)
	defer release()
	cancel()
	<-ctx.Done()
	require.Equal(t, 1, m.Active(), "the slot is held until release")
}
