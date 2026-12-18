// Copyright 2026 The Gemini For Kubernetes Development Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/config"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/engine"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/rules"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/runtime/ax"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/store/sqlite"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs"
	"github.com/gke-labs/gemini-for-kubernetes-development/overseer-ax/pkg/vcs/github"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "overseer-ax: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath string
		dryRun     bool
		once       bool
	)
	flag.StringVar(&configPath, "config", "", "path to YAML config file (required)")
	flag.BoolVar(&dryRun, "dry-run", false, "evaluate rules and log decisions without mutating VCS or starting AX tasks")
	flag.BoolVar(&once, "once", false, "run a single poll and sweep cycle, then exit")
	flag.Parse()

	if configPath == "" {
		return errors.New("-config is required")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if dryRun {
		cfg.Engine.DryRun = true
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	st, err := sqlite.Open(cfg.StorePath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	rs, err := rules.LoadDefaults()
	if err != nil {
		return fmt.Errorf("load rules: %w", err)
	}

	// Build token sources for all configured bots.
	tokenSources := make(map[string]vcs.TokenSource, len(cfg.Bots))
	for login, bot := range cfg.Bots {
		tok := os.Getenv(bot.TokenEnv)
		if tok == "" {
			if !cfg.Engine.DryRun {
				return fmt.Errorf("env var %s (for bot %q) is required when dry_run is false", bot.TokenEnv, login)
			}
			continue
		}
		tokenSources[login] = vcs.StaticTokenSource{Value: tok}
	}

	// Reviewer bots are trusted so their reviews and comments drive PR convergence;
	// all other configured bots are treated as peer bots (TrustBot) so they are ignored as feedback.
	allowlistedBots := make([]string, 0, len(cfg.GitHub.AllowlistedBot)+len(cfg.Roles.Reviewer))
	allowlistedBots = append(allowlistedBots, cfg.GitHub.AllowlistedBot...)
	allowlistedBots = append(allowlistedBots, cfg.Roles.Reviewer...)
	reviewerSet := make(map[string]bool, len(cfg.Roles.Reviewer))
	for _, r := range cfg.Roles.Reviewer {
		reviewerSet[strings.ToLower(r)] = true
	}
	var peerBots []string
	for login := range cfg.Bots {
		if !reviewerSet[strings.ToLower(login)] {
			peerBots = append(peerBots, login)
		}
	}

	providers := make(map[string]map[string]vcs.Provider, len(cfg.Repos))
	for _, rc := range cfg.Repos {
		if rc.Repo.Host != "github.com" && cfg.GitHub.BaseURL == "" {
			return fmt.Errorf("unsupported VCS host %q for %s (only GitHub is wired in PoC)", rc.Repo.Host, rc.Repo)
		}
		byBot := make(map[string]vcs.Provider, len(cfg.Bots))
		for login, bot := range cfg.Bots {
			p, err := github.New(github.Options{
				TokenSource:     tokenSources[login],
				BotLogin:        login,
				BaseURL:         cfg.GitHub.BaseURL,
				TrustedUsers:    rc.TrustedUsers,
				AllowlistedBots: allowlistedBots,
				PeerBots:        peerBots,
				CacheDir:        cfg.GitHub.CacheDir,
				UseFork:         rc.UseFork,
				ForkOwner:       bot.ForkOwner,
			})
			if err != nil {
				return fmt.Errorf("init github provider for %s (bot %q): %w", rc.Repo, login, err)
			}
			byBot[login] = p
		}
		providers[rc.Repo.String()] = byBot
	}

	var (
		exec      runtime.Executor
		axExec    *ax.Executor
		cbServer  *ax.CallbackServer
		httpSrv   *http.Server
		eng       *engine.Engine
		registrar engine.TurnRegistrar
	)

	if !cfg.Engine.DryRun {
		if err := validateRuntimeConfig(cfg); err != nil {
			return err
		}
		axExec, err = ax.New(cfg.AX)
		if err != nil {
			return fmt.Errorf("connect ax-server: %w", err)
		}
		defer func() { _ = axExec.Close() }()
		exec = axExec

		cbServer = ax.NewCallbackServer(ax.CallbackConfig{
			MaxResultBytes: cfg.AX.MaxResultBytes,
		})
		registrar = cbServer
	}

	eng, err = engine.New(engine.Options{
		Config:    cfg,
		Providers: providers,
		Executor:  exec,
		Store:     st,
		Rules:     rs,
		Registrar: registrar,
		Logger:    logger,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cbServer != nil {
		cbServer.OnResult = eng.HandleResult
	}
	var srvErrCh chan error
	if handler := newHTTPHandler(cbServer, once); handler != nil {
		ln, err := net.Listen("tcp", cfg.AX.CallbackListen)
		if err != nil {
			return fmt.Errorf("listen callback server %q: %w", cfg.AX.CallbackListen, err)
		}
		httpSrv = newHTTPServer(cfg.AX.CallbackListen, handler)
		srvErrCh = make(chan error, 1)
		go func() {
			logger.Info("starting callback server", "addr", ln.Addr().String(), "healthz_only", cbServer == nil)
			if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("callback server exited", "err", err)
				srvErrCh <- err
				stop()
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()
	}

	if once {
		if err := eng.PollOnce(ctx); err != nil {
			return err
		}
		return eng.SweepOnce(ctx)
	}

	logger.Info("starting overseer-ax", "repos", len(cfg.Repos), "dry_run", cfg.Engine.DryRun)
	err = eng.Run(ctx)
	select {
	case srvErr := <-srvErrCh:
		return fmt.Errorf("callback server: %w", srvErr)
	default:
	}
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func validateRuntimeConfig(cfg *config.Config) error {
	if cfg.AX.UseActorJWT {
		return errors.New("ax.use_actor_jwt is not yet supported")
	}
	if cfg.AX.ServerAddr == "" {
		return errors.New("ax.server_addr is required when dry_run is false")
	}
	if cfg.AX.CallbackURL == "" {
		return errors.New("ax.callback_url is required when dry_run is false")
	}
	if cfg.Agent.Image == "" {
		return errors.New("agent.image (digest-pinned) is required when dry_run is false")
	}
	return nil
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}
}

// newHTTPHandler returns the full callback server when active, or a minimal
// /healthz-only mux for long-running dry-run mode so liveness/readiness probes
// succeed without exposing turn callback endpoints.
func newHTTPHandler(cb *ax.CallbackServer, once bool) http.Handler {
	if cb != nil {
		return cb
	}
	if once {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}
