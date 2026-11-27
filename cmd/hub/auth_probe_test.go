package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The real binary wiring: the user API is behind authentication, the public
// routes are not, and a restart on the same data dir changes nothing.
func TestRunProtectsUserAPI(t *testing.T) {
	pw := "pw-" + rand.Text()
	env := map[string]string{
		"HUB_DATA_DIR":                 t.TempDir(),
		"HUB_LISTEN_ADDR":              "127.0.0.1:0",
		"HUB_BOOTSTRAP_ADMIN_PASSWORD": pw,
	}
	for round := range 2 {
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
			cancel()
			t.Fatalf("round %d: hub exited early: %v\n%s", round, err, logs)
		case <-time.After(15 * time.Second):
			cancel()
			t.Fatal("hub did not start")
		}

		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		do := func(method, path, body string) (int, string) {
			req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}
		code, _ := do(http.MethodGet, "/healthz", "")
		require.Equal(t, http.StatusOK, code)
		code, _ = do(http.MethodGet, "/readyz", "")
		require.Equal(t, http.StatusOK, code)
		code, _ = do(http.MethodGet, "/ca.pem", "")
		require.Equal(t, http.StatusNotFound, code, "public (no CA configured), not 401")
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			code, body := do(m, "/api/v1/clusters", `{"name":"x"}`)
			require.Equal(t, http.StatusUnauthorized, code, m)
			var e struct{ Code string }
			require.NoError(t, json.Unmarshal([]byte(body), &e))
			require.Equal(t, "unauthenticated", e.Code, m)
		}

		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			t.Fatal("hub did not stop")
		}
		require.NotContains(t, logs.String(), pw)
	}
}

// Decisions in force: no auth.yaml yet, and local login can't be hidden.
func TestRunRefusesUnsupportedAuthSettings(t *testing.T) {
	for key, val := range map[string]string{
		"HUB_AUTH_CONFIG":         "/etc/hub/auth.yaml",
		"HUB_LOCAL_LOGIN_ENABLED": "false",
		"HUB_TRUSTED_PROXIES":     "the-gateway",
		"HUB_TOKEN_MAX_TTL":       "8761h",
	} {
		env := map[string]string{"HUB_DATA_DIR": t.TempDir(), "HUB_LISTEN_ADDR": "127.0.0.1:0", key: val}
		err := run(context.Background(), nil, func(k string) string { return env[k] }, io.Discard, io.Discard, false,
			func(string) { t.Errorf("%s=%s: hub must not start listening", key, val) })
		require.ErrorContains(t, err, key)
	}
}
