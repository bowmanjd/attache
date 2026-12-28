package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

func runToken(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: attache token <create-bridge|list|revoke> [flags]")
	}
	switch args[0] {
	case "create-bridge":
		return runTokenCreateBridge(args[1:], stdout, stderr)
	case "list":
		return runTokenList(args[1:], stdout, stderr)
	case "revoke":
		return runTokenRevoke(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown token subcommand %q (expected create-bridge, list, or revoke)", args[0])
	}
}

// localConfig is the configuration for commands that read the state directory
// themselves. ATTACHE_CONFIG stands in for a missing --config.
func localConfig(configPath, stateDir string) (*config.Config, error) {
	path := strings.TrimSpace(configPath)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("ATTACHE_CONFIG"))
	}
	cfg := config.Default()
	if path != "" {
		var err error
		if cfg, err = config.Load(path); err != nil {
			return nil, err
		}
	}
	if dir := strings.TrimSpace(stateDir); dir != "" {
		cfg.StateDir = dir
	}
	return cfg, nil
}

func openStoreForTokenCLI(configPath, stateDir string) (*store.Store, error) {
	cfg, err := localConfig(configPath, stateDir)
	if err != nil {
		return nil, err
	}
	return store.Open(cfg.DBPath())
}

func runTokenCreateBridge(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("token create-bridge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to JSON configuration file (default: ATTACHE_CONFIG)")
	stateDir := fs.String("state-dir", "", "override state directory containing attache.db")
	platform := fs.String("platform", "", "bridge platform name (e.g. discord)")
	name := fs.String("name", "", "human-readable token name")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	st, err := openStoreForTokenCLI(*configPath, *stateDir)
	if err != nil {
		return err
	}
	defer st.Close()

	tok, secret, err := auth.CreateBridgeToken(context.Background(), st, *platform, *name, time.Now().UTC())
	if err != nil {
		return err
	}

	if *asJSON {
		return json.NewEncoder(stdout).Encode(map[string]any{
			"token":  tok,
			"secret": secret,
		})
	}
	fmt.Fprintf(stdout, "ID:       %s\n", tok.ID)
	fmt.Fprintf(stdout, "Kind:     %s\n", tok.Kind)
	fmt.Fprintf(stdout, "Platform: %s\n", deref(tok.Platform))
	fmt.Fprintf(stdout, "Name:     %s\n", tok.Name)
	fmt.Fprintf(stdout, "Secret:   %s\n", secret)
	fmt.Fprintln(stderr, "Copy this secret now; it is stored hashed and will not be shown again.")
	return nil
}

func runTokenList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("token list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to JSON configuration file (default: ATTACHE_CONFIG)")
	stateDir := fs.String("state-dir", "", "override state directory containing attache.db")
	kind := fs.String("kind", "all", "filter by kind: all, member, or bridge")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	switch *kind {
	case "all", "member", "bridge":
	default:
		return fmt.Errorf("invalid --kind %q (expected all, member, or bridge)", *kind)
	}

	st, err := openStoreForTokenCLI(*configPath, *stateDir)
	if err != nil {
		return err
	}
	defer st.Close()

	tokens, err := st.ListAllAPITokens(context.Background(), *kind)
	if err != nil {
		return err
	}
	if tokens == nil {
		tokens = []store.APIToken{}
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(map[string]any{"tokens": tokens})
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tKIND\tSUBJECT\tNAME\tSTATUS\tCREATED\tLAST_USED")
	for _, t := range tokens {
		subject := deref(t.MemberID)
		if t.Kind == "bridge" {
			subject = deref(t.Platform)
		}
		status := "active"
		if t.RevokedAt != nil {
			status = "revoked"
		}
		lastUsed := "-"
		if t.LastUsedAt != nil {
			lastUsed = *t.LastUsedAt
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Kind, subject, t.Name, status, t.CreatedAt, lastUsed)
	}
	return tw.Flush()
}

func runTokenRevoke(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("token revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to JSON configuration file (default: ATTACHE_CONFIG)")
	stateDir := fs.String("state-dir", "", "override state directory containing attache.db")
	idFlag := fs.String("id", "", "token ID to revoke")
	if err := fs.Parse(args); err != nil {
		return err
	}

	id := strings.TrimSpace(*idFlag)
	if id == "" && fs.NArg() > 0 {
		id = strings.TrimSpace(fs.Arg(0))
	}
	if id == "" {
		return errors.New("token ID is required")
	}

	st, err := openStoreForTokenCLI(*configPath, *stateDir)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := st.RevokeAPIToken(context.Background(), id, time.Now().UTC()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("active token %q not found", id)
		}
		return err
	}
	fmt.Fprintf(stdout, "Revoked token %s\n", id)
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
