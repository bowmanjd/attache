// Package notify delivers short messages from scripts to people, on the
// channels each person chose.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
	"github.com/bowmanjd/attache/internal/voice"
)

const (
	ChannelApp           = "app"
	ChannelHomeAssistant = "home-assistant"
	ChannelSatellite     = "satellite"

	household       = "household"
	satellitePrefix = "assist_satellite."
	callTimeout     = 30 * time.Second
	maxMessageRunes = 4000
)

// Channels lists every channel, in the order people see them.
var Channels = []string{ChannelApp, ChannelHomeAssistant, ChannelSatellite}

var channelNames = map[string]string{
	ChannelApp:           "the Atty app",
	ChannelHomeAssistant: "the Home Assistant app",
	ChannelSatellite:     "a voice satellite",
}

// ErrInvalid marks a request that the caller can correct.
var ErrInvalid = errors.New("invalid notification")

// HomeAssistant is the part of voice.Announcer that notifications use.
type HomeAssistant interface {
	CallService(ctx context.Context, domain, service string, payload map[string]any) error
	SatelliteState(ctx context.Context, satelliteID string) (string, error)
	AnnounceWhenIdle(satelliteID, message string)
	DefaultSatelliteID() string
}

type Options struct {
	Config *config.Config
	Roster *config.MemberRoster
	Store  *store.Store
	Chat   *chat.Service
	Push   *push.Service
	// HomeAssistant may be nil, which leaves only the Atty app.
	HomeAssistant HomeAssistant
}

type Service struct {
	externalURL   string
	roster        *config.MemberRoster
	store         *store.Store
	chat          *chat.Service
	push          *push.Service
	homeAssistant HomeAssistant

	// sendMu stops two first messages from creating two Conversations.
	sendMu sync.Mutex
}

func New(opts Options) *Service {
	return &Service{
		externalURL:   strings.TrimRight(strings.TrimSpace(opts.Config.ExternalURL), "/"),
		roster:        opts.Roster,
		store:         opts.Store,
		chat:          opts.Chat,
		push:          opts.Push,
		homeAssistant: opts.HomeAssistant,
	}
}

// Request is one message. Channels and Satellite replace the person's own
// choice for this message only.
type Request struct {
	To        string   `json:"to"`
	Message   string   `json:"message"`
	Channels  []string `json:"channels,omitempty"`
	Satellite string   `json:"satellite,omitempty"`
}

// Result says what happened, in sentences for the agent to read.
type Result struct {
	Reached bool   `json:"reached"`
	Message string `json:"message"`
}

// Settings is one person's saved choice.
type Settings struct {
	Member    string   `json:"member"`
	Channels  []string `json:"channels"`
	Satellite string   `json:"satellite,omitempty"`
	// Chosen is false while the default applies.
	Chosen bool `json:"chosen"`
	// Satellites lists the ones that can be chosen.
	Satellites []string `json:"satellites"`
}

func (s *Service) member(name string) (string, error) {
	entry, ok := s.roster.LookupMember(name)
	if !ok {
		return "", fmt.Errorf("%w: unknown person %q; use one of: %s", ErrInvalid, name, strings.Join(s.roster.Names(), ", "))
	}
	return entry.Name, nil
}

func (s *Service) Settings(ctx context.Context, name string) (Settings, error) {
	member, err := s.member(name)
	if err != nil {
		return Settings{}, err
	}
	saved, err := s.store.GetNotificationSettings(ctx, member)
	if err != nil {
		return Settings{}, err
	}
	out := Settings{Member: member, Channels: saved.Channels, Satellite: saved.SatelliteID, Chosen: len(saved.Channels) > 0}
	if !out.Chosen {
		out.Channels = []string{ChannelApp, ChannelHomeAssistant}
	}
	out.Satellites, err = s.satellites(ctx)
	return out, err
}

func (s *Service) SaveSettings(ctx context.Context, name string, channels []string, satellite string) (Settings, error) {
	member, err := s.member(name)
	if err != nil {
		return Settings{}, err
	}
	channels, err = checkChannels(channels)
	if err != nil {
		return Settings{}, err
	}
	if len(channels) == 0 {
		return Settings{}, fmt.Errorf("%w: choose at least one of: %s", ErrInvalid, strings.Join(Channels, ", "))
	}
	if slices.Contains(channels, ChannelSatellite) {
		if satellite, err = s.pickSatellite(ctx, satellite); err != nil {
			return Settings{}, err
		}
	} else {
		satellite = ""
	}
	if err := s.store.SetNotificationChannels(ctx, member, channels, satellite); err != nil {
		return Settings{}, err
	}
	return s.Settings(ctx, member)
}

func checkChannels(raw []string) ([]string, error) {
	var out []string
	for _, c := range raw {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "" || slices.Contains(out, c) {
			continue
		}
		if !slices.Contains(Channels, c) {
			return nil, fmt.Errorf("%w: unknown channel %q; use one or more of: %s", ErrInvalid, c, strings.Join(Channels, ", "))
		}
		out = append(out, c)
	}
	return out, nil
}

// satellites returns the configured default and every satellite people have used.
func (s *Service) satellites(ctx context.Context) ([]string, error) {
	if s.homeAssistant == nil {
		return nil, nil
	}
	used, err := s.store.ListVoiceSatellites(ctx)
	if err != nil {
		return nil, err
	}
	if def := s.homeAssistant.DefaultSatelliteID(); def != "" && !slices.Contains(used, def) {
		used = append([]string{def}, used...)
	}
	return used, nil
}

func (s *Service) pickSatellite(ctx context.Context, id string) (string, error) {
	if s.homeAssistant == nil {
		return "", fmt.Errorf("%w: Home Assistant is not set up", ErrInvalid)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		id = s.homeAssistant.DefaultSatelliteID()
	}
	if id == "" {
		known, err := s.satellites(ctx)
		if err != nil {
			return "", err
		}
		if len(known) != 1 {
			return "", fmt.Errorf("%w: say which satellite to use; known satellites: %s", ErrInvalid, strings.Join(known, ", "))
		}
		id = known[0]
	}
	if !strings.HasPrefix(id, satellitePrefix) || strings.ContainsAny(id, "/?#% ") {
		return "", fmt.Errorf("%w: %q is not a satellite; its name starts with %s", ErrInvalid, id, satellitePrefix)
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	state, err := s.homeAssistant.SatelliteState(ctx, id)
	if err != nil {
		return "", fmt.Errorf("%w: could not find satellite %s: %v", ErrInvalid, id, err)
	}
	if state == "unavailable" {
		return "", fmt.Errorf("%w: satellite %s is offline", ErrInvalid, id)
	}
	return id, nil
}

// phoneAction returns the Member's notify action without its domain, or "".
func (s *Service) phoneAction(member string) string {
	if s.homeAssistant == nil {
		return ""
	}
	entry, _ := s.roster.LookupMember(member)
	return strings.TrimPrefix(strings.TrimSpace(entry.HomeAssistantNotify), "notify.")
}

func (s *Service) hasDevice(ctx context.Context, member string) bool {
	subs, err := s.store.ListPushSubscriptions(ctx, member)
	return err == nil && len(subs) > 0
}

// Send saves the message in Attaché and delivers it.
func (s *Service) Send(ctx context.Context, req Request) (Result, error) {
	text := strings.TrimSpace(req.Message)
	if text == "" {
		return Result{}, fmt.Errorf("%w: the message is empty", ErrInvalid)
	}
	if len([]rune(text)) > maxMessageRunes {
		return Result{}, fmt.Errorf("%w: the message is longer than %d characters", ErrInvalid, maxMessageRunes)
	}
	override, err := checkChannels(req.Channels)
	if err != nil {
		return Result{}, err
	}
	if req.Satellite != "" && !slices.Contains(override, ChannelSatellite) {
		override = append(override, ChannelSatellite)
	}
	overrideSatellite := ""
	if slices.Contains(override, ChannelSatellite) {
		if overrideSatellite, err = s.pickSatellite(ctx, req.Satellite); err != nil {
			return Result{}, err
		}
	}

	owner, people := household, s.roster.Names()
	if !strings.EqualFold(strings.TrimSpace(req.To), household) {
		if owner, err = s.member(req.To); err != nil {
			return Result{}, fmt.Errorf("%w, or household for everyone", err)
		}
		people = []string{owner}
	}

	conv, msg, err := s.record(ctx, owner, text)
	if err != nil {
		return Result{}, err
	}

	var lines []string
	var reachedAll = true
	spoken := make(map[string]bool)
	for _, person := range people {
		channels, satellite := override, overrideSatellite
		if len(channels) == 0 {
			saved, err := s.Settings(ctx, person)
			if err != nil {
				return Result{}, err
			}
			channels, satellite = saved.Channels, saved.Satellite
		}
		if muted, err := s.store.IsParticipantMuted(ctx, conv.ID, person); err == nil && muted && len(override) == 0 {
			lines = append(lines, s.chat.MemberDisplayName(person)+" muted these messages, so it was only saved in Attaché.")
			continue
		}
		line, reached := s.deliver(ctx, conv, msg, owner, person, channels, satellite, spoken)
		lines = append(lines, line)
		reachedAll = reachedAll && reached
	}
	return Result{Reached: reachedAll, Message: strings.Join(lines, "\n")}, nil
}

func (s *Service) record(ctx context.Context, owner, text string) (store.Conversation, store.Message, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	saved, err := s.store.GetNotificationSettings(ctx, owner)
	if err != nil {
		return store.Conversation{}, store.Message{}, err
	}
	conv, msg, err := s.chat.RecordReminder(ctx, saved.ConversationID, owner, text)
	if err != nil {
		return conv, msg, err
	}
	if conv.ID != saved.ConversationID {
		err = s.store.SetNotificationConversation(ctx, owner, conv.ID)
	}
	return conv, msg, err
}

// deliver tries the chosen channels. If none works, it tries the phone apps that
// were not chosen, because a missed reminder is worse than one in the wrong app.
func (s *Service) deliver(ctx context.Context, conv store.Conversation, msg store.Message, owner, person string, channels []string, satellite string, spoken map[string]bool) (string, bool) {
	var worked []string
	try := func(channel string) {
		ok := false
		switch channel {
		case ChannelApp:
			ok = s.push.NotifyReminder(ctx, conv, []string{person}, msg)[person]
		case ChannelHomeAssistant:
			ok = s.sendToPhone(ctx, conv, msg, person)
		case ChannelSatellite:
			ok = s.speak(ctx, msg, owner, satellite, spoken)
		}
		if ok {
			worked = append(worked, channelNames[channel])
		}
	}
	for _, channel := range channels {
		try(channel)
	}
	name := s.chat.MemberDisplayName(person)
	if len(worked) > 0 {
		return fmt.Sprintf("%s: sent to %s.", name, strings.Join(worked, " and ")), true
	}
	for _, channel := range []string{ChannelApp, ChannelHomeAssistant} {
		if !slices.Contains(channels, channel) {
			try(channel)
		}
	}
	if len(worked) > 0 {
		return fmt.Sprintf("%s: the chosen channel did not work, so it was sent to %s instead.", name, strings.Join(worked, " and ")), true
	}
	return fmt.Sprintf("%s: saved in Attaché, but no notification could be sent. They can turn notifications on in Attaché's settings.", name), false
}

func (s *Service) sendToPhone(ctx context.Context, conv store.Conversation, msg store.Message, person string) bool {
	action := s.phoneAction(person)
	if action == "" {
		return false
	}
	data := map[string]any{
		"tag": fmt.Sprintf("attache-msg-%d", msg.ID),
		// Android delays ordinary messages while the phone sleeps.
		"ttl":      0,
		"priority": "high",
	}
	if s.externalURL != "" {
		link := s.externalURL + "/c/" + conv.ID
		data["clickAction"] = link // Android
		data["url"] = link         // iOS
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := s.homeAssistant.CallService(ctx, "notify", action, map[string]any{
		"title": "Atty", "message": msg.BodyMarkdown, "data": data,
	})
	if err != nil {
		slog.Warn("could not notify through Home Assistant", "conversation_id", conv.ID, "action", action, "error", err)
	}
	return err == nil
}

// speak announces the message once per satellite, however many people chose it.
func (s *Service) speak(ctx context.Context, msg store.Message, owner, satellite string, spoken map[string]bool) bool {
	if spoken[satellite] {
		return true
	}
	id, err := s.pickSatellite(ctx, satellite)
	if err != nil {
		slog.Warn("could not announce a message", "satellite_id", satellite, "error", err)
		return false
	}
	text := msg.BodyMarkdown
	if owner != household {
		text = fmt.Sprintf("Message for %s. %s", s.chat.MemberDisplayName(owner), text)
	}
	s.homeAssistant.AnnounceWhenIdle(id, voice.CapAnnouncement(text))
	spoken[satellite] = true
	return true
}

// UsesApp and UsesPhone say where a Member wants other notifications, such as
// finished research. A choice that cannot reach them falls back to the other app.
func (s *Service) UsesApp(ctx context.Context, member string) bool {
	return s.uses(ctx, member, ChannelApp)
}

func (s *Service) UsesPhone(ctx context.Context, member string) bool {
	return s.uses(ctx, member, ChannelHomeAssistant)
}

func (s *Service) uses(ctx context.Context, member, channel string) bool {
	saved, err := s.Settings(ctx, member)
	if err != nil || slices.Contains(saved.Channels, channel) {
		return true
	}
	if channel == ChannelApp {
		return !slices.Contains(saved.Channels, ChannelHomeAssistant) || s.phoneAction(member) == ""
	}
	return !slices.Contains(saved.Channels, ChannelApp) || !s.hasDevice(ctx, member)
}
