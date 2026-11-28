//go:build !windows

package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/jxdn/gpucloud-hub/internal/shell"
)

// TestWebShellShutdownWhileWriting: the shell prints while the hub shuts
// down. The output pump's writes must not use the context Shutdown cancels:
// coder/websocket closes the TCP connection when a write's context ends, and
// the browser would see "connection lost" instead of the close frame.
func TestWebShellShutdownWhileWriting(t *testing.T) {
	f := newShellFixture(t, shellOpts{})
	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	tm := newTerm(conn)
	at := tm.expect(t, 0, "edge-1 $ ")
	// On SIGHUP bash prints a burst of lines before exiting: many writes
	// after the session context is cancelled.
	tm.send(t, "trap 'for i in 1 2 3 4 5 6 7 8 9 10; do echo bye-$i; done; exit' HUP\r")
	at = tm.expect(t, at, "exit' HUP") // the echo of the command
	tm.expect(t, at, "edge-1 $ ")      // the next prompt: the trap is set

	f.h.srv.shells.Shutdown(10 * time.Second)
	ce := tm.closed(t, 5*time.Second)
	require.Equal(t, websocket.StatusGoingAway, ce.Code)
	require.Equal(t, string(shell.ReasonShutdown), ce.Reason)
	require.Contains(t, tm.output(), "[session closed: hub shutting down]")
}

// TestWebShellShutdownStuckBrowser: a browser that stops reading can't take
// a close frame. Shutdown drops its connection after a bounded wait instead
// of queueing the close behind a write that never finishes.
func TestWebShellShutdownStuckBrowser(t *testing.T) {
	f := newShellFixture(t, shellOpts{})
	conn, _, err := f.dial(t, f.adminSession(t)...)
	require.NoError(t, err)
	// Never read: the shell floods its output until the socket buffers fill.
	require.NoError(t, conn.Write(context.Background(), websocket.MessageBinary,
		[]byte("while :; do echo "+strings.Repeat("x", 200)+"; done\r")))
	time.Sleep(time.Second)

	start := time.Now()
	f.h.srv.shells.Shutdown(10 * time.Second)
	took := time.Since(start)
	require.Zero(t, f.h.srv.shells.Active())
	// KillGrace (500 ms here) + flush wait (1 s) + stuck-pump wait (2 s), with margin.
	require.Less(t, took, 6*time.Second, "shutdown waited on a browser that doesn't read")
	require.Empty(t, f.sessionDirs(t))
}
