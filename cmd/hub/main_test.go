package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"flag"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, run(context.Background(), []string{"--version"}, nil, &out, io.Discard, false, nil))
	require.True(t, strings.HasPrefix(out.String(), "hub "), out.String())
}

func TestBadArgs(t *testing.T) {
	err := run(context.Background(), []string{"--nope"}, nil, io.Discard, io.Discard, false, nil)
	require.Error(t, err)
	err = run(context.Background(), []string{"serve"}, nil, io.Discard, io.Discard, false, nil)
	require.ErrorContains(t, err, "unexpected arguments")
	err = run(context.Background(), []string{"-h"}, nil, io.Discard, io.Discard, false, nil)
	require.ErrorIs(t, err, flag.ErrHelp)
}

func TestRefusesPlainHTTPPublicURL(t *testing.T) {
	env := map[string]string{"HUB_DATA_DIR": t.TempDir(), "HUB_PUBLIC_URL": "http://localhost:8080"}
	err := run(context.Background(), nil, func(k string) string { return env[k] }, io.Discard, io.Discard, false, nil)
	require.ErrorContains(t, err, "HUB_PUBLIC_URL")
	require.ErrorContains(t, err, "https://")
}

func TestRunServesAndStops(t *testing.T) {
	env := map[string]string{
		"HUB_DATA_DIR":    t.TempDir(),
		"HUB_LISTEN_ADDR": "127.0.0.1:0",
	}
	logs := &syncBuffer{}
	addrc := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, nil, func(k string) string { return env[k] }, io.Discard, logs, false,
			func(addr string) { addrc <- addr })
	}()

	var addr string
	select {
	case addr = <-addrc:
	case err := <-done:
		t.Fatalf("hub exited early: %v\n%s", err, logs)
	case <-time.After(10 * time.Second):
		t.Fatal("hub did not start")
	}

	// No keep-alive: Go's client may pre-dial a spare connection, and Shutdown
	// waits up to 5 s for a connection that never sent a request.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := client.Get("http://" + addr + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
	}

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("hub did not stop")
	}
	require.Contains(t, logs.String(), `"msg":"hub starting"`, "JSON logs when not on a terminal")
	require.Contains(t, logs.String(), `"msg":"hub stopped"`)
	require.Contains(t, logs.String(), `"internal_url":"https://localhost:8443"`, "the web shell URL defaults to the public URL")
	require.Regexp(t, `"level":"WARN","msg":"bootstrap admin created: username=admin password=[A-Z2-7]{20} \(change it on first login\)"`,
		logs.String(), "first start without HUB_BOOTSTRAP_ADMIN_PASSWORD")
}

// startAndStop runs the hub until it is listening, then stops it, and returns its logs.
func startAndStop(t *testing.T, env map[string]string) string {
	t.Helper()
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, nil, func(k string) string { return env[k] }, io.Discard, logs, false,
			func(string) { close(started) })
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("hub exited early: %v\n%s", err, logs)
	case <-time.After(15 * time.Second):
		t.Fatal("hub did not start")
	}
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("hub did not stop")
	}
	return logs.String()
}

func TestBootstrapAdminPasswordFromEnv(t *testing.T) {
	pw := "pw-" + rand.Text()
	env := map[string]string{
		"HUB_DATA_DIR":                 t.TempDir(),
		"HUB_LISTEN_ADDR":              "127.0.0.1:0",
		"HUB_BOOTSTRAP_ADMIN_PASSWORD": pw,
	}
	logs := startAndStop(t, env)
	require.Contains(t, logs, "bootstrap admin created with the password from HUB_BOOTSTRAP_ADMIN_PASSWORD")
	require.NotContains(t, logs, pw)

	// Restart: nothing is created or changed again.
	logs = startAndStop(t, env)
	require.NotContains(t, logs, "bootstrap admin created")
	require.Contains(t, logs, "HUB_BOOTSTRAP_ADMIN_PASSWORD is ignored")
	require.NotContains(t, logs, pw)
}

func TestGeneratedBootstrapPasswordLoggedOnce(t *testing.T) {
	env := map[string]string{"HUB_DATA_DIR": t.TempDir(), "HUB_LISTEN_ADDR": "127.0.0.1:0"}
	require.Contains(t, startAndStop(t, env), "bootstrap admin created: username=admin password=")
	require.NotContains(t, startAndStop(t, env), "bootstrap admin created", "not on restart")
}

func TestRefusesWeakBootstrapPassword(t *testing.T) {
	pw := "Password1234"
	env := map[string]string{"HUB_DATA_DIR": t.TempDir(), "HUB_LISTEN_ADDR": "127.0.0.1:0", "HUB_BOOTSTRAP_ADMIN_PASSWORD": pw}
	logs := &syncBuffer{}
	err := run(context.Background(), nil, func(k string) string { return env[k] }, io.Discard, logs, false,
		func(string) { t.Error("hub must not start listening") })
	require.ErrorContains(t, err, "HUB_BOOTSTRAP_ADMIN_PASSWORD: password is too common")
	require.NotContains(t, err.Error(), pw)
	require.NotContains(t, logs.String(), pw)
}
