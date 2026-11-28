// Package shell runs the hub's web terminal (spec 09 §10, doc 10 §9.4): one
// restricted bash under a PTY per WebSocket, with only kubectl on PATH and a
// kubeconfig that points at the hub's own kube proxy.
//
// Restricted bash is not a sandbox, which is why the route is admin-only.
package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jxdn/gpucloud-api/api"
)

// Defaults and limits.
const (
	// DefaultKillGrace is how long the shell's process group has between
	// SIGHUP and SIGKILL (spec 09 §10 step 6).
	DefaultKillGrace = 2 * time.Second

	// MaxMessageBytes bounds one browser → hub frame (keystrokes, a paste or
	// a control message). Larger frames close the connection (1009).
	MaxMessageBytes = 64 << 10

	outputBufBytes = 32 << 10 // PTY → browser read size
	maxTermSize    = 1000     // largest accepted cols or rows
	initialCols    = 80
	initialRows    = 24

	flushWait   = time.Second     // for the last output after the shell exits
	closeWait   = 2 * time.Second // for the close notice and handshake
	reapWait    = 5 * time.Second // for the shell to be reaped after SIGKILL
	kubeconfig  = "kubeconfig"
	tempPattern = "hub-shell-"
)

// Banner is printed on connect (spec 09 §10 step 7); %s is the cluster name.
const Banner = "Connected to %s through hub. Only kubectl is available. Type 'kubectl get nodes' to start.\r\n"

// Config configures a Manager.
type Config struct {
	BinDir      string        // HUB_SHELL_BIN_DIR: the only directory on the shell's PATH
	MaxSessions int           // HUB_SHELL_MAX_SESSIONS
	IdleTimeout time.Duration // HUB_SHELL_IDLE_TIMEOUT, reset on every browser message
	BashPath    string        // "" = the first of /bin/bash, /usr/bin/bash that exists
	TempDir     string        // parent of the per-session directories; "" = os.TempDir()
	KillGrace   time.Duration // 0 = DefaultKillGrace
	Log         *slog.Logger  // nil = discard
}

// Reason says why a session ended. It goes into the shell.closed event and
// the WebSocket close frame.
type Reason string

// Reasons a session ends.
const (
	ReasonClient   Reason = "client disconnected"
	ReasonExited   Reason = "shell exited"
	ReasonIdle     Reason = "idle timeout"
	ReasonLifetime Reason = "session time limit reached"
	ReasonShutdown Reason = "hub shutting down"
	ReasonError    Reason = "error"
)

// Params describe one session.
type Params struct {
	ClusterID   string
	ClusterName string
	ServerURL   string        // the kube proxy for this cluster: <HUB_INTERNAL_URL>/k8s/<clusterId>
	CAData      []byte        // PEM to trust for an https ServerURL; nil = system roots
	Token       string        // the ephemeral API token; never logged
	Lifetime    time.Duration // end the session when the token expires; 0 = no limit
}

// Manager limits concurrent sessions and ends them all on Shutdown.
type Manager struct {
	cfg  Config
	log  *slog.Logger
	base context.Context // cancelled by Shutdown
	stop context.CancelFunc

	mu     sync.Mutex
	active int
	wg     sync.WaitGroup
}

// NewManager returns a Manager. A relative BinDir is made absolute, because
// the shell runs in its session directory.
func NewManager(cfg Config) *Manager {
	if cfg.KillGrace <= 0 {
		cfg.KillGrace = DefaultKillGrace
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if abs, err := filepath.Abs(cfg.BinDir); err == nil {
		cfg.BinDir = abs
	}
	if cfg.BashPath == "" {
		cfg.BashPath = findBash()
	}
	base, stop := context.WithCancel(context.Background())
	return &Manager{cfg: cfg, log: cfg.Log, base: base, stop: stop}
}

func findBash() string {
	for _, p := range []string{"/bin/bash", "/usr/bin/bash"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "/bin/bash"
}

// MaxSessions is the configured session limit.
func (m *Manager) MaxSessions() int { return m.cfg.MaxSessions }

// Acquire reserves a session slot. It returns false when MaxSessions are
// running or the manager is shutting down. Otherwise the returned context
// ends with parent, with release, or with Shutdown; the caller must call
// release exactly once, after all its cleanup (Shutdown waits for it).
func (m *Manager) Acquire(parent context.Context) (context.Context, func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active >= m.cfg.MaxSessions || m.base.Err() != nil {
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
// released (hub shutdown). New Acquire calls fail from now on.
func (m *Manager) Shutdown(grace time.Duration) {
	m.stop()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		m.log.Warn("web shells still open after shutdown", slog.Int("sessions", m.Active()))
	}
}

// Run serves one session on conn until the browser disconnects, the shell
// exits, the idle timeout or Lifetime passes, or ctx ends. It creates the
// session directory and kubeconfig, starts the shell, and on the way out kills
// its process group and removes the directory. It closes conn.
func (m *Manager) Run(ctx context.Context, conn *websocket.Conn, p Params) Reason {
	log := m.log.With(slog.String("cluster_id", p.ClusterID))
	conn.SetReadLimit(MaxMessageBytes)

	dir, err := os.MkdirTemp(m.cfg.TempDir, tempPattern) // mode 0700
	if err != nil {
		log.Error("web shell: create session directory", slog.Any("error", err))
		closeWithError(conn, "could not create the session directory")
		return ReasonError
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.Error("web shell: remove session directory", slog.Any("error", err))
		}
	}()
	if err := writeKubeconfig(filepath.Join(dir, kubeconfig), p); err != nil {
		log.Error("web shell: write kubeconfig", slog.Any("error", err))
		closeWithError(conn, "could not write the kubeconfig")
		return ReasonError
	}

	// Not ctx: coder/websocket drops the TCP connection, with no close frame,
	// when a write's context ends, and Shutdown cancels ctx. A shutdown now is
	// seen by serve, which sends the close frame.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWait)
	defer cancel()
	ready, _ := json.Marshal(readyMessage{Type: "ready", Cluster: p.ClusterName})
	if err := conn.Write(wctx, websocket.MessageText, ready); err != nil {
		_ = conn.CloseNow()
		return ReasonClient
	}
	if err := conn.Write(wctx, websocket.MessageBinary, fmt.Appendf(nil, Banner, p.ClusterName)); err != nil {
		_ = conn.CloseNow()
		return ReasonClient
	}

	proc, err := startProc(m.cfg.BashPath, dir, shellEnv(m.cfg.BinDir, dir, p), initialCols, initialRows)
	if err != nil {
		log.Error("web shell: start bash", slog.Any("error", err))
		closeWithError(conn, "could not start the shell")
		return ReasonError
	}
	s := &session{m: m, log: log, conn: conn, proc: proc}
	return s.serve(ctx, p.Lifetime)
}

// session is one running shell.
type session struct {
	m    *Manager
	log  *slog.Logger
	conn *websocket.Conn
	proc *proc
}

// serve runs the session until it ends, then stops the shell and closes the
// WebSocket: with a close frame (code and reason) unless the browser left.
//
// The pumps never write or read with ctx. coder/websocket closes the TCP
// connection, with no close frame, when the context of a write or read in
// progress ends (and when one starts with a context already done). ctx ends
// on hub shutdown, and the shell usually prints something as it gets SIGHUP,
// so writing with ctx would make browsers see "connection lost" instead of
// "hub shutting down". The pumps' contexts end only after notify has sent the
// close frame (or failed to within closeWait).
func (s *session) serve(ctx context.Context, lifetime time.Duration) Reason {
	outCtx, stopOut := context.WithCancel(context.Background())
	defer stopOut()
	outDone := make(chan struct{})
	go s.pumpOutput(outCtx, outDone)

	inCtx, stopIn := context.WithCancel(context.Background())
	defer stopIn()
	activity := make(chan struct{}, 1)
	inDone := make(chan struct{})
	go s.pumpInput(inCtx, activity, inDone)

	idle := time.NewTimer(s.m.cfg.IdleTimeout)
	defer idle.Stop()
	var limit <-chan time.Time
	if lifetime > 0 {
		t := time.NewTimer(lifetime)
		defer t.Stop()
		limit = t.C
	}

	var reason Reason
	for reason == "" {
		select {
		case <-activity:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(s.m.cfg.IdleTimeout)
		case <-inDone:
			reason = ReasonClient
		case <-s.proc.exited:
			reason = ReasonExited
		case <-idle.C:
			reason = ReasonIdle
		case <-limit:
			reason = ReasonLifetime
		case <-ctx.Done():
			reason = ReasonShutdown
		}
	}

	s.proc.terminate(s.m.cfg.KillGrace, s.log)
	// The output pump drains what the shell wrote last, then sees EOF or EIO.
	select {
	case <-outDone:
	case <-time.After(flushWait):
	}
	_ = s.proc.pty.Close()
	// With the PTY closed the output pump ends after its current write. If
	// that write is still blocked, the browser isn't reading and couldn't
	// take a close frame either: drop the connection (bounded wait).
	stuck := false
	select {
	case <-outDone:
	case <-time.After(closeWait):
		stuck = true
	}

	switch {
	case reason == ReasonClient, stuck:
		_ = s.conn.CloseNow()
	default:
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

// notify prints why the session ended and closes the WebSocket.
func (s *session) notify(reason Reason) {
	code := websocket.StatusNormalClosure
	if reason == ReasonShutdown || reason == ReasonIdle {
		code = websocket.StatusGoingAway
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	_ = s.conn.Write(ctx, websocket.MessageBinary, []byte("\r\n[session closed: "+string(reason)+"]\r\n"))
	_ = s.conn.Close(code, string(reason))
}

// pumpOutput copies PTY output to the browser as binary frames. ctx must not
// be the session context (see serve).
func (s *session) pumpOutput(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	buf := make([]byte, outputBufBytes)
	for {
		n, err := s.proc.pty.Read(buf)
		if n > 0 {
			if werr := s.conn.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return // EOF or EIO: the shell is gone, or the PTY was closed
		}
	}
}

// pumpInput copies browser frames to the PTY (binary) or applies control
// messages (text), and signals activity for the idle timeout.
func (s *session) pumpInput(ctx context.Context, activity chan<- struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		typ, data, err := s.conn.Read(ctx)
		if err != nil {
			return
		}
		select {
		case activity <- struct{}{}:
		default:
		}
		switch typ {
		case websocket.MessageBinary:
			if _, err := s.proc.pty.Write(data); err != nil {
				return
			}
		case websocket.MessageText:
			s.control(data)
		}
	}
}

// control applies a JSON control message. Unknown or invalid messages are
// ignored, so newer portals keep working with this hub.
func (s *session) control(data []byte) {
	var msg controlMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		s.log.Debug("web shell: ignoring an invalid control message")
		return
	}
	if msg.Type != "resize" {
		s.log.Debug("web shell: ignoring an unknown control message", slog.String("type", truncate(msg.Type, 32)))
		return
	}
	cols, rows, ok := msg.size()
	if !ok {
		s.log.Debug("web shell: ignoring a resize out of range", slog.Int("cols", msg.Cols), slog.Int("rows", msg.Rows))
		return
	}
	if err := s.proc.resize(cols, rows); err != nil {
		s.log.Debug("web shell: resize failed", slog.Any("error", err))
	}
}

// readyMessage is sent before the shell starts (spec 09 §10 step 5).
type readyMessage struct {
	Type    string `json:"type"`
	Cluster string `json:"cluster"`
}

// controlMessage is a browser → hub text frame: {"type":"resize","cols":120,"rows":40}.
type controlMessage struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

func (c controlMessage) size() (cols, rows uint16, ok bool) {
	if c.Cols < 1 || c.Cols > maxTermSize || c.Rows < 1 || c.Rows > maxTermSize {
		return 0, 0, false
	}
	return uint16(c.Cols), uint16(c.Rows), true
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// closeWithError closes conn with 1011 and a short message for the user.
func closeWithError(conn *websocket.Conn, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageBinary, []byte("\r\n[web shell error: "+msg+"]\r\n"))
	_ = conn.Close(websocket.StatusInternalError, msg)
}

// shellEnv is the shell's whole environment (spec 09 §10 step 3): nothing is
// inherited from the hub, so no HUB_* variable (such as the bootstrap admin
// password) reaches it.
func shellEnv(binDir, home string, p Params) []string {
	return []string{
		"PATH=" + binDir,
		"HOME=" + home,
		"KUBECONFIG=" + filepath.Join(home, kubeconfig),
		"TERM=xterm-256color",
		"PS1=" + promptName(p) + " $ ",
		"LANG=C.UTF-8",
	}
}

// promptName is the cluster name for PS1. bash expands PS1, so anything that
// is not a validated cluster name falls back to a fixed word.
func promptName(p Params) string {
	if api.ValidName(p.ClusterName) {
		return p.ClusterName
	}
	return "cluster"
}

// kubeConfig is the subset of a kubeconfig the shell needs. JSON is valid
// YAML, and encoding/json quotes every value correctly.
type kubeConfig struct {
	APIVersion     string         `json:"apiVersion"`
	Kind           string         `json:"kind"`
	Clusters       []namedCluster `json:"clusters"`
	Contexts       []namedContext `json:"contexts"`
	CurrentContext string         `json:"current-context"`
	Users          []namedUser    `json:"users"`
}

type namedCluster struct {
	Name    string `json:"name"`
	Cluster struct {
		Server string `json:"server"`
		CAData []byte `json:"certificate-authority-data,omitempty"` // base64 in JSON, as kubeconfig expects
	} `json:"cluster"`
}

type namedContext struct {
	Name    string `json:"name"`
	Context struct {
		Cluster   string `json:"cluster"`
		User      string `json:"user"`
		Namespace string `json:"namespace"`
	} `json:"context"`
}

type namedUser struct {
	Name string `json:"name"`
	User struct {
		Token string `json:"token"`
	} `json:"user"`
}

// kubeUserName is the kubeconfig user that holds the token (doc 10 §9.4).
const kubeUserName = "hub"

// writeKubeconfig writes the session's kubeconfig with mode 0600. It never
// skips TLS verification: an https server is verified against CAData or the
// system roots.
func writeKubeconfig(path string, p Params) error {
	if p.ServerURL == "" || p.Token == "" {
		return errors.New("shell: kubeconfig needs a server URL and a token")
	}
	name := p.ClusterName
	if name == "" {
		name = p.ClusterID
	}
	var c namedCluster
	c.Name = name
	c.Cluster.Server = p.ServerURL
	c.Cluster.CAData = p.CAData
	var cx namedContext
	cx.Name = name
	cx.Context.Cluster = name
	cx.Context.User = kubeUserName
	cx.Context.Namespace = "default"
	var u namedUser
	u.Name = kubeUserName
	u.User.Token = p.Token

	data, err := json.MarshalIndent(kubeConfig{
		APIVersion: "v1", Kind: "Config",
		Clusters: []namedCluster{c}, Contexts: []namedContext{cx},
		CurrentContext: name, Users: []namedUser{u},
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("shell: encode kubeconfig: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("shell: create kubeconfig: %w", err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("shell: write kubeconfig: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("shell: write kubeconfig: %w", err)
	}
	return nil
}
