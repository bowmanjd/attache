package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/notify"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/store"
)

const testSatellite = "assist_satellite.kitchen_default"

// addPushDevice turns on Attaché notifications for member.
func (e *liveVoiceTestEnv) addPushDevice(t *testing.T, member string) (*apiMockPushServer, *apiPushDevice) {
	t.Helper()
	browser := newAPIMockPushServer(t)
	browser.setVAPID(e.push.PublicKey())
	dev := newAPIPushDevice(t, "Phone", "/"+member)
	if _, err := e.push.Subscribe(context.Background(), member, push.SubscribeRequest{
		Label: dev.label, Endpoint: browser.addDevice(dev), P256DH: dev.p256dhB64, Auth: dev.authB64,
	}); err != nil {
		t.Fatal(err)
	}
	return browser, dev
}

func (e *liveVoiceTestEnv) send(t *testing.T, req notify.Request) notify.Result {
	t.Helper()
	res, err := e.notify.Send(context.Background(), req)
	if err != nil {
		t.Fatalf("send %+v: %v", req, err)
	}
	return res
}

func (e *liveVoiceTestEnv) choose(t *testing.T, member string, channels ...string) {
	t.Helper()
	if _, err := e.notify.SaveSettings(context.Background(), member, channels, ""); err != nil {
		t.Fatal(err)
	}
}

func (e *liveVoiceTestEnv) requireSilentSatellite(t *testing.T) {
	t.Helper()
	select {
	case a := <-e.announceCh:
		t.Fatalf("unexpected announcement %+v", a)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestReminderUsesBothAppsUntilThePersonChooses(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	browser, _ := env.addPushDevice(t, "alice")

	res := env.send(t, notify.Request{To: "Alice", Message: "Take out the trash"})
	if !res.Reached || !strings.Contains(res.Message, "the Atty app (Phone) and the Home Assistant app") {
		t.Fatalf("result = %+v", res)
	}
	got := browser.expectCount(t, 1)[0].Payload
	if got.Title != "Atty" || got.Body != "Take out the trash" || got.Kind != push.KindReminder {
		t.Fatalf("Atty app notification = %+v", got)
	}
	phone := env.phoneMessages()
	if len(phone) != 1 || phone[0]["message"] != "Take out the trash" || phone[0]["wrong_phone"] != nil {
		t.Fatalf("phone notifications = %v", phone)
	}
	env.requireSilentSatellite(t)

	// A second one stays in the same Conversation but is a separate notification.
	env.send(t, notify.Request{To: "alice", Message: "Feed the cat"})
	second := browser.expectCount(t, 1)[0].Payload
	if second.ConversationID != got.ConversationID || second.Tag == got.Tag {
		t.Fatalf("first %+v, second %+v; want one conversation and two tags", got, second)
	}
	conv, err := env.store.GetConversation(context.Background(), got.ConversationID)
	if err != nil || conv.Owner != "alice" || conv.Title != "Reminders" || len(conv.Participants) != 1 {
		t.Fatalf("conversation = %+v, %v", conv, err)
	}
}

func TestReminderFollowsSavedChoiceAndOverride(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.satState = "idle"
	browser, _ := env.addPushDevice(t, "alice")

	env.choose(t, "alice", notify.ChannelApp)
	env.send(t, notify.Request{To: "alice", Message: "one"})
	browser.expectCount(t, 1)
	env.requireNoPhoneMessage(t)

	env.send(t, notify.Request{To: "alice", Message: "two", Channels: []string{"home-assistant"}})
	browser.expectNone(t, 300*time.Millisecond)
	if got := env.phoneMessages(); len(got) != 1 || got[0]["message"] != "two" {
		t.Fatalf("phone notifications = %v", got)
	}

	// The override did not change what was saved.
	settings, err := env.notify.Settings(context.Background(), "alice")
	if err != nil || !settings.Chosen || len(settings.Channels) != 1 || settings.Channels[0] != notify.ChannelApp {
		t.Fatalf("settings = %+v, %v", settings, err)
	}
}

func TestReminderFallsBackWhenTheChoiceCannotWork(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)

	env.choose(t, "alice", notify.ChannelApp) // but no device is subscribed
	res := env.send(t, notify.Request{To: "alice", Message: "hello"})
	if !res.Reached || !strings.Contains(res.Message, "sent to the Home Assistant app instead") {
		t.Fatalf("result = %+v", res)
	}

	browser, dev := env.addPushDevice(t, "alice")
	browser.setStatus(dev.path, http.StatusInternalServerError)
	if res := env.send(t, notify.Request{To: "alice", Message: "hello"}); !strings.Contains(res.Message, "instead. The Atty app notification failed on Phone.") {
		t.Fatalf("result after a push failure = %+v", res)
	}

	res = env.send(t, notify.Request{To: "bob", Message: "hello"})
	if res.Reached || !strings.Contains(res.Message, "no notification could be sent") {
		t.Fatalf("bob has neither app, but result = %+v", res)
	}
}

func TestReminderOnSatellite(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.satState = "idle"

	env.send(t, notify.Request{To: "alice", Message: "**Leave** now", Satellite: testSatellite})
	a := <-env.announceCh
	if a.EntityID != testSatellite || a.Message != "Message for alice. Leave now" || !a.Preannounce {
		t.Fatalf("announcement = %+v", a)
	}
	env.requireNoPhoneMessage(t)

	// Everyone chose the satellite, but it speaks once.
	env.choose(t, "alice", notify.ChannelVoice)
	env.choose(t, "bob", notify.ChannelVoice)
	if res := env.send(t, notify.Request{To: "household", Message: "Dinner is ready"}); !res.Reached {
		t.Fatalf("result = %+v", res)
	}
	if a := <-env.announceCh; a.Message != "Dinner is ready" {
		t.Fatalf("announcement = %+v", a)
	}
	env.requireSilentSatellite(t)
}

func TestReminderNamesEachDevice(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.addPushDevice(t, "alice") // accepts
	browser := newAPIMockPushServer(t)
	browser.setVAPID(env.push.PublicKey())
	dev := newAPIPushDevice(t, "Tablet", "/tablet")
	if _, err := env.push.Subscribe(context.Background(), "alice", push.SubscribeRequest{
		Label: dev.label, Endpoint: browser.addDevice(dev), P256DH: dev.p256dhB64, Auth: dev.authB64,
	}); err != nil {
		t.Fatal(err)
	}
	browser.setStatus(dev.path, http.StatusForbidden)
	res := env.send(t, notify.Request{To: "alice", Message: "hello", Channels: []string{"app"}})
	if res.Message != "alice: sent to the Atty app (Phone). The Atty app notification failed on Tablet." {
		t.Fatalf("result = %+v", res)
	}
}

func TestReminderAddsVoiceToThePersonsOwnChannels(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.satState = "idle"
	env.choose(t, "alice", notify.ChannelHomeAssistant)
	res := env.send(t, notify.Request{To: "alice", Message: "Leave now", Also: []string{"voice"}, Satellite: testSatellite})
	if !strings.Contains(res.Message, "the Home Assistant app and a voice satellite") {
		t.Fatalf("result = %+v", res)
	}
	if a := <-env.announceCh; a.EntityID != testSatellite {
		t.Fatalf("announcement = %+v", a)
	}
	if got := env.phoneMessages(); len(got) != 1 {
		t.Fatalf("phone notifications = %v", got)
	}
	if _, err := env.notify.Send(context.Background(), notify.Request{To: "alice", Message: "x", Channels: []string{"app"}, Also: []string{"voice"}}); !errors.Is(err, notify.ErrInvalid) {
		t.Fatalf("replacing and adding at once: %v", err)
	}
}

func TestReminderRejectsMistakesWithHelp(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.satState = "unavailable"
	for _, tc := range []struct {
		req  notify.Request
		want string
	}{
		{notify.Request{To: "carol", Message: "x"}, "use one of: alice, bob, or household"},
		{notify.Request{To: "alice", Message: "  "}, "message is empty"},
		{notify.Request{To: "alice", Message: "x", Channels: []string{"email"}}, "app, home-assistant, voice"},
		{notify.Request{To: "alice", Message: "x", Satellite: "light.kitchen"}, "not a satellite"},
		{notify.Request{To: "alice", Message: "x", Satellite: testSatellite}, "offline"},
	} {
		_, err := env.notify.Send(context.Background(), tc.req)
		if !errors.Is(err, notify.ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: error = %v, want %q", tc.req, err, tc.want)
		}
	}
	if saved, _ := env.store.GetNotificationSettings(context.Background(), "alice"); saved.ConversationID != "" {
		t.Error("a rejected message was saved")
	}
}

func TestReplyToReminderTellsTheAgentWhatItSaid(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.send(t, notify.Request{To: "alice", Message: "Take out the trash"})
	saved, err := env.store.GetNotificationSettings(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.chat.SendMessage(context.Background(), "alice", saved.ConversationID, chat.SendMessageRequest{Body: "Snooze that"}); err != nil {
		t.Fatal(err)
	}
	// The fake agent repeats what it was told.
	waitFor(t, "an answer that quotes the reminder and the reply", func() bool {
		msgs, err := env.store.ListAllMessages(context.Background(), saved.ConversationID)
		if err != nil || len(msgs) < 3 {
			return false
		}
		answer := msgs[len(msgs)-1].BodyMarkdown
		return strings.HasPrefix(answer, "Echo:") && strings.Contains(answer, "[Atty]: Take out the trash") && strings.Contains(answer, "Snooze that")
	})
}

func TestOldRemindersAreNotAllSentToTheAgent(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	for range 15 {
		env.send(t, notify.Request{To: "alice", Message: "Drink water"})
	}
	saved, _ := env.store.GetNotificationSettings(context.Background(), "alice")
	unsent, err := env.store.ListUnsentMessages(context.Background(), saved.ConversationID)
	if err != nil || len(unsent) != 10 {
		t.Fatalf("%d messages wait for the agent, %v; want the newest 10", len(unsent), err)
	}
}

func TestDeletedRemindersConversationIsReplaced(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	ctx := context.Background()
	env.send(t, notify.Request{To: "alice", Message: "one"})
	env.choose(t, "alice", notify.ChannelHomeAssistant)
	first, _ := env.store.GetNotificationSettings(ctx, "alice")
	if err := env.chat.DeleteConversation(ctx, "alice", first.ConversationID); err != nil {
		t.Fatal(err)
	}
	env.send(t, notify.Request{To: "alice", Message: "two"})
	second, _ := env.store.GetNotificationSettings(ctx, "alice")
	if second.ConversationID == "" || second.ConversationID == first.ConversationID || len(second.Channels) != 1 {
		t.Fatalf("settings after deletion = %+v, before = %+v", second, first)
	}
}

func TestResearchFollowsTheSavedChoice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		choice   string
		wantPush bool
	}{
		{notify.ChannelApp, true},
		{notify.ChannelHomeAssistant, false},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			t.Parallel()
			env := newLiveVoiceTestEnv(t, 5*time.Second)
			browser, _ := env.addPushDevice(t, "alice")
			socket := env.agentSocket(t, "alice", "web")
			browser.expectCount(t, 1) // ordinary answers ignore the choice
			env.choose(t, "alice", tc.choice)

			res := env.startResearch(t, socket, research.StartRequest{Task: "Compare heat pumps"})
			env.waitStatus(t, res.ConversationID, store.ResearchCompleted)
			if tc.wantPush {
				browser.expectCount(t, 1)
				env.requireNoPhoneMessage(t)
			} else {
				env.requirePhoneMessage(t, res.ConversationID, "finished")
				browser.expectNone(t, 300*time.Millisecond)
			}
		})
	}
}
