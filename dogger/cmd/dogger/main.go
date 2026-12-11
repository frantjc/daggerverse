// Command dogger implements the Docker Engine API with Dagger.
//
//	dogger serve [flags]   serve the Docker Engine API
//	dogger shim CONFIG     run a container's process (see package shim)
//	dogger shim-init ...   become a container's process (see shim.Init)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"dagger.io/dagger"
	"github.com/frantjc/daggerverse/dogger/internal/docker"
	"github.com/frantjc/daggerverse/dogger/internal/shim"
	"github.com/spf13/cobra"
)

// version is set at build time.
var version = "0.0.0-dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newCommand().ExecuteContext(ctx); err != nil && !errors.Is(err, context.Canceled) {
		os.Exit(1)
	}
}

func newCommand() *cobra.Command {
	root := &cobra.Command{
		Use:               "dogger",
		Short:             "Implements the Docker Engine API with Dagger",
		Version:           version,
		SilenceUsage:      true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	root.AddCommand(newServeCommand(), newShimCommand(), newShimInitCommand())
	return root
}

type serveOptions struct {
	addrs    []string
	dataDir  string
	shimPort int
	slog     slogConfig
}

func newServeCommand() *cobra.Command {
	opts := &serveOptions{}
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the Docker Engine API",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return serve(cmd.Context(), opts)
		},
	}
	flags := cmd.Flags()
	flags.StringArrayVar(&opts.addrs, "addr", []string{"tcp://0.0.0.0:2375", "unix:///var/run/docker.sock"}, "address to serve the Docker Engine API on, e.g. tcp://0.0.0.0:2375 or unix:///var/run/docker.sock (repeatable)")
	flags.StringVar(&opts.dataDir, "data-dir", "/var/lib/dogger", "directory for files that dogger hands to Dagger")
	flags.IntVar(&opts.shimPort, "shim-port", shim.DefaultPort, "port for dogger's shim to listen on in each container")
	opts.slog.addFlags(flags)
	return cmd
}

func newShimCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "shim CONFIG",
		Short:  "Run a container's process",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShim(cmd.Context(), args[0])
		},
	}
}

func newShimInitCommand() *cobra.Command {
	var (
		uid, gid uint32
		groups   []uint
		cgroupns bool
	)
	cmd := &cobra.Command{
		Use:    shim.InitCommand + " [flags] -- PATH ARGV...",
		Short:  "Become a container's process in namespaces of its own",
		Hidden: true,
		Args:   cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			gs := make([]uint32, len(groups))
			for i, g := range groups {
				gs[i] = uint32(g)
			}
			err := shim.Init(args[0], args[1:], uid, gid, gs, cgroupns)
			// Init only returns if it failed.
			fmt.Fprintf(os.Stderr, "dogger: %v\n", err)
			os.Exit(shim.ExitCodeForStartError(err))
			return nil
		},
	}
	cmd.Flags().Uint32Var(&uid, "uid", 0, "user ID to run the process as")
	cmd.Flags().Uint32Var(&gid, "gid", 0, "group ID to run the process as")
	cmd.Flags().UintSliceVar(&groups, "group", nil, "supplementary group ID of the process (repeatable)")
	cmd.Flags().BoolVar(&cgroupns, "cgroupns", false, "mount the process's cgroup namespace's cgroup2 hierarchy")
	return cmd
}

func listen(addr string) (net.Listener, error) {
	if !strings.Contains(addr, "://") {
		addr = "tcp://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "tcp":
		return net.Listen("tcp", u.Host)
	case "unix":
		p := u.Path
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		_ = os.Remove(p)
		lis, err := net.Listen("unix", p)
		if err != nil {
			return nil, err
		}
		_ = os.Chmod(p, 0o666)
		return lis, nil
	}
	return nil, fmt.Errorf("unsupported address scheme %q", u.Scheme)
}

func serve(ctx context.Context, opts *serveOptions) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: &opts.slog}))

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	client, err := dagger.Connect(ctx, dagger.WithLogOutput(os.Stderr))
	if err != nil {
		return fmt.Errorf("connect to dagger: %w", err)
	}
	defer client.Close()

	d, err := docker.New(docker.Options{
		Client:   client,
		ShimPath: exe,
		ShimPort: opts.shimPort,
		DataDir:  opts.dataDir,
		Version:  version,
		Log:      log,
	})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           d.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	errs := make(chan error, len(opts.addrs))
	for _, addr := range opts.addrs {
		lis, err := listen(addr)
		if err != nil {
			return fmt.Errorf("listen on %s: %w", addr, err)
		}
		log.Info("listening", "addr", addr)
		go func() {
			errs <- srv.Serve(lis)
		}()
	}

	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	d.Close(shutdownCtx)
	return nil
}

func runShim(ctx context.Context, configPath string) error {
	b, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var cfg shim.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	if cfg.Listen == "" {
		cfg.Listen = fmt.Sprintf(":%d", shim.DefaultPort)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return shim.NewServer(cfg, log).Run(ctx)
}
