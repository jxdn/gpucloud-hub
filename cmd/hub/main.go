// Command hub is the NUS-IT GPU Cloud control plane.
//
// It speaks plain HTTP on HUB_LISTEN_ADDR; the gateway in front of it
// terminates TLS (spec 11 §2.5). Configuration is environment variables only
// (see internal/config).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/jxdn/gpucloud-api/version"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/server"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, isTerminal(os.Stderr), nil)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hub:", err)
		os.Exit(1)
	}
}

// run starts the hub and blocks until ctx is cancelled. If listening is not
// nil it receives the bound address once the hub accepts connections (tests
// use HUB_LISTEN_ADDR=127.0.0.1:0).
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer,
	terminal bool, listening func(addr string)) error {

	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: hub [--version]\n\nNUS-IT GPU Cloud hub. Configure it with HUB_* environment variables.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *showVersion {
		_, err := fmt.Fprintln(stdout, "hub", version.String())
		return err
	}

	cfg, err := config.Load(getenv, terminal)
	if err != nil {
		return err
	}
	log := newLogger(cfg, stderr)

	catalog, err := desired.NewCatalog(cfg.MockImage)
	if err != nil {
		return err
	}
	// Endpoint changes wake the clusters' desired-state long-polls (spec 09 §6.5, §9.2).
	notifier := desired.NewNotifier()
	st, err := store.Open(ctx, cfg.DataDir, store.WithChangeNotifier(notifier.Notify))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	// Doc 10 §4.2: make sure an enabled local admin exists before serving.
	local := auth.NewLocal(st, auth.NewHasher(auth.DefaultParams()), log)
	if _, err := local.Bootstrap(ctx, cfg.BootstrapAdminPassword.Reveal()); err != nil {
		return err
	}
	authSvc, err := auth.NewService(st, auth.OptionsFromConfig(cfg, log), local)
	if err != nil {
		return err
	}
	go authSvc.RunSessionCleanup(ctx, auth.SessionCleanupInterval)

	// No agent is connected to a process that just started (spec 09 §9.1).
	if n, err := st.DisconnectAll(ctx); err != nil {
		return err
	} else if n > 0 {
		log.Info("marked clusters disconnected until their agents reconnect", slog.Int64("clusters", n))
	}

	// Web shells live in this process: a web-shell token in the database was
	// left by a hub that stopped without ending its shells (doc 10 §9.4).
	if n, err := st.DeleteEphemeralAPITokens(ctx); err != nil {
		return err
	} else if n > 0 {
		log.Info("deleted web-shell tokens left by a previous run", slog.Int64("tokens", n))
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}
	if cfg.InternalURL == "http://127.0.0.1:0" { // derived from port 0: use the port we got
		_, port, _ := net.SplitHostPort(ln.Addr().String())
		cfg.InternalURL = "http://127.0.0.1:" + port
	}

	log.Info("hub starting",
		slog.String("version", version.String()),
		slog.String("api_version", version.APIVersion()), // "" for workspace builds
		slog.String("listen", ln.Addr().String()),
		slog.String("public_url", cfg.PublicURL),
		slog.String("agent_url", cfg.AgentURL),
		slog.String("internal_url", cfg.InternalURL),
		slog.String("data_dir", cfg.DataDir),
		slog.Bool("agent_ca", cfg.AgentCAFile != ""),
		slog.Bool("mock_runtime", cfg.EnableMockRuntime),
	)
	if cfg.AllowInsecureHTTP {
		log.Warn("HUB_ALLOW_INSECURE_HTTP is on: plain http:// URLs are allowed. Use this in tests only")
	}
	if listening != nil {
		listening(ln.Addr().String())
	}

	if err := server.New(cfg, log, st, authSvc, tunnel.NewRegistry(), catalog, notifier).Serve(ctx, ln); err != nil {
		return err
	}
	log.Info("hub stopped")
	return nil
}

func newLogger(cfg config.Config, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == config.LogFormatText {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
