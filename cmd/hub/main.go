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
	"github.com/jxdn/gpucloud-hub/internal/litellm"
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
	catalog = catalog.WithPodLinks(cfg.PodsPublicURL).WithPodTools(cfg.PodToolsImage)
	if err != nil {
		return err
	}
	// Endpoint changes wake the clusters' desired-state long-polls (spec 09
	// §6.5, §9.2) and the LiteLLM model reconciler (spec 12 §3.2).
	notifier := desired.NewNotifier()
	var meter *litellm.Addon // nil-safe Kick; set below when the add-on is on
	st, err := store.Open(ctx, cfg.DataDir, store.WithChangeNotifier(func(clusterID string) {
		notifier.Notify(clusterID)
		meter.Kick()
	}))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if cfg.LiteLLMURL != "" {
		meter = litellm.New(litellm.Options{
			Client:      litellm.NewClient(cfg.LiteLLMURL, cfg.LiteLLMMasterKey.Reveal(), nil),
			KeySecret:   []byte(cfg.LiteLLMKeySecret.Reveal()),
			UpstreamURL: cfg.UpstreamURL,
			UpstreamKey: cfg.UpstreamKey.Reveal(),
			Log:         log.With(slog.String("component", "litellm")),
			TokenName: func(ctx context.Context, id string) string {
				t, err := st.GetAPIToken(ctx, id)
				if err != nil {
					return ""
				}
				return t.Name
			},
		})
	}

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
	var upstreamLn, podsLn net.Listener
	if meter != nil {
		if upstreamLn, err = net.Listen("tcp", cfg.UpstreamAddr); err != nil {
			_ = ln.Close()
			return fmt.Errorf("listen on %s (HUB_UPSTREAM_ADDR): %w", cfg.UpstreamAddr, err)
		}
	}
	if cfg.PodsPublicURL != "" {
		if podsLn, err = net.Listen("tcp", cfg.PodsListenAddr); err != nil {
			_ = ln.Close()
			if upstreamLn != nil {
				_ = upstreamLn.Close()
			}
			return fmt.Errorf("listen on %s (HUB_PODS_LISTEN_ADDR): %w", cfg.PodsListenAddr, err)
		}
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
		slog.Bool("litellm", meter != nil),
	)
	if meter != nil {
		log.Info("LiteLLM metering add-on on: metered /ep calls go through LiteLLM",
			slog.String("litellm_url", cfg.LiteLLMURL),
			slog.String("upstream_listen", upstreamLn.Addr().String()),
			slog.String("upstream_url", cfg.UpstreamURL))
	}
	if podsLn != nil {
		log.Info("browser links on: the pods listener serves /p/ only",
			slog.String("pods_listen", podsLn.Addr().String()), slog.String("pods_public_url", cfg.PodsPublicURL))
	}
	if cfg.AllowInsecureHTTP {
		log.Warn("HUB_ALLOW_INSECURE_HTTP is on: plain http:// URLs are allowed. Use this in tests only")
	}
	if listening != nil {
		listening(ln.Addr().String())
	}

	srv := server.New(cfg, log, st, authSvc, tunnel.NewRegistry(), catalog, notifier, meter)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go srv.RunExternalHealth(ctx)
	upstreamErr := make(chan error, 1)
	if upstreamLn != nil {
		go srv.RunLiteLLM(ctx)
		go func() {
			upstreamErr <- srv.ServeUpstream(ctx, upstreamLn)
			cancel() // the hub stops when either listener fails
		}()
	} else {
		upstreamErr <- nil
	}
	podsErr := make(chan error, 1)
	if podsLn != nil {
		go func() {
			podsErr <- srv.ServePods(ctx, podsLn)
			cancel()
		}()
	} else {
		podsErr <- nil
	}
	err = srv.Serve(ctx, ln)
	cancel()
	if uerr := <-upstreamErr; err == nil && uerr != nil {
		err = fmt.Errorf("upstream listener: %w", uerr)
	}
	if perr := <-podsErr; err == nil && perr != nil {
		err = fmt.Errorf("pods listener: %w", perr)
	}
	if err != nil {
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
