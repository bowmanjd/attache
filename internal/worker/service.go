// Package worker gives tasks that read untrusted content to an isolated agent, so
// that instructions hidden in the content cannot reach Atty's own tools. Each
// profile has its own commands and sandbox.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/jail"
	"github.com/bowmanjd/attache/internal/prompts"
)

// ProfileBrowser works with web pages in the browser of the Conversation's owner.
const ProfileBrowser = "browser"

const (
	defaultTimeout = 30 * time.Minute
	maxListedFiles = 100
)

type profile struct {
	prompt     string
	unshareNet bool
}

var profiles = map[string]profile{
	ProfileBrowser: {prompt: "browser-worker-system"},
}

// RunRequest asks for a new task, or for more work on the one named by TaskID.
type RunRequest struct {
	Profile string `json:"profile"`
	Task    string `json:"task"`
	TaskID  string `json:"task_id,omitempty"`
}

type RunResult struct {
	TaskID  string `json:"task_id"`
	WorkDir string `json:"work_dir"`
	Answer  string `json:"answer"`
	// Files are relative to WorkDir.
	Files     []string `json:"files,omitempty"`
	MoreFiles int      `json:"more_files,omitempty"`
	// AskedPerson is the reason the worker gave when it asked a person to take over.
	AskedPerson string `json:"asked_person,omitempty"`
}

// Commands answers the shell commands of one run. It calls askedPerson when the
// worker asks a person to take over.
type Commands func(askedPerson func(reason string)) agent.CommandHandler

type Options struct {
	Config     *config.Config
	ConfigPath string
	Agent      *agent.Manager
	Chat       *chat.Service
	// Extensions are the files of those extensions that confine the agent and
	// tell it about models.
	Extensions []string
	Timeout    time.Duration
}

type Service struct {
	opts    Options
	prompts *prompts.Library

	mu   sync.Mutex
	busy map[string]bool // by Conversation ID
}

func New(opts Options) *Service {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	return &Service{opts: opts, prompts: prompts.New(opts.Config.PromptsDir), busy: make(map[string]bool)}
}

// Run does a task for the Conversation in scope and waits for the result. The
// worker stops when ctx is cancelled.
func (s *Service) Run(ctx context.Context, scope agent.CallbackScope, req RunRequest, commands Commands) (RunResult, error) {
	prof, ok := profiles[req.Profile]
	if !ok {
		return RunResult{}, fmt.Errorf("%w: there is no worker profile %q", chat.ErrInvalidInput, req.Profile)
	}
	task := strings.TrimSpace(req.Task)
	if task == "" {
		return RunResult{}, fmt.Errorf("%w: describe the task", chat.ErrInvalidInput)
	}
	if scope.ConversationID == "" {
		return RunResult{}, fmt.Errorf("%w: a worker needs a conversation to work for", chat.ErrInvalidInput)
	}
	// Workers of one Conversation would share a browser tab.
	if !s.reserve(scope.ConversationID) {
		return RunResult{}, fmt.Errorf("%w: another task of this conversation is still running. Wait for it, then start the next one", chat.ErrConflict)
	}
	defer s.release(scope.ConversationID)

	dirs, err := s.directories()
	if err != nil {
		return RunResult{}, err
	}
	rec, err := s.record(dirs.sessions, scope, req)
	if err != nil {
		return RunResult{}, err
	}
	workDir := filepath.Join(dirs.tasks, rec.TaskID)
	for _, dir := range []string{workDir, filepath.Join(workDir, ".home"), filepath.Join(workDir, ".tmp")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return RunResult{}, fmt.Errorf("create the task's directory: %w", err)
		}
	}

	policyPath := filepath.Join(dirs.policies, rec.TaskID+".json")
	policy := jail.WorkerPolicy(s.opts.Config, s.opts.ConfigPath, jail.WorkerPolicyOptions{WorkDir: workDir, UnshareNet: prof.unshareNet})
	if err := jail.WritePolicyFile(policyPath, policy); err != nil {
		return RunResult{}, err
	}
	defer os.Remove(policyPath)

	provider, modelID, level, err := s.opts.Chat.ModelForWorker(ctx, scope.ConversationID)
	if err != nil {
		return RunResult{}, err
	}
	var asked struct {
		sync.Mutex
		reason string
	}
	runCtx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	answer, err := s.opts.Agent.RunWorker(runCtx, agent.WorkerSpec{
		TaskID:      rec.TaskID,
		WorkDir:     workDir,
		PolicyPath:  policyPath,
		SessionFile: agent.WorkerSessionFile(dirs.sessions, rec.TaskID),
		AgentDir:    dirs.agent,
		Extensions:  s.opts.Extensions,
		Commands: commands(func(reason string) {
			asked.Lock()
			defer asked.Unlock()
			asked.reason = reason
		}),
		Scope:         scope,
		SystemPrompt:  s.prompts.Render(prof.prompt, prompts.Vars{"WorkDir": workDir, "BrowserOwner": scope.BrowserProfile}),
		Provider:      provider,
		ModelID:       modelID,
		ThinkingLevel: level,
		Prompt:        task,
	})
	asked.Lock()
	reason := asked.reason
	asked.Unlock()
	switch {
	case err != nil && ctx.Err() != nil:
		return RunResult{}, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded):
		return RunResult{}, fmt.Errorf("task %s was stopped after %s. What it saved is in %s, and --task-id %s continues it", rec.TaskID, s.opts.Timeout, workDir, rec.TaskID)
	case err != nil && reason == "":
		return RunResult{}, fmt.Errorf("task %s failed: %w", rec.TaskID, err)
	case answer == "" && reason == "":
		return RunResult{}, fmt.Errorf("task %s ended without an answer. What it saved is in %s, and --task-id %s continues it", rec.TaskID, workDir, rec.TaskID)
	}

	res := RunResult{TaskID: rec.TaskID, WorkDir: workDir, Answer: answer, AskedPerson: reason}
	res.Files, res.MoreFiles = listFiles(workDir)
	return res, nil
}

func (s *Service) reserve(conversationID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[conversationID] {
		return false
	}
	s.busy[conversationID] = true
	return true
}

func (s *Service) release(conversationID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, conversationID)
}

type directories struct{ tasks, sessions, agent, policies string }

// directories makes the paths absolute, because the agent process starts elsewhere.
func (s *Service) directories() (directories, error) {
	cfg := s.opts.Config
	d := directories{
		tasks: cfg.WorkerTasksDir(), sessions: cfg.WorkerSessionsDir(), agent: cfg.WorkerAgentDir(),
		policies: filepath.Join(cfg.StateDir, "runtime", "worker-policies"),
	}
	for _, dir := range []*string{&d.tasks, &d.sessions, &d.agent, &d.policies} {
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return d, err
		}
		*dir = abs
	}
	return d, nil
}

// record saves that a run begins now, after checking that an existing task
// belongs to the Conversation that wants to continue it.
func (s *Service) record(dir string, scope agent.CallbackScope, req RunRequest) (agent.WorkerRecord, error) {
	rec := agent.WorkerRecord{
		TaskID: agent.NewWorkerTaskID(), Profile: req.Profile, ConversationID: scope.ConversationID, Owner: scope.Owner,
	}
	if id := strings.TrimSpace(req.TaskID); id != "" {
		found, err := agent.LoadWorkerRecord(dir, id)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return rec, err
		}
		if err != nil || found.ConversationID != scope.ConversationID || found.Profile != req.Profile {
			return rec, fmt.Errorf("%w: this conversation has no %s task %q. Leave out --task-id to start a new one", chat.ErrInvalidInput, req.Profile, id)
		}
		rec = found
	}
	rec.Runs = append(rec.Runs, time.Now().UTC())
	return rec, agent.SaveWorkerRecord(dir, rec)
}

// listFiles names the regular files in a task's directory. It does not follow
// links, because the worker may have made them point anywhere.
func listFiles(workDir string) (files []string, more int) {
	err := filepath.WalkDir(workDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if rel == ".home" || rel == ".tmp" {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if len(files) == maxListedFiles {
			more++
			return nil
		}
		files = append(files, rel)
		return nil
	})
	if err != nil {
		slog.Warn("could not list a worker's files", "error", err)
	}
	return files, more
}
