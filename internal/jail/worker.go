package jail

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bowmanjd/attache/internal/config"
)

// workerEnvNames and workerEnvPrefixes choose what a worker's commands keep of
// sandbox.env: where programs and certificates are, and the limits on installing
// packages. Anything else could be a way into another service.
var (
	workerEnvNames = []string{
		"PATH", "LD_LIBRARY_PATH", "SSL_CERT_FILE", "NIX_SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS",
		"GOPROXY", "GOTOOLCHAIN", "GOVCS", "GOSUMDB",
	}
	workerEnvPrefixes = []string{"npm_config_", "pnpm_config_", "PIP_", "UV_"}
)

type WorkerPolicyOptions struct {
	// WorkDir is the only directory the worker can write to.
	WorkDir string
	// UnshareNet takes the network away from the worker's commands.
	UnshareNet bool
}

// WorkerPolicy builds the policy of an agent that reads untrusted content. It can
// use programs and its own working directory, and none of the household's data.
func WorkerPolicy(cfg *config.Config, configPath string, opts WorkerPolicyOptions) *Policy {
	if cfg == nil {
		cfg = config.Default()
	}
	p := PolicyFromConfig(cfg, configPath)
	p.ProxyURL, p.ProxyTokenFile, p.NoProxy = "", "", ""
	p.UnshareNet = opts.UnshareNet
	p.WorkDir = absClean(opts.WorkDir)
	p.WritablePaths = []string{p.WorkDir}

	p.Env = map[string]string{
		"HOME":   filepath.Join(p.WorkDir, ".home"),
		"TMPDIR": filepath.Join(p.WorkDir, ".tmp"),
	}
	for name, value := range cfg.Sandbox.Env {
		if slices.Contains(workerEnvNames, name) || slices.ContainsFunc(workerEnvPrefixes, func(prefix string) bool {
			return strings.HasPrefix(name, prefix)
		}) {
			p.Env[name] = value
		}
	}

	members := collectMembers(cfg)
	p.hideConfigured(cfg.Sandbox.WritablePaths, members)
	p.hideConfigured(cfg.Sandbox.WorkerHiddenPaths, members)
	for _, dir := range []string{
		cfg.StateDir,
		cfg.WorkerTasksDir(),
		filepath.Dir(p.WorkDir),
		cfg.Transcripts.HouseholdDir,
		cfg.Transcripts.MemberDirTemplate,
		// Atty's agent process leaves the output of long commands here.
		"/tmp", "/var/tmp", os.TempDir(),
	} {
		if strings.TrimSpace(dir) != "" {
			p.hideConfigured([]string{strings.TrimRight(dir, "/") + "/"}, members)
		}
	}

	// A mask for a file shows its name, which can contain the name of a Member.
	alreadyHidden := func(path string) bool {
		return slices.ContainsFunc(p.HiddenDirs, func(dir string) bool { return pathMatchesOrUnder(path, dir) })
	}
	p.HiddenFiles = slices.DeleteFunc(p.HiddenFiles, alreadyHidden)
	p.HiddenGlobs = slices.DeleteFunc(p.HiddenGlobs, alreadyHidden)
	return p
}
