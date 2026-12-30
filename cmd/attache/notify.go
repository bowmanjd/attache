package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/bowmanjd/attache/internal/notify"
)

const notifyUsage = `usage:
  notify-user NAME "MESSAGE"                       notify one person, or household for everyone
  notify-user --via CHANNELS NAME "MESSAGE"        use these channels for this message only
  notify-user --via voice NAME "MESSAGE"           say it out loud, for this message only
  notify-user --also voice NAME "MESSAGE"          use the person's own channels, and say it out loud too
  notify-user --satellite ID NAME "MESSAGE"        say it out loud on this voice satellite
  notify-user --settings NAME                      show how a person is notified
  notify-user --set CHANNELS [--satellite ID] NAME save how a person wants to be notified

Add --satellite ID to --via or --also to choose where it is spoken.
CHANNELS is one or more of these, separated by commas:
  app             a notification from the Atty app
  home-assistant  a notification from the Home Assistant app
  voice           spoken on a voice satellite, where everyone nearby hears it
Use - as the message to read it from standard input.
`

// socketWait covers a restart of the gateway.
var socketWait = 60 * time.Second

func runNotifyUser(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("notify-user", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, notifyUsage) }
	socket := fs.String("socket", "", "notification socket (default: ATTACHE_NOTIFY_SOCKET, or the one in the state directory)")
	via := fs.String("via", "", "channels for this message")
	also := fs.String("also", "", "channels to add for this message")
	satellite := fs.String("satellite", "", "voice satellite entity ID")
	set := fs.String("set", "", "channels to save")
	show := fs.Bool("settings", false, "show saved settings")

	// The flag package stops at the first ordinary argument, but options after
	// the message must not become part of it.
	var words []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		words = append(words, fs.Arg(0))
		rest = fs.Args()[1:]
	}

	path := strings.TrimSpace(*socket)
	if path == "" {
		path = strings.TrimSpace(os.Getenv("ATTACHE_NOTIFY_SOCKET"))
	}
	if path == "" {
		cfg, err := localConfig("", "")
		if err != nil {
			return err
		}
		path = notify.SocketPath(cfg.StateDir)
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialSocket(ctx, path)
		},
	}}

	if *show || *set != "" {
		if len(words) != 1 {
			return errors.New("give one name\n" + notifyUsage)
		}
		var settings notify.Settings
		target := "/settings/" + url.PathEscape(words[0])
		var err error
		if *set != "" {
			err = callSocket(client, http.MethodPut, target, notify.SaveRequest{
				Channels: strings.Split(*set, ","), Satellite: *satellite,
			}, &settings)
		} else {
			err = callSocket(client, http.MethodGet, target, nil, &settings)
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s is notified by: %s", settings.Member, strings.Join(settings.Channels, ", "))
		if !settings.Chosen {
			fmt.Fprint(stdout, " (the default, nothing chosen yet)")
		}
		fmt.Fprintln(stdout)
		if settings.Satellite != "" {
			fmt.Fprintln(stdout, "Satellite:", settings.Satellite)
		}
		if len(settings.Satellites) > 0 {
			fmt.Fprintln(stdout, "Known satellites:", strings.Join(settings.Satellites, ", "))
		}
		return nil
	}

	if len(words) != 2 {
		return errors.New("give a name and one quoted message\n" + notifyUsage)
	}
	message := words[1]
	if message == "-" {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return fmt.Errorf("read message: %w", err)
		}
		message = string(raw)
	}
	req := notify.Request{To: words[0], Message: message, Satellite: *satellite}
	if *via != "" {
		req.Channels = strings.Split(*via, ",")
	}
	if *also != "" {
		req.Also = strings.Split(*also, ",")
	}
	var res notify.Result
	if err := callSocket(client, http.MethodPost, "/send", req, &res); err != nil {
		return err
	}
	fmt.Fprintln(stdout, res.Message)
	if !res.Reached {
		return &exitError{code: 1}
	}
	return nil
}

func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	deadline := time.Now().Add(socketWait)
	for {
		conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
		restarting := errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
		if err == nil || !restarting || time.Now().After(deadline) {
			return conn, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func callSocket(client *http.Client, method, path string, body, into any) error {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://attache"+path, payload)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("reach Attaché: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&failure)
		return errors.New(failure.Error)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}
