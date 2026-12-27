package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/voice"
)

const stopTestSatellite = "assist_satellite.kitchen_stop"

func (e *liveVoiceTestEnv) say(t *testing.T, haConvID, text string) string {
	t.Helper()
	resp, err := e.postChatCompletions(context.Background(), e.haSecret, map[string]string{
		"X-HA-Conversation-Id": haConvID,
	}, map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "system", "content": "satellite_id=" + stopTestSatellite},
			{"role": "user", "content": text},
		},
	})
	if err != nil {
		t.Error(err)
		return ""
	}
	chunks, _, _ := readOpenAISSE(t, resp)
	return strings.Join(chunks, "")
}

func (e *liveVoiceTestEnv) startWork(t *testing.T, haConvID string) (convID string, done chan string) {
	t.Helper()
	done = make(chan string, 1)
	go func() { done <- e.say(t, haConvID, "SLOW long work") }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := e.store.GetVoiceBinding(context.Background(), haConvID); err == nil && e.agent.IsStreaming(b.ConversationID) {
			return b.ConversationID, done
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("agent never started working")
	return "", nil
}

func (e *liveVoiceTestEnv) pressStop(t *testing.T, token, satelliteID string) (int, voice.StopResponse) {
	t.Helper()
	body, _ := json.Marshal(voice.StopRequest{SatelliteID: satelliteID})
	req, _ := http.NewRequest(http.MethodPost, e.server.URL+"/api/v1/voice/stop", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out voice.StopResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *liveVoiceTestEnv) microphoneClosures() int {
	e.haMu.Lock()
	defer e.haMu.Unlock()
	n := 0
	for _, call := range e.serviceCalls {
		if call.Path == "/api/services/script/end_listening" && call.Payload["satellite_id"] == stopTestSatellite {
			n++
		}
	}
	return n
}

func (e *liveVoiceTestEnv) requireMicrophoneClosed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.microphoneClosures() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Home Assistant was not asked to keep the microphone closed")
}

func (e *liveVoiceTestEnv) requireStopped(t *testing.T, convID string, done chan string) {
	t.Helper()
	select {
	case got := <-done:
		if strings.Contains(got, "done slowly") {
			t.Fatalf("work finished instead of stopping: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("work was still running two seconds after the stop")
	}
	if e.agent.IsStreaming(convID) {
		t.Fatal("agent is still streaming after the stop")
	}
	select {
	case ann := <-e.announceCh:
		t.Fatalf("stopped work was announced: %q", ann.Message)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestVoiceStopEndpointCancelsWork(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	convID, done := env.startWork(t, "ha-stop-button")

	if status, _ := env.pressStop(t, env.aliceSecret, stopTestSatellite); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("member token reached the voice stop route: status %d", status)
	}
	if _, out := env.pressStop(t, env.haSecret, "assist_satellite.other_room"); out.Stopped != 0 {
		t.Fatalf("another room's button stopped %d turns", out.Stopped)
	}
	if status, out := env.pressStop(t, env.haSecret, stopTestSatellite); status != http.StatusOK || out.Stopped != 1 {
		t.Fatalf("stop = status %d, %+v; want 200 and one stopped turn", status, out)
	}
	env.requireStopped(t, convID, done)

	if got := env.say(t, "ha-stop-button", "hello again"); !strings.Contains(got, "hello again") {
		t.Fatalf("conversation did not continue after a stop: %q", got)
	}
}

func TestVoiceStopAfterRequestDropped(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 100*time.Millisecond)
	convID, done := env.startWork(t, "ha-stop-spilled")
	if got := <-done; !strings.Contains(got, voice.LiveSpillMessage) {
		t.Fatalf("expected the reply to spill, got %q", got)
	}
	if _, out := env.pressStop(t, env.haSecret, stopTestSatellite); out.Stopped != 1 {
		t.Fatalf("stopped %d turns, want 1", out.Stopped)
	}
	done <- ""
	env.requireStopped(t, convID, done)
}

func TestSpokenStopCancelsWorkWithoutTheModel(t *testing.T) {
	// The second case speaks after Home Assistant has started a new conversation.
	for name, stopConv := range map[string]string{"same conversation": "ha-say-stop", "new conversation": "ha-say-stop-later"} {
		t.Run(name, func(t *testing.T) {
			env := newLiveVoiceTestEnv(t, 5*time.Second)
			convID, done := env.startWork(t, "ha-say-stop")
			if got := env.say(t, stopConv, "Stop. Stop. Why does it keep going?"); got != "Okay." {
				t.Fatalf("reply to stop = %q, want Okay.", got)
			}
			env.requireStopped(t, convID, done)
			env.requireMicrophoneClosed(t)
			if log, _ := os.ReadFile(env.piLogPath); strings.Contains(string(log), "keep going") {
				t.Fatal("the stop phrase was sent to the agent")
			}
		})
	}
}

func TestSpokenThanksClosesMicrophoneButKeepsWorking(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	convID, done := env.startWork(t, "ha-thanks")
	if got := env.say(t, "ha-thanks", "Thanks."); got != "Okay." {
		t.Fatalf("reply to thanks = %q", got)
	}
	env.requireMicrophoneClosed(t)
	if !env.agent.IsStreaming(convID) {
		t.Fatal("thanks cancelled the work")
	}
	if got := <-done; !strings.Contains(got, "done slowly") {
		t.Fatalf("work did not finish: %q", got)
	}
}

func TestSpokenOkayAnswersAQuestion(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	if got := env.say(t, "ha-okay", "ASK_QUESTION"); got != "Shall I start?" {
		t.Fatalf("setup reply = %q", got)
	}
	if got := env.say(t, "ha-okay", "Okay."); !strings.Contains(got, "Echo: Okay.") {
		t.Fatalf("okay did not reach the agent after a question: %q", got)
	}
	if n := env.microphoneClosures(); n != 0 {
		t.Fatalf("microphone closed %d times", n)
	}
}

func TestEndConversationToolClosesMicrophone(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	if got := env.say(t, "ha-end-tool", "CALL_END_CONVERSATION"); !strings.Contains(got, "microphone will stay closed") {
		t.Fatalf("tool result = %q", got)
	}
	env.requireMicrophoneClosed(t)
}
