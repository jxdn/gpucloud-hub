package podexec

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestExitReason(t *testing.T) {
	for in, want := range map[string]Reason{
		`{"status":"Success"}`: ReasonExited,
		`{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"137"}]}}`: "process exited with code 137",
		`{"status":"Failure","message":"container not found"}`:                                                         "container not found",
		`{"status":"Failure"}`: ReasonExited,
		`not json`:             ReasonExited,
	} {
		require.Equal(t, want, exitReason([]byte(in)), in)
	}
	require.LessOrEqual(t, len(exitReason([]byte(`{"status":"Failure","message":"`+strings.Repeat("é", 200)+`"}`))), maxReasonBytes)
}

func TestResizeFrame(t *testing.T) {
	require.Equal(t, append([]byte{chResize}, `{"Width":120,"Height":40}`...), resizeFrame([]byte(`{"type":"resize","cols":120,"rows":40}`)))
	for _, in := range []string{`{"type":"resize","cols":0,"rows":40}`, `{"type":"resize","cols":1001,"rows":40}`, `{"type":"x"}`, `nope`} {
		require.Nil(t, resizeFrame([]byte(in)), in)
	}
}

func TestTruncate(t *testing.T) {
	require.Equal(t, "ab", truncate("ab", 5))
	require.Equal(t, "a", truncate("aé", 2), "never splits a character")
}

func TestManager(t *testing.T) {
	m := NewManager(1, nil)
	require.Equal(t, 1, m.MaxSessions())
	ctx, release, ok := m.Acquire(context.Background())
	require.True(t, ok)
	_, _, ok = m.Acquire(context.Background())
	require.False(t, ok, "one session at most")
	require.Equal(t, 1, m.Active())
	go func() { <-ctx.Done(); release(); release() }() // release is idempotent
	m.Shutdown(5 * time.Second)
	require.Equal(t, 0, m.Active())
	_, _, ok = m.Acquire(context.Background())
	require.False(t, ok, "no new sessions after Shutdown")
}

// upstream starts a WebSocket server running serve, offering protos.
func upstream(t *testing.T, protos []string, serve func(*websocket.Conn)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: protos})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		serve(conn)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestDialNeedsV5(t *testing.T) {
	u := upstream(t, []string{"v4.channel.k8s.io"}, func(*websocket.Conn) {})
	_, err := Dial(context.Background(), http.DefaultTransport, u, nil)
	var derr *DialError
	require.ErrorAs(t, err, &derr)
	require.Contains(t, derr.Error(), "Kubernetes 1.30")
}

func TestDialRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"pods \"p-0\" not found"}`))
	}))
	t.Cleanup(srv.Close)
	_, err := Dial(context.Background(), http.DefaultTransport, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	var derr *DialError
	require.ErrorAs(t, err, &derr)
	require.Equal(t, http.StatusNotFound, derr.Status)
	require.Equal(t, `the cluster refused the terminal (HTTP 404): pods "p-0" not found`, derr.Error())
	require.Equal(t, "the cluster refused the terminal (HTTP 502)", (&DialError{Status: 502}).Error())
}

// A broken exec stream ends the session with ReasonLost and 1011.
func TestSessionUpstreamLost(t *testing.T) {
	u := upstream(t, []string{Subprotocol}, func(c *websocket.Conn) {
		_ = c.Write(context.Background(), websocket.MessageBinary, append([]byte{chStdout}, "bye"...))
		_ = c.CloseNow()
	})
	up, err := Dial(context.Background(), http.DefaultTransport, u, nil)
	require.NoError(t, err)

	reasons := make(chan Reason, 1)
	browserSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		reasons <- Session{Browser: conn, Upstream: up, Pod: "p", IdleTimeout: time.Minute}.Run(context.Background())
	}))
	t.Cleanup(browserSrv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(browserSrv.URL, "http"), nil)
	require.NoError(t, err)
	defer func() { _ = b.CloseNow() }()

	_, ready, err := b.Read(ctx)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"ready","pod":"p"}`, string(ready))
	_, out, err := b.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, "bye", string(out))
	for {
		_, _, err = b.Read(ctx)
		if err != nil {
			break
		}
	}
	require.Equal(t, websocket.StatusInternalError, websocket.CloseStatus(err))
	require.Equal(t, ReasonLost, <-reasons)
}
