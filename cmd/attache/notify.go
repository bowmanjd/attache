package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/localsocket"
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

// parseAnywhere parses options before, between and after ordinary arguments,
// and returns the ordinary ones. The flag package stops at the first of those.
func parseAnywhere(fs *flag.FlagSet, args []string) ([]string, error) {
	var words []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return words, nil
		}
		words = append(words, fs.Arg(0))
		rest = fs.Args()[1:]
	}
}

// scriptSocket is where scripts that belong to no Conversation reach the service.
func scriptSocket() (string, error) {
	if path := strings.TrimSpace(os.Getenv("ATTACHE_NOTIFY_SOCKET")); path != "" {
		return path, nil
	}
	cfg, err := localConfig("", "")
	if err != nil {
		return "", err
	}
	return notify.SocketPath(cfg.StateDir), nil
}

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

	words, err := parseAnywhere(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}

	path := strings.TrimSpace(*socket)
	if path == "" {
		if path, err = scriptSocket(); err != nil {
			return err
		}
	}
	client := localsocket.Client(path, socketWait)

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
