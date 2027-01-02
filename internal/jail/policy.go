package jail

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bowmanjd/attache/internal/config"
)

type Mode string

const (
	ModeRead  Mode = "read"
	ModeWrite Mode = "write"
	ModeTree  Mode = "tree"
)

const maxSymlinkHops = 40

// Policy captures the compiled path containment rules shared by check-path and jail-shell.
type Policy struct {
	Enabled       bool     `json:"enabled"`
	WritablePaths []string `json:"writable_paths"`
	HiddenFiles   []string `json:"hidden_files"`
	HiddenDirs    []string `json:"hidden_dirs"`
	HiddenGlobs   []string `json:"hidden_globs"`
	// ConversationSocketsDir is hidden, except for the socket of the Conversation that runs a command.
	ConversationSocketsDir string `json:"conversation_sockets_dir,omitempty"`

	Env            map[string]string `json:"env,omitempty"`
	CommandTimeout config.Duration   `json:"command_timeout,omitempty"`
	ProxyURL       string            `json:"proxy_url,omitempty"`
	ProxyTokenFile string            `json:"proxy_token_file,omitempty"`
	NoProxy        string            `json:"no_proxy,omitempty"`

	// WorkDir stays readable and writable even inside a hidden directory.
	WorkDir string `json:"work_dir,omitempty"`
	// UnshareNet takes the network away from shell commands.
	UnshareNet bool `json:"unshare_net,omitempty"`
}

// PolicyFromConfig expands config templates and builds the default + configured path policy.
func PolicyFromConfig(cfg *config.Config, configPath string) *Policy {
	if cfg == nil {
		cfg = config.Default()
	}

	p := &Policy{
		Enabled:        cfg.Sandbox.Enabled,
		Env:            cfg.Sandbox.Env,
		CommandTimeout: cfg.Sandbox.CommandTimeout,
	}

	if tokenFile := absClean(cfg.Sandbox.ProxyTokenFile); tokenFile != "" {
		p.ProxyURL = strings.TrimSpace(cfg.Pi.ProxyURL)
		p.ProxyTokenFile = tokenFile
		p.NoProxy = cfg.Pi.NoProxy
	}

	members := collectMembers(cfg)

	for _, raw := range cfg.Sandbox.WritablePaths {
		for _, expanded := range expandTemplate(raw, members) {
			if abs := absClean(expanded); abs != "" {
				p.WritablePaths = appendUnique(p.WritablePaths, abs)
			}
		}
	}

	// Default hidden directories containing gateway credentials and systemd LoadCredential files.
	for _, d := range []string{"/var/secrets", "/run/credentials"} {
		p.HiddenDirs = appendUnique(p.HiddenDirs, d)
	}
	if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" {
		if abs := absClean(credDir); abs != "" {
			p.HiddenDirs = appendUnique(p.HiddenDirs, abs)
		}
	}

	p.ConversationSocketsDir = absClean(cfg.ConversationSocketsDir())
	p.HiddenDirs = appendUnique(p.HiddenDirs, p.ConversationSocketsDir)

	p.hideConfigured(cfg.Sandbox.HiddenPaths, members)

	// Gateway config file, SQLite database + WAL/SHM/journal, Member mapping file, and proxy token files.
	dbPath := absClean(cfg.DBPath())
	defaultFiles := []string{
		absClean(configPath),
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
		absClean(cfg.Members.File),
		absClean(cfg.ResolveMembersFile()),
		absClean(cfg.Pi.ProxyTokenFile),
		absClean(cfg.Voice.ProxyTokenFile),
		absClean(cfg.Sandbox.ProxyTokenFile),
		absClean(filepath.Join(cfg.AgentDirForOwner("household"), "auth.json")),
	}
	for _, m := range members {
		defaultFiles = append(defaultFiles, absClean(filepath.Join(cfg.AgentDirForOwner(m), "auth.json")))
	}

	// Protect every Member's auth.json via both glob matching and concrete on-disk discovery.
	agentTemplate := strings.TrimSpace(cfg.Members.AgentDirTemplate)
	if agentTemplate == "" {
		agentTemplate = filepath.Join(cfg.StateDir, "members", "{member}", "pi-agent")
	}
	authGlob := absClean(filepath.Join(strings.ReplaceAll(agentTemplate, "{member}", "*"), "auth.json"))
	if authGlob != "" {
		p.HiddenGlobs = appendUnique(p.HiddenGlobs, authGlob)
		if matches, err := filepath.Glob(authGlob); err == nil {
			for _, match := range matches {
				defaultFiles = append(defaultFiles, absClean(match))
			}
		}
	}

	for _, f := range defaultFiles {
		if f != "" {
			p.HiddenFiles = appendUnique(p.HiddenFiles, f)
		}
	}

	return p
}

// hideConfigured classifies existing directories as HiddenDirs, existing files as HiddenFiles,
// and non-existent entries with trailing slash as HiddenDirs (otherwise HiddenFiles; CheckPath blocks
// descendants of both HiddenDirs and HiddenFiles when a path sits beneath a hidden prefix).
func (p *Policy) hideConfigured(paths, members []string) {
	for _, raw := range paths {
		for _, expanded := range expandTemplate(raw, members) {
			trimmed := strings.TrimSpace(expanded)
			if trimmed == "" {
				continue
			}
			trailingSlash := strings.HasSuffix(trimmed, string(os.PathSeparator))
			abs := absClean(trimmed)
			if abs == "" {
				continue
			}
			if trailingSlash {
				p.HiddenDirs = appendUnique(p.HiddenDirs, abs)
				continue
			}
			if info, err := os.Stat(abs); err == nil && info.IsDir() {
				p.HiddenDirs = appendUnique(p.HiddenDirs, abs)
			} else {
				p.HiddenFiles = appendUnique(p.HiddenFiles, abs)
			}
		}
	}
}

func WritePolicyFile(path string, p *Policy) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create policy dir: %w", err)
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal jail policy: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o640); err != nil {
		return fmt.Errorf("write jail policy: %w", err)
	}
	return os.Rename(tmp, path)
}

func LoadPolicyFile(path string) (*Policy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read jail policy %s: %w", path, err)
	}
	var p Policy
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("parse jail policy %s: %w", path, err)
	}
	return &p, nil
}

// CheckPath validates access to targetPath under mode ("read", "write", or "tree"),
// resolving symlinks (including parent and dangling symlinks) before evaluating rules.
func (p *Policy) CheckPath(mode Mode, cwd, targetPath string) error {
	if strings.TrimSpace(targetPath) == "" {
		return errors.New("path is empty")
	}
	if mode != ModeRead && mode != ModeWrite && mode != ModeTree {
		return fmt.Errorf("invalid check-path mode %q", mode)
	}

	rawAbs, err := makeAbs(cwd, targetPath)
	if err != nil {
		return fmt.Errorf("resolve path: %w", err)
	}
	resolved, err := resolvePathFollowSymlinks(rawAbs)
	if err != nil {
		return fmt.Errorf("resolve symlinks for %q: %w", targetPath, err)
	}

	// Reject if either the raw path or the symlink-resolved target hits a hidden rule.
	if reason := p.hiddenReason(rawAbs); reason != "" {
		return fmt.Errorf("access denied (%s): %s", mode, reason)
	}
	if resolved != rawAbs {
		if reason := p.hiddenReason(resolved); reason != "" {
			return fmt.Errorf("access denied (%s): %s", mode, reason)
		}
	}

	switch mode {
	case ModeRead:
		return nil

	case ModeWrite:
		if !p.isWritable(resolved) {
			return fmt.Errorf("write denied: %q is outside configured writable paths", resolved)
		}
		return nil

	case ModeTree:
		if reason := p.treeContainsHiddenReason(rawAbs); reason != "" {
			return fmt.Errorf("access denied (tree): %s", reason)
		}
		if resolved != rawAbs {
			if reason := p.treeContainsHiddenReason(resolved); reason != "" {
				return fmt.Errorf("access denied (tree): %s", reason)
			}
		}
		return nil
	}

	return nil
}

func (p *Policy) hiddenReason(absPath string) string {
	if isProcSensitive(absPath) {
		return fmt.Sprintf("%q is a protected /proc entry", absPath)
	}
	if p.inWorkDir(absPath) {
		return ""
	}

	for _, hd := range p.HiddenDirs {
		if pathMatchesOrUnder(absPath, hd) || pathMatchesOrUnder(absPath, resolveBestEffort(hd)) {
			return fmt.Sprintf("%q is inside hidden directory %q", absPath, hd)
		}
	}

	for _, hf := range p.HiddenFiles {
		if pathMatchesOrUnder(absPath, hf) || pathMatchesOrUnder(absPath, resolveBestEffort(hf)) {
			return fmt.Sprintf("%q is a hidden path", absPath)
		}
	}

	for _, glob := range p.HiddenGlobs {
		if matchesHiddenGlob(absPath, glob) {
			return fmt.Sprintf("%q matches hidden path policy", absPath)
		}
	}

	return ""
}

func (p *Policy) treeContainsHiddenReason(dirPath string) string {
	if isProcSensitiveAncestor(dirPath) {
		return fmt.Sprintf("%q contains protected /proc entries", dirPath)
	}
	if p.inWorkDir(dirPath) {
		return ""
	}

	for _, hd := range p.HiddenDirs {
		if isStrictAncestor(dirPath, hd) || isStrictAncestor(dirPath, resolveBestEffort(hd)) {
			return fmt.Sprintf("%q contains hidden directory %q", dirPath, hd)
		}
	}

	for _, hf := range p.HiddenFiles {
		if isStrictAncestor(dirPath, hf) || isStrictAncestor(dirPath, resolveBestEffort(hf)) {
			return fmt.Sprintf("%q contains hidden file %q", dirPath, hf)
		}
	}

	for _, glob := range p.HiddenGlobs {
		if isAncestorOfGlob(dirPath, glob) {
			return fmt.Sprintf("%q contains hidden files matching policy", dirPath)
		}
	}

	return ""
}

func (p *Policy) inWorkDir(absPath string) bool {
	return p.WorkDir != "" && (pathMatchesOrUnder(absPath, p.WorkDir) || pathMatchesOrUnder(absPath, resolveBestEffort(p.WorkDir)))
}

func (p *Policy) isWritable(resolved string) bool {
	for _, wp := range p.WritablePaths {
		if pathMatchesOrUnder(resolved, wp) || pathMatchesOrUnder(resolved, resolveBestEffort(wp)) {
			return true
		}
	}
	return false
}

func makeAbs(cwd, target string) (string, error) {
	if filepath.IsAbs(target) {
		return filepath.Clean(target), nil
	}
	base := strings.TrimSpace(cwd)
	if base == "" {
		var err error
		base, err = os.Getwd()
		if err != nil {
			return "", err
		}
	} else if !filepath.IsAbs(base) {
		var err error
		base, err = filepath.Abs(base)
		if err != nil {
			return "", err
		}
	}
	return filepath.Clean(filepath.Join(base, target)), nil
}

// resolvePathFollowSymlinks resolves every symlink component in absPath, including
// parent symlinks and dangling leaf symlinks whose targets do not yet exist.
func resolvePathFollowSymlinks(absPath string) (string, error) {
	current := filepath.Clean(absPath)
	hops := 0

	for {
		parts := splitPathSegments(current)
		cur := string(os.PathSeparator)
		restarted := false

		for i, seg := range parts {
			next := filepath.Join(cur, seg)
			info, err := os.Lstat(next)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					// Append remaining non-existent segments as-is.
					return filepath.Clean(filepath.Join(append([]string{next}, parts[i+1:]...)...)), nil
				}
				// Permission errors on protected directories such as /var/secrets:
				// keep the cleaned path so policy rules evaluate it rather than crashing.
				if errors.Is(err, os.ErrPermission) {
					return filepath.Clean(filepath.Join(append([]string{next}, parts[i+1:]...)...)), nil
				}
				return "", err
			}

			if info.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > maxSymlinkHops {
					return "", errors.New("too many levels of symbolic links")
				}
				linkTarget, err := os.Readlink(next)
				if err != nil {
					return "", err
				}
				var expanded string
				if filepath.IsAbs(linkTarget) {
					expanded = linkTarget
				} else {
					expanded = filepath.Join(cur, linkTarget)
				}
				if i+1 < len(parts) {
					expanded = filepath.Join(append([]string{expanded}, parts[i+1:]...)...)
				}
				current = filepath.Clean(expanded)
				restarted = true
				break
			}
			cur = next
		}

		if !restarted {
			return filepath.Clean(cur), nil
		}
	}
}

func resolveBestEffort(p string) string {
	if p == "" {
		return ""
	}
	res, err := resolvePathFollowSymlinks(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return res
}

func pathMatchesOrUnder(candidate, base string) bool {
	if base == "" {
		return false
	}
	c := filepath.Clean(candidate)
	b := filepath.Clean(base)
	if c == b {
		return true
	}
	if b == string(os.PathSeparator) {
		return strings.HasPrefix(c, string(os.PathSeparator))
	}
	return strings.HasPrefix(c, b+string(os.PathSeparator))
}

func isStrictAncestor(ancestor, descendant string) bool {
	if ancestor == "" || descendant == "" {
		return false
	}
	a := filepath.Clean(ancestor)
	d := filepath.Clean(descendant)
	if a == d {
		return false
	}
	if a == string(os.PathSeparator) {
		return strings.HasPrefix(d, string(os.PathSeparator))
	}
	return strings.HasPrefix(d, a+string(os.PathSeparator))
}

func matchesHiddenGlob(absPath, glob string) bool {
	if glob == "" {
		return false
	}
	candidates := []string{filepath.Clean(glob)}
	// Also test with symlink-resolved static prefix (e.g. /var/run -> /run).
	if resolvedGlob := resolveGlobPrefix(glob); resolvedGlob != candidates[0] {
		candidates = append(candidates, resolvedGlob)
	}
	cleanPath := filepath.Clean(absPath)
	for _, g := range candidates {
		if ok, err := filepath.Match(g, cleanPath); err == nil && ok {
			return true
		}
	}
	return false
}

func isAncestorOfGlob(dirPath, glob string) bool {
	if glob == "" {
		return false
	}
	globs := []string{filepath.Clean(glob)}
	if rg := resolveGlobPrefix(glob); rg != globs[0] {
		globs = append(globs, rg)
	}
	dirSegs := splitPathSegments(filepath.Clean(dirPath))
	for _, g := range globs {
		globSegs := splitPathSegments(g)
		if len(dirSegs) >= len(globSegs) {
			continue
		}
		match := true
		for i := range dirSegs {
			ok, err := filepath.Match(globSegs[i], dirSegs[i])
			if err != nil || !ok {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func resolveGlobPrefix(glob string) string {
	segs := splitPathSegments(filepath.Clean(glob))
	var static []string
	var rest []string
	for i, s := range segs {
		if strings.ContainsAny(s, "*?[") {
			rest = segs[i:]
			break
		}
		static = append(static, s)
	}
	if len(static) == 0 {
		return filepath.Clean(glob)
	}
	prefix := filepath.Join(append([]string{string(os.PathSeparator)}, static...)...)
	resolved := resolveBestEffort(prefix)
	if len(rest) == 0 {
		return resolved
	}
	return filepath.Join(append([]string{resolved}, rest...)...)
}

func isProcSensitive(absPath string) bool {
	segs := splitPathSegments(filepath.Clean(absPath))
	if len(segs) < 3 || segs[0] != "proc" {
		return false
	}
	if !isProcPIDSegment(segs[1]) {
		return false
	}
	// /proc/<pid>/environ, /proc/<pid>/mem, /proc/<pid>/fd, /proc/<pid>/fd/...
	switch segs[2] {
	case "environ", "mem":
		return len(segs) == 3
	case "fd":
		return true
	case "task":
		// /proc/<pid>/task/<tid>/environ|mem|fd...
		if len(segs) >= 5 {
			switch segs[4] {
			case "environ", "mem":
				return len(segs) == 5
			case "fd":
				return true
			}
		}
	}
	return false
}

func isProcSensitiveAncestor(absPath string) bool {
	clean := filepath.Clean(absPath)
	if clean == "/" || clean == "/proc" {
		return true
	}
	segs := splitPathSegments(clean)
	if len(segs) < 2 || segs[0] != "proc" || !isProcPIDSegment(segs[1]) {
		return false
	}
	switch len(segs) {
	case 2: // /proc/<pid>
		return true
	case 3: // /proc/<pid>/task
		return segs[2] == "task"
	case 4: // /proc/<pid>/task/<tid>
		return segs[2] == "task"
	}
	return false
}

func isProcPIDSegment(seg string) bool {
	if seg == "self" || seg == "thread-self" {
		return true
	}
	if seg == "" {
		return false
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func splitPathSegments(cleanAbs string) []string {
	trimmed := strings.TrimPrefix(cleanAbs, string(os.PathSeparator))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, string(os.PathSeparator))
}

func collectMembers(cfg *config.Config) []string {
	var out []string
	for _, n := range cfg.Members.Names {
		trimmed := strings.TrimSpace(n)
		if trimmed != "" && !strings.EqualFold(trimmed, "household") {
			out = appendUnique(out, trimmed)
		}
	}
	if roster, err := cfg.LoadMemberRoster(); err == nil && roster != nil {
		for _, n := range roster.Names() {
			trimmed := strings.TrimSpace(n)
			if trimmed != "" && !strings.EqualFold(trimmed, "household") {
				out = appendUnique(out, trimmed)
			}
		}
	}
	if envMember := strings.TrimSpace(os.Getenv("ATTACHE_MEMBER")); envMember != "" && !strings.EqualFold(envMember, "household") {
		out = appendUnique(out, envMember)
	}
	return out
}

func expandTemplate(tmpl string, members []string) []string {
	trimmed := strings.TrimSpace(tmpl)
	if trimmed == "" {
		return nil
	}
	if !strings.Contains(trimmed, "{member}") {
		return []string{trimmed}
	}
	out := make([]string, 0, len(members))
	for _, m := range members {
		out = append(out, config.ExpandMemberPath(trimmed, m))
	}
	return out
}

func absClean(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return filepath.Clean(abs)
}

func appendUnique(dst []string, val string) []string {
	if val == "" || slices.Contains(dst, val) {
		return dst
	}
	return append(dst, val)
}
