package jail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/localsocket"
)

// timeoutExitCode matches the coreutils timeout command.
const timeoutExitCode = 124

type ShellRequest struct {
	Cwd         string
	Command     string
	Args        []string
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
	Environ     []string
	BwrapBinary string
}

// FilterEnv builds a strict allowlisted environment for jailed shell commands,
// stripping ATTACHE_AGENT_TOKEN, ATTACHE_INTERNAL_URL, CREDENTIALS_DIRECTORY,
// and all gateway secrets while preserving the standard baseline and ATTACHE_MEMBER.
// The agent's proxy variables are stripped too, because their URL contains its access token.
func FilterEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		k, _, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if isAllowedShellEnv(k) {
			out = append(out, entry)
		}
	}
	return out
}

// proxyEnv returns proxy variables that use the token meant for shell commands.
// The token is read for each command because it is renewed while Attaché runs.
func (p *Policy) proxyEnv() ([]string, error) {
	if p.ProxyURL == "" || p.ProxyTokenFile == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(p.ProxyTokenFile)
	if err != nil {
		return nil, fmt.Errorf("read proxy token: %w", err)
	}
	proxy, err := url.Parse(p.ProxyURL)
	if err != nil {
		return nil, fmt.Errorf("parse proxy URL: %w", err)
	}
	proxy.User = url.UserPassword("attache", strings.TrimSpace(string(raw)))
	env := []string{"HTTPS_PROXY=" + proxy.String(), "https_proxy=" + proxy.String()}
	if p.NoProxy != "" {
		env = append(env, "NO_PROXY="+p.NoProxy, "no_proxy="+p.NoProxy)
	}
	return env, nil
}

// commandEnv filters environ and then applies the configured variables, which win.
func (p *Policy) commandEnv(environ []string) []string {
	filtered := FilterEnv(environ)
	out := make([]string, 0, len(filtered)+len(p.Env))
	for _, entry := range filtered {
		k, _, _ := strings.Cut(entry, "=")
		if _, configured := p.Env[k]; !configured {
			out = append(out, entry)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(p.Env)) {
		out = append(out, k+"="+p.Env[k])
	}
	return out
}

// withOwnCommand puts attache last on PATH, because the default skills use it.
func withOwnCommand(env []string) []string {
	exe, err := os.Executable()
	if err != nil {
		return env
	}
	path := filepath.Dir(exe)
	if configured := envValue(env, "PATH"); configured != "" {
		path = configured + string(os.PathListSeparator) + path
	}
	return append(env, "PATH="+path)
}

// envValue returns the last value of k, which is the one a process sees.
func envValue(env []string, k string) string {
	for _, entry := range slices.Backward(env) {
		if name, value, _ := strings.Cut(entry, "="); name == k {
			return value
		}
	}
	return ""
}

func isAllowedShellEnv(k string) bool {
	if strings.HasPrefix(k, "LC_") {
		return true
	}
	switch k {
	case "PATH", "HOME", "LANG", "TZ", "TMPDIR", "TERM", "USER", "LOGNAME",
		"ATTACHE_MEMBER", "SSL_CERT_FILE", localsocket.ConversationEnv:
		return true
	}
	return false
}

// BuildBwrapArgs constructs the bubblewrap invocation enforcing this policy.
// Mounts are ordered from coarsest to most specific: read-only root, writable
// binds, then hidden masks so hidden secrets inside writable parents stay masked.
// A non-empty socket is the one file shown inside the hidden sockets directory.
func (p *Policy) BuildBwrapArgs(cwd, socket string, argv []string) []string {
	args := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
	}

	writable := existingPathsSorted(p.WritablePaths)
	for _, wp := range writable {
		args = append(args, "--bind", wp, wp)
	}

	hiddenDirs := make([]string, 0, len(p.HiddenDirs))
	for _, hd := range p.HiddenDirs {
		if info, err := os.Stat(hd); err == nil && info.IsDir() {
			hiddenDirs = appendUnique(hiddenDirs, filepath.Clean(hd))
		}
	}

	hiddenFiles := make([]string, 0, len(p.HiddenFiles))
	addHiddenCandidate := func(path string) {
		info, err := os.Stat(path)
		if err != nil {
			return
		}
		clean := filepath.Clean(path)
		if info.IsDir() {
			hiddenDirs = appendUnique(hiddenDirs, clean)
		} else {
			hiddenFiles = appendUnique(hiddenFiles, clean)
		}
	}
	for _, hf := range p.HiddenFiles {
		addHiddenCandidate(hf)
	}
	// Re-glob at execution time so newly created Member auth.json files are masked immediately.
	for _, g := range p.HiddenGlobs {
		if matches, err := filepath.Glob(g); err == nil {
			for _, m := range matches {
				addHiddenCandidate(m)
			}
		}
	}

	sortByLength(hiddenDirs)
	sortByLength(hiddenFiles)

	for _, hd := range hiddenDirs {
		args = append(args, "--perms", "0700", "--tmpfs", hd)
	}
	for _, hf := range hiddenFiles {
		args = append(args, "--ro-bind", "/dev/null", hf)
	}
	if socket != "" && filepath.Dir(filepath.Clean(socket)) == p.ConversationSocketsDir {
		args = append(args, "--bind-try", socket, socket)
	}
	if p.WorkDir != "" {
		args = append(args, "--bind", p.WorkDir, p.WorkDir)
		// A worker needs the attache command, wherever it is installed.
		if exe, err := os.Executable(); err == nil && p.hiddenReason(exe) != "" {
			args = append(args, "--ro-bind-try", exe, exe)
		}
	}

	args = append(args,
		"--unshare-user",
		"--unshare-pid",
		"--unshare-ipc",
		"--die-with-parent",
	)
	if p.UnshareNet {
		args = append(args, "--unshare-net")
	}
	if cwd != "" {
		args = append(args, "--chdir", cwd)
	}
	args = append(args, "--")
	args = append(args, argv...)
	return args
}

// RunShell executes a shell command under bwrap (when Enabled is true) or directly
// (when Enabled is false), always enforcing environment filtering and cwd policy.
func (p *Policy) RunShell(ctx context.Context, req ShellRequest) (int, error) {
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return 1, fmt.Errorf("getwd: %w", err)
		}
	}
	absCwd, err := makeAbs("", cwd)
	if err != nil {
		return 1, fmt.Errorf("resolve cwd: %w", err)
	}
	if err := p.CheckPath(ModeRead, absCwd, absCwd); err != nil {
		return 1, fmt.Errorf("cwd denied: %w", err)
	}

	argv, err := resolveShellArgv(req.Command, req.Args)
	if err != nil {
		return 1, err
	}

	baseEnv := req.Environ
	if baseEnv == nil {
		baseEnv = os.Environ()
	}

	limit := p.CommandTimeout.Duration
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}

	var cmd *exec.Cmd
	if p.Enabled {
		bwrapBin := strings.TrimSpace(req.BwrapBinary)
		if bwrapBin == "" {
			bwrapBin, err = exec.LookPath("bwrap")
			if err != nil {
				return 1, fmt.Errorf("bwrap not found on PATH (set sandbox.enabled=false for local dev without bwrap): %w", err)
			}
		}
		bwrapArgs := p.BuildBwrapArgs(absCwd, envValue(baseEnv, localsocket.ConversationEnv), argv)
		cmd = exec.CommandContext(ctx, bwrapBin, bwrapArgs...)
	} else {
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = absCwd
	}

	cmd.Env = p.commandEnv(baseEnv)
	proxyEnv, err := p.proxyEnv()
	if err != nil && req.Stderr != nil {
		fmt.Fprintf(req.Stderr, "Continuing without the credential proxy: %v\n", err)
	}
	cmd.Env = withOwnCommand(append(cmd.Env, proxyEnv...))
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = req.Stdin
	cmd.Stdout = req.Stdout
	cmd.Stderr = req.Stderr

	if err := cmd.Run(); err != nil {
		if limit > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if req.Stderr != nil {
				fmt.Fprintf(req.Stderr, "\nCommand stopped: it ran longer than the %s limit.\n", limit)
			}
			return timeoutExitCode, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), nil
		}
		return 1, err
	}
	return 0, nil
}

func resolveShellArgv(command string, args []string) ([]string, error) {
	if command != "" {
		shellBin, err := exec.LookPath("bash")
		if err != nil {
			shellBin = "/bin/sh"
		}
		return []string{shellBin, "-c", command}, nil
	}
	if len(args) == 0 {
		return nil, errors.New("jail-shell requires -c <command> or -- <argv...>")
	}
	return args, nil
}

func existingPathsSorted(paths []string) []string {
	var out []string
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			out = appendUnique(out, filepath.Clean(p))
		}
	}
	sortByLength(out)
	return out
}

func sortByLength(paths []string) {
	sort.Slice(paths, func(i, j int) bool {
		if len(paths[i]) != len(paths[j]) {
			return len(paths[i]) < len(paths[j])
		}
		return paths[i] < paths[j]
	})
}
