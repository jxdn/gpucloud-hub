// Package podexec runs the terminal of a GPU pod (spec 13 §5.5): it bridges
// the browser's WebSocket, which speaks the web shell's frame protocol (spec
// 09 §10), to the container's exec, which speaks the Kubernetes
// v5.channel.k8s.io WebSocket protocol. The hub has no client-go; this is
// the whole of the protocol it needs.
//
// Browser side: binary frames are stdin and stdout (stdout and stderr merged
// when there is no TTY); text frames are control messages:
// {"type":"resize","cols":N,"rows":N} resizes the terminal (TTY only), and
// {"type":"stdin_eof"} ends stdin (piped input, e.g. `hubctl pod exec` with
// no terminal): the hub closes the stream's stdin and keeps relaying output
// until the process ends; later input is ignored. Unknown control messages
// are ignored. The hub sends {"type":"ready","pod":"<name>"} first.
//
// Cluster side: every message is binary, and its first byte is the channel:
// 0 stdin, 1 stdout, 2 stderr, 3 error (a metav1.Status when the process
// ends), 4 resize ({"Width":N,"Height":N}), 255 close (v5: the next byte is
// the stream to close).
package podexec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// Subprotocol is the Kubernetes exec protocol the hub speaks. Kubernetes
// 1.30 and newer accept it.
const Subprotocol = "v5.channel.k8s.io"

// Channels of the v5.channel.k8s.io protocol.
const (
	chStdin  byte = 0
	chStdout byte = 1
	chStderr byte = 2
	chError  byte = 3
	chResize byte = 4
	chClose  byte = 255
)

const (
	// MaxMessageBytes bounds one browser → hub frame, as for the web shell.
	MaxMessageBytes = 64 << 10
	// maxUpstreamBytes bounds one cluster → hub frame.
	maxUpstreamBytes = 1 << 20
	maxTermSize      = 1000
	closeWait        = 2 * time.Second
	maxReasonBytes   = 120 // a close reason must fit in 123 bytes
)

// Reason says why a session ended. It goes into pod.exec_closed and the
// WebSocket close frame.
type Reason string

// Reasons a session ends. A process that ends gets a Reason of its own
// ("process exited", "process exited with code 2", or the cluster's message).
const (
	ReasonClient   Reason = "client disconnected"
	ReasonExited   Reason = "process exited"
	ReasonIdle     Reason = "idle timeout"
	ReasonShutdown Reason = "hub shutting down"
	ReasonLost     Reason = "connection to the pod lost"
)

// Manager limits concurrent sessions (HUB_POD_EXEC_MAX_SESSIONS) and ends
// them all on Shutdown.
type Manager struct {
	max  int
	base context.Context // cancelled by Shutdown
	stop context.CancelFunc
	log  *slog.Logger

	mu     sync.Mutex
	active int
	wg     sync.WaitGroup
}

// NewManager returns a Manager for up to max sessions. log may be nil.
func NewManager(max int, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	base, stop := context.WithCancel(context.Background())
	return &Manager{max: max, base: base, stop: stop, log: log}
}

// MaxSessions is the configured session limit.
func (m *Manager) MaxSessions() int { return m.max }

// Acquire reserves a session slot. It returns false when MaxSessions are
// open or the manager is shutting down. Otherwise the returned context ends
// with parent, with release, or with Shutdown; the caller must call release
// exactly once, after all its cleanup (Shutdown waits for it).
func (m *Manager) Acquire(parent context.Context) (context.Context, func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active >= m.max || m.base.Err() != nil {
		return nil, nil, false
	}
	m.active++
	m.wg.Add(1)
	ctx, cancel := context.WithCancel(parent)
	stopAfter := context.AfterFunc(m.base, cancel)
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			stopAfter()
			cancel()
			m.mu.Lock()
			m.active--
			m.mu.Unlock()
			m.wg.Done()
		})
	}, true
}

// Active is the number of reserved slots.
func (m *Manager) Active() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// Shutdown ends every session and waits up to grace for their slots to be
// released. New Acquire calls fail from now on.
func (m *Manager) Shutdown(grace time.Duration) {
	m.stop()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		m.log.Warn("pod terminals still open after shutdown", slog.Int("sessions", m.Active()))
	}
}

// DialError is a refused exec upgrade: the cluster answered with a status
// other than 101.
type DialError struct {
	Status  int
	Message string // the Kubernetes Status message, if there was one
}

func (e *DialError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("the cluster refused the terminal (HTTP %d)", e.Status)
	}
	return fmt.Sprintf("the cluster refused the terminal (HTTP %d): %s", e.Status, e.Message)
}

// Dial opens an exec stream at rawURL (ws://agent/k8s/.../exec?...) through
// tr, sending hdr (the hub's identity headers). It fails with *DialError
// when the cluster refuses the upgrade, and when it doesn't negotiate
// Subprotocol.
func Dial(ctx context.Context, tr http.RoundTripper, rawURL string, hdr http.Header) (*websocket.Conn, error) {
	conn, resp, err := websocket.Dial(ctx, rawURL, &websocket.DialOptions{
		HTTPClient:      &http.Client{Transport: tr},
		HTTPHeader:      hdr,
		Subprotocols:    []string{Subprotocol},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, &DialError{Status: resp.StatusCode, Message: statusMessage(resp.Body)}
		}
		return nil, err
	}
	if conn.Subprotocol() != Subprotocol {
		_ = conn.CloseNow()
		return nil, &DialError{Status: http.StatusSwitchingProtocols,
			Message: "the cluster doesn't speak " + Subprotocol + ": pods need Kubernetes 1.30 or newer"}
	}
	conn.SetReadLimit(maxUpstreamBytes)
	return conn, nil
}

// statusMessage is the message of a Kubernetes Status body, or "".
func statusMessage(body io.Reader) string {
	if body == nil {
		return ""
	}
	var st struct {
		Message string `json:"message"`
	}
	if json.NewDecoder(io.LimitReader(body, 1024)).Decode(&st) != nil {
		return ""
	}
	return truncate(st.Message, 200)
}

// Session is one terminal: the browser's WebSocket and the exec stream.
type Session struct {
	Browser     *websocket.Conn
	Upstream    *websocket.Conn
	Pod         string        // the pod's name, for the ready frame
	IdleTimeout time.Duration // reset on every browser frame
	NoTTY       bool          // the exec has no TTY: resize messages are ignored
	Log         *slog.Logger
}

// Run sends the ready frame, then copies frames both ways until the browser
// leaves, the process ends, the idle timeout passes, the exec stream breaks
// or ctx ends. It closes both connections.
//
// As in the web shell, the pumps never read or write with ctx: coder/websocket
// drops the connection, with no close frame, when the context of a read or
// write ends. Their contexts end only after the close frames are sent.
func (s Session) Run(ctx context.Context) Reason {
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	s.Browser.SetReadLimit(MaxMessageBytes)

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWait)
	ready, _ := json.Marshal(readyMessage{Type: "ready", Pod: s.Pod})
	err := s.Browser.Write(wctx, websocket.MessageText, ready)
	cancel()
	if err != nil {
		_ = s.Browser.CloseNow()
		_ = s.Upstream.CloseNow()
		return ReasonClient
	}

	outCtx, stopOut := context.WithCancel(context.Background())
	defer stopOut()
	outDone := make(chan Reason, 1)
	go s.pumpOutput(outCtx, outDone)

	inCtx, stopIn := context.WithCancel(context.Background())
	defer stopIn()
	activity := make(chan struct{}, 1)
	inDone := make(chan struct{})
	go s.pumpInput(inCtx, activity, inDone)

	idle := time.NewTimer(s.IdleTimeout)
	defer idle.Stop()

	var reason Reason
	for reason == "" {
		select {
		case <-activity:
			idle.Reset(s.IdleTimeout)
		case <-inDone:
			reason = ReasonClient
		case reason = <-outDone:
		case <-idle.C:
			reason = ReasonIdle
		case <-ctx.Done():
			reason = ReasonShutdown
		}
	}

	switch reason {
	case ReasonClient:
		s.closeUpstream()
		_ = s.Browser.CloseNow()
	default:
		s.closeUpstream()
		s.notify(reason)
	}
	stopOut()
	stopIn()
	select {
	case <-inDone:
	case <-time.After(closeWait):
	}
	return reason
}

// closeUpstream closes stdin (channel 255), then the exec stream.
func (s Session) closeUpstream() {
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	_ = s.Upstream.Write(ctx, websocket.MessageBinary, []byte{chClose, chStdin})
	_ = s.Upstream.Close(websocket.StatusNormalClosure, "")
}

// notify prints why the session ended (in a terminal) and closes the
// browser's WebSocket with the reason.
func (s Session) notify(reason Reason) {
	code := websocket.StatusNormalClosure
	switch reason {
	case ReasonIdle, ReasonShutdown:
		code = websocket.StatusGoingAway
	case ReasonLost:
		code = websocket.StatusInternalError
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	if !s.NoTTY { // piped output stays exactly the process's output
		_ = s.Browser.Write(ctx, websocket.MessageBinary, []byte("\r\n[session closed: "+string(reason)+"]\r\n"))
	}
	_ = s.Browser.Close(code, truncate(string(reason), maxReasonBytes))
}

// pumpOutput copies stdout and stderr to the browser until the error
// channel reports the process's end (that Reason) or the stream breaks
// (ReasonLost).
func (s Session) pumpOutput(ctx context.Context, done chan<- Reason) {
	for {
		typ, data, err := s.Upstream.Read(ctx)
		if err != nil {
			done <- ReasonLost
			return
		}
		if typ != websocket.MessageBinary || len(data) == 0 {
			continue
		}
		switch data[0] {
		case chStdout, chStderr:
			if len(data) > 1 {
				if err := s.Browser.Write(ctx, websocket.MessageBinary, data[1:]); err != nil {
					done <- ReasonClient
					return
				}
			}
		case chError:
			done <- exitReason(data[1:])
			return
		}
	}
}

// pumpInput copies browser stdin to channel 0, resizes to channel 4 and
// stdin_eof to a channel 255 close of stdin, and signals activity for the
// idle timeout.
func (s Session) pumpInput(ctx context.Context, activity chan<- struct{}, done chan<- struct{}) {
	defer close(done)
	eof := false
	for {
		typ, data, err := s.Browser.Read(ctx)
		if err != nil {
			return
		}
		select {
		case activity <- struct{}{}:
		default:
		}
		var frame []byte
		switch {
		case eof:
			continue // stdin is closed
		case typ == websocket.MessageBinary:
			frame = append([]byte{chStdin}, data...)
		case controlType(data) == "stdin_eof":
			frame, eof = []byte{chClose, chStdin}, true
		case !s.NoTTY:
			frame = resizeFrame(data)
		}
		if frame == nil {
			continue
		}
		if err := s.Upstream.Write(ctx, websocket.MessageBinary, frame); err != nil {
			return
		}
	}
}

// controlType is the type of a browser control message, or "".
func controlType(data []byte) string {
	var msg struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(data, &msg)
	return msg.Type
}

// resizeFrame turns a browser control message into a channel 4 frame, or
// nil for anything else (ignored, so newer portals keep working).
func resizeFrame(data []byte) []byte {
	var msg struct {
		Type string `json:"type"`
		Cols int    `json:"cols"`
		Rows int    `json:"rows"`
	}
	if json.Unmarshal(data, &msg) != nil || msg.Type != "resize" ||
		msg.Cols < 1 || msg.Cols > maxTermSize || msg.Rows < 1 || msg.Rows > maxTermSize {
		return nil
	}
	b, _ := json.Marshal(struct{ Width, Height int }{msg.Cols, msg.Rows})
	return append([]byte{chResize}, b...)
}

// exitReason reads the error channel's metav1.Status.
func exitReason(data []byte) Reason {
	var st struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
		Details struct {
			Causes []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"causes"`
		} `json:"details"`
	}
	if json.Unmarshal(data, &st) != nil {
		return ReasonExited
	}
	if st.Status == "Success" {
		return ReasonExited
	}
	if st.Reason == "NonZeroExitCode" {
		for _, c := range st.Details.Causes {
			if c.Reason == "ExitCode" {
				return Reason("process exited with code " + truncate(c.Message, 10))
			}
		}
	}
	if msg := strings.TrimSpace(st.Message); msg != "" {
		return Reason(truncate(msg, maxReasonBytes))
	}
	return ReasonExited
}

type readyMessage struct {
	Type string `json:"type"`
	Pod  string `json:"pod"`
}

// truncate cuts s to at most n bytes, on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
