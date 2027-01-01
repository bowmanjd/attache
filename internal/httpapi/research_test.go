package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/localsocket"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/research"
	"github.com/bowmanjd/attache/internal/store"
)

const alicePhone = "/api/services/notify/mobile_app_alice_phone"

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// agentSocket returns the socket of an agent process in a new Conversation,
// which is what the agent's commands use.
func (e *liveVoiceTestEnv) agentSocket(t *testing.T, owner, origin string, participants ...string) string {
	t.Helper()
	conv, err := e.store.CreateConversation(context.Background(), store.CreateConversationParams{
		Owner: owner, Title: "Asking", Origin: origin, Participants: participants,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.chat.DispatchWithPrompt(context.Background(), conv.ID, owner, "hello", ""); err != nil {
		t.Fatal(err)
	}
	socket, ok := e.agent.SocketForTest(conv.ID)
	if !ok || socket == "" {
		t.Fatal("agent process is not running")
	}
	return socket
}

func callResearch[Res any](t *testing.T, e *liveVoiceTestEnv, socket, action string, req any) (Res, int) {
	t.Helper()
	body, _ := json.Marshal(req)
	resp, err := localsocket.Client(socket, 0).Post("http://attache/research/"+action, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out Res
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s: %v in %s", action, err, raw)
		}
	}
	return out, resp.StatusCode
}

func (e *liveVoiceTestEnv) startResearch(t *testing.T, socket string, req research.StartRequest) research.StartResponse {
	t.Helper()
	if req.Title == "" {
		req.Title = "Heat pumps"
	}
	res, status := callResearch[research.StartResponse](t, e, socket, "start", req)
	if status != http.StatusOK {
		t.Fatalf("start = status %d", status)
	}
	return res
}

func (e *liveVoiceTestEnv) waitStatus(t *testing.T, convID, want string) {
	t.Helper()
	waitFor(t, "research status "+want, func() bool {
		task, err := e.store.GetResearchTask(context.Background(), convID)
		return err == nil && task.Status == want
	})
}

func (e *liveVoiceTestEnv) phoneMessages() []map[string]any {
	e.haMu.Lock()
	defer e.haMu.Unlock()
	var out []map[string]any
	for _, call := range e.serviceCalls {
		if strings.HasPrefix(call.Path, "/api/services/notify/") {
			if call.Path != alicePhone {
				call.Payload["wrong_phone"] = call.Path
			}
			out = append(out, call.Payload)
		}
	}
	return out
}

func (e *liveVoiceTestEnv) requirePhoneMessage(t *testing.T, convID, want string) {
	t.Helper()
	waitFor(t, "a phone notification", func() bool { return len(e.phoneMessages()) > 0 })
	msgs := e.phoneMessages()
	link := "https://attache.example/c/" + convID
	data, _ := msgs[0]["data"].(map[string]any)
	text, _ := msgs[0]["message"].(string)
	if len(msgs) != 1 || msgs[0]["wrong_phone"] != nil || data["clickAction"] != link || data["url"] != link || !strings.Contains(text, want) {
		t.Fatalf("phone notifications = %v, want one containing %q that opens %s", msgs, want, link)
	}
}

func (e *liveVoiceTestEnv) requireNoPhoneMessage(t *testing.T) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	if msgs := e.phoneMessages(); len(msgs) != 0 {
		t.Fatalf("unexpected phone notifications: %v", msgs)
	}
}

func TestResearchFromWebChatNotifiesWithLink(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	browser := newAPIMockPushServer(t)
	browser.setVAPID(env.push.PublicKey())
	dev := newAPIPushDevice(t, "Laptop", "/alice")
	if _, err := env.push.Subscribe(context.Background(), "alice", push.SubscribeRequest{
		Label: dev.label, Endpoint: browser.addDevice(dev), P256DH: dev.p256dhB64, Auth: dev.authB64,
	}); err != nil {
		t.Fatal(err)
	}
	socket := env.agentSocket(t, "alice", "web")
	browser.expectCount(t, 1) // the answer to "hello"

	res := env.startResearch(t, socket, research.StartRequest{Task: "Compare heat pumps"})
	if !res.Started || res.URL != "https://attache.example/c/"+res.ConversationID || !strings.Contains(res.Message, "alice") {
		t.Fatalf("start = %+v", res)
	}
	env.waitStatus(t, res.ConversationID, store.ResearchCompleted)
	env.requirePhoneMessage(t, res.ConversationID, "finished")
	if got := browser.expectCount(t, 1)[0].Payload; got.URL != "/c/"+res.ConversationID || got.ConversationTitle != "Heat pumps" {
		t.Fatalf("Attaché notification = %+v", got)
	}

	conv, err := env.store.GetConversation(context.Background(), res.ConversationID)
	if err != nil || conv.Owner != "alice" || conv.Origin != "web" || len(conv.Participants) != 1 {
		t.Fatalf("research conversation = %+v, %v; want alice's own", conv, err)
	}
	check, _ := callResearch[research.CheckResponse](t, env, socket, "check", research.TaskRequest{ID: res.ConversationID})
	if len(check.Tasks) != 1 || !strings.Contains(check.Tasks[0].Result, "Compare heat pumps") {
		t.Fatalf("check = %+v", check)
	}

	bob := env.agentSocket(t, "bob", "web")
	if list, _ := callResearch[research.CheckResponse](t, env, bob, "check", research.TaskRequest{}); len(list.Tasks) != 0 {
		t.Fatalf("bob can list alice's research: %+v", list)
	}
	for _, action := range []string{"check", "cancel"} {
		if _, status := callResearch[map[string]any](t, env, bob, action, research.TaskRequest{ID: res.ConversationID}); status != http.StatusNotFound {
			t.Fatalf("bob's %s of alice's research = status %d, want 404", action, status)
		}
	}
}

func TestResearchInGroupKeepsItsPeople(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "alice", "web", "alice", "bob"), research.StartRequest{Task: "Find a campsite"})
	conv, err := env.store.GetConversation(context.Background(), res.ConversationID)
	if err != nil || len(conv.Participants) != 2 {
		t.Fatalf("participants = %v, %v; want alice and bob", conv.Participants, err)
	}
	if !strings.Contains(res.Message, "must open Attaché to see the result: bob") {
		t.Fatalf("message does not say bob has no notifications: %q", res.Message)
	}
}

func TestResearchByUnknownSpeaker(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	socket := env.agentSocket(t, "household", "voice_live", "alice", "bob")

	if res := env.startResearch(t, socket, research.StartRequest{Task: "SLOW"}); res.Started || !strings.Contains(res.Message, "Who is this?") {
		t.Fatalf("start = %+v, want a question", res)
	}
	res := env.startResearch(t, socket, research.StartRequest{Task: "SLOW", ForEveryone: true})
	if !res.Started {
		t.Fatalf("start = %+v", res)
	}
	if again := env.startResearch(t, socket, research.StartRequest{Task: "SLOW", ForEveryone: true}); again.Started {
		t.Fatal("a second task started while one was running")
	}

	// The satellite's button and stop phrases are for the live exchange only.
	env.pressStop(t, env.haSecret, stopTestSatellite)
	env.say(t, "ha-research-stop", "Stop.")
	if !env.agent.IsStreaming(res.ConversationID) {
		t.Fatal("a voice stop cancelled the research")
	}

	env.waitStatus(t, res.ConversationID, store.ResearchCompleted)
	env.requirePhoneMessage(t, res.ConversationID, "finished")
}

func TestIdentifiedSpeakersResearchCanBeCancelledByVoiceLater(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "alice", "voice_live"), research.StartRequest{Task: "SLOW"})
	kitchen := env.agentSocket(t, "household", "voice_live", "alice", "bob")
	if out, _ := callResearch[research.CheckResponse](t, env, kitchen, "check", research.TaskRequest{ID: res.ConversationID}); len(out.Tasks) != 1 || out.Tasks[0].Status != store.ResearchRunning {
		t.Fatalf("check = %+v", out)
	}
	if out, _ := callResearch[research.CancelResponse](t, env, kitchen, "cancel", research.TaskRequest{}); !out.Cancelled {
		t.Fatalf("cancel = %+v", out)
	}
	env.waitStatus(t, res.ConversationID, store.ResearchCancelled)

	private := env.startResearch(t, env.agentSocket(t, "alice", "web"), research.StartRequest{Task: "SLOW"})
	if out, _ := callResearch[research.CancelResponse](t, env, kitchen, "cancel", research.TaskRequest{}); out.Cancelled {
		t.Fatal("an unknown speaker cancelled research started in alice's web chat")
	}
	env.waitStatus(t, private.ConversationID, store.ResearchCompleted)
}

func TestUnknownSpeakerCannotHearAnotherPersonsResult(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "alice", "voice_live"), research.StartRequest{Task: "Find a campsite"})
	env.waitStatus(t, res.ConversationID, store.ResearchCompleted)
	kitchen := env.agentSocket(t, "household", "voice_live", "alice", "bob")
	out, _ := callResearch[research.CheckResponse](t, env, kitchen, "check", research.TaskRequest{ID: res.ConversationID})
	if len(out.Tasks) != 1 || out.Tasks[0].Status != store.ResearchCompleted || out.Tasks[0].Result != "" {
		t.Fatalf("check = %+v, want the status without alice's result", out)
	}
}

func TestDelegatedVoiceResearchIsForTheHousehold(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "household", "voice_delegation", "alice", "bob"), research.StartRequest{Task: "Find a campsite"})
	conv, err := env.store.GetConversation(context.Background(), res.ConversationID)
	if err != nil || conv.Owner != "household" || len(conv.Participants) != 2 {
		t.Fatalf("research conversation = %+v, %v; want the household's", conv, err)
	}
}

func TestResearchCancelled(t *testing.T) {
	t.Parallel()
	for name, cancel := range map[string]func(*testing.T, *liveVoiceTestEnv, string, string){
		"by command": func(t *testing.T, env *liveVoiceTestEnv, socket, _ string) {
			if res, _ := callResearch[research.CancelResponse](t, env, socket, "cancel", research.TaskRequest{}); !res.Cancelled {
				t.Fatalf("cancel = %+v", res)
			}
		},
		"in the web chat": func(t *testing.T, env *liveVoiceTestEnv, _, convID string) {
			if err := env.chat.Abort(context.Background(), "alice", convID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newLiveVoiceTestEnv(t, 5*time.Second)
			socket := env.agentSocket(t, "household", "voice_live", "alice", "bob")
			res := env.startResearch(t, socket, research.StartRequest{Task: "SLOW", ForEveryone: true})
			cancel(t, env, socket, res.ConversationID)
			env.waitStatus(t, res.ConversationID, store.ResearchCancelled)
			waitFor(t, "the agent to stop", func() bool { return !env.agent.IsStreaming(res.ConversationID) })
			env.requireNoPhoneMessage(t)
		})
	}
}

func TestResearchFailureNotifies(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "alice", "web"), research.StartRequest{Task: "CRASH"})
	env.waitStatus(t, res.ConversationID, store.ResearchFailed)
	env.requirePhoneMessage(t, res.ConversationID, "stopped before it finished")
}

func TestResearchWaitsForBrowserHelp(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "alice", "web"), research.StartRequest{Task: "SLOW"})
	if _, err := env.chat.NotifyBrowserHelpRequest(context.Background(), res.ConversationID, "Please sign in"); err != nil {
		t.Fatal(err)
	}
	env.waitStatus(t, res.ConversationID, store.ResearchNeedsBrowser)
	env.requirePhoneMessage(t, res.ConversationID, "needs your help")

	if _, err := env.chat.SendMessage(context.Background(), "alice", res.ConversationID, chat.SendMessageRequest{Body: "signed in"}); err != nil {
		t.Fatal(err)
	}
	env.waitStatus(t, res.ConversationID, store.ResearchCompleted)
}

func TestResearchResumesAfterRestart(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	res := env.startResearch(t, env.agentSocket(t, "alice", "web"), research.StartRequest{Task: "SLOW"})

	restart := func() {
		// The agent ends before the service hears of the shutdown, as systemd may do it.
		if _, err := env.agent.CloseConversation(context.Background(), res.ConversationID); err != nil {
			t.Fatal(err)
		}
		env.research.Close()
		if task, _ := env.store.GetResearchTask(context.Background(), res.ConversationID); task.Status != store.ResearchRunning {
			t.Fatalf("status after shutdown = %q, want running", task.Status)
		}
		env.researchOpts.SettleDelay = 5 * time.Second
		env.research = research.New(env.researchOpts)
		env.research.Resume()
	}
	env.research.Close()
	env.researchOpts.SettleDelay = 5 * time.Second
	env.research = research.New(env.researchOpts)

	restart()
	waitFor(t, "the resumed agent", func() bool { return env.agent.IsStreaming(res.ConversationID) })
	env.waitStatus(t, res.ConversationID, store.ResearchCompleted)
	env.requirePhoneMessage(t, res.ConversationID, "finished")
}

func TestResearchGivesUpAfterRepeatedRestarts(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	ctx := context.Background()
	conv, err := env.chat.CreateResearchConversation(ctx, "alice", "Heat pumps", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateResearchTask(ctx, conv.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := env.store.CountResearchRestart(ctx, conv.ID); err != nil {
			t.Fatal(err)
		}
	}
	env.research.Resume()
	env.waitStatus(t, conv.ID, store.ResearchFailed)
	env.requirePhoneMessage(t, conv.ID, "stopped before it finished")
}
