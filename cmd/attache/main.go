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

	"github.com/bowmanjd/attache/extensions"
	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/browser"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/history"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/jail"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/notify"
	"github.com/bowmanjd/attache/internal/prompts"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/skills"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
	"github.com/bowmanjd/attache/internal/web"
	"github.com/bowmanjd/attache/internal/websearch"
	"github.com/bowmanjd/attache/internal/worker"
)

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			if ee.err != nil {
				fmt.Fprintf(os.Stderr, "attache: %v\n", ee.err)
			}
			os.Exit(ee.code)
		}
		fmt.Fprintf(os.Stderr, "attache: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	return runWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: attache <serve|jail-shell|check-path|notify-user|history|research|token|show|ask|conversations|status|model|prompts> [flags]")
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:], stderr)
	case "jail-shell":
		return runJailShell(args[1:])
	case "check-path":
		return runCheckPath(args[1:])
	case "notify-user":
		return runNotifyUser(args[1:], stdin, stdout, stderr)
	case "history":
		return runHistory(args[1:], stdout, stderr)
	case "research":
		return runResearch(args[1:], stdin, stdout, stderr)
	case "browser":
		return runBrowser(args[1:], stdin, stdout, stderr)
	case "browse":
		return runBrowse(args[1:], stdin, stdout, stderr)
	case "web":
		return runWeb(args[1:], stdout, stderr)
	case "token":
		return runToken(args[1:], stdout, stderr)
	case "show":
		return runShow(args[1:], stdout, stderr)
	case "ask":
		return runAsk(args[1:], stdin, stdout, stderr)
	case "conversations":
		return runConversations(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "model":
		return runModel(args[1:], stdout, stderr)
	case "prompts":
		return runPrompts(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func loadJailPolicy(configPath, policyPath string) (*jail.Policy, error) {
	if p := strings.TrimSpace(policyPath); p != "" {
		return jail.LoadPolicyFile(p)
	}
	if p := strings.TrimSpace(configPath); p != "" {
		cfg, err := config.Load(p)
		if err != nil {
			return nil, err
		}
		absCfg, err := filepath.Abs(p)
		if err != nil {
			absCfg = p
		}
		return jail.PolicyFromConfig(cfg, absCfg), nil
	}
	if envPolicy := strings.TrimSpace(os.Getenv("ATTACHE_JAIL_POLICY")); envPolicy != "" {
		return jail.LoadPolicyFile(envPolicy)
	}
	if envCfg := strings.TrimSpace(os.Getenv("ATTACHE_CONFIG")); envCfg != "" {
		cfg, err := config.Load(envCfg)
		if err != nil {
			return nil, err
		}
		absCfg, err := filepath.Abs(envCfg)
		if err != nil {
			absCfg = envCfg
		}
		return jail.PolicyFromConfig(cfg, absCfg), nil
	}
	return jail.PolicyFromConfig(config.Default(), ""), nil
}

func runCheckPath(args []string) error {
	fs := flag.NewFlagSet("check-path", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to Attaché JSON configuration file")
	policyPath := fs.String("policy", "", "path to compiled runtime jail policy JSON file")
	modeRead := fs.Bool("read", false, "validate read access")
	modeWrite := fs.Bool("write", false, "validate write access")
	modeTree := fs.Bool("tree", false, "validate directory tree traversal access")
	cwd := fs.String("cwd", "", "working directory for resolving relative paths")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var mode jail.Mode
	selected := 0
	if *modeRead {
		mode = jail.ModeRead
		selected++
	}
	if *modeWrite {
		mode = jail.ModeWrite
		selected++
	}
	if *modeTree {
		mode = jail.ModeTree
		selected++
	}
	if selected != 1 {
		return errors.New("usage: attache check-path [--config <path>|--policy <path>] (--read|--write|--tree) --cwd <dir> -- <path>")
	}

	rest := fs.Args()
	if len(rest) != 1 {
		return errors.New("check-path requires exactly one target path argument")
	}

	policy, err := loadJailPolicy(*configPath, *policyPath)
	if err != nil {
		return err
	}
	return policy.CheckPath(mode, *cwd, rest[0])
}

func runJailShell(args []string) error {
	fs := flag.NewFlagSet("jail-shell", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to Attaché JSON configuration file")
	policyPath := fs.String("policy", "", "path to compiled runtime jail policy JSON file")
	cwd := fs.String("cwd", "", "working directory for command execution")
	command := fs.String("c", "", "shell command string to run")
	if err := fs.Parse(args); err != nil {
		return err
	}

	policy, err := loadJailPolicy(*configPath, *policyPath)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code, err := policy.RunShell(ctx, jail.ShellRequest{
		Cwd:     *cwd,
		Command: *command,
		Args:    fs.Args(),
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Environ: os.Environ(),
	})
	if err != nil {
		return err
	}
	if code != 0 {
		return &exitError{code: code}
	}
	return nil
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
	var configAbsPath string
	var err error
	if *configPath != "" {
		cfg, err = config.Load(*configPath)
		if err != nil {
			return err
		}
		if abs, err := filepath.Abs(*configPath); err == nil {
			configAbsPath = abs
		} else {
			configAbsPath = *configPath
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

	statuses, err := prompts.New(cfg.PromptsDir).Check()
	if err != nil {
		slog.Warn("prompts directory is unavailable; using default prompts", "error", err)
	}
	for _, st := range statuses {
		if st.Err != nil {
			slog.Warn("invalid prompt file", "prompt", st.Name, "error", st.Err)
		}
	}

	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		return fmt.Errorf("create state_dir: %w", err)
	}

	runtimeDir := filepath.Join(cfg.StateDir, "runtime")
	jailPolicyPath := filepath.Join(runtimeDir, "jail-policy.json")
	jailPolicy := jail.PolicyFromConfig(cfg, configAbsPath)
	if err := jail.WritePolicyFile(jailPolicyPath, jailPolicy); err != nil {
		return err
	}

	embeddedExts, err := extensions.Materialize(filepath.Join(runtimeDir, "extensions"))
	if err != nil {
		return err
	}
	voiceExtPath, err := extensions.MaterializeVoice(filepath.Join(runtimeDir, "extensions"))
	if err != nil {
		return err
	}

	// The agent process of a worker starts in another directory.
	workerExts := make([]string, len(embeddedExts))
	for i, ext := range embeddedExts {
		if workerExts[i], err = filepath.Abs(ext); err != nil {
			return err
		}
	}

	extList := append([]string(nil), embeddedExts...)
	if cfg.Pi.ExtensionsDir != "" {
		if entries, err := os.ReadDir(cfg.Pi.ExtensionsDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".ts") {
					extList = append(extList, filepath.Join(cfg.Pi.ExtensionsDir, e.Name()))
				}
			}
		}
	}

	var unusable []string
	if !cfg.HasBrowserProfiles(roster) {
		unusable = append(unusable, "browser")
	}
	if strings.TrimSpace(cfg.WebSearch.URL) == "" {
		unusable = append(unusable, "web")
	}
	if err := skills.Materialize(cfg.DefaultSkillsDir(), unusable...); err != nil {
		return err
	}
	// The first skill with a name is used, so the configured directory can replace a default.
	var skillDirs []string
	if cfg.Pi.SkillsDir != "" {
		skillDirs = append(skillDirs, cfg.Pi.SkillsDir)
	}
	skillDirs = append(skillDirs, cfg.DefaultSkillsDir())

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

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}

	selfExe, _ := os.Executable()

	hub := events.NewHub(2048)
	pushSvc, err := push.New(initCtx, push.Options{
		Store:      st,
		Hub:        hub,
		Subscriber: cfg.ExternalURL,
	})
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("init web push: %w", err)
	}
	if err := chat.RenameFormerModels(initCtx, st, cfg.Models.Catalog); err != nil {
		_ = ln.Close()
		return err
	}
	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)
	chatSvc.SetPushService(pushSvc)

	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:         cfg.Pi.Binary,
		SessionsDir:    cfg.SessionsDir(),
		Extensions:     extList,
		VoiceExtension: voiceExtPath,
		Skills:         skillDirs,
		Tools:          cfg.Pi.Tools,
		Provider:       cfg.Pi.Provider,
		Model:          cfg.Pi.Model,
		APIKey:         cfg.Pi.APIKey,
		InternalURL:    "http://" + ln.Addr().String(),
		AttacheBinary:  selfExe,
		JailPolicyPath: jailPolicyPath,
		ProxyURL:       cfg.Pi.ProxyURL,
		ProxyTokenFile: cfg.Pi.ProxyTokenFile,
		CAFile:         cfg.Pi.CAFile,
		CABundleFile:   cfg.Pi.CABundleFile,
		NoProxy:        cfg.Pi.NoProxy,
		IdleTimeout:    cfg.Pi.IdleTimeout.Duration,
		SocketsDir:     jailPolicy.ConversationSocketsDir,
		OnEvent:        chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)
	chatSvc.StartAttachmentCleanup(0)

	voiceSvc := voice.NewService(voice.ServiceOptions{
		Config: cfg,
		Store:  st,
		Chat:   chatSvc,
		Hub:    hub,
	})

	browserSvc := browser.NewService(browser.Options{
		Config:    cfg,
		Roster:    roster,
		Store:     st,
		Chat:      chatSvc,
		Hub:       hub,
		Announcer: voiceSvc.Announcer(),
	})

	notifyOpts := notify.Options{Config: cfg, Roster: roster, Store: st, Chat: chatSvc, Push: pushSvc}
	if strings.TrimSpace(cfg.HomeAssistant.URL) != "" {
		notifyOpts.HomeAssistant = voiceSvc.Announcer()
	}
	notifySvc := notify.New(notifyOpts)

	researchOpts := research.Options{
		Config: cfg,
		Roster: roster,
		Store:  st,
		Chat:   chatSvc,
		Push:   pushSvc,
		Choice: notifySvc,
	}
	if strings.TrimSpace(cfg.HomeAssistant.URL) != "" {
		researchOpts.HomeAssistant = voiceSvc.Announcer()
	}
	researchSvc := research.New(researchOpts)

	api := httpapi.New(httpapi.Options{
		Auth:      authSvc,
		Chat:      chatSvc,
		Hub:       hub,
		Push:      pushSvc,
		Voice:     voiceSvc,
		Browser:   browserSvc,
		Research:  researchSvc,
		History:   history.New(st),
		WebSearch: websearch.New(cfg.WebSearch),
		Worker: worker.New(worker.Options{
			Config:     cfg,
			ConfigPath: configAbsPath,
			Agent:      mgr,
			Chat:       chatSvc,
			Extensions: workerExts,
		}),
		AgentCallbacks: mgr,
	})
	mgr.SetCommandHandler(api.ServeAgentCommand)
	ui, err := web.New(web.Options{
		Auth:    authSvc,
		Chat:    chatSvc,
		Hub:     hub,
		Push:    pushSvc,
		Browser: browserSvc,
		Notify:  notifySvc,
	})
	if err != nil {
		_ = ln.Close()
		return err
	}

	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	ui.Register(mux)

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
	researchSvc.Resume()
	scripts := scriptRoutes(notifySvc.Handler(), api.ScriptCommands())
	if scriptSrv, err := localsocket.Listen(notify.SocketPath(cfg.StateDir), scripts); err != nil {
		slog.Warn("scripts cannot reach Attaché", "error", err)
	} else {
		defer scriptSrv.Close()
	}

	select {
	case err := <-errCh:
		researchSvc.Close()
		browserSvc.Close()
		voiceSvc.Close()
		hub.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		return err
	case <-ctx.Done():
		slog.Info("shutting down Attaché")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		researchSvc.Close()
		browserSvc.Close()
		voiceSvc.Close()
		hub.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(shutCtx)
		_ = srv.Shutdown(shutCtx)
		return nil
	}
}

// scriptRoutes joins what scheduled scripts can ask for on one socket. Whatever
// is not a notification is a command, so a new command needs no change here.
func scriptRoutes(notifications, commands http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/send", notifications)
	mux.Handle("/settings/", notifications)
	mux.Handle("/", commands)
	return mux
}
