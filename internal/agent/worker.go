package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// workerTools is exact, so that no extension or server can give a worker another tool.
const workerTools = "read,bash,edit,write,grep,find,ls"

var workerTaskID = regexp.MustCompile(`^task_[0-9a-f]{16}$`)

// NewWorkerTaskID returns an ID for a new worker task.
func NewWorkerTaskID() string { return "task_" + randomHex(8) }

// IsWorkerTaskID reports whether s has the form of a worker task ID, which makes
// it safe as the name of a file.
func IsWorkerTaskID(s string) bool { return workerTaskID.MatchString(s) }

// WorkerSpec describes one run of an agent that reads untrusted content for a
// Conversation, away from the Conversation's own agent and its tools.
type WorkerSpec struct {
	TaskID string
	// WorkDir is where the worker's tools run.
	WorkDir    string
	PolicyPath string
	// SessionFile keeps the steps of the task. A later run with the same file continues it.
	SessionFile string
	// AgentDir must not belong to a Member, whose extensions run outside the sandbox.
	AgentDir   string
	Extensions []string
	// Commands answers the worker's shell commands.
	Commands CommandHandler
	// Scope is the one of the Conversation that the worker works for.
	Scope         CallbackScope
	SystemPrompt  string
	Provider      string
	ModelID       string
	ThinkingLevel string
	Prompt        string
}

// RunWorker gives an isolated agent one prompt and returns its final answer. The
// agent process ends before RunWorker returns, also when ctx is cancelled.
func (m *Manager) RunWorker(ctx context.Context, spec WorkerSpec) (string, error) {
	if !IsWorkerTaskID(spec.TaskID) {
		return "", fmt.Errorf("invalid worker task ID %q", spec.TaskID)
	}
	if spec.PolicyPath == "" || spec.Commands == nil || m.cfg.SocketsDir == "" {
		return "", errors.New("a worker needs its own sandbox policy and command socket")
	}
	if err := prepareWorkerSession(spec.SessionFile, spec.WorkDir); err != nil {
		return "", fmt.Errorf("prepare worker session: %w", err)
	}
	if err := os.MkdirAll(spec.AgentDir, 0o750); err != nil {
		return "", fmt.Errorf("create worker agent dir: %w", err)
	}

	finished := make(chan Event, 1)
	a, err := m.startWorker(spec, func(evt Event) {
		switch evt.Kind {
		case EventTurnCompleted, EventTurnAborted, EventTurnError:
			select {
			case finished <- evt:
			default:
			}
		}
	})
	if err != nil {
		return "", err
	}
	defer a.gracefulShutdown(context.WithoutCancel(ctx), m.cfg.ShutdownGrace)
	if a.commands == nil {
		return "", errors.New("the worker has no command socket")
	}

	// The date comes first, so the agent never takes the prompt for one of its own commands.
	prompt := withDate("\n"+spec.Prompt, time.Now())
	if err := a.startTurn(ctx, prompt, nil); err != nil {
		return "", err
	}
	select {
	case evt := <-finished:
		return workerAnswer(ctx, evt)
	case <-ctx.Done():
		return "", ctx.Err()
	case <-a.doneCh:
		select {
		case evt := <-finished:
			return workerAnswer(ctx, evt)
		default:
			return "", errors.New("the worker stopped before it finished")
		}
	}
}

func workerAnswer(ctx context.Context, evt Event) (string, error) {
	switch evt.Kind {
	case EventTurnAborted:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "", errors.New("the worker was stopped")
	case EventTurnError:
		return "", errors.New("the worker stopped unexpectedly")
	}
	return strings.TrimSpace(evt.FinalText), nil
}

func (m *Manager) startWorker(spec WorkerSpec, onEvent func(Event)) (*actor, error) {
	// The worker can write to its working directory, so nothing there may configure the agent.
	args := []string{
		"--mode", "rpc",
		"--session-dir", filepath.Dir(spec.SessionFile),
		"--session", spec.SessionFile,
		"--agent-dir", spec.AgentDir,
		"--tools", workerTools,
		"--no-approve", "--no-context-files", "--no-extensions", "--no-mcp", "--no-skills", "--no-prompt-templates", "--no-themes",
	}
	for _, option := range []struct{ name, value, fallback string }{
		{"--provider", spec.Provider, m.cfg.Provider},
		{"--model", spec.ModelID, m.cfg.Model},
		{"--thinking", spec.ThinkingLevel, ""},
		{"--api-key", m.cfg.APIKey, ""},
		{"--append-system-prompt", spec.SystemPrompt, ""},
	} {
		value := strings.TrimSpace(option.value)
		if value == "" {
			value = option.fallback
		}
		if value != "" {
			args = append(args, option.name, value)
		}
	}
	for _, ext := range spec.Extensions {
		args = append(args, "--extension", ext)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shuttingDown {
		return nil, errors.New("agent manager is shutting down")
	}
	if _, running := m.actors[spec.TaskID]; running {
		return nil, errors.New("this task is already running")
	}
	a, err := m.startProcess(processSpec{
		id:   spec.TaskID,
		args: args,
		// Tools run in the directory that the session file names. The process itself
		// starts where the worker cannot plant files that its runtime would load.
		dir:         spec.AgentDir,
		sessionFile: spec.SessionFile,
		policyPath:  spec.PolicyPath,
		handler:     spec.Commands,
		scope:       spec.Scope,
		onEvent:     onEvent,
	})
	if err != nil {
		return nil, err
	}
	m.actors[spec.TaskID] = a
	m.tokens[a.token] = a
	return a, nil
}

// prepareWorkerSession creates the session file of a new task.
func prepareWorkerSession(path, workDir string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	header, err := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": newSessionID(),
		"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "cwd": workDir,
	})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(append(header, '\n'))
	return errors.Join(err, f.Close())
}
