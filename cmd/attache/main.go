package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/web"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "attache: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	return runWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: attache <serve|token|ask|conversations|status|model> [flags]")
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:], stderr)
	case "token":
		return runToken(args[1:], stdout, stderr)
	case "ask":
		return runAsk(args[1:], stdin, stdout, stderr)
	case "conversations":
		return runConversations(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "model":
		return runModel(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func runServe(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to JSON configuration file")
	devMember := fs.String("dev-member", "", "local development Member name (loopback only, OIDC must be unconfigured)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var cfg *config.Config
	var err error
	if *configPath != "" {
		cfg, err = config.Load(*configPath)
		if err != nil {
			return err
		}
	} else {
		cfg = config.Default()
	}

	dev := strings.TrimSpace(*devMember)
	if dev != "" {
		if err := cfg.ValidateDevMember(dev); err != nil {
			return err
		}
	} else if !cfg.OIDC.IsConfigured() {
		return errors.New("no authentication configured: pass --dev-member <name> for local loopback development or configure OIDC")
	}

	roster, err := cfg.LoadMemberRoster()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		return fmt.Errorf("create state_dir: %w", err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()

	initCtx, initCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer initCancel()
	authSvc, err := auth.New(initCtx, auth.Options{
		Config:    cfg,
		Store:     st,
		Roster:    roster,
		DevMember: dev,
	})
	if err != nil {
		return err
	}

	hub := events.NewHub(2048)
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)

	var extensions []string
	if cfg.Pi.ExtensionsDir != "" {
		if entries, err := os.ReadDir(cfg.Pi.ExtensionsDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".ts") {
					extensions = append(extensions, filepath.Join(cfg.Pi.ExtensionsDir, e.Name()))
				}
			}
		}
	}

	var skills []string
	if cfg.Pi.SkillsDir != "" {
		skills = append(skills, cfg.Pi.SkillsDir)
	}

	var proxyToken string
	if cfg.Pi.ProxyTokenFile != "" {
		if raw, err := os.ReadFile(cfg.Pi.ProxyTokenFile); err == nil {
			proxyToken = strings.TrimSpace(string(raw))
		}
	}

	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:       cfg.Pi.Binary,
		SessionsDir:  cfg.SessionsDir(),
		Extensions:   extensions,
		Skills:       skills,
		Tools:        cfg.Pi.Tools,
		Provider:     cfg.Pi.Provider,
		Model:        cfg.Pi.Model,
		APIKey:       cfg.Pi.APIKey,
		InternalURL:  "http://" + cfg.Listen,
		ProxyURL:     cfg.Pi.ProxyURL,
		ProxyToken:   proxyToken,
		CAFile:       cfg.Pi.CAFile,
		CABundleFile: cfg.Pi.CABundleFile,
		NoProxy:      cfg.Pi.NoProxy,
		IdleTimeout:  cfg.Pi.IdleTimeout.Duration,
		OnEvent:      chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	api := httpapi.New(httpapi.Options{
		Auth: authSvc,
		Chat: chatSvc,
		Hub:  hub,
	})
	ui, err := web.New(web.Options{
		Auth: authSvc,
		Chat: chatSvc,
		Hub:  hub,
	})
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	ui.Register(mux)

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}

	srv := &http.Server{
		Handler:           api.Wrap(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("Attaché listening", "addr", ln.Addr().String(), "dev_member", dev, "oidc", authSvc.OIDCEnabled())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		_ = mgr.Shutdown(context.Background())
		return err
	case <-ctx.Done():
		slog.Info("shutting down Attaché")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
		_ = srv.Shutdown(shutCtx)
		return nil
	}
}
