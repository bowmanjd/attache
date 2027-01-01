package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/notify"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
)

func TestNotifyUserCommand(t *testing.T) {
	// Socket paths have a short length limit, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "notify")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := config.Default()
	cfg.StateDir = dir
	roster, err := config.NewStaticMemberRoster([]string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := events.NewHub(16)
	defer hub.Close()
	chatSvc := chat.NewService(cfg, st, nil, hub)
	defer chatSvc.Close()
	chatSvc.SetRoster(roster)
	pushSvc, err := push.New(context.Background(), push.Options{Store: st, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	svc := notify.New(notify.Options{Config: cfg, Roster: roster, Store: st, Chat: chatSvc, Push: pushSvc})
	socket := filepath.Join(dir, "n.sock")
	t.Setenv("ATTACHE_NOTIFY_SOCKET", socket)

	call := func(stdin string, args ...string) (string, error) {
		var out, errOut bytes.Buffer
		err := runWithIO(append([]string{"notify-user"}, args...), strings.NewReader(stdin), &out, &errOut)
		return out.String(), err
	}
	messages := func() []string {
		saved, err := st.GetNotificationSettings(context.Background(), "alice")
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := st.ListAllMessages(context.Background(), saved.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range msgs {
			out = append(out, m.BodyMarkdown)
		}
		return out
	}

	// The gateway starts only after the command, as during a restart. A socket
	// left by a crash is replaced.
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		srv, err := localsocket.Listen(socket, svc.Handler())
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { srv.Close() })
	}()

	// Nobody can be reached here, so the command fails but the message is saved.
	out, err := call("", "alice", "Take out the trash", "--via", "app")
	var exit *exitError
	if !errors.As(err, &exit) || !strings.Contains(out, "saved in Attaché") {
		t.Fatalf("output %q, error %v", out, err)
	}
	if info, err := os.Stat(socket); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v, %v; want 0600", info, err)
	}
	if _, err := call("From standard input\n", "alice", "-"); !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if got := messages(); len(got) != 2 || got[0] != "Take out the trash" || got[1] != "From standard input" {
		t.Fatalf("messages = %q", got)
	}

	if _, err := call("", "--also", "voice", "alice", "x"); err == nil || !strings.Contains(err.Error(), "Home Assistant is not set up") {
		t.Fatalf("--also did not reach the gateway: %v", err)
	}
	if out, err := call("", "--set", "app", "alice"); err != nil || !strings.Contains(out, "alice is notified by: app\n") {
		t.Fatalf("set: %q, %v", out, err)
	}
	if out, err := call("", "--settings", "alice"); err != nil || strings.Contains(out, "default") {
		t.Fatalf("settings: %q, %v", out, err)
	}
	for _, args := range [][]string{{"alice"}, {"alice", "Take", "out"}, {"nobody", "x"}, {"--set", "pager", "alice"}, {"alice", "x", "--loud"}} {
		if _, err := call("", args...); err == nil || errors.As(err, &exit) {
			t.Errorf("notify-user %q: error = %v, want a usage error", args, err)
		}
	}
	if got := messages(); len(got) != 2 {
		t.Fatalf("a rejected command saved a message: %q", got)
	}
}
